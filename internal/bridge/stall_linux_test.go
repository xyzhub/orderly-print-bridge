package bridge

import (
	"bytes"
	"context"
	"image"
	"net"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/xyz/orderly-print-bridge/internal/api"
	"github.com/xyz/orderly-print-bridge/internal/api/apitest"
	"github.com/xyz/orderly-print-bridge/internal/escpos"
	"github.com/xyz/orderly-print-bridge/internal/transport"
)

func sockBuf(opt, size int) func(_, _ string, c syscall.RawConn) error {
	return func(_, _ string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) { serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, opt, size) }); err != nil {
			return err
		}
		return serr
	}
}

// tcpPrinterFake is a real loopback "network printer" with a small receive
// buffer. Its FIRST connection reads `stallAt` bytes and then stops reading
// for good; every later one reads everything. This box's send buffer is big
// enough to take a whole job, which is the Ariash case: the write returns at
// once and the bytes sit in the kernel while the printer takes none of them.
type tcpPrinterFake struct {
	ln      net.Listener
	mu      sync.Mutex
	streams [][]byte
	done    []chan struct{} // closed when connection i has read to EOF
	release chan struct{}
}

func newTCPPrinterFake(t *testing.T, stallAt int) *tcpPrinterFake {
	t.Helper()
	lc := net.ListenConfig{Control: sockBuf(syscall.SO_RCVBUF, 2048)}
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &tcpPrinterFake{ln: ln, release: make(chan struct{})}
	var wg sync.WaitGroup
	t.Cleanup(func() { close(f.release); ln.Close(); wg.Wait() })
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			f.mu.Lock()
			f.streams = append(f.streams, nil)
			doneCh := make(chan struct{})
			f.done = append(f.done, doneCh)
			f.mu.Unlock()
			wg.Add(1)
			go func(idx int, c net.Conn) {
				defer wg.Done()
				defer c.Close()
				buf := make([]byte, 1024)
				for got := 0; idx != 0 || got < stallAt; {
					want := buf
					if idx == 0 && stallAt-got < len(want) {
						want = buf[:stallAt-got]
					}
					n, err := c.Read(want)
					got += n
					f.mu.Lock()
					f.streams[idx] = append(f.streams[idx], want[:n]...)
					answer := bytes.HasSuffix(f.streams[idx], transport.DoneQuery)
					f.mu.Unlock()
					if err != nil {
						close(doneCh)
						return
					}
					if answer { // GS r 1: "printed, paper present"
						_, _ = c.Write([]byte{0x00})
					}
				}
				<-f.release // stopped: hold the connection, read nothing more
			}(i, c)
		}
	}()
	return f
}

func (f *tcpPrinterFake) addr() string { return f.ln.Addr().String() }

// stream returns what connection i read; for a connection that reads to the
// end it first waits for that end, since the daemon's send returns once the
// bytes are in this fake's socket buffer, before it has read them.
func (f *tcpPrinterFake) stream(i int) []byte {
	f.mu.Lock()
	var done chan struct{}
	if i > 0 && i < len(f.done) {
		done = f.done[i]
	}
	f.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if i >= len(f.streams) {
		return nil
	}
	return append([]byte(nil), f.streams[i]...)
}

func bigSendBuffer(t *testing.T, stall time.Duration) {
	t.Helper()
	oldDial, oldStall := transport.Dial, transport.StallTimeout
	transport.Dial = func(hostPort string, timeout time.Duration) (net.Conn, error) {
		d := net.Dialer{Timeout: timeout, Control: sockBuf(syscall.SO_SNDBUF, 1<<20)}
		return d.Dial("tcp", hostPort)
	}
	transport.StallTimeout = stall
	t.Cleanup(func() { transport.Dial, transport.StallTimeout = oldDial, oldStall })
}

func encodeJob(t *testing.T, png []byte, p api.Printer) *escpos.Job {
	t.Helper()
	img, _, err := image.Decode(bytes.NewReader(png))
	if err != nil {
		t.Fatal(err)
	}
	j, err := escpos.EncodeJob(img, escpos.Options{Width: p.WidthDots, Threshold: 128, BandHeight: 128, NoResample: true, CutMode: p.CutMode})
	if err != nil {
		t.Fatal(err)
	}
	return j
}

