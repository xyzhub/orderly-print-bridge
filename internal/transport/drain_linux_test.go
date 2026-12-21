package transport

import (
	"context"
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

func setStall(t *testing.T, d time.Duration) {
	t.Helper()
	old := StallTimeout
	StallTimeout = d
	t.Cleanup(func() { StallTimeout = old })
}

func dialWithSndbuf(t *testing.T, size int) {
	t.Helper()
	old := Dial
	Dial = func(hostPort string, timeout time.Duration) (net.Conn, error) {
		d := net.Dialer{Timeout: timeout, Control: withBuf(syscall.SO_SNDBUF, size)}
		return d.Dial("tcp", hostPort)
	}
	t.Cleanup(func() { Dial = old })
}

// A printer that stops for good is given up after StallTimeout with no
// progress, and only what it acknowledged counts — not what this box's kernel
// accepted.
func TestStalledWriteCountsOnlyAcknowledgedBytes(t *testing.T) {
	setStall(t, 300*time.Millisecond)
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

// A paper roll change: the printer stops taking data for a while (the real
// case is 40 s against a 45 s StallTimeout; scaled here to 1.2 s against
// 1.5 s), then reads again, slowly. The send must finish, with every byte
// delivered and no reset — however long the whole job takes.
func TestRollChangePauseFinishesWithoutReset(t *testing.T) {
	setStall(t, 1500*time.Millisecond)
	dialWithSndbuf(t, 4096) // the job cannot hide in this box's kernel
	ln := listenSmall(t)
	got := make(chan int, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			got <- -1
			return
		}
		defer c.Close()
		time.Sleep(1200 * time.Millisecond) // the roll change
		total, buf := 0, make([]byte, 4096)
		for {
			n, err := c.Read(buf)
			total += n
			if err != nil {
				break
			}
			time.Sleep(30 * time.Millisecond) // a slow head
		}
		got <- total
	}()

	data := make([]byte, 96<<10)
	n, err := SendParts("tcp://"+ln.Addr().String(), data[:90<<10], data[90<<10:])
	if err != nil || n != len(data) {
		t.Fatalf("a paused printer is not a failure: want %d bytes and no error, got %d, %v", len(data), n, err)
	}
	if r := <-got; r != len(data) {
		t.Fatalf("the printer read %d bytes, want all %d (a reset would cut it short)", r, len(data))
	}
}
