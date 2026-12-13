// SPDX-License-Identifier: MIT

package controller

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-profinet"
)

// TestRefusedBoundedByTheCallersContext: the application's own call waits
// for its Refused only as long as its context lets it, and then returns
// the refusal.
func TestRefusedBoundedByTheCallersContext(t *testing.T) {
	gate := make(chan struct{})
	t.Cleanup(func() { close(gate) })
	cd := runningAllowed(t, &Allowlist{
		Operations: []Operation{OpConnect, OpRead, OpWrite, OpPrmEnd},
		Refused:    func(Refusal) { <-gate },
	})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- cd.Reparameterize(ctx, nil) }()
	select {
	case err := <-done:
		if !errors.Is(err, profinet.ErrNotAllowed) {
			t.Fatalf("Reparameterize: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Reparameterize waited for a blocked Refused past its context")
	}
}

// TestRefusedReentrantThroughTheApplicationsLock: a Refused that calls
// Reparameterize under a lock of the application which the nested
// refusal's Refused also takes (here a sync.Once) completes once the
// nested call's context ends.
func TestRefusedReentrantThroughTheApplicationsLock(t *testing.T) {
	var cd *Device
	ready := make(chan struct{})
	inner := make(chan error, 1)
	var once sync.Once
	cd = runningAllowed(t, &Allowlist{
		Operations: []Operation{OpConnect, OpRead, OpWrite, OpPrmEnd},
		Refused: func(Refusal) {
			<-ready
			once.Do(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
				defer cancel()
				inner <- cd.Reparameterize(ctx, nil)
			})
		},
	})
	close(ready)
	outer := make(chan error, 1)
	go func() {
		outer <- cd.Reparameterize(context.Background(), []Parameter{{Slot: 2, Subslot: 1, Index: 0x10, Data: []byte{0, 5}}})
	}()
	select {
	case err := <-outer:
		if !errors.Is(err, profinet.ErrNotAllowed) {
			t.Fatalf("outer Reparameterize: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Reparameterize whose Refused calls Reparameterize did not return")
	}
	if err := <-inner; !errors.Is(err, profinet.ErrNotAllowed) {
		t.Fatalf("inner Reparameterize: %v", err)
	}
}

// TestRefusedAbandonedBounded (C6): refusals of the application's calls
// one after the other while Refused blocks, each abandoned when its
// call's context ends, leave at most maxRefusedRunning calls running; the
// refusals beyond are returned and logged without calling Refused, and
// once the calls return Refused is called again.
func TestRefusedAbandonedBounded(t *testing.T) {
	gate := make(chan struct{})
	var once sync.Once
	open := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(open)
	var calls, running atomic.Int32
	log := &textLog{}
	l, err := newAllow(&Allowlist{Operations: []Operation{OpConnect}, Refused: func(Refusal) {
		calls.Add(1)
		running.Add(1)
		defer running.Add(-1)
		<-gate
	}}, log)
	if err != nil {
		t.Fatal(err)
	}
	r := Refusal{Op: OpRead, Station: "dut", Record: Record{Slot: 2, Subslot: 1, Index: 0x10}}
	for range 3 * maxRefusedRunning {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
		err := l.check(ctx, r)
		cancel()
		if !errors.Is(err, profinet.ErrNotAllowed) {
			t.Fatalf("err %v", err)
		}
	}
	if n := calls.Load(); n != maxRefusedRunning {
		t.Fatalf("%d Refused calls, want %d at most while they run", n, maxRefusedRunning)
	}
	if !log.has("Refused not called") {
		t.Fatal("the calls not made are not logged")
	}
	open()
	waitTrue(t, "the abandoned calls to return", func() bool { return running.Load() == 0 && l.running.Load() == 0 })
	if err := l.check(context.Background(), r); !errors.Is(err, profinet.ErrNotAllowed) || calls.Load() != maxRefusedRunning+1 {
		t.Fatalf("after the calls returned: %v, %d calls", err, calls.Load())
	}
}
