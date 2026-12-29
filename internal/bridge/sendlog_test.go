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
)

// One "tcp send:" log line per tcp:// send that reached the printer: none for
// a dial that failed, none for a file: printer.
func TestOneTCPSendLogLinePerConnectedSend(t *testing.T) {
	fp := newFakePrinter(t)
	fp.refuse[0] = true // the first dial fails, the retry connects
	srv := apitest.New(t)
	printer := tcpPrinter("")
	sink, _ := fileSink(t, 576)
	b := newBridge(t, srv, printer, sink)
	var (
		mu    sync.Mutex
		lines []string
	)
	b.Logf = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	b.Wait = func(ctx context.Context, d time.Duration) error { return ctx.Err() }

	srv.Enqueue(api.Job{ID: "net", Kind: api.KindKitchen, Printer: &printer, Dots: 576}, makePNG(t, 576, 60))
	srv.Enqueue(api.Job{ID: "file", Kind: api.KindReceipt, Printer: &sink, Dots: 576}, makePNG(t, 576, 60))
	_ = b.Tick(context.Background())
	_ = b.Tick(context.Background())
	b.WaitForPrinters()

	if a := ackFor(t, srv, "net"); a.Status != api.StatusPrinted {
		t.Fatalf("net: want printed, got %+v", a)
	}
	if a := ackFor(t, srv, "file"); a.Status != api.StatusPrinted {
		t.Fatalf("file: want printed, got %+v", a)
	}
	fp.mu.Lock()
	dials := fp.dials
	fp.mu.Unlock()
	if dials != 2 {
		t.Fatalf("want a refused dial and a connected one, got %d dials", dials)
	}
	mu.Lock()
	defer mu.Unlock()
	var sends []string
	for _, l := range lines {
		if strings.Contains(l, "tcp send:") {
			sends = append(sends, l)
		}
	}
	if len(sends) != 1 || !strings.HasPrefix(sends[0], "printer "+printer.Name+": tcp send: took=") {
		t.Fatalf("want exactly one tcp send line for the connected attempt, got %d:\n%s", len(sends), strings.Join(lines, "\n"))
	}
}
