// SPDX-License-Identifier: MIT

package rpc

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"
)

// slowPeer is a socket whose WriteTo to one address waits, as a socket
// does for the hardware address of a station that does not answer.
type slowPeer struct {
	*memConn
	slow string
	wait chan struct{}
}

func (c slowPeer) WriteTo(b []byte, a net.Addr) (int, error) {
	if a.String() == c.slow {
		<-c.wait
	}
	return c.memConn.WriteTo(b, a)
}

// TestReplyDoesNotHoldTheReader: requests are served while replies to a
// peer that cannot be reached wait, and those are bounded.
func TestReplyDoesNotHoldTheReader(t *testing.T) {
	n := newMemNet()
	gone, peer := n.listen("gone"), n.listen("peer")
	defer func() { _ = gone.Close(); _ = peer.Close() }()
	sc := slowPeer{memConn: n.listen("server"), slow: gone.LocalAddr().String(), wait: make(chan struct{})}
	s := NewServer(sc, true, ServerOptions{})
	s.Register(testIface, 1, HandlerFunc(func(context.Context, *Request) ([]byte, error) { return []byte("ok"), nil }))
	ping := reqHeader(NewRandomUUID(), 1)
	ping.Type = TypePing
	const pings = 3 * maxReplies
	for i := range pings {
		if i%2 == 0 {
			gone.sendPkt(s.LocalAddr(), ping, nil)
		} else {
			// A request for an interface the server does not have.
			h := reqHeader(NewRandomUUID(), 1)
			h.Iface[0]++
			gone.sendPkt(s.LocalAddr(), h, nil)
		}
		if i < maxReplies {
			waitFor(t, "the reply", func() bool { return len(s.replies) == i+1 })
		}
	}
	start := time.Now()
	peer.sendPkt(s.LocalAddr(), reqHeader(NewRandomUUID(), 1), nil)
	expect(t, peer, TypeResponse)
	if d := time.Since(start); d > time.Second {
		t.Errorf("a request was served after %s", d)
	}
	if got := len(s.replies); got != maxReplies {
		t.Errorf("%d replies wait, want %d", got, maxReplies)
	}
	close(sc.wait)
	waitFor(t, "the replies to end", func() bool { return len(s.replies) == 0 })
	if err := s.Close(); err != nil {
		t.Error(err)
	}
}

// TestSourceHost: the addresses of an IPv6 /64 are one source.
func TestSourceHost(t *testing.T) {
	udp := func(s string) net.Addr { return net.UDPAddrFromAddrPort(netip.MustParseAddrPort(s)) }
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"[2001:db8::1]:1", "[2001:db8::ffff:2]:2", true},
		{"[2001:db8::1]:1", "[2001:db8:0:1::1]:1", false},
		{"[fe80::1%1]:1", "[fe80::2%1]:1", true},
		{"192.0.2.1:1", "192.0.2.1:2", true},
		{"192.0.2.1:1", "192.0.2.2:1", false},
		{"[::ffff:192.0.2.1]:1", "192.0.2.1:2", true},
	} {
		if got := sourceHost(udp(c.a)) == sourceHost(udp(c.b)); got != c.same {
			t.Errorf("%s and %s: one source %v", c.a, c.b, got)
		}
	}
}
