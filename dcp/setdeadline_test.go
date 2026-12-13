// SPDX-License-Identifier: MIT

package dcp

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-profinet"
)

// blockingStation is a fakeStation whose SetName does not return, and
// ignores every cancellation, until release is closed; entered is closed
// when it is first called.
type blockingStation struct {
	*fakeStation
	entered, release chan struct{}
	once             sync.Once
}

func (s *blockingStation) SetName(name string, permanent bool) BlockError {
	s.once.Do(func() { close(s.entered) })
	<-s.release
	return s.fakeStation.SetName(name, permanent)
}

func ipBlock() Block {
	return Block{ID: IPParameter, HasInfo: true, Info: QualifierTemporary, Data: []byte{192, 168, 0, 77, 255, 255, 255, 0, 0, 0, 0, 0}}
}

// waitUntil polls cond until it holds or 5 s passed.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestSetDeadlineAnswersAndKeepsSlot: a Set method that blocks past the
// Set's deadline does not keep the requester waiting: at the deadline the
// Set is answered with BlockErrorSetNotPossible for its block and for the
// block after it (which is not carried out), audited as timed out and
// counted; the method is abandoned and counted. Identify and Get of
// another requester are answered meanwhile (C1); the Set slot stays
// taken while the abandoned method runs, so another Set is refused with
// BlockErrorResource (C5); when it returns, the slot is free again and its
// late effect was not reported as success (C7).
func TestSetDeadlineAnswersAndKeepsSlot(t *testing.T) {
	var log auditLog
	e := newTxEnv(t, ResponderOptions{NoResponseDelay: true, Policy: Policy{SetTimeout: 100 * time.Millisecond, Audit: log.add}})
	st := &blockingStation{fakeStation: e.st, entered: make(chan struct{}), release: make(chan struct{})}
	e.r.station = st
	var once sync.Once
	open := func() { once.Do(func() { close(st.release) }) }
	t.Cleanup(open)

	start := time.Now()
	resp := e.call(t, e.a, ServiceSet, 1, nameBlock("plant-a"), ipBlock())
	if took := time.Since(start); took > time.Second {
		t.Fatalf("answered after %v", took)
	}
	if got := blockErrors(t, resp); !slices.Equal(got, []BlockError{BlockErrorSetNotPossible, BlockErrorSetNotPossible}) {
		t.Fatalf("answer %v", got)
	}
	s := e.r.Stats()
	if s.TimedOut != 1 || s.Callbacks.Abandoned != 1 || s.IdentityFailed != 1 {
		t.Fatalf("stats %+v", s)
	}
	if e.st.Identity().IP.Addr.String() == "192.168.0.77" {
		t.Fatal("the block after the deadline was carried out")
	}

	// C1: another requester is answered.
	if got := e.call(t, e.b, ServiceGet, 2, Block{ID: DeviceName}); len(got.Blocks) != 1 {
		t.Fatalf("Get %+v", got)
	}
	// C5: the slot stays taken by the abandoned Set method.
	if got := blockErrors(t, e.call(t, e.b, ServiceSet, 3, nameBlock("plant-b"))); !slices.Equal(got, []BlockError{BlockErrorResource}) {
		t.Fatalf("Set while the abandoned method runs %v", got)
	}

	open()
	waitUntil(t, "the abandoned Set method to return", func() bool { return e.r.Stats().Callbacks.Running == 0 })
	if got := blockErrors(t, e.call(t, e.b, ServiceSet, 4, ipBlock())); !slices.Equal(got, []BlockError{BlockErrorNone}) {
		t.Fatalf("Set after the abandoned method returned %v", got)
	}
	<-e.r.audits.Drained()
	var timedOut []BlockID
	for _, ev := range log.events() {
		if ev.Outcome == AuditTimedOut {
			if ev.Error != BlockErrorSetNotPossible {
				t.Fatalf("event %+v", ev)
			}
			timedOut = append(timedOut, ev.Block)
		}
		if ev.Outcome == AuditApplied && ev.Block == DeviceName {
			t.Fatalf("the late Set of the name reported as applied: %+v", ev)
		}
	}
	if !slices.Equal(timedOut, []BlockID{DeviceName, IPParameter}) {
		t.Fatalf("timed-out events for %v", timedOut)
	}
}

