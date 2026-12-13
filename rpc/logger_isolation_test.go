// SPDX-License-Identifier: MIT

package rpc

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// holdLogger blocks every call until the test releases it.
type holdLogger struct {
	once    sync.Once
	entered chan struct{}
	gate    chan struct{}
}

func newHoldLogger() *holdLogger {
	return &holdLogger{entered: make(chan struct{}), gate: make(chan struct{})}
}

func (l *holdLogger) hold()                 { l.once.Do(func() { close(l.entered) }); <-l.gate }
func (l *holdLogger) Debugf(string, ...any) { l.hold() }
func (l *holdLogger) Infof(string, ...any)  { l.hold() }
func (l *holdLogger) Warnf(string, ...any)  { l.hold() }
func (l *holdLogger) Errorf(string, ...any) { l.hold() }

// TestServerLoggerDoesNotStopTheReadLoop: while the Logger blocks on the
// report of a malformed packet, the server answers the next request.
func TestServerLoggerDoesNotStopTheReadLoop(t *testing.T) {
	lg := newHoldLogger()
	defer close(lg.gate)
	s, _, peer := memServer(t, ServerOptions{Logger: lg}, nil)
	addr := s.LocalAddr()
	if _, err := peer.WriteTo([]byte{0xde, 0xad}, addr); err != nil {
		t.Fatal(err)
	}
	select {
	case <-lg.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("not logged")
	}
	peer.sendPkt(addr, reqHeader(NewRandomUUID(), 1), []byte("x"))
	if _, _, _, ok := peer.recv(2 * time.Second); !ok {
		t.Fatal("a request after a malformed packet is not answered while the Logger blocks")
	}
}

// readFault is a PacketConn whose first ReadFrom fails with an error
// that is neither a timeout nor a close.
type readFault struct {
	net.PacketConn
	failed atomic.Bool
}

func (c *readFault) ReadFrom(b []byte) (int, net.Addr, error) {
	if !c.failed.Swap(true) {
		return 0, nil, errors.New("injected read fault")
	}
	return c.PacketConn.ReadFrom(b)
}

// TestClientLoggerDoesNotStopTheReadLoop (C1 for the client's Logger):
// while the Logger blocks on the report of a read error, the client's
// read loop goes on: a call is answered, and Close returns within its
// second, the Logger abandoned.
func TestClientLoggerDoesNotStopTheReadLoop(t *testing.T) {
	lg := newHoldLogger()
	defer close(lg.gate)
	srv := NewServer(listen(t), true, ServerOptions{})
	srv.Register(testIface, 1, HandlerFunc(func(context.Context, *Request) ([]byte, error) { return []byte("ok"), nil }))
	defer func() { _ = srv.Close() }()
	cli := NewClient(&readFault{PacketConn: listen(t)}, true, ClientOptions{Retransmit: 100 * time.Millisecond, Logger: lg})
	select {
	case <-lg.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("not logged")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := cli.Do(ctx, srv.LocalAddr(), Call{Iface: testIface, IfaceVersion: 1, OpNum: 1}); err != nil {
		t.Fatalf("a call while the Logger blocks: %v", err)
	}
	done := make(chan struct{})
	start := time.Now()
	go func() { _ = cli.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close waits for the Logger")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("Close took %s", took)
	}
}
