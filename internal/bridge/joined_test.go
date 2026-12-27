package bridge

import (
	"context"
	"sync"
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

// A send that reached the printer with zero bytes (it may have rebooted)
// means the retry, and the job after it, starts from ESC @ again.
func TestEscInitReturnsAfterAFailedSend(t *testing.T) {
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
	assertStream(t, fp.bytes(), cat(s, gsR1, s, gsR1, noInit(t, s), gsR1))
	assertPrintedWhole(t, srv, "b", len(s))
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
