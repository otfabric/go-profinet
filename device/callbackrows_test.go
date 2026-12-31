// SPDX-License-Identifier: MIT

package device

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-profinet"
	"github.com/otfabric/go-profinet/dcp"
	"github.com/otfabric/go-profinet/ethernet"
	"github.com/otfabric/go-profinet/pnio"
	"github.com/otfabric/go-profinet/rpc"
	"github.com/otfabric/go-profinet/store"
)

// appIgnoreAbort is application code that blocks until gate closes,
// whatever its context or its AR's abort says.
func appIgnoreAbort(gate <-chan struct{}) { <-gate }

// TestPrmEndAbandonedAcrossARs (C6, C7): a PrmEnd that ignores its
// context is abandoned when its AR is aborted, and keeps its slot until
// it returns. ARs that come and go meanwhile start at most MaxARs PrmEnd
// calls: once every slot is held by an abandoned call, the next AR's
// PrmEnd is not called and the AR is aborted, as when PrmEnd fails. When
// the abandoned calls return nil, late, no ApplicationReady is sent for
// their ARs, the slots are free, and the next AR runs.
func TestPrmEndAbandonedAcrossARs(t *testing.T) {
	n := newNet(t)
	h := newRecHandler()
	gate := make(chan struct{})
	released := false
	release := func() {
		if !released {
			released = true
			close(gate)
		}
	}
	defer release()
	entered := make(chan rpc.UUID, 16)
	h.prmEnd = func(_ context.Context, ar ARInfo) error {
		entered <- ar.UUID
		appIgnoreAbort(gate)
		return nil
	}
	d, _ := n.device(h)
	maxARs := d.model.Capabilities.MaxARs
	p := n.peer(d, "192.168.0.2", true)
	generation := func() *pnio.ConnectRequest {
		t.Helper()
		req := p.ioCAR()
		if _, err := p.connect(req); err != nil {
			t.Fatal(err)
		}
		if err := p.prmEnd(req); err != nil {
			t.Fatal(err)
		}
		return req
	}
	for i := range maxARs {
		req := generation()
		select {
		case u := <-entered:
			if u != req.AR.ARUUID {
				t.Fatalf("PrmEnd of %s", u)
			}
		case <-time.After(failSafe):
			t.Fatalf("generation %d: PrmEnd was not called", i)
		}
		if err := d.AbortAR(req.AR.ARUUID); err != nil {
			t.Fatal(err)
		}
		h.waitReason(t, req.AR.ARUUID, pnio.AbortUser)
	}
	if s := d.Stats().Callbacks; s.Running != maxARs || s.Abandoned != maxARs {
		t.Fatalf("callbacks %+v, want %d abandoned PrmEnd calls", s, maxARs)
	}
	// Every slot is held: the next ARs' PrmEnd is not called.
	for range 3 {
		req := generation()
		h.waitReason(t, req.AR.ARUUID, pnio.AbortUser)
		select {
		case u := <-entered:
			t.Fatalf("PrmEnd of %s called while every slot is held", u)
		default:
		}
	}
	if s := d.Stats().Callbacks; s.Running != maxARs {
		t.Fatalf("callbacks %+v after more ARs, want still %d", s, maxARs)
	}
	release()
	eventually(t, failSafe, "the abandoned PrmEnd calls to return", func() bool { return d.Stats().Callbacks.Running == 0 })
	if c := p.readyCnt.Load(); c != 0 {
		t.Fatalf("%d ApplicationReady calls for ARs whose PrmEnd returned late", c)
	}
	if ars := d.ARs(); len(ars) != 0 {
		t.Fatalf("ARs after the late PrmEnd calls: %v", ars)
	}
	// The slots are free again.
	req := generation()
	<-entered
	waitAR(t, d, req.AR.ARUUID, ARStateData)
}

