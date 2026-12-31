// SPDX-License-Identifier: MIT

package controller

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/otfabric/go-profinet/pnio"
	"github.com/otfabric/go-profinet/rpc"
)

// TestParametersOfAForeignSubmodule: the parameters of a submodule that
// another controller owns are not written at the startup.
func TestParametersOfAForeignSubmodule(t *testing.T) {
	n := newNet(t)
	f := n.fake("fake")
	var written []pnio.Index
	f.set(func(f *fakeDev) {
		f.raw = func(op pnio.OpNum, blocks []byte) []byte {
			if op != pnio.OpWrite {
				return nil
			}
			blk, _, err := pnio.ReadBlock(blocks)
			if err != nil {
				t.Error(err)
				return nil
			}
			q, err := pnio.DecodeWriteReq(blk)
			if err != nil {
				t.Error(err)
				return nil
			}
			f.mu.Lock()
			written = append(written, q.Index)
			f.mu.Unlock()
			return pnio.AppendNDRResponse(nil, order, pnio.Status{}, pnio.DefaultArgsMaximum, (&pnio.WriteRes{Index: q.Index}).Append(nil))
		}
	})
	c, _ := n.controller()
	d := &Device{c: c, cfg: DeviceConfig{StationName: "fake", Model: testModel(), RPCTimeout: 5 * time.Second, Parameters: []Parameter{
		{Slot: 1, Subslot: 1, Index: 0x11, Data: []byte{1}},
		{Slot: 2, Subslot: 1, Index: 0x21, Data: []byte{2}},
	}}}
	a := &arState{uuid: rpc.NewRandomUUID(), proper: map[subKey]bool{{2, 1}: true}, records: NewRecordClient(c.RPC(), devAddr(), pnio.ObjectUUID(1, 2, 3))}
	if err := d.parameterize(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.Equal(written, []pnio.Index{0x21}) {
		t.Errorf("written %v", written)
	}
}
