package bridge

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xyz/orderly-print-bridge/internal/api"
	"github.com/xyz/orderly-print-bridge/internal/api/apitest"
	"github.com/xyz/orderly-print-bridge/internal/escpos"
)

// Ariash Diyar, 28 Dec 2026 (1.2.3): every joined ticket+receipt pair had its
// receipt end 19 s after the ticket, against 10 s for a normal pair: one 8 s
// dial timeout plus the 1 s retry wait. The printer was still busy with the
// ticket, whose feed and cut were lost. A zero-byte attempt behind a finished
// job therefore makes the next send start with the job's own feed and cut.

// captureLog swaps b.Logf for one that also keeps the lines.
func captureLog(t *testing.T, b *Bridge) func() string {
	var mu sync.Mutex
	var lines []string
	b.Logf = func(format string, args ...any) {
		line := fmt.Sprintf(format, args...)
		mu.Lock()
		lines = append(lines, line)
		mu.Unlock()
		t.Log(line)
	}
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(lines, "\n")
	}
}

const (
	logRetry = "connection attempt 1 reached nothing"
	logRecut = "sent a feed and cut ahead of this job"
)

// A failed attempt right behind a job: the retry starts with a feed and the
// printer's own cut (here partial), then the job without ESC @; the job after
// it gets no prefix, jobs print in claim order, and the retry and the re-cut
// are logged once each.
func TestFailedAttemptBehindAJobGivesARecutPrefix(t *testing.T) {
	fp := newFakePrinter(t)
	srv := apitest.New(t)
	printer := tcpPrinter(escpos.CutPartial)
	b := newBridge(t, srv, printer)
	logs := captureLog(t, b)
	fp.refuse[1] = true // the receipt's first dial, right behind the ticket

	ticket, receipt, next := makePNG(t, 576, 40), makePNG(t, 576, 20), makePNG(t, 576, 30)
	srv.Enqueue(api.Job{ID: "ticket", Kind: api.KindKitchen, Printer: &printer, Dots: 576}, ticket)
	srv.Enqueue(api.Job{ID: "receipt", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, receipt)
	srv.Enqueue(api.Job{ID: "next", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, next)
	for range 3 {
		_ = b.Tick(context.Background())
	}
	b.WaitForPrinters()

	st, sr, sn := streamFor(t, ticket, printer), streamFor(t, receipt, printer), streamFor(t, next, printer)
	recut := trailerFor(escpos.CutPartial)
	assertStream(t, fp.bytes(), cat(st, gsR1, recut, noInit(t, sr), gsR1, noInit(t, sn), gsR1))
	assertPrintedWhole(t, srv, "ticket", len(st))
	assertPrintedWhole(t, srv, "receipt", len(sr)-len(escInit)) // the re-cut is not the job's
	assertPrintedWhole(t, srv, "next", len(sn)-len(escInit))
	if l := b.line(printer.Target()); l.recut {
		t.Fatal("the re-cut was delivered; it must no longer be owed")
	}
	log := logs()
	if strings.Count(log, logRetry) != 1 || strings.Count(log, logRecut) != 1 {
		t.Fatalf("want one retry line and one re-cut line, got:\n%s", log)
	}
}

// A normal pair (no failed attempt) gets no prefix and no re-cut line.
func TestNormalPairGetsNoRecut(t *testing.T) {
	fp := newFakePrinter(t)
	srv := apitest.New(t)
	printer := tcpPrinter("")
	b := newBridge(t, srv, printer)
	logs := captureLog(t, b)

	ticket, receipt := makePNG(t, 576, 40), makePNG(t, 576, 20)
	srv.Enqueue(api.Job{ID: "ticket", Kind: api.KindKitchen, Printer: &printer, Dots: 576}, ticket)
	srv.Enqueue(api.Job{ID: "receipt", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, receipt)
	for range 2 {
		_ = b.Tick(context.Background())
	}
	b.WaitForPrinters()

	st, sr := streamFor(t, ticket, printer), streamFor(t, receipt, printer)
	assertStream(t, fp.bytes(), cat(st, gsR1, noInit(t, sr), gsR1))
	if log := logs(); strings.Contains(log, logRecut) || strings.Contains(log, "reached nothing") {
		t.Fatalf("a normal pair must log no retry and no re-cut:\n%s", log)
	}
}

// The first job after the daemon starts has nothing behind it: a failed
// attempt there is retried without a prefix.
func TestFailedAttemptOnTheFirstJobGivesNoRecut(t *testing.T) {
	fp := newFakePrinter(t)
	srv := apitest.New(t)
	printer := tcpPrinter("")
	b := newBridge(t, srv, printer)
	logs := captureLog(t, b)
	fp.refuse[0] = true

	png := makePNG(t, 576, 20)
	srv.Enqueue(api.Job{ID: "first", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, png)
	_ = b.Tick(context.Background())
	b.WaitForPrinters()

	s := streamFor(t, png, printer)
	assertStream(t, fp.bytes(), cat(s, gsR1))
	log := logs()
	if strings.Contains(log, logRecut) || !strings.Contains(log, logRetry) {
		t.Fatalf("want the retry logged and no re-cut:\n%s", log)
	}
}

// A failed attempt after InitAfterIdle of the line sitting idle is not behind
// a job: the retry carries ESC @ and no prefix.
func TestFailedAttemptAfterIdleGivesNoRecut(t *testing.T) {
	fp := newFakePrinter(t)
	srv := apitest.New(t)
	printer := tcpPrinter("")
	b := newBridge(t, srv, printer)
	clock := &fakeClock{}
	b.Now = clock.now
	b.Wait = func(ctx context.Context, d time.Duration) error { clock.advance(d); return ctx.Err() }
	fp.refuse[1] = true

	png := makePNG(t, 576, 20)
	l := b.line(printer.Target())
	srv.Enqueue(api.Job{ID: "first", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, png)
	_ = b.Tick(context.Background())
	b.WaitForPrinters()
	clock.advance(l.busyUntil.Sub(clock.now()) + InitAfterIdle)
	srv.Enqueue(api.Job{ID: "idle", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, png)
	_ = b.Tick(context.Background())
	b.WaitForPrinters()

	s := streamFor(t, png, printer)
	assertStream(t, fp.bytes(), cat(s, gsR1, s, gsR1))
	if l.recut {
		t.Fatal("no re-cut may be owed after an idle spell")
	}
}

// Every attempt of the job behind the ticket fails: it acks offline, the
// re-cut stays owed, and the next job carries it.
func TestRecutSurvivesAJobThatNeverGotThrough(t *testing.T) {
	fp := newFakePrinter(t)
	for i := 1; i <= 1+len(DialRetry); i++ {
		fp.refuse[i] = true
	}
	srv := apitest.New(t)
	printer := tcpPrinter("")
	b := newBridge(t, srv, printer)

	ticket, receipt := makePNG(t, 576, 40), makePNG(t, 576, 20)
	srv.Enqueue(api.Job{ID: "ticket", Kind: api.KindKitchen, Printer: &printer, Dots: 576}, ticket)
	srv.Enqueue(api.Job{ID: "lost", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, receipt)
	srv.Enqueue(api.Job{ID: "receipt", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, receipt)
	for range 3 {
		_ = b.Tick(context.Background())
	}
	b.WaitForPrinters()

	if a := ackFor(t, srv, "lost"); a.FailureReason != api.FailOffline || !a.Retryable || a.BytesWritten != 0 {
		t.Fatalf("lost: want retryable offline with 0 bytes, got %+v", a)
	}
	st, sr := streamFor(t, ticket, printer), streamFor(t, receipt, printer)
	assertStream(t, fp.bytes(), cat(st, gsR1, trailerFor(""), noInit(t, sr), gsR1))
	assertPrintedWhole(t, srv, "receipt", len(sr)-len(escInit))
}

// The printer stops reading inside the re-cut: none of the job arrived, so it
// acks retryable offline with zero bytes (never terminal), and the next job
// sends the whole re-cut again, then starts from ESC @.
func TestStallInsideTheRecutIsRetryableAndTheRecutStaysOwed(t *testing.T) {
	fp := newFakePrinter(t)
	srv := apitest.New(t)
	printer := tcpPrinter("")
	b := newBridge(t, srv, printer)
	fp.refuse[1] = true
	fp.stalls[2] = 3 // three bytes of the feed, then nothing

	ticket, receipt := makePNG(t, 576, 40), makePNG(t, 576, 20)
	srv.Enqueue(api.Job{ID: "ticket", Kind: api.KindKitchen, Printer: &printer, Dots: 576}, ticket)
	srv.Enqueue(api.Job{ID: "held", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, receipt)
	srv.Enqueue(api.Job{ID: "receipt", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, receipt)
	for range 3 {
		_ = b.Tick(context.Background())
	}
	b.WaitForPrinters()

	if a := ackFor(t, srv, "held"); a.FailureReason != api.FailOffline || !a.Retryable || a.BytesWritten != 0 {
		t.Fatalf("held: only the re-cut reached the printer; want retryable offline with 0 bytes, got %+v", a)
	}
	st, sr := streamFor(t, ticket, printer), streamFor(t, receipt, printer)
	recut := trailerFor("")
	assertStream(t, fp.bytes(), cat(st, gsR1, recut[:3], recut, sr, gsR1))
	assertPrintedWhole(t, srv, "receipt", len(sr))
}

// A stall inside the image after a whole re-cut: the partial count and the
// close-off are the job's own, the re-cut's bytes taken off.
func TestStallAfterTheRecutIsClosedOffAtTheJobsOwnOffset(t *testing.T) {
	fp := newFakePrinter(t)
	srv := apitest.New(t)
	printer := tcpPrinter("")
	b := newBridge(t, srv, printer)
	fp.refuse[1] = true
	recut := trailerFor("")
	into := gPrefix - len(escInit) + 8 + 500 // 500 bytes into band 1's data
	fp.stalls[2] = len(recut) + into

	ticket, receipt, next := makePNG(t, 576, 40), makePNG(t, 576, 300), makePNG(t, 576, 20)
	srv.Enqueue(api.Job{ID: "ticket", Kind: api.KindKitchen, Printer: &printer, Dots: 576}, ticket)
	srv.Enqueue(api.Job{ID: "receipt", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, receipt)
	srv.Enqueue(api.Job{ID: "next", Kind: api.KindReceipt, Printer: &printer, Dots: 576}, next)
	for range 3 {
		_ = b.Tick(context.Background())
	}
	b.WaitForPrinters()

	st, sr, sn := streamFor(t, ticket, printer), streamFor(t, receipt, printer), streamFor(t, next, printer)
	recovery := cat(zeros(gRowB*128-500), zeros(gBandLen), trailerFor(""), escInit)
	assertStream(t, fp.bytes(), cat(st, gsR1, recut, noInit(t, sr)[:into], recovery, gsR1, sn, gsR1))
	assertPartial(t, srv, "receipt", into)
	assertPrintedWhole(t, srv, "next", len(sn))
}
