// SPDX-License-Identifier: MIT

package lldp

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-profinet/internal/leakcheck"
	"github.com/otfabric/go-profinet/vnet"
)

// TestCloseConcurrent: Close of an agent from several goroutines at once
// (contract row L2): its periodic transmission has ended when any of
// them returns.
func TestCloseConcurrent(t *testing.T) {
	n := vnet.New(1)
	defer func() { _ = n.Close() }()
	a := newAgent(t, newNode(t, n, 1), AgentOptions{Interval: time.Millisecond, Local: func() LocalInfo {
		return LocalInfo{StationName: "a", PortName: "port-001"}
	}})
	waitFor(t, "a frame", func() bool { return a.Sent() > 0 })
	var sent [8]uint64
	leakcheck.Together(8, func(i int) {
		a.Close()
		sent[i] = a.Sent()
	})
	select {
	case <-a.sub.Done():
	default:
		t.Fatal("the agent's subscription is open after Close")
	}
	final := a.Sent()
	for i, s := range sent {
		if s != final {
			t.Errorf("caller %d returned from Close at %d frames, %d were sent in the end", i, s, final)
		}
	}
}

// TestOnChangeMayUseTheAgent: OnChange runs without the agent's lock and
// may call its other methods (contract row L9).
func TestOnChangeMayUseTheAgent(t *testing.T) {
	n := vnet.New(1)
	defer func() { _ = n.Close() }()
	peer := newNode(t, n, 2)
	var a *Agent
	var seen atomic.Int64
	ready := make(chan struct{})
	a = newAgent(t, newNode(t, n, 1), AgentOptions{Interval: -1, OnChange: func() {
		<-ready
		ns := a.Neighbors()
		if _, ok := a.Latest(); ok != (len(ns) > 0) {
			t.Error("Latest and Neighbors disagree inside OnChange")
		}
		_ = a.Sent() + a.Malformed()
		seen.Store(int64(len(ns)))
	}})
	close(ready)
	peer.sendLLDP(t, Frame{ChassisSubtype: 7, ChassisID: []byte("peer"), PortSubtype: 7, PortID: []byte("port-001"), TTL: 20})
	waitFor(t, "the callback to see the neighbor", func() bool { return seen.Load() == 1 })
}

// TestCloseFromOnChange (C4): Close called from OnChange does not wait
// for the call it is made from: it returns well within its second, the
// call is not counted as abandoned, and no OnChange follows.
func TestCloseFromOnChange(t *testing.T) {
	n := vnet.New(1)
	defer func() { _ = n.Close() }()
	peer := newNode(t, n, 2)
	var a *Agent
	ready := make(chan struct{})
	took := make(chan time.Duration, 1)
	var calls atomic.Int32
	a = newAgent(t, newNode(t, n, 1), AgentOptions{Interval: -1, OnChange: func() {
		<-ready
		if calls.Add(1) > 1 {
			return
		}
		start := time.Now()
		a.Close()
		took <- time.Since(start)
	}})
	close(ready)
	peer.sendLLDP(t, Frame{ChassisSubtype: 7, ChassisID: []byte("peer"), PortSubtype: 7, PortID: []byte("port-001"), TTL: 20})
	select {
	case d := <-took:
		if d > 500*time.Millisecond {
			t.Fatalf("Close from OnChange took %s", d)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close from OnChange did not return")
	}
	peer.sendLLDP(t, Frame{ChassisSubtype: 7, ChassisID: []byte("other"), PortSubtype: 7, PortID: []byte("port-002"), TTL: 20})
	time.Sleep(50 * time.Millisecond)
	if s := a.Notifications(); s.Abandoned != 0 || calls.Load() != 1 {
		t.Fatalf("notifications %+v after %d calls", s, calls.Load())
	}
}
