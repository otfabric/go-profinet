// SPDX-License-Identifier: MIT

package device

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/otfabric/go-profinet/alarm"
	"github.com/otfabric/go-profinet/controller"
	"github.com/otfabric/go-profinet/model"
	"github.com/otfabric/go-profinet/pnio"
	"github.com/otfabric/go-profinet/store"
)

// slotsOnly is the test model with some of its slots: what a controller
// that takes only those expects.
func slotsOnly(slots ...uint16) *model.Device {
	m := testModel()
	var keep []model.Slot
	for _, s := range m.Slots {
		for _, w := range slots {
			if s.Number == w {
				keep = append(keep, s)
			}
		}
	}
	m.Slots = keep
	m.DAP.Submodules = nil
	return m
}

// TestInputCRsApart: the device sends no two input CRs a station cannot
// tell apart; the FrameID is free again when the AR ends.
func TestInputCRsApart(t *testing.T) {
	n := newNet(t)
	d, _ := n.device(newRecHandler())
	p := n.peer(d, "192.168.0.2", true)
	first := p.ioCAR()
	p.establish(first)
	second := p.ioCAR()
	second.AR.InitiatorObject[11] ^= 0xFF // not a rerun of the first
	_, err := p.connect(second)
	wantStatus(t, err, pnio.Code1IOCRBlock, 9)
	if st, ok := arState(d, first.AR.ARUUID); !ok || st != ARStateData {
		t.Fatalf("the first AR is %v %v", st, ok)
	}
	if err := p.release(first); err != nil {
		t.Fatal(err)
	}
	waitAR(t, d, first.AR.ARUUID, ARStateClosed)
	if _, err := p.connect(second); err != nil {
		t.Fatal(err)
	}
	// A rerun takes its predecessor's place.
	if _, err := p.connect(second); err != nil {
		t.Fatal(err)
	}
}

// endingHandler ends the AR of the first record it is given.
type endingHandler struct {
	NopHandler
	d     *Device
	calls int
}

func (h *endingHandler) WriteRecord(ctx context.Context, r RecordRequest, _ []byte) error {
	h.calls++
	h.d.mu.Lock()
	a := h.d.ars[r.AR.UUID]
	h.d.mu.Unlock()
	h.d.requestAbort(a, pnio.AbortDeactivated, false)
	select {
	case <-a.finished:
	case <-ctx.Done():
	}
	return nil
}

