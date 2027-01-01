// SPDX-License-Identifier: MIT

package controller

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-profinet/alarm"
	"github.com/otfabric/go-profinet/pnio"
)

// TestReleasedAlarmWhileParameterizing: a submodule may be handed over
// while the startup parameters are still being written.
func TestReleasedAlarmWhileParameterizing(t *testing.T) {
	n := newNet(t)
	c, cn := n.controller()
	f := n.fake("fake")
	plugs := make(chan pnio.ControlBlock, 64)
	// The device answers no Write before the alarms can start, so that the
	// parameterization cannot end first.
	begin := make(chan struct{})
	f.set(func(f *fakeDev) {
		f.control = func(cb pnio.ControlBlock) pnio.Status {
			if cb.Type == pnio.BlockPrmEndPlugReq {
				plugs <- cb
			}
			return pnio.Status{}
		}
	})
	f.set(func(f *fakeDev) {
		f.raw = func(op pnio.OpNum, blocks []byte) []byte {
			if op != pnio.OpWrite {
				return nil
			}
			<-begin
			blk, _, err := pnio.ReadBlock(blocks)
			if err != nil {
				return nil
			}
			q, err := pnio.DecodeWriteReq(blk)
			if err != nil {
				return nil
			}
			res := pnio.WriteRes{Seq: q.Seq, ARUUID: q.ARUUID, API: q.API, Slot: q.Slot, Subslot: q.Subslot, Index: q.Index, Length: q.Length}
			return pnio.AppendNDRResponse(nil, order, pnio.Status{}, 0, res.Append(nil))
		}
	})
	var prms []Parameter
	for i := range 300 {
		prms = append(prms, Parameter{Slot: 2, Subslot: 1, Index: pnio.Index(0x100 + i), Data: []byte{1, 2}})
	}
	cd, err := c.AddDevice(DeviceConfig{StationName: "fake", Model: testModel(), Parameters: prms, ReconnectMin: time.Hour, ReductionRatio: 512, DataHoldFactor: 0x1E00, RTATimeoutFactor: 10})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cd.Close() }()
	start := sync.OnceFunc(func() { close(begin) })
	defer start()
	req := <-f.requests
	waitState(t, cd, StateParameterizing, 5*time.Second)
	ep, err := f.am.Open(alarm.EndpointConfig{LocalRef: 0x77, RemoteRef: req.AlarmCR.LocalAlarmReference, RemoteMAC: cn.mux.HardwareAddr(), Timeout: time.Second, Retries: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()
	start()
	for i := range 20 {
		note := pnio.AlarmNotification{Type: pnio.AlarmReleased, Slot: 1, Subslot: 1, ModuleIdentNumber: 0x10, SubmoduleIdentNumber: 0x11, Specifier: uint16(i) & pnio.AlarmSpecSeqMask}
		if err := ep.Send(context.Background(), note.Append(nil)); err != nil {
			t.Fatalf("alarm %d: %v", i, err)
		}
		select {
		case cb := <-plugs:
			cb.Type, cb.Command = pnio.BlockAppReadyPlugReq, pnio.CmdApplicationReady
			if st, _, err := f.appReady(c, 34964, cb); err != nil || !st.OK() {
				t.Fatalf("ApplicationReady (plug): %s %v", st, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("no PrmEnd (plug)")
		}
	}
}

// TestProperSubmodulesByModule: the modules a ModuleDiffBlock names are
// looked up once each, those the model does not have included.
func TestProperSubmodulesByModule(t *testing.T) {
	d := &Device{cfg: DeviceConfig{Model: testModel()}}
	all := len(d.properSubmodules(nil))
	diff := &pnio.ModuleDiffBlock{APIs: []pnio.DiffAPI{{}}}
	for i := range 6000 {
		diff.APIs[0].Modules = append(diff.APIs[0].Modules, pnio.DiffModule{Slot: uint16(1000 + i), State: pnio.ModuleStateNoModule})
	}
	if got := len(d.properSubmodules(diff)); got != all {
		t.Fatalf("%d proper submodules, want %d", got, all)
	}
	// Every entry names the same module: it is taken out once.
	for i := range diff.APIs[0].Modules {
		diff.APIs[0].Modules[i].Slot = 1
	}
	if got := d.properSubmodules(diff); len(got) != all-1 || got[subKey{1, 1}] {
		t.Fatalf("proper submodules %v", got)
	}
}
