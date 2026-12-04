package cdp

import (
	"bufio"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProtocolErrorFormattingAndRingBuffer(t *testing.T) {
	pe1 := &ProtocolError{Code: -32000, Message: "Node is not an Element"}
	if got := pe1.Error(); got != "cdp -32000: Node is not an Element" {
		t.Fatalf("unexpected ProtocolError.Error(): %q", got)
	}
	pe2 := &ProtocolError{Code: -32602, Message: "Invalid parameters", Data: "ref missing"}
	if got := pe2.Error(); !strings.Contains(got, "ref missing") {
		t.Fatalf("unexpected ProtocolError.Error() with data: %q", got)
	}

	rb := newRingBuffer(16)
	_, _ = rb.Write([]byte("0123456789abcdefXYZ"))
	if got := rb.String(); got != "3456789abcdefXYZ" {
		t.Fatalf("ringBuffer overflow got %q, want 3456789abcdefXYZ", got)
	}
}

// TestCallWriteDeadlineBreaksHungBrowser proves the write bound.
//
// The failure being guarded against is not a slow reply: it is a browser that
// stopped reading its stdin. The kernel pipe buffer then fills, Write blocks
// while holding writeMu, and every subsequent command — including the ones a
// caller would use to diagnose or recover — queues behind it forever.
//
// Here the peer never reads, so the socket buffer fills and the write must fail
// with a deadline error rather than hanging. Without the deadline this test
// blocks until the go test timeout.
func TestCallWriteDeadlineBreaksHungBrowser(t *testing.T) {
	client, server, err := netPair(t)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	defer client.Close()
	defer server.Close()

	c := newConnForTest(client)

	// Send far more than any socket buffer will hold, without a reader on the
	// other end. The first writes succeed into the buffer; one of them must
	// eventually trip the deadline instead of blocking forever.
	done := make(chan error, 1)
	go func() {
		payload := strings.Repeat("A", 1<<20)
		var lastErr error
		for i := 0; i < 64; i++ {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			lastErr = c.Call(ctx, "", "Test.big", map[string]any{"blob": payload}, nil)
			cancel()
			if lastErr != nil {
				break
			}
		}
		done <- lastErr
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("every oversized write succeeded; the peer was never able to block us")
		}
		if !strings.Contains(err.Error(), "timeout") && !strings.Contains(err.Error(), "deadline") &&
			!strings.Contains(err.Error(), "write") {
			t.Fatalf("expected a write failure, got %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("Call blocked forever writing to a peer that stopped reading: writeMu deadlock is not guarded")
	}
}

// netPair returns a connected socket pair as *os.File handles, so the test
// exercises the real write path: SetWriteDeadline needs a real descriptor.
//
// A net.UnixConn pair is used rather than a pipe so both directions stay
// available, which is what a CDP transport looks like.
func netPair(t *testing.T) (client, server *os.File, err error) {
	t.Helper()
	dir, err := os.MkdirTemp("", "cdppair")
	if err != nil {
		return nil, nil, err
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "s.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, nil, err
	}
	defer ln.Close()

	type accepted struct {
		c   net.Conn
		err error
	}
	ch := make(chan accepted, 1)
	go func() {
		c, e := ln.Accept()
		ch <- accepted{c, e}
	}()

	dialer := net.Dialer{}
	c1, err := dialer.Dial("unix", path)
	if err != nil {
		return nil, nil, err
	}
	a := <-ch
	if a.err != nil {
		c1.Close()
		return nil, nil, a.err
	}
	f1, err := c1.(*net.UnixConn).File()
	if err != nil {
		c1.Close()
		a.c.Close()
		return nil, nil, err
	}
	f2, err := a.c.(*net.UnixConn).File()
	if err != nil {
		c1.Close()
		a.c.Close()
		f1.Close()
		return nil, nil, err
	}
	c1.Close()
	a.c.Close()
	return f1, f2, nil
}

// newConnForTest builds a Conn around one socket handle.
func newConnForTest(f *os.File) *Conn {
	return &Conn{
		w:       f,
		r:       bufio.NewReader(f),
		pending: map[int64]chan response{},
		done:    make(chan struct{}),
		exited:  make(chan struct{}),
	}
}
