package bridge

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xyz/orderly-print-bridge/internal/api"
	"github.com/xyz/orderly-print-bridge/internal/api/apitest"
	"github.com/xyz/orderly-print-bridge/internal/transport"
)

// statusFake is a network printer on 127.0.0.1 that takes every job whole and
// then, to the GS r 1 after it, answers after printFor ("answer"), never
// answers ("silent"), or resets the connection ("reset").
type statusFake struct {
	ln      net.Listener
	mu      sync.Mutex
	streams [][]byte
	done    []chan struct{}
}

func newStatusFake(t *testing.T, reply string, printFor time.Duration) *statusFake {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &statusFake{ln: ln}
	var wg sync.WaitGroup
	t.Cleanup(func() { ln.Close(); wg.Wait() })
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			f.mu.Lock()
			idx := len(f.streams)
			f.streams = append(f.streams, nil)
			doneCh := make(chan struct{})
			f.done = append(f.done, doneCh)
			f.mu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer close(doneCh)
				defer c.Close()
				buf := make([]byte, 4096)
				for {
					n, err := c.Read(buf)
					f.mu.Lock()
					f.streams[idx] = append(f.streams[idx], buf[:n]...)
					asked := bytes.HasSuffix(f.streams[idx], transport.DoneQuery)
					f.mu.Unlock()
					if err != nil {
						return
					}
					if !asked {
						continue
					}
					switch reply {
					case "answer":
						time.Sleep(printFor)
						_, _ = c.Write([]byte{0x00})
					case "reset":
						_ = c.(*net.TCPConn).SetLinger(0)
						return
					}
				}
			}()
		}
	}()
	return f
}

func (f *statusFake) stream(t *testing.T, i int) []byte {
	t.Helper()
	f.mu.Lock()
	if i >= len(f.done) {
		f.mu.Unlock()
		t.Fatalf("connection %d was never opened (%d were)", i, len(f.done))
	}
	done := f.done[i]
	f.mu.Unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("connection %d never closed", i)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]byte(nil), f.streams[i]...)
}

