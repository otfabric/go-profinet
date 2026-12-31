// SPDX-License-Identifier: MIT

package controller

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-profinet"
	"github.com/otfabric/go-profinet/device"
	"github.com/otfabric/go-profinet/internal/leakcheck"
)

// rowsBound bounds every wait of these tests.
const rowsBound = 10 * time.Second

// appHoldOnState is application code that blocks until gate closes.
func appHoldOnState(gate <-chan struct{}) { <-gate }

// countMetrics counts the state changes the controller reports.
type countMetrics struct {
	profinet.NopMetrics
	changes atomic.Int64
}

func (m *countMetrics) OnStateChange(string, string, string, error) { m.changes.Add(1) }

// TestOnStateBlockedAcrossReconnects (C5, C6, C11): an OnState that
// blocks, ignoring everything, holds only the notifications queued behind
// it. The device reconnects again and again meanwhile and Metrics, which
// has a queue of its own, sees every change; the blocked call is the only
// one running, never replaced by another goroutine however often the AR
// is rebuilt, and nothing is dropped while the queue has room. Close then
// returns within CloseTimeout and its second, the call abandoned and the
// queued notifications dropped, both counted; the call is then the only
// goroutine left, and once it returns nothing is.
func TestOnStateBlockedAcrossReconnects(t *testing.T) {
	before := leakcheck.Snapshot()
	gate := make(chan struct{})
	released := false
	release := func() {
		if !released {
			released = true
			close(gate)
		}
	}
	defer release()
	var c1 *Device
	t.Run("reconnects", func(t *testing.T) {
		defer func() {
			if t.Failed() {
				release()
			}
		}()
		var held atomic.Bool
		in := make(chan struct{})
		met := &countMetrics{}
		c, c1b, _, d1, _ := ctrlTwo(t, func(cfg *Config) { cfg.Metrics = met }, DeviceConfig{DataHoldFactor: stallHold, WatchdogFactor: stallHold, OnState: func(_, to State, _ error) {
			if to == StateOffline && held.CompareAndSwap(false, true) {
				close(in)
				appHoldOnState(gate)
			}
		}}, DeviceConfig{DataHoldFactor: stallHold, WatchdogFactor: stallHold})
		c1 = c1b
		const generations = 4
		for i := range generations {
			changes := met.changes.Load()
			if ok, st := restarts(c1, d1); !ok {
				t.Fatalf("generation %d: no reconnect while OnState blocks: in %s", i, st)
			}
			if i == 0 {
				entered(t, in, "OnState")
			}
			// Metrics goes on: another category, another queue.
			eventually(t, rowsBound, "Metrics to see the reconnect", func() bool { return met.changes.Load() > changes })
		}
		isCallback := func(g leakcheck.Goroutine) bool { return strings.Contains(g.Stack, "controller.appHoldOnState") }
		if _, cbs := leakcheck.Abandoned(before, 0, isCallback); len(cbs) != 1 {
			t.Fatalf("%d goroutines in OnState after %d reconnects", len(cbs), generations)
		}
		s := c1.Stats().Notifications
		if s.Delivered == 0 || s.Dropped != 0 || s.Abandoned != 0 {
			t.Fatalf("notifications %+v while OnState blocks", s)
		}
		start := time.Now()
		closed := make(chan struct{})
		go func() { _ = c.Close(); close(closed) }()
		select {
		case <-closed:
		case <-time.After(rowsBound):
			t.Fatal("Close waits for OnState")
		}
		if took := time.Since(start); took > 50*time.Millisecond+2*time.Second {
			t.Fatalf("Close took %s", took)
		}
		if s := c1.Stats().Notifications; s.Abandoned != 1 || s.Dropped == 0 {
			t.Fatalf("notifications after Close %+v: want the call abandoned and those queued behind it dropped", s)
		}
	})
	isCallback := func(g leakcheck.Goroutine) bool { return strings.Contains(g.Stack, "controller.appHoldOnState") }
	leaked, callbacks := leakcheck.Abandoned(before, leakcheck.Grace, isCallback)
	if len(leaked) != 0 || len(callbacks) != 1 {
		release()
		t.Fatalf("after Close: %d callbacks, leaked %s", len(callbacks), leakcheck.Report(leaked))
	}
	release()
	if left := leakcheck.Wait(before, leakcheck.Grace); len(left) != 0 {
		t.Fatalf("after OnState returned: %s", leakcheck.Report(left))
	}
	if s := c1.Stats().Notifications; s.Abandoned != 1 {
		t.Fatalf("notifications after the call returned %+v", s)
	}
}

