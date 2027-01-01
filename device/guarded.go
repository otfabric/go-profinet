// SPDX-License-Identifier: MIT

package device

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-profinet"
	"github.com/otfabric/go-profinet/dcp"
	"github.com/otfabric/go-profinet/internal/guard"
	"github.com/otfabric/go-profinet/pnio"
)

// guardedHandler calls the application's Handler so that a method that
// panics or ends its goroutine (runtime.Goexit) does not end the device
// goroutine that called it: the RPC worker of a request, the reporter of
// an AR's transitions, the alarm goroutine of an AR, the DCP responder. A
// method that decides refuses when it fails that way; one that reports is
// logged. The device wraps only a Handler the application configured.
//
// Each method runs through the device's Exec, which accounts for it: a
// device goroutine stops waiting for it when the device closes (for
// AlarmAck and PrmEnd also when the AR's abort is admitted, for
// ReadRecord and WriteRecord when the request's context ends), and the
// method is then counted as abandoned until it returns. ReadRecord and
// WriteRecord keep their request's reservation (serve.go) until they
// return.
//
// The methods a DCP Set calls (Signal, NameChanged, IPChanged,
// ResetToFactory, and Config.ApplyIP and SetDHCP through guardApplyIP
// and guardSetDHCP) run through dcpEffects, within the Set request's
// context: the device stops waiting for one at the Set's deadline
// (dcp.Policy.SetTimeout), when the responder answers the Set, and at
// Close; it is then abandoned, counted until it returns.
type guardedHandler struct {
	h   Handler
	log profinet.Logger
	x   *guard.Exec
	fx  *dcpEffects
	// ar bounds PrmEnd and AlarmAck; nil does not.
	ar *arCallbacks
}

// arCallbacks bound the Handler methods that the goroutines of an AR call
// and stop waiting for when the AR's abort is admitted: PrmEnd and
// AlarmAck. Each call takes a slot of its budget before it starts and
// keeps it until it returns, abandoned or not, so that ARs that come and
// go while such calls ignore their abort leave at most the budget's
// goroutines behind: MaxARs PrmEnd calls and 2 × MaxARs AlarmAck calls
// (one per AR and alarm priority), as many as the ARs the device serves
// at once need. The budgets belong to the device, not to an AR: a call
// abandoned by one AR still counts when the next one runs. When no slot
// is free, PrmEnd is not called and the AR is aborted as when it fails;
// AlarmAck is not called and the acknowledgement is not reported (it is
// logged).
type arCallbacks struct {
	prmEnd, alarmAck *guard.Budget[struct{}]
}

func newARCallbacks(maxARs int) *arCallbacks {
	return &arCallbacks{
		prmEnd:   guard.NewBudget[struct{}](maxARs, maxARs),
		alarmAck: guard.NewBudget[struct{}](2*maxARs, 2*maxARs),
	}
}

// errARCallbackBusy reports a PrmEnd or AlarmAck not called because every
// slot of its budget is held by a call that still runs, abandoned with
// its AR.
var errARCallbackBusy = errors.New("not called: every slot is held by a call that still runs (abandoned with its AR)")

// reserve takes a slot of b for one call; nil b needs none. It returns
// ctx carrying the slot for guard.CallFor, and the release of the
// caller's hold.
func reserve(ctx context.Context, b *guard.Budget[struct{}]) (context.Context, func(), error) {
	r := b.Reserve(struct{}{})
	if r == nil {
		return ctx, nil, errARCallbackBusy
	}
	return guard.WithReservation(ctx, r), r.Release, nil
}

// dcpBound is how long the device waits for an application callback of
// a DCP Set called outside a Set request's context (never, through the
// responder): the Set deadline of its policy (SetTimeout, or
// dcp.DefaultSetTimeout).
func dcpBound(p dcp.Policy) time.Duration {
	if p.SetTimeout > 0 {
		return p.SetTimeout
	}
	return dcp.DefaultSetTimeout
}

