// Package bridge is the daemon: heartbeat → poll → artifact → raster → print →
// ack, every 3 seconds, forever (master-plan tasks 23 and 24).
//
// The rules that are not negotiable, and why:
//
//   - transport.Send reports BYTES WRITTEN. Any byte that reached the printer
//     makes the failure TERMINAL (`failed{partial}`, retryable false). A retry
//     after a partial write is how a venue gets two legal invoices for one
//     order (counsel finding 4). Only a zero-byte failure is retryable.
//   - A partial write leaves the printer INSIDE a raster command that declared
//     more bytes than it got, and it eats the next job's start to finish it
//     (Ariash, December 2026: a receipt and a kitchen ticket on one strip, no
//     cut). So the target is marked, and before anything else goes to it the
//     daemon sends escpos.Job.Recovery: zeros to close the image, the feed and
//     cut, ESC @. Never the job again. Until that recovery is delivered, every
//     job for that printer acks retryable `offline` with zero bytes.
//   - One send at a time per printer; the next starts only once the previous
//     one has PRINTED, and at least MinJobGap later. Every byte acknowledged is
//     not printed: the bytes are in the printer's memory while the head is
//     still going, and a job dialled then can cost the previous one its feed
//     and cut (Ariash, 1.2.1: 20 of 222 ticket+receipt pairs had an 18-20 s
//     receipt). So on tcp:// the send asks `GS r 1` after the cut and waits for
//     the answer; answered or not, the next job waits the whole pause for the
//     print (at DoneRowsPerSecond, at least DonePauseMin), counted from the
//     last byte acknowledged, because a printer answers once the command
//     reaches it, before the paper has moved (Ariash, 1.2.2: 12 of 45 pairs
//     joined). After StatusMissLimit misses it stops asking (but for
//     a re-ask every StatusReprobeJobs jobs or StatusReprobeEvery). At Ariash a job dialled within 5 s of the previous
//     one's end stalled 0.52% of the time (16/3105), ~5x the 0.11% after a
//     longer gap (usually a receipt right behind its kitchen ticket).
//   - A zero-byte connection attempt that fails right behind a finished job
//     on a tcp:// printer (inside InitAfterIdle) means the printer was still
//     busy with that job, and its tail (the feed and the cut) was likely lost
//     when the bridge closed that job's connection (Ariash Diyar, 1.2.3: every
//     joined ticket+receipt pair had its receipt end 19 s after the ticket, one
//     8 s dial timeout plus the 1 s retry wait over the normal 10 s). So the
//     printer is marked (printerLine.recut) and its next send starts with the
//     job's own feed and cut before anything else. The cost when the cut did
//     happen is one short blank slip. Never on the first job after a start or
//     an idle spell without such a failed attempt.
//   - ESC @ goes only at the start of the first job after the daemon starts,
//     a half-taken send, a close-off, or InitAfterIdle (30 s) of the line
//     sitting idle (printerLine.ready). On every other job a
//     reset arriving while the printer still works through the previous one
//     can drop that job's feed and cut, joining it to this one.
//   - An artifact whose width is not the printer's widthDots acks
//     `failed{render_failed}` and prints NOTHING. It is never resampled: a
//     silently rescaled receipt is a quality regression discovered on paper,
//     weeks later (escpos.Options.NoResample makes the resample branch
//     unreachable from here).
//   - A welcome slip is sent only to a printer the server named, or — when it
//     named none — to the single candidate, or to the one candidate that
//     answers `GS I`. Never "the first printer found": port 9100 is JetDirect
//     and the first answer can be an office LaserJet (counsel finding 6).
//   - Every job is acked within 100 s (DefaultAckTimeout) or acked
//     `failed{timeout}`. The server's lease reclaim runs at 2 minutes, so a
//     silent daemon is not a stuck job.
//   - A 401 stops the POLLING, and never the process. A revoked device that
//     keeps polling is noise in the rate limiter; a revoked device that EXITS
//     is worse — systemd's Restart=always turns it into 260 restarts and 560
//     rejected heartbeats overnight until the server's login limiter locks the
//     box out (issue #9). So: one loud line, then a 1 → 2 → 5 → 10 minute
//     backoff on the heartbeat alone, forever, re-reading bridge.json each
//     time so an operator's re-enrolment is picked up without a restart.
package bridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg" // artifact decoders
	_ "image/png"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/xyz/orderly-print-bridge/internal/api"
	"github.com/xyz/orderly-print-bridge/internal/config"
	"github.com/xyz/orderly-print-bridge/internal/discover"
	"github.com/xyz/orderly-print-bridge/internal/escpos"
	"github.com/xyz/orderly-print-bridge/internal/transport"
	"github.com/xyz/orderly-print-bridge/internal/version"
)

// Defaults from memo 5 and master-plan task 23.
const (
	DefaultPollInterval      = 3 * time.Second
	DefaultHeartbeatInterval = 30 * time.Second // the server throttles at 10 s
	// DefaultAckTimeout is one job's whole budget, claim to ack. It was 60 s;
	// option B (owner, 2026-12-21) lets a paused printer go 45 s without taking
	// data before the job is given up, so it is now 100 s — still well inside
	// the server's 2-minute lease reclaim, which is what must never be crossed
	// (a reclaimed job is claimed again and prints twice).
	DefaultAckTimeout = 100 * time.Second
)

// HoldLimit is how long a job waits, from its claim, for its printer to finish
// the jobs before it (whose last bytes may still be draining into a paused
// printer), not counting the bridge's own pauses between jobs. Past it the job
// acks retryable `offline` with zero bytes and the server re-queues it, rather
// than sitting on a lease.
const HoldLimit = 40 * time.Second

// HoldLimit counts only time the line is busy with a printer, never the
// bridge's own pause between jobs (printerLine.paused): a burst of queued jobs
// behind long pauses is not handed back `offline`, spending server attempts,
// just for waiting its turn. HoldCap still bounds the whole wait from the
// claim, as a share of the job's ack budget, so a job that does get the slot
// late keeps time to settle, send and be acked before DefaultAckTimeout.
func holdCap(ackTimeout time.Duration) time.Duration { return ackTimeout * 3 / 4 }

// holdTick is how often a job waiting for its printer's slot re-checks the
// hold limit.
const holdTick = 100 * time.Millisecond

// InitAfterIdle: a job that starts this long after the previous job's pause
// ended is not back-to-back, so it carries ESC @ again (printerLine.ready).
// The printer has long finished, so the reset cannot cost anything, and it
// clears whatever state an idle printer has picked up (a power cycle, another
// sender, the sweep's identity query).
const InitAfterIdle = 30 * time.Second

// MinJobGap is the least time between the end of one job on a printer (its
// print confirmed or, failing that, its fallback pause over) and the start of
// the next. At Ariash a job dialled within 5 s of the previous one's end
// stalled ~5x as often (16/3105 against 6/5448).
const MinJobGap = 2500 * time.Millisecond

// DetachAfter is how long Tick waits for a job's outcome before it goes back
// to polling and lets the printer's goroutine ack it later. Normal jobs finish
// well inside it; a printer that is paused or stalled must not stop the other
// printers on the box. A var for the tests.
var DetachAfter = 5 * time.Second

