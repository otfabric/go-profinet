// SPDX-License-Identifier: MIT

package logx

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-profinet"
	"github.com/otfabric/go-profinet/internal/guard"
)

// LaneSize is the number of entries a Lane holds before it drops.
const LaneSize = 256

// Lane delivers the entries of a component's Logger on a goroutine of its
// own, in their order. Logging through it never waits: an entry that
// does not fit in the lane's LaneSize entries is dropped and counted, and
// the count is logged as "log: N entries dropped" before the next entry
// delivered. A Logger call that panics or ends its goroutine is counted
// as failed and the lane goes on. A device and a controller log through a
// Lane, and so does every other component that is given a Logger, so
// that no goroutine of theirs waits for the application's Logger. Stats
// reports the counts without the Logger.
type Lane struct {
	q *guard.Queue[laneEntry]
	// reported is the drop count last reported to a Logger; only the
	// lane's goroutine uses it.
	reported uint64
}

// laneEntry is one entry: a printf line, a request entry (ctx set) or a
// FieldLogger entry (kv set), for the Logger to; or, with refresh set,
// no entry but a request to ask the Logger again which levels it takes.
type laneEntry struct {
	lv      *levels
	to      profinet.Logger
	ctx     context.Context
	kv      bool
	refresh bool
	level   Level
	msg     string
	args    []any
}

// NewLane starts a Lane.
func NewLane() *Lane {
	l := &Lane{}
	l.q = guard.NewQueue(LaneSize, l.deliver)
	return l
}

func (l *Lane) deliver(e laneEntry) {
	if e.refresh {
		e.lv.refresh()
		return
	}
	// The entries dropped since the last report are reported to the
	// Logger before the next entry.
	if n := l.q.Stats().Dropped; n != l.reported {
		d := n - l.reported
		l.reported = n
		e.to.Warnf("log: %d entries dropped", d)
	}
	e.deliver()
	e.lv.refresh()
}

// LevelEnabler is implemented by a Logger that can tell which levels it
// takes, with the method of slog.Logger (and slog.Handler):
// Enabled(ctx, level) for slog.LevelDebug, LevelInfo, LevelWarn and
// LevelError. A Logger that embeds a *slog.Logger has it.
type LevelEnabler interface {
	Enabled(ctx context.Context, level slog.Level) bool
}

// debugEnabler is implemented by a Logger that can tell whether it takes
// debug entries (NewSlogLogger's).
type debugEnabler interface{ DebugEnabled() bool }

// refreshEvery is how long the levels a Logger takes are kept, at most,
// while entries are skipped: the first entry skipped after it asks the
// lane's goroutine to ask the Logger again.
var refreshEvery = time.Second

// levels keeps, for the goroutines that log, the levels the Logger takes:
// they skip an entry of another level, without formatting it and without
// calling the Logger. Only the lane's goroutine asks the Logger: when it
// starts (NewLane's caller), after each entry it delivers, and when an
// entry was skipped refreshEvery after the last time, so that a level the
// Logger takes again is seen without an entry being delivered. A Logger
// that implements LevelEnabler is asked for every level, one with
// DebugEnabled (NewSlogLogger's) for Debug; any other takes every level.
type levels struct {
	le LevelEnabler
	de debugEnabler
	// enabled has bit lv set while level lv is taken.
	enabled atomic.Uint32
	// asked is the time (UnixNano) the Logger was last asked; pending is
	// set while a refresh is queued.
	asked   atomic.Int64
	pending atomic.Bool
}

// allLevels has the bit of every Level set.
const allLevels = 1<<Debug | 1<<Info | 1<<Warn | 1<<Error

func newLevels(to profinet.Logger) *levels {
	l := &levels{}
	l.enabled.Store(allLevels)
	if le, ok := to.(LevelEnabler); ok {
		l.le = le
	} else if de, ok := to.(debugEnabler); ok {
		l.de = de
	}
	l.refresh()
	return l
}

// slogLevel is the slog level of lv.
func slogLevel(lv Level) slog.Level {
	switch lv {
	case Debug:
		return slog.LevelDebug
	case Info:
		return slog.LevelInfo
	case Warn:
		return slog.LevelWarn
	default:
		return slog.LevelError
	}
}

