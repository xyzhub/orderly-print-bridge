package transport

import (
	"bytes"
	"context"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// listenPrinter is a loopback "printer" with a small receive buffer and an
// Ethernet-sized MSS (loopback's 64 KB MSS against a 4 KB buffer would make
// stalls of its own).
func listenPrinter(t *testing.T, rcvbuf int) net.Listener {
	t.Helper()
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			if serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, rcvbuf); serr != nil {
				return
			}
			serr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, syscall.TCP_MAXSEG, 1460)
		}); err != nil {
			return err
		}
		return serr
	}}
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln
}

func pattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7 + i/251)
	}
	return b
}

// slowPrinter reads step bytes every pause until EOF and hands back what it
// got.
func slowPrinter(ln net.Listener, step int, pause time.Duration) <-chan []byte {
	out := make(chan []byte, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			out <- nil
			return
		}
		defer c.Close()
		var got bytes.Buffer
		buf := make([]byte, step)
		for {
			n, err := c.Read(buf)
			got.Write(buf[:n])
			if err != nil {
				break
			}
			time.Sleep(pause)
		}
		out <- got.Bytes()
	}()
	return out
}

// A ticket-sized raster to a slow printer with a 4 KB buffer: the send's
// measurements (for its log line) are all filled on Linux, and measuring
// changes nothing about what arrives.
func TestTCPSendStatsAreFilled(t *testing.T) {
	ln := listenPrinter(t, 4096)
	got := slowPrinter(ln, 576, 10*time.Millisecond)
	image, trailer := pattern(48<<10), []byte{'\n', '\n', '\n', '\n', 0x1d, 0x56, 0x00}

	s, err := SendConfirmed(context.Background(), "tcp://"+ln.Addr().String(), 0, image, trailer)
	if err != nil || s.Bytes != len(image)+len(trailer) {
		t.Fatalf("want %d bytes and no error, got %d, %v", len(image)+len(trailer), s.Bytes, err)
	}
	if want := append(append([]byte{}, image...), trailer...); !bytes.Equal(<-got, want) {
		t.Fatal("the printer did not get the job whole and in order")
	}
	st := s.Stats
	switch {
	case !st.Connected:
		t.Fatal("Connected not set on a tcp:// send that connected")
	case st.Took <= 0:
		t.Fatalf("Took = %s", st.Took)
	case st.Bytes != len(image)+len(trailer) || st.Total != st.Bytes:
		t.Fatalf("Bytes/Total = %d/%d, want %d", st.Bytes, st.Total, len(image)+len(trailer))
	case st.LongestNoAck <= 0 || st.LongestNoAck > st.Took:
		t.Fatalf("LongestNoAck = %s (took %s)", st.LongestNoAck, st.Took)
	case st.NoAckAt < 0 || st.NoAckAt >= st.Total:
		t.Fatalf("NoAckAt = %d of %d", st.NoAckAt, st.Total)
	}
	i := st.Info
	if !i.OK || i.MSS <= 0 || i.Retrans < 0 || i.Busy <= 0 || i.RwndLimited < 0 || i.PeerWndMin < 0 || i.MaxBackoff < 0 {
		t.Fatalf("TCP_INFO not filled: %+v", i)
	}
	line := st.String()
	for _, f := range []string{"took=", "bytes=", "longest_no_ack=", "at_byte=", "retrans=", "rwnd_limited=", "busy=", "peer_wnd_min=", "mss=", "max_backoff=", "gaps_over_1s=", "silence_from_printer=", "max_probes=", "max_rto_in_a_row="} {
		if !strings.Contains(line, f) {
			t.Fatalf("log line lacks %q: %s", f, line)
		}
	}
	if strings.Contains(line, "n/a") {
		t.Fatalf("a Linux 5.4+ kernel reports every field: %s", line)
	}
	t.Logf("log line: %s", line)
}

// Not a tcp:// send: no measurements, so no log line.
func TestNonTCPSendHasNoStats(t *testing.T) {
	s, err := SendConfirmed(context.Background(), t.TempDir()+"/out.bin", time.Second, []byte("x"))
	if err != nil || s.Stats.Connected {
		t.Fatalf("got %+v, %v", s.Stats, err)
	}
}

// The printer resets while the send waits in its final drain (every byte with
// this box's kernel, some not yet acknowledged): the send fails at once, not
// after StallTimeout, and counts only what the printer acknowledged.
func TestResetInFinalDrainEndsTheWait(t *testing.T) {
	setStall(t, 6*time.Second)
	ln := listenPrinter(t, 2048)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		time.Sleep(400 * time.Millisecond) // never reads: the job sits unacknowledged
		_ = c.(*net.TCPConn).SetLinger(0)
		c.Close()
	}()
	start := time.Now()
	s, err := SendConfirmed(context.Background(), "tcp://"+ln.Addr().String(), 0, pattern(4000))
	took := time.Since(start)
	if err == nil {
		t.Fatalf("a reset must fail the send; got success with %d bytes", s.Bytes)
	}
	if took > 2*time.Second {
		t.Fatalf("the reset took %s to notice (stall limit %s): %v", took, StallTimeout, err)
	}
	if s.Bytes >= 4000 {
		t.Fatalf("counted %d bytes; the printer acknowledged only part of the 4000", s.Bytes)
	}
	if !s.Stats.Connected {
		t.Fatal("a send that connected and then failed still carries its measurements")
	}
	t.Logf("reset noticed after %s: %v", took.Round(time.Millisecond), err)
}

