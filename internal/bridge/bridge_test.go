package bridge

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xyz/orderly-print-bridge/internal/api"
	"github.com/xyz/orderly-print-bridge/internal/api/apitest"
	"github.com/xyz/orderly-print-bridge/internal/config"
	"github.com/xyz/orderly-print-bridge/internal/discover"
	"github.com/xyz/orderly-print-bridge/internal/escpos"
	"github.com/xyz/orderly-print-bridge/internal/secret"
	"github.com/xyz/orderly-print-bridge/internal/transport"
)

// makePNG renders a receipt-shaped test artifact: white paper with a solid
// black block on the left half, so the round-trip can prove ink landed where
// it was drawn rather than merely that bytes moved.
func makePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = 0xff
	}
	for y := 4; y < h-4; y++ {
		for x := 4; x < w/2; x++ {
			img.SetGray(x, y, color.Gray{Y: 0})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode test png: %v", err)
	}
	return buf.Bytes()
}

// bytesOnly adapts a byte-count fake to Sender: it sends no status request,
// so the bridge treats it like a usb: or file: target.
func bytesOnly(f func(ctx context.Context, target string, parts ...[]byte) (int, error)) Sender {
	return func(ctx context.Context, target string, _ time.Duration, parts ...[]byte) (transport.Sent, error) {
		n, err := f(ctx, target, parts...)
		return transport.Sent{Bytes: n}, err
	}
}

func newBridge(t *testing.T, srv *apitest.Server, printers ...api.Printer) *Bridge {
	t.Helper()
	cfg := &config.Config{
		ServerURL: srv.URL(),
		Token:     secret.Secret(srv.Token),
		DeviceID:  srv.DeviceID,
		VenueID:   srv.VenueID,
		Printers:  printers,
	}
	cfg.SetPath(filepath.Join(t.TempDir(), "bridge.json"))
	b := &Bridge{
		Client:            api.New(cfg.ServerURL, cfg.Token),
		Cfg:               cfg,
		Probe:             transport.Query,
		PollInterval:      10 * time.Millisecond,
		HeartbeatInterval: time.Hour, // one heartbeat per test unless asked
		AckTimeout:        DefaultAckTimeout,
		Logf:              t.Logf,
		// A fake printer that never answers the status request must not
		// cost each send the real six seconds.
		DonePauseMin: 200 * time.Millisecond,
		// The settle gap and the zero-byte retry wait in real time otherwise.
		Wait: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	}
	srv.SetPrinters(printers...)
	return b
}

func fileSink(t *testing.T, widthDots int) (api.Printer, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sink.escpos")
	return api.Printer{
		ID: "prn_sink", Name: "Sink", Transport: "file", Address: path,
		WidthDots: widthDots, DPI: 180, BandHeight: 128, Threshold: 128,
	}, path
}

// The end-to-end acceptance for master-plan task 23: an httptest server drives
// the whole loop with a file:// sink whose bytes pass the --decode round trip.
func TestEndToEndPollPrintAckRoundTrips(t *testing.T) {
	const width = 512 // client #1's SRP-E300 at 180 dpi
	srv := apitest.New(t)
	printer, sinkPath := fileSink(t, width)
	b := newBridge(t, srv, printer)

	artifact := makePNG(t, width, 240)
	srv.Enqueue(api.Job{ID: "job_1", Kind: api.KindReceipt, Printer: &printer, Dots: width}, artifact)

	if err := b.Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}

	acks := srv.Acks()
	if len(acks) != 1 {
		t.Fatalf("want exactly one ack, got %d: %+v", len(acks), acks)
	}
	if acks[0].JobID != "job_1" || acks[0].Body.Status != api.StatusPrinted {
		t.Fatalf("wrong ack: %+v", acks[0])
	}
	if acks[0].Body.BytesWritten <= 0 {
		t.Fatalf("the ack must report the bytes that reached the printer, got %d", acks[0].Body.BytesWritten)
	}
	if acks[0].Body.PrinterID != printer.ID {
		t.Fatalf("the ack must name the printer, got %q", acks[0].Body.PrinterID)
	}

	// --decode round trip: the sink's ESC/POS bytes decode back to an image of
	// exactly the printer's width, with the ink where it was drawn.
	raw, err := os.ReadFile(sinkPath)
	if err != nil {
		t.Fatalf("read sink: %v", err)
	}
	if len(raw) != acks[0].Body.BytesWritten {
		t.Fatalf("the sink holds %d bytes but the ack reported %d", len(raw), acks[0].Body.BytesWritten)
	}
	decoded, err := escpos.Decode(raw)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got := decoded.Bounds().Dx(); got != width {
		t.Fatalf("decoded raster is %d dots wide, want %d", got, width)
	}
	if decoded.Bounds().Dy() != 240 {
		t.Fatalf("decoded raster is %d rows tall, want 240", decoded.Bounds().Dy())
	}
	if r, _, _, _ := decoded.At(20, 20).RGBA(); r != 0 {
		t.Errorf("expected ink at (20,20), got %v", decoded.At(20, 20))
	}
	if r, _, _, _ := decoded.At(width-20, 20).RGBA(); r == 0 {
		t.Errorf("expected blank paper at (%d,20)", width-20)
	}
}

