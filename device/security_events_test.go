// SPDX-License-Identifier: MIT

package device

import (
	"context"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-profinet"
	"github.com/otfabric/go-profinet/controller"
	"github.com/otfabric/go-profinet/internal/guard"
	"github.com/otfabric/go-profinet/pnio"
)

// The tests of this file check that Config.Events, the device's security
// events, have admission capacity that ordinary observations (Metrics,
// Handler.StateChanged) cannot take, losses counted apart, and delivery
// that a blocked ordinary consumer does not obstruct (OBS-R03 of the
// engineering policy).

// refuseWrites allows everything but a Write and a Connect of the
// controller "tool" (an IOSAR, peer.ioSAR).
func refuseWrites(_ context.Context, r Request) error {
	if r.Op == OpWrite || r.Op == OpConnect && r.AR.ControllerName == "tool" {
		return errNo
	}
	return nil
}

// countingMetrics counts OnRecord; hold, when set, blocks every OnRecord
// until its gate opens.
type countingMetrics struct {
	profinet.NopMetrics
	hold    *holdOnce
	mu      sync.Mutex
	records int
}

func (m *countingMetrics) OnRecord(string, string, uint16, time.Duration, error) {
	if m.hold != nil {
		m.hold.hold()
	}
	m.mu.Lock()
	m.records++
	m.mu.Unlock()
}

func (m *countingMetrics) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.records
}

func waitCond(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(failSafe); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen", what)
		}
	}
}

func hasEvent(ev *events, kind EventKind, op Operation, refused bool) bool {
	for _, e := range ev.all() {
		if e.Kind == kind && e.Op == op && (e.Err != nil) == refused {
			return true
		}
	}
	return false
}

// TestSecurityEventsAdmittedWhileMetricsBlocks: a Metrics callback that
// blocks forever and more ordinary observations than their queue holds
// leave the security events their own capacity: a refused Write and a
// refused Connect are still delivered to Events, the ordinary losses are
// counted in Observations and none in SecurityEvents.
func TestSecurityEventsAdmittedWhileMetricsBlocks(t *testing.T) {
	g := newHoldOnce()
	defer close(g.gate)
	n := newNet(t)
	ev := &events{}
	met := &countingMetrics{hold: g}
	d, _ := n.device(nil, func(c *Config) {
		c.Authorize, c.Events, c.Metrics = refuseWrites, ev.add, met
		c.CloseTimeout = 50 * time.Millisecond
	})
	p := n.peer(d, "192.168.0.2", true)
	req := p.ioCAR()
	p.establish(req)
	ctx, cancel := context.WithTimeout(context.Background(), failSafe)
	defer cancel()
	rec := controller.Record{Slot: 0, Subslot: 1, Index: pnio.IndexIM0}
	if _, err := p.rc.Read(ctx, req.AR.ARUUID, rec, 0); err != nil {
		t.Fatal(err)
	}
	within(t, g.entered, "the blocking OnRecord")
	// Peer-driven ordinary observations beyond the queue's capacity, as
	// the RPC workers report them.
	for range 2 * guard.QueueSize {
		d.met.OnRecord("ctl", "read", 0x10, time.Millisecond, nil)
	}
	if s := d.Stats().Callbacks.Observations; s.Dropped < guard.QueueSize {
		t.Fatalf("ordinary observations %+v, want the overflow dropped", s)
	}
	wantStatus(t, p.rc.Write(ctx, req.AR.ARUUID, controller.Record{Slot: 2, Subslot: 1, Index: 0x10}, []byte{0, 1}), pnio.RWAccessDenied, 0)
	_, err := p.connect(p.ioSAR())
	wantStatus(t, err, pnio.Code1CMRPC, pnio.CMRPCStateConflict)
	waitCond(t, "the refused Write's event", func() bool { return hasEvent(ev, EventDecided, OpWrite, true) })
	waitCond(t, "the refused Connect's events", func() bool {
		return hasEvent(ev, EventDecided, OpConnect, true) && hasEvent(ev, EventConnectRefused, OpConnect, true)
	})
	s := d.Stats().Callbacks
	if s.SecurityEvents.Dropped != 0 || s.SecurityEvents.Delivered == 0 || s.Observations.Dropped == 0 {
		t.Fatalf("callbacks %+v, want ordinary losses only", s)
	}
}