// errDCPBusy reports a DCP Set callback not called because one that was
// abandoned at its deadline still runs.
var errDCPBusy = errors.New("an abandoned DCP Set callback still runs")

// errDCPLate reports a DCP Set callback that returned after the Set's
// deadline: the responder answered the Set as not carried out, so its
// result is not applied.
var errDCPLate = errors.New("DCP Set callback returned after the Set's deadline")

// dcpEffects runs the application callbacks of DCP Sets, one at a time:
// each through the device's Exec, waited for until the context of the Set
// request it belongs to ends (its deadline, or the responder's Close;
// guardedStation sets it), at most bound without one, and until the Exec
// stops at Close; past that it is abandoned. One that returns after the
// Set's context ended is late (errDCPLate): what it returned is not
// applied. running counts those that have not returned, abandoned ones
// included. While one runs no other is called (errDCPBusy), and the
// responder's station refuses every Set with BlockErrorResource
// (guardedStation): the effect of an abandoned callback (an address
// applied, a reset) may still happen, and two never run at once.
type dcpEffects struct {
	x       *guard.Exec
	bound   time.Duration
	running atomic.Int32
	// set is the context of the Set request in progress, nil between
	// requests; the responder runs one at a time.
	set atomic.Pointer[context.Context]
}

// busy reports whether a DCP Set callback abandoned at its deadline
// still runs.
func (fx *dcpEffects) busy() bool { return fx.running.Load() > 0 }

// context returns the context of the Set request in progress, or one that
// ends after bound.
func (fx *dcpEffects) context() (context.Context, context.CancelFunc) {
	if p := fx.set.Load(); p != nil {
		return *p, func() {}
	}
	return context.WithTimeout(context.Background(), fx.bound)
}

// call runs f, a DCP Set callback, within fx's bound. It returns
// errDCPBusy without calling f while another still runs, and otherwise
// the errors of guard.Exec.Call: guard.ErrAbandoned past the bound.
func (fx *dcpEffects) call(f func()) error {
	if fx.running.Add(1) != 1 {
		fx.running.Add(-1)
		return errDCPBusy
	}
	ctx, cancel := fx.context()
	defer cancel()
	err := fx.x.Call(ctx.Done(), func() {
		defer fx.running.Add(-1)
		f()
	})
	if errors.Is(err, guard.ErrStopped) {
		// f did not start.
		fx.running.Add(-1)
	}
	if err == nil && ctx.Err() != nil {
		return errDCPLate
	}
	return err
}

// guardedStation is the device's DCP station as the responder sees it
// (dcp.SetContextStation): the responder's ForSet gives it the context
// of each Set request, which the request's application callbacks run
// within (dcpEffects). While a DCP Set callback abandoned at its
// deadline still runs, it refuses every Set method with
// BlockErrorResource, the value the responder answers a Set with while
// another one runs (dcp.Responder.refuseSet); go-profinet's choice.
type guardedStation struct {
	station
	fx  *dcpEffects
	ctx context.Context
}

// ForSet returns the station for the Set request whose context is ctx.
func (s guardedStation) ForSet(ctx context.Context) dcp.Station {
	s.ctx = ctx
	return s
}

// within runs the Set method f within the Set request's context, or
// refuses it while an abandoned DCP Set callback still runs.
func (s guardedStation) within(f func() dcp.BlockError) dcp.BlockError {
	if s.fx.busy() {
		return dcp.BlockErrorResource
	}
	if s.ctx != nil {
		s.fx.set.Store(&s.ctx)
		defer s.fx.set.Store(nil)
	}
	return f()
}

func (s guardedStation) SetName(name string, permanent bool) dcp.BlockError {
	return s.within(func() dcp.BlockError { return s.station.SetName(name, permanent) })
}

func (s guardedStation) SetIP(ip dcp.IPSuite, permanent bool) dcp.BlockError {
	return s.within(func() dcp.BlockError { return s.station.SetIP(ip, permanent) })
}

func (s guardedStation) Signal() dcp.BlockError {
	return s.within(s.station.Signal)
}

