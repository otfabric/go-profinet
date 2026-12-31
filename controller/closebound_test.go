// SPDX-License-Identifier: MIT

package controller

import (
	"testing"
	"time"

	"github.com/otfabric/go-profinet/vnet"
)

// TestCloseBoundedWhenReleaseUnanswered (PN-6): Close releases the AR
// with a Release call; when the device does not answer it, Close still
// returns within CloseTimeout plus the library's second, not after the
// device's RPCTimeout: the Release is bounded by Close's end time.
func TestCloseBoundedWhenReleaseUnanswered(t *testing.T) {
	const closeTimeout = 100 * time.Millisecond
	for _, which := range []string{"Device", "Controller"} {
		t.Run(which, func(t *testing.T) {
			n := newNet(t)
			c, _ := n.controller(func(cfg *Config) { cfg.CloseTimeout = closeTimeout })
			_, dn := n.device(devIP)
			cd, err := c.AddDevice(DeviceConfig{DataHoldFactor: stallHold, WatchdogFactor: stallHold, StationName: "dut", Model: testModel(), RPCTimeout: 30 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			waitState(t, cd, StateRunning, 10*time.Second)
			// The device answers nothing any more.
			dn.ep.SetFaults(vnet.Faults{Loss: 1})
			start := time.Now()
			done := make(chan struct{})
			go func() {
				if which == "Device" {
					_ = cd.Close()
				} else {
					_ = c.Close()
				}
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("Close waits for the unanswered Release")
			}
			if took, bound := time.Since(start), closeTimeout+closeLibraryTimeout+500*time.Millisecond; took > bound {
				t.Fatalf("Close took %s, bound %s", took, bound)
			}
			if _, ok := c.Device("dut"); ok {
				t.Fatal("the device is still on the controller")
			}
		})
	}
}
