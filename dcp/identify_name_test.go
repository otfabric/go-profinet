// SPDX-License-Identifier: MIT

package dcp

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-profinet"
	"github.com/otfabric/go-profinet/ethernet"
	"github.com/otfabric/go-profinet/l2"
	"github.com/otfabric/go-profinet/vnet"
)

// TestIdentifyNameTakesOnlyTheName: a station that answers a name filter
// it does not match is not the one looked for, though it answers first.
func TestIdentifyNameTakesOnlyTheName(t *testing.T) {
	e := newEnv(t, 1)
	answer := func(ch chan response, src ethernet.MAC, name string) {
		id := Identity{NameOfStation: name, VendorID: 1, DeviceID: 2, Role: RoleIODevice}
		ch <- response{src: src, frame: Frame{Service: ServiceIdentify, Type: TypeResponseSuccess, Blocks: id.Blocks()}}
	}
	for _, right := range []bool{true, false} {
		ch := make(chan response, 2)
		answer(ch, ethernet.MAC{2, 0, 0, 0, 0, 1}, "another")
		if right {
			answer(ch, ethernet.MAC{2, 0, 0, 0, 0, 2}, "pump-7")
		}
		ids, err := e.client.collect(context.Background(), ch, time.After(50*time.Millisecond), 1, 10,
			func(id Identity) bool { return id.NameOfStation == "pump-7" })
		if err != nil || len(ids) != map[bool]int{true: 1, false: 0}[right] {
			t.Fatalf("%v %v", ids, err)
		}
		if right && ids[0].NameOfStation != "pump-7" {
			t.Fatalf("took %q", ids[0].NameOfStation)
		}
	}
	// The whole call: a station that answers every filter with another
	// name, before the one looked for answers.
	ep, err := e.net.NewEndpoint(vnet.EndpointConfig{MAC: ethernet.MAC{2, 0, 0, 0, 0, 0x66}})
	if err != nil {
		t.Fatal(err)
	}
	var right atomic.Bool
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); <-done }()
	go func() {
		defer close(done)
		buf := make([]byte, 1600)
		for {
			n, err := ep.ReadFrame(ctx, buf)
			if err != nil {
				return
			}
			in, err := ethernet.Decode(buf[:n])
			if err != nil {
				continue
			}
			req, err := Decode(in.Payload)
			if err != nil || req.Service != ServiceIdentify || !req.IsRequest() {
				continue
			}
			say := func(src ethernet.MAC, name string) {
				id := Identity{NameOfStation: name, VendorID: 1, DeviceID: 2, Role: RoleIODevice}
				f := Frame{FrameID: FrameIDIdentifyResponse, Service: ServiceIdentify, Type: TypeResponseSuccess, Xid: req.Xid, Blocks: id.Blocks()}
				hdr := ethernet.Frame{Dst: in.Src, Src: src, EtherType: ethernet.EtherTypeProfinet}
				b, err := f.AppendTo(hdr.AppendHeader(nil))
				if err == nil {
					_ = ep.WriteFrame(ctx, ethernet.Pad(b, 0))
				}
			}
			say(ep.HardwareAddr(), "another")
			if right.Load() {
				say(ethernet.MAC{2, 0, 0, 0, 0, 0x67}, "pump-7")
			}
		}
	}()
	if id, err := e.client.IdentifyName(ctx, "pump-7", 100*time.Millisecond); !errors.Is(err, profinet.ErrNotFound) {
		t.Fatalf("IdentifyName: %+v %v", id, err)
	}
	right.Store(true)
	if id, err := e.client.IdentifyName(ctx, "pump-7", 5*time.Second); err != nil || id.NameOfStation != "pump-7" {
		t.Fatalf("IdentifyName: %+v %v", id, err)
	}
}

// fullPort has no room for the next full frames.
type fullPort struct {
	l2.Port
	full atomic.Int32
}

func (p *fullPort) WriteFrame(ctx context.Context, b []byte) error {
	if p.full.Add(-1) >= 0 {
		return profinet.ErrTimeout
	}
	return p.Port.WriteFrame(ctx, b)
}

// TestGetWithoutRoom: a request that finds no room at the port goes again
// like one lost on the wire.
func TestGetWithoutRoom(t *testing.T) {
	e := newEnv(t, 1)
	ep, err := e.net.NewEndpoint(vnet.EndpointConfig{MAC: ethernet.MAC{2, 0, 0, 0, 0, 0x66}})
	if err != nil {
		t.Fatal(err)
	}
	p := &fullPort{Port: ep}
	m := l2.NewMux(p)
	defer func() { _ = m.Close() }()
	c, err := NewClient(m, ClientOptions{Timeout: 200 * time.Millisecond, Retries: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	p.full.Store(1)
	if bs, err := c.Get(context.Background(), e.macs[0], DeviceName); err != nil || len(bs) != 1 {
		t.Fatalf("%v %v", bs, err)
	}
	p.full.Store(2)
	if _, err := c.Get(context.Background(), e.macs[0], DeviceName); !errors.Is(err, profinet.ErrTimeout) {
		t.Fatalf("%v", err)
	}
}