func (s guardedStation) ResetToFactory(mode uint16) dcp.BlockError {
	return s.within(func() dcp.BlockError { return s.station.ResetToFactory(mode) })
}

func (s guardedStation) SetDHCP(p dcp.DHCPParameter, permanent bool) dcp.BlockError {
	return s.within(func() dcp.BlockError { return s.station.SetDHCP(p, permanent) })
}

// abandoned reports an error of a call the device stopped waiting for, or
// did not start because it is closed.
func abandoned(err error) bool {
	return errors.Is(err, guard.ErrAbandoned) || errors.Is(err, guard.ErrStopped)
}

func (g guardedHandler) failed(m string, err error) {
	if !abandoned(err) {
		g.log.Warnf("device: Handler.%s: %v", m, err)
	}
}

// record is what ReadRecord returns.
type record struct {
	b   []byte
	err error
}

func (g guardedHandler) ReadRecord(ctx context.Context, r RecordRequest) ([]byte, error) {
	res, gerr := guard.DoFor(ctx, g.x, ctx.Done(), func() record {
		b, err := g.h.ReadRecord(ctx, r)
		return record{b, err}
	})
	if gerr != nil {
		g.failed("ReadRecord", gerr)
		return nil, fmt.Errorf("%w (%w)", RecordError(pnio.RWReadError, 0), gerr)
	}
	return res.b, res.err
}

func (g guardedHandler) WriteRecord(ctx context.Context, r RecordRequest, data []byte) error {
	err, gerr := guard.DoFor(ctx, g.x, ctx.Done(), func() error { return g.h.WriteRecord(ctx, r, data) })
	if gerr != nil {
		g.failed("WriteRecord", gerr)
		return fmt.Errorf("%w (%w)", RecordError(pnio.RWWriteError, 0), gerr)
	}
	return err
}

func (g guardedHandler) PrmEnd(ctx context.Context, ar ARInfo) error {
	return g.prmEnd(ctx, nil, ar)
}

// prmEnd is PrmEnd that stops waiting when cancel closes.
func (g guardedHandler) prmEnd(ctx context.Context, cancel <-chan struct{}, ar ARInfo) error {
	rctx := ctx
	if g.ar != nil {
		var release func()
		var err error
		if rctx, release, err = reserve(ctx, g.ar.prmEnd); err != nil {
			return err
		}
		defer release()
	}
	err, gerr := guard.DoFor(rctx, g.x, cancel, func() error { return g.h.PrmEnd(ctx, ar) })
	if gerr != nil {
		g.failed("PrmEnd", gerr)
		return gerr
	}
	return err
}

// StateChanged is never called through the guard: the device delivers
// it on the observation goroutine (stateChanged).
func (g guardedHandler) StateChanged(ar ARInfo, from, to ARState) {
	g.h.StateChanged(ar, from, to)
}

// stateChanged queues a transition for the application's Handler on the
// observation goroutine, in the order of the transitions; one that does
// not fit is dropped and counted in Stats().Callbacks.Observations.
func (d *Device) stateChanged(ev stateEvent) {
	g, ok := d.handler.(guardedHandler)
	if !ok {
		return // NopHandler: nothing to report
	}
	d.obs.Post(func() { g.h.StateChanged(ev.info, ev.from, ev.to) })
}

func (g guardedHandler) AlarmAck(ar ARInfo, ack pnio.AlarmAck) {
	g.alarmAck(nil, ar, ack)
}

// alarmAck is AlarmAck that stops waiting when cancel closes.
func (g guardedHandler) alarmAck(cancel <-chan struct{}, ar ARInfo, ack pnio.AlarmAck) {
	rctx := context.Background()
	if g.ar != nil {
		var release func()
		var err error
		if rctx, release, err = reserve(rctx, g.ar.alarmAck); err != nil {
			g.log.Warnf("device: Handler.AlarmAck of AR %s %v", ar.UUID, err)
			return
		}
		defer release()
	}
	if err := g.x.CallFor(rctx, cancel, func() { g.h.AlarmAck(ar, ack) }); err != nil {
		g.failed("AlarmAck", err)
	}
}

