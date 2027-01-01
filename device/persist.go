// SPDX-License-Identifier: MIT

package device

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/otfabric/go-profinet"
	"github.com/otfabric/go-profinet/dcp"
	"github.com/otfabric/go-profinet/internal/guard"
	"github.com/otfabric/go-profinet/pnio"
	"github.com/otfabric/go-profinet/store"
)

// DefaultStoreKey is the key of a device's state in its Config.Store.
const DefaultStoreKey = "device"

// What a device keeps in its store, and when:
//
//   - The station name and the IP suite: a permanent DCP Set saves the
//     new value; a temporary one saves an empty one, so that the device
//     restarts without it (the "CMINA" behaviour of IEC 61158-6-10, as
//     p-net implements it: a temporary Set clears the stored value).
//   - DHCP options: a permanent DCP Set saves the new option; a temporary
//     one leaves the stored options (as p-net).
//   - I&M1 to I&M4: every accepted write.
//   - The SNMP access a controller set with CIMSNMPAdjust
//     (SNMPConfig.Adjustable): every accepted write, the community names
//     included. A device that is not Adjustable ignores it.
//   - ResetToFactory saves what it resets (empty I&M; an empty name and IP
//     suite, the configured DHCP options and no SNMP access).
//
// A device saves before it applies: when the store fails, the DCP Set is
// refused with "resource error" and the I&M write with "application write
// error", and nothing changes. One change is saved at a time, outside the
// device's locks and bounded by Config.StoreTimeout; a change that comes
// meanwhile is refused at once ("resource error", "resource busy"), but a
// ResetToFactory waits for it within the deadline of its Set. A
// failed save leaves the store uncertain until the device has read it
// back (StoreStats). Values a controller writes at every start
// (port, interface and MRP adjustments, user records) are not kept.
//
// At start a stored value takes the place of its Config value (Config is
// the factory state). A store that cannot be read or holds a value that
// does not decode is logged, reported by Device.StoreError, and the device
// starts from Config.

// persisted is the stored state, JSON, version 1. A nil field was never
// saved.
type persisted struct {
	Version int                 `json:"version"`
	Name    *string             `json:"name,omitempty"`
	IP      *storedIP           `json:"ip,omitempty"`
	DHCP    []dcp.DHCPParameter `json:"dhcp,omitempty"`
	IM      *storedIM           `json:"im,omitempty"`
	SNMP    *storedSNMP         `json:"snmp,omitempty"`
}

const persistVersion = 1

type storedIP struct {
	Addr    string `json:"addr"`
	Mask    string `json:"mask"`
	Gateway string `json:"gateway"`
}

type storedIM struct {
	IM1 pnio.IM1 `json:"im1"`
	IM2 pnio.IM2 `json:"im2"`
	IM3 pnio.IM3 `json:"im3"`
	IM4 []byte   `json:"im4"`
	// Text are the octets of the texts above (function, location, date,
	// descriptor), when they are no UTF-8, which JSON would replace.
	Text [][]byte `json:"text,omitempty"`
}

func toStoredIP(s dcp.IPSuite) *storedIP {
	str := func(a netip.Addr) string {
		if !a.IsValid() {
			return ""
		}
		return a.String()
	}
	return &storedIP{Addr: str(s.Addr), Mask: str(s.Mask), Gateway: str(s.Gateway)}
}

func (s *storedIP) suite() (dcp.IPSuite, error) {
	parse := func(v string) (netip.Addr, error) {
		if v == "" {
			return netip.Addr{}, nil
		}
		a, err := netip.ParseAddr(v)
		if err == nil && !a.Is4() {
			err = fmt.Errorf("%s is not IPv4", v)
		}
		return a, err
	}
	var out dcp.IPSuite
	var err error
	if out.Addr, err = parse(s.Addr); err != nil {
		return out, err
	}
	if out.Mask, err = parse(s.Mask); err != nil {
		return out, err
	}
	out.Gateway, err = parse(s.Gateway)
	return out, err
}

func toStoredIM(m IMData) *storedIM {
	s := &storedIM{IM1: m.IM1, IM2: m.IM2, IM3: m.IM3, IM4: append([]byte(nil), m.IM4.Signature[:]...)}
	texts := []string{m.IM1.TagFunction, m.IM1.TagLocation, m.IM2.Date, m.IM3.Descriptor}
	if !utf8.ValidString(strings.Join(texts, "\x00")) {
		for _, t := range texts {
			s.Text = append(s.Text, []byte(t))
		}
	}
	return s
}

