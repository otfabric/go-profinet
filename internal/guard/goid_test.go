// SPDX-License-Identifier: MIT

package guard

import (
	"errors"
	"sync"
	"testing"
	"time"
)

// TestGoid: goroutines have distinct, stable IDs.
func TestGoid(t *testing.T) {
	a, b := goid(), goid()
	if a == 0 || a != b {
		t.Fatalf("goid %d then %d", a, b)
	}
	other := make(chan uint64)
	go func() { other <- goid() }()
	if o := <-other; o == 0 || o == a {
		t.Fatalf("goid of another goroutine %d, this one %d", o, a)
	}
}

// TestUntil: Until reports a closed channel at once and gives up at end.
func TestUntil(t *testing.T) {
	ch := make(chan struct{})
	start := time.Now()
	if Until(ch, start.Add(20*time.Millisecond)) {
		t.Fatal("Until reported an open channel")
	}
	if took := time.Since(start); took < 20*time.Millisecond {
		t.Fatalf("Until gave up after %s", took)
	}
	if Until(ch, time.Now().Add(-time.Second)) {
		t.Fatal("Until past end reported an open channel")
	}
	close(ch)
	if !Until(ch, time.Now().Add(-time.Second)) {
		t.Fatal("Until missed a closed channel")
	}
	var wg sync.WaitGroup
	gate := make(chan struct{})
	wg.Go(func() { <-gate })
	w := Waited(&wg)
	if Until(w, time.Now().Add(10*time.Millisecond)) {
		t.Fatal("Waited closed with a goroutine running")
	}
	close(gate)
	if !Until(w, time.Now().Add(failSafe)) {
		t.Fatal("Waited did not close")
	}
}

// failSafe bounds the waits of these tests.
const failSafe = 10 * time.Second

// TestExecExcuse (C4): a callback that calls the Close of its component
// excuses itself: Quiet no longer waits for it, while its caller still
// does; Excuse from a goroutine that runs no callback of the Exec does
// nothing. A callback excused and then abandoned at Stop is counted once.
func TestExecExcuse(t *testing.T) {
	x := NewExec()
	if x.Excuse() {
		t.Fatal("excused outside a callback")
	}
	excused, gate := make(chan bool, 1), make(chan struct{})
	res := make(chan error, 1)
	go func() {
		res <- x.Call(nil, func() {
			excused <- x.Excuse()
			<-gate
		})
	}()
	if !<-excused {
		t.Fatal("a callback could not excuse itself")
	}
	if !Until(x.Quiet(), time.Now().Add(failSafe)) {
		t.Fatal("Quiet waits for an excused callback")
	}
	if s := x.Stats(); s.Running != 1 || s.Abandoned != 0 {
		t.Fatalf("stats %+v", s)
	}
	// Another Exec does not know the callback.
	other := NewExec()
	ok := make(chan bool, 1)
	held := make(chan struct{})
	go func() {
		_ = x.Call(nil, func() {
			ok <- other.Excuse()
			<-held
		})
	}()
	if <-ok {
		t.Fatal("excused by another Exec")
	}
	select {
	case <-x.Quiet():
		t.Fatal("quiet while a callback that did not excuse itself runs")
	default:
	}
	x.Stop()
	if err := <-res; !errors.Is(err, ErrAbandoned) {
		t.Fatalf("Call = %v, want abandoned at Stop", err)
	}
	// The other caller stops waiting too.
	for deadline := time.Now().Add(failSafe); x.Stats().Abandoned != 2; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("stats after Stop %+v", x.Stats())
		}
	}
	if s := x.Stats(); s.Running != 2 || s.AbandonedTotal != 2 {
		t.Fatalf("stats after Stop %+v", s)
	}
	close(gate)
	close(held)
	for deadline := time.Now().Add(failSafe); x.Stats().Running != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("stats %+v", x.Stats())
		}
	}
	if s := x.Stats(); s.Abandoned != 0 || s.AbandonedTotal != 2 {
		t.Fatalf("stats after the callbacks returned %+v", s)
	}
}

// TestQueueCloseFromItsCallback (C4): Close called from a callback the
// queue delivers returns at once; the observations queued behind it are
// dropped and counted, and none is delivered after Close.
func TestQueueCloseFromItsCallback(t *testing.T) {
	q := NewFuncQueue(0, nil)
	if q.Delivering() {
		t.Fatal("delivering outside the queue")
	}
	var nilQ *Queue[func()]
	if nilQ.Delivering() {
		t.Fatal("a nil queue delivers")
	}
	closed, later := make(chan time.Duration, 1), make(chan struct{}, 1)
	gate := make(chan struct{})
	q.Post(func() {
		<-gate
		if !q.Delivering() {
			t.Error("not delivering in its callback")
		}
		start := time.Now()
		q.Close(failSafe)
		closed <- time.Since(start)
	})
	q.Post(func() { later <- struct{}{} })
	close(gate)
	if took := <-closed; took > time.Second {
		t.Fatalf("Close from the callback took %s", took)
	}
	if !Until(q.Drained(), time.Now().Add(failSafe)) {
		t.Fatal("not drained")
	}
	select {
	case <-later:
		t.Fatal("an observation was delivered after Close")
	default:
	}
	if s := q.Stats(); s.Delivered != 1 || s.Dropped != 1 || s.Abandoned != 0 {
		t.Fatalf("stats %+v", s)
	}
}
