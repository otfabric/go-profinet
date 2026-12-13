// SPDX-License-Identifier: MIT

package controller

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-profinet"
	"github.com/otfabric/go-profinet/internal/guard"
	"github.com/otfabric/go-profinet/pnio"
)

// The tests of this file check that Allowlist.Refused, the controller's
// security events, has admission capacity that Metrics cannot take,
// losses counted apart, and delivery that a blocked Metrics does not
// obstruct, nor a blocked Refused Metrics (OBS-R03 of the engineering
// policy).

// holdingMetrics blocks every OnRetry until gate closes once hold is set,
// and counts the calls that returned.
type holdingMetrics struct {
	profinet.NopMetrics
	hold    atomic.Bool
	entered chan struct{}
	once    sync.Once
	gate    chan struct{}
	retries atomic.Int32
}

func (m *holdingMetrics) OnRetry(string, int, time.Duration, error) {
	if m.hold.Load() {
		m.once.Do(func() { close(m.entered) })
		<-m.gate
	}
	m.retries.Add(1)
}

// refuseOwn reports a refused Write of the controller's own goroutines,
// the path of a device's lifecycle and alarm handling.
func refuseOwn(t *testing.T, c *Controller, index uint16) {
	t.Helper()
	r := Refusal{Op: OpWrite, Station: "dut", Record: Record{Slot: 2, Subslot: 1, Index: pnio.Index(index)}}
	if err := c.allow.check(ownContext(context.Background()), r); err == nil {
		t.Fatal("the write was allowed")
	}
}

func waitTrue(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen", what)
		}
	}
}

// TestRefusedAdmittedWhileMetricsBlocks: a Metrics that blocks forever
// and more Metrics calls than their queue holds leave Refused its own
// capacity: the refusals are delivered, the Metrics losses counted in
// Observations and none in SecurityEvents.
func TestRefusedAdmittedWhileMetricsBlocks(t *testing.T) {
	n := newNet(t)
	met := &holdingMetrics{entered: make(chan struct{}), gate: make(chan struct{})}
	defer close(met.gate)
	met.hold.Store(true)
	var got atomic.Int32
	c, _ := n.controller(func(cfg *Config) {
		cfg.Metrics, cfg.CloseTimeout = met, 50*time.Millisecond
		cfg.Allowed = &Allowlist{Operations: []Operation{OpConnect, OpRead}, Refused: func(Refusal) { got.Add(1) }}
	})
	c.met.OnRetry("dut", 1, time.Second, nil)
	<-met.entered
	for range 2 * guard.QueueSize {
		c.met.OnRetry("dut", 1, time.Second, nil)
	}
	for i := range 3 {
		refuseOwn(t, c, uint16(0x10+i))
	}
	waitTrue(t, "the refusals delivered", func() bool { return got.Load() == 3 })
	s := c.Callbacks()
	if s.SecurityEvents != (profinet.ObservationStats{Delivered: 3}) || s.Observations.Dropped < guard.QueueSize {
		t.Fatalf("callbacks %+v, want ordinary losses only", s)
	}
}

// TestBlockedRefusedDoesNotStopMetrics: a Refused that blocks does not
// stop Metrics; more refusals than their queue holds are dropped and
// counted in SecurityEvents only; Close returns within its bound with
// the blocked call abandoned.
func TestBlockedRefusedDoesNotStopMetrics(t *testing.T) {
	n := newNet(t)
	met := &holdingMetrics{}
	entered, gate := make(chan struct{}), make(chan struct{})
	defer close(gate)
	var once sync.Once
	const closeTimeout = 100 * time.Millisecond
	c, _ := n.controller(func(cfg *Config) {
		cfg.Metrics, cfg.CloseTimeout = met, closeTimeout
		cfg.Allowed = &Allowlist{Operations: []Operation{OpConnect, OpRead}, Refused: func(Refusal) {
			once.Do(func() { close(entered) })
			<-gate
		}}
	})
	refuseOwn(t, c, 0x10)
	<-entered
	const flood = 2 * guard.QueueSize
	for i := range flood {
		refuseOwn(t, c, uint16(0x11+i))
	}
	for range 3 {
		c.met.OnRetry("dut", 1, time.Second, nil)
	}
	waitTrue(t, "the Metrics delivered", func() bool { return met.retries.Load() == 3 })
	s := c.Callbacks()
	if s.SecurityEvents.Dropped != flood-guard.QueueSize || s.Observations != (profinet.ObservationStats{Delivered: 3}) {
		t.Fatalf("callbacks %+v, want the refusals' overflow dropped as security events", s)
	}
	start := time.Now()
	_ = c.Close()
	if took := time.Since(start); took > closeTimeout+closeLibraryTimeout+500*time.Millisecond {
		t.Fatalf("Close took %v", took)
	}
	s = c.Callbacks()
	if s.SecurityEvents.Abandoned != 1 || s.SecurityEvents.Dropped != flood || s.SecurityEvents.Delivered != 0 {
		t.Fatalf("security events after Close %+v, want the blocked one abandoned and the rest dropped", s.SecurityEvents)
	}
}

