// SPDX-License-Identifier: MIT

package rpc

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-profinet"
)

// TestRetransmissionWithoutRoom: a retransmission that finds no room at
// the port is a lost frame; a first send that fails is reported, and so is
// another error of a retransmission.
func TestRetransmissionWithoutRoom(t *testing.T) {
	broken := errors.New("broken")
	for _, c := range []struct {
		name string
		fail func(n int32) error
		want error
	}{
		{"timer", func(n int32) error {
			if n == 2 {
				return profinet.ErrTimeout
			}
			return nil
		}, nil},
		{"first", func(int32) error { return profinet.ErrTimeout }, profinet.ErrTimeout},
		{"broken", func(n int32) error {
			if n == 2 {
				return broken
			}
			return nil
		}, broken},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := newMemNet()
			srv, conn := n.listen("server"), n.listen("client")
			defer func() { _ = srv.Close() }()
			var sent atomic.Int32
			conn.setWriteErr(func([]byte) error { return c.fail(sent.Add(1)) })
			cl := NewClient(conn, true, ClientOptions{Retransmit: 20 * time.Millisecond, Timeout: 5 * time.Second})
			defer func() { _ = cl.Close() }()
			// The server appears with the third transmission.
			go func() {
				for {
					h, _, from, ok := srv.recv(5 * time.Second)
					if !ok {
						return
					}
					if sent.Load() < 3 {
						continue
					}
					r := h
					r.Type, r.Flags1 = TypeResponse, 0
					srv.sendPkt(from, r, []byte("ok"))
					return
				}
			}()
			start := time.Now()
			_, err := cl.Do(context.Background(), srv.LocalAddr(), Call{Iface: testIface, IfaceVersion: 1, Idempotent: true})
			if !errors.Is(err, c.want) || time.Since(start) > 4*time.Second {
				t.Errorf("%v after %s", err, time.Since(start))
			}
			if c.want == nil && sent.Load() < 3 {
				t.Errorf("%d transmissions", sent.Load())
			}
		})
	}
}
