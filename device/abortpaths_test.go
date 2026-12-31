// SPDX-License-Identifier: MIT

package device

import (
	"context"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-profinet/internal/leakcheck"
	"github.com/otfabric/go-profinet/pnio"
)

// incarnations counts, per AR incarnation, the teardowns, the FrameIDs
// given back and the Closed reports.
type incarnations struct {
	*recHandler
	mu        sync.Mutex
	teardowns map[*ar]int
	frameIDs  map[*ar]map[uint16]int
	closedIDs map[uint64]int
}

func newIncarnations() *incarnations {
	return &incarnations{recHandler: newRecHandler(), teardowns: map[*ar]int{}, frameIDs: map[*ar]map[uint16]int{}, closedIDs: map[uint64]int{}}
}

func (h *incarnations) StateChanged(ar ARInfo, from, to ARState) {
	h.recHandler.StateChanged(ar, from, to)
	if to == ARStateClosed {
		h.mu.Lock()
		h.closedIDs[ar.ID]++
		h.mu.Unlock()
	}
}

// instrument counts the teardowns and FrameID releases of d; each
// teardown takes hold longer, so that the requests that come meanwhile
// find it in progress.
func (h *incarnations) instrument(d *Device, hold time.Duration) {
	d.teardownHook = func(a *ar) {
		h.mu.Lock()
		h.teardowns[a]++
		h.mu.Unlock()
		time.Sleep(hold)
	}
	d.frameIDHook = func(a *ar, id uint16) {
		h.mu.Lock()
		if h.frameIDs[a] == nil {
			h.frameIDs[a] = map[uint16]int{}
		}
		h.frameIDs[a][id]++
		h.mu.Unlock()
	}
}

// TestConcurrentAbortPathsOneTeardown (PN-1): the real paths that end an
// AR, at once: the data hold watchdog expires on the scheduler, the
// controller's ERR PDU reaches the alarm endpoint (OnErr), the
// controller reruns its Connect with the same ARUUID, the application
// calls AbortAR and Close. The AR is torn down exactly once, reports
// Closed exactly once and gives its FrameID back exactly once, however
// many of them come while its teardown is in progress; every incarnation
// a rerun built is torn down at most once.
func TestConcurrentAbortPathsOneTeardown(t *testing.T) {
	for i := range 8 {
		t.Run("", func(t *testing.T) {
			n := newNet(t)
			h := newIncarnations()
			met := &countMetrics{}
			d, _ := n.device(h, func(c *Config) { c.Metrics = met })
			// The first request's teardown is in progress for 20 ms: the
			// others join it.
			h.instrument(d, 20*time.Millisecond)
			p := n.peer(d, "192.168.0.2", true)
			req := p.ioCAR()
			// Outputs every 8 ms. With the shortest data hold time, 24 ms,
			// a pause of the test's process expired the AR before its
			// outputs flowed.
			const hold = 512 * time.Millisecond
			req.IOCRs[1].ReductionRatio, req.IOCRs[1].DataHoldFactor = 8, uint16(hold/(8*time.Millisecond))
			resp := p.establish(req)
			_, lo := p.openAlarms(req, resp, nil)
			prov, a := outputs(d, p, req.AR.ARUUID)
			frameID := a.consumer.FrameID()
			ctx, cancel := context.WithTimeout(context.Background(), failSafe)
			defer cancel()
			stop := make(chan struct{})
			sent := make(chan struct{})
			go func() {
				defer close(sent)
				tk := time.NewTicker(2 * time.Millisecond)
				defer tk.Stop()
				for {
					select {
					case <-stop:
						return
					case <-tk.C:
						prov.Tick(ctx)
					}
				}
			}()
			eventually(t, failSafe, "Data", func() bool { return a.currentState() == ARStateData })
			// The outputs stop; the other paths start as the watchdog is
			// about to expire, a little earlier or later in each run.
			close(stop)
			<-sent
			time.Sleep(hold + time.Duration(rand.IntN(25)-14)*time.Millisecond)
			closed := make(chan struct{})
			rerun := make(chan error, 1)
			leakcheck.Together(4, func(j int) {
				switch j {
				case 0:
					_ = lo.SendErr(ctx, pnio.AbortStatus(pnio.AbortUser))
				case 1:
					cctx, ccancel := context.WithTimeout(ctx, time.Second)
					_, err := p.rc.Connect(cctx, req)
					ccancel()
					rerun <- err
				case 2:
					_ = d.AbortAR(req.AR.ARUUID)
				case 3:
					// Close comes with the others or just after them, so
					// that the rerun reaches the device in some runs.
					time.Sleep(time.Duration(rand.IntN(3)) * time.Millisecond)
					_ = d.Close()
					close(closed)
				}
			})
			within(t, closed, "Close")
			within(t, a.finished, "the teardown")
			t.Logf("run %d: rerun %v, %d incarnations torn down", i, <-rerun, len(h.teardowns))
			h.mu.Lock()
			defer h.mu.Unlock()
			if got := h.teardowns[a]; got != 1 {
				t.Fatalf("run %d: %d teardowns of the AR", i, got)
			}
			if got := h.frameIDs[a][frameID]; got != 1 {
				t.Fatalf("run %d: FrameID 0x%04X given back %d times", i, frameID, got)
			}
			if got := h.closedIDs[a.seq]; got != 1 {
				t.Fatalf("run %d: %d Closed reports of the AR", i, got)
			}
			for o, got := range h.teardowns {
				if got != 1 {
					t.Fatalf("run %d: incarnation %d torn down %d times", i, o.seq, got)
				}
				for id, got := range h.frameIDs[o] {
					if got != 1 {
						t.Fatalf("run %d: incarnation %d gave FrameID 0x%04X back %d times", i, o.seq, id, got)
					}
				}
			}
			for id, got := range h.closedIDs {
				if got != 1 {
					t.Fatalf("run %d: incarnation %d reported Closed %d times", i, id, got)
				}
			}
			if got := int(met.aborts.Load()); got > len(h.teardowns) {
				t.Fatalf("run %d: %d aborts reported for %d teardowns", i, got, len(h.teardowns))
			}
			if len(d.ARs()) != 0 {
				t.Fatalf("run %d: ARs left after Close: %+v", i, d.ARs())
			}
		})
	}
}