// stallPrinter reads 576 B every 10 ms, but stops reading for stall once it
// has stallAt bytes (stallAt < 0: never). It reports the kernel's actual
// receive buffer (Linux doubles what was asked) and what it got.
type stallResult struct {
	data   []byte
	rcvbuf int
}

func stallPrinter(ln net.Listener, stallAt int, stall time.Duration) <-chan stallResult {
	out := make(chan stallResult, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			out <- stallResult{}
			return
		}
		defer c.Close()
		rb := 0
		if raw, err := c.(*net.TCPConn).SyscallConn(); err == nil {
			_ = raw.Control(func(fd uintptr) { rb, _ = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF) })
		}
		var got bytes.Buffer
		buf := make([]byte, 576)
		stalled := false
		for {
			n, err := c.Read(buf)
			got.Write(buf[:n])
			if err != nil {
				break
			}
			if !stalled && stallAt >= 0 && got.Len() >= stallAt {
				stalled = true
				time.Sleep(stall)
			}
			time.Sleep(10 * time.Millisecond)
		}
		out <- stallResult{got.Bytes(), rb}
	}()
	return out
}

func ticket() (image, trailer []byte) {
	return pattern(48 << 10), []byte{'\n', '\n', '\n', '\n', 0x1d, 0x56, 0x00}
}

// A printer that stops reading for 1.5 s once it has 24,000 bytes: the log
// line puts the longest no-ack gap at 1.5 s (within 250 ms) at the byte where
// it stopped (no more than its buffer past it), sees the window close and the
// persist backoff climb, and counts the one long gap.
func TestStatsMeasureAPrinterThatStopsReading(t *testing.T) {
	const stallAt, stall = 24000, 1500 * time.Millisecond
	ln := listenPrinter(t, 4096)
	got := stallPrinter(ln, stallAt, stall)
	image, trailer := ticket()
	s, err := SendConfirmed(context.Background(), "tcp://"+ln.Addr().String(), 0, image, trailer)
	r := <-got
	if err != nil || !bytes.Equal(r.data, append(append([]byte{}, image...), trailer...)) {
		t.Fatalf("want the job whole and no error, got %d bytes, %v", len(r.data), err)
	}
	st, i := s.Stats, s.Stats.Info
	t.Logf("stop-reading line: %s", st)
	if d := st.LongestNoAck - stall; d < -250*time.Millisecond || d > 250*time.Millisecond {
		t.Errorf("longest_no_ack = %s, want %s +/- 250 ms", st.LongestNoAck, stall)
	}
	if st.NoAckAt < stallAt || st.NoAckAt > stallAt+r.rcvbuf {
		t.Errorf("at_byte = %d, want between %d and %d (the stop plus the printer's %d-byte buffer)", st.NoAckAt, stallAt, stallAt+r.rcvbuf, r.rcvbuf)
	}
	if st.GapsOver1s != 1 {
		t.Errorf("gaps_over_1s = %d, want 1", st.GapsOver1s)
	}
	if i.MaxBackoff <= 0 {
		t.Errorf("max_backoff = %d, want > 0 (persist backoff while the window is shut)", i.MaxBackoff)
	}
	if i.PeerWndMin != 0 {
		t.Errorf("peer_wnd_min = %d, want 0 (the printer shut its window)", i.PeerWndMin)
	}
	if i.RwndLimited < stall-250*time.Millisecond || i.RwndLimited > st.Took {
		t.Errorf("rwnd_limited = %s, want at least %s and at most took=%s", i.RwndLimited, stall-250*time.Millisecond, st.Took)
	}
	if i.MaxRTOInARow != 0 {
		t.Errorf("a printer holding its window shut still answers probes: rto in a row %d", i.MaxRTOInARow)
	}
}

// A2 order: a socket error that comes in after the printer acknowledged the
// last byte (it took the job, then reset) is a delivered job, not a failure.
// The hook holds the error back until the kernel reports nothing outstanding,
// which is the order a real reset after the last ACK has.
func TestDrainErrorAfterTheLastAckIsDelivered(t *testing.T) {
	ln := listenPrinter(t, 4096)
	got := slowPrinter(ln, 576, 2*time.Millisecond)
	old := drainSockErr
	called := false
	drainSockErr = func(c net.Conn) error {
		called = true
		for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
			if q, ok := unacked(c); ok && q == 0 {
				break
			}
		}
		return syscall.ECONNRESET
	}
	t.Cleanup(func() { drainSockErr = old })

	data := pattern(32 << 10)
	s, err := SendConfirmed(context.Background(), "tcp://"+ln.Addr().String(), 0, data)
	if !called {
		t.Skip("the job was acknowledged before the drain ran; nothing to pin")
	}
	if err != nil || s.Bytes != len(data) {
		t.Fatalf("an error after the last ACK must count as delivered: got %d of %d, %v", s.Bytes, len(data), err)
	}
	if r := <-got; !bytes.Equal(r, data) {
		t.Fatal("the printer did not get the job whole")
	}
}

