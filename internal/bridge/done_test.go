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

// A printer that answers GS r 1 once it has printed: the ticket's send ends
// with the answer (no long pause), and the receipt follows MinJobGap later.
func TestStatusAnswerEndsTheJobWithoutTheLongPause(t *testing.T) {
	fake := newStatusFake(t, "answer", 300*time.Millisecond)
	ticket, waits, log, _, srv, s1, s2 := pairRun(t, fake, 6*time.Second)

	if ticket < 300*time.Millisecond || ticket > 3*time.Second {
		t.Fatalf("the ticket's send should last until the answer (~300 ms), not the 6 s fallback; took %s", ticket)
	}
	if len(waits) != 1 || waits[0] < MinJobGap-500*time.Millisecond || waits[0] > MinJobGap {
		t.Fatalf("want one wait of MinJobGap before the receipt, got %v", waits)
	}
	assertStream(t, fake.stream(t, 0), cat(s1, gsR1))
	assertStream(t, fake.stream(t, 1), cat(s2, gsR1))
	assertPrintedWhole(t, srv, "kitchen", len(s1))
	assertPrintedWhole(t, srv, "receipt", len(s2))
	if !strings.Contains(log, "finished printing (status answered") {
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
	assertStream(t, fake.stream(t, 1), cat(s2, gsR1))
	assertPrintedWhole(t, srv, "kitchen", len(s1))
	assertPrintedWhole(t, srv, "receipt", len(s2))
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
	assertStream(t, fake.stream(t, 1), cat(s2, gsR1)) // no close-off bytes
	assertPrintedWhole(t, srv, "kitchen", len(s1))
	assertPrintedWhole(t, srv, "receipt", len(s2))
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