// SetupSweepInterval is how often a box with NO printer assigned sweeps during
// its first SetupWindow. An installer standing at the counter plugs a printer
// in and must see it on the manager page within a minute — ten is long enough
// that they leave, or start unplugging things.
const SetupSweepInterval = 60 * time.Second

// SetupWindow is how long that accelerated sweep lasts, measured from the
// daemon's start. After it, a box with no printer is a box waiting on a human,
// not on a sweep, and the normal 10-minute gap is the polite one.
const SetupWindow = 15 * time.Minute

// RevokedBackoff is the heartbeat retry schedule after Orderly rejects the
// device token: 1 → 2 → 5 → 10 minutes, then 10 for as long as it takes. The
// last step repeats; the daemon never gives up and never exits, because the
// fix (a Reset + re-enrol) happens on a human's clock.
var RevokedBackoff = []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute}

// RevokedBackoffJitter spreads each step by ±10 %, so a venue whose whole
// fleet was revoked at once does not retry in lockstep.
const RevokedBackoffJitter = 0.10

// ErrRevoked means Orderly rejected the device token. It no longer ends Run —
// see waitOutRevocation — but the poll cycle still reports it so a caller
// (and `--once`) can tell an auth failure from a transient one.
var ErrRevoked = errors.New("bridge: device token rejected — this device has been revoked in Orderly")

// Sender delivers a stream, in parts written in order over one connection,
// and reports how many bytes arrived and how the end of printing was
// established (transport.SendConfirmed). wait bounds the wait for the
// printer's answer to the status request after the last byte. It gives up when
// ctx ends.
type Sender func(ctx context.Context, target string, wait time.Duration, parts ...[]byte) (transport.Sent, error)

// DialRetry is the wait before each extra attempt when a send reaches the
// printer with ZERO bytes (it refused, timed out, or had no route). Nothing was
// printed, so another try is safe; it rides out a printer that is busy or
// rebooting instead of spending one of the server's five attempts on it.
var DialRetry = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}

// DialRetryBudget caps the time spent retrying a zero-byte send for one job.
// It keeps a dead printer's job well inside the ack window, so the job is
// acked retryable `offline` and not terminal `timeout`.
const DialRetryBudget = 20 * time.Second

// PrintRowsPerSecond is a deliberately slow print speed (100 mm/s at 8 dots per
// mm) used to estimate how long a long job takes to print once the printer has
// it; the next send waits for the longer of that and MinJobGap.
const PrintRowsPerSecond = 800

// printSettle is added to the estimate: the cut and the head's own pause.
const printSettle = 500 * time.Millisecond

// DoneRowsPerSecond is the print speed assumed when a tcp:// printer does not
// answer the status request (half of PrintRowsPerSecond): the next job then
// waits this long for the rows, measured from the last byte acknowledged.
const DoneRowsPerSecond = 400

// DonePauseMin is the least the pause after a tcp:// job lasts, answered or
// not (Bridge.DonePauseMin overrides it for the tests).
const DonePauseMin = 6 * time.Second

// DoneAnswerMax caps how long a send keeps its connection open for the answer
// to the status request; the rest of a fallback pause is spent between jobs
// instead. It keeps a job that printed acked inside DetachAfter even on a
// printer that never answers, and still covers a 3,200-row job at 800 rows/s.
const DoneAnswerMax = 4 * time.Second

// donePause is how long a job of rows may still be printing once the printer
// has every byte: the wait for the status answer, and the pause without one.
func (b *Bridge) donePause(rows int) time.Duration {
	return max(b.DonePauseMin, printSettle+time.Duration(rows)*time.Second/DoneRowsPerSecond)
}

// printerLine is the per-printer state: a one-slot lock so two sends never
// overlap, the recovery owed after a partial write, and when the last job
// should be off the head.
type printerLine struct {
	slot      chan struct{}
	recovery  []byte
	busyUntil time.Time
	// down is set when a send reached the printer with zero bytes even after
	// the in-place retries, and cleared by any send that gets bytes through.
	// While it is set a job gets ONE attempt, as before the retries existed:
	// the loop is one job at a time, so retrying for a dead kitchen printer
	// would starve the receipts of a working one.
	down bool
	// ready is set once a job has gone through whole since the daemon
	// started, and cleared by a send that got bytes through and failed, by a
	// zero-byte failure outside the back-to-back window, and by a close-off.
	// While it is set, and the job is back-to-back (backToBack), it goes WITHOUT its leading ESC @ (escpos.Job.WithoutInit): a
	// reset that reaches a printer still busy with the previous job can drop
	// that job's feed and cut, joining it to the next (Ariash, 26 Dec 2026).
	ready bool
	// recut is set when a zero-byte attempt failed right behind a finished
	// job (inside InitAfterIdle of its end) on a tcp:// printer: the printer
	// was still busy with that job, whose feed and cut were likely lost. The
	// next send to the printer starts with the job's own feed and cut (the
	// printer's cutMode). It is cleared once that prefix, or a close-off
	// (which carries its own cut), has reached the printer whole.
	recut bool
	// pmu guards the pause accounting, read by jobs waiting for the slot.
	pmu       sync.Mutex
	paused    time.Duration // total time spent in settle
	pauseFrom time.Time     // start of the settle in progress, or zero
	// misses counts tcp:// status requests in a row with no answer. At
	// StatusMissLimit the printer goes quiet: jobs skip the request and take
	// the fallback pause, and every StatusReprobeJobs-th job, or the first
	// after StatusReprobeEvery, asks again.
	misses    int
	quiet     bool
	quietJobs int       // jobs since the last request while quiet
	lastProbe time.Time // when the last request went out while quiet
}

// StatusMissLimit is how many status requests in a row may go unanswered
// before a printer is treated as one that does not answer.
const StatusMissLimit = 2

// StatusReprobeJobs and StatusReprobeEvery: a printer treated as not answering
// is asked again on every 20th job, or the first job 10 minutes after it was
// last asked, whichever comes first.
const (
	StatusReprobeJobs  = 20
	StatusReprobeEvery = 10 * time.Minute
)

// probeDue says whether this send asks for status. job is false for the
// close-off, which follows the decision but does not count as a job.
func (l *printerLine) probeDue(now time.Time, job bool) bool {
	if !l.quiet {
		return true
	}
	if job {
		l.quietJobs++
	}
	return l.quietJobs >= StatusReprobeJobs || now.Sub(l.lastProbe) >= StatusReprobeEvery
}

// noteAnswer records how a status request went, and logs a switch.
func (b *Bridge) noteAnswer(name string, l *printerLine, done transport.Done) {
	switch done {
	case transport.DoneConfirmed:
		if l.quiet {
			b.logf("printer %s: answers the status request again; asking after every job", name)
		}
		l.misses, l.quiet = 0, false
	case transport.DoneNoReply, transport.DoneClosed:
		l.misses++
		switch {
		case l.quiet:
			l.quietJobs, l.lastProbe = 0, b.now()
		case l.misses >= StatusMissLimit:
			l.quiet, l.quietJobs, l.lastProbe = true, 0, b.now()
			b.logf("printer %s: %d status requests in a row unanswered; skipping it and pausing after each job, asking again every %d jobs or %s",
				name, l.misses, StatusReprobeJobs, StatusReprobeEvery)
		}
	}
}

