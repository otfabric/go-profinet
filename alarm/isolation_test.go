// SPDX-License-Identifier: MIT

package alarm

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-profinet"
	"github.com/otfabric/go-profinet/pnio"
	"github.com/otfabric/go-profinet/vnet"
)

// TestErrDoesNotHoldTheManager: an OnErr that blocks on an ERR PDU a
// peer sent holds only its own endpoint: another endpoint of the same
// Manager still gets its DATA acknowledged.
func TestErrDoesNotHoldTheManager(t *testing.T) {
	n := vnet.New(9)
	t.Cleanup(func() { _ = n.Close() })
	a, b := newSide(t, n, 0xA), newSide(t, n, 0xB)
	gate, entered := make(chan struct{}), make(chan struct{})
	var once sync.Once
	x := b.open(t, EndpointConfig{High: true, LocalRef: 2, RemoteRef: 1, RemoteMAC: a.mac, Timeout: time.Second, Retries: 3,
		OnErr: func(pnio.Status) { once.Do(func() { close(entered) }); <-gate }})
	b.open(t, EndpointConfig{High: true, LocalRef: 4, RemoteRef: 3, RemoteMAC: a.mac, Timeout: time.Second, Retries: 3})
	ex := a.open(t, EndpointConfig{High: true, LocalRef: 1, RemoteRef: 2, RemoteMAC: b.mac, Timeout: time.Second, Retries: 3})
	ay := a.open(t, EndpointConfig{High: true, LocalRef: 3, RemoteRef: 4, RemoteMAC: b.mac, Timeout: 200 * time.Millisecond, Retries: 3})
	if err := ex.transmit(context.Background(), &PDU{Type: PDUErr, VarPart: []byte{0xCF, 0x81, 0xFD, 0x05}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("OnErr not called")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := ay.Send(ctx, []byte("y")); err != nil {
		t.Fatalf("another endpoint while an OnErr blocks: %v", err)
	}
	close(gate)
	_ = x
}

// TestCallbackFailuresAreContained: an OnData and an OnErr that panic or
// end their goroutine do not end the process or the endpoint.
func TestCallbackFailuresAreContained(t *testing.T) {
	for name, fail := range map[string]func(){"panic": func() { panic("application") }, "goexit": runtime.Goexit} {
		t.Run(name, func(t *testing.T) {
			n := vnet.New(9)
			t.Cleanup(func() { _ = n.Close() })
			a, b := newSide(t, n, 0xA), newSide(t, n, 0xB)
			var data, errs atomic.Int32
			eb := b.open(t, EndpointConfig{High: true, LocalRef: 2, RemoteRef: 1, RemoteMAC: a.mac, Timeout: 200 * time.Millisecond, Retries: 3,
				OnData: func([]byte) {
					if data.Add(1) == 1 {
						fail()
					}
				},
				OnErr: func(pnio.Status) { errs.Add(1); fail() }})
			ea := a.open(t, EndpointConfig{High: true, LocalRef: 1, RemoteRef: 2, RemoteMAC: b.mac, Timeout: 200 * time.Millisecond, Retries: 3})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for _, v := range []string{"1", "2"} {
				if err := ea.Send(ctx, []byte(v)); err != nil {
					t.Fatalf("send %s: %v", v, err)
				}
			}
			waitFor(t, "the second DATA", func() bool { return data.Load() == 2 })
			if err := ea.transmit(ctx, &PDU{Type: PDUErr, VarPart: []byte{0xCF, 0x81, 0xFD, 0x05}}); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "the ERR", func() bool { return errs.Load() == 1 })
			_ = eb
		})
	}
}

// TestOnErrMayUseTheEndpoint (C2, C4): OnErr calls its own endpoint's
// methods (Stats, LocalRef, SendErr, Send) and finally Close; none of
// them waits for the OnErr call it is made from, and Close returns
// within its bound.
func TestOnErrMayUseTheEndpoint(t *testing.T) {
	n := vnet.New(10)
	t.Cleanup(func() { _ = n.Close() })
	a, b := newSide(t, n, 0xA), newSide(t, n, 0xB)
	type result struct {
		took  time.Duration
		ref   uint16
		errs  []error
		after error
	}
	done := make(chan result, 1)
	var x *Endpoint
	var once sync.Once
	ready := make(chan struct{})
	x = b.open(t, EndpointConfig{High: true, LocalRef: 2, RemoteRef: 1, RemoteMAC: a.mac, Timeout: 100 * time.Millisecond, Retries: 1,
		OnErr: func(pnio.Status) {
			<-ready
			once.Do(func() {
				start := time.Now()
				var r result
				_ = x.Stats()
				r.ref = x.LocalRef()
				// Each call its own context: one that runs to its deadline
				// leaves the next its full time.
				call := func(f func(context.Context) error) error {
					ctx, cancel := context.WithTimeout(context.Background(), time.Second)
					defer cancel()
					return f(ctx)
				}
				r.errs = append(r.errs, call(func(ctx context.Context) error {
					return x.SendErr(ctx, pnio.Status{Code: 0xCF, Decode: 0x81, Code1: 0xFD, Code2: 0x05})
				}))
				r.errs = append(r.errs, call(func(ctx context.Context) error { return x.Send(ctx, []byte("from OnErr")) }))
				x.Close()
				r.after = call(func(ctx context.Context) error { return x.Send(ctx, []byte{1}) })
				r.took = time.Since(start)
				done <- r
			})
		}})
	close(ready)
	ex := a.open(t, EndpointConfig{High: true, LocalRef: 1, RemoteRef: 2, RemoteMAC: b.mac, Timeout: time.Second, Retries: 3})
	if err := ex.transmit(context.Background(), &PDU{Type: PDUErr, VarPart: []byte{0xCF, 0x81, 0xFD, 0x05}}); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		if r.ref != 2 {
			t.Fatalf("LocalRef from OnErr %d", r.ref)
		}
		// Close does not wait for the OnErr call it is made from: the
		// calls before it are bounded by their context, Close by its own
		// bound.
		if r.took > 3*time.Second+closeTimeout {
			t.Fatalf("the calls from OnErr took %s", r.took)
		}
		if !errors.Is(r.after, profinet.ErrClosed) {
			t.Fatalf("Send after Close from OnErr: %v", r.after)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("OnErr's calls into its endpoint did not return")
	}
}
