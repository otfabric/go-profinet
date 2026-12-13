// SPDX-License-Identifier: MIT

package device

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/otfabric/go-profinet/pnio"
)

// TestStoreRecordHandoverBetweenCheckAndStore (C7, PN-8): a submodule
// changes hands while the write of its record is being stored: no other
// AR owns it when the check runs, and another AR claims it at that very
// moment. The check and the store are one step, so the write takes
// effect before the claim or not at all: the record never holds the
// written value only after the other AR owns the submodule.
func TestStoreRecordHandoverBetweenCheckAndStore(t *testing.T) {
	n := newNet(t)
	d, _ := n.device(newRecHandler())
	p := n.peer(d, "192.168.0.2", true)
	req := p.ioCAR()
	p.establish(req)
	d.mu.Lock()
	a := d.ars[req.AR.ARUUID]
	d.mu.Unlock()
	k := key{2, 1}
	q := pnio.WriteReq{Slot: k.slot, Subslot: k.subslot, Index: 0x0010}
	rk := recKey{k.slot, k.subslot, q.Index}
	// The submodule is free: another AR may claim it.
	d.imgMu.Lock()
	delete(d.owner, k)
	d.imgMu.Unlock()
	other := &ar{d: d, seq: 1 << 40, match: map[key]bool{k: true}}
	written := []byte{0xAB, 0xCD}
	var atClaim []byte
	claimed := make(chan struct{})
	d.storeRecordHook = func() {
		go func() {
			d.claimOwnership(other)
			d.mu.Lock()
			atClaim = append([]byte(nil), d.records[rk]...)
			d.mu.Unlock()
			close(claimed)
		}()
		// Long enough for the claim to complete if nothing holds it.
		select {
		case <-claimed:
		case <-time.After(100 * time.Millisecond):
		}
	}
	err := d.storeRecord(context.Background(), a, q, written)
	d.storeRecordHook = nil
	within(t, claimed, "the claim")
	if d.ownerOf(k.slot, k.subslot) != other {
		t.Fatal("the other AR does not own the submodule")
	}
	d.mu.Lock()
	final := append([]byte(nil), d.records[rk]...)
	d.mu.Unlock()
	stored := bytes.Equal(final, written)
	if stored != (err == nil) {
		t.Fatalf("err %v, record %x", err, final)
	}
	if stored && !bytes.Equal(atClaim, written) {
		t.Fatalf("the write was stored after the other AR claimed the submodule (record %x at the claim)", atClaim)
	}
}
