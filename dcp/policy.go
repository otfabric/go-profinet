// SPDX-License-Identifier: MIT

package dcp

import (
	"context"
	"fmt"
	"time"

	"github.com/otfabric/go-profinet"
	"github.com/otfabric/go-profinet/ethernet"
)

// Policy restricts what a [Responder] does: a read-only mode, rate limits
// per source MAC address, and audit events. Its zero value restricts
// nothing and audits nothing, which is the responder's default.
//
// These are local hardening measures of this library. They are not a
// PROFINET security class and do not authenticate anybody: a source MAC
// address is whatever the sender writes into the frame.
type Policy struct {
	// ReadOnly refuses every Set block that changes the device (name, IP,
	// DHCP options, ResetToFactory, FactoryReset, unknown blocks) with
	// BlockErrorSetNotPossible, "SET not possible by local reasons".
	// Control/Start, Control/Stop and Control/Signal, which change nothing,
	// are still answered; Identify and Get are answered as before.
	ReadOnly bool
	// IdentifyLimit bounds the Identify responses to one source MAC
	// address; SetLimit bounds the Set requests a source may make (the
	// others are dropped unanswered). Zero rates do not limit.
	IdentifyLimit, SetLimit RateLimit
	// Sources is the number of source addresses each limit tracks, in a
	// table of fixed size: zero means 64, at most 1024. When the table
	// is full and no tracked source is idle, a new source shares one
	// overflow budget with the other untracked sources, so that spoofed
	// addresses can neither grow memory nor multiply the budget.
	Sources int
	// Audit receives an event for every Set block (ResetToFactory
	// included), every refused request and every source that starts being
	// rate-limited. It is called on a goroutine of the responder, one
	// event at a time and in their order, through a queue of 256 events
	// that only Audit uses and that no other goroutine of the responder
	// waits for: an event that does not fit, because Audit blocks or the
	// events come faster than it returns, is dropped and counted in
	// ResponderStats.Callbacks.SecurityEvents.Dropped, and a call that
	// panics or ends its goroutine in SecurityEvents.Failed; the request
	// it reports is not delayed. Audit events of unsupported requests are
	// limited per source before they are queued (AuditsSuppressed).
	// Close delivers the events queued for at most one second; past it, a
	// blocked Audit is abandoned and the rest dropped, both counted in
	// SecurityEvents. The responder also logs each event at Info level.
	Audit func(AuditEvent)
	// Authorize decides each Set block that passed the read-only mode and
	// the rate limit, before the responder carries it out: name, IP suite,
	// DHCP options, Signal, ResetToFactory, FactoryReset and unknown
	// blocks (the transaction brackets Control/Start and Control/Stop,
	// which change nothing, are not asked). nil allows, any other error
	// refuses the block; a *RefusalError selects its BlockError, anything
	// else answers BlockErrorSetNotPossible, "SET not possible by local
	// reasons". A decision that panics, ends its goroutine
	// (runtime.Goexit), or allows after the responder closed refuses.
	// It is supplemental: it can only refuse what the responder would do.
	// It runs on the responder's Set goroutine: the responder answers
	// Identify and Get while it runs, and refuses another requester's Set
	// with BlockErrorResource; ctx ends when the responder closes and at
	// the Set request's deadline (SetTimeout). A decision still running at
	// the deadline is abandoned and refuses (AuditTimedOut), and so does
	// one that allows after it. Each decision is audited (AuditDenied when
	// it refused). nil allows every block, as before.
	Authorize func(ctx context.Context, r SetRequest) error
	// SetTimeout bounds the time one Set request may spend in
	// application code: the decisions of Authorize and the Set methods
	// of the Station (on an IO-Device, Handler.Signal, NameChanged,
	// IPChanged, ResetToFactory, Config.ApplyIP and SetDHCP). It starts
	// when the Set request is taken up. At the deadline the request is
	// answered: the callback still running is abandoned (counted in
	// ResponderStats.Callbacks until it returns), its block and every
	// block not yet carried out are answered with
	// BlockErrorSetNotPossible and audited as AuditTimedOut, and the
	// request is counted in ResponderStats.TimedOut. Go cannot stop the
	// abandoned callback: its effect may still happen. Until it returns,
	// the Set slot stays taken and every further Set is refused with
	// BlockErrorResource, so that two Set effects never run at once.
	// Zero means DefaultSetTimeout; a negative value is invalid.
	SetTimeout time.Duration
}