// Counsel finding 4. A stall after bytes have reached the head is TERMINAL:
// re-queueing it is how one order becomes two legal invoices.
func TestPartialWriteIsTerminalAndNeverRequeued(t *testing.T) {
	const width = 576
	srv := apitest.New(t)
	printer, _ := fileSink(t, width)
	b := newBridge(t, srv, printer)

	sends := 0
	b.Send = bytesOnly(func(context.Context, string, ...[]byte) (int, error) {
		sends++
		return 137, errors.New("write to printer 192.168.1.50:9100 (137 of 4096 bytes sent): connection reset by peer")
	})

	srv.Enqueue(api.Job{ID: "job_partial", Kind: api.KindReceipt, Printer: &printer, Dots: width},
		makePNG(t, width, 120))

	ctx := context.Background()
	if err := b.Tick(ctx); err != nil {
		t.Fatalf("tick: %v", err)
	}
	// A second cycle: the daemon must not re-attempt the job on its own.
	if err := b.Tick(ctx); err != nil {
		t.Fatalf("second tick: %v", err)
	}

	acks := srv.Acks()
	if len(acks) != 1 {
		t.Fatalf("want exactly one ack, got %d: %+v", len(acks), acks)
	}
	got := acks[0].Body
	if got.Status != api.StatusFailed {
		t.Fatalf("want status failed, got %q", got.Status)
	}
	if got.FailureReason != api.FailPartial {
		t.Fatalf("want failureReason %q, got %q", api.FailPartial, got.FailureReason)
	}
	if got.Retryable {
		t.Fatal("a partial write must NEVER be retryable — that is a second invoice")
	}
	if got.BytesWritten != 137 {
		t.Fatalf("the ack must carry the byte count that makes it terminal, got %d", got.BytesWritten)
	}
	if sends != 1 {
		t.Fatalf("the daemon retried locally %d times; it must not retry at all", sends)
	}
	_, _, fetches := srv.Counts()
	if fetches["job_partial"] != 1 {
		t.Fatalf("the artifact was fetched %d times; a partial write must not be re-attempted", fetches["job_partial"])
	}
}

// A zero-byte failure is the ONLY retryable class: nothing reached the paper.
func TestZeroByteFailureIsRetryable(t *testing.T) {
	const width = 576
	srv := apitest.New(t)
	printer, _ := fileSink(t, width)
	b := newBridge(t, srv, printer)
	b.Send = bytesOnly(func(context.Context, string, ...[]byte) (int, error) {
		return 0, errors.New("connect to printer 192.168.1.50:9100: connection refused")
	})
	srv.Enqueue(api.Job{ID: "job_off", Kind: api.KindReceipt, Printer: &printer, Dots: width},
		makePNG(t, width, 120))

	if err := b.Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	acks := srv.Acks()
	if len(acks) != 1 {
		t.Fatalf("want one ack, got %d", len(acks))
	}
	if acks[0].Body.FailureReason != api.FailOffline || !acks[0].Body.Retryable {
		t.Fatalf("a zero-byte failure must be retryable{offline}, got %+v", acks[0].Body)
	}
	if acks[0].Body.LastError == "" {
		t.Fatal("the driver string must travel in lastError for the human")
	}
}

