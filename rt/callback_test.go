// SPDX-License-Identifier: MIT

package rt

import (
	"bytes"
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-profinet/ethernet"
)

// bound is how long a call that must not wait for application code may
// take before a test fails.
const bound = 2 * time.Second

// returnsWithin runs fn on a goroutine of its own and fails the test when
// it has not returned within bound. A call that does not return is left
// running: the test then fails anyway.
func returnsWithin(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(bound):
		t.Fatalf("%s did not return within %v while an application function blocks", what, bound)
	}
}

// blocked runs call on a goroutine of its own; call's function is fn,
// which signals entered and waits for release. It returns once fn runs,
// and a function that releases it and waits for call to return.
func blocked(t *testing.T, call func(fn func())) (release func()) {
	t.Helper()
	entered, gate, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(returned)
		call(func() { close(entered); <-gate })
	}()
	select {
	case <-entered:
	case <-time.After(bound):
		t.Fatal("the application function was not called")
	}
	var once sync.Once
	release = func() {
		once.Do(func() { close(gate); <-returned })
	}
	t.Cleanup(release)
	return release
}

func nopSend(context.Context, []byte) error { return nil }

// TestBlockingUpdateDoesNotStopTheScheduler (C1): while the function of a
// Provider.Update blocks, the shared scheduler goes on sending the frames
// of that provider and of another one, Tick, SetData, SetDataStatus and
// Stats return, and the frames carry the C_SDU as it was until the
// function returns.
func TestBlockingUpdateDoesNotStopTheScheduler(t *testing.T) {
	var c1 capture
	p1 := NewProvider(ProviderConfig{FrameID: 0xC001, DataLength: MinDataLength, Dst: macB, Src: macA, CounterStep: 1, Send: c1.send})
	p2 := NewProvider(ProviderConfig{FrameID: 0xC002, DataLength: MinDataLength, Dst: macB, Src: macA, CounterStep: 1, Send: nopSend})
	t.Cleanup(p1.Close)
	t.Cleanup(p2.Close)
	p1.SetData(hx("01010101"))
	s := NewScheduler()
	t.Cleanup(s.Close)
	ctx := context.Background()
	s.Add(time.Millisecond, func(time.Time) { p1.Tick(ctx) })
	s.Add(time.Millisecond, func(time.Time) { p2.Tick(ctx) })

	release := blocked(t, func(fn func()) {
		p1.Update(func(d []byte) { copy(d, hx("02020202")); fn() })
	})
	sent1, sent2 := p1.Stats().Sent, p2.Stats().Sent
	eventually(t, "frames of both providers while Update blocks", func() bool {
		return p1.Stats().Sent > sent1+3 && p2.Stats().Sent > sent2+3
	})
	returnsWithin(t, "Tick", func() { p1.Tick(ctx) })
	returnsWithin(t, "SetData, SetDataStatus, DataStatus and Stats", func() {
		p1.SetData(hx("03030303"))
		p1.SetDataStatus(p1.DataStatus())
		_ = p1.Stats()
	})
	eventually(t, "a frame with the C_SDU of SetData", func() bool {
		_, f := c1.last(t)
		return bytes.Equal(f.Data[:4], hx("03030303"))
	})
	release()
	// What the function returned replaces the SetData made while it ran.
	eventually(t, "a frame with the C_SDU of the Update", func() bool {
		_, f := c1.last(t)
		return bytes.Equal(f.Data[:4], hx("02020202"))
	})
}

// TestBlockingReadDoesNotStopTheCyclicPath (C1): while the function of a
// Consumer.Read blocks, the dispatcher goes on taking the frames of that
// consumer and of another one, and the scheduler's Check, Handle, Stats
// and CopyData return.
func TestBlockingReadDoesNotStopTheCyclicPath(t *testing.T) {
	ep, c1, c2 := dispatchEnv(t)
	sendCyclic(t, ep, 0xC001, 1)
	waitUntil(t, "the first frame", func() bool { return c1.Stats().Received == 1 })
	release := blocked(t, func(fn func()) {
		c1.Read(func([]byte, DataStatus) { fn() })
	})
	sendCyclic(t, ep, 0xC001, 2)
	sendCyclic(t, ep, 0x8001, 1)
	// The counters are read without the consumer's lock, which a
	// regression would leave held.
	waitUntil(t, "the blocked reader's consumer's frame", func() bool { return c1.received.Load() == 2 })
	waitUntil(t, "the other consumer's frame", func() bool { return c2.received.Load() == 1 })
	returnsWithin(t, "Check, Handle, CopyData and Stats", func() {
		c1.Check(time.Now())
		c1.Handle(rxFrame(t, macA, 0xC001, make([]byte, MinDataLength), 3, DefaultDataStatus), time.Now())
		_, _, _ = c1.CopyData(make([]byte, 4))
		_ = c1.Stats()
	})
	if s := c1.Stats(); s.Received != 3 {
		t.Fatalf("stats %+v", s)
	}
	release()
}

