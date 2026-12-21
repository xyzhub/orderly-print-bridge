package transport

import (
	"context"
	"io"
	"net"
	"syscall"
	"testing"
	"time"
)

func withBuf(opt, size int) func(_, _ string, c syscall.RawConn) error {
	return func(_, _ string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, opt, size)
		}); err != nil {
			return err
		}
		return serr
	}
}

// listenSmall is a loopback "printer" with a tiny receive buffer: it can hold
// only a few KB it has not read yet, like a head whose buffer is full.
func listenSmall(t *testing.T) net.Listener {
	t.Helper()
	lc := net.ListenConfig{Control: withBuf(syscall.SO_RCVBUF, 2048)}
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln
}

func setTimeouts(t *testing.T, write, drain time.Duration) {
	t.Helper()
	ow, od := WriteTimeout, DrainTimeout
	WriteTimeout, DrainTimeout = write, drain
	t.Cleanup(func() { WriteTimeout, DrainTimeout = ow, od })
}

// A write that stalls with our own bytes still unsent reports only what the
// printer acknowledged, not what this box's kernel accepted.
func TestStalledWriteCountsOnlyAcknowledgedBytes(t *testing.T) {
	setTimeouts(t, 300*time.Millisecond, 300*time.Millisecond)
	ln := listenSmall(t)
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c // and never read: the printer has stopped taking data
		}
	}()

	data := make([]byte, 16<<20)
	n, err := SendParts("tcp://"+ln.Addr().String(), data)
	c := <-accepted
	defer c.Close()
	if err == nil {
		t.Fatalf("a printer that stopped reading must fail the send; got success with %d bytes", n)
	}
	if n <= 0 || n > 512<<10 {
		t.Fatalf("want only the few KB the printer acknowledged, got %d: %v", n, err)
	}
}

// A printer that pauses longer than DrainTimeout (a paper roll change) after
// the whole job is already with this box's kernel has NOT failed: the send
// succeeds, the connection is closed normally, and every byte arrives once
// the printer reads again. No reset, so no cut-short slip and no recovery.
func TestPausedPrinterStillGetsTheWholeJob(t *testing.T) {
	setTimeouts(t, 2*time.Second, 200*time.Millisecond)
	oldDial := Dial
	Dial = func(hostPort string, timeout time.Duration) (net.Conn, error) {
		d := net.Dialer{Timeout: timeout, Control: withBuf(syscall.SO_SNDBUF, 1<<20)}
		return d.Dial("tcp", hostPort)
	}
	t.Cleanup(func() { Dial = oldDial })

	ln := listenSmall(t)
	got := make(chan int, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			got <- -1
			return
		}
		defer c.Close()
		time.Sleep(700 * time.Millisecond) // the roll change
		n, _ := io.Copy(io.Discard, c)
		got <- int(n)
	}()

	data := make([]byte, 64<<10)
	n, err := SendParts("tcp://"+ln.Addr().String(), data[:60<<10], data[60<<10:])
	if err != nil || n != len(data) {
		t.Fatalf("a paused printer is not a failure: want %d bytes and no error, got %d, %v", len(data), n, err)
	}
	if r := <-got; r != len(data) {
		t.Fatalf("the printer read %d bytes after its pause, want all %d", r, len(data))
	}
}