// Master-plan task 23: a 576-wide PNG at a 512-dot printer acks
// failed{render_failed} and prints NOTHING. Never resample.
func TestWidthMismatchAcksRenderFailedAndNeverResamples(t *testing.T) {
	srv := apitest.New(t)
	printer, sinkPath := fileSink(t, 512)
	b := newBridge(t, srv, printer)

	sends := 0
	b.Send = bytesOnly(func(ctx context.Context, target string, data ...[]byte) (int, error) {
		sends++
		return transport.SendContext(ctx, target, data...)
	})

	srv.Enqueue(api.Job{ID: "job_wide", Kind: api.KindReceipt, Printer: &printer, Dots: 512},
		makePNG(t, 576, 200)) // the render came back at the wrong width

	if err := b.Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}

	acks := srv.Acks()
	if len(acks) != 1 {
		t.Fatalf("want one ack, got %d", len(acks))
	}
	if acks[0].Body.Status != api.StatusFailed || acks[0].Body.FailureReason != api.FailRenderFailed {
		t.Fatalf("want failed{render_failed}, got %+v", acks[0].Body)
	}
	if acks[0].Body.Retryable {
		t.Fatal("a render at the wrong width will not fix itself on a retry")
	}
	if sends != 0 {
		t.Fatalf("bytes were sent to the printer %d time(s); a mismatched render must print nothing", sends)
	}
	if _, err := os.Stat(sinkPath); !os.IsNotExist(err) {
		t.Fatal("the sink was written; the artifact must never be resampled onto the wrong head")
	}
}

// Master-plan task 24: zero printers is a normal state — the heartbeat says
// printersDiscovered: 0 and nothing crashes.
func TestZeroPrintersHeartbeatsZeroAndDoesNotCrash(t *testing.T) {
	srv := apitest.New(t)
	b := newBridge(t, srv) // no printers at all
	b.HeartbeatInterval = time.Nanosecond

	if err := b.Tick(context.Background()); err != nil {
		t.Fatalf("tick with no printers: %v", err)
	}
	hbs := srv.Heartbeats()
	if len(hbs) == 0 {
		t.Fatal("no heartbeat was sent")
	}
	if hbs[0].PrintersDiscovered != 0 {
		t.Fatalf("printersDiscovered = %d, want 0", hbs[0].PrintersDiscovered)
	}
	if hbs[0].Version == "" {
		t.Fatal("the heartbeat must report the agent version")
	}
	if hbs[0].Discovered != nil {
		t.Fatal("v1 sends no discovery payload (Phase 4)")
	}

	// And a welcome slip in that state fails cleanly instead of printing blind.
	srv.Enqueue(api.Job{ID: "job_welcome", Kind: api.KindWelcome}, makePNG(t, 384, 100))
	if err := b.Tick(context.Background()); err != nil {
		t.Fatalf("welcome tick: %v", err)
	}
	acks := srv.Acks()
	if len(acks) != 1 || acks[0].Body.FailureReason != api.FailNoPrinter {
		t.Fatalf("want failed{no_printer}, got %+v", acks)
	}
}

// Counsel finding 6: port 9100 is JetDirect, so "the first printer found" can
// be an office LaserJet. A slip goes out only to an unambiguous candidate.
func TestWelcomeTargetIsNeverChosenBlind(t *testing.T) {
	counter := api.Printer{ID: "a", Name: "Counter", Transport: api.TransportTCP, Address: "10.0.0.5:9100", WidthDots: 512}
	laser := api.Printer{ID: "b", Name: "Office LaserJet", Transport: api.TransportTCP, Address: "10.0.0.9:9100", WidthDots: 512}
	silent := func(string, []byte) ([]byte, error) { return nil, nil }
	answers := func(only string) Prober {
		return func(target string, cmd []byte) ([]byte, error) {
			if !bytes.Equal(cmd, escpos.CmdIdentity) {
				t.Fatalf("the identity query must be GS I, got % x", cmd)
			}
			if strings.Contains(target, only) {
				return []byte{0x1d, 'S', 'R', 'P'}, nil
			}
			return nil, nil
		}
	}

	cases := []struct {
		name       string
		candidates []api.Printer
		probe      Prober
		want       string // printer ID, or "" for "do not print"
	}{
		{"exactly one candidate prints", []api.Printer{counter}, silent, "a"},
		{"zero candidates never print", nil, silent, ""},
		{"two candidates, none identifies: never print", []api.Printer{counter, laser}, silent, ""},
		{"two candidates, one answers GS I", []api.Printer{counter, laser}, answers("10.0.0.5"), "a"},
		{"two candidates, both answer: still ambiguous", []api.Printer{counter, laser},
			func(string, []byte) ([]byte, error) { return []byte{0x1d}, nil }, ""},
		{"probe errors are not identifications", []api.Printer{counter, laser},
			func(string, []byte) ([]byte, error) { return nil, errors.New("i/o timeout") }, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := selectWelcomeTarget(tc.candidates, tc.probe, func(string, ...any) {})
			if tc.want == "" {
				if got != nil {
					t.Fatalf("printed blind to %s", got.Name)
				}
				if reason == "" {
					t.Fatal("a refusal must carry a reason the manager page can show")
				}
				return
			}
			if got == nil {
				t.Fatalf("expected printer %s, got none (%s)", tc.want, reason)
			}
			if got.ID != tc.want {
				t.Fatalf("chose %s, want %s", got.ID, tc.want)
			}
		})
	}
}

