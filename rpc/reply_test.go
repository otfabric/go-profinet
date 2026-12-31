// SPDX-License-Identifier: MIT

package rpc

import (
	"context"
	"net"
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
		gone.sendPkt(s.LocalAddr(), ping, nil)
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
