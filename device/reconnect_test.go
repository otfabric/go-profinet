package device

import (
	"context"
	"testing"
	"time"

	"github.com/otfabric/go-profinet/pnio"
)

// A Release is answered before the AR has gone. A Connect that follows at
// once waits for it, also when the device serves one AR and when the
// application decides about the Connect.
func TestConnectRightAfterRelease(t *testing.T) {
	for _, tc := range []struct {
		name      string
		maxARs    int
		authorize bool
		first     func(p *peer) *pnio.ConnectRequest
		next      func(p *peer) *pnio.ConnectRequest
	}{
		{"one AR, IOSAR then IOCAR", 1, false, (*peer).ioSAR, (*peer).ioCAR},
		{"one AR, IOCAR then IOSAR", 1, false, (*peer).ioCAR, (*peer).ioSAR},
		{"two ARs, authorized", 2, true, (*peer).ioCAR, (*peer).ioCAR},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newNet(t)
			d, _ := n.device(nil, func(c *Config) {
				c.Model.Capabilities.MaxARs = tc.maxARs
				if tc.authorize {
					c.Authorize = func(context.Context, Request) error {
						time.Sleep(60 * time.Millisecond)
						return nil
					}
				}
			})
			d.teardownHook = func(*ar) { time.Sleep(30 * time.Millisecond) }
			p := n.peer(d, "192.168.0.2", true)
			for range 3 {
				first := tc.first(p)
				if _, err := p.connect(first); err != nil {
					t.Fatalf("first: %v", err)
				}
				if err := p.release(first); err != nil {
					t.Fatal(err)
				}
				second := tc.next(p)
				if _, err := p.connect(second); err != nil {
					t.Fatalf("right after the release: %v", err)
				}
				if err := p.release(second); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// The wait for an ending AR has a bound, and ends with the context.
func TestConnectWaitForEndingARIsBounded(t *testing.T) {
	n := newNet(t)
	d, _ := n.device(nil, func(c *Config) { c.Model.Capabilities.MaxARs = 1 })
	hold := make(chan struct{})
	d.teardownHook = func(*ar) { <-hold }
	defer close(hold)
	p := n.peer(d, "192.168.0.2", true)
	first := p.ioCAR()
	if _, err := p.connect(first); err != nil {
		t.Fatal(err)
	}
	if err := p.release(first); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := p.connect(p.ioSAR())
	wantStatus(t, err, pnio.Code1CMRPC, pnio.CMRPCOutOfARs)
	if took := time.Since(start); took < endingWait {
		t.Errorf("refused after %v, want a wait of %v", took, endingWait)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start = time.Now()
	d.awaitEnding(ctx, &p.ioSAR().AR)
	if took := time.Since(start); took >= endingWait {
		t.Errorf("a cancelled context: %v", took)
	}
}
