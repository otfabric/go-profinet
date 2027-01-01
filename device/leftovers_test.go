// SPDX-License-Identifier: MIT

package device

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/otfabric/go-profinet/dcp"
	"github.com/otfabric/go-profinet/model"
	"github.com/otfabric/go-profinet/mrp"
	"github.com/otfabric/go-profinet/pnio"
	"github.com/otfabric/go-profinet/store"
)

// otherGateway is the device's IP suite with another gateway: a change
// that no AR and no peer depends on.
func otherGateway(d *Device) dcp.IPSuite {
	s := d.IP()
	s.Gateway = netip.MustParseAddr("192.168.0.254")
	return s
}

// setRetry sets how long the device waits before it restores its store.
func setRetry(d *Device, after time.Duration) {
	d.storeMu.Lock()
	d.storeRetry = after
	d.storeMu.Unlock()
}

// TestRefusedSetIsRestoredWithoutAnotherChange: an address the application
// refused leaves the store although the store failed at that moment and
// nothing else changes: a restart does not use it.
func TestRefusedSetIsRestoredWithoutAnotherChange(t *testing.T) {
	st := &hookStore{Store: store.NewMemory()}
	d, _ := newNet(t).device(nil, func(c *Config) {
		c.Store = st
		c.ApplyIP = func(dcp.IPSuite, bool) error { st.fail.Store(true); return errors.New("refused") }
	})
	setRetry(d, 5*time.Millisecond)
	if e := (station{d}).SetName("before", true); e != dcp.BlockErrorNone {
		t.Fatal(e)
	}
	if e := (station{d}).SetIP(otherGateway(d), true); e != dcp.BlockErrorSetNotPossible {
		t.Fatal(e)
	}
	if !d.Stats().Store.Uncertain {
		t.Fatal("the store was restored at once")
	}
	// The first retries fail as well.
	time.Sleep(30 * time.Millisecond)
	if !d.Stats().Store.Uncertain {
		t.Fatal("restored by a store that fails")
	}
	st.fail.Store(false)
	eventually(t, failSafe, "the restore", func() bool { return !d.Stats().Store.Uncertain })
	if p := stored(t, st, DefaultStoreKey); p.IP != nil || p.Name == nil || *p.Name != "before" {
		t.Errorf("the store holds IP %v, name %v", p.IP, p.Name)
	}
	if s := d.Stats().Store; s.Reconciled != 1 {
		t.Errorf("stats %+v", s)
	}
	d.storeMu.Lock()
	again := d.storeRetrying
	d.storeMu.Unlock()
	if again {
		t.Error("the retries go on")
	}
}

// TestRetryLeavesTheStoreToAChange: a retry that finds a change at work
// leaves the store to it, and goes on afterwards.
func TestRetryLeavesTheStoreToAChange(t *testing.T) {
	st := &scriptStore{}
	d := storeDevice(t, st, time.Minute)
	set := func(saving, fenced bool) {
		d.storeMu.Lock()
		d.storeSaving, d.storeFenced = saving, fenced
		d.storeMu.Unlock()
	}
	set(true, true)
	if d.restoreIdle(context.Background()) || !d.Stats().Store.Uncertain {
		t.Fatal("restored while a change was being saved")
	}
	set(false, true)
	if !d.restoreIdle(context.Background()) || d.Stats().Store.Uncertain {
		t.Fatal("not restored")
	}
}

// TestCloseLetsTheSetEnd: a Set that Close finds between its save and the
// application's answer ends first, so that the store holds the new address
// only if the application took it.
func TestCloseLetsTheSetEnd(t *testing.T) {
	for _, refuse := range []bool{true, false} {
		closed := make(chan (<-chan struct{}), 1)
		var d *Device
		saved := false
		st := &scriptStore{save: func(context.Context, int) (bool, error) {
			if !saved {
				saved = true
				closed <- closeDevice(d)
				eventually(t, failSafe, "Close", func() bool { d.storeMu.Lock(); defer d.storeMu.Unlock(); return d.storeClosed })
			}
			return true, nil
		}}
		applied := 0
		d, _ = newNet(t).device(nil, func(c *Config) {
			c.Store = st
			c.CloseTimeout = failSafe
			c.ApplyIP = func(dcp.IPSuite, bool) error {
				applied++
				if refuse {
					return errors.New("refused")
				}
				return nil
			}
		})
		e := (station{d}).SetIP(otherGateway(d), true)
		within(t, <-closed, "the end of Close")
		if applied != 1 || (e == dcp.BlockErrorNone) == refuse {
			t.Errorf("refuse %v: applied %d times, answered %v", refuse, applied, e)
		}
		if _, err := st.Load(context.Background(), ""); errors.Is(err, store.ErrNotFound) != refuse {
			t.Errorf("refuse %v: the store: %v", refuse, err)
		}
		// Nothing is saved any more.
		if err := d.persist(func(p *persisted) { p.IM = toStoredIM(IMData{}) }); !errors.Is(err, errStoreBusy) {
			t.Errorf("a change after Close: %v", err)
		}
	}
}

