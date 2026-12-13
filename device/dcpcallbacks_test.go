// SPDX-License-Identifier: MIT

package device

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-profinet/dcp"
	"github.com/otfabric/go-profinet/ethernet"
	"github.com/otfabric/go-profinet/internal/guard"
)

// dcpHookHandler calls hook from the Handler methods a DCP Set calls.
type dcpHookHandler struct {
	NopHandler
	which string
	hook  func()
}

func (h *dcpHookHandler) on(m string) {
	if h.which == m {
		h.hook()
	}
}

func (h *dcpHookHandler) Signal() { h.on("Signal") }
func (h *dcpHookHandler) ResetToFactory(uint16) dcp.BlockError {
	h.on("ResetToFactory")
	return dcp.BlockErrorNone
}
func (h *dcpHookHandler) NameChanged(string, bool)    { h.on("NameChanged") }
func (h *dcpHookHandler) IPChanged(dcp.IPSuite, bool) { h.on("IPChanged") }

// dcpCallback is one application callback of a DCP Set: how it is
// configured and the Set that calls it.
type dcpCallback struct {
	name string
	// set sends the Set that calls the callback.
	set func(ctx context.Context, cli *dcp.Client, mac ethernet.MAC) error
}

var newSuite = suite("192.168.0.30")

func dcpCallbacks() []dcpCallback {
	setName := func(ctx context.Context, cli *dcp.Client, mac ethernet.MAC) error {
		return cli.SetName(ctx, mac, "renamed", false)
	}
	setIP := func(ctx context.Context, cli *dcp.Client, mac ethernet.MAC) error {
		return cli.SetIP(ctx, mac, newSuite, false)
	}
	return []dcpCallback{
		{"NameChanged", setName},
		{"IPChanged", setIP},
		{"Signal", func(ctx context.Context, cli *dcp.Client, mac ethernet.MAC) error { return cli.Signal(ctx, mac) }},
		{"ResetToFactory", func(ctx context.Context, cli *dcp.Client, mac ethernet.MAC) error {
			return cli.ResetToFactory(ctx, mac, dcp.ResetApplicationData)
		}},
		{"ApplyIP", setIP},
		{"SetDHCP", func(ctx context.Context, cli *dcp.Client, mac ethernet.MAC) error {
			return cli.SetDHCP(ctx, mac, dcp.DHCPControlParameter(dcp.DHCPControlOff), false)
		}},
		{"Authorize", setName},
	}
}

// dcpDevice starts a device whose callback c.name runs hook; set adjusts
// the configuration further.
func dcpDevice(n *tnet, c dcpCallback, hook func(), set func(*Config)) (*Device, ethernet.MAC) {
	h := &dcpHookHandler{which: c.name, hook: hook}
	d, nd := n.device(h, func(cfg *Config) {
		switch c.name {
		case "ApplyIP":
			cfg.ApplyIP = func(dcp.IPSuite, bool) error { hook(); return nil }
		case "SetDHCP":
			cfg.SetDHCP = func(dcp.DHCPParameter, bool) dcp.BlockError { hook(); return dcp.BlockErrorNone }
		case "Authorize":
			cfg.DCPPolicy.Authorize = func(context.Context, dcp.SetRequest) error { hook(); return nil }
		}
		set(cfg)
	})
	return d, nd.mux.HardwareAddr()
}

// gate blocks the callbacks that wait on it, ignoring every
// cancellation, until it opens.
type gate struct {
	entered chan struct{}
	c       chan struct{}
	once    sync.Once
}

func newGate() *gate { return &gate{entered: make(chan struct{}, 8), c: make(chan struct{})} }

func (g *gate) wait() {
	g.entered <- struct{}{}
	<-g.c
}

func (g *gate) open() { g.once.Do(func() { close(g.c) }) }

func (g *gate) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-g.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the callback was not called")
	}
}

const closeBound = 300 * time.Millisecond

// closeMargin is what Close may take beyond CloseTimeout: the Logger's
// lane and the observations (one second each at most) and the teardown.
const closeMargin = 3 * time.Second