// TestSetDeadlineLateAllow: Policy.Authorize gets a context with the Set's
// deadline; a decision that ignores it and allows after the deadline
// refuses (C7), and the station is never called for the block.
func TestSetDeadlineLateAllow(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	open := func() { once.Do(func() { close(release) }) }
	t.Cleanup(open)
	deadline := make(chan bool, 1)
	decided := make(chan struct{})
	e := newTxEnv(t, ResponderOptions{NoResponseDelay: true, Policy: Policy{SetTimeout: 100 * time.Millisecond,
		Authorize: func(ctx context.Context, _ SetRequest) error {
			_, ok := ctx.Deadline()
			deadline <- ok
			<-release
			defer close(decided)
			return nil
		}}})
	resp := e.call(t, e.a, ServiceSet, 1, nameBlock("plant-a"))
	if got := blockErrors(t, resp); !slices.Equal(got, []BlockError{BlockErrorSetNotPossible}) {
		t.Fatalf("answer %v", got)
	}
	if !<-deadline {
		t.Fatal("Authorize's context has no deadline")
	}
	open()
	<-decided
	waitUntil(t, "the abandoned decision to be accounted", func() bool { return e.r.Stats().Callbacks.Running == 0 })
	if got := e.st.Identity().NameOfStation; got == "plant-a" {
		t.Fatal("a late allow applied the Set")
	}
	if s := e.r.Stats(); s.TimedOut != 1 || s.Callbacks.AbandonedTotal != 1 {
		t.Fatalf("stats %+v", s)
	}
}

// TestSetTimeoutConfig: a negative SetTimeout is invalid; zero means
// DefaultSetTimeout.
func TestSetTimeoutConfig(t *testing.T) {
	if _, err := (Policy{SetTimeout: -time.Second}).normalize(); !errors.Is(err, profinet.ErrInvalidConfig) {
		t.Fatalf("negative: %v", err)
	}
	p, err := Policy{}.normalize()
	if err != nil || p.SetTimeout != DefaultSetTimeout {
		t.Fatalf("zero: %v %v", p.SetTimeout, err)
	}
	if AuditTimedOut.String() != "timed-out" {
		t.Fatal(AuditTimedOut.String())
	}
}

// guardFailStation is a fakeStation whose RejectSets panics.
type guardFailStation struct{ *fakeStation }

func (guardFailStation) RejectSets() bool { panic("RejectSets fails") }

// TestRejectSetsFails: a SetGuard whose RejectSets panics rejects the
// Set; the responder goes on.
func TestRejectSetsFails(t *testing.T) {
	e := newTxEnv(t, ResponderOptions{NoResponseDelay: true})
	e.r.station = guardFailStation{e.st}
	if got := blockErrors(t, e.call(t, e.a, ServiceSet, 1, nameBlock("plant-a"))); !slices.Equal(got, []BlockError{BlockErrorSetNotPossible}) {
		t.Fatalf("answer %v", got)
	}
	if got := e.call(t, e.b, ServiceGet, 2, Block{ID: DeviceName}); len(got.Blocks) != 1 {
		t.Fatalf("Get %+v", got)
	}
}

// TestUnsupportedAuditLimited: a source that sends requests of an
// unsupported service is answered each time, but audited (and logged)
// within unsupportedAuditLimit; the audits beyond it are counted.
func TestUnsupportedAuditLimited(t *testing.T) {
	var log auditLog
	e := newTxEnv(t, ResponderOptions{NoResponseDelay: true, Policy: Policy{Audit: log.add}})
	const n = 20
	for i := range n {
		e.call(t, e.a, ServiceID(9), uint32(i+1))
	}
	<-e.r.audits.Drained()
	audited := 0
	for _, ev := range log.events() {
		if ev.Outcome == AuditUnsupported {
			audited++
		}
	}
	s := e.r.Stats()
	if audited < unsupportedAuditLimit.Burst || audited >= n || uint64(audited)+s.AuditsSuppressed != n {
		t.Fatalf("%d audited, %d suppressed of %d", audited, s.AuditsSuppressed, n)
	}
}

// TestUnsupportedRateLimited: the policy's Set rate limit applies to
// unicast requests of an unsupported service too.
func TestUnsupportedRateLimited(t *testing.T) {
	e := newTxEnv(t, ResponderOptions{NoResponseDelay: true, Policy: Policy{SetLimit: RateLimit{Rate: 0.001, Burst: 1}}})
	e.call(t, e.a, ServiceID(9), 1)
	e.a.send(t, devMAC, &Frame{FrameID: FrameIDGetSet, Service: ServiceID(9), Type: TypeRequest, Xid: 2})
	if _, f, ok := e.a.recv(t, 200*time.Millisecond); ok {
		t.Fatalf("answered beyond the rate limit: %+v", f)
	}
	if s := e.r.Stats(); s.RateLimited != 1 {
		t.Fatalf("rate-limited %d", s.RateLimited)
	}
}

// ctxStation is a SetContextStation: ForSet records its context and
// panics when fail is set.
type ctxStation struct {
	*fakeStation
	fail bool
	got  chan context.Context
}

func (s ctxStation) ForSet(ctx context.Context) Station {
	if s.fail {
		panic("ForSet fails")
	}
	s.got <- ctx
	return s.fakeStation
}

