package transport

import (
	"context"
	"net"
	"syscall"
	"testing"
	"time"
)

// listenSmall is a loopback "printer" with a tiny receive buffer: it can hold
// only a few KB it has not read yet, like a head whose buffer is full.
func listenSmall(t *testing.T) net.Listener {
	t.Helper()
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 2048)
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

// A write the kernel took but the printer never acknowledged is NOT a print.
// Before the drain, Send returned success the moment the bytes were in this
// box's socket buffer, and the daemon acked `printed`.
func TestSendReportsOnlyAcknowledgedBytesWhenThePrinterStopsReading(t *testing.T) {
	old := DrainTimeout
	DrainTimeout = 300 * time.Millisecond
	t.Cleanup(func() { DrainTimeout = old })

	ln := listenSmall(t)
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c // and never read: the printer has stopped taking data
		}
	}()

	data := make([]byte, 64<<10)
	n, err := SendParts("tcp://"+ln.Addr().String(), data[:60<<10], data[60<<10:])
	if c := <-accepted; c != nil {
		defer c.Close()
	}
	if err == nil {
		t.Fatalf("a printer that stopped reading must fail the send; got success with %d bytes", n)
	}
	if n <= 0 || n >= len(data) {
		t.Fatalf("want the acknowledged count (0 < n < %d), got %d: %v", len(data), n, err)
	}
}