// A welcome job the server did not bind to a printer prints on the single
// configured candidate — and the decoded slip is exactly widthDots wide.
func TestWelcomeSlipPrintsOnTheSoleCandidateAtItsWidth(t *testing.T) {
	const width = 384 // counsel finding 5: the welcome slip is laid out at 384
	srv := apitest.New(t)
	printer, sinkPath := fileSink(t, width)
	b := newBridge(t, srv, printer)

	srv.Enqueue(api.Job{ID: "job_welcome", Kind: api.KindWelcome, Dots: width}, makePNG(t, width, 300))
	if err := b.Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	acks := srv.Acks()
	if len(acks) != 1 || acks[0].Body.Status != api.StatusPrinted {
		t.Fatalf("want a printed ack, got %+v", acks)
	}
	raw, err := os.ReadFile(sinkPath)
	if err != nil {
		t.Fatalf("read sink: %v", err)
	}
	decoded, err := escpos.Decode(raw)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got := decoded.Bounds().Dx(); got != width {
		t.Fatalf("the welcome slip decoded %d dots wide, want %d", got, width)
	}
}

// The server naming a printer is a deliberate assignment and overrides the
// candidate gate — the gate only exists for the case where it named none.
func TestServerNamedPrinterWins(t *testing.T) {
	srv := apitest.New(t)
	named, _ := fileSink(t, 512)
	other := api.Printer{ID: "prn_other", Name: "Other", Transport: api.TransportTCP, Address: "10.0.0.9:9100", WidthDots: 512}
	b := newBridge(t, srv, other, named)

	job := &api.Job{ID: "j", Kind: api.KindWelcome, Printer: &named, Dots: 512}
	got, reason := b.selectPrinter(job)
	if got == nil || got.ID != named.ID {
		t.Fatalf("want the server-named printer, got %v (%s)", got, reason)
	}
}

// The 60 s budget: a wedged printer is acked failed{timeout}, terminal,
// because whether paper moved is unknown.
func TestJobThatOverrunsTheAckWindowAcksTimeout(t *testing.T) {
	srv := apitest.New(t)
	printer, _ := fileSink(t, 512)
	b := newBridge(t, srv, printer)
	b.AckTimeout = 50 * time.Millisecond
	b.Send = bytesOnly(func(context.Context, string, ...[]byte) (int, error) {
		time.Sleep(2 * time.Second)
		return 0, nil
	})
	srv.Enqueue(api.Job{ID: "job_slow", Kind: api.KindReceipt, Printer: &printer, Dots: 512}, makePNG(t, 512, 100))

	if err := b.Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	acks := srv.Acks()
	if len(acks) != 1 {
		t.Fatalf("want one ack, got %d", len(acks))
	}
	if acks[0].Body.FailureReason != api.FailTimeout || acks[0].Body.Retryable {
		t.Fatalf("want a terminal failed{timeout}, got %+v", acks[0].Body)
	}
}