// DefaultSetTimeout is the Set deadline of a Policy whose SetTimeout is
// zero. It is go-profinet's choice, derived from DCP requester timing,
// not a value of IEC 61158-6-10 (not public, not read): go-profinet's own
// Client waits 1 s for each transmission and retransmits 3 times with
// the same transaction ID (ClientOptions), which a responder answers
// with the one response of the Set in progress, so that an answer within
// 2 s reaches it with two transmissions to spare. A device need not take
// longer: rt-labs p-net (src/common/pf_dcp.c, pf_dcp_get_set) sends the
// Set response once the blocks are parsed, commits afterwards, and
// flashes the signal LED from a scheduler timer (3 flashes at 1 Hz,
// PF_DCP_SIGNAL_LED_NUMBER_OF_FLASHES, PF_DCP_SIGNAL_LED_HALF_INTERVAL)
// instead of in the Set. A Signal callback should likewise start the
// flashing and return.
const DefaultSetTimeout = 2 * time.Second

// SetRequest describes one Set block for Policy.Authorize. It is a
// description: changing it changes nothing the responder executes.
type SetRequest struct {
	// Source is the source MAC address of the request: claimed by the
	// sender, which writes it into the frame. DCP authenticates nobody.
	Source ethernet.MAC
	// Block is the option and suboption, Qualifier the BlockQualifier
	// (QualifierPermanent, or the mode of a ResetToFactory).
	Block     BlockID
	Qualifier uint16
	// Data is a copy of the block's data: the station name, the IP suite,
	// the DHCP option, the signal value.
	Data []byte
}

// RefusalError is an error Policy.Authorize returns to refuse a Set block
// with a BlockError of its choice.
type RefusalError struct {
	Code BlockError
}

func (e *RefusalError) Error() string { return "dcp: set refused: " + e.Code.String() }

// RateLimit is a token bucket: Burst requests at once, refilled at Rate
// per second.
type RateLimit struct {
	// Rate is the sustained number of requests per second; zero or less
	// is no limit.
	Rate float64
	// Burst is the bucket size; zero or less means 1.
	Burst int
}

// maxSources bounds Policy.Sources: the table is scanned per request.
const maxSources = 1024

// defaultSources is the table size when Policy.Sources is zero.
const defaultSources = 64

func (p Policy) normalize() (Policy, error) {
	if p.Sources < 0 || p.Sources > maxSources {
		return p, fmt.Errorf("dcp: %w: %d rate-limited sources (0..%d)", profinet.ErrInvalidConfig, p.Sources, maxSources)
	}
	if p.Sources == 0 {
		p.Sources = defaultSources
	}
	if p.SetTimeout < 0 {
		return p, fmt.Errorf("dcp: %w: SetTimeout %v", profinet.ErrInvalidConfig, p.SetTimeout)
	}
	if p.SetTimeout == 0 {
		p.SetTimeout = DefaultSetTimeout
	}
	for _, l := range []RateLimit{p.IdentifyLimit, p.SetLimit} {
		if l.Rate != l.Rate { // NaN
			return p, fmt.Errorf("dcp: %w: rate limit NaN", profinet.ErrInvalidConfig)
		}
	}
	return p, nil
}

// AuditOutcome is what the responder did with a request.
type AuditOutcome uint8

// Audit outcomes.
const (
	// AuditApplied: the Set block was executed.
	AuditApplied AuditOutcome = iota + 1
	// AuditRefused: the Set block was refused with Error.
	AuditRefused
	// AuditReadOnly: the Set block was refused by the read-only mode.
	AuditReadOnly
	// AuditRateLimited: the source exceeded its rate limit; its requests
	// are dropped until it is under the limit again (one event per
	// episode).
	AuditRateLimited
	// AuditUnsupported: a request of a service the responder does not
	// support was answered with ResponseUnsupported.
	AuditUnsupported
	// AuditDenied: the Set block was refused by Policy.Authorize.
	AuditDenied
	// AuditRejectedByAR: the Set block was refused because the station
	// rejects Set requests now ([SetGuard]): on an IO-Device, an AR whose
	// controller set RejectDCPsetRequests exists.
	AuditRejectedByAR
	// AuditTimedOut: the Set block was answered with
	// BlockErrorSetNotPossible because the Set request reached its
	// deadline (Policy.SetTimeout) before the block's decision or effect
	// ended, or before the block was taken up. The outcome is uncertain:
	// a decision or effect still running may yet take effect.
	AuditTimedOut
)

