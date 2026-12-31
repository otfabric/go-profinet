// SPDX-License-Identifier: MIT

package controller

import (
	"context"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-profinet/device"
	"github.com/otfabric/go-profinet/internal/leakcheck"
	"github.com/otfabric/go-profinet/pnio"
)

// TestCallbackFailures: an OnState and an OnAlarm that panic or end their
// goroutine (runtime.Goexit) do not end the lifecycle, the alarm
// goroutine or the notification goroutine: the device reaches Running,
// its alarm is acknowledged and reported, and the failures are counted.
func TestCallbackFailures(t *testing.T) {
	for name, fail := range map[string]func(){"panic": func() { panic("callback") }, "goexit": runtime.Goexit} {
		t.Run(name, func(t *testing.T) {
			n := newNet(t)
			c, _ := n.controller()
			dev, _ := n.device(devIP)
			var states, alarms atomic.Int32
			cd, err := c.AddDevice(DeviceConfig{DataHoldFactor: stallHold, WatchdogFactor: stallHold, StationName: "dut", Model: testModel(),
				OnState: func(_, _ State, _ error) { states.Add(1); fail() },
				OnAlarm: func(AlarmEvent) { alarms.Add(1); fail() }})
			if err != nil {
				t.Fatal(err)
			}
			waitState(t, cd, StateRunning, 10*time.Second)
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				if ars := dev.ARs(); len(ars) == 1 && ars[0].State == device.ARStateData {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("device AR not in Data")
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := dev.SendAlarm(ctx, device.Alarm{Type: pnio.AlarmProcess, Slot: 3, Subslot: 1}); err != nil {
				t.Fatalf("alarm not acknowledged: %v", err)
			}
			for deadline := time.Now().Add(5 * time.Second); states.Load() < 2 || alarms.Load() != 1; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("%d state calls, %d alarm calls", states.Load(), alarms.Load())
				}
			}
			if s := cd.Stats().Notifications; s.Failed < 3 || s.Delivered != 0 {
				t.Fatalf("notifications %+v", s)
			}
		})
	}
}

// TestCloseFromOnState (C4): Device.Close and Controller.Close called from
// OnState return without waiting for the callback they run in: well
// within Config.CloseTimeout, the lifecycle stopped. The OnState is not
// abandoned (it is the caller); a notification queued behind it is
// dropped and counted.
func TestCloseFromOnState(t *testing.T) {
	const closeTimeout = 2 * time.Second
	for _, which := range []string{"Device", "Controller"} {
		t.Run(which, func(t *testing.T) {
			n := newNet(t)
			c, _ := n.controller(func(cfg *Config) { cfg.CloseTimeout = closeTimeout })
			n.device(devIP)
			var cd *Device
			returned := make(chan struct{})
			var once sync.Once
			ready := make(chan struct{})
			var took time.Duration
			var err error
			cd, err = c.AddDevice(DeviceConfig{DataHoldFactor: stallHold, WatchdogFactor: stallHold, StationName: "dut", Model: testModel(),
				OnState: func(_, to State, _ error) {
					if to != StateRunning {
						return
					}
					once.Do(func() {
						<-ready
						start := time.Now()
						if which == "Device" {
							_ = cd.Close()
						} else {
							_ = c.Close()
						}
						took = time.Since(start)
						close(returned)
					})
				}})
			if err != nil {
				t.Fatal(err)
			}
			close(ready)
			select {
			case <-returned:
			case <-time.After(10 * time.Second):
				t.Fatal("Close from OnState did not return")
			}
			// Waiting for itself would take the whole CloseTimeout.
			if took >= closeTimeout/2 {
				t.Fatalf("Close from OnState took %s (CloseTimeout %s)", took, closeTimeout)
			}
			if s, _ := cd.State(); s != StateStopped && s != StateRunning {
				t.Fatalf("state %s", s)
			}
			if _, ok := c.Device("dut"); ok {
				t.Fatal("the device is still on the controller")
			}
			// The OnState that called Close is not abandoned: Close did
			// not wait for it.
			if s := cd.Stats().Notifications; s.Abandoned != 0 {
				t.Fatalf("notifications %+v, want none abandoned", s)
			}
		})
	}
}

// appHoldOnAlarm is an OnAlarm that does not return before gate closes.
// Its name tells its goroutine from those the test itself starts.
func appHoldOnAlarm(gate <-chan struct{}) { <-gate }

// TestCloseAbandonsOnAlarm (C1, C11): Controller.Close returns within its
// bound while OnAlarm blocks on the device's notification goroutine; the
// callback is then the only goroutine left, counted as abandoned.
func TestCloseAbandonsOnAlarm(t *testing.T) {
	before := leakcheck.Snapshot()
	gate, entered := make(chan struct{}), make(chan struct{})
	var cd *Device
	t.Run("close", func(t *testing.T) {
		n := newNet(t)
		c, _ := n.controller(func(cfg *Config) { cfg.CloseTimeout = 50 * time.Millisecond })
		dev, _ := n.device(devIP)
		var once sync.Once
		var err error
		cd, err = c.AddDevice(DeviceConfig{DataHoldFactor: stallHold, WatchdogFactor: stallHold, StationName: "dut", Model: testModel(),
			OnAlarm: func(AlarmEvent) {
				once.Do(func() { close(entered) })
				appHoldOnAlarm(gate)
			}})
		if err != nil {
			t.Fatal(err)
		}
		waitState(t, cd, StateRunning, 10*time.Second)
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			if ars := dev.ARs(); len(ars) == 1 && ars[0].State == device.ARStateData {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("device AR not in Data")
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		go func() { _ = dev.SendAlarm(ctx, device.Alarm{Type: pnio.AlarmProcess, Slot: 3, Subslot: 1}) }()
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("OnAlarm not called")
		}
		closed := make(chan struct{})
		go func() {
			_ = c.Close()
			close(closed)
		}()
		select {
		case <-closed:
		case <-time.After(10 * time.Second):
			t.Fatal("Close waits for OnAlarm")
		}
		if s := cd.Stats().Notifications; s.Abandoned != 1 {
			t.Fatalf("notifications %+v", s)
		}
	})
	isCallback := func(g leakcheck.Goroutine) bool { return strings.Contains(g.Stack, "controller.appHoldOnAlarm") }
	leaked, callbacks := leakcheck.Abandoned(before, leakcheck.Grace, isCallback)
	if len(leaked) != 0 || len(callbacks) != 1 {
		close(gate)
		t.Fatalf("after Close: %d callbacks, leaked %s", len(callbacks), leakcheck.Report(leaked))
	}
	close(gate)
	if left := leakcheck.Wait(before, leakcheck.Grace); len(left) != 0 {
		t.Fatalf("after OnAlarm returned: %s", leakcheck.Report(left))
	}
	if s := cd.Stats().Notifications; s.Abandoned != 1 || s.Delivered != 0 {
		t.Fatalf("notifications %+v", s)
	}
}