// TestWriteMultipleEndsWithTheAR: the items of a WriteMultiple after the
// end of its AR change nothing.
func TestWriteMultipleEndsWithTheAR(t *testing.T) {
	n := newNet(t)
	mem := store.NewMemory()
	h := &endingHandler{}
	d, _ := n.device(h, adjustable(mem), func(c *Config) { c.StoreKey = "unit" })
	h.d = d
	d.mu.Lock()
	before := d.im
	d.mu.Unlock()
	x := newPDevPeer(t, n, d)
	im1 := pnio.IM1{TagFunction: "late"}
	adj := pnio.PDPortDataAdjust{Subslot: model.SubslotPort1, HasPeerToPeerBoundary: true, PeerToPeerBoundary: pnio.PeerToPeerNoLLDP}
	ifAdj := pnio.PDInterfaceAdjust{MultipleInterfaceMode: pnio.InterfaceModeNameOfDevice}
	items := []controller.WriteItem{
		{Record: controller.Record{Slot: 1, Subslot: 1, Index: 0x10}, Data: []byte{1}},
		{Record: controller.Record{Slot: 1, Subslot: 1, Index: 0x10}, Data: []byte{2}},
		{Record: controller.Record{Slot: 0, Subslot: model.SubslotDAP, Index: pnio.IndexIM1}, Data: im1.Append(nil)},
		{Record: controller.Record{Slot: 0, Subslot: model.SubslotInterface, Index: pnio.IndexCIMSNMPAdjust}, Data: snmpAdjust(pnio.SNMPDisabled, "", "")},
		{Record: controller.Record{Slot: 0, Subslot: model.SubslotPort1, Index: pnio.IndexPDPortDataAdjust}, Data: adj.Append(nil)},
		{Record: controller.Record{Slot: 0, Subslot: model.SubslotInterface, Index: pnio.IndexPDInterfaceAdjust}, Data: ifAdj.Append(nil)},
		{Record: controller.Record{Slot: 0, Subslot: model.SubslotPort1, Index: pnio.IndexPDPortDataCheck}, Data: check(model.SubslotPort1, pnio.CheckPeer{PortID: "port-001", ChassisID: "x"})},
	}
	st, _ := x.p.rc.WriteMultiple(context.Background(), x.ar, items)
	if h.calls != 1 {
		t.Errorf("the Handler was given %d records", h.calls)
	}
	for i, s := range st {
		if i > 0 && s.OK() {
			t.Errorf("item %d was answered OK", i)
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.im != before || d.snmpAdj != nil || len(d.pd.adjusts) != 0 || len(d.pd.checks) != 0 || d.pd.ifAdjust != nil {
		t.Errorf("changed after the AR's end: I&M %+v, SNMP %+v, ports %+v", d.im.IM1, d.snmpAdj, d.pd)
	}
	if b, err := mem.Load(context.Background(), "unit"); err == nil && bytes.Contains(b, []byte("late")) {
		t.Errorf("stored %s", b)
	}
}

// TestWritesOfAnEndedAR: each device-owned record refuses an AR that ended
// between the decision about the write and its effect.
func TestWritesOfAnEndedAR(t *testing.T) {
	n := newNet(t)
	d, _ := n.device(nil, adjustable(store.NewMemory()))
	a := &ar{typ: pnio.ARTypeIOSAR}
	a.ended.Store(true)
	if err := d.mayWrite(a, pnio.WriteReq{Slot: 1, Subslot: 1}); !errors.Is(err, errAREnded) {
		t.Errorf("mayWrite: %v", err)
	}
	if err := d.writeIM(context.Background(), a, func(m *IMData) { m.IM1.TagFunction = "x" }); !errors.Is(err, errAREnded) {
		t.Errorf("writeIM: %v", err)
	}
	if err := d.writeIM(context.Background(), &ar{}, func(m *IMData) { m.IM1.TagFunction = "y" }); err != nil {
		t.Errorf("the store stayed reserved: %v", err)
	}
	if _, err := d.writeSNMPRecord(context.Background(), a, pnio.WriteReq{Subslot: model.SubslotInterface, Index: pnio.IndexCIMSNMPAdjust}, snmpAdjust(pnio.SNMPDisabled, "", "")); !errors.Is(err, errAREnded) {
		t.Errorf("writeSNMPRecord: %v", err)
	}
	port := func(b []byte) pnio.RawBlock {
		blk, _, err := pnio.ReadBlock(b)
		if err != nil {
			t.Fatal(err)
		}
		return blk
	}
	q := pnio.WriteReq{Subslot: model.SubslotPort1}
	if err := d.writeCheck(a, q, port(check(model.SubslotPort1, pnio.CheckPeer{PortID: "port-001", ChassisID: "x"}))); !errors.Is(err, errAREnded) {
		t.Errorf("writeCheck: %v", err)
	}
	adj := pnio.PDPortDataAdjust{Subslot: model.SubslotPort1, HasDCPBoundary: true, DCPBoundary: pnio.DCPBoundaryIdentify}
	if err := d.writeAdjust(a, q, port(adj.Append(nil))); !errors.Is(err, errAREnded) {
		t.Errorf("writeAdjust: %v", err)
	}
	ifa := pnio.PDInterfaceAdjust{}
	if err := d.writeInterfaceAdjust(a, q, port(ifa.Append(nil))); !errors.Is(err, errAREnded) {
		t.Errorf("writeInterfaceAdjust: %v", err)
	}
	if len(d.pd.checks)+len(d.pd.adjusts) != 0 || d.pd.ifAdjust != nil {
		t.Errorf("written: %+v", d.pd)
	}
	if st := asStatus(errAREnded, true); st.Code1 != pnio.RWStateConflict {
		t.Errorf("status %v", st)
	}
}

// TestDiagnosisOfAnotherController: a controller that never acknowledges
// an alarm holds the diagnoses of its own submodules only.
func TestDiagnosisOfAnotherController(t *testing.T) {
	n := newNet(t)
	d, _ := n.device(newRecHandler())
	silent := n.peer(d, "192.168.0.2", true)
	reqA := silent.ioCARFor(slotsOnly(1))
	silent.openAlarms(reqA, silent.establish(reqA), func(bool, pnio.AlarmNotification, *alarm.Endpoint) {})
	other := n.peer(d, "192.168.0.3", true)
	reqB := other.ioCARFor(slotsOnly(2))
	other.acknowledging(reqB, other.establish(reqB))

	line := pnio.DiagnosisItem{ChannelNumber: 1, ErrorType: pnio.ChannelErrLineBreak}
	short := pnio.DiagnosisItem{ChannelNumber: 2, ErrorType: pnio.ChannelErrLineBreak}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := d.AddDiagnosis(ctx, 1, 1, line); !errors.Is(err, errAlarmOutstanding) {
		t.Fatalf("AddDiagnosis of the silent controller's: %v", err)
	}
	// The next one waits for the first alarm, with its turn.
	hctx, stop := context.WithCancel(context.Background())
	defer stop()
	changed := make(chan struct{}, 4)
	d.mu.Lock()
	d.afterDiagChange = func() { changed <- struct{}{} }
	d.mu.Unlock()
	held := make(chan error, 1)
	go func() { held <- d.AddDiagnosis(hctx, 1, 1, short) }()
	<-changed
	bctx, bcancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer bcancel()
	if err := d.AddDiagnosis(bctx, 2, 1, line); err != nil {
		t.Fatalf("AddDiagnosis of the other controller's: %v", err)
	}
	if got := d.Diagnoses(2, 1); len(got) != 1 {
		t.Fatalf("recorded %+v", got)
	}
	stop()
	if err := <-held; !errors.Is(err, context.Canceled) {
		t.Fatalf("the held AddDiagnosis: %v", err)
	}
}
