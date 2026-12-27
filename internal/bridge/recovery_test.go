package bridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/xyz/orderly-print-bridge/internal/api"
	"github.com/xyz/orderly-print-bridge/internal/api/apitest"
	"github.com/xyz/orderly-print-bridge/internal/escpos"
	"github.com/xyz/orderly-print-bridge/internal/transport"
)

// fakePrinter is a network printer behind transport.Dial. Each connection is
// one side of a net.Pipe, which is unbuffered, so the printer decides EXACTLY
// how many bytes a write gets through: a connection with a stall reads that
// many bytes and then stops reading, the way Ariash's heads stopped, and the
// daemon's write runs into its deadline with precisely that count.
type fakePrinter struct {
	mu      sync.Mutex
	got     bytes.Buffer // every byte the printer read, across connections, in order
	dials   int
	stalls  map[int]int  // connection index -> bytes read before it stops reading
	refuse  map[int]bool // dial index -> refused
	wg      sync.WaitGroup
	release chan struct{}
	// prev closes when the previous connection has recorded its last byte; a
	// new connection waits for it, like a head that serves one at a time, so
	// two connections' bytes never interleave in got.
	prev chan struct{}
}

func newFakePrinter(t *testing.T) *fakePrinter {
	t.Helper()
	p := &fakePrinter{stalls: map[int]int{}, refuse: map[int]bool{}, release: make(chan struct{})}
	oldDial, oldStall := transport.Dial, transport.StallTimeout
	transport.Dial = p.dial
	// Comfortably above a slow CI scheduler gap between two reads of a
	// printer that IS reading, so only a real stall trips it.
	transport.StallTimeout = 500 * time.Millisecond
	t.Cleanup(func() {
		close(p.release)
		p.wg.Wait()
		transport.Dial, transport.StallTimeout = oldDial, oldStall
	})
	return p
}

func (p *fakePrinter) dial(string, time.Duration) (net.Conn, error) {
	p.mu.Lock()
	idx := p.dials
	p.dials++
	refused := p.refuse[idx]
	stall, stalls := p.stalls[idx]
	p.mu.Unlock()
	if refused {
		return nil, errors.New("dial tcp 192.168.8.6:9100: i/o timeout")
	}
	p.mu.Lock()
	prev := p.prev
	done := make(chan struct{})
	p.prev = done
	p.mu.Unlock()
	if prev != nil {
		<-prev
	}
	client, printer := net.Pipe()
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer printer.Close()
		var r io.Reader = printer
		if stalls {
			r = io.LimitReader(printer, int64(stall))
		}
		buf := make([]byte, 512)
		var tail []byte
		for {
			n, err := r.Read(buf)
			p.mu.Lock()
			p.got.Write(buf[:n])
			p.mu.Unlock()
			if err != nil {
				break
			}
			// Answer GS r 1 the way a printer does once it has printed. From
			// a goroutine: the pipe is unbuffered, and should raster data
			// happen to end a read in these three bytes the daemon is still
			// writing, not reading (it drops that stray byte before asking).
			tail = append(tail, buf[:n]...)
			if len(tail) > len(transport.DoneQuery) {
				tail = tail[len(tail)-len(transport.DoneQuery):]
			}
			if bytes.Equal(tail, transport.DoneQuery) {
				p.wg.Add(1)
				go func() {
					defer p.wg.Done()
					_ = printer.SetWriteDeadline(time.Now().Add(time.Second))
					_, _ = printer.Write([]byte{0x00})
				}()
			}
		}
		close(done)
		if stalls {
			// Hold the connection open and read nothing more, until the
			// test ends.
			select {
			case <-p.release:
			case <-time.After(5 * time.Second):
			}
		}
	}()
	return client, nil
}

func (p *fakePrinter) bytes() []byte {
	// The last connection records its final read just after the daemon's
	// write returns; wait for it rather than read a buffer mid-append.
	p.mu.Lock()
	last := p.prev
	p.mu.Unlock()
	if last != nil {
		select {
		case <-last:
		case <-time.After(2 * time.Second):
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]byte(nil), p.got.Bytes()...)
}