func (s *storedIM) data() (IMData, error) {
	if len(s.IM4) != pnio.IMSignatureLen {
		return IMData{}, fmt.Errorf("I&M4 of %d octets", len(s.IM4))
	}
	m := IMData{IM1: s.IM1, IM2: s.IM2, IM3: s.IM3}
	copy(m.IM4.Signature[:], s.IM4)
	switch len(s.Text) {
	case 0:
	case 4:
		m.IM1 = pnio.IM1{TagFunction: string(s.Text[0]), TagLocation: string(s.Text[1])}
		m.IM2.Date, m.IM3.Descriptor = string(s.Text[2]), string(s.Text[3])
	default:
		return IMData{}, fmt.Errorf("I&M1 to I&M3 with %d texts", len(s.Text))
	}
	return m, nil
}

// loadState reads the stored state and applies it to the device being
// built (no lock needed). Failures are logged and kept in storeErr.
func (d *Device) loadState() {
	b, err := d.cfg.Store.Load(d.ctx, d.storeKey)
	if errors.Is(err, store.ErrNotFound) {
		return
	}
	var p persisted
	if err == nil {
		if err = json.Unmarshal(b, &p); err == nil && p.Version != persistVersion {
			err = fmt.Errorf("version %d", p.Version)
		}
	}
	var ip dcp.IPSuite
	var im IMData
	if err == nil && p.IP != nil {
		ip, err = p.IP.suite()
	}
	if err == nil && p.IM != nil {
		im, err = p.IM.data()
	}
	if err == nil && p.Name != nil && *p.Name != "" {
		err = dcp.ValidateStationName(*p.Name)
	}
	if err == nil && p.SNMP != nil {
		err = p.SNMP.validate()
	}
	if err != nil {
		d.storeErr = fmt.Errorf("device: stored state %q: %w", d.storeKey, err)
		d.log.Warnf("%v; starting from the configuration", d.storeErr)
		return
	}
	d.stored = p
	d.savedRaw = b
	if p.Name != nil {
		d.name = *p.Name
	}
	if p.IP != nil {
		d.ip, d.ipDHCP = ip, false
	}
	if len(p.DHCP) > 0 {
		id := station{d}.Identity()
		for _, o := range p.DHCP {
			id.DHCP = setDHCP(id.DHCP, o)
		}
		if fitsIdentify(id) {
			d.dhcp = id.DHCP
		} else {
			// Stored before SetDHCP refused them: the device would not
			// be found. The next save drops them.
			d.stored.DHCP = nil
			d.log.Warnf("device: the stored DHCP options do not fit an Identify response: not used")
		}
	}
	if p.IM != nil {
		d.im = im
	}
	if p.SNMP != nil && d.snmpAdjustable() {
		s := *p.SNMP
		d.snmpAdj = &s
	}
}

// errStoreBusy refuses a change while another is being saved, or while
// a save whose outcome is unknown still runs.
var errStoreBusy = errors.New("device: store busy")

// defaultStoreTimeout bounds each call of Config.Store (StoreTimeout).
const defaultStoreTimeout = 5 * time.Second

// StoreStats are the counters of a device's Config.Store.
type StoreStats struct {
	// Saved counts the saves that succeeded, Failed those that failed,
	// timed out, panicked or ended their goroutine.
	Saved, Failed uint64
	// Busy counts the changes refused at once because another change was
	// being saved, or a save whose outcome is unknown still ran.
	Busy uint64
	// Reconciled counts the times the device read the store back after
	// a failed save and brought it to the state it runs with.
	Reconciled uint64
	// Uncertain is set while the outcome of a failed save is unknown:
	// the store may hold the refused change. The next change first reads
	// the store back, once no save runs any more, and restores the state
	// the device runs with; until that succeeds, changes are refused.
	// Without another change the device does so by itself: after 5 s,
	// then at intervals that double up to a minute, and once in Close.
	Uncertain bool
}

// persist applies change to a copy of the stored state and saves it; the
// stored state changes only when the save succeeded. Without a store it
// does nothing. It must not be called with d.mu held. The change has no
// request: its save is bounded by StoreTimeout and Close only.
func (d *Device) persist(change func(p *persisted)) error {
	if d.cfg.Store == nil {
		return nil
	}
	return d.persistApply(d.ctx, func(p *persisted) error { change(p); return nil }, nil)
}