// pairRun prints a kitchen ticket then a receipt on one printer behind fake,
// and returns how long the ticket's send took, the settle waits the bridge
// asked for before the receipt, and the log.
func pairRun(t *testing.T, fake *statusFake, pause time.Duration) (ticket time.Duration, waits []time.Duration, log string, b *Bridge, srv *apitest.Server, s1, s2 []byte) {
	t.Helper()
	srv = apitest.New(t)
	printer := tcpPrinter("")
	printer.Address = fake.ln.Addr().String()
	b = newBridge(t, srv, printer)
	b.DonePauseMin = pause
	var mu sync.Mutex
	var lines []string
	b.Logf = func(format string, args ...any) {
		mu.Lock()
		lines = append(lines, fmt.Sprintf(format, args...))
		mu.Unlock()
		t.Logf(format, args...)
	}
	b.Wait = func(ctx context.Context, d time.Duration) error { waits = append(waits, d); return ctx.Err() }

	kitchen, receipt := makePNG(t, 576, 60), makePNG(t, 576, 120)
	s1, s2 = streamFor(t, kitchen, printer), streamFor(t, receipt, printer)
	srv.Enqueue(api.Job{ID: "kitchen", Kind: api.KindKitchen, Printer: &printer, Dots: 576}, kitchen)
	srv.Enqueue(api.Job{ID: "receipt", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, receipt)
	start := time.Now()
	_ = b.Tick(context.Background())
	ticket = time.Since(start)
	_ = b.Tick(context.Background())
	b.WaitForPrinters()
	mu.Lock()
	log = strings.Join(lines, "\n")
	mu.Unlock()
	return
}

func assertPrintedWhole(t *testing.T, srv *apitest.Server, id string, n int) {
	t.Helper()
	if a := ackFor(t, srv, id); a.Status != api.StatusPrinted || a.BytesWritten != n {
		t.Fatalf("%s: want printed with %d bytes, got %+v", id, n, a)
	}
}

// A printer that answers GS r 1: the ticket's send ends with the answer (no
// long wait on the socket), but the receipt still waits the rest of the whole
// pause (DonePauseMin, less the 300 ms already spent) plus MinJobGap. An
// answer proves the command was reached, not that the paper has moved (Ariash,
// 1.2.2: answered at once, then 12 of 45 receipts joined to their tickets). The
// receipt goes without ESC @.
func TestStatusAnswerEndsTheJobWithoutTheLongPause(t *testing.T) {
	fake := newStatusFake(t, "answer", 300*time.Millisecond)
	ticket, waits, log, _, srv, s1, s2 := pairRun(t, fake, 6*time.Second)

	if ticket < 300*time.Millisecond || ticket > 3*time.Second {
		t.Fatalf("the ticket's send should last until the answer (~300 ms), not the 6 s fallback; took %s", ticket)
	}
	want := 6*time.Second - 300*time.Millisecond + MinJobGap // 8.2 s
	if len(waits) != 1 || waits[0] < want-200*time.Millisecond || waits[0] > want {
		t.Fatalf("want one wait of ~%s before the receipt, got %v", want, waits)
	}
	assertStream(t, fake.stream(t, 0), cat(s1, gsR1))
	assertStream(t, fake.stream(t, 1), cat(noInit(t, s2), gsR1))
	assertPrintedWhole(t, srv, "kitchen", len(s1))
	assertPrintedWhole(t, srv, "receipt", len(s2)-len(escInit))
	if !strings.Contains(log, "taken whole (status answered") {
		t.Fatalf("the log must say the print was confirmed:\n%s", log)
	}
}

// A printer that never answers: the ticket's send waits out the fallback
// pause, then the receipt goes MinJobGap later, and prints.
func TestNoStatusAnswerFallsBackToThePause(t *testing.T) {
	fake := newStatusFake(t, "silent", 0)
	const pause = 800 * time.Millisecond // above 0.5 s + 60 rows at 400 rows/s
	ticket, waits, log, _, srv, s1, s2 := pairRun(t, fake, pause)

	if ticket < pause {
		t.Fatalf("without an answer the ticket's send must wait the %s pause; took %s", pause, ticket)
	}
	if len(waits) != 1 || waits[0] < MinJobGap-300*time.Millisecond || waits[0] > MinJobGap+50*time.Millisecond {
		t.Fatalf("the pause was spent waiting for the answer, so the receipt waits MinJobGap more; got %v", waits)
	}
	assertStream(t, fake.stream(t, 0), cat(s1, gsR1))
	assertStream(t, fake.stream(t, 1), cat(noInit(t, s2), gsR1))
	assertPrintedWhole(t, srv, "kitchen", len(s1))
	assertPrintedWhole(t, srv, "receipt", len(s2)-len(escInit))
	if !strings.Contains(log, "no answer to the status request (no reply after") {
		t.Fatalf("the log must say the fallback pause was used:\n%s", log)
	}
}

// A long fallback pause: the send gives up on the answer at DoneAnswerMax (so
// the job is acked inside DetachAfter) and the rest of the pause is spent
// before the next job, so the total is the same.
func TestLongFallbackPauseIsSplitAtDoneAnswerMax(t *testing.T) {
	fake := newStatusFake(t, "silent", 0)
	ticket, waits, _, _, srv, s1, _ := pairRun(t, fake, DonePauseMin)

	if ticket < DoneAnswerMax || ticket > DoneAnswerMax+time.Second {
		t.Fatalf("the send should give up on the answer at %s; the ticket took %s", DoneAnswerMax, ticket)
	}
	rest := DonePauseMin - DoneAnswerMax + MinJobGap
	if len(waits) != 1 || waits[0] < rest-500*time.Millisecond || waits[0] > rest+50*time.Millisecond {
		t.Fatalf("want the rest of the pause plus MinJobGap (%s) before the receipt, got %v", rest, waits)
	}
	assertPrintedWhole(t, srv, "kitchen", len(s1))
}

// A printer that resets the connection instead of answering: every job byte
// was acknowledged, so the ticket is printed (not partial, no close-off before
// the receipt), and the receipt waits the whole fallback pause plus MinJobGap.
func TestResetInsteadOfAnAnswerIsPrintedAndPaused(t *testing.T) {
	fake := newStatusFake(t, "reset", 0)
	const pause = 800 * time.Millisecond
	ticket, waits, log, _, srv, s1, s2 := pairRun(t, fake, pause)

	if ticket > pause {
		t.Fatalf("a reset ends the wait at once; the ticket's send took %s", ticket)
	}
	if len(waits) != 1 || waits[0] < pause+MinJobGap-300*time.Millisecond || waits[0] > pause+MinJobGap {
		t.Fatalf("want the receipt held for the pause + MinJobGap (%s), got %v", pause+MinJobGap, waits)
	}
	assertStream(t, fake.stream(t, 0), cat(s1, gsR1))
	assertStream(t, fake.stream(t, 1), cat(noInit(t, s2), gsR1)) // no close-off bytes
	assertPrintedWhole(t, srv, "kitchen", len(s1))
	assertPrintedWhole(t, srv, "receipt", len(s2)-len(escInit))
	if !strings.Contains(log, "no answer to the status request (connection closed after") {
		t.Fatalf("the log must say the connection closed and the pause was used:\n%s", log)
	}
}

// The fallback pause: the print at 400 rows/s plus the settle, never under
// DonePauseMin.
func TestDonePause(t *testing.T) {
	for rows, want := range map[int]time.Duration{
		0:    6 * time.Second,
		1600: 6 * time.Second,                       // 0.5 + 4 s
		2200: 6 * time.Second,                       // 0.5 + 5.5 s
		4000: 10*time.Second + 500*time.Millisecond, // 0.5 + 10 s
	} {
		if got := (&Bridge{DonePauseMin: DonePauseMin}).donePause(rows); got != want {
			t.Errorf("donePause(%d) = %s, want %s", rows, got, want)
		}
	}
}

// A file: (or usb:) target sends no status request and keeps the 1.2.1
// estimate: MinJobGap, or 0.5 s + rows at 800 rows/s for a long job.
func TestNonTCPTargetKeepsTheOldEstimate(t *testing.T) {
	srv := apitest.New(t)
	printer, sinkPath := fileSink(t, 512)
	b := newBridge(t, srv, printer)
	var lines []string
	b.Logf = func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	var waits []time.Duration
	b.Wait = func(ctx context.Context, d time.Duration) error { waits = append(waits, d); return ctx.Err() }

	srv.Enqueue(api.Job{ID: "long", Kind: api.KindKitchen, Printer: &printer, Dots: 512}, makePNG(t, 512, 3200))
	srv.Enqueue(api.Job{ID: "short", Kind: api.KindReceipt, Printer: &printer, Dots: 512}, makePNG(t, 512, 60))
	_ = b.Tick(context.Background())
	_ = b.Tick(context.Background())
	b.WaitForPrinters()

	want := printSettle + 3200*time.Second/PrintRowsPerSecond // 4.5 s
	if len(waits) != 1 || waits[0] < want-500*time.Millisecond || waits[0] > want {
		t.Fatalf("want one wait of ~%s (0.5 s + 3200 rows at %d rows/s), got %v", want, PrintRowsPerSecond, waits)
	}
	if a := ackFor(t, srv, "short"); a.Status != api.StatusPrinted {
		t.Fatalf("short: want printed, got %+v", a)
	}
	if log := strings.Join(lines, "\n"); strings.Contains(log, "status") {
		t.Fatalf("a file target must not log a status request:\n%s", log)
	}
	sink, err := os.ReadFile(sinkPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.HasSuffix(sink, transport.DoneQuery) {
		t.Fatalf("a file target must not get GS r 1")
	}
}

// B1: a printer that answers at once (from its receive buffer, say) must not
// let the next job in under a long ticket. A 3,200-row job answered at once
// still holds the next job for 0.5 s + 3200 rows at 400 rows/s, then
// MinJobGap: never shorter than 1.2.1's estimate.
func TestImmediateAnswerNeverShortensTheLengthFloor(t *testing.T) {
	newFakePrinter(t) // answers GS r 1 as soon as it reads it
	srv := apitest.New(t)
	printer := tcpPrinter("")
	b := newBridge(t, srv, printer)
	var waits []time.Duration
	b.Wait = func(ctx context.Context, d time.Duration) error { waits = append(waits, d); return nil }
	srv.Enqueue(api.Job{ID: "long", Kind: api.KindKitchen, Printer: &printer, Dots: 576}, makePNG(t, 576, 3200))
	srv.Enqueue(api.Job{ID: "next", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, makePNG(t, 576, 60))
	_ = b.Tick(context.Background())
	_ = b.Tick(context.Background())
	b.WaitForPrinters()

	floor := printSettle + 3200*time.Second/DoneRowsPerSecond // 8.5 s
	old := max(MinJobGap, printSettle+3200*time.Second/PrintRowsPerSecond)
	if len(waits) != 1 || waits[0] < floor+MinJobGap-500*time.Millisecond || waits[0] > floor+MinJobGap {
		t.Fatalf("want one wait of ~%s (length floor + MinJobGap) before the next job, got %v", floor+MinJobGap, waits)
	}
	if waits[0] < old {
		t.Fatalf("the wait %s is shorter than 1.2.1's %s", waits[0], old)
	}
	if a := ackFor(t, srv, "next"); a.Status != api.StatusPrinted {
		t.Fatalf("next: want printed, got %+v", a)
	}
}

// fakeClock is a b.Now that b.Wait moves forward, so settles and retry waits
// cost no real time but still count against the time budgets.
type fakeClock struct {
	mu  sync.Mutex
	off time.Duration
}

func (c *fakeClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return time.Now().Add(c.off) }
func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.off += d
	c.mu.Unlock()
}

// A1: after StatusMissLimit unanswered requests a printer is asked no more;
// its jobs go straight to the fallback pause, and every StatusReprobeJobs-th
// job asks again.
func TestSilentPrinterIsAskedAgainOnlyEvery20thJob(t *testing.T) {
	fake := newStatusFake(t, "silent", 0)
	srv := apitest.New(t)
	printer := tcpPrinter("")
	printer.Address = fake.ln.Addr().String()
	b := newBridge(t, srv, printer)
	b.DonePauseMin = 100 * time.Millisecond
	var mu sync.Mutex
	var lines []string
	b.Logf = func(format string, args ...any) {
		mu.Lock()
		lines = append(lines, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	var waits []time.Duration
	b.Wait = func(ctx context.Context, d time.Duration) error { waits = append(waits, d); return ctx.Err() }

	const jobs = 2 + StatusReprobeJobs + 1 // two misses, 19 skipped, the re-ask, one more skipped
	png := makePNG(t, 576, 20)
	for i := 0; i < jobs; i++ {
		srv.Enqueue(api.Job{ID: fmt.Sprint("j", i), Kind: api.KindReceipt, Printer: &printer, Dots: 576}, png)
	}
	for i := 0; i < jobs; i++ {
		_ = b.Tick(context.Background())
	}
	b.WaitForPrinters()

	asked := map[int]bool{0: true, 1: true, 1 + StatusReprobeJobs: true}
	for i := 0; i < jobs; i++ {
		if got := bytes.HasSuffix(fake.stream(t, i), transport.DoneQuery); got != asked[i] {
			t.Fatalf("job %d: asked for status = %v, want %v", i, got, asked[i])
		}
		if a := ackFor(t, srv, fmt.Sprint("j", i)); a.Status != api.StatusPrinted {
			t.Fatalf("job %d: want printed, got %+v", i, a)
		}
	}
	// A skipped job still waits the whole fallback pause before the next.
	pause := b.donePause(20) + MinJobGap
	if w := waits[3]; w < pause-50*time.Millisecond || w > pause {
		t.Fatalf("after a skipped job want a wait of %s, got %s", pause, w)
	}
	mu.Lock()
	log := strings.Join(lines, "\n")
	mu.Unlock()
	if strings.Count(log, "unanswered; skipping it") != 1 || !strings.Contains(log, "status request skipped") {
		t.Fatalf("the switch must be logged once, and the skipped jobs logged:\n%s", log)
	}
}

// A1: a quiet printer is also asked again on the first job 10 minutes after it
// was last asked, and one that answers then is asked after every job again.
func TestQuietPrinterIsAskedAgainAfterTenMinutes(t *testing.T) {
	fp := newFakePrinter(t) // answers
	srv := apitest.New(t)
	printer := tcpPrinter("")
	b := newBridge(t, srv, printer)
	clock := &fakeClock{}
	b.Now = clock.now
	var lines []string
	b.Logf = func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	l := b.line(printer.Target())
	l.misses, l.quiet, l.lastProbe = StatusMissLimit, true, clock.now()

	png := makePNG(t, 576, 20)
	srv.Enqueue(api.Job{ID: "skipped", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, png)
	_ = b.Tick(context.Background())
	clock.advance(StatusReprobeEvery)
	srv.Enqueue(api.Job{ID: "asked", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, png)
	_ = b.Tick(context.Background())
	srv.Enqueue(api.Job{ID: "back", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, png)
	_ = b.Tick(context.Background())

	s := streamFor(t, png, printer)
	// "asked" comes 10 minutes after the last job, so it carries ESC @ again
	// (InitAfterIdle); "back" follows it closely and does not.
	assertStream(t, fp.bytes(), cat(s, s, gsR1, noInit(t, s), gsR1))
	if l.quiet || !strings.Contains(strings.Join(lines, "\n"), "answers the status request again") {
		t.Fatalf("an answer on the re-ask must end the quiet state and be logged (quiet=%v):\n%s", l.quiet, strings.Join(lines, "\n"))
	}
}

// A2: the dial-retry budget counts from after the settle. Behind a 1600-row
// job (a 7 s settle) the receipt's dial is refused four times; the retries
// after 1, 2, 4 and 8 s fit the 20 s budget only if the settle is not in it.
func TestDialRetryBudgetStartsAfterTheSettle(t *testing.T) {
	fp := newFakePrinter(t)
	for i := 1; i <= len(DialRetry); i++ {
		fp.refuse[i] = true
	}
	srv := apitest.New(t)
	printer := tcpPrinter("")
	b := newBridge(t, srv, printer)
	clock := &fakeClock{}
	b.Now = clock.now
	var waits []time.Duration
	b.Wait = func(ctx context.Context, d time.Duration) error {
		waits = append(waits, d)
		clock.advance(d)
		return ctx.Err()
	}
	srv.Enqueue(api.Job{ID: "long", Kind: api.KindKitchen, Printer: &printer, Dots: 576}, makePNG(t, 576, 1600))
	srv.Enqueue(api.Job{ID: "receipt", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, makePNG(t, 576, 60))
	_ = b.Tick(context.Background())
	_ = b.Tick(context.Background())
	b.WaitForPrinters()

	if len(waits) != 1+len(DialRetry) || waits[0] < 6*time.Second {
		t.Fatalf("want a ~7 s settle then the %d retry waits, got %v", len(DialRetry), waits)
	}
	if a := ackFor(t, srv, "receipt"); a.Status != api.StatusPrinted {
		t.Fatalf("receipt: the 8 s retry must still fit after the settle; got %+v", a)
	}
}