// ctrlTwo runs a controller with two devices, dut1 and dut2, both Running
// with their ARs in Data. It polls the states: WaitState would wait for
// OnState.
func ctrlTwo(t *testing.T, cfg func(*Config), one, two DeviceConfig) (*Controller, *Device, *Device, *device.Device, *device.Device) {
	t.Helper()
	n := newNet(t)
	c, _ := n.controller(func(c *Config) { c.CloseTimeout = 50 * time.Millisecond; cfg(c) })
	d1, _ := n.device("192.168.0.10", func(c *device.Config) { c.StationName = "dut1" })
	d2, _ := n.device("192.168.0.11", func(c *device.Config) { c.StationName = "dut2" })
	one.StationName, one.Model = "dut1", testModel()
	two.StationName, two.Model = "dut2", testModel()
	for _, dc := range []*DeviceConfig{&one, &two} {
		dc.ReconnectMin, dc.ReconnectMax = 10*time.Millisecond, 50*time.Millisecond
	}
	c1, err := c.AddDevice(one)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := c.AddDevice(two)
	if err != nil {
		t.Fatal(err)
	}
	for _, cd := range []*Device{c1, c2} {
		eventually(t, 15*time.Second, cd.Name()+" Running", func() bool { st, _ := cd.State(); return st == StateRunning })
	}
	waitDeviceData(t, d1)
	waitDeviceData(t, d2)
	return c, c1, c2, d1, d2
}

// appCtrlCrossCalls is application code that calls the Controller's and
// the Devices' methods a callback may call, but Close (row C4): it
// reports an error of a record read of the other device, which runs.
func appCtrlCrossCalls(c *Controller, own, other *Device) error {
	_ = c.Devices()
	_, _ = c.Device(other.Name())
	_ = c.Callbacks()
	_ = c.ObjectUUID()
	for _, d := range []*Device{own, other} {
		_, _ = d.State()
		_ = d.Stats()
		_, _ = d.AR()
		_ = d.ARUUID()
		_ = d.MAC()
		_ = d.IP()
		_ = d.ModuleDiff()
		_, _, _ = d.Input(1, 1)
		_, _ = d.ConsumerStatus(1, 1)
		_ = d.SetOutput(2, 1, []byte{1, 2, 3, 4}, 0x80)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := other.ReadIM0(ctx); err != nil {
		return err
	}
	return nil
}

// TestCallbacksMayCallOtherAPIs (C2, C3): OnState, OnAlarm and Metrics
// may call the methods of the Controller and of its Devices, a record
// read included, while the notification or observation is in progress;
// the same methods called from another goroutine meanwhile return. From
// OnState, WaitState for the state it reports returns only when its
// context ends: that state is notified once OnState returned
// (documented).
func TestCallbacksMayCallOtherAPIs(t *testing.T) {
	for _, site := range []string{"OnState", "OnAlarm", "Metrics"} {
		t.Run(site, func(t *testing.T) {
			var c atomic.Pointer[Controller]
			var c1p, c2p atomic.Pointer[Device]
			var armed atomic.Bool
			var once sync.Once
			results := make(chan error, 2)
			gate := make(chan struct{})
			defer close(gate)
			at := func(s string) {
				if s != site || !armed.Load() {
					return
				}
				once.Do(func() {
					results <- appCtrlCrossCalls(c.Load(), c1p.Load(), c2p.Load())
					if site == "OnState" {
						ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
						err := c1p.Load().WaitState(ctx, StateRunning)
						cancel()
						if !errors.Is(err, context.DeadlineExceeded) {
							results <- errors.New("WaitState from OnState: " + errString(err))
						} else {
							results <- nil
						}
					}
					<-gate
				})
			}
			m := &siteMetrics{at: at}
			cc, c1, c2, d1, _ := ctrlTwo(t, func(cfg *Config) { cfg.Metrics = m }, DeviceConfig{
				DataHoldFactor: stallHold, WatchdogFactor: stallHold,
				OnState: func(_, to State, _ error) {
					if to == StateRunning {
						at("OnState")
					}
				},
				OnAlarm: func(AlarmEvent) { at("OnAlarm") },
			}, DeviceConfig{DataHoldFactor: stallHold, WatchdogFactor: stallHold})
			c.Store(cc)
			c1p.Store(c1)
			c2p.Store(c2)
			armed.Store(true)
			if site == "OnState" {
				go restarts(c1, d1)
			} else {
				go func() { _ = sendProcessAlarm(d1, 3*time.Second) }()
			}
			n := 1
			if site == "OnState" {
				n = 2
			}
			for range n {
				select {
				case err := <-results:
					if err != nil {
						t.Fatalf("from %s: %v", site, err)
					}
				case <-time.After(rowsBound):
					t.Fatalf("the calls from %s did not return", site)
				}
			}
			other := make(chan error, 1)
			go func() { other <- appCtrlCrossCalls(cc, c1, c2) }()
			select {
			case err := <-other:
				if err != nil {
					t.Fatalf("from another goroutine while %s runs: %v", site, err)
				}
			case <-time.After(rowsBound):
				t.Fatalf("the calls from another goroutine while %s runs did not return", site)
			}
		})
	}
}

func errString(err error) string {
	if err == nil {
		return "nil"
	}
	return err.Error()
}

// siteMetrics runs at from OnAlarm of dut1.
type siteMetrics struct {
	profinet.NopMetrics
	at func(string)
}

func (m *siteMetrics) OnAlarm(st, _ string, _ bool) {
	if st == "dut1" {
		m.at("Metrics")
	}
}