// Stop-reading against wire blackout, in a private network namespace with
// netem on its loopback (needs root, unshare and tc; skipped otherwise). The
// test re-runs itself inside the namespace so nothing touches the host's
// network.
func TestStopReadingAndWireBlackoutDiffer(t *testing.T) {
	if os.Getenv("BRIDGE_TEST_NETNS") == "" {
		if testing.Short() {
			t.Skip("short mode")
		}
		for _, tool := range []string{"unshare", "tc", "ip"} {
			if _, err := exec.LookPath(tool); err != nil {
				t.Skipf("%s not available", tool)
			}
		}
		cmd := exec.Command("unshare", "-n", os.Args[0], "-test.run", "^TestStopReadingAndWireBlackoutDiffer$", "-test.v")
		cmd.Env = append(os.Environ(), "BRIDGE_TEST_NETNS=1")
		out, err := cmd.CombinedOutput()
		text := string(out)
		switch {
		case strings.Contains(text, "--- SKIP"), err != nil && !strings.Contains(text, "--- FAIL"):
			t.Skipf("no private netns with netem here: %v\n%s", err, text)
		case err != nil:
			t.Fatalf("inside the netns:\n%s", text)
		}
		for _, l := range strings.Split(text, "\n") {
			if strings.Contains(l, " line: ") {
				t.Log(strings.TrimSpace(l))
			}
		}
		return
	}
	// Inside the namespace: refuse to run anywhere that has more than lo.
	ifs, err := net.Interfaces()
	if err != nil || len(ifs) != 1 || ifs[0].Flags&net.FlagLoopback == 0 {
		t.Fatalf("not a private netns (%d interfaces); refusing to touch tc", len(ifs))
	}
	if out, err := exec.Command("ip", "link", "set", "lo", "up").CombinedOutput(); err != nil {
		t.Skipf("ip link: %v %s", err, out)
	}
	if out, err := exec.Command("tc", "qdisc", "add", "dev", "lo", "root", "netem", "delay", "0ms").CombinedOutput(); err != nil {
		t.Skipf("netem unavailable: %v %s", err, out)
	}
	_ = exec.Command("tc", "qdisc", "del", "dev", "lo", "root").Run()

	image, trailer := ticket()
	send := func(ln net.Listener) SendStats {
		s, err := SendConfirmed(context.Background(), "tcp://"+ln.Addr().String(), 0, image, trailer)
		if err != nil {
			t.Fatalf("send: %v", err)
		}
		return s.Stats
	}

	// The printer stops reading for 3 s at 24,000 bytes.
	ln := listenPrinter(t, 4096)
	got := stallPrinter(ln, 24000, 3*time.Second)
	stop := send(ln)
	<-got
	t.Logf("stop-reading line: %s", stop)

	// The printer keeps reading; the wire drops everything for 3 s from 300 ms.
	ln2 := listenPrinter(t, 4096)
	got2 := stallPrinter(ln2, -1, 0)
	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = exec.Command("tc", "qdisc", "add", "dev", "lo", "root", "netem", "loss", "100%").Run()
		time.Sleep(3 * time.Second)
		_ = exec.Command("tc", "qdisc", "del", "dev", "lo", "root").Run()
	}()
	black := send(ln2)
	<-got2
	t.Logf("blackout line: %s", black)

	if stop.LongestNoAck < 2500*time.Millisecond || black.LongestNoAck < 2500*time.Millisecond {
		t.Fatalf("both cases must show the gap: stop %s, blackout %s", stop.LongestNoAck, black.LongestNoAck)
	}
	si, bi := stop.Info, black.Info
	// Stop-reading: the printer answers window probes all through the gap.
	if si.SilenceFromPrinter > stop.LongestNoAck-time.Second || si.MaxRTOInARow != 0 || si.MaxProbes > 1 {
		t.Errorf("stop-reading should show an answering printer: silence %s of gap %s, rto in a row %d, probes %d",
			si.SilenceFromPrinter, stop.LongestNoAck, si.MaxRTOInARow, si.MaxProbes)
	}
	// Blackout: nothing comes back for the whole gap, and timeouts or probes
	// go unanswered.
	if bi.SilenceFromPrinter < black.LongestNoAck-500*time.Millisecond || max(bi.MaxRTOInARow, bi.MaxProbes) < 2 {
		t.Errorf("a blackout should show a silent printer: silence %s of gap %s, rto in a row %d, probes %d",
			bi.SilenceFromPrinter, black.LongestNoAck, bi.MaxRTOInARow, bi.MaxProbes)
	}
}