// persistApply saves the stored state with change applied and, once the
// save succeeded, runs apply (nil: nothing), which makes the change take
// effect in memory. ctx is the context of the request that makes the
// change (a record write): the store's calls end with it, and the
// application-code reservation it carries (serve.go) is held until they
// return, also when the request stopped waiting for them. change and apply run under storeMu, so that the
// changes that compute from what the device runs with are serialized;
// the save runs without it. One change is saved at a time: another that
// comes meanwhile fails at once with errStoreBusy (staging reservation).
// The save is bounded by StoreTimeout; a save that fails, times out,
// panics or ends its goroutine leaves the store uncertain (it may hold
// the change), and the device then refuses changes until it has read
// the store back, once no save runs any more, and restored the state it
// runs with (reconcile). The device publishes only what was saved.
// Without a store, change and apply run as they would with one. An error
// of change refuses the change: nothing is saved and it is returned.
func (d *Device) persistApply(ctx context.Context, change func(p *persisted) error, apply func()) error {
	return d.persistDecided(ctx, nil, change, nil, apply)
}

// persistSet saves what a DCP Set changes and lets the application carry
// it out. A Set that decide refuses leaves the stored state as it was: no
// other change is saved between the two. A Set that comes while another
// change is being saved waits for it until wait closes, or is refused at once
// when wait is nil.
func (d *Device) persistSet(wait <-chan struct{}, change func(p *persisted) error, decide func() dcp.BlockError) dcp.BlockError {
	code := dcp.BlockErrorNone
	err := d.persistDecided(d.ctx, wait, change, func() error {
		if code = decide(); code != dcp.BlockErrorNone {
			return errSetRefused
		}
		return nil
	}, nil)
	if err != nil && code == dcp.BlockErrorNone {
		return dcp.BlockErrorResource
	}
	return code
}

// errSetRefused is a DCP Set the application did not carry out.
var errSetRefused = errors.New("device: Set refused")

// persistDecided is persistApply with a decision between the save and
// apply: when decide (nil: none) fails, the store gets back the state it
// had, or is left uncertain until the device has restored it (reconcile),
// and the error of decide is returned. The change keeps the store until
// then. decide runs without storeMu and may call the application; what it
// waits for is bounded. wait is persistSet's.
func (d *Device) persistDecided(ctx context.Context, wait <-chan struct{}, change func(p *persisted) error, decide func() error, apply func()) error {
	d.storeMu.Lock()
	// decided asks decide without storeMu.
	decided := func() error {
		if decide == nil {
			return nil
		}
		d.storeMu.Unlock()
		defer d.storeMu.Lock()
		return decide()
	}
	if d.cfg.Store == nil {
		defer d.storeMu.Unlock()
		var p persisted
		if err := change(&p); err != nil {
			return err
		}
		if err := decided(); err != nil {
			return err
		}
		if apply != nil {
			apply()
		}
		return nil
	}
	if err := d.reserveLocked(ctx, wait); err != nil {
		d.storeMu.Unlock()
		return err
	}
	p := d.stored
	p.Version = persistVersion
	p.DHCP = cloneDHCP(p.DHCP)
	if err := change(&p); err != nil {
		d.releaseStoreLocked()
		d.storeMu.Unlock()
		return err
	}
	b, err := json.Marshal(p)
	if err != nil || bytes.Equal(b, d.savedRaw) {
		// An unchanged state is not saved again: a repeated request (a
		// DCP Set retransmitted) keeps the previous version a store
		// holds for recovery.
		if err == nil {
			err = decided()
		}
		if err == nil && apply != nil {
			apply()
		}
		d.releaseStoreLocked()
		d.storeMu.Unlock()
		return err
	}
	d.storeMu.Unlock()
	err = d.storeCall(ctx, func(ctx context.Context) error { return d.cfg.Store.Save(ctx, d.storeKey, b) })
	d.storeMu.Lock()
	defer d.storeMu.Unlock()
	defer d.releaseStoreLocked()
	if err != nil {
		d.storeStats.Failed++
		// A save that never started leaves the store as it was.
		if !errors.Is(err, errStoreNotRun) {
			d.storeFenced = true
			d.retryRestoreLocked()
		}
		d.log.Warnf("device: save state %q: %v", d.storeKey, err)
		return fmt.Errorf("device: save state: %w", err)
	}
	d.storeStats.Saved++
	if err := decided(); err != nil {
		d.storeFenced = true
		d.storeMu.Unlock()
		rerr := d.reconcile(d.ctx)
		d.storeMu.Lock()
		if rerr != nil {
			d.log.Warnf("device: restore stored state %q: %v", d.storeKey, rerr)
			d.retryRestoreLocked()
			return err
		}
		d.storeFenced = false
		return err
	}
	d.stored = p
	d.savedRaw = b
	if apply != nil {
		apply()
	}
	return nil
}