// Geometry of a 576-dot job with 128-row bands: init (2) + align (3), then
// per band an 8-byte GS v 0 header and 72 bytes per row.
const (
	gPrefix  = 5
	gRowB    = 576 / 8
	gBandLen = 8 + gRowB*128
)

var (
	// gsR1 is the status request sent after every send that arrived whole.
	gsR1    = []byte{0x1d, 0x72, 0x01}
	escInit = []byte{0x1b, 0x40}
	feed4   = []byte{0x0a, 0x0a, 0x0a, 0x0a}
)

func trailerFor(cutMode string) []byte {
	switch cutMode {
	case escpos.CutPartial:
		return append(append([]byte{}, feed4...), 0x1d, 0x56, 0x42, 0x00)
	case escpos.CutNone:
		return append([]byte{}, feed4...)
	}
	return append(append([]byte{}, feed4...), 0x1d, 0x56, 0x00)
}

func zeros(n int) []byte { return make([]byte, n) }

// noInit is a stream as the bridge sends it on any job but the first after a
// (re)start, a failed send or a close-off: without its leading ESC @.
func noInit(t *testing.T, s []byte) []byte {
	t.Helper()
	if !bytes.HasPrefix(s, escInit) {
		t.Fatalf("stream does not start with ESC @: % x", s[:min(8, len(s))])
	}
	return s[len(escInit):]
}

func cat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

