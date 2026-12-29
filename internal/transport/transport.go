// Package transport delivers a finished ESC/POS byte stream to a printer.
//
// Three target forms are supported, chosen by URI scheme:
//
//	tcp://HOST:9100     raw TCP socket to a network ESC/POS printer (universal)
//	usb:/dev/usb/lp0    a USB printer-class device node (Linux usblp, macOS/BSD)
//	usb:///dev/usb/lp0  the same thing with an authority-style scheme
//	file:///path/out    write the bytes to a file (dry run / capture)
//
// A bare path with no scheme (e.g. /dev/usb/lp0 or ./out.bin) still works —
// that is the spelling a `DevicePrinter` row carried before `usb:` existed, and
// the one an operator types. A bare path under /dev/ takes the device path
// (never created); anything else is a plain file write.
//
// `usb:` and `file:` differ in one deliberate way: a usb target is NEVER
// created. A device node exists or it does not, and creating a regular file at
// /dev/usb/lp0 because the printer was unplugged would turn "the printer is
// off" into a silent success that swallows every receipt.
package transport

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"
)

// DialTimeout bounds how long we wait to reach a network printer.
const DialTimeout = 8 * time.Second

// StallTimeout is how long a send may go with the printer taking NO data
// before it is given up. It is a no-progress limit, not a total: a printer that
// pauses for a paper roll change and then reads again finishes normally, while
// one that has stopped for good is reset after this long. Owner's option B
// (2026-12-21) put it at 45-60 s; 45 keeps a job inside the server's 2-minute
// lease with room for the wait behind an earlier job. A var for the tests.
var StallTimeout = 45 * time.Second

// progressTick is how often a stalled send re-checks whether the printer has
// taken anything.
const progressTick = 200 * time.Millisecond

// Dial opens the TCP connection to a printer. A var so a test can put a fake
// printer behind it.
var Dial = func(hostPort string, timeout time.Duration) (net.Conn, error) {
	return net.DialTimeout("tcp", hostPort, timeout)
}

// Send delivers data to the printer identified by target and returns THE
// NUMBER OF BYTES THAT REACHED IT.
//
// The byte count is not a nicety. A TCP write that stalls mid-stream errors
// after part of the receipt has already been printed; if the daemon treated
// that as retryable it would print a second legal invoice (counsel finding 4).
// The count is what lets the caller ack a terminal `failed{partial}` instead.
// On error the count is the bytes written before it, and may be > 0.
func Send(target string, data []byte) (int, error) {
	return SendContext(context.Background(), target, data)
}

// SendParts is SendContext with no deadline of its own.
func SendParts(target string, parts ...[]byte) (int, error) {
	return SendContext(context.Background(), target, parts...)
}

// SendContext is Send for a stream in several parts (the daemon sends a job's
// image and its feed+cut trailer as two): one connection or open, the parts
// written in order, so a stall is named by the part it hit.
//
// On tcp:// it does not return until the printer has acknowledged EVERY byte
// (Linux SIOCOUTQ; see unacked) — a write that returns has only handed bytes
// to this box's kernel, and the next job must not be dialled while this one is
// still in flight. It gives up only when the printer takes nothing for
// StallTimeout, or ctx ends; then the count is what the printer acknowledged,
// and the connection is reset rather than closed so the kernel stops feeding
// the dead job's tail into the printer. The caller closes the job off.
func SendContext(ctx context.Context, target string, parts ...[]byte) (int, error) {
	if strings.HasPrefix(target, "tcp://") {
		s, err := sendTCP(ctx, strings.TrimPrefix(target, "tcp://"), parts, 0)
		return s.Bytes, err
	}
	return sendLocal(target, parts)
}

// Done says how the end of a job's PRINTING (not its delivery) was established.
type Done int

const (
	// DoneUnchecked: no status request was sent (not tcp://, or no wait asked).
	DoneUnchecked Done = iota
	// DoneConfirmed: the printer answered the status request, which it does
	// only once it has worked through everything sent before it, the cut
	// included.
	DoneConfirmed
	// DoneNoReply: no answer within the wait. The printer may not support the
	// request, or may still be printing; the caller pauses instead.
	DoneNoReply
	// DoneClosed: the connection ended (reset, EOF, write error) before any
	// answer. Every job byte was already acknowledged, so the job is still
	// delivered; the caller pauses instead.
	DoneClosed
)