// reserveLocked takes the store for one change, reconciling it first
// when a failed save left it uncertain. A store that is taken is waited for
// until wait closes (nil: not at all). Called with storeMu held, which it
// releases while it waits and reconciles.
func (d *Device) reserveLocked(ctx context.Context, wait <-chan struct{}) error {
	for d.storeClosed || d.storeBusyLocked() {
		if d.storeClosed || wait == nil || !d.awaitStoreLocked(wait) {
			d.storeStats.Busy++
			return errStoreBusy
		}
	}
	d.storeSaving = true
	if !d.storeFenced {
		return nil
	}
	if err := d.restoreLocked(ctx); err != nil {
		d.releaseStoreLocked()
		d.log.Warnf("device: reconcile stored state %q: %v", d.storeKey, err)
		return fmt.Errorf("device: reconcile stored state: %w", err)
	}
	return nil
}

// storeBusyLocked reports whether the store is taken: a change is being
// saved, or a save whose outcome is unknown still runs.
func (d *Device) storeBusyLocked() bool {
	return d.storeSaving || d.storeFenced && d.storeRunning > 0
}

// awaitStoreLocked waits until the store may have become free, or end
// closes (false, also when both happened: the Set that waited was answered
// by then). Called with storeMu held, which it releases meanwhile.
func (d *Device) awaitStoreLocked(end <-chan struct{}) bool {
	if d.storeFreed == nil {
		d.storeFreed = make(chan struct{})
	}
	freed := d.storeFreed
	d.storeMu.Unlock()
	select {
	case <-freed:
	case <-end:
	}
	d.storeMu.Lock()
	select {
	case <-end:
		return false
	default:
		return true
	}
}

// storeFreedLocked wakes who waits for the store.
func (d *Device) storeFreedLocked() {
	if d.storeFreed != nil {
		close(d.storeFreed)
		d.storeFreed = nil
	}
}

// releaseStoreLocked gives back what reserveLocked took.
func (d *Device) releaseStoreLocked() {
	d.storeSaving = false
	d.storeFreedLocked()
}

// restoreLocked reconciles an uncertain store. The caller holds the
// reservation and storeMu, which it releases meanwhile.
func (d *Device) restoreLocked(ctx context.Context) error {
	d.storeMu.Unlock()
	err := d.reconcile(ctx)
	d.storeMu.Lock()
	if err == nil {
		d.storeFenced = false
		d.storeStats.Reconciled++
	}
	return err
}

// The intervals at which the device restores an uncertain store when no
// change does: the first, doubled up to the last.
const (
	firstStoreRetry = 5 * time.Second
	lastStoreRetry  = time.Minute
)

// retryRestoreLocked starts the goroutine that restores an uncertain store,
// unless it runs: a refused change would otherwise stay in the store until
// the next one, and a restart would use it.
func (d *Device) retryRestoreLocked() {
	if d.storeRetrying || d.storeClosed {
		return
	}
	// Close sets storeClosed before it waits for wg.
	d.storeRetrying = true
	d.wg.Add(1)
	go d.retryRestore(d.storeRetry)
}

func (d *Device) retryRestore(every time.Duration) {
	defer d.wg.Done()
	t := time.NewTimer(every)
	defer t.Stop()
	for {
		select {
		case <-t.C:
		case <-d.ctx.Done():
			return
		}
		if d.restoreIdle(d.ctx) {
			return
		}
		every = min(2*every, lastStoreRetry)
		t.Reset(every)
	}
}

// restoreIdle restores an uncertain store nobody uses, and reports whether
// the retries end.
func (d *Device) restoreIdle(ctx context.Context) bool {
	d.storeMu.Lock()
	defer d.storeMu.Unlock()
	if d.storeFenced && !d.storeClosed && !d.storeBusyLocked() {
		d.storeSaving = true
		if err := d.restoreLocked(ctx); err != nil {
			d.log.Warnf("device: restore stored state %q: %v", d.storeKey, err)
		}
		d.releaseStoreLocked()
	}
	d.storeRetrying = d.storeFenced && !d.storeClosed
	return !d.storeRetrying
}

// closeStore lets the change in progress end before the device's callbacks
// stop, so that the store does not keep one the application then refuses,
// and restores an uncertain store. It waits until end; the changes that
// come are refused (Close set storeClosed).
func (d *Device) closeStore(end time.Time) {
	ctx, cancel := context.WithDeadline(d.ctx, end)
	defer cancel()
	d.storeMu.Lock()
	defer d.storeMu.Unlock()
	for d.storeSaving {
		if !d.awaitStoreLocked(ctx.Done()) {
			return
		}
	}
	if !d.storeFenced || d.storeRunning > 0 {
		return
	}
	d.storeSaving = true
	if err := d.restoreLocked(ctx); err != nil {
		d.log.Warnf("device: restore stored state %q: %v; a restart may use a change that was refused", d.storeKey, err)
	}
	d.releaseStoreLocked()
}

