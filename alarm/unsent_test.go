// SPDX-License-Identifier: MIT

package alarm

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-profinet"
	"github.com/otfabric/go-profinet/ethernet"
	"github.com/otfabric/go-profinet/l2"
	"github.com/otfabric/go-profinet/vnet"
)

// fullPort is a port that has no room for the next full frames.
type fullPort struct {
	l2.Port
	full atomic.Int32
	// cancel, when set, ends the context at the second frame.
	cancel context.CancelFunc
	sent   atomic.Int32
}

func (p *fullPort) WriteFrame(ctx context.Context, b []byte) error {
	if p.full.Add(-1) >= 0 {
		return profinet.ErrTimeout
	}
	if p.cancel != nil && p.sent.Add(1) > 1 {
		p.cancel()
		return ctx.Err()
	}
	return p.Port.WriteFrame(ctx, b)
}

// TestUnsentIsNotUnacknowledged: a DATA PDU that finds no room at the port
// was not refused by the peer: the endpoint goes on, with the same sequence
// number.
func TestUnsentIsNotUnacknowledged(t *testing.T) {
	n := vnet.New(9)
	t.Cleanup(func() { _ = n.Close() })
	b := newSide(t, n, 0xB)
	ep, err := n.NewEndpoint(vnet.EndpointConfig{MAC: ethernet.MAC{2, 0, 0, 0, 0, 0xA}})
	if err != nil {
		t.Fatal(err)
	}
	p := &fullPort{Port: ep}
	m := l2.NewMux(p)
	t.Cleanup(func() { _ = m.Close() })
	mgr, err := NewManager(m)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	a := &side{ep: ep, mux: m, mgr: mgr, mac: m.HardwareAddr()}
	ea := a.open(t, EndpointConfig{High: true, LocalRef: 1, RemoteRef: 2, RemoteMAC: b.mac, Timeout: 200 * time.Millisecond, Retries: 3})
	b.open(t, EndpointConfig{High: true, LocalRef: 2, RemoteRef: 1, RemoteMAC: a.mac, Timeout: 200 * time.Millisecond, Retries: 3})
	ctx := context.Background()
	for _, send := range []func() error{
		func() error { return ea.Send(ctx, []byte("x")) },
		func() error {
			tr, err := ea.Start(ctx, []byte("x"))
			if err == nil {
				<-tr.Done()
				err = tr.Err()
			}
			return err
		},
	} {
		ea.mu.Lock()
		next := ea.nextSend
		ea.mu.Unlock()
		p.full.Store(1)
		if err := send(); !errors.Is(err, profinet.ErrResourceExhausted) || errors.Is(err, profinet.ErrTimeout) {
			t.Fatalf("no room: %v", err)
		}
		ea.mu.Lock()
		again := ea.nextSend
		ea.mu.Unlock()
		if again != next {
			t.Errorf("sequence number %d after %d was not sent", again, next)
		}
		if err := send(); err != nil {
			t.Fatalf("after it: %v", err)
		}
	}
	waitFor(t, "delivery", func() bool { return len(b.received()) == 2 })
	// A retransmission whose context ended: the PDU stays pending.
	b.ep.SetLinkUp(false)
	cctx, cancel := context.WithCancel(ctx)
	p.cancel = cancel
	if err := ea.Send(cctx, []byte("x")); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
	ea.mu.Lock()
	defer ea.mu.Unlock()
	if ea.pending == nil || ea.failed != nil {
		t.Errorf("pending %v, failed %v", ea.pending, ea.failed)
	}
}