// The artifact's status ladder, as merged (artifact.get.ts). Each row is a
// different decision, and getting one wrong either reprints a voided invoice
// or strands a job.
func TestArtifactStatusLadder(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		wantAcks   int
		wantStatus string
		wantReason string
		retryable  bool
	}{
		// 410: voided by a browser print, or expired. Already terminal
		// server-side; the handler names `voided` as the daemon's answer.
		{"410 voided", 410, 1, api.StatusVoided, "", false},
		// 409 lease_lost: the server RE-QUEUED it. Acking would fight the
		// re-queue — abandon it and let the next poll claim it properly.
		{"409 lease_lost", 409, 0, "", "", false},
		// 403: not ours (or gone). The ack would 403 too.
		{"403 job_not_owned", 403, 0, "", "", false},
		// 501: the S5 slip-route seam. Waiting will not grow a renderer.
		{"501 not renderable", 501, 1, api.StatusFailed, api.FailRenderFailed, false},
		// 502: the render app failed. Zero bytes reached paper, so retry.
		{"502 render failed", 502, 1, api.StatusFailed, api.FailRenderFailed, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := apitest.New(t)
			printer, sinkPath := fileSink(t, 512)
			b := newBridge(t, srv, printer)
			srv.Enqueue(api.Job{ID: "job_x", Kind: api.KindReceipt, Printer: &printer, Dots: 512}, nil)
			srv.ArtifactStatus["job_x"] = tc.status

			// A no-ack outcome surfaces the fetch error to the caller; that is
			// expected, not a test failure.
			_ = b.Tick(context.Background())

			acks := srv.Acks()
			if len(acks) != tc.wantAcks {
				t.Fatalf("want %d ack(s), got %d: %+v", tc.wantAcks, len(acks), acks)
			}
			if tc.wantAcks > 0 {
				if acks[0].Body.Status != tc.wantStatus {
					t.Fatalf("status = %q, want %q", acks[0].Body.Status, tc.wantStatus)
				}
				if acks[0].Body.FailureReason != tc.wantReason {
					t.Fatalf("failureReason = %q, want %q", acks[0].Body.FailureReason, tc.wantReason)
				}
				if acks[0].Body.Retryable != tc.retryable {
					t.Fatalf("retryable = %v, want %v", acks[0].Body.Retryable, tc.retryable)
				}
			}
			if _, err := os.Stat(sinkPath); !os.IsNotExist(err) {
				t.Fatal("nothing may reach the printer when the artifact did not arrive")
			}
		})
	}
}

// Every ack the daemon sends must stay inside the server's stored vocabulary
// and must not carry the deprecated `error` alias.
func TestAcksUseTheServersVocabularyAndDropTheAlias(t *testing.T) {
	srv := apitest.New(t)
	printer, _ := fileSink(t, 512)
	b := newBridge(t, srv, printer)
	b.Send = bytesOnly(func(context.Context, string, ...[]byte) (int, error) { return 0, errors.New("connection refused") })
	srv.Enqueue(api.Job{ID: "j1", Kind: api.KindReceipt, Printer: &printer, Dots: 512}, makePNG(t, 512, 80))
	srv.Enqueue(api.Job{ID: "j2", Kind: api.KindReceipt, Printer: &printer, Dots: 512}, makePNG(t, 576, 80))
	_ = b.Tick(context.Background())
	_ = b.Tick(context.Background())

	known := map[string]bool{}
	for _, r := range api.FailureReasons {
		known[r] = true
	}
	for _, a := range srv.Acks() {
		if a.Body.FailureReason != "" && !known[a.Body.FailureReason] {
			t.Errorf("job %s acked an unstorable reason %q", a.JobID, a.Body.FailureReason)
		}
	}
	for i, raw := range srv.RawAcks() {
		if _, ok := raw["error"]; ok {
			t.Errorf("ack %d still sends the deprecated `error` key: %v", i, raw)
		}
		if _, ok := raw["lastError"]; !ok {
			t.Errorf("ack %d sent no lastError for the human: %v", i, raw)
		}
	}
}

// A revoked device stops POLLING — one 401 per cycle is what fills a rate
// limiter — but the poll cycle still names the failure as ErrRevoked so the
// loop (and `--once`) can tell auth from a flaky uplink.
func TestRevokedTokenStopsThePollCycle(t *testing.T) {
	srv := apitest.New(t)
	printer, _ := fileSink(t, 512)
	b := newBridge(t, srv, printer)
	b.Client = api.New(srv.URL(), secret.Secret("odb_wrong_token"))
	b.HeartbeatInterval = time.Nanosecond

	err := b.Tick(context.Background())
	if !errors.Is(err, ErrRevoked) {
		t.Fatalf("want ErrRevoked, got %v", err)
	}
	if !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("the operator word must be in the message: %v", err)
	}
	if polls, _, _ := srv.Counts(); polls != 0 {
		t.Fatalf("a rejected heartbeat must not be followed by a poll, got %d", polls)
	}
}

