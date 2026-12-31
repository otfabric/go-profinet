// SPDX-License-Identifier: MIT

package device

import (
	"context"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-profinet/controller"
	"github.com/otfabric/go-profinet/internal/guard"
	"github.com/otfabric/go-profinet/pnio"
)

// heldSaves is a scriptStore whose first Save blocks until gate closes.
func heldSaves() (st *scriptStore, entered, gate chan struct{}) {
	entered, gate = make(chan struct{}), make(chan struct{})
	st = &scriptStore{save: func(_ context.Context, n int) (bool, error) {
		if n == 0 {
			close(entered)
			<-gate
		}
		return true, nil
	}}
	return st, entered, gate
}

// TestStoreSaveEndsWithItsRequest (PN-3): the save of an I&M write
// belongs to its request. When the request is cancelled (a CL-RPC cancel
// ends the same context) while Store.Save blocks, the write stops
// waiting at once, long before StoreTimeout, and fails as a write error.
// The request's application-code reservation stays taken until the
// save returns, after the request ended; the uncertain save fences the
// store: the next change is refused, and once the save returned the one
// after reads the store back first.
func TestStoreSaveEndsWithItsRequest(t *testing.T) {
	st, entered, gate := heldSaves()
	var openOnce sync.Once
	open := func() { openOnce.Do(func() { close(gate) }) }
	defer open()
	d := storeDevice(t, st, time.Minute)
	r := d.budget.Reserve(netip.MustParsePrefix("192.168.0.0/24"))
	if r == nil {
		t.Fatal("no reservation")
	}
	ctx, cancel := context.WithCancel(guard.WithReservation(context.Background(), r))
	defer cancel()
	res := make(chan error, 1)
	go func() { res <- d.writeIM(ctx, &ar{}, func(m *IMData) { m.IM1.TagFunction = "cancelled" }) }()
	within(t, entered, "the save")
	start := time.Now()
	cancel()
	select {
	case err := <-res:
		wantStatus(t, err, pnio.RWWriteError, 0)
	case <-time.After(failSafe):
		t.Fatal("the cancelled write still waits for the save")
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("the cancelled write returned after %s", took)
	}
	// The request ends, as serveRPC's deferred Release does: the save
	// still holds the slot.
	r.Release()
	if n := d.budget.InUse(); n != 1 {
		t.Fatalf("%d slots in use while the abandoned save runs, want 1", n)
	}
	wantStatus(t, setIM4(d, 1), pnio.RWResourceBusy, 0)
	d.mu.Lock()
	tag := d.im.IM1.TagFunction
	d.mu.Unlock()
	if tag == "cancelled" {
		t.Fatal("the abandoned write was applied")
	}
	open()
	eventually(t, failSafe, "the slot freed", func() bool { return d.budget.InUse() == 0 })
	waitStoreIdle(t, d)
	if err := setIM4(d, 2); err != nil {
		t.Fatal(err)
	}
	if s := d.Stats().Store; s.Reconciled != 1 || s.Uncertain {
		t.Fatalf("stats %+v, want one reconciliation", s)
	}
}

// TestStoreSaveBoundByTheRequestDeadline (PN-3, through the RPC server):
// an I&M write whose Store.Save blocks is answered when its request's
// deadline (the server's handler timeout) ends, not after StoreTimeout;
// the request's reservation is held until the save returns.
func TestStoreSaveBoundByTheRequestDeadline(t *testing.T) {
	t.Parallel()
	st, entered, gate := heldSaves()
	var openOnce sync.Once
	open := func() { openOnce.Do(func() { close(gate) }) }
	defer open()
	n := newNet(t)
	d, _ := n.device(newRecHandler(), func(c *Config) {
		c.Store = st
		c.StoreTimeout = time.Minute
		c.rpcTimeout = 300 * time.Millisecond
	})
	p := n.peer(d, "192.168.0.2", true)
	req := p.ioCAR()
	p.establish(req)
	ctx, cancel := context.WithTimeout(context.Background(), failSafe)
	defer cancel()
	res := make(chan error, 1)
	start := time.Now()
	go func() {
		res <- p.rc.Write(ctx, req.AR.ARUUID, controller.Record{Slot: 0, Subslot: 1, Index: pnio.IndexIM1}, (&pnio.IM1{TagFunction: "late"}).Append(nil))
	}()
	within(t, entered, "the save")
	select {
	case err := <-res:
		if err == nil {
			t.Fatal("the write succeeded")
		}
	case <-time.After(failSafe):
		t.Fatal("the write still waits for the save")
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("the write was answered after %s", took)
	}
	if n := d.budget.InUse(); n != 1 {
		t.Fatalf("%d slots in use while the abandoned save runs, want 1", n)
	}
	open()
	eventually(t, failSafe, "the slot freed", func() bool { return d.budget.InUse() == 0 })
}
