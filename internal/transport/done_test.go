package transport

import (
	"bytes"
	"context"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"
)

// statusPrinter is a network printer on 127.0.0.1 that reads a whole
// connection and, when the stream so far ends in DoneQuery, answers it (after
// delay), says nothing, or resets the connection, as reply says.
func statusPrinter(t *testing.T, reply string, delay time.Duration) (addr string, got <-chan []byte) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	ch := make(chan []byte, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		var stream []byte
		buf := make([]byte, 4096)
		for {
			n, err := c.Read(buf)
			stream = append(stream, buf[:n]...)
			if err != nil {
				break
			}
			if !bytes.HasSuffix(stream, DoneQuery) {
				continue
			}
			switch reply {
			case "answer":
				time.Sleep(delay)
				_, _ = c.Write([]byte{0x00})
			case "reset":
				_ = c.(*net.TCPConn).SetLinger(0)
				ch <- stream
				c.Close()
				return
			}
		}
		ch <- stream
	}()
	return ln.Addr().String(), ch
}

func TestSendConfirmedWaitsForTheStatusAnswer(t *testing.T) {
	addr, got := statusPrinter(t, "answer", 150*time.Millisecond)
	job := bytes.Repeat([]byte{0x55}, 20000)
	s, err := SendConfirmed(context.Background(), "tcp://"+addr, 5*time.Second, job[:15000], job[15000:])
	if err != nil {
		t.Fatal(err)
	}
	if s.Bytes != len(job) {
		t.Fatalf("Bytes = %d; the status request must not be counted as the job's (want %d)", s.Bytes, len(job))
	}
	if s.Done != DoneConfirmed || s.Waited < 150*time.Millisecond || s.Waited > 2*time.Second {
		t.Fatalf("want confirmed after ~150 ms, got %v after %s", s.Done, s.Waited)
	}
	if stream := <-got; !bytes.Equal(stream, append(job, DoneQuery...)) {
		t.Fatalf("the printer should get the job then GS r 1 (%d bytes), got %d", len(job)+3, len(stream))
	}
}

func TestSendConfirmedWithoutAnAnswerIsDeliveredNotFailed(t *testing.T) {
	addr, _ := statusPrinter(t, "silent", 0)
	s, err := SendConfirmed(context.Background(), "tcp://"+addr, 300*time.Millisecond, []byte("ticket"))
	if err != nil || s.Bytes != 6 {
		t.Fatalf("a job the printer acknowledged is delivered with or without an answer; got %+v, %v", s, err)
	}
	if s.Done != DoneNoReply || s.Waited < 300*time.Millisecond {
		t.Fatalf("want no reply after the whole 300 ms wait, got %v after %s", s.Done, s.Waited)
	}
}

func TestSendConfirmedResetAfterTheJobIsDelivered(t *testing.T) {
	addr, _ := statusPrinter(t, "reset", 0)
	s, err := SendConfirmed(context.Background(), "tcp://"+addr, 5*time.Second, []byte("ticket"))
	if err != nil || s.Bytes != 6 {
		t.Fatalf("a reset after every byte was acknowledged is not a partial; got %+v, %v", s, err)
	}
	if s.Done != DoneClosed || s.Waited > 2*time.Second {
		t.Fatalf("want connection closed at once, got %v after %s", s.Done, s.Waited)
	}
}

func TestSendConfirmedStopsWaitingWhenTheJobIsCancelled(t *testing.T) {
	addr, _ := statusPrinter(t, "silent", 0)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	s, err := SendConfirmed(ctx, "tcp://"+addr, 10*time.Second, []byte("ticket"))
	if err != nil || s.Done != DoneNoReply || s.Waited > 2*time.Second {
		t.Fatalf("want delivered, no reply, soon after the cancel; got %+v, %v", s, err)
	}
}

// SendContext (no wait) and non-TCP targets send no status request.
func TestNoStatusRequestWithoutAWaitOrOffTCP(t *testing.T) {
	addr, got := statusPrinter(t, "silent", 0)
	if n, err := SendContext(context.Background(), "tcp://"+addr, []byte("ticket")); err != nil || n != 6 {
		t.Fatalf("send: %d, %v", n, err)
	}
	if stream := <-got; string(stream) != "ticket" {
		t.Fatalf("SendContext must not ask for status, printer got %q", stream)
	}
	path := filepath.Join(t.TempDir(), "out")
	s, err := SendConfirmed(context.Background(), "file://"+path, time.Second, []byte("ticket"))
	if err != nil || s.Done != DoneUnchecked || s.Bytes != 6 {
		t.Fatalf("file target: want unchecked, 6 bytes; got %+v, %v", s, err)
	}
}

// scriptedPrinter reads one connection; when the stream ends in DoneQuery it
// writes now at once and later after delay. It reports the error its final
// read ended with (io.EOF for a clean close, a reset otherwise).
func scriptedPrinter(t *testing.T, now, later []byte, delay time.Duration) (addr string, end <-chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	ch := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			ch <- err
			return
		}
		defer c.Close()
		var stream []byte
		buf := make([]byte, 4096)
		for {
			n, err := c.Read(buf)
			stream = append(stream, buf[:n]...)
			if err != nil {
				ch <- err
				return
			}
			if bytes.HasSuffix(stream, DoneQuery) {
				if len(now) > 0 {
					_, _ = c.Write(now)
				}
				if len(later) > 0 {
					time.Sleep(delay)
					_, _ = c.Write(later)
				}
			}
		}
	}()
	return ln.Addr().String(), ch
}

