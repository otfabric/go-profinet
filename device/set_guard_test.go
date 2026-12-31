// SPDX-License-Identifier: MIT

package device

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-profinet"
	"github.com/otfabric/go-profinet/alarm"
	"github.com/otfabric/go-profinet/dcp"
	"github.com/otfabric/go-profinet/ethernet"
	"github.com/otfabric/go-profinet/l2"
	"github.com/otfabric/go-profinet/l2/bridge"
	"github.com/otfabric/go-profinet/model"
	"github.com/otfabric/go-profinet/mrp"
	"github.com/otfabric/go-profinet/pnio"
	"github.com/otfabric/go-profinet/rpc"
	"github.com/otfabric/go-profinet/store"
	"github.com/otfabric/go-profinet/vnet"
)

// longName is a name of station of the longest kind: 240 octets.
func longName() string {
	label := strings.Repeat("a", 59) + "."
	return strings.Repeat(label, 3) + strings.Repeat("a", 60)
}

// TestNoConnectDuringASet: a Connect that comes while a Set is carried out
// is refused, so no AR that forbids DCP Sets, or relies on the address,
// finds it still at work; a Set such an AR forbids changes nothing.
func TestNoConnectDuringASet(t *testing.T) {
	st := &hookStore{Store: store.NewMemory()}
	resets := 0
	var during func()
	run := func() {
		if during != nil {
			during()
		}
	}
	n := newNet(t)
	d, _ := n.device(resetHook{newRecHandler(), func() { resets++; run() }}, func(c *Config) {
		apply := c.ApplyIP
		c.Store = st
		c.ApplyIP = func(s dcp.IPSuite, p bool) error {
			run()
			if s.IsZero() {
				return nil // the peer still has to reach the device
			}
			return apply(s, p)
		}
		c.SetDHCP = func(dcp.DHCPParameter, bool) dcp.BlockError { run(); return dcp.BlockErrorNone }
	})
	if e := (station{d}).SetName("before", true); e != dcp.BlockErrorNone {
		t.Fatal(e)
	}
	p := n.peer(d, "192.168.0.2", true)
	request := func() *pnio.ConnectRequest {
		r := p.ioCAR()
		r.AR.Properties |= pnio.ARPropRejectDCPSet
		return r
	}
	gateway := d.IP()
	gateway.Gateway = netip.MustParseAddr("192.168.0.254")
	option := dcp.DHCPParameter{Code: 12, Data: []byte("h")}
	sets := []struct {
		name  string
		store bool
		set   func() dcp.BlockError
		done  func() bool
	}{
		{"name", true, func() dcp.BlockError { return station{d}.SetName("after", true) }, func() bool { return d.StationName() == "after" }},
		{"address", false, func() dcp.BlockError { return station{d}.SetIP(gateway, true) }, func() bool { return d.IP() == gateway }},
		{"address, store", true, func() dcp.BlockError { return station{d}.SetIP(gateway, false) }, func() bool { return d.IP() == gateway }},
		{"DHCP", false, func() dcp.BlockError { return station{d}.SetDHCP(option, true) }, func() bool { return len(d.DHCP()) == 1 }},
		{"DHCP, temporary", false, func() dcp.BlockError { return station{d}.SetDHCP(option, false) }, func() bool { return len(d.DHCP()) == 1 }},
		{"reset", false, func() dcp.BlockError { return station{d}.ResetToFactory(dcp.ResetApplicationData) }, func() bool { return resets == 1 }},
	}
	for _, s := range sets {
		refused := 0
		try := func() {
			during = nil
			if _, err := p.connect(request()); err != nil {
				refused++
			}
		}
		if s.store {
			st.once(try)
		} else {
			during = try
		}
		if e := s.set(); e != dcp.BlockErrorNone || !s.done() {
			t.Errorf("%s: %v, carried out %v", s.name, e, s.done())
		}
		if refused != 1 || len(d.ARs()) != 0 {
			t.Errorf("%s: %d Connects refused, %d ARs", s.name, refused, len(d.ARs()))
		}
		// The Set ended: the next Connect goes on.
		if r := request(); true {
			if _, err := p.connect(r); err != nil {
				t.Fatalf("%s: the Connect after it: %v", s.name, err)
			}
			if e := s.set(); e != dcp.BlockErrorSetNotPossible {
				t.Errorf("%s while the AR exists: %v", s.name, e)
			}
			if err := p.release(r); err != nil {
				t.Fatal(err)
			}
			eventually(t, 5*time.Second, "no AR", func() bool { return len(d.ARs()) == 0 && !(station{d}).RejectSets() })
		}
	}
	if resets != 1 {
		t.Errorf("the application was reset %d times: by a refused reset too", resets)
	}
}