// TestBlockedEventsDoNotStopMetrics: an Events callback that blocks does
// not stop Metrics, and Close still returns within its bound
// (CloseTimeout + 1 s), the blocked call abandoned and the events behind
// it dropped, both counted in SecurityEvents only.
func TestBlockedEventsDoNotStopMetrics(t *testing.T) {
	g := newHoldOnce()
	defer close(g.gate)
	n := newNet(t)
	met := &countingMetrics{}
	const closeTimeout = 100 * time.Millisecond
	d, _ := n.device(nil, func(c *Config) {
		c.Authorize, c.Metrics = refuseWrites, met
		c.Events = func(Event) { g.hold() }
		c.CloseTimeout = closeTimeout
	})
	p := n.peer(d, "192.168.0.2", true)
	req := p.ioCAR()
	p.establish(req)
	within(t, g.entered, "the blocking Events call")
	ctx, cancel := context.WithTimeout(context.Background(), failSafe)
	defer cancel()
	// Refused writes: their events queue behind the blocked call, their
	// Metrics are delivered.
	for range 3 {
		wantStatus(t, p.rc.Write(ctx, req.AR.ARUUID, controller.Record{Slot: 2, Subslot: 1, Index: 0x10}, []byte{0, 1}), pnio.RWAccessDenied, 0)
	}
	waitCond(t, "the Metrics of the writes", func() bool { return met.count() == 3 })
	start := time.Now()
	within(t, closeDevice(d), "Close")
	if took := time.Since(start); took > closeTimeout+closeLibraryTimeout+500*time.Millisecond {
		t.Fatalf("Close took %v", took)
	}
	s := d.Stats().Callbacks
	if s.SecurityEvents.Abandoned != 1 || s.SecurityEvents.Dropped == 0 || s.SecurityEvents.Delivered != 0 {
		t.Fatalf("security events %+v, want the blocked call abandoned and the rest dropped", s.SecurityEvents)
	}
	if s.Observations.Abandoned != 0 || s.Observations.Dropped != 0 || s.Observations.Delivered == 0 {
		t.Fatalf("observations %+v, want every one delivered", s.Observations)
	}
}

// TestSecurityEventFlood: more security events than their queue holds,
// while Events blocks, are dropped and counted in SecurityEvents only;
// the queue holds at most its size, no goroutine is added per event, the
// requests that cause events are answered at once and Metrics goes on.
func TestSecurityEventFlood(t *testing.T) {
	g := newHoldOnce()
	n := newNet(t)
	met := &countingMetrics{}
	d, _ := n.device(nil, func(c *Config) {
		c.Authorize, c.Metrics = refuseWrites, met
		c.Events = func(Event) { g.hold() }
		c.CloseTimeout = 50 * time.Millisecond
	})
	p := n.peer(d, "192.168.0.2", true)
	req := p.ioCAR()
	p.establish(req)
	within(t, g.entered, "the blocking Events call")
	before := runtime.NumGoroutine()
	const flood = 4 * guard.QueueSize
	for i := range flood {
		d.emit(Event{Kind: EventConnectRefused, Op: OpConnect, Err: errNo, Index: pnio.Index(i)})
	}
	// Refusals from the network while the flood fills the queue: each is
	// answered without waiting for Events.
	ctx, cancel := context.WithTimeout(context.Background(), failSafe)
	defer cancel()
	for range 5 {
		start := time.Now()
		wantStatus(t, p.rc.Write(ctx, req.AR.ARUUID, controller.Record{Slot: 2, Subslot: 1, Index: 0x10}, []byte{0, 1}), pnio.RWAccessDenied, 0)
		if took := time.Since(start); took > time.Second {
			t.Fatalf("a refused Write took %v while Events blocks", took)
		}
	}
	waitCond(t, "the Metrics of the writes", func() bool { return met.count() == 5 })
	if after := runtime.NumGoroutine(); after > before+4 {
		t.Fatalf("goroutines %d before the flood, %d after", before, after)
	}
	s := d.Stats().Callbacks
	if s.SecurityEvents.Dropped < flood-guard.QueueSize+5 {
		t.Fatalf("security events %+v, want the flood's overflow dropped", s.SecurityEvents)
	}
	if s.Observations.Dropped != 0 {
		t.Fatalf("observations %+v, want none dropped", s.Observations)
	}
	// Released, the blocked call and the queue's events are delivered,
	// nothing more: the queue held at most its size.
	close(g.gate)
	within(t, d.sec.Drained(), "the queued events delivered")
	if s := d.Stats().Callbacks.SecurityEvents; s.Delivered != guard.QueueSize+1 {
		t.Fatalf("security events %+v, want the held one and a full queue delivered", s)
	}
}
