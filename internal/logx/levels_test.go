// SPDX-License-Identifier: MIT

package logx

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-profinet"
)

// levelLogger is a Logger with LevelEnabler: it takes the levels from min
// up and counts its calls.
type levelLogger struct {
	min     atomic.Int64
	asked   atomic.Int32
	mu      sync.Mutex
	entries []string
}

func (l *levelLogger) Enabled(_ context.Context, lv slog.Level) bool {
	l.asked.Add(1)
	return int64(lv) >= l.min.Load()
}

func (l *levelLogger) add(f string) {
	l.mu.Lock()
	l.entries = append(l.entries, f)
	l.mu.Unlock()
}

func (l *levelLogger) got() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.entries...)
}

func (l *levelLogger) Debugf(f string, _ ...any) { l.add(f) }
func (l *levelLogger) Infof(f string, _ ...any)  { l.add(f) }
func (l *levelLogger) Warnf(f string, _ ...any)  { l.add(f) }
func (l *levelLogger) Errorf(f string, _ ...any) { l.add(f) }

// formatted counts the times it is formatted.
type formatted struct{ n *atomic.Int32 }

func (f formatted) String() string { f.n.Add(1); return "x" }

// TestLevelEnablerFilters: entries of a level the Logger does not take
// are skipped on the caller's goroutine: not formatted, not queued, the
// Logger not called; Enabled reports it.
func TestLevelEnablerFilters(t *testing.T) {
	to := &levelLogger{}
	to.min.Store(int64(slog.LevelWarn))
	l := NewLane()
	t.Cleanup(func() { l.Close(time.Second) })
	g := l.Logger(to)
	var n atomic.Int32
	g.Debugf("d %v", formatted{&n})
	g.Infof("i %v", formatted{&n})
	Log(context.Background(), g, Info, "req", "k", formatted{&n})
	if Enabled(g, Info) || Enabled(g, Debug) || !Enabled(g, Warn) || !Enabled(g, Error) {
		t.Fatal("Enabled does not follow the Logger's levels")
	}
	g.Warnf("w %v", formatted{&n})
	<-l.q.Drained()
	if got := to.got(); len(got) != 1 || got[0] != "%s" {
		t.Fatalf("entries %q", got)
	}
	if n.Load() != 1 {
		t.Fatalf("formatted %d times, want 1 (the Warn entry)", n.Load())
	}
}

// TestLevelsRefreshWithoutDelivery: a level the Logger takes again is seen
// although no entry was delivered meanwhile: a skipped entry asks the
// lane's goroutine to ask the Logger again, once its answer is
// refreshEvery old; the request is not an entry.
func TestLevelsRefreshWithoutDelivery(t *testing.T) {
	old := refreshEvery
	refreshEvery = 0
	t.Cleanup(func() { refreshEvery = old })
	to := &levelLogger{}
	to.min.Store(int64(slog.LevelWarn))
	l := NewLane()
	t.Cleanup(func() { l.Close(time.Second) })
	g := l.Logger(to)
	g.Infof("skipped")
	<-l.q.Drained()
	to.min.Store(int64(slog.LevelInfo))
	g.Infof("skipped, asks again")
	<-l.q.Drained()
	g.Infof("taken")
	<-l.q.Drained()
	if got := to.got(); len(got) != 1 {
		t.Fatalf("entries %q", got)
	}
	if s := l.Stats(); s.Dropped != 0 {
		t.Fatalf("stats %+v", s)
	}
}

// TestLevelsNotAskedOnCaller: the caller's goroutine never asks the
// Logger while its answer is fresh, and at most one request is queued.
func TestLevelsNotAskedOnCaller(t *testing.T) {
	to := &levelLogger{}
	to.min.Store(int64(slog.LevelError))
	l := NewLane()
	t.Cleanup(func() { l.Close(time.Second) })
	g := l.Logger(to)
	before := to.asked.Load()
	for range 1000 {
		g.Infof("skipped")
	}
	<-l.q.Drained()
	if got := to.asked.Load() - before; got > 4 {
		t.Fatalf("asked %d times for 1000 skipped entries", got)
	}
}

// debugOnly reports DebugEnabled only.
type debugOnly struct {
	levelLoggerNoEnabled
	debug atomic.Bool
}

type levelLoggerNoEnabled struct{ n atomic.Int32 }

func (l *levelLoggerNoEnabled) Debugf(string, ...any) { l.n.Add(1) }
func (l *levelLoggerNoEnabled) Infof(string, ...any)  { l.n.Add(1) }
func (l *levelLoggerNoEnabled) Warnf(string, ...any)  { l.n.Add(1) }
func (l *levelLoggerNoEnabled) Errorf(string, ...any) { l.n.Add(1) }

func (d *debugOnly) DebugEnabled() bool { return d.debug.Load() }

// TestDebugEnabledRefresh: a Logger with DebugEnabled only has its Debug
// level kept and asked again without a delivery; its other levels are
// taken.
func TestDebugEnabledRefresh(t *testing.T) {
	old := refreshEvery
	refreshEvery = 0
	t.Cleanup(func() { refreshEvery = old })
	to := &debugOnly{}
	l := NewLane()
	t.Cleanup(func() { l.Close(time.Second) })
	g := l.Logger(to)
	if Enabled(g, Debug) || !Enabled(g, Info) {
		t.Fatal("levels")
	}
	<-l.q.Drained()
	to.debug.Store(true)
	g.Debugf("skipped, asks again")
	<-l.q.Drained()
	g.Debugf("taken")
	<-l.q.Drained()
	if to.n.Load() != 1 {
		t.Fatalf("%d entries", to.n.Load())
	}
}

// TestEnabledOther: nil and NopLogger take nothing; a Logger outside a
// lane is taken to take everything.
func TestEnabledOther(t *testing.T) {
	if Enabled(nil, Error) || Enabled(profinet.NopLogger(), Error) {
		t.Fatal("nil or NopLogger enabled")
	}
	if !Enabled(&levelLoggerNoEnabled{}, Debug) {
		t.Fatal("a plain Logger disabled")
	}
	if slogLevel(Warn) != slog.LevelWarn || slogLevel(Error) != slog.LevelError {
		t.Fatal("slogLevel")
	}
}
