package bridge

import (
	"context"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xyz/orderly-print-bridge/internal/api"
	"github.com/xyz/orderly-print-bridge/internal/api/apitest"
	"github.com/xyz/orderly-print-bridge/internal/transport"
)

// Ariash, 26 Dec 2026 (1.2.2): the ticket was reported finished 1.4-1.8 s in
// (the printer answered GS r 1, likely before the paper had moved), and the
// receipt dialled soon after came out joined to it with no cut (12 of 45
// pairs). With a printer
// that answers at once and the production 6 s floor, the receipt's send must
// start no sooner than the whole pause plus MinJobGap after the ticket's send
// ended, on the bridge's own clock.
func TestImmediateAnswerStillHoldsTheNextJobForTheWholePause(t *testing.T) {
	newFakePrinter(t) // answers GS r 1 as soon as it reads it
	srv := apitest.New(t)
	printer := tcpPrinter("")
	b := newBridge(t, srv, printer)
	b.DonePauseMin = DonePauseMin
	clock := &fakeClock{}
	b.Now = clock.now
	b.Wait = func(ctx context.Context, d time.Duration) error { clock.advance(d); return ctx.Err() }

	var mu sync.Mutex
	var starts, ends []time.Time
	b.Send = func(ctx context.Context, target string, wait time.Duration, parts ...[]byte) (transport.Sent, error) {
		mu.Lock()
		starts = append(starts, clock.now())
		mu.Unlock()
		s, err := transport.SendConfirmed(ctx, target, wait, parts...)
		mu.Lock()
		ends = append(ends, clock.now())
		mu.Unlock()
		return s, err
	}

	srv.Enqueue(api.Job{ID: "kitchen", Kind: api.KindKitchen, Printer: &printer, Dots: 576}, makePNG(t, 576, 60))
	srv.Enqueue(api.Job{ID: "receipt", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, makePNG(t, 576, 120))
	_ = b.Tick(context.Background())
	_ = b.Tick(context.Background())
	b.WaitForPrinters()

	if len(starts) != 2 {
		t.Fatalf("want two sends, got %d", len(starts))
	}
	gap := starts[1].Sub(ends[0])
	if want := DonePauseMin + MinJobGap - 100*time.Millisecond; gap < want {
		t.Fatalf("the receipt was sent %s after the ticket's send ended; an immediate answer must still hold it ~%s",
			gap, DonePauseMin+MinJobGap)
	}
	if a := ackFor(t, srv, "receipt"); a.Status != api.StatusPrinted {
		t.Fatalf("receipt: want printed, got %+v", a)
	}
}

// ESC @ goes only on the first job; a job that follows a job that went
// through whole starts straight with its alignment and raster.
func TestEscInitOnlyOnTheFirstJob(t *testing.T) {
	fp := newFakePrinter(t)
	srv := apitest.New(t)
	printer := tcpPrinter("")
	b := newBridge(t, srv, printer)

	png := makePNG(t, 576, 20)
	for _, id := range []string{"a", "b", "c"} {
		srv.Enqueue(api.Job{ID: id, Kind: api.KindReceipt, Printer: &printer, Dots: 576}, png)
	}
	for range 3 {
		_ = b.Tick(context.Background())
	}
	b.WaitForPrinters()

	s := streamFor(t, png, printer)
	assertStream(t, fp.bytes(), cat(s, gsR1, noInit(t, s), gsR1, noInit(t, s), gsR1))
	assertPrintedWhole(t, srv, "a", len(s))
	assertPrintedWhole(t, srv, "b", len(s)-len(escInit))
	assertPrintedWhole(t, srv, "c", len(s)-len(escInit))
}

// A send that reached the printer with zero bytes right behind the previous
// job keeps leaving ESC @ out on its retry: the printer may still be working
// on that job, and a reset then is what joins two jobs. The retry starts with
// the re-cut instead (printerLine.recut; recut_test.go).
func TestZeroByteRetryBehindAJobCarriesNoReset(t *testing.T) {
	fp := newFakePrinter(t)
	srv := apitest.New(t)
	printer := tcpPrinter("")
	b := newBridge(t, srv, printer)
	fp.refuse[1] = true // job b's first dial

	png := makePNG(t, 576, 20)
	for _, id := range []string{"a", "b", "c"} {
		srv.Enqueue(api.Job{ID: id, Kind: api.KindReceipt, Printer: &printer, Dots: 576}, png)
	}
	for range 3 {
		_ = b.Tick(context.Background())
	}
	b.WaitForPrinters()

	s := streamFor(t, png, printer)
	assertStream(t, fp.bytes(), cat(s, gsR1, trailerFor(""), noInit(t, s), gsR1, noInit(t, s), gsR1))
	assertPrintedWhole(t, srv, "b", len(s)-len(escInit))
}

// ready expires: a job that starts InitAfterIdle or more after the previous
// job's pause ended is not back-to-back and carries ESC @ again; one just
// inside it does not.
func TestEscInitReturnsAfterTheLineWasIdle(t *testing.T) {
	fp := newFakePrinter(t)
	srv := apitest.New(t)
	printer := tcpPrinter("")
	b := newBridge(t, srv, printer)
	clock := &fakeClock{}
	b.Now = clock.now
	b.Wait = func(ctx context.Context, d time.Duration) error { clock.advance(d); return ctx.Err() }

	png := makePNG(t, 576, 20)
	run := func(id string) {
		srv.Enqueue(api.Job{ID: id, Kind: api.KindReceipt, Printer: &printer, Dots: 576}, png)
		_ = b.Tick(context.Background())
		b.WaitForPrinters()
	}
	l := b.line(printer.Target())
	run("first")
	clock.advance(l.busyUntil.Sub(clock.now()) + InitAfterIdle - time.Second)
	run("close") // 29 s idle: still back-to-back
	clock.advance(l.busyUntil.Sub(clock.now()) + InitAfterIdle)
	run("idle") // 30 s idle: the reset again

	s := streamFor(t, png, printer)
	assertStream(t, fp.bytes(), cat(s, gsR1, noInit(t, s), gsR1, s, gsR1))
}

// The sweep neither dials nor asks `GS I` a printer inside the pause after its
// last job: a connection then is a connection the printer serves mid-print.
func TestSweepKeepsOutOfThePauseAfterAJob(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var accepted atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			c.Close()
		}
	}()
	srv := apitest.New(t)
	b := newBridge(t, srv)
	var probes int
	b.Probe = func(string, []byte) ([]byte, error) { probes++; return nil, nil }
	addr := ln.Addr().String()
	l := b.line("tcp://" + addr)
	l.busyUntil = time.Now().Add(time.Minute)

	if err := b.sweepDial(context.Background(), addr); err != nil {
		t.Fatal(err)
	}
	if _, err := b.sweepProbe("tcp://"+addr, []byte{0x1d, 0x49, 0x01}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if accepted.Load() != 0 || probes != 0 {
		t.Fatalf("inside the pause the sweep must not dial (%d) or probe (%d)", accepted.Load(), probes)
	}

	l.busyUntil = time.Time{}
	if err := b.sweepDial(context.Background(), addr); err != nil {
		t.Fatal(err)
	}
	_, _ = b.sweepProbe("tcp://"+addr, []byte{0x1d, 0x49, 0x01})
	deadline := time.Now().Add(2 * time.Second)
	for accepted.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if accepted.Load() != 1 || probes != 1 {
		t.Fatalf("after the pause the sweep dials and probes as before; got %d dial(s), %d probe(s)", accepted.Load(), probes)
	}
}