// refresh asks the Logger which levels it takes. It runs on the lane's
// goroutine, and once on the goroutine that creates the lane's Logger.
func (l *levels) refresh() {
	defer l.pending.Store(false)
	l.asked.Store(time.Now().UnixNano())
	switch {
	case l.le != nil:
		var en uint32
		for _, lv := range []Level{Debug, Info, Warn, Error} {
			if l.le.Enabled(context.Background(), slogLevel(lv)) {
				en |= 1 << lv
			}
		}
		l.enabled.Store(en)
	case l.de != nil:
		en := uint32(allLevels &^ (1 << Debug))
		if l.de.DebugEnabled() {
			en |= 1 << Debug
		}
		l.enabled.Store(en)
	default: // every level is taken
	}
}

// asks reports whether the Logger can be asked which levels it takes.
func (l *levels) asks() bool { return l.le != nil || l.de != nil }

// skip reports whether an entry of level lv is not taken.
func (l *levels) skip(lv Level) bool { return l.enabled.Load()&(1<<lv) == 0 }

// stale reports, for an entry skipped, whether the lane's goroutine
// should ask the Logger again; at most one such request is queued.
func (l *levels) stale() bool {
	if !l.asks() || time.Now().UnixNano()-l.asked.Load() < int64(refreshEvery) {
		return false
	}
	return l.pending.CompareAndSwap(false, true)
}

func (e *laneEntry) deliver() {
	switch {
	case e.ctx != nil:
		Log(e.ctx, e.to, e.level, e.msg, e.args...)
	case e.kv:
		fl := e.to.(profinet.FieldLogger)
		switch e.level {
		case Debug:
			fl.DebugKV(e.msg, e.args...)
		case Info:
			fl.InfoKV(e.msg, e.args...)
		case Warn:
			fl.WarnKV(e.msg, e.args...)
		default:
			fl.ErrorKV(e.msg, e.args...)
		}
	default:
		switch e.level {
		case Debug:
			e.to.Debugf("%s", e.msg)
		case Info:
			e.to.Infof("%s", e.msg)
		case Warn:
			e.to.Warnf("%s", e.msg)
		default:
			e.to.Errorf("%s", e.msg)
		}
	}
}

func (l *Lane) put(e laneEntry) { l.q.Post(e) }

// skip reports whether an entry of level lv, for the Logger whose levels
// are lv, is skipped; when the levels are stale it asks the lane's
// goroutine to refresh them. The request is not an entry: it is not
// delivered to the Logger, and one that does not fit is dropped and
// counted as an entry would be.
func (l *Lane) skip(lvl *levels, to profinet.Logger, lv Level) bool {
	if !lvl.skip(lv) {
		return false
	}
	if lvl.stale() && !l.q.Post(laneEntry{lv: lvl, to: to, refresh: true}) {
		lvl.pending.Store(false)
	}
	return true
}

// Enabled reports whether an entry of level lv logged to log is taken:
// false for a nil log and for profinet.NopLogger, and for a Logger of a
// lane while its Logger does not take lv (see Lane.Logger); true
// otherwise. A caller on a shared goroutine checks it before it builds
// the arguments of an entry. It never calls the application's Logger.
func Enabled(log profinet.Logger, lv Level) bool {
	switch g := log.(type) {
	case nil:
		return false
	case laneLogger:
		return !g.l.skip(g.lvl, g.to, lv)
	case laneFieldLogger:
		return !g.l.skip(g.lvl, g.to, lv)
	default:
		return log != profinet.NopLogger()
	}
}

// Dropped returns the number of entries dropped: those that did not fit,
// those logged after Close and those still queued when Close stopped
// waiting.
func (l *Lane) Dropped() uint64 { return l.q.Stats().Dropped }

// Stats returns the counts of the lane.
func (l *Lane) Stats() profinet.ObservationStats { return l.q.Stats() }

// Close delivers the entries queued and stops the lane, waiting at most
// bound. Past it, the entries not yet delivered are dropped and counted,
// and the Logger call in progress, if any, is abandoned and counted: it
// ends on the lane's goroutine. Entries logged after Close are dropped
// and counted. Close reports whether the lane stopped within the bound.
// It is safe to call more than once.
func (l *Lane) Close(bound time.Duration) bool { return l.q.Close(bound) }