// Prober asks a printer target a short question (the `GS I` identity query).
type Prober func(target string, cmd []byte) ([]byte, error)

// Sweeper lists the printer candidates this box can see. Its result is
// REPORTED, never routed to: the daemon prints only to what the server assigned
// (master-plan task 49).
type Sweeper func(ctx context.Context) ([]api.DiscoveredPrinter, error)

// Bridge is one enrolled device's print loop.
type Bridge struct {
	Client *api.Client
	Cfg    *config.Config

	Send  Sender
	Probe Prober
	// DonePauseMin is the floor of the pause after a tcp:// job, whether or
	// not its printer answered the status request. 0 means DonePauseMin.
	DonePauseMin time.Duration
	// Discover runs the LAN + USB sweep. nil disables discovery entirely.
	Discover Sweeper

	PollInterval      time.Duration
	HeartbeatInterval time.Duration
	AckTimeout        time.Duration
	// SweepInterval is the MINIMUM gap between sweeps (discover.SweepInterval).
	SweepInterval time.Duration

	Logf func(format string, args ...any)
	Now  func() time.Time
	// Wait blocks for d or until ctx ends. Injectable so the revoked-token
	// backoff is provable in a unit test without 18 minutes of real time.
	Wait func(ctx context.Context, d time.Duration) error

	lastHeartbeat time.Time
	hostname      string

	// mu guards the sweep's state: the sweep runs on its own goroutine so a
	// 10-second probe of a venue's /24 can never delay a receipt.
	mu         sync.Mutex
	discovered []api.DiscoveredPrinter
	lastSweep  time.Time
	sweeping   bool
	// started/startedAt mark the daemon's first cycle; printersAssigned
	// mirrors len(Cfg.Printers). All three are read by the sweep goroutine
	// (SIGUSR1) and so live under mu rather than being read off Cfg there.
	started          bool
	startedAt        time.Time
	printersAssigned int

	linesMu sync.Mutex
	lines   map[string]*printerLine
	// inflight counts jobs whose printer goroutine has not acked yet.
	inflight sync.WaitGroup
}

// New builds a Bridge for an enrolled config with production defaults.
func New(cfg *config.Config) *Bridge {
	host, err := os.Hostname()
	if err != nil {
		host = ""
	}
	b := &Bridge{
		Client:            api.New(cfg.ServerURL, cfg.Token),
		Cfg:               cfg,
		Send:              transport.SendConfirmed,
		Probe:             transport.Query,
		PollInterval:      DefaultPollInterval,
		HeartbeatInterval: DefaultHeartbeatInterval,
		AckTimeout:        DefaultAckTimeout,
		SweepInterval:     discover.SweepInterval,
		Now:               time.Now,
		hostname:          host,
	}
	b.Discover = b.sweepAroundPrints
	return b
}

func (b *Bridge) logf(format string, args ...any) {
	if b.Logf != nil {
		b.Logf(format, args...)
	}
}

func (b *Bridge) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

func (b *Bridge) defaults() {
	if b.Send == nil {
		b.Send = transport.SendConfirmed
	}
	if b.Probe == nil {
		b.Probe = transport.Query
	}
	if b.PollInterval <= 0 {
		b.PollInterval = DefaultPollInterval
	}
	if b.HeartbeatInterval <= 0 {
		b.HeartbeatInterval = DefaultHeartbeatInterval
	}
	if b.DonePauseMin <= 0 {
		b.DonePauseMin = DonePauseMin
	}
	if b.AckTimeout <= 0 {
		b.AckTimeout = DefaultAckTimeout
	}
	if b.SweepInterval <= 0 {
		b.SweepInterval = discover.SweepInterval
	}
	if b.Wait == nil {
		b.Wait = sleepCtx
	}
	b.mu.Lock()
	if !b.started {
		b.started = true
		b.startedAt = b.now()
		b.printersAssigned = len(b.Cfg.Printers)
	}
	b.mu.Unlock()
}

// sleepCtx is the production Wait: a timer that a cancelled context beats.
func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// sweepAroundPrints is the production sweeper (this box's own /24 on TCP 9100
// plus its Linux USB printer nodes) that keeps out of a printer's way: a
// printer that is busy with a job right now is not dialled or asked `GS I` (a
// cheap head serves one connection at a time). It is reported as answering,
// because it plainly is there, but without an identity.
func (b *Bridge) sweepAroundPrints(ctx context.Context) ([]api.DiscoveredPrinter, error) {
	return discover.Sweep(ctx, discover.Options{
		Dial:  b.sweepDial,
		Probe: b.sweepProbe,
	})
}

// sweepDial is the sweep's TCP connect, skipped (and reported as answering)
// while the printer is busy or inside the pause after its last job.
func (b *Bridge) sweepDial(ctx context.Context, address string) error {
	release, ok := b.tryLine("tcp://" + address)
	if !ok {
		return nil
	}
	defer release()
	d := net.Dialer{Timeout: discover.DialTimeout}
	conn, err := d.DialContext(ctx, "tcp", address)
	if err != nil {
		return err
	}
	return conn.Close()
}

// sweepProbe is the sweep's `GS I` query, skipped the same way as sweepDial.
func (b *Bridge) sweepProbe(target string, cmd []byte) ([]byte, error) {
	release, ok := b.tryLine(target)
	if !ok {
		return nil, nil
	}
	defer release()
	return b.Probe(target, cmd)
}

// SweepNow runs a sweep immediately, ignoring SweepInterval. It is what SIGUSR1
// is wired to: an installer standing at the counter must not have to wait out
// the interval to see the printer they just plugged in.
func (b *Bridge) SweepNow(ctx context.Context) {
	b.defaults()
	b.startSweep(ctx, true)
}

// sweepIfDue starts a background sweep when one is due. It never blocks the
// caller and never runs two at once.
func (b *Bridge) sweepIfDue(ctx context.Context) { b.startSweep(ctx, false) }

// sweepIntervalLocked is SETUP MODE: a box with no printer assigned, inside its
// first SetupWindow, sweeps every SetupSweepInterval instead of every ten
// minutes. Both conditions matter — a box that already prints must not scan a
// venue's /24 once a minute, and a box that has waited 15 minutes for an
// assignment is waiting on a human.
//
// It never SLOWS a caller-set interval (a test's 10 ms stays 10 ms): the setup
// value is a ceiling, not an override. Call with mu held.
func (b *Bridge) sweepIntervalLocked() time.Duration {
	interval := b.SweepInterval
	if interval <= 0 {
		interval = discover.SweepInterval
	}
	inSetup := b.printersAssigned == 0 && !b.startedAt.IsZero() &&
		b.now().Sub(b.startedAt) < SetupWindow
	if inSetup && interval > SetupSweepInterval {
		return SetupSweepInterval
	}
	return interval
}

