// SPDX-License-Identifier: MIT

package mrp

import (
	"sync"
	"testing"
	"time"
)

// holdLogger blocks every call until the test releases it.
type holdLogger struct {
	once    sync.Once
	entered chan struct{}
	gate    chan struct{}
}

func (l *holdLogger) hold()                 { l.once.Do(func() { close(l.entered) }); <-l.gate }
func (l *holdLogger) Debugf(string, ...any) { l.hold() }
func (l *holdLogger) Infof(string, ...any)  { l.hold() }
func (l *holdLogger) Warnf(string, ...any)  { l.hold() }
func (l *holdLogger) Errorf(string, ...any) { l.hold() }

// TestBlockedLoggerDoesNotHoldTheRing (C1 for the Logger): while the
// Logger blocks on an entry of the ring state machine, the manager closes
// the ring and, when the tests stop coming around, opens it again; Close
// returns within its second, the Logger abandoned.
func TestBlockedLoggerDoesNotHoldTheRing(t *testing.T) {
	p := quiet
	p.TestInterval = 10 * time.Millisecond
	lg := &holdLogger{entered: make(chan struct{}), gate: make(chan struct{})}
	defer close(lg.gate)
	r := newRigWith(t, RoleManager, p, [2]bool{true, true}, func(c *Config) { c.Logger = lg })
	test := r.nextTest(0)
	r.put(1, MACTest, Frame{Test: test.Test})
	r.wait("the ring to close", func(s Status) bool { return !s.RingOpen })
	select {
	case <-lg.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("nothing logged")
	}
	r.wait("the ring to open while the Logger blocks", func(s Status) bool { return s.RingOpen && !s.Blocked[1] && s.Transitions == 1 })
	done := make(chan struct{})
	start := time.Now()
	go func() { _ = r.ent.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Close waits for the Logger")
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("Close took %s", took)
	}
}

// TestOnChangeDoesNotHoldTheRing: an OnChange that blocks does not stop
// the ring state machine: the manager closes the ring and, when the tests
// stop coming around, opens it again.
func TestOnChangeDoesNotHoldTheRing(t *testing.T) {
	p := quiet
	p.TestInterval = 10 * time.Millisecond
	gate, entered := make(chan struct{}), make(chan struct{})
	defer close(gate)
	var once sync.Once
	block := func() { once.Do(func() { close(entered) }); <-gate }
	r := newRig(t, RoleManager, p, [2]bool{true, true})
	r.onChange.Store(&block)
	test := r.nextTest(0)
	r.put(1, MACTest, Frame{Test: test.Test})
	r.wait("the ring to close", func(s Status) bool { return !s.RingOpen })
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("OnChange not called")
	}
	r.wait("the ring to open while OnChange blocks", func(s Status) bool { return s.RingOpen && !s.Blocked[1] && s.Transitions == 1 })
	// Close does not wait for the blocked OnChange beyond its bound.
	done := make(chan struct{})
	go func() { _ = r.ent.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Close waits for OnChange")
	}
}

// TestOnChangePanicIsContained: an OnChange that panics does not end the
// process; the state machine and the next notifications go on.
func TestOnChangePanicIsContained(t *testing.T) {
	r := newRig(t, RoleClient, quiet, [2]bool{true, false})
	fail := func() { panic("application") }
	r.onChange.Store(&fail)
	r.wait("the first port", func(s Status) bool { return s.State == StateDEIdle })
	eventually(t, 10*time.Second, "the OnChange that panics", func() bool { return r.changes.Load() >= 1 })
	before := r.changes.Load()
	r.ports[1].SetLinkUp(true)
	r.wait("the second port", func(s Status) bool { return s.State == StatePT && s.Blocked[1] })
	eventually(t, 10*time.Second, "the next OnChange", func() bool { return r.changes.Load() > before })
}

// TestCloseFromOnChange (C4): Close called from OnChange does not wait
// for the call it is made from: it returns well within its second, and
// the call is not counted as abandoned.
func TestCloseFromOnChange(t *testing.T) {
	r := newRig(t, RoleClient, quiet, [2]bool{true, false})
	took := make(chan time.Duration, 1)
	var once sync.Once
	closeFrom := func() {
		once.Do(func() {
			start := time.Now()
			_ = r.ent.Close()
			took <- time.Since(start)
		})
	}
	r.onChange.Store(&closeFrom)
	r.ports[1].SetLinkUp(true)
	select {
	case d := <-took:
		if d > 500*time.Millisecond {
			t.Fatalf("Close from OnChange took %s", d)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close from OnChange did not return")
	}
	if s := r.ent.Notifications(); s.Abandoned != 0 {
		t.Fatalf("notifications %+v", s)
	}
}
