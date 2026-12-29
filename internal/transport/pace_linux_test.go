package transport

import (
	"bytes"
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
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

// captureDial hands the test the bridge's own *net.TCPConn (not a wrapper,
// which would make unacked fail and take the unpaced path).
func captureDial(t *testing.T) <-chan net.Conn {
	t.Helper()
	ch := make(chan net.Conn, 1)
	old := Dial
	Dial = func(hostPort string, timeout time.Duration) (net.Conn, error) {
		c, err := old(hostPort, timeout)
		if err == nil {
			ch <- c
		}
		return c, err
	}
	t.Cleanup(func() { Dial = old })
	return ch
}

func pattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7 + i/251)
	}
	return b
}

// slowPrinter reads step bytes every pause until EOF and reports what it got
// and the longest gap between two reads that returned data.
func slowPrinter(ln net.Listener, step int, pause time.Duration) <-chan struct {
	data   []byte
	maxGap time.Duration
} {
	out := make(chan struct {
		data   []byte
		maxGap time.Duration
	}, 1)
	go func() {
		var got bytes.Buffer
		var maxGap time.Duration
		c, err := ln.Accept()
		if err != nil {
			out <- struct {
				data   []byte
				maxGap time.Duration
			}{nil, 0}
			return
		}
		defer c.Close()
		buf := make([]byte, step)
		last := time.Time{}
		for {
			n, err := c.Read(buf)
			if n > 0 {
				now := time.Now()
				if !last.IsZero() && now.Sub(last) > maxGap {
					maxGap = now.Sub(last)
				}
				last = now
				got.Write(buf[:n])
			}
			if err != nil {
				break
			}
			time.Sleep(pause)
		}
		out <- struct {
			data   []byte
			maxGap time.Duration
		}{got.Bytes(), maxGap}
	}()
	return out
}

// A ticket-sized raster to a printer with a 4 KB buffer that prints slowly
// arrives whole and in order, and the bridge never has more than InFlightCap
// plus one piece unacknowledged.
func TestPacedSendKeepsInFlightUnderCap(t *testing.T) {
	ln := listenPrinter(t, 4096)
	conns := captureDial(t)
	res := slowPrinter(ln, 512, 2*time.Millisecond)

	var (
		maxQ, samples atomic.Int64
		stop          = make(chan struct{})
		wg            sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		var c net.Conn
		select {
		case c = <-conns:
		case <-stop:
			return
		}
		for {
			select {
			case <-stop:
				return
			default:
			}
			if q, ok := unacked(c); ok {
				if q > 0 {
					samples.Add(1)
				}
				if int64(q) > maxQ.Load() {
					maxQ.Store(int64(q))
				}
			}
			time.Sleep(200 * time.Microsecond)
		}
	}()

	image, trailer := pattern(48<<10), []byte{'\n', '\n', '\n', '\n', 0x1d, 0x56, 0x00}
	n, err := SendParts("tcp://"+ln.Addr().String(), image, trailer)
	close(stop)
	wg.Wait()
	if err != nil || n != len(image)+len(trailer) {
		t.Fatalf("want %d bytes and no error, got %d, %v", len(image)+len(trailer), n, err)
	}
	r := <-res
	if want := append(append([]byte{}, image...), trailer...); !bytes.Equal(r.data, want) {
		t.Fatalf("the printer got %d bytes, not the job whole and in order (%d bytes)", len(r.data), len(want))
	}
	if samples.Load() == 0 {
		t.Fatal("no nonzero unacked sample: the test measured nothing")
	}
	if m := maxQ.Load(); m > InFlightCap+PieceSize {
		t.Fatalf("unacked peaked at %d bytes, want at most InFlightCap+PieceSize = %d", m, InFlightCap+PieceSize)
	}
	t.Logf("max unacked %d bytes over %d samples; longest gap between printer reads %s", maxQ.Load(), samples.Load(), r.maxGap)
}

// A printer that resets the connection while the send is waiting under the
// cap fails the send at once, not after StallTimeout: the wait sees the reset
// through SO_ERROR, where a blocked write would have.
func TestPacedSendSeesAResetWhileWaiting(t *testing.T) {
	setStall(t, 10*time.Second)
	ln := listenPrinter(t, 4096)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		buf := make([]byte, 1024)
		_, _ = c.Read(buf)
		time.Sleep(300 * time.Millisecond) // the bridge is now over the cap, waiting
		_ = c.(*net.TCPConn).SetLinger(0)
		c.Close()
	}()

	start := time.Now()
	n, err := SendParts("tcp://"+ln.Addr().String(), pattern(256<<10))
	if err == nil {
		t.Fatalf("a reset must fail the send; got success with %d bytes", n)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("a reset took %s to notice (stall limit %s): %v", d, StallTimeout, err)
	}
	if !errors.Is(err, syscall.ECONNRESET) && !errors.Is(err, syscall.EPIPE) {
		t.Logf("failed with %v (not ECONNRESET/EPIPE, still fast)", err)
	}
}