func (o AuditOutcome) String() string {
	switch o {
	case AuditApplied:
		return "applied"
	case AuditRefused:
		return "refused"
	case AuditReadOnly:
		return "read-only"
	case AuditRateLimited:
		return "rate-limited"
	case AuditUnsupported:
		return "unsupported"
	case AuditDenied:
		return "denied"
	case AuditRejectedByAR:
		return "rejected-by-ar"
	case AuditTimedOut:
		return "timed-out"
	default:
		return fmt.Sprintf("AuditOutcome(%d)", uint8(o))
	}
}

// AuditEvent is one audited request or Set block.
type AuditEvent struct {
	Time time.Time
	// Source is the source MAC address of the request.
	Source ethernet.MAC
	// Service is the DCP service of the request.
	Service ServiceID
	// Block is the option and suboption of a Set block (zero for a whole
	// request); Qualifier its BlockQualifier.
	Block     BlockID
	Qualifier uint16
	Outcome   AuditOutcome
	// Error is the BlockError of a refused Set block.
	Error BlockError
}

// String formats the event for a log line.
func (e AuditEvent) String() string {
	s := fmt.Sprintf("dcp audit: %s from %s", e.Service, e.Source)
	if e.Block != 0 {
		s += fmt.Sprintf(" block %s qualifier %d", e.Block, e.Qualifier)
	}
	s += " " + e.Outcome.String()
	if e.Error != BlockErrorNone {
		s += ": " + e.Error.String()
	}
	return s
}

// bucket is the token bucket of one source.
type bucket struct {
	mac     ethernet.MAC
	used    bool
	limited bool
	tokens  float64
	last    time.Time
}

// refill adds the tokens earned since the last request.
func (b *bucket) refill(l RateLimit, now time.Time) {
	if d := now.Sub(b.last); d > 0 {
		b.tokens += d.Seconds() * l.Rate
	}
	if burst := float64(l.burst()); b.tokens > burst {
		b.tokens = burst
	}
	b.last = now
}

func (l RateLimit) burst() int { return max(l.Burst, 1) }

// take spends a token. first reports the first refusal after an allowed
// request (the start of a rate-limited episode).
func (b *bucket) take() (ok, first bool) {
	if b.tokens >= 1 {
		b.tokens--
		b.limited = false
		return true, false
	}
	first = !b.limited
	b.limited = true
	return false, first
}

// limiter rate-limits by source MAC address in a fixed-size table. It is
// used by one goroutine.
type limiter struct {
	lim      RateLimit
	table    []bucket
	overflow bucket
}

func newLimiter(l RateLimit, sources int) *limiter {
	if l.Rate <= 0 {
		return nil
	}
	return &limiter{lim: l, table: make([]bucket, sources), overflow: bucket{tokens: float64(l.burst())}}
}

// allow reports whether a request from src may be served at now, and
// whether it is the first refusal of an episode. A nil limiter allows
// everything.
func (l *limiter) allow(src ethernet.MAC, now time.Time) (ok, first bool) {
	if l == nil {
		return true, false
	}
	var free, idle *bucket
	for i := range l.table {
		b := &l.table[i]
		switch {
		case b.used && b.mac == src:
			b.refill(l.lim, now)
			return b.take()
		case !b.used:
			if free == nil {
				free = b
			}
		case idle == nil:
			// A source whose bucket has refilled completely can be
			// forgotten: a new bucket for it would start full too.
			b.refill(l.lim, now)
			if b.tokens >= float64(l.lim.burst()) {
				idle = b
			}
		}
	}
	if free == nil {
		free = idle
	}
	if free == nil {
		l.overflow.refill(l.lim, now)
		return l.overflow.take()
	}
	*free = bucket{mac: src, used: true, tokens: float64(l.lim.burst()), last: now}
	return free.take()
}
