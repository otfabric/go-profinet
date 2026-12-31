// SPDX-License-Identifier: MIT

package mrp

import (
	"testing"

	"github.com/otfabric/go-profinet/ethernet"
)

// TestFrameAfterRoleChange: a frame taken for one role that is worked on
// after the role changed leaves the ring state alone.
func TestFrameAfterRoleChange(t *testing.T) {
	mac := ethernet.MAC{2, 0, 0, 0, 0, 1}
	newEntity := func(acting Role) *Entity {
		p := quiet
		p.TestShortInterval = 1
		e := &Entity{cfg: Config{Role: RoleAuto, MAC: mac, Prio: 0x8000, Profile: p}, acting: acting, testNow: make(chan struct{}, 1)}
		e.up = [2]bool{true, true}
		e.ringOpen = true
		return e
	}
	// A client by now: its own last test, and a LinkChange, close or open
	// nothing and ask for no test.
	e := newEntity(RoleClient)
	e.state = StatePTIdle
	e.managerRecv(0, Frame{Test: &Test{SA: mac, Prio: 0x8000}})
	if e.blocked[1] || !e.ringOpen || e.state != StatePTIdle {
		t.Errorf("own test at a client: blocked %v, ring open %v, state %v", e.blocked, e.ringOpen, e.state)
	}
	e.ringOpen = false
	e.managerRecv(0, linkFrame(false))
	if e.ringOpen || e.transitions != 0 || e.addTest || len(e.testNow) != 0 {
		t.Errorf("LinkChange at a client: ring open %v, transitions %d, ADD_TEST %v, %d tests", e.ringOpen, e.transitions, e.addTest, len(e.testNow))
	}
	// Nor does a test interval that run began as a manager.
	e.misses = e.cfg.Profile.TestMax
	e.blocked[1] = true
	e.testTick(true)
	if e.ringOpen || !e.blocked[1] || e.state != StatePTIdle || e.testsSent.Load() != 0 {
		t.Errorf("test interval at a client: ring open %v, blocked %v, state %v, %d tests", e.ringOpen, e.blocked, e.state, e.testsSent.Load())
	}
	// A manager by now: another's test says nothing about its ring.
	e = newEntity(RoleManager)
	e.up[1] = false
	e.clientRecv(0, ethernet.Frame{}, Frame{Test: &Test{SA: ethernet.MAC{2, 0, 0, 0, 0, 2}, Prio: 0, RingState: RingClosed}})
	if !e.ringOpen || !e.ringMAC.IsZero() {
		t.Errorf("test of another at a manager: ring open %v, manager %s", e.ringOpen, e.ringMAC)
	}
}