func (b *Bridge) startSweep(ctx context.Context, force bool) {
	if b.Discover == nil {
		return
	}
	b.mu.Lock()
	due := force || b.lastSweep.IsZero() || b.now().Sub(b.lastSweep) >= b.sweepIntervalLocked()
	if !due || b.sweeping {
		b.mu.Unlock()
		return
	}
	b.sweeping = true
	b.lastSweep = b.now()
	b.mu.Unlock()

	// Detached: the sweep must outlive one poll tick, and a cancelled parent
	// mid-sweep would leave `sweeping` stuck true.
	go func() {
		defer func() {
			b.mu.Lock()
			b.sweeping = false
			b.mu.Unlock()
		}()
		found, err := b.Discover(context.WithoutCancel(ctx))
		if err != nil {
			b.logf("printer discovery failed (nothing else is affected): %v", err)
			return
		}
		if len(found) > api.MaxDiscovered {
			found = found[:api.MaxDiscovered]
		}
		b.mu.Lock()
		b.discovered = found
		b.mu.Unlock()
		b.logf("printer discovery: %d candidate(s) visible from this box", len(found))
	}()
}

// Discovered returns the last sweep's candidates. They are display data for the
// manager page and nothing else — never an input to selectPrinter.
func (b *Bridge) Discovered() []api.DiscoveredPrinter {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.discovered) == 0 {
		return nil
	}
	out := make([]api.DiscoveredPrinter, len(b.discovered))
	copy(out, b.discovered)
	return out
}