// TestRefusedSetKeepsTheStore: between the save of a Set and the store as
// it was, after the application refused it, nothing else is saved; a store
// that cannot be restored at once is before the next change.
func TestRefusedSetKeepsTheStore(t *testing.T) {
	for _, broken := range []bool{false, true} {
		st := &hookStore{Store: store.NewMemory()}
		n := newNet(t)
		var d *Device
		busy := 0
		d, _ = n.device(nil, func(c *Config) {
			c.Store = st
			c.ApplyIP = func(dcp.IPSuite, bool) error {
				if err := d.persist(func(p *persisted) { p.IM = toStoredIM(IMData{}) }); errors.Is(err, errStoreBusy) {
					busy++
				}
				if broken {
					st.fail.Store(true)
				}
				return errors.New("refused")
			}
		})
		if e := (station{d}).SetName("before", true); e != dcp.BlockErrorNone {
			t.Fatal(e)
		}
		next := d.IP()
		next.Gateway = netip.MustParseAddr("192.168.0.254")
		if e := (station{d}).SetIP(next, true); e != dcp.BlockErrorSetNotPossible || busy != 1 {
			t.Fatalf("SetIP: %v, %d changes refused meanwhile", e, busy)
		}
		if s := d.Stats().Store; s.Uncertain != broken {
			t.Errorf("uncertain %v, store broken %v", s.Uncertain, broken)
		}
		st.fail.Store(false)
		if e := (station{d}).SetName("after", true); e != dcp.BlockErrorNone {
			t.Fatal(e)
		}
		p := stored(t, st, DefaultStoreKey)
		if p.IP != nil || p.Name == nil || *p.Name != "after" {
			t.Errorf("stored IP %v, name %v", p.IP, p.Name)
		}
	}
}

// TestDHCPOptionsAfterARestart: an option the device took permanently is
// there after a restart, whatever was stored before it.
func TestDHCPOptionsAfterARestart(t *testing.T) {
	big := func(code uint8) dcp.DHCPParameter { return dcp.DHCPParameter{Code: code, Data: make([]byte, 255)} }
	start := func(t *testing.T, st store.Store) *Device {
		d, _ := newNet(t).device(nil, func(c *Config) {
			c.Store = st
			c.SetDHCP = func(dcp.DHCPParameter, bool) dcp.BlockError { return dcp.BlockErrorNone }
		})
		return d
	}
	host := dcp.DHCPParameter{Code: 12, Data: []byte("h")}
	t.Run("stored before", func(t *testing.T) {
		st := store.NewMemory()
		d := start(t, st)
		if err := d.persist(func(p *persisted) {
			for code := uint8(90); code < 100; code++ {
				p.DHCP = append(p.DHCP, big(code))
			}
		}); err != nil {
			t.Fatal(err)
		}
		_ = d.Close()
		d = start(t, st)
		if e := (station{d}).SetDHCP(host, true); e != dcp.BlockErrorNone || len(d.DHCP()) != 1 {
			t.Fatalf("SetDHCP: %v, %d options", e, len(d.DHCP()))
		}
		_ = d.Close()
		if got := start(t, st).DHCP(); len(got) != 1 || got[0].Code != 12 {
			t.Errorf("after the restart %d options", len(got))
		}
	})
	t.Run("hidden by a temporary one", func(t *testing.T) {
		st := store.NewMemory()
		d := start(t, st)
		if e := (station{d}).SetDHCP(big(43), true); e != dcp.BlockErrorNone {
			t.Fatal(e)
		}
		if e := (station{d}).SetDHCP(dcp.DHCPParameter{Code: 43, Data: []byte{1}}, false); e != dcp.BlockErrorNone {
			t.Fatal(e)
		}
		taken := 1
		for code := uint8(90); code < 100; code++ {
			if (station{d}).SetDHCP(big(code), true) == dcp.BlockErrorNone {
				taken++
			}
		}
		_ = d.Close()
		if got := start(t, st).DHCP(); len(got) != taken {
			t.Errorf("%d options taken, %d after the restart", taken, len(got))
		}
	})
}

