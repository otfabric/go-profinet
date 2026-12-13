// SPDX-License-Identifier: MIT

package rpc

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-profinet/internal/leakcheck"
)

// callbackBound bounds every wait of these tests: a step that does not
// happen within it is a hang, and the test fails instead.
const callbackBound = 5 * time.Second

func closed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(callbackBound):
		t.Fatalf("%s did not happen", what)
	}
}

// TestServerHandlerMayUseTheServer (C1, C2, C3): while a handler blocks
// on its worker, another activity's call is served on the other worker;
// the handler may call the server's methods (Stats, Register, LocalAddr,
// BootTime), and a Client call to the same server from it is served on
// another worker: it never waits for the worker its caller holds.
func TestServerHandlerMayUseTheServer(t *testing.T) {
	gate, entered := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var srv *Server
	nested := make(chan error, 1)
	cli := NewClient(listen(t), true, ClientOptions{Retransmit: 100 * time.Millisecond})
	defer func() { _ = cli.Close() }()
	h := func(ctx context.Context, r *Request) ([]byte, error) {
		if r.Header.OpNum != 1 {
			return []byte("ok"), nil
		}
		_ = srv.Stats()
		_ = srv.LocalAddr()
		_ = srv.BootTime()
		srv.Register(NewRandomUUID(), 1, HandlerFunc(func(context.Context, *Request) ([]byte, error) { return nil, nil }))
		once.Do(func() { close(entered) })
		cctx, cancel := context.WithTimeout(ctx, callbackBound)
		_, err := cli.Do(cctx, srv.LocalAddr(), Call{Iface: testIface, IfaceVersion: 1, OpNum: 2})
		cancel()
		nested <- err
		<-gate
		return []byte("late"), nil
	}
	srv = NewServer(listen(t), true, ServerOptions{Workers: 2, HandlerTimeout: 300 * time.Millisecond})
	srv.Register(testIface, 1, HandlerFunc(h))
	defer func() { _ = srv.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), callbackBound)
	defer cancel()
	outer := make(chan error, 1)
	go func() {
		_, err := cli.Do(ctx, srv.LocalAddr(), Call{Iface: testIface, IfaceVersion: 1, OpNum: 1})
		outer <- err
	}()
	closed(t, entered, "the handler")
	// The nested call needs a second worker; it is free.
	select {
	case err := <-nested:
		if err != nil {
			t.Fatalf("call from the handler: %v", err)
		}
	case <-time.After(callbackBound):
		t.Fatal("the call from the handler did not return")
	}
	// Another activity is served meanwhile.
	if r, err := cli.Do(ctx, srv.LocalAddr(), Call{Iface: testIface, IfaceVersion: 1, OpNum: 2}); err != nil || string(r.Body) != "ok" {
		t.Fatalf("another call while the handler blocks: %v", err)
	}
	close(gate)
	select {
	case err := <-outer:
		if err != nil {
			t.Fatalf("outer call: %v", err)
		}
	case <-time.After(callbackBound):
		t.Fatal("the outer call did not return")
	}
}

// TestServerCloseFromHandler (C4): Close called from a handler returns
// without waiting for it, well within its bound, and nothing is sent for
// the call it ran in.
func TestServerCloseFromHandler(t *testing.T) {
	returned := make(chan time.Duration, 1)
	var srv *Server
	srv, _, peer := memServer(t, ServerOptions{}, func(ctx context.Context, r *Request) ([]byte, error) {
		start := time.Now()
		_ = srv.Close()
		returned <- time.Since(start)
		return []byte("after close"), nil
	})
	peer.sendPkt(srv.LocalAddr(), reqHeader(NewRandomUUID(), 1), nil)
	select {
	case took := <-returned:
		if took >= handlerCloseTimeout/2 {
			t.Fatalf("Close from a handler took %s", took)
		}
	case <-time.After(callbackBound):
		t.Fatal("Close from a handler did not return")
	}
	noPacket(t, peer)
	if s := srv.Stats().Callbacks; s.Abandoned != 0 {
		t.Fatalf("callbacks %+v: the calling handler is not abandoned", s)
	}
}

// TestServerCloseAbandonsHandler (C11): Close while a handler ignores its
// context returns within handlerCloseTimeout and its margin; the handler
// is then the only goroutine left, counted as abandoned; once it returns
// nothing is left, the count is back to zero, and what it returned is not
// sent.
func TestServerCloseAbandonsHandler(t *testing.T) {
	before := leakcheck.Snapshot()
	gate, entered := make(chan struct{}), make(chan struct{})
	released := false
	release := func() {
		if !released {
			released = true
			close(gate)
		}
	}
	defer release()
	var srv *Server
	var peer *memConn
	t.Run("close", func(t *testing.T) {
		// A Close that waits for the handler would hold the cleanup of
		// the server too: a failure lets the handler go first.
		defer func() {
			if t.Failed() {
				release()
			}
		}()
		srv, _, peer = memServer(t, ServerOptions{}, func(ctx context.Context, r *Request) ([]byte, error) {
			close(entered)
			appBlockIgnoringContext(gate)
			return []byte("late"), nil
		})
		peer.sendPkt(srv.LocalAddr(), reqHeader(NewRandomUUID(), 1), nil)
		closed(t, entered, "the handler")
		start := time.Now()
		done := make(chan struct{})
		go func() { _ = srv.Close(); close(done) }()
		closed(t, done, "Close")
		if took := time.Since(start); took > handlerCloseTimeout+logCloseTimeout+time.Second {
			t.Fatalf("Close took %s", took)
		}
		if s := srv.Stats().Callbacks; s.Running != 1 || s.Abandoned != 1 || s.AbandonedTotal != 1 {
			t.Fatalf("callbacks after Close %+v", s)
		}
	})
	isHandler := func(g leakcheck.Goroutine) bool { return strings.Contains(g.Stack, "rpc.appBlockIgnoringContext") }
	leaked, callbacks := leakcheck.Abandoned(before, leakcheck.Grace, isHandler)
	if len(leaked) != 0 || len(callbacks) != 1 {
		t.Fatalf("after Close: %d handlers, leaked %s", len(callbacks), leakcheck.Report(leaked))
	}
	release()
	if left := leakcheck.Wait(before, leakcheck.Grace); len(left) != 0 {
		t.Fatalf("after the handler returned: %s", leakcheck.Report(left))
	}
	if s := srv.Stats().Callbacks; s.Running != 0 || s.Abandoned != 0 || s.AbandonedTotal != 1 {
		t.Fatalf("callbacks after the handler returned %+v", s)
	}
	noPacket(t, peer)
}

// appBlockIgnoringContext is application code that blocks until gate
// closes, whatever its context says.
func appBlockIgnoringContext(gate <-chan struct{}) { <-gate }
