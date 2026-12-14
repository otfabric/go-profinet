// SPDX-License-Identifier: MIT

package device

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-profinet/rpc"
	"github.com/otfabric/go-profinet/rt"
)

// gateLogger blocks every entry that contains match until the test ends;
// entered is closed at the first. The others pass.
type gateLogger struct {
	match   string
	once    sync.Once
	entered chan struct{}
	gate    chan struct{}
}

func newGateLogger(t *testing.T, match string) *gateLogger {
	return &gateLogger{match: match, entered: make(chan struct{}), gate: make(chan struct{})}
}

// release lets the Logger go when the test ends, before the device's
// Close (cleanups run last registered first): call it after n.device.
func (l *gateLogger) release(t *testing.T) {
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(l.gate) }) })
}

func (l *gateLogger) log(format string, args ...any) {
	if !strings.Contains(fmt.Sprintf(format, args...), l.match) {
		return
	}
	l.once.Do(func() { close(l.entered) })
	<-l.gate
}

func (l *gateLogger) Debugf(format string, args ...any) { l.log(format, args...) }
func (l *gateLogger) Infof(format string, args ...any)  { l.log(format, args...) }
func (l *gateLogger) Warnf(format string, args ...any)  { l.log(format, args...) }
func (l *gateLogger) Errorf(format string, args ...any) { l.log(format, args...) }

// ticking sends the AR's output frames every 2 ms until the test ends or
// the returned stop is called.
func ticking(t *testing.T, prov *rt.Provider) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		tk := time.NewTicker(2 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tk.C:
				prov.Tick(ctx)
			}
		}
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
	t.Cleanup(stop)
	return stop
}

// exchanging fails t unless the AR a both receives and sends cyclic
// frames during the next 300 ms.
func exchanging(t *testing.T, a *ar, what string) {
	t.Helper()
	rx, tx := a.consumer.Stats().Received, a.provider.Stats().Sent
	time.Sleep(300 * time.Millisecond)
	if drx, dtx := a.consumer.Stats().Received-rx, a.provider.Stats().Sent-tx; drx < 10 || dtx < 1 {
		t.Fatalf("%s: %d frames received, %d sent in 300 ms", what, drx, dtx)
	}
}

// TestLoggerBlockedAtExpiryOtherARRuns (C1, PN-2): two controllers each
// run an AR. The first AR's outputs stop and its data hold time
// expires; the Logger blocks on the entry of that abort. Meanwhile, and
// after, the second AR keeps exchanging cyclic data both ways, and the
// first is released: neither the scheduler, the dispatcher nor the
// teardown waits for the Logger.
func TestLoggerBlockedAtExpiryOtherARRuns(t *testing.T) {
	n := newNet(t)
	u1 := rpc.NewRandomUUID()
	// The Logger blocks on the first AR's abort.
	lg := newGateLogger(t, "AR "+u1.String()+" aborted")
	d, _ := n.device(newRecHandler(), func(c *Config) { c.Logger = lg })
	lg.release(t)
	p1 := n.peer(d, "192.168.0.2", true)
	p2 := n.peer(d, "192.168.0.3", true)
	r1, r2 := p1.ioCAR(), p2.ioCAR()
	r1.AR.ARUUID = u1
	r2.AR.StationName = "plc-b"
	// Outputs every 8 ms. The first AR's data hold time is 24 ms, so that
	// it expires as soon as its outputs stop. The second's is 1 s: a
	// scheduling pause of the test's sender (31-61 ms seen on a loaded
	// macOS host) must not expire the AR that has to keep running; a
	// dispatcher held by the Logger still fails exchanging, which wants
	// 10 frames in 300 ms.
	r1.IOCRs[1].ReductionRatio, r1.IOCRs[1].DataHoldFactor = 8, 3
	r2.IOCRs[1].ReductionRatio, r2.IOCRs[1].DataHoldFactor = 8, 125
	p1.establish(r1)
	prov1, a1 := outputs(d, p1, r1.AR.ARUUID)
	stop1 := ticking(t, prov1)
	p2.establish(r2)
	prov2, a2 := outputs(d, p2, r2.AR.ARUUID)
	ticking(t, prov2)
	eventually(t, failSafe, "both ARs in Data", func() bool {
		return a1.currentState() == ARStateData && a2.currentState() == ARStateData
	})
	stop1()
	within(t, lg.entered, "the Logger at the data hold expiry")
	within(t, a1.done, "the release of the expired AR")
	exchanging(t, a2, "the other AR while the Logger blocks")
	if a2.currentState() != ARStateData {
		t.Fatalf("the other AR is %s", a2.currentState())
	}
}

// TestSRWithABlockedLogger (C1, PN-2, system redundancy): the primary of
// an AR set steps back and none steps up; the redundancy data hold time
// expires (srExpire) and the Logger blocks on its entry. The dispatcher,
// which follows the redundancy requests (srOutput), and the scheduler go
// on: an AR of another controller keeps exchanging cyclic data, and the
// set's ARs are released.
func TestSRWithABlockedLogger(t *testing.T) {
	const hold = 60 // ms
	n := newNet(t)
	lg := newGateLogger(t, "no primary AR")
	d, _ := n.device(newRecHandler(), func(c *Config) {
		c.SystemRedundancy = &SRConfig{}
		c.Logger = lg
		c.Model.Capabilities.MaxARs = 3
	})
	lg.release(t)
	p1 := n.peer(d, "192.168.0.2", true)
	p2 := n.peer(d, "192.168.0.3", true)
	p3 := n.peer(d, "192.168.0.4", true)
	s1, s2 := p1.srConnect(1, hold), p2.srConnect(2, hold)
	s2.AR.StationName = "plc-b"
	p1.establish(s1)
	p2.establish(s2)
	r3 := p3.ioCAR()
	r3.AR.StationName = "plc-c"
	// Data hold time 1 s: this AR has to keep running (see
	// TestLoggerBlockedAtExpiryOtherARRuns).
	r3.IOCRs[1].ReductionRatio, r3.IOCRs[1].DataHoldFactor = 8, 125
	p3.establish(r3)
	prov3, a3 := outputs(d, p3, r3.AR.ARUUID)
	ticking(t, prov3)
	sp1, a1 := outputs(d, p1, s1.AR.ARUUID)
	_, a2 := outputs(d, p2, s2.AR.ARUUID)
	ctx, cancel := context.WithTimeout(context.Background(), failSafe)
	defer cancel()
	// AR 1 becomes the primary through its frames.
	sp1.SetDataStatus(rt.DefaultDataStatus)
	eventually(t, failSafe, "AR 1 primary", func() bool {
		sp1.Tick(ctx)
		s := a1.sr.set
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.prim == a1
	})
	// It steps back; nobody steps up.
	sp1.SetDataStatus(rt.DefaultDataStatus &^ rt.StatePrimary)
	sp1.Tick(ctx)
	within(t, lg.entered, "the Logger at the redundancy data hold expiry")
	for _, a := range []*ar{a1, a2} {
		within(t, a.done, "the release of the set's AR "+a.uuid.String())
	}
	exchanging(t, a3, "the other controller's AR while the Logger blocks")
}