type resetHook struct {
	Handler
	fn func()
}

func (r resetHook) ResetToFactory(mode uint16) dcp.BlockError {
	r.fn()
	return r.Handler.ResetToFactory(mode)
}

// hookStore runs a function once, at the next Save.
type hookStore struct {
	store.Store
	fn   func()
	fail atomic.Bool
}

func (s *hookStore) once(fn func()) { s.fn = fn }

func (s *hookStore) Save(ctx context.Context, key string, b []byte) error {
	if fn := s.fn; fn != nil {
		s.fn = nil
		fn()
	}
	if s.fail.Load() {
		return errors.New("broken")
	}
	return s.Store.Save(ctx, key, b)
}

// TestDHCPOptionsFitIdentify: the options a device takes over DCP always
// fit its Identify response, also under the longest name and after a
// restart.
func TestDHCPOptionsFitIdentify(t *testing.T) {
	n := newNet(t)
	st := store.NewMemory()
	set := func(c *Config) {
		c.Store = st
		c.SetDHCP = func(dcp.DHCPParameter, bool) dcp.BlockError { return dcp.BlockErrorNone }
	}
	d, _ := n.device(nil, set)
	refused := 0
	for _, code := range []uint8{12, 43, 54, 55, 60, 97} {
		switch e := (station{d}).SetDHCP(dcp.DHCPParameter{Code: code, Data: make([]byte, 255)}, true); e {
		case dcp.BlockErrorNone:
		case dcp.BlockErrorResource:
			refused++
		default:
			t.Fatal(e)
		}
	}
	if refused == 0 || len(d.DHCP()) < 3 {
		t.Fatalf("%d refused, %d taken", refused, len(d.DHCP()))
	}
	if e := (station{d}).SetName(longName(), true); e != dcp.BlockErrorNone {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if id, err := n.dcpClient().IdentifyName(ctx, longName(), time.Second); err != nil || len(id.DHCP) != len(d.DHCP()) {
		t.Fatalf("identify: %v", err)
	}
	// One that a stored state brings in, and one configured.
	d.mu.Lock()
	d.stored.DHCP = append(d.stored.DHCP, dcp.DHCPParameter{Code: 98, Data: make([]byte, 255)}, dcp.DHCPParameter{Code: 99, Data: make([]byte, 255)})
	many := cloneDHCP(d.stored.DHCP)
	d.mu.Unlock()
	if err := d.persist(func(*persisted) {}); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()
	n2 := newNet(t)
	if d, _ := n2.device(nil, set); len(d.DHCP()) != 0 || d.StationName() != longName() {
		t.Errorf("%d options of a stored state that does not fit, name of %d octets", len(d.DHCP()), len(d.StationName()))
	}
	cfg := Config{DHCP: many}
	nd := newNet(t).node(devIP)
	cfg.Model, cfg.Mux, cfg.StationName, cfg.IP, cfg.ListenPacket = testModel(), nd.mux, "dut", suite(devIP), nd.stack.ListenPacket
	if d, err := New(cfg); !errors.Is(err, profinet.ErrInvalidConfig) {
		if err == nil {
			_ = d.Close()
		}
		t.Errorf("configured: %v", err)
	}
}

// TestResetAllDataResetsPorts: a reset of all data takes back what
// controllers wrote to the ports, the interface and MRP; one of the
// application data does not.
func TestResetAllDataResetsPorts(t *testing.T) {
	d, n := mrpRingDevice(t, &MRPConfig{Role: mrp.RoleClient})
	x := newPDevPeer(t, n, d)
	adj := pnio.PDPortDataAdjust{Subslot: model.SubslotPort1, HasPeerToPeerBoundary: true, PeerToPeerBoundary: pnio.PeerToPeerNoLLDP, HasDCPBoundary: true, DCPBoundary: pnio.DCPBoundaryIdentify}
	ifa := pnio.PDInterfaceAdjust{}
	ring := pnio.PDInterfaceMrpDataAdjust{Role: pnio.MrpRoleManager, Domain: mrp.DefaultDomain, DomainName: "mrpdomain-1"}
	for _, w := range []struct {
		subslot uint16
		idx     pnio.Index
		data    []byte
	}{
		{model.SubslotPort1, pnio.IndexPDPortDataAdjust, adj.Append(nil)},
		{model.SubslotPort1, pnio.IndexPDPortDataCheck, check(model.SubslotPort1, pnio.CheckPeer{PortID: "port-001", ChassisID: "absent"})},
		{model.SubslotInterface, pnio.IndexPDInterfaceAdjust, ifa.Append(nil)},
		{model.SubslotInterface, pnio.IndexPDInterfaceMrpDataAdjust, ring.Append(nil)},
	} {
		if err := x.write(w.subslot, w.idx, w.data); err != nil {
			t.Fatalf("%s: %v", w.idx, err)
		}
	}
	state := func() (written int, transmitting bool, role mrp.Role) {
		d.mu.Lock()
		written = len(d.pd.adjusts) + len(d.pd.checks)
		if d.pd.ifAdjust != nil {
			written++
		}
		if d.mrpSt.adjust != nil {
			written++
		}
		d.mu.Unlock()
		st, _ := d.MRPStatus()
		return written, d.ports[0].lldpA.Transmitting(), st.Role
	}
	if w, tx, role := state(); w != 4 || tx || role != mrp.RoleManager {
		t.Fatalf("written %d, LLDP %v, role %v", w, tx, role)
	}
	if e := (station{d}).ResetToFactory(dcp.ResetApplicationData); e != dcp.BlockErrorNone {
		t.Fatal(e)
	}
	if w, _, _ := state(); w != 4 {
		t.Errorf("after a reset of the application data %d records are left", w)
	}
	// The communication parameters, as p-net resets its port data.
	if e := (station{d}).ResetToFactory(dcp.ResetCommunication); e != dcp.BlockErrorNone {
		t.Fatal(e)
	}
	if w, tx, role := state(); w != 0 || !tx || role != mrp.RoleClient || len(mismatch(d)) != 0 {
		t.Errorf("after the reset: written %d, LLDP %v, role %v, mismatch %v", w, tx, role, mismatch(d))
	}
}

// TestHandoverResetsThePort: a controller that takes over a port finds it
// as at its own Connect, without what the previous one wrote.
func TestHandoverResetsThePort(t *testing.T) {
	n := newNet(t)
	d, _ := n.device(nil)
	pa, pb := n.peer(d, "192.168.0.2", true), n.peer(d, "192.168.0.3", true)
	reqA, reqB := pa.ioCAR(), pb.ioCAR()
	pa.establish(reqA)
	x := &pdevPeer{t: t, p: pa, ar: reqA.AR.ARUUID}
	adj := pnio.PDPortDataAdjust{Subslot: model.SubslotPort1, HasPeerToPeerBoundary: true, PeerToPeerBoundary: pnio.PeerToPeerNoLLDP}
	if err := x.write(model.SubslotPort1, pnio.IndexPDPortDataAdjust, adj.Append(nil)); err != nil {
		t.Fatal(err)
	}
	if err := x.write(model.SubslotPort1, pnio.IndexPDPortDataCheck, check(model.SubslotPort1, pnio.CheckPeer{PortID: "port-001", ChassisID: "absent"})); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "a mismatch", func() bool { return len(mismatch(d)) > 0 })
	pb.establish(reqB)
	if err := pa.release(reqA); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "the handover", func() bool {
		o := d.ownerOf(0, model.SubslotPort1)
		return o != nil && o.uuid == reqB.AR.ARUUID
	})
	eventually(t, 5*time.Second, "the port as at a Connect", func() bool {
		d.mu.Lock()
		left := len(d.pd.adjusts) + len(d.pd.checks)
		d.mu.Unlock()
		return left == 0 && len(mismatch(d)) == 0 && d.ports[0].lldpA.Transmitting()
	})
}