// Issue #9, the whole fix. A rejected token must NOT exit: exiting handed the
// box to systemd's `Restart=always RestartSec=5`, which produced 260 restarts
// and 560 rejected heartbeats in three hours and then a 429 lockout.
//
// The contract this pins: the process stays in Run; exactly ONE auth attempt
// per backoff step; the steps are 1 → 2 → 5 → 10 → 10 … minutes (±10 %); and
// a fresh bridge.json written by ANOTHER process (`enroll`) is picked up on
// the next step, with polling resuming and no restart.
func TestRevokedTokenBacksOffInPlaceAndResumesOnAReEnrolment(t *testing.T) {
	srv := apitest.New(t)
	b := newBridge(t, srv)
	b.Cfg.Token = secret.Secret("odb_stale_token")
	b.Client = api.New(srv.URL(), b.Cfg.Token)
	if err := b.Cfg.Save(); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	// The step at which the operator resets the box in Orderly and re-enrols.
	const reEnrolAt = 6
	var waits []time.Duration
	b.Wait = func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		if len(waits) == reEnrolAt {
			fresh := &config.Config{
				ServerURL: srv.URL(),
				Token:     secret.Secret(srv.Token),
				DeviceID:  srv.DeviceID,
				VenueID:   srv.VenueID,
			}
			fresh.SetPath(b.Cfg.Path())
			if err := fresh.Save(); err != nil {
				t.Errorf("write the re-enrolled config: %v", err)
			}
		}
		return nil // the schedule is asserted, not slept through
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx) }()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if polls, _, _ := srv.Counts(); polls > 0 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("the daemon never resumed polling after the re-enrolment (waits so far: %v)", waits)
		}
		time.Sleep(2 * time.Millisecond)
	}
	cancel()
	err := <-done

	if errors.Is(err, ErrRevoked) {
		t.Fatalf("Run returned ErrRevoked — that is the exit that caused the restart loop")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run must only end on its context, got %v", err)
	}
	if len(waits) != reEnrolAt {
		t.Fatalf("want %d backoff steps before the resume, got %d: %v", reEnrolAt, len(waits), waits)
	}
	want := []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 10 * time.Minute, 10 * time.Minute}
	for i, got := range waits {
		lo := time.Duration(float64(want[i]) * (1 - RevokedBackoffJitter))
		hi := time.Duration(float64(want[i]) * (1 + RevokedBackoffJitter))
		if got < lo || got > hi {
			t.Errorf("backoff step %d = %s, want %s ±10%% (%s…%s)", i, got, want[i], lo, hi)
		}
	}
	// One rejected heartbeat for the first poll cycle, then exactly one per
	// backoff step until the re-enrolled token worked.
	if got := srv.Rejections(); got != reEnrolAt {
		t.Errorf("the server saw %d rejected calls for %d backoff steps; want one auth attempt per step",
			got, reEnrolAt)
	}
	if b.Cfg.Token.Reveal() != srv.Token {
		t.Errorf("the re-enrolled token on disk was not adopted")
	}
}