// TestDCPCallbackCallsClose: Close called from each application callback
// of a DCP Set returns within CloseTimeout and its margin (C4).
func TestDCPCallbackCallsClose(t *testing.T) {
	t.Parallel()
	for _, c := range dcpCallbacks() {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			n := newNet(t)
			var d *Device
			took := make(chan time.Duration, 1)
			d, mac := dcpDevice(n, c, func() {
				start := time.Now()
				_ = d.Close()
				took <- time.Since(start)
			}, func(cfg *Config) {
				cfg.CloseTimeout = closeBound
				cfg.DCPPolicy.SetTimeout = time.Minute
			})
			cli := n.dcpClient()
			_ = c.set(context.Background(), cli, mac)
			select {
			case got := <-took:
				if got > closeBound+closeMargin {
					t.Fatalf("Close from %s took %v", c.name, got)
				}
			case <-time.After(closeBound + 2*closeMargin):
				t.Fatalf("Close from %s did not return", c.name)
			}
		})
	}
}

// TestDCPCallbackCloseWhileBlocked: Close while each application callback
// of a DCP Set blocks, ignoring cancellation, returns within CloseTimeout
// and its margin; the callback is accounted as abandoned until it
// returns, and then nothing is left running (C11).
func TestDCPCallbackCloseWhileBlocked(t *testing.T) {
	t.Parallel()
	for _, c := range dcpCallbacks() {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			n := newNet(t)
			g := newGate()
			t.Cleanup(g.open)
			d, mac := dcpDevice(n, c, g.wait, func(cfg *Config) {
				cfg.CloseTimeout = closeBound
				cfg.DCPPolicy.SetTimeout = time.Minute
			})
			cli := n.dcpClient()
			done := make(chan error, 1)
			go func() { done <- c.set(context.Background(), cli, mac) }()
			g.waitEntered(t)
			start := time.Now()
			_ = d.Close()
			if took := time.Since(start); took > closeBound+closeMargin {
				t.Fatalf("Close while %s blocks took %v", c.name, took)
			}
			s := d.Stats()
			if s.Callbacks.Abandoned+s.DCP.Callbacks.Abandoned < 1 {
				t.Fatalf("the blocked %s is not accounted: %+v %+v", c.name, s.Callbacks, s.DCP.Callbacks)
			}
			// A Set whose notification (NameChanged, IPChanged, Signal) was
			// abandoned may be answered as carried out: its effect is.
			if err := <-done; err != nil {
				t.Logf("the Set calling the blocked %s: %v", c.name, err)
			}
			g.open()
			eventually(t, 5*time.Second, "the abandoned callback to return", func() bool {
				s := d.Stats()
				return s.Callbacks.Running == 0 && s.DCP.Callbacks.Running == 0
			})
		})
	}
}