// TestCloseWithAHeldTeardown (C11 for the teardown): Close while an AR's
// teardown is held returns within its bound, CloseTimeout plus the
// library's second, and does not wait for the teardown further; once let
// go, the teardown still completes: the AR's FrameID is given back and
// its entry removed.
func TestCloseWithAHeldTeardown(t *testing.T) {
	const closeTimeout = 100 * time.Millisecond
	n := newNet(t)
	h := newIncarnations()
	d, _ := n.device(h, func(c *Config) { c.CloseTimeout = closeTimeout })
	h.instrument(d, 0)
	gate, entered := make(chan struct{}), make(chan struct{})
	var once sync.Once
	d.teardownHook = func(*ar) {
		once.Do(func() { close(entered) })
		<-gate
	}
	p := n.peer(d, "192.168.0.2", true)
	req := p.ioCAR()
	p.establish(req)
	d.mu.Lock()
	a := d.ars[req.AR.ARUUID]
	d.mu.Unlock()
	frameID := a.consumer.FrameID()
	if err := d.AbortAR(req.AR.ARUUID); err != nil {
		t.Fatal(err)
	}
	within(t, entered, "the teardown")
	start := time.Now()
	within(t, closeDevice(d), "Close")
	if took, bound := time.Since(start), closeTimeout+closeLibraryTimeout+500*time.Millisecond; took > bound {
		t.Fatalf("Close took %s with a held teardown, bound %s", took, bound)
	}
	select {
	case <-a.done:
		t.Fatal("the teardown ended while held")
	default:
	}
	close(gate)
	within(t, a.finished, "the teardown after Close")
	d.mu.Lock()
	holder, entry := d.frameIDs[frameID], d.ars[req.AR.ARUUID]
	d.mu.Unlock()
	if holder != nil || entry != nil {
		t.Fatalf("after the teardown: FrameID held by %p, entry %p", holder, entry)
	}
	eventually(t, failSafe, "the teardown goroutine", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return len(d.tearing) == 0
	})
}
