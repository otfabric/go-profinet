// SPDX-License-Identifier: MIT

package controller

import (
	"context"
	"testing"
	"time"

	"github.com/otfabric/go-profinet/alarm"
	"github.com/otfabric/go-profinet/pnio"
	"github.com/otfabric/go-profinet/rpc"
)

// TestLateResponseAfterReconnect: what a device still sends for the AR
// before a reconnect (its ApplicationReady, an alarm) does not complete,
// reach or end the AR after it (contract test matrix, row L8). With system
// redundancy both ARs have the same ARUUID and only the session key tells
// them apart.
func TestLateResponseAfterReconnect(t *testing.T) {
	for _, tc := range []struct {
		name string
		sr   *SRSetting
	}{
		{"single", nil},
		{"system redundancy", &SRSetting{ARNumber: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newNet(t)
			c, cn := n.controller()
			f := n.fake("fake")
			alarms := make(chan AlarmEvent, 4)
			// A long data hold time: the fake sends no cyclic frames.
			cd, err := c.AddDevice(DeviceConfig{StationName: "fake", Model: testModel(), ReconnectMin: time.Millisecond, ReductionRatio: 512, DataHoldFactor: 0x1E00,
				ActivityTimeout: time.Minute, SystemRedundancy: tc.sr, OnAlarm: func(a AlarmEvent) { alarms <- a }})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cd.Close() }()
			request := func() *pnio.ConnectRequest {
				t.Helper()
				select {
				case r := <-f.requests:
					return r
				case <-time.After(10 * time.Second):
					t.Fatal("no Connect")
					return nil
				}
			}
			ready := func(r *pnio.ConnectRequest) pnio.ControlBlock {
				return pnio.ControlBlock{Type: pnio.BlockAppReadyReq, ARUUID: r.AR.ARUUID, SessionKey: r.AR.SessionKey, Command: pnio.CmdApplicationReady}
			}
			send := func(r *pnio.ConnectRequest, typ alarm.PDUType, varPart []byte) {
				t.Helper()
				p := alarm.PDU{FrameID: pnio.FrameIDAlarmLow, Dst: r.AlarmCR.LocalAlarmReference, Src: 0x77, Type: typ, Version: alarm.Version,
					AddFlags: alarm.WindowSize | alarm.FlagTACK, SendSeq: alarm.InitialSendSeq, AckSeq: alarm.InitialAckSeq, VarPart: varPart}
				if err := f.mux.Send(context.Background(), p.AppendEthernet(nil, cn.mux.HardwareAddr(), f.mux.HardwareAddr())); err != nil {
					t.Fatal(err)
				}
			}

			// The device aborts the first AR while the controller waits for
			// its ApplicationReady; the controller connects again.
			waitState(t, cd, StateWaitAppReady, 10*time.Second)
			old := request()
			abort := pnio.Status{Code: 0xCF, Decode: 0x81, Code1: 0xFD, Code2: 5}.Append(nil)
			send(old, alarm.PDUErr, abort)
			cur := request()
			waitState(t, cd, StateWaitAppReady, 10*time.Second)
			if same := cur.AR.ARUUID == old.AR.ARUUID; same != (tc.sr != nil) || cur.AR.SessionKey == old.AR.SessionKey {
				t.Fatalf("ARs %+v and %+v", old.AR, cur.AR)
			}

			// The late ApplicationReady is refused and completes nothing.
			if st, _, err := f.appReady(c, rpc.Port, ready(old)); err != nil || st.Code1 != pnio.Code1CMRPC || st.Code2 != pnio.CMRPCARUUIDUnknown {
				t.Fatalf("late ApplicationReady: %s %v", st, err)
			}
			// The late alarm and the late abort reach no AR.
			unknown := c.alarms.Unknown()
			note := pnio.AlarmNotification{Type: pnio.AlarmProcess, Slot: 1, Subslot: 1, ModuleIdentNumber: 0x10, SubmoduleIdentNumber: 0x11}
			send(old, alarm.PDUData, note.Append(nil))
			send(old, alarm.PDUErr, abort)
			eventually(t, 10*time.Second, "both late PDUs dropped", func() bool { return c.alarms.Unknown() == unknown+2 })
			// The state's error stays that of the first AR.
			if st, _ := cd.State(); st != StateWaitAppReady || len(f.requests) != 0 {
				t.Fatalf("state %s, %d more Connects after the late PDUs", st, len(f.requests))
			}
			if s := cd.Stats(); s.Alarms != 0 || len(alarms) != 0 {
				t.Fatalf("%d alarms, %d reported", s.Alarms, len(alarms))
			}

			// The AR's own ApplicationReady completes it.
			if st, _, err := f.appReady(c, rpc.Port, ready(cur)); err != nil || !st.OK() {
				t.Fatalf("ApplicationReady: %s %v", st, err)
			}
			waitState(t, cd, StateRunning, 10*time.Second)
		})
	}
}
