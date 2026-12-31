// SPDX-License-Identifier: MIT

package rpc

import (
	"context"
	"testing"
	"time"
)

// TestNoCallResendsOnce: however many NOCALLs a server sends, the client
// sends the request again once until its next retransmission.
func TestNoCallResendsOnce(t *testing.T) {
	c, _, peer := clientEnv(t, ClientOptions{Retransmit: time.Minute, Timeout: 5 * time.Second})
	ch := doAsync(c, context.Background(), peer.LocalAddr(), Call{Iface: testIface})
	req, _, from := expect(t, peer, TypeRequest)
	for range 20 {
		peer.sendPkt(from, respond(req, TypeNoCall), nil)
	}
	expect(t, peer, TypeRequest)
	if h, _, _, ok := peer.recv(200 * time.Millisecond); ok {
		t.Fatalf("a second %s after the NOCALLs", h.Type)
	}
	peer.sendPkt(from, respond(req, TypeResponse), []byte{1})
	if r := wait(t, ch); r.err != nil {
		t.Fatal(r.err)
	}
}

// TestNoCallAfterRetransmit: a retransmission lets the next NOCALL count
// again.
func TestNoCallAfterRetransmit(t *testing.T) {
	c, _, peer := clientEnv(t, ClientOptions{Retransmit: 300 * time.Millisecond, Timeout: 5 * time.Second})
	ch := doAsync(c, context.Background(), peer.LocalAddr(), Call{Iface: testIface})
	req, _, from := expect(t, peer, TypeRequest)
	peer.sendPkt(from, respond(req, TypeNoCall), nil)
	expect(t, peer, TypeRequest) // for the NOCALL
	expect(t, peer, TypeRequest) // the retransmission
	peer.sendPkt(from, respond(req, TypeNoCall), nil)
	start := time.Now()
	expect(t, peer, TypeRequest)
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Fatalf("resent after %s, not for the NOCALL", d)
	}
	peer.sendPkt(from, respond(req, TypeResponse), []byte{1})
	if r := wait(t, ch); r.err != nil {
		t.Fatal(r.err)
	}
}
