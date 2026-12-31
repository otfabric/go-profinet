// SPDX-License-Identifier: MIT

package device

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/otfabric/go-profinet/alarm"
	"github.com/otfabric/go-profinet/dcp"
	"github.com/otfabric/go-profinet/pnio"
	"github.com/otfabric/go-profinet/store"
)

// owned returns the number of submodules with an owner.
func owned(d *Device) int {
	d.imgMu.RLock()
	defer d.imgMu.RUnlock()
	return len(d.owner)
}

// goroutinesIn counts the goroutines with a frame that contains name.
func goroutinesIn(name string) int {
	buf := make([]byte, 16<<20)
	n := 0
	for g := range bytes.SplitSeq(buf[:runtime.Stack(buf, true)], []byte("\n\n")) {
		if bytes.Contains(g, []byte(name)) {
			n++
		}
	}
	return n
}

// wantAllFree checks that another controller gets every submodule.
func wantAllFree(t *testing.T, n *tnet, d *Device) {
	t.Helper()
	eventually(t, 5*time.Second, "every AR gone", func() bool { return len(d.ARs()) == 0 })
	if got := owned(d); got != 0 {
		t.Fatalf("%d submodules still owned without an AR", got)
	}
	p := n.peer(d, "192.168.0.77", true)
	resp, err := p.connect(p.ioCAR())
	if err != nil {
		t.Fatal(err)
	}
	if resp.ModuleDiff != nil {
		t.Fatalf("module diff for the next controller: %+v", resp.ModuleDiff)
	}
}

// TestReplacedARGivesSubmodulesBack: whatever replaces an IOCAR, its
// submodules are free once no AR is left.
func TestReplacedARGivesSubmodulesBack(t *testing.T) {
	t.Run("by an IOSAR", func(t *testing.T) {
		n := newNet(t)
		d, _ := n.device(newRecHandler())
		p := n.peer(d, "192.168.0.2", true)
		req := p.ioCAR()
		p.establish(req)
		sar := p.ioSAR()
		sar.AR.ARUUID, sar.Expected = req.AR.ARUUID, req.Expected
		if _, err := p.connect(sar); err != nil {
			t.Fatal(err)
		}
		if err := p.release(sar); err != nil {
			t.Fatal(err)
		}
		wantAllFree(t, n, d)
	})
	t.Run("by a refused IOCARSR", func(t *testing.T) {
		n := newNet(t)
		d, _ := n.device(newRecHandler(), func(c *Config) { c.SystemRedundancy = &SRConfig{} })
		p := n.peer(d, "192.168.0.2", true)
		p.establish(p.ioCAR())
		if _, err := p.connect(p.srConnect(1, 2)); err == nil {
			t.Fatal("a redundancy data hold factor of 2 was accepted")
		}
		wantAllFree(t, n, d)
	})
	t.Run("by an IOCARSR that ended first", func(t *testing.T) {
		n := newNet(t)
		d, _ := n.device(newRecHandler(), func(c *Config) { c.SystemRedundancy = &SRConfig{} })
		k := key{1, 1}
		set := &srSet{ars: map[uint8]*ar{}}
		ars := [2]*ar{}
		for i := range ars {
			ars[i] = &ar{typ: pnio.ARTypeIOCARSR, seq: uint64(i), match: map[key]bool{k: true}, sr: &srFields{set: set, number: uint8(i + 1)}}
			set.ars[uint8(i+1)] = ars[i]
			d.claimOwnership(ars[i])
		}
		d.releaseOwnership(ars[1])
		d.releaseOwnership(ars[0])
		if got := owned(d); got != 0 {
			t.Fatalf("%d submodules owned by an ended AR", got)
		}
	})
}

// TestSupervisorWatchEndsWithTheAR: the goroutine that watches an IOSAR
// for inactivity ends with the AR, however long its activity timeout is.
func TestSupervisorWatchEndsWithTheAR(t *testing.T) {
	n := newNet(t)
	d, _ := n.device(newRecHandler())
	p := n.peer(d, "192.168.0.2", true)
	for range 20 {
		req := p.ioSAR()
		req.AR.ActivityTimeoutFactor = 1000
		if _, err := p.connect(req); err != nil {
			t.Fatal(err)
		}
		if err := p.release(req); err != nil {
			t.Fatal(err)
		}
		// The Release is answered before the AR gives its place back.
		eventually(t, 5*time.Second, "the AR ended", func() bool {
			d.mu.Lock()
			defer d.mu.Unlock()
			return len(d.ars) == 0
		})
	}
	eventually(t, 5*time.Second, "every watch ended", func() bool { return goroutinesIn("(*Device).watchIdle") == 0 })
}