func (d Done) String() string {
	switch d {
	case DoneConfirmed:
		return "confirmed"
	case DoneNoReply:
		return "no reply"
	case DoneClosed:
		return "connection closed"
	}
	return "unchecked"
}

// DoneQuery is ESC/POS `GS r 1` (transmit paper sensor status). It is NOT a
// real-time command: the printer answers it only when its command processing
// reaches it, i.e. after the image, the feed and the cut before it. A var only
// because Go has no constant slices; never modified.
var DoneQuery = []byte{0x1d, 0x72, 0x01}

// doneWriteTimeout bounds writing the three query bytes.
const doneWriteTimeout = 2 * time.Second

// Sent is the outcome of SendConfirmed.
type Sent struct {
	// Bytes is the count of the job's own bytes that reached the printer (the
	// status request is never counted: it is not part of the job, and the
	// close-off after a partial write is computed from this offset).
	Bytes int
	// Done is how the end of printing was established.
	Done Done
	// Waited is the time from the printer acknowledging the job's last byte to
	// its answer, or to giving up on one.
	Waited time.Duration
	// Stats measures how the delivery went, for the log; set only on a
	// tcp:// send that connected. It never changes what is sent.
	Stats SendStats
}

// SendStats measures one tcp:// delivery, so a printer that stands still
// mid-ticket can be told apart from one that is slow throughout, and a window
// stall from a retransmit. Measurement only: nothing here feeds back into the
// send.
type SendStats struct {
	// Connected is true once the connection to the printer was made; the
	// rest is meaningful only then.
	Connected bool
	// Took is from the connection being made to the last job byte
	// acknowledged (or to giving up), before any status wait.
	Took time.Duration
	// Bytes is the job's bytes this box's kernel accepted; Total is the job's
	// size. Sent.Bytes is what the printer acknowledged.
	Bytes, Total int
	// LongestNoAck is the longest the printer went without acknowledging
	// anything new, and NoAckAt the acknowledged byte offset it sat at. The
	// resolution is the send's own checks (20 ms while draining, up to
	// progressTick while a write is blocked). Where unacked is unavailable
	// (not Linux) it measures this box's kernel taking bytes instead.
	LongestNoAck time.Duration
	NoAckAt      int
	// GapsOver1s counts the times the printer went more than LongGap
	// without acknowledging anything new.
	GapsOver1s int
	// Info holds the kernel's TCP counters (Linux TCP_INFO), when available.
	Info TCPInfo
}

// TCPInfo is the part of Linux TCP_INFO the log carries. A field the kernel
// did not report is -1.
type TCPInfo struct {
	OK bool
	// Retrans is the connection's total retransmitted segments.
	Retrans int
	// RwndLimited is how long sending was held back by the printer's receive
	// window; Busy is how long there was data to send at all.
	RwndLimited, Busy time.Duration
	// PeerWndMin is the smallest receive window the printer advertised at
	// the send's checks (0 = it closed its window); MSS the segment size.
	PeerWndMin, MSS int
	// MaxBackoff is the highest retransmit / persist backoff seen at the
	// checks (each step doubles the wait: 0.2, 0.4, 0.8 s ...).
	MaxBackoff int
	// SilenceFromPrinter is the longest the printer sent nothing at all, not
	// even a bare ACK (peak tcpi_last_ack_recv at the checks). A printer that
	// holds its window shut still answers window probes, so this stays well
	// under LongestNoAck; on a silent wire it runs the whole gap.
	SilenceFromPrinter time.Duration
	// MaxProbes is the most window probes in a row the printer left
	// unanswered (tcpi_probes); MaxRTOInARow the most retransmit timeouts in
	// a row (tcpi_retransmits). Both stay at 0-1 while the printer answers.
	MaxProbes, MaxRTOInARow int
}

// LongGap is the no-ack gap SendStats.GapsOver1s counts.
const LongGap = time.Second

