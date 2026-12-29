package transport

import (
	"bytes"
	"context"
	"net"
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
	for _, f := range []string{"took=", "bytes=", "longest_no_ack=", "at_byte=", "retrans=", "rwnd_limited=", "busy=", "peer_wnd_min=", "mss=", "max_backoff="} {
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