// TestUpdateReentrancy (C2, C3): the function of an Update may call the
// provider's other methods, Tick included; what it returns becomes the
// C_SDU, replacing a SetData it made itself.
func TestUpdateReentrancy(t *testing.T) {
	var c capture
	p := NewProvider(ProviderConfig{FrameID: 0xC001, DataLength: MinDataLength, Dst: macB, Src: macA, CounterStep: 1, Send: c.send})
	t.Cleanup(p.Close)
	ctx := context.Background()
	returnsWithin(t, "Update calling the provider", func() {
		p.Update(func(d []byte) {
			p.SetData(hx("09090909"))
			p.SetDataStatus(p.DataStatus())
			p.SetDestination(macB)
			_ = p.Stats()
			p.Tick(ctx)
			copy(d, hx("01020304"))
		})
	})
	settle(t, p)
	if _, f := c.last(t); !bytes.Equal(f.Data[:4], hx("09090909")) {
		t.Fatalf("the Tick inside Update sent %x, want the SetData", f.Data[:4])
	}
	if !bytes.Equal(cdata(p), hx("01020304")) {
		t.Fatalf("C_SDU %x after Update", cdata(p))
	}
}

// TestReadReentrancy (C2, C3): the function of a Read may call the
// consumer's methods, Read and Handle included; the nested Read gets the
// C_SDU in a buffer of its own.
func TestReadReentrancy(t *testing.T) {
	c := NewConsumer(ConsumerConfig{FrameID: 0xC001, DataLength: 4, Src: macA, Watchdog: time.Second})
	t.Cleanup(c.Close)
	now := time.Now()
	c.Handle(rxFrame(t, macA, 0xC001, hx("01020304"), 1, DefaultDataStatus), now)
	returnsWithin(t, "Read calling the consumer", func() {
		ok := c.Read(func(outer []byte, _ DataStatus) {
			c.Read(func(inner []byte, _ DataStatus) {
				if !bytes.Equal(inner, hx("01020304")) || &inner[0] == &outer[0] {
					t.Errorf("nested Read got %x in the outer buffer %v", inner, &inner[0] == &outer[0])
				}
			})
			c.Handle(rxFrame(t, macA, 0xC001, hx("05060708"), 2, DefaultDataStatus), now)
			c.Check(now)
			c.SetSource(macA)
			_ = c.Stats()
			buf := make([]byte, 4)
			if n, _, ok := c.CopyData(buf); n != 4 || !ok || !bytes.Equal(buf, hx("05060708")) {
				t.Errorf("CopyData %d %v %x", n, ok, buf)
			}
			if !bytes.Equal(outer, hx("01020304")) {
				t.Errorf("the outer copy changed to %x", outer)
			}
		})
		if !ok {
			t.Error("Read: no frame")
		}
	})
}

// TestUpdateAndReadFailures (C10): a function of Update or Read that
// panics or ends its goroutine leaves no lock held: the provider's C_SDU
// is unchanged, the panic reaches the caller, and the next Update, Read,
// Tick, Handle and Check work.
func TestUpdateAndReadFailures(t *testing.T) {
	var cpt capture
	p := NewProvider(ProviderConfig{FrameID: 0xC001, DataLength: MinDataLength, Dst: macB, Src: macA, CounterStep: 1, Send: cpt.send})
	t.Cleanup(p.Close)
	c := NewConsumer(ConsumerConfig{FrameID: 0xC001, DataLength: 4, Src: macA, Watchdog: time.Second})
	t.Cleanup(c.Close)
	p.SetData(hx("01020304"))
	now := time.Now()
	c.Handle(rxFrame(t, macA, 0xC001, hx("01020304"), 1, DefaultDataStatus), now)

	for _, how := range []string{"panic", "Goexit"} {
		fail := func() {
			if how == "panic" {
				panic("application")
			}
			runtime.Goexit()
		}
		run := func(call func()) (recovered any) {
			done := make(chan any, 1)
			go func() {
				defer func() { done <- recover() }()
				call()
			}()
			return <-done
		}
		r := run(func() { p.Update(func(d []byte) { copy(d, hx("ffffffff")); fail() }) })
		if (how == "panic") != (r != nil) {
			t.Fatalf("%s in Update: recovered %v", how, r)
		}
		r = run(func() { c.Read(func(d []byte, _ DataStatus) { d[0] = 0xff; fail() }) })
		if (how == "panic") != (r != nil) {
			t.Fatalf("%s in Read: recovered %v", how, r)
		}
		returnsWithin(t, "the provider and consumer after a "+how, func() {
			if !bytes.Equal(cdata(p), hx("01020304")) {
				t.Errorf("%s: C_SDU %x", how, cdata(p))
			}
			tick(t, p, context.Background())
			c.Read(func(d []byte, _ DataStatus) {
				if !bytes.Equal(d, hx("01020304")) {
					t.Errorf("%s: Read %x", how, d)
				}
			})
			c.Check(now)
		})
		if !c.rmu.TryLock() {
			t.Fatalf("%s: Read's buffer still held", how)
		}
		c.rmu.Unlock()
	}
}