// TestCloseFromObservers (C4): Controller.Close called from Metrics or
// from Refused, on the controller's observation goroutines, does not
// wait for the call it is made from: it returns well within CloseTimeout,
// and the call is not counted as abandoned.
func TestCloseFromObservers(t *testing.T) {
	const closeTimeout = 2 * time.Second
	for _, which := range []string{"Metrics", "Refused"} {
		t.Run(which, func(t *testing.T) {
			n := newNet(t)
			var c *Controller
			ready := make(chan struct{})
			took := make(chan time.Duration, 1)
			var once sync.Once
			closeFrom := func() {
				<-ready
				once.Do(func() {
					start := time.Now()
					_ = c.Close()
					took <- time.Since(start)
				})
			}
			met := &closingMetrics{close: closeFrom}
			c, _ = n.controller(func(cfg *Config) {
				cfg.CloseTimeout = closeTimeout
				cfg.Metrics = met
				cfg.Allowed = &Allowlist{Operations: []Operation{OpConnect, OpRead}, Refused: func(Refusal) {
					if which == "Refused" {
						closeFrom()
					}
				}}
			})
			met.armed.Store(which == "Metrics")
			close(ready)
			if which == "Metrics" {
				c.met.OnRetry("dut", 1, time.Second, nil)
			} else {
				refuseOwn(t, c, 0x10)
			}
			select {
			case d := <-took:
				if d >= closeTimeout/2 {
					t.Fatalf("Close from %s took %s (CloseTimeout %s)", which, d, closeTimeout)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("Close from %s did not return", which)
			}
			s := c.Callbacks()
			if s.Observations.Abandoned != 0 || s.SecurityEvents.Abandoned != 0 {
				t.Fatalf("callbacks %+v: the call Close was made from counted as abandoned", s)
			}
		})
	}
}

// closingMetrics calls close from OnRetry once armed.
type closingMetrics struct {
	profinet.NopMetrics
	armed atomic.Bool
	close func()
}

func (m *closingMetrics) OnRetry(string, int, time.Duration, error) {
	if m.armed.Load() {
		m.close()
	}
}

// TestCloseAbandonsMetrics (C11): Close while Metrics blocks, ignoring
// everything, returns within CloseTimeout and the library's second; the
// call is counted as abandoned and the observations behind it dropped.
func TestCloseAbandonsMetrics(t *testing.T) {
	n := newNet(t)
	met := &holdingMetrics{entered: make(chan struct{}), gate: make(chan struct{})}
	defer close(met.gate)
	met.hold.Store(true)
	const closeTimeout = 100 * time.Millisecond
	c, _ := n.controller(func(cfg *Config) { cfg.Metrics, cfg.CloseTimeout = met, closeTimeout })
	c.met.OnRetry("dut", 1, time.Second, nil)
	<-met.entered
	for range 3 {
		c.met.OnRetry("dut", 1, time.Second, nil)
	}
	start := time.Now()
	done := make(chan struct{})
	go func() { _ = c.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Close waits for Metrics")
	}
	if took := time.Since(start); took > closeTimeout+closeLibraryTimeout+500*time.Millisecond {
		t.Fatalf("Close took %v", took)
	}
	if s := c.Callbacks().Observations; s.Abandoned != 1 || s.Dropped != 3 || s.Delivered != 0 {
		t.Fatalf("observations after Close %+v, want the blocked one abandoned and the rest dropped", s)
	}
}