// TestCloseTakesTheBoundaryBack: the bridge is the application's: a closed
// device leaves no boundary on it.
func TestCloseTakesTheBoundaryBack(t *testing.T) {
	var segs [2]*vnet.Network
	var ports []l2.Port
	for i := range segs {
		segs[i] = vnet.New(uint64(900 + i))
		defer func() { _ = segs[i].Close() }()
		ep, err := segs[i].NewEndpoint(vnet.EndpointConfig{Name: "dut", MAC: ethernet.MAC{2, 0, 0, 0, 1, byte(i + 1)}, Promiscuous: true})
		if err != nil {
			t.Fatal(err)
		}
		ports = append(ports, ep)
	}
	br, err := bridge.New(bridge.Config{Ports: ports, MAC: ethernet.MAC{2, 0, 0, 0, 1, 0x10}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = br.Close() }()
	var ends [2]*l2.Mux
	for i := range ends {
		ep, err := segs[i].NewEndpoint(vnet.EndpointConfig{Name: "end", MAC: ethernet.MAC{2, 0, 0, 0, 2, byte(i + 1)}})
		if err != nil {
			t.Fatal(err)
		}
		ends[i] = l2.NewMux(ep)
		defer func() { _ = ends[i].Close() }()
	}
	const marked = ethernet.EtherType(0x88B5)
	sub, err := ends[1].SubscribeSelector(l2.Selector{EtherTypes: []ethernet.EtherType{marked}}, 16)
	if err != nil {
		t.Fatal(err)
	}
	passes := func() bool {
		f := ethernet.Frame{Dst: ethernet.DCPIdentifyMulticast, Src: ends[0].HardwareAddr(), EtherType: marked, Payload: make([]byte, 46)}
		if err := ends[0].Send(context.Background(), f.Encode()); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		_, err := sub.Recv(ctx)
		return err == nil
	}
	d := &Device{log: profinet.NopLogger(), ports: []*port{{subslot: model.SubslotPort1}, {subslot: model.SubslotPort1 + 1}}}
	d.cfg.Bridge = br
	d.pd.adjusts = map[uint16]*pnio.PDPortDataAdjust{model.SubslotPort1 + 1: {HasDCPBoundary: true, DCPBoundary: pnio.DCPBoundaryIdentify}}
	if !passes() {
		t.Fatal("nothing passes without a boundary")
	}
	d.applyAdjust()
	if passes() {
		t.Fatal("no boundary")
	}
	d.endAdjust()
	if !passes() {
		t.Error("the boundary is still there")
	}
	d.applyAdjust()
	if !passes() {
		t.Error("a boundary applied after the end")
	}
	// Close is what ends it.
	full, _ := mrpRingDevice(t, nil)
	_ = full.Close()
	full.adjustMu.Lock()
	defer full.adjustMu.Unlock()
	if !full.adjustEnded {
		t.Error("Close leaves the adjustments")
	}
}

// TestRefusedReconnectLeavesThePort: what a refused reconnect took from the
// controller's port does not come back on it once the port belongs to
// another controller.
func TestRefusedReconnectLeavesThePort(t *testing.T) {
	const port = model.SubslotPort1
	for _, built := range []bool{false, true} {
		n := newNet(t)
		d, _ := n.device(nil)
		p := n.peer(d, "192.168.0.2", true)
		// Two controllers in one station.
		reqA, reqC := p.ioCAR(), p.ioCAR()
		reqA.IOCRs[0].FrameID, reqC.IOCRs[0].FrameID = 0xC001, 0xC002
		reqC.AR.InitiatorObject = pnio.ObjectUUID(2, 1, 0xF000)
		p.establish(reqA)
		x := &pdevPeer{t: t, p: p, ar: reqA.AR.ARUUID}
		adj := pnio.PDPortDataAdjust{Subslot: port, HasPeerToPeerBoundary: true, PeerToPeerBoundary: pnio.PeerToPeerNoLLDP}
		if err := x.write(port, pnio.IndexPDPortDataAdjust, adj.Append(nil)); err != nil {
			t.Fatal(err)
		}
		if err := x.write(port, pnio.IndexPDPortDataCheck, check(port, pnio.CheckPeer{PortID: "port-001", ChassisID: "absent"})); err != nil {
			t.Fatal(err)
		}
		eventually(t, 5*time.Second, "a mismatch", func() bool { return len(mismatch(d)) > 0 })
		p.establish(reqC)
		again := p.ioCAR()
		again.IOCRs[0].FrameID = 0xC002 // the other AR's
		if built {
			// Refused later: the AR ends while it is built.
			again.IOCRs[0].FrameID = 0xC003
			hookOnce(d, connectBuilt, func(a *ar) { d.abort(a, pnio.AbortAlarmInd, false) })
		}
		if _, err := p.connect(again); err == nil {
			t.Fatal("the reconnect was accepted")
		}
		if o := d.ownerOf(0, port); o == nil || o.uuid != reqC.AR.ARUUID {
			t.Fatalf("the port belongs to %v", o)
		}
		d.mu.Lock()
		left := len(d.pd.adjusts) + len(d.pd.checks)
		d.mu.Unlock()
		if left != 0 || len(mismatch(d)) != 0 || !d.ports[0].lldpA.Transmitting() {
			t.Errorf("built %v: %d records, mismatch %#x, LLDP %v", built, left, mismatch(d), d.ports[0].lldpA.Transmitting())
		}
	}
}

// TestPortsOfTwoControllers: a controller that does not answer the alarm of
// its port does not delay the one of another controller's port.
func TestPortsOfTwoControllers(t *testing.T) {
	d, n := mrpRingDevice(t, &MRPConfig{Role: mrp.RoleClient})
	only := func(port uint16) *model.Device {
		m := testModel()
		m.Capabilities.Ports = 3
		m.DAP = model.StandardDAP("DAP", 0x00000100, 3)
		m.DAP.Submodules = slices.DeleteFunc(slices.Clone(m.DAP.Submodules), func(s model.Submodule) bool {
			return s.Subslot > model.SubslotInterface && s.Subslot != port
		})
		m.Slots = slotsOnly(port - model.SubslotInterface).Slots
		return m
	}
	const portA, portB = model.SubslotPort1, model.SubslotPort1 + 1
	a, b := n.peer(d, "192.168.0.2", true), n.peer(d, "192.168.0.3", true)
	reqA, reqB := a.ioCARFor(only(portA)), b.ioCARFor(only(portB))
	alarmed := make(chan struct{}, 8)
	silent := make(chan struct{}, 8)
	a.openAlarms(reqA, a.establish(reqA), func(bool, pnio.AlarmNotification, *alarm.Endpoint) { silent <- struct{}{} })
	b.openAlarms(reqB, b.establish(reqB), func(_ bool, an pnio.AlarmNotification, ep *alarm.Endpoint) {
		ack := pnio.AckFor(&an, pnio.Status{})
		alarmed <- struct{}{}
		go func() { _ = ep.Send(context.Background(), ack.Append(nil)) }()
	})
	if o := d.ownerOf(0, portB); o == nil || o.uuid != reqB.AR.ARUUID {
		t.Fatalf("port 2 belongs to %v", o)
	}
	write := func(p *peer, req *pnio.ConnectRequest, port uint16) {
		x := &pdevPeer{t: t, p: p, ar: req.AR.ARUUID}
		if err := x.write(port, pnio.IndexPDPortDataCheck, check(port, pnio.CheckPeer{PortID: "port-001", ChassisID: "absent"})); err != nil {
			t.Fatal(err)
		}
	}
	write(a, reqA, portA)
	<-silent
	write(b, reqB, portB)
	select {
	case <-alarmed:
	case <-time.After(2 * time.Second):
		t.Fatal("the second controller's alarm waits for the first controller")
	}
}

// TestOwedToTheNewOwner: an alarm that could not go to an AR whose
// submodule meanwhile passed to another does not replace what that one is
// owed.
func TestOwedToTheNewOwner(t *testing.T) {
	n := newNet(t)
	d, _ := n.device(nil)
	p := n.peer(d, "192.168.0.2", true)
	req := p.ioCAR()
	if _, err := p.connect(req); err != nil { // not in Data: no alarms yet
		t.Fatal(err)
	}
	k := key{1, 1}
	next := &ar{uuid: rpc.NewRandomUUID(), typ: pnio.ARTypeIOCARSingle}
	was := d.ownerOf(1, 1)
	d.diagFailed = func() {
		d.mu.Lock()
		d.diagOwed[k] = owedDiag{ar: next}
		d.mu.Unlock()
		d.imgMu.Lock()
		d.owner[k] = next
		d.imgMu.Unlock()
	}
	if err := d.AddDiagnosis(context.Background(), 1, 1, pnio.DiagnosisItem{ChannelNumber: 1, ErrorType: pnio.ChannelErrLineBreak}); err == nil {
		t.Fatal("an alarm before Data")
	}
	d.imgMu.Lock()
	d.owner[k] = was
	d.imgMu.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	if o := d.diagOwed[k]; o.ar != next {
		t.Errorf("owed to %v", o.ar)
	}
	delete(d.diagOwed, k)
}

// TestRefusedAddressWithoutAStore: an address the application refuses is
// not the device's.
func TestRefusedAddressWithoutAStore(t *testing.T) {
	n := newNet(t)
	d, _ := n.device(nil, func(c *Config) { c.ApplyIP = func(dcp.IPSuite, bool) error { return errors.New("refused") } })
	was := d.IP()
	if e := (station{d}).SetIP(suite("192.168.0.99"), true); e != dcp.BlockErrorSetNotPossible || d.IP() != was {
		t.Errorf("%v, address %v", e, d.IP())
	}
	// Nor is what an AR writes that ended.
	a := &ar{}
	a.ended.Store(true)
	if err := d.writeIM(context.Background(), a, func(m *IMData) { m.IM1.TagFunction = "x" }); !errors.Is(err, errAREnded) || d.im.IM1.TagFunction != "" {
		t.Errorf("writeIM: %v", err)
	}
}

// TestDiagnosisTurnFollowsTheOwner: a diagnosis that waited for the turn of
// an AR takes that of the submodule's new owner.
func TestDiagnosisTurnFollowsTheOwner(t *testing.T) {
	n := newNet(t)
	d, _ := n.device(nil)
	k := key{1, 1}
	a, b := &ar{}, &ar{}
	own := func(o *ar) {
		d.imgMu.Lock()
		defer d.imgMu.Unlock()
		if o == nil {
			delete(d.owner, k)
			return
		}
		d.owner[k] = o
	}
	own(a)
	defer own(nil)
	turn := a.diagTurn()
	turn <- struct{}{}
	got := make(chan *ar, 1)
	go func() {
		o, unlock, err := d.lockDiag(context.Background(), k)
		if err != nil {
			t.Error(err)
			got <- nil
			return
		}
		unlock()
		got <- o
	}()
	time.Sleep(20 * time.Millisecond) // it waits; if not yet, it finds b at once
	own(b)
	<-turn
	if o := <-got; o != b {
		t.Errorf("the turn of %p, want %p", o, b)
	}
	if len(turn) != 0 {
		t.Error("the turn of the first AR is held")
	}
}

// TestResetRecoversMRP: an MRP entity that does not start at a reset is
// tried again.
func TestResetRecoversMRP(t *testing.T) {
	d, n := mrpRingDevice(t, &MRPConfig{Role: mrp.RoleClient})
	x := newPDevPeer(t, n, d)
	// Nothing written: the entity goes on.
	d.mu.Lock()
	ent := d.mrpSt.ent
	d.mu.Unlock()
	d.resetMRP()
	d.mu.Lock()
	kept := d.mrpSt.ent == ent && ent != nil
	d.mu.Unlock()
	if !kept {
		t.Error("a reset of nothing started another entity")
	}
	ring := pnio.PDInterfaceMrpDataAdjust{Role: pnio.MrpRoleManager, Domain: mrp.DefaultDomain, DomainName: "mrpdomain-1"}
	if err := x.write(model.SubslotInterface, pnio.IndexPDInterfaceMrpDataAdjust, ring.Append(nil)); err != nil {
		t.Fatal(err)
	}
	fails := 1
	d.mrpMu.Lock()
	d.mrpRetry = 10 * time.Millisecond
	d.mrpNew = func(c mrp.Config) (*mrp.Entity, error) {
		if fails > 0 {
			fails--
			return nil, errors.New("not now")
		}
		return mrp.New(c)
	}
	d.mrpMu.Unlock()
	if e := (station{d}).ResetToFactory(dcp.ResetAllData); e != dcp.BlockErrorNone {
		t.Fatal(e)
	}
	eventually(t, 5*time.Second, "the client", func() bool { st, ok := d.MRPStatus(); return ok && st.Role == mrp.RoleClient })
}

// TestMRPWritesOfAnEndedAR: an AR that ended writes no MRP record.
func TestMRPWritesOfAnEndedAR(t *testing.T) {
	d, _ := mrpRingDevice(t, &MRPConfig{Role: mrp.RoleClient})
	a := &ar{typ: pnio.ARTypeIOSAR}
	a.ended.Store(true)
	ring := pnio.PDInterfaceMrpDataAdjust{Role: pnio.MrpRoleManager, Domain: mrp.DefaultDomain, DomainName: "mrpdomain-1"}
	port := pnio.PDPortMrpData{Domain: mrp.DefaultDomain}
	chk := pnio.PDInterfaceMrpDataCheck{Domain: mrp.DefaultDomain, Check: pnio.MrpCheckDomainUUID}
	for _, w := range []struct {
		subslot uint16
		idx     pnio.Index
		data    []byte
	}{
		{model.SubslotInterface, pnio.IndexPDInterfaceMrpDataAdjust, ring.Append(nil)},
		{model.SubslotPort1, pnio.IndexPDPortMrpDataAdjust, port.Append(nil)},
		{model.SubslotInterface, pnio.IndexPDInterfaceMrpDataCheck, chk.Append(nil)},
	} {
		if _, err := d.writeMRP(a, pnio.WriteReq{Subslot: w.subslot, Index: w.idx}, w.data); !errors.Is(err, errAREnded) {
			t.Errorf("%s: %v", w.idx, err)
		}
	}
}

// TestWriteAfterAHandover: a submodule that passes to another controller
// while the application decides about a write is not written.
func TestWriteAfterAHandover(t *testing.T) {
	n := newNet(t)
	var d *Device
	k := key{1, 1}
	own := func(o *ar) (was *ar) {
		d.imgMu.Lock()
		defer d.imgMu.Unlock()
		was = d.owner[k]
		d.owner[k] = o
		return was
	}
	var was *ar
	d, _ = n.device(nil, func(c *Config) {
		c.Authorize = func(_ context.Context, r Request) error {
			if r.Op == OpWrite {
				was = own(&ar{typ: pnio.ARTypeIOCARSingle})
			}
			return nil
		}
	})
	p := n.peer(d, "192.168.0.2", true)
	req := p.ioCAR()
	if _, err := p.connect(req); err != nil {
		t.Fatal(err)
	}
	err := p.rc.Write(context.Background(), req.AR.ARUUID, userRecord, []byte{1})
	own(was)
	if st, ok := errors.AsType[*pnio.StatusError](err); !ok || st.Status.Code1 == pnio.RWInvalidIndex {
		t.Errorf("%v", err)
	}
}