// TestConsumerCloseAbandons (C4, C11): Close from OnUpdate returns, and
// Close while an OnUpdate call blocks returns at once; the call is
// abandoned, no OnUpdate runs afterwards, and the delivery goroutine ends
// when the call returns (TestMain checks that none is left). Handle goes
// on counting after Close.
func TestConsumerCloseAbandons(t *testing.T) {
	c := NewConsumer(ConsumerConfig{FrameID: 0xC001, DataLength: 4, Src: macA})
	var calls atomic.Int32
	entered, gate := make(chan struct{}, 1), make(chan struct{})
	c.OnUpdate(func([]byte, DataStatus) {
		if calls.Add(1) == 1 {
			entered <- struct{}{}
			<-gate
		}
	})
	now := time.Now()
	c.Handle(rxFrame(t, macA, 0xC001, hx("01010101"), 1, DefaultDataStatus), now)
	<-entered
	c.Handle(rxFrame(t, macA, 0xC001, hx("02020202"), 2, DefaultDataStatus), now)
	returnsWithin(t, "Close", c.Close)
	close(gate)
	c.Handle(rxFrame(t, macA, 0xC001, hx("03030303"), 3, DefaultDataStatus), now)
	time.Sleep(20 * time.Millisecond)
	if n := calls.Load(); n != 1 {
		t.Fatalf("OnUpdate called %d times, want only the one before Close", n)
	}
	if s := c.Stats(); s.Received != 3 {
		t.Fatalf("stats %+v", s)
	}

	// Close from OnUpdate.
	c = NewConsumer(ConsumerConfig{FrameID: 0xC001, DataLength: 4, Src: macA})
	closed := make(chan struct{})
	c.OnUpdate(func([]byte, DataStatus) { c.Close(); close(closed) })
	c.Handle(rxFrame(t, macA, 0xC001, hx("01010101"), 1, DefaultDataStatus), now)
	select {
	case <-closed:
	case <-time.After(bound):
		t.Fatal("Close from OnUpdate did not return")
	}
	c.Close()

	// A Goexit after Close starts no new delivery goroutine.
	c = NewConsumer(ConsumerConfig{FrameID: 0xC001, DataLength: 4, Src: macA})
	exited := make(chan struct{})
	c.OnUpdate(func([]byte, DataStatus) { c.Close(); close(exited); runtime.Goexit() })
	c.Handle(rxFrame(t, macA, 0xC001, hx("01010101"), 1, DefaultDataStatus), now)
	<-exited
	waitUntil(t, "the failure counted", func() bool { return c.Stats().Failed == 1 })
}

// TestCyclicPathAllocs (C12): with an application OnUpdate set, Handle
// allocates nothing once the delivery goroutine runs; the scheduler's
// Check and the copy-in and copy-out methods allocate nothing, nor do
// Update and an uncontended Read.
func TestCyclicPathAllocs(t *testing.T) {
	c := NewConsumer(ConsumerConfig{FrameID: 0xC001, DataLength: MaxDataLength, Src: macA, Watchdog: time.Second})
	t.Cleanup(c.Close)
	var delivered atomic.Uint64
	c.OnUpdate(func([]byte, DataStatus) { delivered.Add(1) })
	data := make([]byte, MaxDataLength)
	frames := make([]*ethernet.Frame, 202)
	for i := range frames {
		frames[i] = rxFrame(t, macA, 0xC001, data, uint16(i+1), DefaultDataStatus)
	}
	now := time.Now()
	i := 0
	if n := testing.AllocsPerRun(100, func() {
		c.Handle(frames[i], now)
		i++
	}); n != 0 {
		t.Fatalf("Handle with OnUpdate allocates %.1f times", n)
	}
	waitUntil(t, "a delivery", func() bool { return delivered.Load() > 0 })
	// Frames that keep the delivery goroutine busy (overruns) as well.
	slow := make(chan struct{})
	c.OnUpdate(func([]byte, DataStatus) { <-slow })
	if n := testing.AllocsPerRun(100, func() {
		c.Handle(frames[i], now)
		i++
	}); n != 0 {
		t.Fatalf("Handle with a busy OnUpdate allocates %.1f times", n)
	}
	close(slow)
	if s := c.Stats(); s.Received != 202 || s.Overrun == 0 {
		t.Fatalf("stats %+v", s)
	}
	if n := testing.AllocsPerRun(100, func() { c.Check(now) }); n != 0 {
		t.Fatalf("Check allocates %.1f times", n)
	}
	buf := make([]byte, MaxDataLength)
	if n := testing.AllocsPerRun(100, func() {
		c.CopyData(buf)
		c.Read(func([]byte, DataStatus) {})
	}); n != 0 {
		t.Fatalf("CopyData and Read allocate %.1f times", n)
	}

	p := NewProvider(ProviderConfig{FrameID: 0xC000, DataLength: MaxDataLength, Dst: macB, Src: macA, CounterStep: 1, Send: nopSend})
	t.Cleanup(p.Close)
	if n := testing.AllocsPerRun(100, func() {
		p.SetData(buf)
		p.Update(func(d []byte) { d[0]++ })
	}); n != 0 {
		t.Fatalf("SetData and Update allocate %.1f times", n)
	}
}