func streamFor(t *testing.T, png []byte, printer api.Printer) []byte {
	t.Helper()
	img, _, err := image.Decode(bytes.NewReader(png))
	if err != nil {
		t.Fatal(err)
	}
	s, err := escpos.Encode(img, escpos.Options{Width: printer.WidthDots, Threshold: 128, BandHeight: 128,
		NoResample: true, CutMode: printer.CutMode})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func tcpPrinter(cutMode string) api.Printer {
	return api.Printer{ID: "prn_counter", Name: "Front counter", Transport: api.TransportTCP,
		Address: "192.168.8.6:9100", WidthDots: 576, DPI: 203, BandHeight: 128, Threshold: 128, CutMode: cutMode}
}

func ackFor(t *testing.T, srv *apitest.Server, id string) api.AckRequest {
	t.Helper()
	for _, a := range srv.Acks() {
		if a.JobID == id {
			return a.Body
		}
	}
	t.Fatalf("job %s was never acked; acks: %+v", id, srv.Acks())
	return api.AckRequest{}
}

func assertPartial(t *testing.T, srv *apitest.Server, id string, n int) {
	t.Helper()
	got := ackFor(t, srv, id)
	if got.Status != api.StatusFailed || got.FailureReason != api.FailPartial || got.Retryable || got.BytesWritten != n {
		t.Fatalf("job %s: want terminal failed{partial} with %d bytes, got %+v", id, n, got)
	}
}

// assertStream compares what reached the printer with what must have, and
// says where they part.
func assertStream(t *testing.T, got, want []byte) {
	t.Helper()
	if bytes.Equal(got, want) {
		return
	}
	i := 0
	for i < len(got) && i < len(want) && got[i] == want[i] {
		i++
	}
	t.Fatalf("printer stream differs at byte %d (got %d bytes, want %d)\n got  % x\n want % x",
		i, len(got), len(want), got[i:min(i+16, len(got))], want[i:min(i+16, len(want))])
}

// The Ariash fault. A receipt stalls part way through a raster band; the next
// job (a kitchen ticket) must NOT be swallowed as image data. Before it, the
// printer gets zeros to the end of the open band, one band of zeros in reserve,
// the feed and the printer's own cut, and ESC @ — and nothing of the receipt
// is sent again.
func TestPartialWriteIsClosedOffBeforeTheNextJob(t *testing.T) {
	for _, mode := range []string{escpos.CutFull, escpos.CutPartial, escpos.CutNone} {
		t.Run("cut="+mode, func(t *testing.T) {
			fp := newFakePrinter(t)
			srv := apitest.New(t)
			printer := tcpPrinter(mode)
			b := newBridge(t, srv, printer)

			receipt := makePNG(t, 576, 300) // 3 bands: 128 + 128 + 44 rows
			kitchen := makePNG(t, 576, 140)
			s1, s2 := streamFor(t, receipt, printer), streamFor(t, kitchen, printer)

			stall := gPrefix + gBandLen + 8 + 1000 // 1000 bytes into band 2's data
			fp.stalls[0] = stall

			srv.Enqueue(api.Job{ID: "receipt", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, receipt)
			srv.Enqueue(api.Job{ID: "kitchen", Kind: api.KindKitchen, Printer: &printer, Dots: 576}, kitchen)
			ctx := context.Background()
			if err := b.Tick(ctx); err != nil {
				t.Fatalf("tick 1: %v", err)
			}
			if err := b.Tick(ctx); err != nil {
				t.Fatalf("tick 2: %v", err)
			}

			recovery := cat(zeros(gBandLen-8-1000), zeros(gBandLen), trailerFor(mode), escInit)
			assertStream(t, fp.bytes(), cat(s1[:stall], recovery, gsR1, s2, gsR1))
			assertPartial(t, srv, "receipt", stall)
			if got := ackFor(t, srv, "kitchen"); got.Status != api.StatusPrinted || got.BytesWritten != len(s2) {
				t.Fatalf("kitchen: want printed %d bytes (recovery bytes are not the job's), got %+v", len(s2), got)
			}
			_, _, fetches := srv.Counts()
			if fetches["receipt"] != 1 {
				t.Fatalf("the receipt artifact was fetched %d times; it must never be reprinted", fetches["receipt"])
			}
		})
	}
}

// A stall inside a band's 8-byte header: the rest of the header is the real
// bytes (zeros there would rewrite the band's declared size), then that band's
// data as zeros.
func TestPartialWriteInsideABandHeaderCompletesTheHeader(t *testing.T) {
	fp := newFakePrinter(t)
	srv := apitest.New(t)
	printer := tcpPrinter("")
	b := newBridge(t, srv, printer)

	receipt := makePNG(t, 576, 300)
	kitchen := makePNG(t, 576, 60)
	s1, s2 := streamFor(t, receipt, printer), streamFor(t, kitchen, printer)
	hdr := gPrefix + gBandLen // band 2's header
	stall := hdr + 3
	fp.stalls[0] = stall

	srv.Enqueue(api.Job{ID: "receipt", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, receipt)
	srv.Enqueue(api.Job{ID: "kitchen", Kind: api.KindKitchen, Printer: &printer, Dots: 576}, kitchen)
	_ = b.Tick(context.Background())
	_ = b.Tick(context.Background())

	recovery := cat(s1[stall:hdr+8], zeros(gRowB*128), zeros(gBandLen), trailerFor(""), escInit)
	assertStream(t, fp.bytes(), cat(s1[:stall], recovery, gsR1, s2, gsR1))
	assertPartial(t, srv, "receipt", stall)
}

// The image arrives whole but the feed+cut does not. The trailer is its own
// small write, so this is told apart from an image stall, and the recovery is
// only the reserve zeros, the feed and cut, and ESC @.
func TestLostCutIsReportedAndRecoveredSeparately(t *testing.T) {
	fp := newFakePrinter(t)
	srv := apitest.New(t)
	printer := tcpPrinter(escpos.CutFull)
	b := newBridge(t, srv, printer)

	receipt := makePNG(t, 576, 300)
	kitchen := makePNG(t, 576, 60)
	s1, s2 := streamFor(t, receipt, printer), streamFor(t, kitchen, printer)
	image := len(s1) - len(trailerFor(escpos.CutFull))
	fp.stalls[0] = image

	srv.Enqueue(api.Job{ID: "receipt", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, receipt)
	srv.Enqueue(api.Job{ID: "kitchen", Kind: api.KindKitchen, Printer: &printer, Dots: 576}, kitchen)
	_ = b.Tick(context.Background())
	_ = b.Tick(context.Background())

	recovery := cat(zeros(gBandLen), trailerFor(escpos.CutFull), escInit)
	assertStream(t, fp.bytes(), cat(s1[:image], recovery, gsR1, s2, gsR1))
	assertPartial(t, srv, "receipt", image)
	if d := ackFor(t, srv, "receipt").LastError; !bytes.Contains([]byte(d), []byte("image complete")) {
		t.Fatalf("the ack must say the image arrived and the cut did not, got %q", d)
	}
}

// The printer does not take a connection after the stall. The next job must
// not go out on its own: it acks retryable{offline} with ZERO bytes (the
// recovery's bytes are not the job's), and the recovery is still owed and goes
// first once the printer answers.
func TestRecoveryThatCannotConnectHoldsTheNextJobBack(t *testing.T) {
	fp := newFakePrinter(t)
	srv := apitest.New(t)
	printer := tcpPrinter("")
	b := newBridge(t, srv, printer)

	receipt := makePNG(t, 576, 300)
	kitchen := makePNG(t, 576, 60)
	later := makePNG(t, 576, 90)
	s1, s3 := streamFor(t, receipt, printer), streamFor(t, later, printer)
	stall := gPrefix + 8 + 500
	fp.stalls[0] = stall
	for i := 1; i <= 1+len(DialRetry); i++ { // the recovery's first try and every retry
		fp.refuse[i] = true
	}
	// Then the recovery gets in, but stalls part way: only its unsent rest may
	// follow, never its start again.
	recStall := 3000
	fp.stalls[1+len(DialRetry)+1] = recStall

	srv.Enqueue(api.Job{ID: "receipt", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, receipt)
	srv.Enqueue(api.Job{ID: "kitchen", Kind: api.KindKitchen, Printer: &printer, Dots: 576}, kitchen)
	srv.Enqueue(api.Job{ID: "later", Kind: api.KindKitchen, Printer: &printer, Dots: 576}, makePNG(t, 576, 60))
	srv.Enqueue(api.Job{ID: "last", Kind: api.KindKitchen, Printer: &printer, Dots: 576}, later)
	for i := 0; i < 4; i++ {
		_ = b.Tick(context.Background())
	}
	if n := ackFor(t, srv, "later"); n.FailureReason != api.FailOffline || n.BytesWritten != 0 {
		t.Fatalf("later: a recovery that stalled must hold the job back with 0 bytes, got %+v", n)
	}

	k := ackFor(t, srv, "kitchen")
	if k.Status != api.StatusFailed || k.FailureReason != api.FailOffline || !k.Retryable || k.BytesWritten != 0 {
		t.Fatalf("kitchen: want retryable failed{offline} with 0 bytes, got %+v", k)
	}
	recovery := cat(zeros(gRowB*128-500), zeros(gBandLen), trailerFor(""), escInit)
	assertStream(t, fp.bytes(), cat(s1[:stall], recovery, gsR1, s3, gsR1))
	assertPartial(t, srv, "receipt", stall)
}

// A send that reached the printer with zero bytes is retried in place (it
// cannot print twice), so a printer that is briefly busy does not cost a job.
func TestZeroByteSendIsRetriedInPlace(t *testing.T) {
	fp := newFakePrinter(t)
	srv := apitest.New(t)
	printer := tcpPrinter("")
	b := newBridge(t, srv, printer)
	fp.refuse[0], fp.refuse[1] = true, true

	png := makePNG(t, 576, 60)
	srv.Enqueue(api.Job{ID: "j", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, png)
	if err := b.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := ackFor(t, srv, "j"); got.Status != api.StatusPrinted {
		t.Fatalf("want printed after two refused dials, got %+v", got)
	}
	assertStream(t, fp.bytes(), cat(streamFor(t, png, printer), gsR1))
}

// The next job to a printer waits for the last one to be off the head. This
// fake answers the status request at once, which never makes the wait shorter
// than the job's length at DoneRowsPerSecond: 0.5 s + 1600 rows at 400 rows/s,
// then MinJobGap.
func TestNextJobWaitsForThePreviousToPrint(t *testing.T) {
	newFakePrinter(t)
	srv := apitest.New(t)
	printer := tcpPrinter("")
	b := newBridge(t, srv, printer)
	var waits []time.Duration
	b.Wait = func(ctx context.Context, d time.Duration) error { waits = append(waits, d); return nil }
	srv.Enqueue(api.Job{ID: "a", Kind: api.KindKitchen, Printer: &printer, Dots: 576}, makePNG(t, 576, 1600))
	srv.Enqueue(api.Job{ID: "b", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, makePNG(t, 576, 60))
	_ = b.Tick(context.Background())
	_ = b.Tick(context.Background())
	want := printSettle + 1600*time.Second/DoneRowsPerSecond + MinJobGap // 7 s
	if len(waits) != 1 || waits[0] < want-500*time.Millisecond || waits[0] > want {
		t.Fatalf("want one wait of ~%s after the confirmed print before job b, got %v", want, waits)
	}
}

// One dead printer must not starve a working one. The loop is one job at a
// time, so after a dead printer has used its in-place retries once it is marked
// down and later jobs for it get a single attempt — the receipts on the
// working printer behind them are not held up by retry waits.
func TestDeadPrinterDoesNotStarveAWorkingOne(t *testing.T) {
	fp := newFakePrinter(t)
	const deadAddr = "192.168.8.7:9100"
	sends := map[string]int{}
	var mu sync.Mutex
	working := transport.Dial
	transport.Dial = func(hostPort string, to time.Duration) (net.Conn, error) {
		mu.Lock()
		sends[hostPort]++
		mu.Unlock()
		if hostPort == deadAddr {
			return nil, errors.New("dial tcp " + deadAddr + ": connect: no route to host")
		}
		return working(hostPort, to)
	}

	srv := apitest.New(t)
	receipt := tcpPrinter("")
	kitchen := tcpPrinter("")
	kitchen.ID, kitchen.Name, kitchen.Address = "prn_kitchen", "Kitchen", deadAddr
	b := newBridge(t, srv, receipt, kitchen)
	var waited time.Duration
	b.Wait = func(ctx context.Context, d time.Duration) error { waited += d; return ctx.Err() }

	png := makePNG(t, 576, 60)
	for i := 0; i < 3; i++ {
		id := fmt.Sprint(i)
		srv.Enqueue(api.Job{ID: "k" + id, Kind: api.KindKitchen, Printer: &kitchen, Dots: 576}, png)
		srv.Enqueue(api.Job{ID: "r" + id, Kind: api.KindReceipt, Printer: &receipt, Dots: 576}, png)
	}
	for i := 0; i < 6; i++ {
		_ = b.Tick(context.Background())
	}

	for i := 0; i < 3; i++ {
		if a := ackFor(t, srv, fmt.Sprint("r", i)); a.Status != api.StatusPrinted {
			t.Fatalf("receipt r%d on the working printer: want printed, got %+v", i, a)
		}
		if a := ackFor(t, srv, fmt.Sprint("k", i)); a.FailureReason != api.FailOffline || !a.Retryable {
			t.Fatalf("kitchen k%d: want retryable offline, got %+v", i, a)
		}
	}
	// First kitchen job: 1 + len(DialRetry) tries; every later one: exactly 1.
	if got, want := sends[deadAddr], 1+len(DialRetry)+2; got != want {
		t.Fatalf("dead printer dialled %d times, want %d (retries only until it is known down)", got, want)
	}
	var retries time.Duration
	for _, d := range DialRetry {
		retries += d
	}
	// Plus the settles between the working printer's three receipts: each
	// is 0.5 s + 60 rows at 400 rows/s, then MinJobGap.
	settles := 3 * (printSettle + 60*time.Second/DoneRowsPerSecond + MinJobGap)
	if waited > retries+settles {
		t.Fatalf("the loop waited %s for a dead printer; one round of retries is %s", waited, retries)
	}
	_ = fp
}