// Nothing on disk means nothing to adopt: a backoff step must not clear a
// working identity because the file went missing or was half-written.
func TestReloadConfigOnlyAdoptsAUsableNewIdentity(t *testing.T) {
	srv := apitest.New(t)
	b := newBridge(t, srv)
	original := b.Cfg

	if b.reloadConfig() {
		t.Error("adopted a config that is not on disk")
	}
	if err := os.WriteFile(b.Cfg.Path(), []byte("{ not json"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if b.reloadConfig() {
		t.Error("adopted an unparseable config")
	}
	unenrolled := &config.Config{ServerURL: srv.URL()}
	unenrolled.SetPath(b.Cfg.Path())
	if err := unenrolled.Save(); err != nil {
		t.Fatalf("save: %v", err)
	}
	if b.reloadConfig() {
		t.Error("adopted a config with no token")
	}
	if b.Cfg != original {
		t.Fatal("the in-memory identity was replaced by an unusable one")
	}
}

// Setup mode (S7): a box with no printer assigned sweeps every 60 s for its
// first 15 minutes, so an installer sees the printer they just plugged in
// without waiting out the 10-minute interval — and a box that already prints
// never scans a venue's /24 once a minute.
func TestSetupModeSweepInterval(t *testing.T) {
	base := time.Date(2026, 9, 22, 9, 0, 0, 0, time.UTC)
	cases := []struct {
		name       string
		printers   int
		sinceStart time.Duration
		sinceSweep time.Duration
		wantSweep  bool
	}{
		{"setup mode sweeps after 60s", 0, 2 * time.Minute, 61 * time.Second, true},
		{"setup mode waits below 60s", 0, 2 * time.Minute, 30 * time.Second, false},
		{"a printer is assigned: 90s is too soon", 1, 2 * time.Minute, 90 * time.Second, false},
		{"a printer is assigned: 11min is due", 1, 2 * time.Minute, 11 * time.Minute, true},
		{"past the setup window: 90s is too soon", 0, 20 * time.Minute, 90 * time.Second, false},
		{"past the setup window: 11min is due", 0, 20 * time.Minute, 11 * time.Minute, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := apitest.New(t)
			b := newBridge(t, srv)
			now := base.Add(tc.sinceStart)
			b.Now = func() time.Time { return now }
			b.SweepInterval = discover.SweepInterval
			b.Discover = func(context.Context) ([]api.DiscoveredPrinter, error) { return nil, nil }
			b.defaults()
			b.mu.Lock()
			b.startedAt = base
			b.printersAssigned = tc.printers
			b.lastSweep = now.Add(-tc.sinceSweep)
			previous := b.lastSweep
			b.mu.Unlock()

			b.startSweep(context.Background(), false)

			b.mu.Lock()
			swept := !b.lastSweep.Equal(previous)
			b.mu.Unlock()
			if swept != tc.wantSweep {
				t.Fatalf("sweep ran = %v, want %v (%d printer(s), %s since start, %s since the last sweep)",
					swept, tc.wantSweep, tc.printers, tc.sinceStart, tc.sinceSweep)
			}
		})
	}
}

// An assignment change from the heartbeat is persisted, so a restart with no
// network still knows where the backlog prints.
func TestHeartbeatPersistsThePrinterAssignment(t *testing.T) {
	srv := apitest.New(t)
	b := newBridge(t, srv)
	b.HeartbeatInterval = time.Nanosecond
	printer, _ := fileSink(t, 512)
	srv.SetPrinters(printer)

	if err := b.Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if len(b.Cfg.Printers) != 1 || b.Cfg.Printers[0].ID != printer.ID {
		t.Fatalf("the assignment was not applied: %+v", b.Cfg.Printers)
	}
	reloaded, err := config.LoadFrom(b.Cfg.Path())
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if len(reloaded.Printers) != 1 || reloaded.Printers[0].WidthDots != 512 {
		t.Fatalf("the assignment was not persisted: %+v", reloaded.Printers)
	}
	if b.PrintersDiscovered() != 1 {
		t.Fatalf("printersDiscovered = %d, want 1", b.PrintersDiscovered())
	}
}

func TestPrinterTargetURIs(t *testing.T) {
	cases := map[api.Printer]string{
		{Transport: api.TransportTCP, Address: "192.168.1.50:9100"}: "tcp://192.168.1.50:9100",
		{Transport: api.TransportUSB, Address: "/dev/usb/lp0"}:      "usb:///dev/usb/lp0",
		{Transport: "", Address: "/tmp/sink"}:                       "/tmp/sink",
	}
	for p, want := range cases {
		if got := p.Target(); got != want {
			t.Errorf("Target() = %q, want %q", got, want)
		}
	}
}

// Task 49: what the sweep finds is REPORTED on the heartbeat and nowhere else.
func TestSweepResultsRideTheHeartbeat(t *testing.T) {
	srv := apitest.New(t)
	b := newBridge(t, srv)
	swept := make(chan struct{}, 1)
	b.Discover = func(context.Context) ([]api.DiscoveredPrinter, error) {
		defer func() { swept <- struct{}{} }()
		return []api.DiscoveredPrinter{
			{Address: "192.168.1.50:9100", Transport: api.TransportTCP, Identity: "TM-T20III"},
			{Address: "usb:/dev/usb/lp0", Transport: api.TransportUSB, Model: "EPSON TM-T20III"},
		}, nil
	}

	// First tick starts the sweep; the heartbeat it sends may or may not carry
	// the result, so wait for the sweep and force a second heartbeat.
	if err := b.Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	<-swept
	b.lastHeartbeat = time.Time{}
	if err := b.Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}

	beats := srv.Heartbeats()
	last := beats[len(beats)-1]
	if len(last.Discovered) != 2 {
		t.Fatalf("the heartbeat carried %d candidates, want 2: %+v", len(last.Discovered), last.Discovered)
	}
	if last.Discovered[1].Address != "usb:/dev/usb/lp0" {
		t.Fatalf("the USB candidate did not survive the wire: %+v", last.Discovered)
	}
	// PrintersDiscovered stays the ASSIGNED count — the sweep must not inflate
	// the number the manager page reads as "printers this device prints on".
	if last.PrintersDiscovered != 0 {
		t.Fatalf("printersDiscovered = %d; a swept candidate is not an assignment", last.PrintersDiscovered)
	}
}