// String is the log form. It carries counts and times only, never job content.
func (st SendStats) String() string {
	out := fmt.Sprintf("took=%dms bytes=%d/%d longest_no_ack=%dms at_byte=%d gaps_over_1s=%d",
		st.Took.Milliseconds(), st.Bytes, st.Total, st.LongestNoAck.Milliseconds(), st.NoAckAt, st.GapsOver1s)
	if !st.Info.OK {
		return out + " tcp_info=n/a"
	}
	i := st.Info
	ms := func(d time.Duration) string {
		if d < 0 {
			return "n/a"
		}
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	num := func(v int) string {
		if v < 0 {
			return "n/a"
		}
		return fmt.Sprint(v)
	}
	return out + fmt.Sprintf(" retrans=%s rwnd_limited=%s busy=%s peer_wnd_min=%s mss=%s max_backoff=%s silence_from_printer=%s max_probes=%s max_rto_in_a_row=%s",
		num(i.Retrans), ms(i.RwndLimited), ms(i.Busy), num(i.PeerWndMin), num(i.MSS), num(i.MaxBackoff),
		ms(i.SilenceFromPrinter), num(i.MaxProbes), num(i.MaxRTOInARow))
}

// SendConfirmed is SendContext that, on tcp://, after every job byte is
// acknowledged, sends DoneQuery on the same connection and waits up to wait
// for the answer before closing. Nothing that happens after the job's last
// byte was acknowledged is an error: a printer that never answers, or drops the
// connection instead, still has the whole job, and Sent.Done says which it was.
// With wait <= 0, or on any other transport, it is SendContext.
func SendConfirmed(ctx context.Context, target string, wait time.Duration, parts ...[]byte) (Sent, error) {
	if strings.HasPrefix(target, "tcp://") {
		return sendTCP(ctx, strings.TrimPrefix(target, "tcp://"), parts, wait)
	}
	n, err := sendLocal(target, parts)
	return Sent{Bytes: n}, err
}

func sendLocal(target string, parts [][]byte) (int, error) {
	switch {
	case strings.HasPrefix(target, "usb://"):
		// usb:///dev/usb/lp0 -> /dev/usb/lp0  (strip scheme, keep leading slash)
		return sendUSB(strings.TrimPrefix(target, "usb://"), parts)
	case strings.HasPrefix(target, "usb:"):
		// usb:/dev/usb/lp0 — the form the discovery sweep reports, so a manager
		// can paste a swept address straight into the printer form.
		return sendUSB(strings.TrimPrefix(target, "usb:"), parts)
	case strings.HasPrefix(target, "file://"):
		return sendDevice(strings.TrimPrefix(target, "file://"), parts)
	case strings.Contains(target, "://"):
		return 0, fmt.Errorf("unsupported printer scheme in %q (use tcp://, usb://, or file://)", target)
	case strings.HasPrefix(target, "/dev/"):
		// A bare device path — the spelling a printer row carried before the
		// `usb:` scheme existed, and the one an operator types. It gets the
		// hardened device path, not the file path: nothing may ever CREATE a
		// node under /dev.
		return sendUSB(target, parts)
	default:
		// Bare path: raw file (a capture sink, a dry run).
		return sendDevice(target, parts)
	}
}

func total(parts [][]byte) int {
	t := 0
	for _, p := range parts {
		t += len(p)
	}
	return t
}

// writeParts writes each part with a fresh deadline and names the part that
// stopped, so "the image stalled" and "the cut never arrived" read differently.
func writeParts(w interface {
	Write([]byte) (int, error)
}, setDeadline func(time.Time) error, parts [][]byte) (int, error) {
	sent := 0
	for i, p := range parts {
		if setDeadline != nil {
			if err := setDeadline(time.Now().Add(StallTimeout)); err != nil {
				return sent, fmt.Errorf("set write deadline: %w", err)
			}
		}
		n, err := w.Write(p)
		sent += n
		if err != nil {
			return sent, fmt.Errorf("part %d of %d stopped at %d of %d bytes (%d of %d bytes accepted by this box): %w",
				i+1, len(parts), n, len(p), sent, total(parts), err)
		}
	}
	return sent, nil
}

// drainSockErr is sockErr as the final drain calls it; a var so a test can
// pin what the drain does when an error comes in after the last ACK.
var drainSockErr = sockErr

func sendTCP(ctx context.Context, hostPort string, parts [][]byte, wait time.Duration) (Sent, error) {
	conn, err := dialTCP(hostPort)
	if err != nil {
		return Sent{}, err
	}
	began := time.Now()
	st := SendStats{Connected: true, Total: total(parts)}
	var info tcpInfoSampler
	sent := 0
	acked := func() int {
		if q, ok := unacked(conn); ok && q <= sent {
			return sent - q
		}
		return sent
	}
	lastAcked, lastProgress := 0, time.Now()
	// progress reports why to give up, or nil while the printer is still
	// taking data (or has been silent for less than StallTimeout).
	// noteGap records the gap since the last new acknowledgement; closed
	// says the gap has just ended (counted once in GapsOver1s).
	noteGap := func(now time.Time, closed bool) {
		gap := now.Sub(lastProgress)
		if gap > st.LongestNoAck {
			st.LongestNoAck, st.NoAckAt = gap, lastAcked
		}
		if closed && gap > LongGap {
			st.GapsOver1s++
		}
	}
	progress := func() error {
		info.sample(conn)
		if a := acked(); a > lastAcked {
			now := time.Now()
			noteGap(now, true)
			lastAcked, lastProgress = a, now
		} else {
			noteGap(time.Now(), false)
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("gave up with %d of %d bytes acknowledged by the printer: %w", lastAcked, total(parts), err)
		}
		if time.Since(lastProgress) > StallTimeout {
			return fmt.Errorf("the printer took no data for %s: %d of %d bytes acknowledged by it", StallTimeout, lastAcked, total(parts))
		}
		return nil
	}
	measured := func() SendStats {
		info.sample(conn)
		st.Took, st.Bytes, st.Info = time.Since(began), sent, info.result()
		return st
	}
	giveUp := func(err error) (Sent, error) {
		n := acked()
		noteGap(time.Now(), true) // the gap the send gave up in
		ms := measured()
		abort(conn)
		return Sent{Bytes: n, Stats: ms}, fmt.Errorf("write to printer %s: %w", hostPort, err)
	}

	for i, p := range parts {
		for len(p) > 0 {
			if err := conn.SetWriteDeadline(time.Now().Add(progressTick)); err != nil {
				return giveUp(fmt.Errorf("set write deadline: %w", err))
			}
			n, werr := conn.Write(p)
			sent += n
			p = p[n:]
			if werr != nil {
				var ne net.Error
				if !errors.As(werr, &ne) || !ne.Timeout() {
					return giveUp(fmt.Errorf("part %d of %d: %w", i+1, len(parts), werr))
				}
			}
			if err := progress(); err != nil {
				return giveUp(fmt.Errorf("part %d of %d (%d of %d bytes accepted by this box): %w",
					i+1, len(parts), sent, total(parts), err))
			}
		}
	}
	// Every byte is with this box's kernel; wait until the printer has them
	// all. A paused printer (a roll change) just takes longer here. A reset
	// from the printer ends the wait at once (sockErr): nothing is blocked in
	// a write here to report it, and the kernel's queue count is no guide
	// after a reset.
	for {
		if q, ok := unacked(conn); !ok || q == 0 {
			break
		}
		if err := drainSockErr(conn); err != nil {
			// Re-read after the error: a printer that acknowledged the last
			// byte and then reset between the two reads has the whole job.
			if q, ok := unacked(conn); ok && q == 0 {
				break
			}
			return giveUp(fmt.Errorf("the printer ended the connection with %d of %d bytes acknowledged by it: %w", acked(), total(parts), err))
		}
		if err := progress(); err != nil {
			return giveUp(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if a := acked(); a > lastAcked {
		noteGap(time.Now(), true)
	}
	out := Sent{Bytes: sent, Stats: measured()}
	if wait > 0 {
		out.Done, out.Waited = awaitDone(ctx, conn, wait)
	}
	if out.Done == DoneClosed {
		conn.Close()
	} else {
		closeDrained(conn, LateReplyDrain)
	}
	return out, nil
}

// LateReplyDrain bounds how long a finished send keeps reading after it has
// said it is done writing. A var for the tests. Kept small: DoneAnswerMax plus
// this must stay inside the daemon's DetachAfter.
var LateReplyDrain = 300 * time.Millisecond

// closeDrained ends a connection whose job is delivered without a reset: it
// half-closes (FIN), then reads and drops whatever the printer still sends
// (typically a status answer that came after the wait gave up) until the
// printer closes its side or d has passed, then closes. Unread bytes at close,
// or bytes that land after it, make Linux answer with a reset, and some
// printers clear their buffer on a reset (the job's feed and cut with it).
func closeDrained(conn net.Conn, d time.Duration) {
	defer conn.Close()
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		if err := cw.CloseWrite(); err != nil {
			return
		}
	}
	if err := conn.SetReadDeadline(time.Now().Add(d)); err != nil {
		return
	}
	junk := make([]byte, 64)
	for {
		if _, err := conn.Read(junk); err != nil {
			return // EOF (the printer closed), the deadline, or a reset
		}
	}
}

// isAnswer says whether b can be the answer to GS r 1: bits 4 and 7 are fixed
// at 0 in it. A byte with bit 4 set is not (an automatic status back block
// starts with one).
func isAnswer(b byte) bool { return b&0x90 == 0 }

// isASBHeader matches the first byte of a 4-byte automatic status back block
// (bits 0, 1 and 7 at 0, bit 4 at 1). Its 3 following bytes have bits 4 and 7
// at 0 too, so they are skipped rather than taken for the answer.
func isASBHeader(b byte) bool { return b&0x93 == 0x10 }

// drainInput reads and drops whatever the printer has sent, for up to d. It
// runs before the request (so a stale byte is not taken for the answer) and
// before closing (unread bytes at close make the kernel send a reset).
func drainInput(conn net.Conn, d time.Duration) error {
	junk := make([]byte, 64)
	for {
		// d > 0: a deadline already in the past refuses the read without
		// looking at what is buffered.
		if err := conn.SetReadDeadline(time.Now().Add(d)); err != nil {
			return err
		}
		n, err := conn.Read(junk)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return nil
			}
			return err
		}
		if n == 0 {
			return nil
		}
	}
}

// awaitDone sends DoneQuery and waits up to wait (or until ctx ends) for a
// byte that can be its answer (isAnswer; automatic status back blocks are
// skipped). Its paper bits are not inspected: any answer means the printer has
// processed everything before the query.
func awaitDone(ctx context.Context, conn net.Conn, wait time.Duration) (Done, time.Duration) {
	start := time.Now()
	if err := drainInput(conn, time.Millisecond); err != nil {
		return DoneClosed, time.Since(start)
	}
	if err := conn.SetWriteDeadline(time.Now().Add(doneWriteTimeout)); err != nil {
		return DoneClosed, time.Since(start)
	}
	if _, err := conn.Write(DoneQuery); err != nil {
		return DoneClosed, time.Since(start)
	}
	deadline := start.Add(wait)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	if err := conn.SetReadDeadline(deadline); err != nil {
		return DoneClosed, time.Since(start)
	}
	// A cancelled job stops waiting at once (registered after the deadline is
	// set, so the deadline cannot overwrite the cancellation).
	stop := context.AfterFunc(ctx, func() { _ = conn.SetReadDeadline(time.Now()) })
	defer stop()
	buf := make([]byte, 16)
	skip := 0
	for {
		n, err := conn.Read(buf)
		for _, c := range buf[:n] {
			switch {
			case skip > 0:
				skip--
			case isAnswer(c):
				waited := time.Since(start)
				stop()
				_ = drainInput(conn, doneDrain)
				return DoneConfirmed, waited
			case isASBHeader(c):
				skip = 3
			}
		}
		if err == nil {
			continue
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return DoneNoReply, time.Since(start)
		}
		return DoneClosed, time.Since(start)
	}
}

// doneDrain is how long to read off whatever follows the answer before
// closing.
const doneDrain = 50 * time.Millisecond

// abort closes with a reset (SO_LINGER 0) so bytes still queued on this box
// are dropped instead of trickling into the printer after we gave up.
func abort(conn net.Conn) {
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetLinger(0)
	}
	conn.Close()
}