// TestConnectAcrossRenameOrReset: a Connect that was in progress when the
// name changed or the device was reset is refused.
func TestConnectAcrossRenameOrReset(t *testing.T) {
	for _, tc := range []struct {
		name string
		do   func(st station) dcp.BlockError
	}{
		{"rename", func(st station) dcp.BlockError { return st.SetName("other", false) }},
		{"reset", func(st station) dcp.BlockError { return st.ResetToFactory(dcp.ResetApplicationData) }},
	} {
		t.Run(tc.name+" while the AR is built", func(t *testing.T) {
			n := newNet(t)
			d, _ := n.device(newRecHandler())
			p := n.peer(d, "192.168.0.2", true)
			hookOnce(d, connectAbortable, func(*ar) {
				if e := tc.do(station{d}); e != dcp.BlockErrorNone {
					t.Errorf("%s: %v", tc.name, e)
				}
			})
			_, err := p.connect(p.ioCAR())
			wantStatus(t, err, pnio.Code1CMRPC, pnio.CMRPCStateConflict)
			wantAllFree(t, n, d)
		})
		t.Run(tc.name+" while the application decides", func(t *testing.T) {
			n := newNet(t)
			var d *Device
			first := true
			d, _ = n.device(newRecHandler(), func(c *Config) {
				c.Authorize = func(context.Context, Request) error {
					if first {
						first = false
						if e := tc.do(station{d}); e != dcp.BlockErrorNone {
							t.Errorf("%s: %v", tc.name, e)
						}
					}
					return nil
				}
			})
			p := n.peer(d, "192.168.0.2", true)
			_, err := p.connect(p.ioCAR())
			wantStatus(t, err, pnio.Code1CMRPC, pnio.CMRPCStateConflict)
			wantAllFree(t, n, d)
		})
	}
}

// TestRefusedResetKeepsTheStore: a reset whose IP suite the application
// refuses changes neither the device nor what it starts with.
func TestRefusedResetKeepsTheStore(t *testing.T) {
	n := newNet(t)
	mem := store.NewMemory()
	refuse := false
	d, _ := n.device(newRecHandler(), withStoreCfg(mem, "unit"), func(c *Config) {
		apply := c.ApplyIP
		c.ApplyIP = func(s dcp.IPSuite, permanent bool) error {
			if refuse {
				return errors.New("refused")
			}
			return apply(s, permanent)
		}
	})
	st := station{d}
	if e := st.SetName("kept", true); e != dcp.BlockErrorNone {
		t.Fatal(e)
	}
	if e := st.SetIP(suite("192.168.0.44"), true); e != dcp.BlockErrorNone {
		t.Fatal(e)
	}
	before, err := mem.Load(context.Background(), "unit")
	if err != nil {
		t.Fatal(err)
	}
	refuse = true
	if e := st.ResetToFactory(dcp.ResetCommunication); e == dcp.BlockErrorNone {
		t.Fatal("the reset succeeded")
	}
	after, err := mem.Load(context.Background(), "unit")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("stored state changed by a refused reset:\n%s\n%s", before, after)
	}
	if id := st.Identity(); id.NameOfStation != "kept" || id.IP != suite("192.168.0.44") {
		t.Fatalf("identity %+v", id)
	}
}

// TestPlugEndsWithTheAR: an AR that is waited for after a submodule was
// handed to it ends that wait when it is released, however long its
// activity timeout is.
func TestPlugEndsWithTheAR(t *testing.T) {
	n := newNet(t)
	d, _ := n.device(nil)
	pa := n.peer(d, "192.168.0.2", true)
	reqA := pa.ioCAR()
	pa.establish(reqA)
	pb := n.peer(d, "192.168.0.3", true)
	reqB := pb.ioCAR()
	reqB.AR.ActivityTimeoutFactor = 1000 // 100 s
	respB, err := pb.connect(reqB)
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{}, 16)
	pb.openAlarms(reqB, respB, func(_ bool, nt pnio.AlarmNotification, ep *alarm.Endpoint) {
		ack := pnio.AckFor(&nt, pnio.Status{})
		go func() {
			_ = ep.Send(context.Background(), ack.Append(nil))
			if nt.Type == pnio.AlarmReleased {
				released <- struct{}{}
			}
		}()
	})
	if err := pb.prmEnd(reqB); err != nil {
		t.Fatal(err)
	}
	waitAR(t, d, reqB.AR.ARUUID, ARStateData)
	if err := pa.release(reqA); err != nil {
		t.Fatal(err)
	}
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("no Released alarm")
	}
	if goroutinesIn("(*Device).runPlugs") == 0 {
		t.Fatal("nobody waits for PrmEnd (plug)")
	}
	if err := pb.release(reqB); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "the wait ended", func() bool { return goroutinesIn("(*Device).runPlugs") == 0 })
}
