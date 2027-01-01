// SPDX-License-Identifier: MIT

package rpc

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"
)

// slowPeer is a socket whose WriteTo to some addresses waits, as a socket
// does for the hardware address of a station that does not answer.
type slowPeer struct {
	*memConn
	slow map[string]bool
	wait chan struct{}
}

func (c slowPeer) WriteTo(b []byte, a net.Addr) (int, error) {
	if c.slow[a.String()] {
		<-c.wait
	}
	return c.memConn.WriteTo(b, a)
}

// TestReplyDoesNotHoldTheReader: requests are served while replies to
// peers that cannot be reached wait. Those are bounded for each peer, so
// that one leaves room for the replies to others, and together.
func TestReplyDoesNotHoldTheReader(t *testing.T) {
	n := newMemNet()
	peer := n.listen("peer")
	defer func() { _ = peer.Close() }()
	sc := slowPeer{memConn: n.listen("server"), slow: map[string]bool{}, wait: make(chan struct{})}
	const hosts = maxReplies/maxSourceReplies + 1
	var gone []*memConn
	for i := range hosts {
		c := n.listen("gone" + string(rune('a'+i)))
		defer func() { _ = c.Close() }()
		sc.slow[c.LocalAddr().String()] = true
		gone = append(gone, c)
	}
	s := NewServer(sc, true, ServerOptions{})
	s.Register(testIface, 1, HandlerFunc(func(context.Context, *Request) ([]byte, error) { return []byte("ok"), nil }))
	// served waits for an answer of a handler: the reader took all that
	// was sent before.
	served := func() {
		t.Helper()
		start := time.Now()
		peer.sendPkt(s.LocalAddr(), reqHeader(NewRandomUUID(), 1), nil)
		expect(t, peer, TypeResponse)
		if d := time.Since(start); d > time.Second {
			t.Errorf("a request was served after %s", d)
		}
	}
	ping := reqHeader(NewRandomUUID(), 1)
	ping.Type = TypePing
	for i, c := range gone {
		for k := range 2 * maxSourceReplies {
			if k%2 == 0 {
				c.sendPkt(s.LocalAddr(), ping, nil)
				continue
			}
			// A request for an interface the server does not have.
			h := reqHeader(NewRandomUUID(), 1)
			h.Iface[0]++
			c.sendPkt(s.LocalAddr(), h, nil)
		}
		served()
		if got, want := len(s.replies), min((i+1)*maxSourceReplies, maxReplies); got != want {
			t.Fatalf("%d peers cannot be reached: %d replies wait, want %d", i+1, got, want)
		}
		if i == 0 {
			// The reader's own answer to another peer.
			peer.sendPkt(s.LocalAddr(), ping, nil)
			expect(t, peer, TypeNoCall)
			waitFor(t, "its place", func() bool { return len(s.replies) == maxSourceReplies })
		}
	}
	close(sc.wait)
	waitFor(t, "the replies to end", func() bool { return len(s.replies) == 0 })
	s.replyMu.Lock()
	left := len(s.replying)
	s.replyMu.Unlock()
	if left != 0 {
		t.Errorf("%d sources are still counted", left)
	}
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