// reconcile reads the store back after a failed save and, when it does
// not hold the state the device runs with (savedRaw; nothing when the
// device never saved or loaded one), restores that state. The caller
// holds the reservation; no save runs.
func (d *Device) reconcile(ctx context.Context) error {
	d.storeMu.Lock()
	want := d.savedRaw
	d.storeMu.Unlock()
	var got []byte
	err := d.storeCall(ctx, func(ctx context.Context) error {
		var err error
		got, err = d.cfg.Store.Load(ctx, d.storeKey)
		return err
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		if want == nil {
			return nil
		}
	case err != nil:
		return err
	case bytes.Equal(got, want):
		return nil
	}
	if want == nil {
		return d.storeCall(ctx, func(ctx context.Context) error { return d.cfg.Store.Delete(ctx, d.storeKey) })
	}
	return d.storeCall(ctx, func(ctx context.Context) error { return d.cfg.Store.Save(ctx, d.storeKey, want) })
}

// errStoreNotRun is the error of a store call that did not start: its
// request had ended, or the device was closed.
var errStoreNotRun = errors.New("device: store call not started")

// storeCall runs one call of the store as a callback, bounded by the
// context of the request that makes the change (rctx: its deadline and
// the client's CL-RPC cancel), by StoreTimeout and by Close: one that
// panics or ends its goroutine fails, and the device stops waiting for
// one that blocks (it is abandoned, counted in storeRunning until it
// returns). The application-code reservation rctx carries is held until
// the call returns, abandoned or not (guard.DoFor). A call that did not
// start fails with errStoreNotRun.
func (d *Device) storeCall(rctx context.Context, f func(ctx context.Context) error) error {
	ctx, cancel := context.WithTimeout(rctx, d.cfg.StoreTimeout)
	defer cancel()
	defer context.AfterFunc(d.ctx, cancel)()
	d.storeMu.Lock()
	d.storeRunning++
	d.storeMu.Unlock()
	started := false
	err, gerr := guard.DoFor(rctx, d.exec, ctx.Done(), func() error {
		started = true
		defer func() {
			d.storeMu.Lock()
			d.storeRunning--
			d.storeFreedLocked()
			d.storeMu.Unlock()
		}()
		return f(ctx)
	})
	if errors.Is(gerr, guard.ErrStopped) && !started {
		d.storeMu.Lock()
		d.storeRunning--
		d.storeMu.Unlock()
		return fmt.Errorf("%w: %w", errStoreNotRun, gerr)
	}
	if gerr != nil {
		return gerr
	}
	return err
}

// writeIM changes the I&M records, saving them first: a failed save is
// an application write error and changes nothing; a write that comes
// while another change is being saved is refused with "resource busy".
// ctx is the write request's (persistApply), a its AR: a write whose AR
// ended before its save began changes nothing.
func (d *Device) writeIM(ctx context.Context, a *ar, set func(m *IMData)) error {
	var im IMData
	err := d.persistApply(ctx, func(p *persisted) error {
		if err := a.live(); err != nil {
			return err
		}
		d.mu.Lock()
		im = d.im
		d.mu.Unlock()
		set(&im)
		if d.cfg.Store != nil {
			p.IM = toStoredIM(im)
		}
		return nil
	}, func() {
		d.mu.Lock()
		d.im = im
		d.mu.Unlock()
	})
	return storeRWErr(err)
}

// storeRWErr is the record error of a failed save: "resource busy" for a
// change refused because another is being saved, "application write
// error" otherwise.
func storeRWErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errStoreBusy):
		return rwErr(pnio.RWResourceBusy)
	case errors.Is(err, errAREnded):
		return err
	default:
		return rwErr(pnio.RWWriteError)
	}
}

// StoreError returns why the stored state could not be used at start, or
// nil.
func (d *Device) StoreError() error { return d.storeErr }

// setDHCP replaces or appends a DHCP option.
func setDHCP(opts []dcp.DHCPParameter, p dcp.DHCPParameter) []dcp.DHCPParameter {
	p = dcp.DHCPParameter{Code: p.Code, Data: append([]byte(nil), p.Data...)}
	for i := range opts {
		if opts[i].Code == p.Code {
			opts[i] = p
			return opts
		}
	}
	return append(opts, p)
}

func checkStoreKey(k string) error {
	if err := store.ValidKey(k); err != nil {
		return fmt.Errorf("device: %w: StoreKey %q", profinet.ErrInvalidConfig, k)
	}
	return nil
}