// Run polls until the context is cancelled. It returns for a signal or a
// genuine fault — NEVER for a rejected token, which backs off in place
// (waitOutRevocation) rather than exiting into a systemd restart loop.
func (b *Bridge) Run(ctx context.Context) error {
	b.defaults()
	b.logf("bridge %s starting: device %s, venue %s, %d printer(s) assigned, polling every %s",
		version.Version, b.Cfg.DeviceID, b.Cfg.VenueID, len(b.Cfg.Printers), b.PollInterval)

	ticker := time.NewTicker(b.PollInterval)
	defer ticker.Stop()
	for {
		if err := b.Tick(ctx); err != nil {
			if errors.Is(err, ErrRevoked) {
				if waitErr := b.waitOutRevocation(ctx, err); waitErr != nil {
					return waitErr
				}
				continue
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Everything else is transient — a venue's uplink, a deploy, a
			// printer that is off. Keep polling; the queue is the point.
			b.logf("poll cycle failed (will retry): %v", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// waitOutRevocation is what a rejected token does INSTEAD of exiting.
//
// Issue #9: the old code returned ErrRevoked, `serve` exited 1, systemd
// restarted it 5 s later, and one mis-pointed box produced 260 restarts / 560
// rejected heartbeats in three hours — until production's login limiter
// answered 429 and the box stayed locked out after the real fault was fixed.
//
// So the process stays up and keeps its place: polling stops (a revoked device
// has no jobs to claim), ONE line says what is wrong and how to fix it, and
// the heartbeat — exactly one request per step — retries on RevokedBackoff.
// bridge.json is re-read before each attempt, because the fix is another
// process (`orderly-print-bridge enroll`) writing that file; picking it up
// here is what makes a re-enrolment take effect without a restart.
//
// It returns nil when a heartbeat succeeds (resume polling), and only ever
// errors with the context's error.
func (b *Bridge) waitOutRevocation(ctx context.Context, cause error) error {
	b.logf("POLLING STOPPED — %v. This device's token is not valid on %s: it was reset or revoked in Orderly, "+
		"or this box is pointed at the wrong Orderly. Nothing will print until that is fixed. "+
		"Fix: in Orderly (Admin › Boxes) reset the box to issue a new setup code, then on the box run "+
		"`orderly-print-bridge enroll --server %s --code <new code>`. "+
		"This daemon stays up, retries the heartbeat after 1, 2, 5 then every 10 minutes, and re-reads %s "+
		"before each try — a new enrolment resumes printing with no restart.",
		cause, b.Cfg.ServerURL, b.Cfg.ServerURL, b.Cfg.Path())

	for attempt := 0; ; attempt++ {
		if err := b.Wait(ctx, jitter(backoffStep(attempt))); err != nil {
			return err
		}
		b.reloadConfig()
		// Force the one attempt this step is allowed: heartbeatIfDue would
		// otherwise skip it inside HeartbeatInterval.
		b.lastHeartbeat = time.Time{}
		err := b.heartbeatIfDue(ctx)
		switch {
		case err == nil:
			b.logf("device token accepted by %s again — polling resumed", b.Cfg.ServerURL)
			return nil
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(err, ErrRevoked):
			// Still rejected. Deliberately silent: the line above already said
			// everything true, and repeating it hourly is the noise this fix
			// exists to remove.
		default:
			// A different failure (uplink, deploy) on the same schedule — say
			// it, because it changes what the operator should look at.
			b.logf("still not printing: heartbeat to %s failed: %v", b.Cfg.ServerURL, err)
		}
	}
}

// backoffStep is RevokedBackoff with its last step repeating forever.
func backoffStep(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	if attempt >= len(RevokedBackoff) {
		attempt = len(RevokedBackoff) - 1
	}
	return RevokedBackoff[attempt]
}

// jitter spreads d by ±RevokedBackoffJitter so a fleet revoked at once does
// not come back in lockstep.
func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	spread := (rand.Float64()*2 - 1) * RevokedBackoffJitter
	return time.Duration(float64(d) * (1 + spread))
}

// reloadConfig re-reads the config file and adopts it when the identity on
// disk differs from the one in memory — `orderly-print-bridge enroll` is a
// SEPARATE process writing bridge.json, and a running daemon that never looks
// again is a daemon that needs a restart to recover. LoadFrom is a stat + a
// ~400-byte read + one Unmarshal, so once per backoff step costs nothing.
//
// Only ever called from the Run goroutine.
func (b *Bridge) reloadConfig() bool {
	path := b.Cfg.Path()
	if path == "" {
		return false
	}
	fresh, err := config.LoadFrom(path)
	if err != nil || !fresh.Enrolled() {
		return false
	}
	if fresh.Token.Reveal() == b.Cfg.Token.Reveal() && fresh.ServerURL == b.Cfg.ServerURL {
		return false
	}
	b.logf("a new enrolment is on disk at %s (device %s, venue %s, server %s); adopting it",
		path, fresh.DeviceID, fresh.VenueID, fresh.ServerURL)
	b.Cfg = fresh
	b.Client = api.New(fresh.ServerURL, fresh.Token)
	b.lastHeartbeat = time.Time{}
	b.mu.Lock()
	b.printersAssigned = len(fresh.Printers)
	// A fresh enrolment is a fresh setup: the operator who just re-enrolled
	// is standing at the counter, so the 60 s setup sweep re-opens for them.
	b.startedAt = b.now()
	b.mu.Unlock()
	return true
}

// Tick runs one heartbeat-if-due + poll + (maybe) one job. Exported so tests
// can drive the loop deterministically instead of sleeping.
func (b *Bridge) Tick(ctx context.Context) error {
	b.defaults()
	// Started before the heartbeat so the first heartbeat after a sweep carries
	// its result; it returns immediately either way.
	b.sweepIfDue(ctx)
	if err := b.heartbeatIfDue(ctx); err != nil {
		return err
	}
	resp, err := b.Client.Poll(ctx)
	if err != nil {
		return b.classify(err)
	}
	if resp.Job == nil {
		return nil
	}
	return b.handle(ctx, resp.Job)
}

// classify turns an auth rejection into ErrRevoked, which parks the loop.
//
// 429 is in the list on purpose: on the bearer path Orderly answers
// too_many_failed_authentications from a per-IP window (20 in 15 min) after
// repeated 401s — the poll endpoint has no limiter and the heartbeat throttle
// is a SQL predicate, so a 429 here can only mean "locked out for rejecting".
// Treating it as transient kept a locked-out box hammering every 3 s for the
// whole window and never re-reading bridge.json (v1.2.0 review).
func (b *Bridge) classify(err error) error {
	if api.IsStatus(err, http.StatusUnauthorized) || api.IsStatus(err, http.StatusForbidden) || api.IsStatus(err, http.StatusTooManyRequests) {
		return fmt.Errorf("%w (%v)", ErrRevoked, err)
	}
	return err
}

// PrintersDiscovered is what the heartbeat reports. In v1 the printer address
// is configured on the server and there is no network sweep (LD-18 moved
// discovery to Phase 4), so this is the count of printers Orderly has assigned
// to this device. Zero is a normal state — it is precisely what lets the
// manager page say "no printer yet" instead of leaving the box silent
// (master-plan task 24).
func (b *Bridge) PrintersDiscovered() int { return len(b.Cfg.Printers) }

func (b *Bridge) heartbeatIfDue(ctx context.Context) error {
	if !b.lastHeartbeat.IsZero() && b.now().Sub(b.lastHeartbeat) < b.HeartbeatInterval {
		return nil
	}
	resp, err := b.Client.Heartbeat(ctx, api.HeartbeatRequest{
		Version:            version.Version,
		OS:                 runtime.GOOS,
		Arch:               runtime.GOARCH,
		Hostname:           b.hostname,
		PrintersDiscovered: b.PrintersDiscovered(),
		Discovered:         b.Discovered(),
	})
	if err != nil {
		return b.classify(err)
	}
	b.lastHeartbeat = b.now()
	b.applyPrinters(resp.Printers)
	return nil
}

// applyPrinters persists a changed printer assignment so a restart with no
// network still knows where to print the backlog.
func (b *Bridge) applyPrinters(printers []api.Printer) {
	if samePrinters(b.Cfg.Printers, printers) {
		return
	}
	b.Cfg.Printers = printers
	b.mu.Lock()
	b.printersAssigned = len(printers)
	b.mu.Unlock()
	if err := b.Cfg.Save(); err != nil {
		b.logf("could not persist the printer assignment: %v", err)
		return
	}
	b.logf("printer assignment updated: %d printer(s)", len(printers))
}

func samePrinters(a, bb []api.Printer) bool {
	if len(a) != len(bb) {
		return false
	}
	for i := range a {
		if a[i] != bb[i] {
			return false
		}
	}
	return true
}

// jobOutcome is what one attempt produced.
type jobOutcome struct {
	printed bool
	// voided means the server already terminated the job (artifact 410): ack
	// `voided`, which artifact.get.ts names as the expected daemon answer.
	voided    bool
	bytes     int
	reason    string
	detail    string
	retryable bool
	// noAck means: say nothing and let the server re-queue or reclaim. Used
	// when the lease was lost (409) or the artifact could not be fetched at
	// all — acking a job we do not hold is noise at best.
	noAck bool
	err   error
}

func (b *Bridge) handle(ctx context.Context, job *api.Job) error {
	printer, reason := b.selectPrinter(job)
	if printer == nil {
		b.logf("job %s (%s): %s — nothing printed", job.ID, job.Kind, reason)
		return b.ack(ctx, job, api.Failed("", api.FailNoPrinter, reason, 0, false))
	}

	// One budget for artifact + raster + wait + write, so a wedged printer can
	// never hold a claim past the server's lease.
	jobCtx, cancel := context.WithTimeout(ctx, b.AckTimeout)
	claimed := b.now()

	done := make(chan jobOutcome, 1)
	go func() { done <- b.execute(jobCtx, job, *printer, claimed) }()

	// The ack happens on this goroutine, which may outlive Tick: a printer that
	// is paused or stalled must not hold up the other printers on the box.
	finished := make(chan error, 1)
	b.inflight.Add(1)
	go func() {
		defer b.inflight.Done()
		defer cancel()
		var err error
		select {
		case out := <-done:
			err = b.report(ctx, job, *printer, out)
		case <-jobCtx.Done():
			if ctx.Err() != nil {
				err = ctx.Err()
				break
			}
			// Bytes written is unknown, so this is terminal, not retryable —
			// the honest reading of "we do not know whether paper moved".
			b.logf("job %s (%s): did not finish within %s; acking failed{timeout}", job.ID, job.Kind, b.AckTimeout)
			err = b.ack(ctx, job, api.Failed(printer.ID, api.FailTimeout,
				fmt.Sprintf("no result within the %s ack window; bytes written unknown", b.AckTimeout), 0, false))
		}
		finished <- err
	}()

	t := time.NewTimer(DetachAfter)
	defer t.Stop()
	select {
	case err := <-finished:
		return err
	case <-t.C:
		b.logf("job %s (%s): %s is still taking it after %s; polling goes on, it is acked when it ends",
			job.ID, job.Kind, printer.Name, DetachAfter)
		go func() {
			if err := <-finished; err != nil && ctx.Err() == nil {
				b.logf("job %s (%s): late ack failed: %v", job.ID, job.Kind, err)
			}
		}()
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// WaitForPrinters blocks until every job handed to a printer has been acked.
func (b *Bridge) WaitForPrinters() { b.inflight.Wait() }

func (b *Bridge) execute(ctx context.Context, job *api.Job, printer api.Printer, claimed time.Time) jobOutcome {
	artifact, err := b.Client.Artifact(ctx, job.ID)
	if err != nil {
		switch {
		case api.IsStatus(err, http.StatusGone):
			// Voided (the cashier printed in the browser) or expired. Already
			// terminal server-side; ack `voided` and print nothing.
			return jobOutcome{voided: true, detail: "artifact_gone: the job was voided or expired before it printed", err: err}
		case api.IsStatus(err, http.StatusConflict):
			// lease_lost: the server reclaimed this lease and RE-QUEUED the
			// job. Abandon it silently — acking would fight the re-queue, and
			// the next poll picks it up properly.
			return jobOutcome{noAck: true, err: err}
		case api.IsStatus(err, http.StatusNotImplemented):
			// kind_not_renderable_yet — the S5 slip-route seam. Terminal:
			// waiting will not make the server grow a renderer.
			return jobOutcome{reason: api.FailRenderFailed,
				detail: "the server cannot render this job kind yet (kind_not_renderable_yet)", err: err}
		case api.IsStatus(err, http.StatusBadGateway):
			// The render app failed. Zero bytes reached paper, so a retry is
			// both safe and likely to work.
			return jobOutcome{reason: api.FailRenderFailed, retryable: true,
				detail: "the render service could not produce the receipt", err: err}
		case api.IsStatus(err, http.StatusUnauthorized):
			return jobOutcome{noAck: true, err: b.classify(err)}
		case api.IsStatus(err, http.StatusForbidden):
			// job_not_owned — not ours, or gone. The ack would 403 too.
			return jobOutcome{noAck: true, err: err}
		default:
			// A transient fetch failure: stay silent and let the lease reclaim it.
			return jobOutcome{noAck: true, err: err}
		}
	}

	img, _, err := image.Decode(bytes.NewReader(artifact))
	if err != nil {
		return jobOutcome{reason: api.FailRenderFailed,
			detail: "the artifact was not a decodable image",
			err:    fmt.Errorf("artifact is not a decodable image: %w", err)}
	}

	// The width gate. This is checked BEFORE encoding as well as inside
	// escpos (NoResample) so the failure is named precisely and no bytes are
	// ever built for the wrong head.
	got := img.Bounds().Dx()
	if printer.WidthDots <= 0 {
		return jobOutcome{reason: api.FailRenderFailed,
			detail: "this printer has no paper width configured",
			err:    fmt.Errorf("printer %s has no paper width configured", printer.Name)}
	}
	if got != printer.WidthDots {
		detail := fmt.Sprintf("artifact is %d dots wide but this printer prints %d; refusing to resample", got, printer.WidthDots)
		return jobOutcome{reason: api.FailRenderFailed, detail: detail,
			err: fmt.Errorf("artifact is %d dots wide but %s prints %d dots; refusing to resample",
				got, printer.Name, printer.WidthDots)}
	}

	opts := escpos.Options{
		Width:          printer.WidthDots,
		Threshold:      thresholdOrDefault(printer.Threshold),
		BandHeight:     bandOrDefault(printer.BandHeight),
		NoResample:     true,
		LeftMarginDots: printer.LeftMarginDots,
		// Empty (every server before this field existed) means a full cut,
		// which is what the bench proved this head honours.
		CutMode: printer.CutMode,
	}
	if printer.LeftMarginDots > 0 {
		// Say it on every print: it is a per-printer server setting a venue can
		// change without telling anyone, and a raster wider than the head is a
		// paper symptom whose cause is otherwise invisible.
		b.logf("job %s: left margin %d dots on %s (raster %d dots wide)",
			job.ID, printer.LeftMarginDots, printer.Name, printer.WidthDots+printer.LeftMarginDots)
	}
	enc, err := escpos.EncodeJob(img, opts)
	if err != nil {
		return jobOutcome{reason: api.FailRenderFailed, detail: err.Error(), err: err}
	}

	return b.deliver(ctx, printer, enc, claimed)
}

// lineKey names a printer for the per-printer state: two roles (receipt and
// kitchen) pointing at one head must share it, and "tcp://h" and "tcp://h:9100"
// are the same head.
func lineKey(target string) string {
	if rest, ok := strings.CutPrefix(target, "tcp://"); ok && !strings.Contains(rest, ":") {
		return target + ":9100"
	}
	return target
}

func (b *Bridge) line(target string) *printerLine {
	b.linesMu.Lock()
	defer b.linesMu.Unlock()
	if b.lines == nil {
		b.lines = map[string]*printerLine{}
	}
	key := lineKey(target)
	l := b.lines[key]
	if l == nil {
		l = &printerLine{slot: make(chan struct{}, 1)}
		b.lines[key] = l
	}
	return l
}

// tryLine takes a printer's slot only if it is free and the pause after its
// last job is over (busyUntil is read under the slot).
func (b *Bridge) tryLine(target string) (func(), bool) {
	l := b.line(target)
	select {
	case l.slot <- struct{}{}:
		if b.now().Before(l.busyUntil) {
			<-l.slot
			return nil, false
		}
		return func() { <-l.slot }, true
	default:
		return nil, false
	}
}

// pausedTotal is the time l has spent in the bridge's own pause between jobs,
// up to now.
func (l *printerLine) pausedTotal(now time.Time) time.Duration {
	l.pmu.Lock()
	defer l.pmu.Unlock()
	p := l.paused
	if !l.pauseFrom.IsZero() {
		p += now.Sub(l.pauseFrom)
	}
	return p
}

// backToBack says whether a job starting now follows the previous one closely
// enough that ESC @ must be left out. Call with the slot held.
func (b *Bridge) backToBack(l *printerLine) bool {
	return b.now().Sub(l.busyUntil) < InitAfterIdle
}

// takeSlot waits for l's slot. The wait is given up when the time not spent
// in the bridge's own pause passes HoldLimit, or the whole wait from the claim
// passes holdCap, or ctx ends.
//
// The waiter stays in ONE blocking send on the slot for the whole wait, so
// waiters are served in the order they arrived (Go queues blocked senders
// first in, first out) and jobs print in claim order. A watcher goroutine
// checks the limits every holdTick and closes giveUp when one passes.
func (b *Bridge) takeSlot(ctx context.Context, l *printerLine, claimed time.Time) (held bool, err error) {
	select {
	case l.slot <- struct{}{}:
		return true, nil
	default:
	}
	pausedAt := l.pausedTotal(b.now())
	giveUp, stop := make(chan struct{}), make(chan struct{})
	defer close(stop)
	go func() {
		tick := time.NewTicker(holdTick)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				now := b.now()
				waited := now.Sub(claimed)
				if waited-(l.pausedTotal(now)-pausedAt) > HoldLimit || waited > holdCap(b.AckTimeout) {
					close(giveUp)
					return
				}
			}
		}
	}()
	select {
	case l.slot <- struct{}{}:
		return true, nil
	case <-giveUp:
		return false, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// deliver sends one encoded job, owning the printer's slot for the whole time:
// first any recovery the printer is owed, then the image, then the trailer.
func (b *Bridge) deliver(ctx context.Context, printer api.Printer, enc *escpos.Job, claimed time.Time) jobOutcome {
	target := printer.Target()
	l := b.line(target)
	// Wait for the job before this one to be wholly off our socket (a paused
	// printer is still taking it). Past HoldLimit of time the printer itself
	// kept the line (the bridge's pauses between jobs do not count), or
	// holdCap in all, hand the job back.
	held, herr := b.takeSlot(ctx, l, claimed)
	if herr != nil {
		return jobOutcome{noAck: true, err: fmt.Errorf("printer %s stayed busy with an earlier send: %w", printer.Name, herr)}
	}
	if !held {
		detail := fmt.Sprintf("held back: %s was still taking earlier jobs (%s of its own time, or %s in all); nothing of this one was sent",
			printer.Name, HoldLimit, holdCap(b.AckTimeout))
		return jobOutcome{bytes: 0, reason: api.FailOffline, retryable: true, detail: detail, err: errors.New(detail)}
	}
	defer func() { <-l.slot }()
	isTCP := strings.HasPrefix(target, "tcp://")

	// The transport gives up before the job's watchdog, so a stall is acked
	// as failed{partial} with the acknowledged count, not as an unknown.
	sendCtx := ctx
	if dl, ok := ctx.Deadline(); ok {
		margin := min(5*time.Second, b.AckTimeout/10)
		var cancel context.CancelFunc
		sendCtx, cancel = context.WithDeadline(ctx, dl.Add(-margin))
		defer cancel()
	}

	if err := b.settle(ctx, l); err != nil {
		return jobOutcome{noAck: true, err: err}
	}

	if l.recovery != nil {
		// The close-off's rows are blank and few; the floor covers them.
		wait := b.DonePauseMin
		probe := isTCP && l.probeDue(b.now(), false)
		// The dial-retry budget counts from here, after the settle, so a
		// long pause behind the previous job does not eat the retries.
		rec := l.recovery
		s, err := b.sendRetrying(sendCtx, b.now(), printer.Name, l, target, answerWait(probe, wait), func() [][]byte { return [][]byte{rec} })
		n := s.Bytes
		if err != nil {
			// What the printer acknowledged is done; only the rest stays owed
			// (resending from byte 0 could replay real header bytes after the
			// band closed, and those print). THIS job sent nothing, so it is
			// retryable with zero bytes — counting the recovery's bytes would
			// make the server fail a job that never printed.
			if n > 0 && n < len(l.recovery) {
				l.recovery = l.recovery[n:]
			}
			detail := fmt.Sprintf("held back: %s has not taken the reset after an interrupted print (%d recovery byte(s) sent): %v",
				printer.Name, n, err)
			return jobOutcome{bytes: 0, reason: api.FailOffline, retryable: true, detail: truncate(detail), err: errors.New(detail)}
		}
		b.logf("printer %s: interrupted print closed off (%d byte(s): image completed with blank rows, fed, cut, reset); nothing was reprinted",
			printer.Name, n)
		l.recovery = nil
		l.ready = false // the next job starts from ESC @
		l.recut = false // the close-off carried its own feed and cut
		b.markDone(printer.Name, "the close-off", l, s, 0, wait, MinJobGap, isTCP && !probe)
		if err := b.settle(ctx, l); err != nil {
			return jobOutcome{noAck: true, err: err}
		}
	}

	wait := b.donePause(enc.Rows)
	probe := isTCP && l.probeDue(b.now(), true)
	// ESC @ unless the job is back-to-back behind one that went through whole
	// (l.ready and backToBack; see printerLine.ready). The choice is made per
	// attempt (a zero-byte failure past InitAfterIdle clears l.ready, and a
	// retry can itself pass InitAfterIdle, so the retry may carry the reset),
	// and sent is the variant that went, so a partial write is closed off
	// against the bytes it really sent. A printer owed a re-cut (l.recut)
	// gets the job's own feed and cut first, as a separate part; its bytes are
	// not the job's, so they are taken off the count before anything else.
	full, sent := enc, enc
	var prefix []byte
	s, err := b.sendRetrying(sendCtx, b.now(), printer.Name, l, target, answerWait(probe, wait), func() [][]byte {
		sent = full
		if l.ready && b.backToBack(l) {
			sent = full.WithoutInit()
		}
		prefix = nil
		if l.recut {
			prefix = full.Trailer
			return [][]byte{prefix, sent.Image, sent.Trailer}
		}
		return [][]byte{sent.Image, sent.Trailer}
	})
	enc = sent
	n := s.Bytes
	if len(prefix) > 0 && n >= len(prefix) {
		l.recut = false
		b.logf("printer %s: sent a feed and cut ahead of this job (%d byte(s)), because a connection attempt failed right behind the previous job and its cut may have been lost",
			printer.Name, len(prefix))
	}
	if err != nil {
		if n > 0 && n <= len(prefix) {
			// Only the re-cut reached the printer, none of this job: nothing
			// printed, so it is retryable with zero bytes, like a close-off
			// that did not get through. A re-cut not taken whole stays owed.
			detail := fmt.Sprintf("held back: %s took %d of the %d feed-and-cut byte(s) sent ahead of this job and nothing of the job: %v",
				printer.Name, n, len(prefix), err)
			return jobOutcome{bytes: 0, reason: api.FailOffline, retryable: true, detail: truncate(detail), err: errors.New(detail)}
		}
		if n > 0 {
			n -= len(prefix) // the job's own bytes; the re-cut went whole
		}
		if n > 0 {
			// TERMINAL. Paper moved; a retry prints a second copy. The server
			// re-derives this from bytesWritten too (ack.ts rule 2). Recorded
			// HERE, not in report: if the ack window already closed, this
			// goroutine is the only one that knows the printer is mid-image.
			l.recovery = enc.Recovery(n)
			var where string
			if n < len(enc.Image) {
				where = fmt.Sprintf("stalled inside the image (%d of %d image bytes reached the printer; feed and cut not sent)", n, len(enc.Image))
			} else {
				where = fmt.Sprintf("image complete, but the feed and cut did not reach the printer (%d of %d trailer bytes)", n-len(enc.Image), len(enc.Trailer))
			}
			detail := where + ": " + err.Error()
			b.logf("printer %s: %s — it will be closed off with blank rows and a cut before the next job; this job is NOT reprinted", printer.Name, where)
			return jobOutcome{bytes: n, reason: api.FailPartial, retryable: false,
				detail: truncate(detail), err: err}
		}
		return jobOutcome{bytes: 0, reason: api.FailOffline, retryable: true,
			detail: truncate(err.Error()), err: err}
	}
	n -= len(prefix)
	l.ready = true
	b.markDone(printer.Name, fmt.Sprintf("a %d-row job", enc.Rows), l, s, enc.Rows, wait,
		max(MinJobGap, printSettle+time.Duration(enc.Rows)*time.Second/PrintRowsPerSecond), isTCP && !probe)
	return jobOutcome{printed: true, bytes: n}
}

// answerWait is how long a send waits for the status answer: none when the
// request is skipped, else the fallback pause capped at DoneAnswerMax.
func answerWait(probe bool, wait time.Duration) time.Duration {
	if !probe {
		return 0
	}
	return min(wait, DoneAnswerMax)
}

// markDone sets when the next job may start on l, by how the end of printing
// was established, and logs which way it went. rows is the job's length (0
// for the close-off); wait is the pause for the print, answered or not,
// counted from the last byte acknowledged (the send waited up to DoneAnswerMax
// of it for an answer);
// unchecked is the old estimate, kept for transports that send no status
// request (usb:, file:); skipped means a tcp:// send left the request out
// because the printer has not been answering.
func (b *Bridge) markDone(name, what string, l *printerLine, s transport.Sent, rows int, wait, unchecked time.Duration, skipped bool) {
	now := b.now()
	if !skipped {
		b.noteAnswer(name, l, s.Done)
	}
	switch {
	case s.Done == transport.DoneConfirmed:
		// An answer never makes the wait shorter than the fallback pause
		// (donePause: DonePauseMin, or the print at DoneRowsPerSecond if
		// longer). A printer can answer GS r 1 as soon as the command reaches
		// it, before the paper has moved (Ariash, 26 Dec 2026: the ticket was
		// reported finished 1.4-1.8 s in, and 12 of 45 receipts dialled soon
		// after came out joined to it with no cut), so an answer proves
		// nothing about the paper.
		rest := max(0, wait-s.Waited)
		l.busyUntil = now.Add(rest + MinJobGap)
		b.logf("printer %s: %s taken whole (status answered %d ms after its last byte; that says the printer has the data, not that it has printed); next job in %s",
			name, what, s.Waited.Milliseconds(), rest+MinJobGap)
	case s.Done == transport.DoneNoReply || s.Done == transport.DoneClosed:
		// The pause counts from the last byte acknowledged, so the time
		// already spent waiting for an answer is not paid twice.
		l.busyUntil = now.Add(wait - s.Waited + MinJobGap)
		b.logf("printer %s: %s: no answer to the status request (%s after %d ms); pausing %s for the print, then %s",
			name, what, s.Done, s.Waited.Milliseconds(), wait, MinJobGap)
	case skipped:
		l.busyUntil = now.Add(wait + MinJobGap)
		b.logf("printer %s: %s: status request skipped (the printer has not been answering); pausing %s for the print, then %s",
			name, what, wait, MinJobGap)
	default:
		l.busyUntil = now.Add(unchecked)
	}
}

// settle waits until the printer's previous job should be off the head.
func (b *Bridge) settle(ctx context.Context, l *printerLine) error {
	d := l.busyUntil.Sub(b.now())
	if d <= 0 {
		return ctx.Err()
	}
	l.pmu.Lock()
	l.pauseFrom = b.now()
	l.pmu.Unlock()
	err := b.Wait(ctx, d)
	l.pmu.Lock()
	l.paused += b.now().Sub(l.pauseFrom)
	l.pauseFrom = time.Time{}
	l.pmu.Unlock()
	return err
}

// sendRetrying sends, and retries only a send that reached the printer with
// ZERO bytes, on DialRetry, inside DialRetryBudget counted from start (the
// caller passes the time after its settle, so the pause behind the previous
// job does not eat the budget) — and
// not at all while the printer is marked down (printerLine.down).
//
// A zero-byte failure right behind a finished job on a tcp:// printer marks
// the printer owed a re-cut (printerLine.recut). backToBack is read before the
// attempt: the attempt itself can take a whole dial timeout.
func (b *Bridge) sendRetrying(ctx context.Context, start time.Time, name string, l *printerLine, target string, doneWait time.Duration, parts func() [][]byte) (transport.Sent, error) {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return transport.Sent{}, err
		}
		behind := b.backToBack(l)
		s, err := b.Send(ctx, target, doneWait, parts()...)
		if s.Stats.Connected {
			// One line per tcp:// send that reached the printer: how the
			// delivery went, for diagnosing a printer that pauses mid-ticket.
			b.logf("printer %s: tcp send: %s", name, s.Stats)
		}
		if err != nil && s.Bytes == 0 && behind && l.recovery == nil && strings.HasPrefix(target, "tcp://") {
			l.recut = true
		}
		if err != nil && (s.Bytes > 0 || !b.backToBack(l)) {
			// A half-taken job: the next thing sent starts with ESC @. A send
			// that reached nothing right behind the previous job keeps ready,
			// so its retry does not carry a reset into a printer that may
			// still be working; past InitAfterIdle the retry gets one anyway.
			l.ready = false
		}
		if err == nil || s.Bytes > 0 {
			l.down = false
			return s, err
		}
		if l.down || attempt >= len(DialRetry) {
			l.down = true
			return s, err
		}
		wait := DialRetry[attempt]
		if b.now().Add(wait).Sub(start) > DialRetryBudget {
			l.down = true
			return s, err
		}
		b.logf("printer %s: connection attempt %d reached nothing (%v); retrying in %s", name, attempt+1, err, wait)
		if werr := b.Wait(ctx, wait); werr != nil {
			return transport.Sent{}, err
		}
	}
}

func (b *Bridge) report(ctx context.Context, job *api.Job, printer api.Printer, out jobOutcome) error {
	switch {
	case out.noAck:
		b.logf("job %s (%s): %v — leaving it for the server to reclaim", job.ID, job.Kind, out.err)
		return out.err
	case out.printed:
		b.logf("job %s (%s): printed %d bytes on %s", job.ID, job.Kind, out.bytes, printer.Name)
		return b.ack(ctx, job, api.Printed(printer.ID, out.bytes))
	case out.voided:
		b.logf("job %s (%s): %v — acking voided, nothing printed", job.ID, job.Kind, out.err)
		return b.ack(ctx, job, api.Voided(printer.ID, out.detail))
	default:
		b.logf("job %s (%s): failed{%s} after %d byte(s) on %s: %v",
			job.ID, job.Kind, out.reason, out.bytes, printer.Name, out.err)
		return b.ack(ctx, job, api.Failed(printer.ID, out.reason, out.detail, out.bytes, out.retryable))
	}
}

// ack always runs on a fresh, short context: the job context may already be
// dead, and an unacked job is a job the venue watches expire.
func (b *Bridge) ack(ctx context.Context, job *api.Job, body api.AckRequest) error {
	ackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err := b.Client.Ack(ackCtx, job.ID, body); err != nil {
		return b.classify(err)
	}
	return nil
}

// selectPrinter decides where a job prints, and is where counsel finding 6
// lives. A server-named printer is a deliberate assignment and is obeyed.
//
// As merged, `poll.ts` claims a job ONLY when the role's printer belongs to
// this device, so `job.printer` is non-null on every job the server hands out
// and the branch below is defence rather than a normal path: it survives so a
// future welcome/test slip issued before any role exists still cannot be
// printed blind.
func (b *Bridge) selectPrinter(job *api.Job) (*api.Printer, string) {
	if job.Printer != nil && job.Printer.Address != "" {
		p := *job.Printer
		if p.WidthDots == 0 && job.Dots > 0 {
			p.WidthDots = job.Dots
		}
		return &p, ""
	}
	if job.Kind != api.KindWelcome && job.Kind != api.KindTest {
		return nil, "the server did not name a printer for this job"
	}
	return b.WelcomeTarget()
}

// WelcomeTarget applies the never-blind rule to the assigned printers.
func (b *Bridge) WelcomeTarget() (*api.Printer, string) {
	b.defaults()
	return selectWelcomeTarget(b.Cfg.Printers, b.Probe, b.logf)
}

func selectWelcomeTarget(candidates []api.Printer, probe Prober, logf func(string, ...any)) (*api.Printer, string) {
	switch len(candidates) {
	case 0:
		return nil, "no printer is configured for this device yet"
	case 1:
		p := candidates[0]
		return &p, ""
	}

	// More than one candidate: only a printer that ANSWERS `GS I` may receive
	// an unsolicited slip. Whether a given model answers is a per-model fact —
	// the Bixolon SRP-E300's behaviour is UNKNOWN as of this build and must be
	// observed on a bench, never assumed.
	var identified []api.Printer
	for _, c := range candidates {
		reply, err := probe(c.Target(), escpos.CmdIdentity)
		if err != nil {
			if !errors.Is(err, transport.ErrQueryUnsupported) {
				logf("identity query to %s failed: %v", c.Name, err)
			}
			continue
		}
		if len(reply) == 0 {
			continue
		}
		identified = append(identified, c)
	}
	if len(identified) == 1 {
		p := identified[0]
		return &p, ""
	}
	if len(identified) == 0 {
		return nil, fmt.Sprintf("%d printers are configured and none identified itself as an ESC/POS printer; "+
			"not sending a slip blind", len(candidates))
	}
	return nil, fmt.Sprintf("%d printers answered the identity query; "+
		"assign the receipt role in Orderly to say which one", len(identified))
}

// truncate keeps a driver string inside the server's 300-char `lastError`
// budget so nothing is silently cut mid-word on the manager surface.
func truncate(s string) string {
	const max = 280
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

func thresholdOrDefault(v int) uint8 {
	if v <= 0 || v > 255 {
		return 128
	}
	return uint8(v)
}

func bandOrDefault(v int) int {
	if v <= 0 {
		return 128
	}
	return v
}