// TestSetContextStation: the responder carries a Set out with the
// Station ForSet returns for the request's context, which has the Set's
// deadline; a ForSet that panics refuses every block.
func TestSetContextStation(t *testing.T) {
	e := newTxEnv(t, ResponderOptions{NoResponseDelay: true})
	st := ctxStation{fakeStation: e.st, got: make(chan context.Context, 1)}
	e.r.station = st
	if got := blockErrors(t, e.call(t, e.a, ServiceSet, 1, nameBlock("plant-a"))); !slices.Equal(got, []BlockError{BlockErrorNone}) {
		t.Fatalf("answer %v", got)
	}
	ctx := <-st.got
	if dl, ok := ctx.Deadline(); !ok || time.Until(dl) > DefaultSetTimeout {
		t.Fatalf("ForSet's context: deadline %v %v", dl, ok)
	}
	if e.st.Identity().NameOfStation != "plant-a" {
		t.Fatal("not applied through ForSet's station")
	}
	st.fail = true
	e.r.station = st
	if got := blockErrors(t, e.call(t, e.a, ServiceSet, 2, nameBlock("plant-b"), ipBlock())); !slices.Equal(got, []BlockError{BlockErrorSetNotPossible, BlockErrorSetNotPossible}) {
		t.Fatalf("answer with a failing ForSet %v", got)
	}
	if e.st.Identity().NameOfStation != "plant-a" {
		t.Fatal("applied although ForSet failed")
	}
}

// guardBlockingStation is a fakeStation whose ForSet or RejectSets (as
// which says) blocks, ignoring every cancellation, until release is
// closed.
type guardBlockingStation struct {
	*fakeStation
	which            string
	entered, release chan struct{}
	once             sync.Once
}

func (s *guardBlockingStation) block(m string) {
	if m != s.which {
		return
	}
	first := false
	s.once.Do(func() { first = true; close(s.entered) })
	if first {
		<-s.release
	}
}

func (s *guardBlockingStation) ForSet(context.Context) Station {
	s.block("ForSet")
	return s
}

func (s *guardBlockingStation) RejectSets() bool {
	s.block("RejectSets")
	return false
}

// TestBlockedForSetAndRejectSets (C1, C5, C6, C7): a ForSet or RejectSets
// that blocks past the Set's deadline is abandoned like a Set method: the
// Set is answered BlockErrorSetNotPossible at the deadline and nothing of
// it is carried out, also once the call returns; another requester's Get
// is answered meanwhile; the slot stays taken, so further Sets are
// refused with BlockErrorResource and start no other call; once it
// returned, the next Set is carried out.
func TestBlockedForSetAndRejectSets(t *testing.T) {
	for _, which := range []string{"ForSet", "RejectSets"} {
		t.Run(which, func(t *testing.T) {
			e := newTxEnv(t, ResponderOptions{NoResponseDelay: true, Policy: Policy{SetTimeout: 100 * time.Millisecond}})
			st := &guardBlockingStation{fakeStation: e.st, which: which, entered: make(chan struct{}), release: make(chan struct{})}
			e.r.station = st
			var once sync.Once
			open := func() { once.Do(func() { close(st.release) }) }
			t.Cleanup(open)
			start := time.Now()
			if got := blockErrors(t, e.call(t, e.a, ServiceSet, 1, nameBlock("plant-a"))); !slices.Equal(got, []BlockError{BlockErrorSetNotPossible}) {
				t.Fatalf("answer %v", got)
			}
			if took := time.Since(start); took > time.Second {
				t.Fatalf("answered after %v", took)
			}
			if got := e.call(t, e.b, ServiceGet, 2, Block{ID: DeviceName}); len(got.Blocks) != 1 {
				t.Fatalf("Get %+v", got)
			}
			for i := range 3 {
				if got := blockErrors(t, e.call(t, e.b, ServiceSet, uint32(3+i), nameBlock("plant-b"))); !slices.Equal(got, []BlockError{BlockErrorResource}) {
					t.Fatalf("Set while the abandoned %s runs %v", which, got)
				}
			}
			if s := e.r.Stats().Callbacks; s.Running != 1 || s.Abandoned != 1 {
				t.Fatalf("callbacks %+v", s)
			}
			open()
			waitUntil(t, "the abandoned call to return", func() bool { return e.r.Stats().Callbacks.Running == 0 })
			if n := e.st.Identity().NameOfStation; n == "plant-a" || n == "plant-b" {
				t.Fatalf("name %q applied", n)
			}
			if got := blockErrors(t, e.call(t, e.b, ServiceSet, 9, nameBlock("plant-c"))); !slices.Equal(got, []BlockError{BlockErrorNone}) {
				t.Fatalf("Set after the abandoned %s returned %v", which, got)
			}
		})
	}
}