// dcpFailed reports a DCP Set callback that failed, that the device
// stopped waiting for at the Set's deadline, or that was not called
// because an abandoned one still runs.
func (g guardedHandler) dcpFailed(m string, err error) {
	switch {
	case errors.Is(err, errDCPBusy):
		g.log.Warnf("device: Handler.%s not called: %v", m, err)
	case errors.Is(err, guard.ErrAbandoned), errors.Is(err, errDCPLate):
		g.log.Warnf("device: Handler.%s: %v: its effect is uncertain", m, err)
	default:
		g.failed(m, err)
	}
}

func (g guardedHandler) Signal() {
	if err := g.fx.call(g.h.Signal); err != nil {
		g.dcpFailed("Signal", err)
	}
}

func (g guardedHandler) ResetToFactory(mode uint16) dcp.BlockError {
	var code dcp.BlockError
	if err := g.fx.call(func() { code = g.h.ResetToFactory(mode) }); err != nil {
		g.dcpFailed("ResetToFactory", err)
		if errors.Is(err, errDCPBusy) {
			return dcp.BlockErrorResource
		}
		return dcp.BlockErrorSetNotPossible
	}
	return code
}

func (g guardedHandler) NameChanged(name string, permanent bool) {
	if err := g.fx.call(func() { g.h.NameChanged(name, permanent) }); err != nil {
		g.dcpFailed("NameChanged", err)
	}
}

func (g guardedHandler) IPChanged(s dcp.IPSuite, permanent bool) {
	if err := g.fx.call(func() { g.h.IPChanged(s, permanent) }); err != nil {
		g.dcpFailed("IPChanged", err)
	}
}

// prmEndCall asks the handler whether the application is ready for the
// AR a; the AR's abort ends the wait.
func (d *Device) prmEndCall(ctx context.Context, a *ar) error {
	if g, ok := d.handler.(guardedHandler); ok {
		return g.prmEnd(ctx, ctx.Done(), a.info())
	}
	return d.handler.PrmEnd(ctx, a.info())
}

// alarmAckCall reports an AlarmAck of the AR a to the handler; the AR's
// abort ends the wait, so that the alarm goroutine it runs on, which the
// AR's teardown waits for, goes on.
func (d *Device) alarmAckCall(a *ar, ack pnio.AlarmAck) {
	if g, ok := d.handler.(guardedHandler); ok {
		g.alarmAck(a.context().Done(), a.info(), ack)
		return
	}
	d.handler.AlarmAck(a.info(), ack)
}

// guardApplyIP and guardSetDHCP wrap the Config callbacks of a DCP Set
// (through fx): one that panics, ends its goroutine (runtime.Goexit) or
// does not return within the Set's deadline (dcpBound) refuses the Set;
// one still running is abandoned, counted until it returns, and may still
// apply what it was given.
func guardApplyIP(fx *dcpEffects, f func(dcp.IPSuite, bool) error) func(dcp.IPSuite, bool) error {
	if f == nil {
		return nil
	}
	return func(s dcp.IPSuite, permanent bool) error {
		var err error
		if gerr := fx.call(func() { err = f(s, permanent) }); gerr != nil {
			return gerr
		}
		return err
	}
}

func guardSetDHCP(fx *dcpEffects, f func(dcp.DHCPParameter, bool) dcp.BlockError) func(dcp.DHCPParameter, bool) dcp.BlockError {
	if f == nil {
		return nil
	}
	return func(p dcp.DHCPParameter, permanent bool) dcp.BlockError {
		var code dcp.BlockError
		if err := fx.call(func() { code = f(p, permanent) }); err != nil {
			if errors.Is(err, errDCPBusy) {
				return dcp.BlockErrorResource
			}
			return dcp.BlockErrorSetNotPossible
		}
		return code
	}
}