// TestCloseRestoresTheStore: Close restores an uncertain store, once, and
// returns in time when it cannot.
func TestCloseRestoresTheStore(t *testing.T) {
	for _, broken := range []bool{false, true} {
		fail := false
		st := &scriptStore{save: func(_ context.Context, n int) (bool, error) {
			if n == 1 {
				return true, errors.New("disk")
			}
			return true, nil
		}}
		d := storeDevice(t, st, time.Minute)
		st.load = func(context.Context) error {
			if fail {
				return errors.New("unreadable")
			}
			return nil
		}
		if err := setIM4(d, 1); err != nil {
			t.Fatal(err)
		}
		wantStatus(t, setIM4(d, 2), pnio.RWWriteError, 0)
		fail = broken
		within(t, closeDevice(d), "the end of Close")
		k := st.kept()
		if restored := string(k[len(k)-1]) == string(k[0]); restored == broken || d.Stats().Store.Uncertain != broken {
			t.Errorf("broken %v: restored %v, %+v", broken, restored, d.Stats().Store)
		}
	}
}

// TestCloseDoesNotWaitForAHungStore: a save that does not end holds Close
// no longer than its bound, and is not followed by another call.
func TestCloseDoesNotWaitForAHungStore(t *testing.T) {
	g := newHoldOnce()
	defer close(g.gate)
	loads := 0
	st := &scriptStore{save: func(context.Context, int) (bool, error) { g.hold(); return true, nil }}
	d := storeDevice(t, st, 20*time.Millisecond)
	st.load = func(context.Context) error { loads++; return nil }
	wantStatus(t, setIM4(d, 1), pnio.RWWriteError, 0)
	within(t, closeDevice(d), "the end of Close")
	if loads != 0 {
		t.Errorf("the store was read %d times while a save ran", loads)
	}
	// Nor for a change that does not end: its bound.
	d2 := storeDevice(t, &scriptStore{}, time.Minute)
	d2.storeMu.Lock()
	d2.storeSaving = true
	d2.storeMu.Unlock()
	within(t, closeDevice(d2), "the end of Close")
}

// TestResetWaitsForTheStore: a factory reset that comes while the I&M
// records of an AR are being saved is carried out after them; only one the
// store holds past the deadline of the Set is refused.
func TestResetWaitsForTheStore(t *testing.T) {
	for _, hung := range []bool{false, true} {
		g := newHoldOnce()
		st := &scriptStore{save: func(_ context.Context, n int) (bool, error) {
			if n == 0 {
				g.hold()
			}
			return true, nil
		}}
		d, _ := newNet(t).device(nil, func(c *Config) {
			c.Store = st
			c.StoreTimeout = time.Minute
			c.CloseTimeout = 50 * time.Millisecond
			if hung {
				c.DCPPolicy.SetTimeout = 50 * time.Millisecond
			}
		})
		first := make(chan error, 1)
		go func() { first <- setIM4(d, 1) }()
		within(t, g.entered, "the save")
		code := make(chan dcp.BlockError, 1)
		go func() { code <- (station{d}).ResetToFactory(dcp.ResetAllData) }()
		if hung {
			if e := <-code; e != dcp.BlockErrorResource || d.Stats().Store.Busy != 1 {
				t.Errorf("a reset without the store: %v, %+v", e, d.Stats().Store)
			}
			close(g.gate)
			if err := <-first; err != nil {
				t.Error(err)
			}
			continue
		}
		eventually(t, failSafe, "the reset to wait", func() bool { d.storeMu.Lock(); defer d.storeMu.Unlock(); return d.storeFreed != nil })
		close(g.gate)
		if err := <-first; err != nil {
			t.Error(err)
		}
		if e := <-code; e != dcp.BlockErrorNone || im4(d) != 0 || d.StationName() != "" {
			t.Errorf("reset: %v, I&M4 %d, name %q", e, im4(d), d.StationName())
		}
		if s := d.Stats().Store; s.Busy != 0 || s.Saved != 2 {
			t.Errorf("stats %+v", s)
		}
	}
}

