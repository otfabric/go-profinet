// SPDX-License-Identifier: MIT

package lldp

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-profinet/vnet"
)

// holdLogger blocks every call until the test releases it.
type holdLogger struct {
	once    sync.Once
	entered chan struct{}
	gate    chan struct{}
}

func (l *holdLogger) hold()                 { l.once.Do(func() { close(l.entered) }); <-l.gate }
func (l *holdLogger) Debugf(string, ...any) { l.hold() }
func (l *holdLogger) Infof(string, ...any)  { l.hold() }
func (l *holdLogger) Warnf(string, ...any)  { l.hold() }
func (l *holdLogger) Errorf(string, ...any) { l.hold() }

// TestBlockedLoggerDoesNotStopTheAgent (C1 for the Logger): while the
// Logger blocks on the entry of a Local that panicked, the agent sends
// the next frame (SendNow returns), takes a peer's frames into its
// table, and Close returns within its second, the Logger abandoned.
func TestBlockedLoggerDoesNotStopTheAgent(t *testing.T) {
	n := vnet.New(1)
	defer func() { _ = n.Close() }()
	peer := newNode(t, n, 2)
	lg := &holdLogger{entered: make(chan struct{}), gate: make(chan struct{})}
	defer close(lg.gate)
	var calls atomic.Int32
	local := func() LocalInfo {
		if calls.Add(1) == 2 {
			panic("application")
		}
		return LocalInfo{StationName: "tx", PortName: "port-001"}
	}
	a, err := NewAgent(newNode(t, n, 1).mux, AgentOptions{Interval: time.Hour, Local: local, Logger: lg})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the first frame", func() bool { return a.Sent() == 1 })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Each SendNow runs on a goroutine of its own, so that one that
	// waits for the Logger fails the test instead of hanging it.
	sendNow := func(what string) {
		t.Helper()
		res := make(chan error, 1)
		go func() { res <- a.SendNow(ctx) }()
		select {
		case err := <-res:
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s did not return", what)
		}
	}
	// The second Local panics: the agent logs it and announces the first.
	sendNow("SendNow whose Local panics")
	select {
	case <-lg.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("nothing logged")
	}
	sendNow("SendNow while the Logger blocks")
	if a.Sent() != 3 {
		t.Fatalf("%d frames sent", a.Sent())
	}
	peer.sendLLDP(t, Frame{ChassisSubtype: 7, ChassisID: []byte("peer"), PortSubtype: 7, PortID: []byte("port-001"), TTL: 20})
	waitFor(t, "the peer in the table", func() bool { return len(a.Neighbors()) == 1 })
	done := make(chan struct{})
	start := time.Now()
	go func() { a.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close waits for the Logger")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("Close took %s", took)
	}
}