// The re-check's case: a 21,636-byte receipt goes wholly into this box's
// kernel, the printer takes 3,000 bytes and stops. That is NOT a print: once
// the printer has taken nothing for StallTimeout the job is given up, acked
// failed{partial} with what the printer acknowledged, and the next job goes
// out only behind the close-off.
func TestJobStuckInTheKernelIsClosedOffNotAckedPrinted(t *testing.T) {
	bigSendBuffer(t, 300*time.Millisecond)
	fp := newTCPPrinterFake(t, 3000)
	srv := apitest.New(t)
	printer := tcpPrinter("")
	printer.Address = fp.addr()
	b := newBridge(t, srv, printer)

	receipt, kitchen := makePNG(t, 576, 300), makePNG(t, 576, 60)
	s1, s2 := streamFor(t, receipt, printer), streamFor(t, kitchen, printer)
	if len(s1) != 21636 {
		t.Fatalf("fixture drifted: receipt is %d bytes", len(s1))
	}
	srv.Enqueue(api.Job{ID: "receipt", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, receipt)
	srv.Enqueue(api.Job{ID: "kitchen", Kind: api.KindKitchen, Printer: &printer, Dots: 576}, kitchen)
	_ = b.Tick(context.Background())
	_ = b.Tick(context.Background())
	b.WaitForPrinters()

	r := ackFor(t, srv, "receipt")
	if r.Status == api.StatusPrinted || r.FailureReason != api.FailPartial || r.Retryable {
		t.Fatalf("receipt: a job the printer did not take must never be acked printed; want failed{partial}, got %+v", r)
	}
	if r.BytesWritten < 3000 || r.BytesWritten >= len(s1) {
		t.Fatalf("receipt: want the printer-acknowledged count (>= 3000, < %d), got %d", len(s1), r.BytesWritten)
	}
	if !bytes.Equal(fp.stream(0), s1[:3000]) {
		t.Fatalf("the printer's first connection should hold the receipt's first 3000 bytes")
	}
	recovery := encodeJob(t, receipt, printer).Recovery(r.BytesWritten)
	if !bytes.HasSuffix(recovery, []byte{0x1d, 0x56, 0x00, 0x1b, 0x40}) || recovery[0] != 0 {
		t.Fatalf("recovery should be zeros ... cut, ESC @; got % x...", recovery[:8])
	}
	// The close-off is its own connection, wholly taken before the kitchen
	// ticket's connection (and its ESC @) is opened.
	assertStream(t, fp.stream(1), cat(recovery, gsR1))
	assertStream(t, fp.stream(2), cat(s2, gsR1))
	if k := ackFor(t, srv, "kitchen"); k.Status != api.StatusPrinted {
		t.Fatalf("kitchen: want printed behind the close-off, got %+v", k)
	}
}

// While one printer is stuck, the other printer on the box keeps printing.
func TestStuckPrinterDoesNotHoldUpTheOther(t *testing.T) {
	bigSendBuffer(t, 1500*time.Millisecond)
	old := DetachAfter
	DetachAfter = 100 * time.Millisecond
	t.Cleanup(func() { DetachAfter = old })

	stuck := newTCPPrinterFake(t, 3000)
	fine := newTCPPrinterFake(t, 1<<30)
	srv := apitest.New(t)
	kitchen := tcpPrinter("")
	kitchen.ID, kitchen.Name, kitchen.Address = "prn_kitchen", "Kitchen", stuck.addr()
	counter := tcpPrinter("")
	counter.Address = fine.addr()
	b := newBridge(t, srv, kitchen, counter)

	srv.Enqueue(api.Job{ID: "k", Kind: api.KindKitchen, Printer: &kitchen, Dots: 576}, makePNG(t, 576, 300))
	srv.Enqueue(api.Job{ID: "r", Kind: api.KindReceipt, Printer: &counter, Dots: 576}, makePNG(t, 576, 60))
	start := time.Now()
	_ = b.Tick(context.Background())
	_ = b.Tick(context.Background())
	took := time.Since(start)

	acks := srv.Acks()
	if len(acks) != 1 || acks[0].JobID != "r" || acks[0].Body.Status != api.StatusPrinted {
		t.Fatalf("the receipt must print while the kitchen printer is stuck (after %s); acks: %+v", took, acks)
	}
	b.WaitForPrinters()
	if k := ackFor(t, srv, "k"); k.FailureReason != api.FailPartial {
		t.Fatalf("kitchen: want failed{partial} once given up, got %+v", k)
	}
}

// At least MinJobGap between the end of one job and the next on one printer,
// even for a short job whose print-time estimate is far below it.
func TestMinimumGapBetweenJobsOnOnePrinter(t *testing.T) {
	newFakePrinter(t)
	srv := apitest.New(t)
	printer := tcpPrinter("")
	b := newBridge(t, srv, printer)
	var waits []time.Duration
	b.Wait = func(ctx context.Context, d time.Duration) error { waits = append(waits, d); return nil }
	srv.Enqueue(api.Job{ID: "a", Kind: api.KindKitchen, Printer: &printer, Dots: 576}, makePNG(t, 576, 60))
	srv.Enqueue(api.Job{ID: "b", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, makePNG(t, 576, 60))
	_ = b.Tick(context.Background())
	_ = b.Tick(context.Background())
	most := printSettle + 60*time.Second/DoneRowsPerSecond + MinJobGap // answered at once: 3.15 s
	if len(waits) != 1 || waits[0] < MinJobGap || waits[0] > most {
		t.Fatalf("want one wait of %s-%s before job b, got %v", MinJobGap, most, waits)
	}
}