func dialTCP(hostPort string) (net.Conn, error) {
	// Default to the JetDirect/RAW port 9100 if none given.
	if !strings.Contains(hostPort, ":") {
		hostPort += ":9100"
	}
	conn, err := Dial(hostPort, DialTimeout)
	if err != nil {
		return nil, fmt.Errorf("connect to printer %s: %w", hostPort, err)
	}
	return conn, nil
}

func sendDevice(path string, parts [][]byte) (int, error) {
	if path == "" {
		return 0, fmt.Errorf("empty device/file path")
	}
	// O_WRONLY works for both a real character device and a plain file.
	// Create the file if it does not exist (file:// capture); a device node
	// already exists so O_CREATE is harmless there.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()
	n, err := writeParts(f, nil, parts)
	if err != nil {
		return n, fmt.Errorf("write %s: %w", path, err)
	}
	return n, nil
}

// USBOpenTimeout bounds opening a device node. A var, not a const, so the test
// does not have to wait eight seconds on a FIFO with no reader.
//
// The timeout is not decoration: opening a usblp node whose printer is powered
// off, or a FIFO with nothing on the other end, blocks in the kernel with no
// deadline of its own, and a blocked open inside the daemon's 60 s job budget
// is a job that expires without ever saying why.
var USBOpenTimeout = 8 * time.Second

