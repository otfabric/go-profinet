// SPDX-License-Identifier: MIT

package dcp

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-profinet"
)

// TestSetAllowlistRefusedBounded: a Refused that blocks keeps a Set no
// longer than its context lets it wait, and the client's other requests
// go on meanwhile (C1); the callback is counted as abandoned until it
// returns. Close does not wait for one either (C11).
func TestSetAllowlistRefusedBounded(t *testing.T) {
	gate, entered := make(chan struct{}), make(chan struct{}, 4)
	var once sync.Once
	open := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(open)
	e := newAllowEnv(t, ClientOptions{Allowed: &SetAllowlist{Blocks: []BlockID{CtrlSignal}, Refused: func(SetRefusal) {
		entered <- struct{}{}
		<-gate
	}}})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := e.client.SetName(ctx, e.mac, "x", false); !errors.Is(err, profinet.ErrNotAllowed) {
		t.Fatalf("err %v", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("the refusal returned after %v", took)
	}
	<-entered
	if s := e.client.Callbacks(); s.Abandoned != 1 || s.AbandonedTotal != 1 {
		t.Fatalf("callbacks %+v", s)
	}
	// C1: the client goes on while Refused blocks.
	if err := e.client.Signal(context.Background(), e.mac); err != nil {
		t.Fatal(err)
	}

	// C11: a refusal reported with no deadline ends at Close.
	errc := make(chan error, 1)
	go func() { errc <- e.client.SetName(context.Background(), e.mac, "y", false) }()
	<-entered
	closed := make(chan struct{})
	go func() {
		_ = e.client.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("Close waited for a blocked Refused")
	}
	if err := <-errc; !errors.Is(err, profinet.ErrNotAllowed) {
		t.Fatalf("err %v", err)
	}
	if s := e.client.Callbacks(); s.Abandoned != 2 {
		t.Fatalf("callbacks after Close %+v", s)
	}
	open()
	waitUntil(t, "the abandoned callbacks to return", func() bool { return e.client.Callbacks().Running == 0 })

	// A call whose context has ended already reports nothing.
	done, stop := context.WithCancel(context.Background())
	stop()
	e2 := newAllowEnv(t, ClientOptions{Allowed: &SetAllowlist{Refused: func(SetRefusal) { t.Error("Refused called for an ended context") }}})
	if err := e2.client.SetName(done, e2.mac, "z", false); !errors.Is(err, profinet.ErrNotAllowed) {
		t.Fatalf("err %v", err)
	}
}