// A candidate is never routing input: with a sweep full of printers and no
// assignment, a welcome slip still refuses to print.
func TestDiscoveredCandidatesAreNeverRoutingInput(t *testing.T) {
	srv := apitest.New(t)
	b := newBridge(t, srv) // no assigned printers
	b.Discover = func(context.Context) ([]api.DiscoveredPrinter, error) {
		return []api.DiscoveredPrinter{{Address: "192.168.1.50:9100", Transport: api.TransportTCP, Identity: "TM-T20III"}}, nil
	}
	b.SweepNow(context.Background())
	deadline := time.Now().Add(2 * time.Second)
	for len(b.Discovered()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(b.Discovered()) != 1 {
		t.Fatal("the sweep did not record its candidate")
	}

	target, reason := b.WelcomeTarget()
	if target != nil {
		t.Fatalf("a DISCOVERED printer was selected as a print target: %+v", target)
	}
	if !strings.Contains(reason, "no printer is configured") {
		t.Fatalf("reason = %q", reason)
	}
}

// The sweep is rate-limited, and never runs two at once.
func TestSweepRespectsItsInterval(t *testing.T) {
	srv := apitest.New(t)
	b := newBridge(t, srv)
	var calls int32
	b.SweepInterval = time.Hour
	b.Discover = func(context.Context) ([]api.DiscoveredPrinter, error) {
		atomic.AddInt32(&calls, 1)
		return nil, nil
	}
	for i := 0; i < 5; i++ {
		if err := b.Tick(context.Background()); err != nil {
			t.Fatalf("tick %d: %v", i, err)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("five ticks inside the interval ran %d sweeps, want 1", got)
	}
	// SIGUSR1's path ignores the interval.
	b.SweepNow(context.Background())
	time.Sleep(50 * time.Millisecond)
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("an on-demand sweep did not run: %d", got)
	}
}

// A failing sweep is a log line, never a failed tick — printing is unaffected.
func TestSweepFailureDoesNotBreakTheLoop(t *testing.T) {
	srv := apitest.New(t)
	b := newBridge(t, srv)
	b.Discover = func(context.Context) ([]api.DiscoveredPrinter, error) {
		return nil, errors.New("no usable interface")
	}
	if err := b.Tick(context.Background()); err != nil {
		t.Fatalf("a broken sweep must not fail the poll cycle: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if b.Discovered() != nil {
		t.Fatal("a failed sweep must not publish candidates")
	}
}

// A 429 on the bearer path is Orderly's lockout after repeated rejections —
// the poll endpoint has no limiter and the heartbeat throttle is a SQL
// predicate — so it parks the loop exactly like a 401. Treating it as
// transient kept a locked-out box hammering every 3 s for the whole window.
func TestLockedOutIsClassifiedLikeRevoked(t *testing.T) {
	b := &Bridge{}
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests} {
		err := b.classify(&api.Error{Status: code, Code: "x"})
		if !errors.Is(err, ErrRevoked) {
			t.Fatalf("status %d must classify as ErrRevoked, got %v", code, err)
		}
	}
	if err := b.classify(&api.Error{Status: http.StatusBadGateway, Code: "x"}); errors.Is(err, ErrRevoked) {
		t.Fatalf("a 502 is transient, not a revocation")
	}
}