// TestAlarmAckAbandonedAcrossARs (C6): an AlarmAck that ignores its AR's
// abort is abandoned with it and keeps its slot until it returns. ARs
// that come and go meanwhile start at most 2 × MaxARs AlarmAck calls;
// beyond that the acknowledgement is not reported, and the alarm itself
// is still acknowledged to SendAlarm. Once the calls return, AlarmAck is
// called again.
func TestAlarmAckAbandonedAcrossARs(t *testing.T) {
	n := newNet(t)
	h := &blockHandler{site: "AlarmAck", entered: make(chan struct{}), gate: make(chan struct{})}
	acks := make(chan struct{}, 16)
	ah := &ackCounter{blockHandler: h, acks: acks}
	released := false
	release := func() {
		if !released {
			released = true
			close(h.gate)
		}
	}
	defer release()
	d, _ := n.device(ah)
	slots := 2 * d.model.Capabilities.MaxARs
	p := n.peer(d, "192.168.0.2", true)
	ctx, cancel := context.WithTimeout(context.Background(), failSafe)
	defer cancel()
	generation := func() *pnio.ConnectRequest {
		t.Helper()
		req := p.ioCAR()
		resp := p.establish(req)
		p.acknowledging(req, resp)
		if err := d.SendAlarm(ctx, Alarm{Type: pnio.AlarmProcess, Slot: 1, Subslot: 1}); err != nil {
			t.Fatalf("SendAlarm: %v", err)
		}
		return req
	}
	for i := range slots + 2 {
		req := generation()
		if i < slots {
			select {
			case <-acks:
			case <-time.After(failSafe):
				t.Fatalf("generation %d: AlarmAck was not called", i)
			}
		}
		if err := d.AbortAR(req.AR.ARUUID); err != nil {
			t.Fatal(err)
		}
		eventually(t, failSafe, "the AR's release", func() bool { _, ok := arState(d, req.AR.ARUUID); return !ok })
	}
	select {
	case <-acks:
		t.Fatal("AlarmAck called while every slot is held")
	default:
	}
	if s := d.Stats().Callbacks; s.Running != slots || s.Abandoned != slots {
		t.Fatalf("callbacks %+v, want %d abandoned AlarmAck calls", s, slots)
	}
	release()
	eventually(t, failSafe, "the abandoned AlarmAck calls to return", func() bool { return d.Stats().Callbacks.Running == 0 })
	generation()
	select {
	case <-acks:
	case <-time.After(failSafe):
		t.Fatal("AlarmAck was not called once the slots were free")
	}
}

// ackCounter reports each AlarmAck call on acks before blockHandler holds
// it.
type ackCounter struct {
	*blockHandler
	acks chan struct{}
}

func (h *ackCounter) AlarmAck(ar ARInfo, ack pnio.AlarmAck) {
	h.acks <- struct{}{}
	<-h.gate
}

