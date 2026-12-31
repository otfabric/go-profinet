// SPDX-License-Identifier: MIT

package device

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/otfabric/go-profinet"
	"github.com/otfabric/go-profinet/dcp"
	"github.com/otfabric/go-profinet/ethernet"
	"github.com/otfabric/go-profinet/l2"
	"github.com/otfabric/go-profinet/l2/bridge"
	"github.com/otfabric/go-profinet/model"
	"github.com/otfabric/go-profinet/mrp"
	"github.com/otfabric/go-profinet/pnio"
	"github.com/otfabric/go-profinet/store"
	"github.com/otfabric/go-profinet/vnet"
)

// longName is a name of station of the longest kind: 240 octets.
func longName() string {
	label := strings.Repeat("a", 59) + "."
	return strings.Repeat(label, 3) + strings.Repeat("a", 60)
}

// rejecting adds an AR whose controller forbids DCP Sets.
func rejecting(d *Device) *ar {
	a := &ar{typ: pnio.ARTypeIOCARSingle, rejectDCPSet: true, state: ARStateData}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ars[a.uuid] = a
	return a
}

// TestSetWhileAConnectForbidsIt: an AR that forbids DCP Sets and comes
// while a Set is carried out keeps the name, the address and the state,
// stored ones included.
func TestSetWhileAConnectForbidsIt(t *testing.T) {
	setup := func(t *testing.T, st *hookStore, h Handler) *Device {
		n := newNet(t)
		d, _ := n.device(h, func(c *Config) { c.Store = st })
		if e := (station{d}).SetName("before", true); e != dcp.BlockErrorNone {
			t.Fatal(e)
		}
		return d
	}
	ends := func(t *testing.T, d *Device) {
		d.mu.Lock()
		clear(d.ars)
		d.mu.Unlock()
	}
	t.Run("name", func(t *testing.T) {
		st := &hookStore{Store: store.NewMemory()}
		d := setup(t, st, nil)
		st.once(func() { rejecting(d) })
		if e := (station{d}).SetName("after", true); e != dcp.BlockErrorSetNotPossible {
			t.Errorf("SetName: %v", e)
		}
		ends(t, d)
		d.mu.Lock()
		stored := d.stored.Name
		d.mu.Unlock()
		if d.StationName() != "before" || stored == nil || *stored != "before" {
			t.Errorf("name %q, stored %v", d.StationName(), stored)
		}
	})
	t.Run("address", func(t *testing.T) {
		st := &hookStore{Store: store.NewMemory()}
		d := setup(t, st, nil)
		was := d.IP()
		next := was
		next.Gateway = netip.MustParseAddr("192.168.0.254")
		st.once(func() { rejecting(d) })
		if e := (station{d}).SetIP(next, true); e != dcp.BlockErrorSetNotPossible {
			t.Errorf("SetIP: %v", e)
		}
		if e := (station{d}).SetIP(next, true); e != dcp.BlockErrorSetNotPossible {
			t.Errorf("SetIP while the AR exists: %v", e)
		}
		ends(t, d)
		d.mu.Lock()
		stored := d.stored.IP
		d.mu.Unlock()
		if d.IP() != was || stored != nil {
			t.Errorf("address %v, stored %v", d.IP(), stored)
		}
	})
	t.Run("reset", func(t *testing.T) {
		var d *Device
		h := newRecHandler()
		d = setup(t, &hookStore{Store: store.NewMemory()}, resetHook{h, func() { rejecting(d) }})
		if e := (station{d}).ResetToFactory(dcp.ResetAllData); e != dcp.BlockErrorSetNotPossible {
			t.Errorf("ResetToFactory: %v", e)
		}
		if len(d.ARs()) != 1 || d.StationName() != "before" {
			t.Errorf("%d ARs, name %q", len(d.ARs()), d.StationName())
		}
		ends(t, d)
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
	fn func()
}

func (s *hookStore) once(fn func()) { s.fn = fn }

func (s *hookStore) Save(ctx context.Context, key string, b []byte) error {
	if fn := s.fn; fn != nil {
		s.fn = nil
		fn()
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
	if e := (station{d}).ResetToFactory(dcp.ResetAllData); e != dcp.BlockErrorNone {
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
