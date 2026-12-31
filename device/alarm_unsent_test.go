// SPDX-License-Identifier: MIT

package device

import (
	"context"
	"encoding/binary"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-profinet"
	"github.com/otfabric/go-profinet/alarm"
	"github.com/otfabric/go-profinet/dcp"
	"github.com/otfabric/go-profinet/l2"
	"github.com/otfabric/go-profinet/pnio"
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

// TestReleasedAlarmWithoutRoom: the alarm that tells a controller a
// submodule is now its own goes again when it finds no room at the port;
// when none of its transmissions does, the AR ends.
func TestReleasedAlarmWithoutRoom(t *testing.T) {
	for _, c := range []struct {
		name string
		full int32
	}{{"some", 2}, {"none", 1 << 30}} {
		t.Run(c.name, func(t *testing.T) {
			n := newNet(t)
			p := &fullPort{}
			n.wrap = func(q l2.Port) l2.Port { p.Port = q; return p }
			d, _ := n.device(nil)
			n.wrap = nil
			pa := n.peer(d, "192.168.0.2", true)
			reqA := pa.ioCAR()
			pa.establish(reqA)
			pb := n.peer(d, "192.168.0.3", true)
			reqB := pb.ioCAR()
			reqB.AlarmCR.RTATimeoutFactor, reqB.AlarmCR.RTARetries = 1, 3
			respB, err := pb.connect(reqB)
			if err != nil {
				t.Fatal(err)
			}
			released := make(chan struct{}, 16)
			pb.openAlarms(reqB, respB, func(_ bool, nt pnio.AlarmNotification, ep *alarm.Endpoint) {
				if nt.Type == pnio.AlarmReleased {
					released <- struct{}{}
				}
				ack := pnio.AckFor(&nt, pnio.Status{})
				go func() { _ = ep.Send(context.Background(), ack.Append(nil)) }()
			})
			if err := pb.prmEnd(reqB); err != nil {
				t.Fatal(err)
			}
			waitAR(t, d, reqB.AR.ARUUID, ARStateData)
			p.full.Store(c.full)
			if err := pa.release(reqA); err != nil {
				t.Fatal(err)
			}
			if c.name == "none" {
				eventually(t, 5*time.Second, "the end of the AR", func() bool { return len(d.ARs()) == 0 })
				return
			}
			select {
			case <-released:
			case <-time.After(5 * time.Second):
				t.Fatal("no Released alarm")
			}
			if len(d.ARs()) != 1 {
				t.Error("the AR ended")
			}
		})
	}
}

// TestAlarmWithoutRoomEnds: an alarm that waits for room waits no longer
// than its caller and its AR.
func TestAlarmWithoutRoomEnds(t *testing.T) {
	n := newNet(t)
	p := &fullPort{}
	n.wrap = func(q l2.Port) l2.Port { p.Port = q; return p }
	d, _ := n.device(nil)
	n.wrap = nil
	pa := n.peer(d, "192.168.0.2", true)
	req := pa.ioCAR()
	req.AlarmCR.RTATimeoutFactor = 100
	pa.establish(req)
	const many = 1 << 30
	send := func(ctx context.Context) error {
		return d.SendAlarm(ctx, Alarm{Type: pnio.AlarmProcess, Slot: 1, Subslot: 1})
	}
	p.full.Store(many)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- send(ctx) }()
	eventually(t, 5*time.Second, "a refused alarm", func() bool { return p.full.Load() < many })
	cancel()
	if err := <-done; !errors.Is(err, profinet.ErrResourceExhausted) {
		t.Errorf("cancelled: %v", err)
	}
	p.full.Store(many)
	go func() { done <- send(context.Background()) }()
	eventually(t, 5*time.Second, "a refused alarm", func() bool { return p.full.Load() < many })
	start := time.Now()
	if err := d.AbortAR(req.AR.ARUUID); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, profinet.ErrAborted) || time.Since(start) > 5*time.Second {
		t.Errorf("aborted: %v after %s", err, time.Since(start))
	}
}

// TestConnectAcrossASetIP: a Connect that came to the address before a Set
// is not established after it.
func TestConnectAcrossASetIP(t *testing.T) {
	for _, addr := range []string{"192.168.0.77", devIP} {
		n := newNet(t)
		var d *Device
		code := dcp.BlockErrorNone
		d, _ = n.device(nil, func(c *Config) {
			c.ApplyIP = func(dcp.IPSuite, bool) error { return nil }
			c.Authorize = func(_ context.Context, r Request) error {
				if r.Op == OpConnect {
					code = (station{d}).SetIP(suite(addr), false)
				}
				return nil
			}
		})
		p := n.peer(d, "192.168.0.2", true)
		_, err := p.connect(p.ioCAR())
		if code != dcp.BlockErrorNone {
			t.Fatalf("Set: %v", code)
		}
		if changed := addr != devIP; changed != (err != nil) || changed != (len(d.ARs()) == 0) {
			t.Errorf("%s: %v, %d ARs", addr, err, len(d.ARs()))
		}
	}
}