// appCrossCalls is application code that calls the methods of the Device
// a callback is documented to be allowed to call, but AbortAR and Close
// (rows C2 and C4): it reports the first error of a method that reads or
// sets data. AddDiagnosis and RemoveDiagnosis send an alarm and wait for
// its acknowledgement; they are bounded by a short context, and only
// their return is asserted: called from AlarmAck, the acknowledgement
// waits for the alarm goroutine that waits for the callback, and they
// time out.
func appCrossCalls(d *Device) error {
	_ = d.Stats()
	_ = d.ARs()
	_ = d.StationName()
	_ = d.IP()
	_ = d.DHCP()
	_, _ = d.MRPStatus()
	_ = d.SystemRedundancy()
	_ = d.StoreError()
	_ = d.Diagnoses(1, 1)
	_ = d.RPCAddr()
	_ = d.ObjectUUID()
	if err := d.SetInput(1, 1, []byte{1, 2, 3, 4, 5, 6, 7, 8}, pnio.IOxSGood); err != nil {
		return err
	}
	_, _, _ = d.Output(2, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_ = d.AddDiagnosis(ctx, 1, 1, lineBreak(7))
	_ = d.RemoveDiagnosis(ctx, 1, 1, 7, pnio.ChannelErrLineBreak)
	return nil
}

// crossHandler runs at from the Handler method named site, once.
type crossHandler struct {
	*recHandler
	at func(site string)
}

func (h *crossHandler) ReadRecord(ctx context.Context, r RecordRequest) ([]byte, error) {
	h.at("ReadRecord")
	return []byte{1}, nil
}

func (h *crossHandler) WriteRecord(context.Context, RecordRequest, []byte) error {
	h.at("WriteRecord")
	return nil
}

func (h *crossHandler) PrmEnd(context.Context, ARInfo) error {
	h.at("PrmEnd")
	return nil
}

func (h *crossHandler) AlarmAck(ARInfo, pnio.AlarmAck) { h.at("AlarmAck") }

func (h *crossHandler) StateChanged(ar ARInfo, from, to ARState) {
	h.recHandler.StateChanged(ar, from, to)
	if to == ARStateData {
		h.at("StateChanged")
	}
}

// crossMetrics runs at from OnRecord.
type crossMetrics struct {
	profinet.NopMetrics
	at func(site string)
}

func (m crossMetrics) OnRecord(string, string, uint16, time.Duration, error) { m.at("Metrics") }

// crossStore runs at from Save.
type crossStore struct {
	*store.Memory
	at func(site string)
}

func (s crossStore) Save(ctx context.Context, key string, v []byte) error {
	s.at("Save")
	return s.Memory.Save(ctx, key, v)
}

// crossSite holds the callback of one site once: it calls the other
// APIs, reports the result and waits for the gate.
type crossSite struct {
	site    string
	d       atomic.Pointer[Device]
	once    sync.Once
	results chan error
	gate    chan struct{}
	opened  sync.Once
}

func newCrossSite(site string) *crossSite {
	return &crossSite{site: site, results: make(chan error, 1), gate: make(chan struct{})}
}

func (c *crossSite) at(site string) {
	if site != c.site {
		return
	}
	c.once.Do(func() {
		c.results <- appCrossCalls(c.d.Load())
		<-c.gate
	})
}

func (c *crossSite) open() { c.opened.Do(func() { close(c.gate) }) }

// check waits for the callback's calls, then calls the same methods from
// the test's goroutine while the callback still runs, each within the
// bound, and lets the callback go.
func (c *crossSite) check(t *testing.T) {
	t.Helper()
	select {
	case err := <-c.results:
		if err != nil {
			t.Fatalf("a call from %s: %v", c.site, err)
		}
	case <-time.After(failSafe):
		t.Fatalf("the calls from %s did not return", c.site)
	}
	other := make(chan error, 1)
	go func() { other <- appCrossCalls(c.d.Load()) }()
	select {
	case err := <-other:
		if err != nil {
			t.Fatalf("a call from another goroutine while %s runs: %v", c.site, err)
		}
	case <-time.After(failSafe):
		t.Fatalf("the calls from another goroutine while %s runs did not return", c.site)
	}
	c.open()
}

// TestCallbacksMayCallOtherAPIs (C3): each Handler method, Authorize,
// Events, Metrics and Store.Save may call the Device's other methods
// (data, diagnosis, statistics) while the operation that called it is in
// progress, and the same methods called from another goroutine meanwhile
// return: no device lock is held across a callback, and no method waits
// for one. The operation completes once the callback returns.
func TestCallbacksMayCallOtherAPIs(t *testing.T) {
	t.Parallel()
	for _, site := range []string{"ReadRecord", "WriteRecord", "PrmEnd", "AlarmAck", "StateChanged", "Authorize", "Events", "Metrics", "Save"} {
		t.Run(site, func(t *testing.T) {
			t.Parallel()
			n := newNet(t)
			c := newCrossSite(site)
			defer c.open()
			h := &crossHandler{recHandler: newRecHandler(), at: c.at}
			d, _ := n.device(h, func(cfg *Config) {
				cfg.Authorize = func(_ context.Context, r Request) error {
					if r.Op == OpRead {
						c.at("Authorize")
					}
					return nil
				}
				cfg.Events = func(e Event) {
					if e.Op == OpRead {
						c.at("Events")
					}
				}
				cfg.Metrics = crossMetrics{at: c.at}
				cfg.Store = crossStore{Memory: store.NewMemory(), at: c.at}
			})
			c.d.Store(d)
			p := n.peer(d, "192.168.0.2", true)
			req := p.ioCAR()
			ctx, cancel := context.WithTimeout(context.Background(), failSafe)
			defer cancel()
			done := make(chan struct{})
			switch site {
			case "PrmEnd", "StateChanged":
				go func() {
					defer close(done)
					p.establish(req)
				}()
			default:
				resp := p.establish(req)
				p.acknowledging(req, resp)
				go func() {
					defer close(done)
					switch site {
					case "AlarmAck":
						_ = d.SendAlarm(ctx, Alarm{Type: pnio.AlarmProcess, Slot: 1, Subslot: 1})
					case "WriteRecord":
						_ = p.rc.Write(ctx, req.AR.ARUUID, userRecord, []byte{1})
					case "Save":
						_ = d.writeIM(ctx, &ar{}, func(m *IMData) { m.IM1.TagFunction = "cross" })
					default:
						_, _ = p.rc.Read(ctx, req.AR.ARUUID, userRecord, 0)
					}
				}()
			}
			c.check(t)
			within(t, done, "the operation that ran "+site)
		})
	}
}

// TestDCPCallbacksMayCallOtherAPIs (C3): each application callback of a
// DCP Set (the Handler's, Config.ApplyIP and SetDHCP, DCPPolicy.Authorize
// and Audit) may call the Device's other methods while the Set is in
// progress, and the same methods called from another goroutine meanwhile
// return; the Set is answered once the callback returns.
func TestDCPCallbacksMayCallOtherAPIs(t *testing.T) {
	cbs := append(dcpCallbacks(), dcpCallback{"Audit", func(ctx context.Context, cli *dcp.Client, mac ethernet.MAC) error {
		return cli.Signal(ctx, mac)
	}})
	for _, cb := range cbs {
		t.Run(cb.name, func(t *testing.T) {
			n := newNet(t)
			c := newCrossSite(cb.name)
			defer c.open()
			d, mac := dcpDevice(n, cb, func() { c.at(cb.name) }, func(cfg *Config) {
				cfg.DCPPolicy.SetTimeout = time.Minute
				if cb.name == "Audit" {
					cfg.DCPPolicy.Audit = func(dcp.AuditEvent) { c.at("Audit") }
				}
			})
			c.d.Store(d)
			cli := n.dcpClient()
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = cb.set(context.Background(), cli, mac)
			}()
			c.check(t)
			within(t, done, "the Set that ran "+cb.name)
		})
	}
}