// TestDCPCallbackDeadline: a callback of a DCP Set that blocks past the
// Set's deadline does not keep the requester waiting: the Set is answered
// "SET not possible" at the deadline, never as carried out (C7); Get is
// answered meanwhile (C1); further Sets are refused with "resource error"
// while the abandoned callback runs (C5), and accepted once it returned.
func TestDCPCallbackDeadline(t *testing.T) {
	t.Parallel()
	const deadline = 200 * time.Millisecond
	for _, c := range dcpCallbacks() {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			n := newNet(t)
			g := newGate()
			t.Cleanup(g.open)
			d, mac := dcpDevice(n, c, g.wait, func(cfg *Config) { cfg.DCPPolicy.SetTimeout = deadline })
			cli := n.dcpClient()
			ctx := context.Background()
			start := time.Now()
			var se *dcp.SetError
			if err := c.set(ctx, cli, mac); !errors.As(err, &se) || se.Code != dcp.BlockErrorSetNotPossible {
				t.Fatalf("Set calling the blocked %s: %v", c.name, err)
			}
			if took := time.Since(start); took > deadline+time.Second {
				t.Fatalf("answered after %v", took)
			}
			g.waitEntered(t)
			if s := d.Stats(); s.DCP.TimedOut != 1 {
				t.Fatalf("timed out %d", s.DCP.TimedOut)
			}
			// The device stopped waiting for it at the deadline too: Close
			// would not wait for it.
			eventually(t, 5*time.Second, "the callback to be abandoned", func() bool {
				s := d.Stats()
				return s.Callbacks.Abandoned+s.DCP.Callbacks.Abandoned == 1 && s.Callbacks.Running == s.Callbacks.Abandoned
			})
			// C1.
			if _, err := cli.GetIdentity(ctx, mac); err != nil {
				t.Fatalf("Get while %s blocks: %v", c.name, err)
			}
			// C5.
			if err := cli.Signal(ctx, mac); !errors.As(err, &se) || se.Code != dcp.BlockErrorResource {
				t.Fatalf("Set while the abandoned %s runs: %v", c.name, err)
			}
			g.open()
			eventually(t, 5*time.Second, "the abandoned callback to return", func() bool {
				s := d.Stats()
				return s.Callbacks.Running == 0 && s.DCP.Callbacks.Running == 0
			})
			// C7: a late allow or effect is not applied as a success.
			switch c.name {
			case "Authorize":
				if d.StationName() == "renamed" {
					t.Fatal("a late allow renamed the device")
				}
			case "ApplyIP":
				if d.IP() == newSuite {
					t.Fatal("a late ApplyIP recorded the address")
				}
			case "SetDHCP":
				id := dcp.Identity{DHCP: d.DHCP()}
				if p, ok := id.DHCPOption(dcp.DHCPOptControl); ok && p.Data[0] == dcp.DHCPControlOff {
					t.Fatal("a late SetDHCP recorded the option")
				}
			}
			if err := cli.Signal(ctx, mac); err != nil {
				t.Fatalf("Set after the abandoned %s returned: %v", c.name, err)
			}
		})
	}
}

// TestDCPConfigCallbackFails: a Config.ApplyIP or SetDHCP that panics or
// ends its goroutine refuses the Set with "SET not possible", and the
// device goes on answering and carrying out Sets (C10).
func TestDCPConfigCallbackFails(t *testing.T) {
	fails := map[string]func(){
		"panic":  func() { panic("callback fails") },
		"goexit": runtime.Goexit,
	}
	for _, c := range dcpCallbacks() {
		if c.name != "ApplyIP" && c.name != "SetDHCP" {
			continue
		}
		for kind, fail := range fails {
			t.Run(c.name+"/"+kind, func(t *testing.T) {
				n := newNet(t)
				d, mac := dcpDevice(n, c, fail, func(*Config) {})
				cli := n.dcpClient()
				ctx := context.Background()
				var se *dcp.SetError
				if err := c.set(ctx, cli, mac); !errors.As(err, &se) || se.Code != dcp.BlockErrorSetNotPossible {
					t.Fatalf("Set: %v", err)
				}
				if err := cli.Signal(ctx, mac); err != nil {
					t.Fatalf("Set afterwards: %v", err)
				}
				if s := d.Stats(); s.Callbacks.Running != 0 {
					t.Fatalf("callbacks %+v", s.Callbacks)
				}
			})
		}
	}
}

// TestDCPEffectLateResult: a DCP Set callback that returns as its Set's
// context ends is late, never a success, so that the station applies
// nothing the responder answered as not carried out (C7).
func TestDCPEffectLateResult(t *testing.T) {
	x := guard.NewExec()
	t.Cleanup(x.Stop)
	fx := &dcpEffects{x: x, bound: time.Minute}
	for range 200 {
		ctx, cancel := context.WithCancel(context.Background())
		fx.set.Store(&ctx)
		err := guardApplyIP(fx, func(dcp.IPSuite, bool) error { cancel(); return nil })(dcp.IPSuite{}, false)
		fx.set.Store(nil)
		if !errors.Is(err, errDCPLate) && !errors.Is(err, guard.ErrAbandoned) {
			t.Fatalf("a result at the Set's end: %v", err)
		}
		eventually(t, 5*time.Second, "the callback to return", func() bool { return !fx.busy() })
	}
}