// TestNoStoreAfterTheDeadline: a store that becomes free as the Set's
// deadline passes is not taken: the Set was answered as not carried out.
func TestNoStoreAfterTheDeadline(t *testing.T) {
	d := storeDevice(t, &scriptStore{}, time.Minute)
	past := make(chan struct{})
	close(past)
	for range 64 {
		d.storeMu.Lock()
		d.storeFreed = make(chan struct{})
		close(d.storeFreed)
		got := d.awaitStoreLocked(past)
		d.storeFreed = nil
		d.storeMu.Unlock()
		if got {
			t.Fatal("the store was taken after the deadline")
		}
	}
}

// TestPortWriteAfterAHandover: a write admitted while nobody owned the
// submodule changes nothing once another controller took it; a supervisor
// may write it, and so may its owner.
func TestPortWriteAfterAHandover(t *testing.T) {
	dom := [16]byte(mrp.DefaultDomain)
	adj := pnio.PDPortDataAdjust{Subslot: model.SubslotPort1, HasPeerToPeerBoundary: true, PeerToPeerBoundary: pnio.PeerToPeerNoLLDP}
	ifa := pnio.PDInterfaceAdjust{MultipleInterfaceMode: pnio.InterfaceModeNameOfDevice}
	mrpPort := pnio.PDPortMrpData{Domain: dom}
	mrpIf := pnio.PDInterfaceMrpDataAdjust{Role: pnio.MrpRoleManager, Domain: dom, DomainName: "mrpdomain-1"}
	mrpChk := pnio.PDInterfaceMrpDataCheck{Domain: dom, Check: pnio.MrpCheckDomainUUID}
	writes := []struct {
		subslot uint16
		idx     pnio.Index
		data    []byte
	}{
		{model.SubslotPort1, pnio.IndexPDPortDataCheck, check(model.SubslotPort1, pnio.CheckPeer{PortID: "port-001", ChassisID: "x"})},
		{model.SubslotPort1, pnio.IndexPDPortDataAdjust, adj.Append(nil)},
		{model.SubslotInterface, pnio.IndexPDInterfaceAdjust, ifa.Append(nil)},
		{model.SubslotPort1, pnio.IndexPDPortMrpDataAdjust, mrpPort.Append(nil)},
		{model.SubslotInterface, pnio.IndexPDInterfaceMrpDataAdjust, mrpIf.Append(nil)},
		{model.SubslotInterface, pnio.IndexPDInterfaceMrpDataCheck, mrpChk.Append(nil)},
	}
	d, _ := mrpRingDevice(t, &MRPConfig{Role: mrp.RoleClient})
	owner := &ar{typ: pnio.ARTypeIOCARSingle}
	d.imgMu.Lock()
	d.owner[key{0, model.SubslotPort1}] = owner
	d.owner[key{0, model.SubslotInterface}] = owner
	d.imgMu.Unlock()
	written := func() int {
		d.mu.Lock()
		defer d.mu.Unlock()
		n := len(d.pd.checks) + len(d.pd.adjusts) + len(d.mrpSt.portAdj)
		for _, set := range []bool{d.pd.ifAdjust != nil, d.mrpSt.adjust != nil, d.mrpSt.check != nil} {
			if set {
				n++
			}
		}
		return n
	}
	// As the RPC worker does once mayWrite admitted the write.
	write := func(a *ar, i int) error {
		w := writes[i]
		q := pnio.WriteReq{Subslot: w.subslot, Index: w.idx}
		handled, err := d.writePDev(a, q, w.data)
		if !handled {
			handled, err = d.writeMRP(a, q, w.data)
		}
		if !handled {
			t.Fatalf("%s is not a port record", w.idx)
		}
		return err
	}
	for i, w := range writes {
		wantStatus(t, write(&ar{typ: pnio.ARTypeIOCARSingle}, i), pnio.RWAccessDenied, 0)
		if n := written(); n != 0 {
			t.Fatalf("%s: written after the handover", w.idx)
		}
	}
	for i, w := range writes {
		for _, a := range []*ar{{typ: pnio.ARTypeIOSAR}, owner} {
			if err := write(a, i); err != nil {
				t.Errorf("%s by AR type %v: %v", w.idx, a.typ, err)
			}
		}
		if n := written(); n != i+1 {
			t.Errorf("%s: %d records written, want %d", w.idx, n, i+1)
		}
	}
}