// Bytes that cannot be the GS r 1 answer — a stray byte with bit 7 set, and a
// whole automatic status back block (whose last three bytes look like
// answers) — are skipped; the answer that follows is the one taken.
func TestStatusBackBytesAreNotTakenForTheAnswer(t *testing.T) {
	asb := []byte{0x80, 0x14, 0x00, 0x00, 0x0f}
	addr, _ := scriptedPrinter(t, asb, []byte{0x00}, 250*time.Millisecond)
	s, err := SendConfirmed(context.Background(), "tcp://"+addr, 3*time.Second, []byte("ticket"))
	if err != nil {
		t.Fatal(err)
	}
	if s.Done != DoneConfirmed || s.Waited < 250*time.Millisecond {
		t.Fatalf("want confirmed by the late answer (>= 250 ms), got %v after %s", s.Done, s.Waited)
	}
	// Only status-back bytes, no answer: that is no reply.
	addr, _ = scriptedPrinter(t, []byte{0x14, 0x00, 0x00, 0x0f, 0x90}, nil, 0)
	if s, _ := SendConfirmed(context.Background(), "tcp://"+addr, 300*time.Millisecond, []byte("ticket")); s.Done != DoneNoReply {
		t.Fatalf("status-back bytes alone must not confirm; got %v", s.Done)
	}
}

// Bytes the printer sends just after the answer are read off before closing,
// so they do not land on a closed socket and draw a reset. The fake answers,
// then sends a status byte 15 ms and another 45 ms later: the second write
// fails if the bridge had already closed (the first one drew a reset).
func TestCloseAfterTheAnswerIsNotAReset(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	result := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			result <- err
			return
		}
		defer c.Close()
		var stream []byte
		buf := make([]byte, 4096)
		for !bytes.HasSuffix(stream, DoneQuery) {
			n, err := c.Read(buf)
			stream = append(stream, buf[:n]...)
			if err != nil {
				result <- err
				return
			}
		}
		_, _ = c.Write([]byte{0x00})
		time.Sleep(15 * time.Millisecond)
		_, _ = c.Write([]byte{0x00})
		time.Sleep(30 * time.Millisecond)
		if _, err := c.Write([]byte{0x00}); err != nil {
			result <- err
			return
		}
		_, err = c.Read(buf)
		result <- err
	}()
	s, err := SendConfirmed(context.Background(), "tcp://"+ln.Addr().String(), 3*time.Second, []byte("ticket"))
	if err != nil || s.Done != DoneConfirmed {
		t.Fatalf("want confirmed, got %+v, %v", s, err)
	}
	select {
	case e := <-result:
		if e != io.EOF {
			t.Fatalf("the printer saw %v; want its late bytes read and a clean close (EOF)", e)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the printer never saw the connection close")
	}
}

// A status answer that comes after the wait gave up is read off before the
// connection is closed, so it does not land on a closed socket and draw a
// reset (some printers clear their buffer, the job's feed and cut with it, on
// a reset). The fake answers 100 ms after the wait ends and sends one more
// byte 30 ms later (that write fails if the first drew a reset), then reads:
// it must see the bridge's clean close (EOF), not a reset.
func TestLateAnswerIsDrainedBeforeTheClose(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	const wait = 200 * time.Millisecond
	result := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			result <- err
			return
		}
		defer c.Close()
		var stream []byte
		buf := make([]byte, 4096)
		for !bytes.HasSuffix(stream, DoneQuery) {
			n, err := c.Read(buf)
			stream = append(stream, buf[:n]...)
			if err != nil {
				result <- err
				return
			}
		}
		time.Sleep(wait + 100*time.Millisecond)
		_, _ = c.Write([]byte{0x00})
		// A second write fails if the first landed on a closed socket and
		// drew a reset.
		time.Sleep(30 * time.Millisecond)
		if _, err := c.Write([]byte{0x00}); err != nil {
			result <- err
			return
		}
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, err = c.Read(buf)
		result <- err
	}()
	start := time.Now()
	s, err := SendConfirmed(context.Background(), "tcp://"+ln.Addr().String(), wait, []byte("ticket"))
	if err != nil || s.Done != DoneNoReply {
		t.Fatalf("want delivered with no reply inside the wait, got %+v, %v", s, err)
	}
	if took := time.Since(start); took > wait+LateReplyDrain+200*time.Millisecond {
		t.Fatalf("the drain must be bounded by LateReplyDrain (%s); the send took %s", LateReplyDrain, took)
	}
	select {
	case e := <-result:
		if e != io.EOF {
			t.Fatalf("the printer saw %v; want its late answer read and a clean close (EOF)", e)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the printer never saw the connection close")
	}
}

// A printer that never answers and never closes its side: the drain gives up
// after LateReplyDrain, so a silent printer does not hold the send open.
func TestDrainIsBoundedOnASilentPrinter(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(c, int64(len("ticket")+len(DoneQuery))))
		<-hold // reads nothing more, never closes
	}()
	const wait = 100 * time.Millisecond
	start := time.Now()
	s, err := SendConfirmed(context.Background(), "tcp://"+ln.Addr().String(), wait, []byte("ticket"))
	took := time.Since(start)
	if err != nil || s.Done != DoneNoReply {
		t.Fatalf("want no reply, got %+v, %v", s, err)
	}
	if took < wait+LateReplyDrain-50*time.Millisecond || took > wait+LateReplyDrain+300*time.Millisecond {
		t.Fatalf("want the send to end ~%s after the wait (the drain), took %s", LateReplyDrain, took)
	}
}
