// SPDX-License-Identifier: MIT

package controller

import (
	"context"
	"encoding/binary"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-profinet"
	"github.com/otfabric/go-profinet/device"
	"github.com/otfabric/go-profinet/l2"
	"github.com/otfabric/go-profinet/pnio"
	"github.com/otfabric/go-profinet/rpc"
)

// fullPort has no room for the next full alarm DATA frames.
type fullPort struct {
	l2.Port
	full atomic.Int32
}

func (p *fullPort) WriteFrame(ctx context.Context, b []byte) error {
	off := 12
	if binary.BigEndian.Uint16(b[off:]) == 0x8100 {
		off += 4
	}
	// EtherType, FrameID, the two references, then the PDU type.
	if binary.BigEndian.Uint16(b[off:]) == 0x8892 && binary.BigEndian.Uint16(b[off+2:]) == pnio.FrameIDAlarmLow && b[off+8]&0xF == 1 && p.full.Add(-1) >= 0 {
		return profinet.ErrTimeout
	}
	return p.Port.WriteFrame(ctx, b)
}

// TestAlarmAckWithoutRoom: an acknowledgement that finds no room at the
// port goes again; the AR stays.
func TestAlarmAckWithoutRoom(t *testing.T) {
	n := newNet(t)
	p := &fullPort{}
	n.wrap = func(q l2.Port) l2.Port { p.Port = q; return p }
	c, _ := n.controller()
	n.wrap = nil
	dev, _ := n.device(devIP)
	cd, err := c.AddDevice(DeviceConfig{StationName: "dut", Model: testModel(), DataHoldFactor: 100})
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, cd, StateRunning, 10*time.Second)
	eventually(t, 5*time.Second, "device AR in Data", func() bool {
		ars := dev.ARs()
		return len(ars) == 1 && ars[0].State == device.ARStateData
	})
	uuid := cd.ARUUID()
	p.full.Store(2)
	if err := dev.AddDiagnosis(context.Background(), 1, 1, pnio.DiagnosisItem{ChannelNumber: 1, ErrorType: pnio.ChannelErrLineBreak}); err != nil {
		t.Fatal(err)
	}
	if left := p.full.Load(); left > 0 {
		t.Fatalf("%d acknowledgements found room", left)
	}
	if st, err := cd.State(); st != StateRunning || cd.ARUUID() != uuid {
		t.Fatalf("state %s, %v", st, err)
	}
}

// TestAlarmAckNeverSent: the device waits for the acknowledgement without a
// timer, so an AR whose acknowledgement never finds room ends.
func TestAlarmAckNeverSent(t *testing.T) {
	n := newNet(t)
	p := &fullPort{}
	n.wrap = func(q l2.Port) l2.Port { p.Port = q; return p }
	c, _ := n.controller()
	n.wrap = nil
	dev, _ := n.device(devIP)
	cd, err := c.AddDevice(DeviceConfig{StationName: "dut", Model: testModel(), DataHoldFactor: 100, RTATimeoutFactor: 1, RTARetries: 3})
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, cd, StateRunning, 10*time.Second)
	eventually(t, 5*time.Second, "device AR in Data", func() bool {
		ars := dev.ARs()
		return len(ars) == 1 && ars[0].State == device.ARStateData
	})
	uuid := cd.ARUUID()
	p.full.Store(4) // the acknowledgement and its three repeats
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = dev.AddDiagnosis(ctx, 1, 1, pnio.DiagnosisItem{ChannelNumber: 1, ErrorType: pnio.ChannelErrLineBreak})
	eventually(t, 10*time.Second, "another AR", func() bool { st, _ := cd.State(); return st == StateRunning && cd.ARUUID() != uuid })
}