// Owned returns a Lane and the Logger to log through it for a component
// given the Logger to: none (nil Lane, NopLogger) when to is nil, to
// itself when it is a Logger of a lane already (the lane's owner closes
// it), and a new Lane otherwise, which the component closes.
func Owned(to profinet.Logger) (*Lane, profinet.Logger) {
	switch to.(type) {
	case nil:
		return nil, profinet.NopLogger()
	case laneLogger, laneFieldLogger:
		return nil, to
	}
	l := NewLane()
	return l, l.Logger(to)
}

// CloseOwned closes a Lane Owned returned, if any, waiting at most bound.
func CloseOwned(l *Lane, bound time.Duration) {
	if l != nil {
		l.Close(bound)
	}
}

// StatsOf returns the counts of a Lane Owned returned; zero for none.
func StatsOf(l *Lane) profinet.ObservationStats {
	if l == nil {
		return profinet.ObservationStats{}
	}
	return l.Stats()
}

// Logger returns a Logger that logs to to through the lane. It
// implements profinet.ContextLogger, and profinet.FieldLogger when to
// does; the entries reach to as they would have without the lane. When
// to implements LevelEnabler, or has a DebugEnabled method
// (NewSlogLogger's), the levels it takes are kept and the entries of
// other levels are skipped, unformatted, on the caller's goroutine (see
// levels for when to is asked again). A nil to, or a Logger of a lane,
// is returned unchanged.
func (l *Lane) Logger(to profinet.Logger) profinet.Logger {
	switch to.(type) {
	case nil, laneLogger, laneFieldLogger:
		return to
	}
	g := laneLogger{l, to, newLevels(to)}
	if _, ok := to.(profinet.FieldLogger); ok {
		return laneFieldLogger{g}
	}
	return g
}

type laneLogger struct {
	l   *Lane
	to  profinet.Logger
	lvl *levels
}

func (g laneLogger) printf(lv Level, f string, a []any) {
	if g.l.skip(g.lvl, g.to, lv) {
		return
	}
	g.l.put(laneEntry{lv: g.lvl, to: g.to, level: lv, msg: fmt.Sprintf(f, a...)})
}

func (g laneLogger) Debugf(f string, a ...any) { g.printf(Debug, f, a) }
func (g laneLogger) Infof(f string, a ...any)  { g.printf(Info, f, a) }
func (g laneLogger) Warnf(f string, a ...any)  { g.printf(Warn, f, a) }
func (g laneLogger) Errorf(f string, a ...any) { g.printf(Error, f, a) }

func (g laneLogger) request(ctx context.Context, lv Level, msg string, kv []any) {
	if g.l.skip(g.lvl, g.to, lv) {
		return
	}
	g.l.put(laneEntry{lv: g.lvl, to: g.to, ctx: ctx, level: lv, msg: msg, args: kv})
}

func (g laneLogger) DebugContext(ctx context.Context, msg string, kv ...any) {
	g.request(ctx, Debug, msg, kv)
}

func (g laneLogger) InfoContext(ctx context.Context, msg string, kv ...any) {
	g.request(ctx, Info, msg, kv)
}

func (g laneLogger) WarnContext(ctx context.Context, msg string, kv ...any) {
	g.request(ctx, Warn, msg, kv)
}

func (g laneLogger) ErrorContext(ctx context.Context, msg string, kv ...any) {
	g.request(ctx, Error, msg, kv)
}

// laneFieldLogger is the lane's Logger for a profinet.FieldLogger.
type laneFieldLogger struct{ laneLogger }

func (g laneFieldLogger) field(lv Level, msg string, kv []any) {
	if g.l.skip(g.lvl, g.to, lv) {
		return
	}
	g.l.put(laneEntry{lv: g.lvl, to: g.to, kv: true, level: lv, msg: msg, args: kv})
}

func (g laneFieldLogger) DebugKV(msg string, kv ...any) { g.field(Debug, msg, kv) }
func (g laneFieldLogger) InfoKV(msg string, kv ...any)  { g.field(Info, msg, kv) }
func (g laneFieldLogger) WarnKV(msg string, kv ...any)  { g.field(Warn, msg, kv) }
func (g laneFieldLogger) ErrorKV(msg string, kv ...any) { g.field(Error, msg, kv) }

// With returns a lane Logger for the FieldLogger's With, which it calls
// on the caller's goroutine; the library itself never calls With.
func (g laneFieldLogger) With(kv ...any) profinet.FieldLogger {
	return laneFieldLogger{laneLogger{g.l, g.to.(profinet.FieldLogger).With(kv...), g.lvl}}
}