// sendUSB writes an ESC/POS stream to a USB printer-class device node.
func sendUSB(path string, parts [][]byte) (int, error) {
	if path == "" {
		return 0, fmt.Errorf("empty USB device path (expected usb:/dev/usb/lp0)")
	}
	f, err := openDeviceWithTimeout(path, USBOpenTimeout)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	// Best-effort: a character device is often not pollable, in which case the
	// runtime answers ErrNoDeadline and the write is bounded by the daemon's
	// 60 s job budget instead. Not an error either way.
	setDeadline := func(t time.Time) error {
		if err := f.SetWriteDeadline(t); err != nil && !errors.Is(err, os.ErrNoDeadline) {
			return fmt.Errorf("on %s: %w", path, err)
		}
		return nil
	}
	n, err := writeParts(f, setDeadline, parts)
	if err != nil {
		return n, fmt.Errorf("write %s: %w", path, err)
	}
	return n, nil
}

// openDeviceWithTimeout opens path O_WRONLY, giving up after timeout. A late
// success is closed by the goroutine so an unplugged-then-replugged printer
// cannot leave a stray write handle open.
func openDeviceWithTimeout(path string, timeout time.Duration) (*os.File, error) {
	type opened struct {
		f   *os.File
		err error
	}
	ch := make(chan opened, 1)
	go func() {
		// Blocking on purpose — see openBlocking (open_unix.go) for the cut
		// that a non-blocking descriptor loses.
		f, err := openBlocking(path)
		ch <- opened{f, err}
	}()
	select {
	case got := <-ch:
		if got.err != nil {
			return nil, describeOpenError(path, got.err)
		}
		return got.f, nil
	case <-time.After(timeout):
		go func() {
			if late := <-ch; late.f != nil {
				late.f.Close()
			}
		}()
		return nil, fmt.Errorf("open %s: the device did not accept a connection within %s "+
			"(is the printer powered on and the cable seated?)", path, timeout)
	}
}