// A burst of 12 jobs on one printer, each with the production 6 s pause, all
// claimed at once: the later ones wait up to ~95 s from their claim, far over
// HoldLimit, but nearly all of it is the bridge's own pause, so none is handed
// back `offline` (each hand-back spends one of the server's attempts). The ack
// budget is raised so holdCap (3/4 of it) does not cut in.
func TestBurstBehindPausesIsNotHandedBack(t *testing.T) {
	newFakePrinter(t) // answers GS r 1 at once
	srv := apitest.New(t)
	printer := tcpPrinter("")
	b := newBridge(t, srv, printer)
	b.DonePauseMin = DonePauseMin
	b.AckTimeout = 10 * time.Minute
	clock := &fakeClock{}
	b.Now = clock.now
	b.Wait = func(ctx context.Context, d time.Duration) error { clock.advance(d); return ctx.Err() }
	oldDetach := DetachAfter
	DetachAfter = 10 * time.Millisecond
	t.Cleanup(func() { DetachAfter = oldDetach })

	const n = 12
	png := makePNG(t, 576, 60)
	for i := range n {
		srv.Enqueue(api.Job{ID: fmt.Sprintf("j%02d", i), Kind: api.KindReceipt, Printer: &printer, Dots: 576}, png)
	}
	for range n {
		_ = b.Tick(context.Background())
	}
	b.WaitForPrinters()

	if total := clock.off; total < 8*time.Second*(n-1) {
		t.Fatalf("the burst should span ~%s of bridge pauses, spanned %s", 8500*time.Millisecond*(n-1), total)
	}
	for i := range n {
		if a := ackFor(t, srv, fmt.Sprintf("j%02d", i)); a.Status != api.StatusPrinted {
			t.Fatalf("job %d: want printed, got %+v", i, a)
		}
	}
}