// TestAlarmAckEndsWithTheAR: an acknowledgement that waits for room waits no
// longer than its AR and its controller.
func TestAlarmAckEndsWithTheAR(t *testing.T) {
	for _, end := range []string{"AR", "controller", "device"} {
		t.Run(end, func(t *testing.T) {
			n := newNet(t)
			p := &fullPort{}
			n.wrap = func(q l2.Port) l2.Port { p.Port = q; return p }
			c, _ := n.controller()
			n.wrap = nil
			dev, _ := n.device(devIP)
			cd, err := c.AddDevice(DeviceConfig{StationName: "dut", Model: testModel(), DataHoldFactor: 100, RTATimeoutFactor: 100})
			if err != nil {
				t.Fatal(err)
			}
			waitState(t, cd, StateRunning, 10*time.Second)
			eventually(t, 5*time.Second, "device AR in Data", func() bool {
				ars := dev.ARs()
				return len(ars) == 1 && ars[0].State == device.ARStateData
			})
			cd.mu.Lock()
			a := cd.ar
			cd.mu.Unlock()
			const many = 1 << 30
			p.full.Store(many)
			an := pnio.AlarmNotification{Type: pnio.AlarmProcess, Slot: 1, Subslot: 1}
			done := make(chan struct{})
			go func() { defer close(done); cd.alarmData(a, false, an.Append(nil)) }()
			eventually(t, 5*time.Second, "a refused acknowledgement", func() bool { return p.full.Load() < many })
			start := time.Now()
			switch end {
			case "AR":
				a.fail(errors.New("ended by the test"))
			case "controller":
				c.cancel()
			case "device":
				_ = cd.Close()
			}
			<-done
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("the acknowledgement ended after %s", d)
			}
		})
	}
}

// TestWriteMultipleLosesTheAR: a device that no longer knows the AR may say
// so in the one result of the whole write only.
func TestWriteMultipleLosesTheAR(t *testing.T) {
	n := newNet(t)
	f := n.fake("fake")
	unknown := pnio.Status{Code: 0xDF, Decode: pnio.DecodePNIO, Code1: pnio.Code1CMRPC, Code2: pnio.CMRPCARUUIDUnknown}
	f.set(func(f *fakeDev) {
		f.raw = func(op pnio.OpNum, _ []byte) []byte {
			if op != pnio.OpWrite {
				return nil
			}
			return pnio.AppendNDRResponse(nil, order, pnio.Status{}, pnio.DefaultArgsMaximum, (&pnio.WriteRes{Index: pnio.IndexWriteMultiple, Status: unknown}).Append(nil))
		}
	})
	c, _ := n.controller()
	rc := NewRecordClient(c.RPC(), devAddr(), pnio.ObjectUUID(1, 2, 3))
	items := []WriteItem{{Record: Record{Index: 0x10}, Data: []byte{1}}, {Record: Record{Index: 0x11}, Data: []byte{1}}}
	out, err := rc.WriteMultiple(context.Background(), rpc.NewRandomUUID(), items)
	var se *pnio.StatusError
	if !errors.As(err, &se) || se.Status != unknown || len(out) != 1 {
		t.Fatalf("%v, %v", out, err)
	}
	// That is what Device.WriteMultiple ends the AR for.
	d := &Device{c: c, cfg: DeviceConfig{StationName: "fake"}}
	a := &arState{failed: make(chan error, 1)}
	if err := d.lost(a, err); !errors.Is(err, profinet.ErrAborted) || len(a.failed) != 1 {
		t.Fatalf("%v", err)
	}
}

// TestWriteMultipleOneRefusedItem: the header accepts the write and one of
// two items is answered: that is no refusal of the whole.
func TestWriteMultipleOneRefusedItem(t *testing.T) {
	n := newNet(t)
	f := n.fake("fake")
	refused := pnio.Status{Code: 0xDF, Decode: pnio.DecodePNIORW, Code1: pnio.RWInvalidIndex}
	f.set(func(f *fakeDev) {
		f.raw = func(op pnio.OpNum, _ []byte) []byte {
			if op != pnio.OpWrite {
				return nil
			}
			b := (&pnio.WriteRes{Index: pnio.IndexWriteMultiple}).Append(nil)
			return pnio.AppendNDRResponse(nil, order, pnio.Status{}, pnio.DefaultArgsMaximum, (&pnio.WriteRes{Index: 0x10, Status: refused}).Append(b))
		}
	})
	c, _ := n.controller()
	rc := NewRecordClient(c.RPC(), devAddr(), pnio.ObjectUUID(1, 2, 3))
	items := []WriteItem{{Record: Record{Index: 0x10}, Data: []byte{1}}, {Record: Record{Index: 0x11}, Data: []byte{1}}}
	out, err := rc.WriteMultiple(context.Background(), rpc.NewRandomUUID(), items)
	if !errors.Is(err, profinet.ErrMalformed) || len(out) != 1 || out[0] != refused {
		t.Errorf("%v, %v", out, err)
	}
}