// firstBlocks holds the first call of the Handler method named site until
// gate closes, ignoring every cancellation; later calls return at once.
type firstBlocks struct {
	*recHandler
	site    string
	entered chan struct{}
	gate    chan struct{}
	once    sync.Once
}

func (h *firstBlocks) hold(site string) {
	if site != h.site {
		return
	}
	first := false
	h.once.Do(func() { first = true })
	if first {
		close(h.entered)
		appIgnoreAbort(h.gate)
	}
}

func (h *firstBlocks) ReadRecord(context.Context, RecordRequest) ([]byte, error) {
	return []byte{1}, nil
}

func (h *firstBlocks) WriteRecord(context.Context, RecordRequest, []byte) error {
	h.hold("WriteRecord")
	return nil
}

func (h *firstBlocks) PrmEnd(context.Context, ARInfo) error {
	h.hold("PrmEnd")
	return nil
}

func (h *firstBlocks) AlarmAck(ARInfo, pnio.AlarmAck) { h.hold("AlarmAck") }

func (h *firstBlocks) StateChanged(ar ARInfo, from, to ARState) {
	h.recHandler.StateChanged(ar, from, to)
	if to == ARStateData {
		h.hold("StateChanged")
	}
}

// TestBlockedCallbackLeavesOtherARs (C1): while a WriteRecord, PrmEnd,
// AlarmAck or StateChanged of one controller's AR blocks, ignoring its
// context, another controller connects, reaches Data, reads a record
// and gets an alarm acknowledged. The blocked operation fails within
// its budget: the write is answered "write error" at its request's
// deadline, the AR whose PrmEnd blocks is aborted at its CM activity
// timeout (PrmEnd's deadline); an AlarmAck or a StateChanged holds only the reports behind
// it (the alarm goroutine of its AR, the observation goroutine).
func TestBlockedCallbackLeavesOtherARs(t *testing.T) {
	t.Parallel()
	for _, site := range []string{"WriteRecord", "PrmEnd", "AlarmAck", "StateChanged"} {
		t.Run(site, func(t *testing.T) {
			t.Parallel()
			n := newNet(t)
			h := &firstBlocks{recHandler: newRecHandler(), site: site, entered: make(chan struct{}), gate: make(chan struct{})}
			defer close(h.gate)
			// The blocked operation's budget, 3 s, is far beyond what
			// the other AR needs; it is still pending when that AR has
			// read (an AR that waited for it would find it ended).
			d, _ := n.device(h, func(c *Config) { c.rpcTimeout = 3 * time.Second })
			ctx, cancel := context.WithTimeout(context.Background(), failSafe)
			defer cancel()
			a := n.peer(d, "192.168.0.2", true)
			reqA := a.ioCAR()
			// A CM activity timeout of 3 s bounds a blocked PrmEnd.
			reqA.AR.ActivityTimeoutFactor = 30
			blocked := make(chan error, 1)
			switch site {
			case "PrmEnd":
				if _, err := a.connect(reqA); err != nil {
					t.Fatal(err)
				}
				if err := a.prmEnd(reqA); err != nil {
					t.Fatal(err)
				}
			case "StateChanged":
				// The establish reports to t: it ends before the subtest
				// does (this cleanup runs after the gate opened and
				// before the device closes).
				established := make(chan struct{})
				t.Cleanup(func() { <-established })
				go func() {
					defer close(established)
					a.establish(reqA)
				}()
			default:
				resp := a.establish(reqA)
				a.acknowledging(reqA, resp)
				go func() {
					if site == "WriteRecord" {
						blocked <- a.rc.Write(ctx, reqA.AR.ARUUID, userRecord, []byte{1})
					} else {
						// Acknowledged before AlarmAck is called.
						_ = d.SendAlarm(ctx, Alarm{Type: pnio.AlarmProcess, Slot: 1, Subslot: 1})
					}
				}()
			}
			within(t, h.entered, site)
			// Another controller connects, reaches Data and reads.
			b := n.peer(d, "192.168.0.3", true)
			reqB := b.ioCAR()
			b.establish(reqB)
			if _, err := b.rc.Read(ctx, reqB.AR.ARUUID, userRecord, 0); err != nil {
				t.Fatalf("read of the other AR while %s blocks: %v", site, err)
			}
			if site == "WriteRecord" {
				select {
				case err := <-blocked:
					t.Fatalf("the blocked write ended (%v) before the other AR read", err)
				default:
				}
			}
			if _, ok := h.reason(reqA.AR.ARUUID); ok {
				t.Fatalf("the AR whose %s blocks ended before the other AR read", site)
			}
			switch site {
			case "WriteRecord":
				select {
				case err := <-blocked:
					wantStatus(t, err, pnio.RWWriteError, 0)
				case <-time.After(failSafe):
					t.Fatal("the blocked write was not answered")
				}
			case "PrmEnd":
				// PrmEnd's deadline and the activity timer end together;
				// either ends the AR.
				eventually(t, failSafe, "the end of the AR whose PrmEnd blocks", func() bool {
					_, ok := h.reason(reqA.AR.ARUUID)
					return ok
				})
				if r, _ := h.reason(reqA.AR.ARUUID); r != pnio.AbortUser && r != pnio.AbortCMITimeout {
					t.Fatalf("the AR whose PrmEnd blocks ended with %s", r)
				}
			}
		})
	}
}