// A partial write on a job sent without ESC @ is closed off against the bytes
// that job really sent, and the job after the close-off starts from ESC @.
func TestPartialWriteOnAJobWithoutInitIsClosedOffAtItsOwnOffset(t *testing.T) {
	fp := newFakePrinter(t)
	srv := apitest.New(t)
	printer := tcpPrinter("")
	b := newBridge(t, srv, printer)

	first, receipt, kitchen := makePNG(t, 576, 20), makePNG(t, 576, 300), makePNG(t, 576, 60)
	s0, s1, s2 := streamFor(t, first, printer), streamFor(t, receipt, printer), streamFor(t, kitchen, printer)
	sent1 := noInit(t, s1)
	stall := gPrefix - len(escInit) + gBandLen + 8 + 1000 // 1000 bytes into band 2's data
	fp.stalls[1] = stall

	srv.Enqueue(api.Job{ID: "first", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, first)
	srv.Enqueue(api.Job{ID: "receipt", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, receipt)
	srv.Enqueue(api.Job{ID: "kitchen", Kind: api.KindKitchen, Printer: &printer, Dots: 576}, kitchen)
	for range 3 {
		_ = b.Tick(context.Background())
	}
	b.WaitForPrinters()

	recovery := cat(zeros(gBandLen-8-1000), zeros(gBandLen), trailerFor(""), escInit)
	assertStream(t, fp.bytes(), cat(s0, gsR1, sent1[:stall], recovery, gsR1, s2, gsR1))
	assertPartial(t, srv, "receipt", stall)
	assertPrintedWhole(t, srv, "kitchen", len(s2))
}

// Jobs queued on one printer print in the order they were claimed: each waiter
// stays in one blocking send on the slot, so none rejoins the queue behind
// later ones while it waits.
func TestQueuedJobsPrintInClaimOrder(t *testing.T) {
	newFakePrinter(t)
	srv := apitest.New(t)
	printer := tcpPrinter("")
	b := newBridge(t, srv, printer)
	b.DonePauseMin = DonePauseMin
	clock := &fakeClock{}
	b.Now = clock.now
	// The pause takes a little real time too, so later jobs really queue up
	// behind it while the watcher ticks.
	b.Wait = func(ctx context.Context, d time.Duration) error {
		clock.advance(d)
		time.Sleep(3 * holdTick)
		return ctx.Err()
	}
	oldDetach := DetachAfter
	DetachAfter = 20 * time.Millisecond
	t.Cleanup(func() { DetachAfter = oldDetach })

	const n = 8
	var mu sync.Mutex
	var order []int
	b.Send = func(ctx context.Context, target string, wait time.Duration, parts ...[]byte) (transport.Sent, error) {
		mu.Lock()
		order = append(order, len(parts[0]))
		mu.Unlock()
		return transport.SendConfirmed(ctx, target, wait, parts...)
	}
	want := make([]int, n)
	for i := range n {
		png := makePNG(t, 576, 20+i) // a distinct length per job
		want[i] = len(streamFor(t, png, printer)) - len(trailerFor(""))
		srv.Enqueue(api.Job{ID: fmt.Sprintf("j%d", i), Kind: api.KindReceipt, Printer: &printer, Dots: 576}, png)
	}
	for range n {
		_ = b.Tick(context.Background())
	}
	b.WaitForPrinters()

	if len(order) != n {
		t.Fatalf("want %d sends, got %d", n, len(order))
	}
	for i := range n {
		w := want[i]
		if i > 0 {
			w -= len(escInit) // back-to-back: no ESC @
		}
		if order[i] != w {
			t.Fatalf("send %d was %d image bytes, want %d (job j%d): jobs printed out of claim order %v", i, order[i], w, i, order)
		}
	}
}

// holdCap at the default ack budget: a job that waits behind nothing but the
// bridge's own pauses is still handed back once 75 s (3/4 of 100 s) have
// passed since its claim, so a late slot leaves time to send and be acked.
func TestHoldCapAtTheDefaultAckBudget(t *testing.T) {
	srv := apitest.New(t)
	printer := tcpPrinter("")
	b := newBridge(t, srv, printer)
	if b.AckTimeout != DefaultAckTimeout || holdCap(b.AckTimeout) != 75*time.Second {
		t.Fatalf("holdCap(%s) = %s, want 75s", b.AckTimeout, holdCap(b.AckTimeout))
	}
	clock := &fakeClock{}
	b.Now = clock.now
	l := b.line(printer.Target())
	l.slot <- struct{}{} // another job holds the line...
	l.pmu.Lock()
	l.pauseFrom = clock.now() // ...and is in the bridge's pause
	l.pmu.Unlock()

	claimed := clock.now()
	type res struct {
		held bool
		err  error
	}
	got := make(chan res, 1)
	go func() {
		held, err := b.takeSlot(context.Background(), l, claimed)
		got <- res{held, err}
	}()
	time.Sleep(holdTick)            // let the waiter start counting before time moves
	clock.advance(74 * time.Second) // all pause: under HoldLimit's count, under the cap
	select {
	case r := <-got:
		t.Fatalf("handed back at 74 s of pause: %+v", r)
	case <-time.After(3 * holdTick):
	}
	clock.advance(2 * time.Second) // 76 s since the claim
	select {
	case r := <-got:
		if r.held || r.err != nil {
			t.Fatalf("want handed back (not held, no error) past holdCap, got %+v", r)
		}
	case <-time.After(5 * holdTick):
		t.Fatal("not handed back 76 s after the claim")
	}
}