// describeOpenError turns the two failures an operator actually hits into
// sentences that name the fix.
func describeOpenError(path string, err error) error {
	switch {
	case errors.Is(err, os.ErrPermission):
		// The systemd unit runs as root on a box, but a client's PC install may
		// not — and "permission denied" alone sends the operator nowhere.
		return fmt.Errorf("open %s: permission denied — the account running the bridge must be in the `lp` group "+
			"(sudo usermod -aG lp $USER, then log out and back in), or run the bridge as root: %w", path, err)
	case errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("open %s: no such device — the printer is unplugged, powered off, "+
			"or the usblp kernel module is not loaded: %w", path, err)
	default:
		return fmt.Errorf("open %s: %w", path, err)
	}
}

// QueryTimeout bounds an identity query. A printer that has not answered in
// two seconds is not going to.
const QueryTimeout = 2 * time.Second

// ErrQueryUnsupported is returned when the target cannot be interrogated.
var ErrQueryUnsupported = errors.New("identity query is only supported on tcp:// targets")

// Query sends a short command to a network printer and returns whatever it
// answers within QueryTimeout. It exists for the ESC/POS identity query
// (escpos.CmdIdentity, `GS I n`): port 9100 is JetDirect, so "the only host
// answering on 9100" can just as easily be an office LaserJet, and the welcome
// slip must never be sent blind (counsel finding 6).
//
// An empty reply with a nil error means the target accepted the query but said
// nothing — that is NOT an identification.
func Query(target string, cmd []byte) ([]byte, error) {
	if !strings.HasPrefix(target, "tcp://") {
		return nil, ErrQueryUnsupported
	}
	conn, err := dialTCP(strings.TrimPrefix(target, "tcp://"))
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(QueryTimeout)); err != nil {
		return nil, fmt.Errorf("set deadline: %w", err)
	}
	if _, err := conn.Write(cmd); err != nil {
		return nil, fmt.Errorf("write identity query: %w", err)
	}
	buf := make([]byte, 64)
	n, err := conn.Read(buf)
	if n > 0 {
		return buf[:n], nil
	}
	if err != nil {
		var nerr net.Error
		if errors.As(err, &nerr) && nerr.Timeout() {
			// Silence is a legitimate answer: no reply, no identification.
			return nil, nil
		}
		return nil, err
	}
	return nil, nil
}
