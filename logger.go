// SPDX-License-Identifier: MIT

package profinet

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"os"
)

// Logger is the logging interface accepted by controllers, devices and the protocol engines.
// Implement it to integrate any logging library.
//
// Logging is silent by default. A controller and a device call the Logger
// on a goroutine of their own, through a bounded queue: an entry that
// does not fit is dropped and the count is logged before the next entry
// (OBSERVABILITY.md). Components used on their own (rpc, dcp, lldp, mrp,
// snmp, the bridge) do the same with a queue of their own. The queue
// holds 256 entries; the calls of one component never overlap. A Logger
// that blocks holds only that goroutine: the component goes on, and the
// entries that do not fit are dropped and counted. Close waits for the
// queue within the component's own bound and then abandons the call in
// progress, which ends on its goroutine when the Logger returns; the
// entries still queued are dropped. The one exception is the Logger of a controller.RecordClient made with
// NewRecordClientWith: the client has no goroutine, and logs a refusal on
// the goroutine of the call it refuses, before that call returns. A Logger with
// a method Enabled(context.Context, slog.Level) bool, or DebugEnabled()
// bool for Debug only, has the entries of the levels it does not take
// skipped before they are built (NewSlogLogger's has both).
type Logger interface {
	Debugf(format string, args ...any)
	Infof(format string, args ...any)
	Warnf(format string, args ...any)
	Errorf(format string, args ...any)
}

// NopLogger returns a Logger that discards everything.
func NopLogger() Logger { return nopLogger{} }

type nopLogger struct{}

func (nopLogger) Debugf(string, ...any) {}
func (nopLogger) Infof(string, ...any)  {}
func (nopLogger) Warnf(string, ...any)  {}
func (nopLogger) Errorf(string, ...any) {}

// NewStdLogger wraps a standard library logger. Each message is prefixed
// with its level. A nil l logs to os.Stderr with the standard flags.
func NewStdLogger(l *log.Logger) Logger {
	if l == nil {
		l = log.New(os.Stderr, "", log.LstdFlags)
	}
	return stdLogger{l}
}

type stdLogger struct{ l *log.Logger }

func (s stdLogger) Debugf(f string, a ...any) { s.l.Printf("DEBUG "+f, a...) }
func (s stdLogger) Infof(f string, a ...any)  { s.l.Printf("INFO  "+f, a...) }
func (s stdLogger) Warnf(f string, a ...any)  { s.l.Printf("WARN  "+f, a...) }
func (s stdLogger) Errorf(f string, a ...any) { s.l.Printf("ERROR "+f, a...) }

// FieldLogger extends [Logger] with structured key-value logging.
// [NewSlogLogger] returns such a logger. The library finds it by a type
// assertion on the configured Logger and logs through it, as a constant
// message with fields: the DCP responder's audit event (dcp.Policy.Audit,
// message "dcp audit", fields "source", "service", "outcome", "block",
// "qualifier" and "error"), and the entries that belong to a request (see
// [ContextLogger]) when the Logger is not a ContextLogger. Every other
// entry is logged through the printf methods. A wrapper around a
// FieldLogger must implement FieldLogger itself to keep the fields.
//
// keysAndValues alternate string keys and values, as in log/slog.
type FieldLogger interface {
	Logger

	// With returns a logger that adds the given fields to every entry.
	With(keysAndValues ...any) FieldLogger

	DebugKV(msg string, keysAndValues ...any)
	InfoKV(msg string, keysAndValues ...any)
	WarnKV(msg string, keysAndValues ...any)
	ErrorKV(msg string, keysAndValues ...any)
}

// ContextLogger extends [Logger] with context-aware structured logging, so
// that a handler can pick trace and span identifiers out of the context.
// NewSlogLogger's result implements it. When the configured Logger
// implements it, the entries that belong to a request are logged through
// it, as a constant message with fields, with the context the request was
// called with: an application's call (a refusal of an allow-list, a DCP
// Identify, a re-parameterization) with the caller's context, a peer's
// request (an RPC call a device or rpc.Server serves, a decision on a
// Connect, a record or a DCP Set) with the context its handler or
// decision gets. OBSERVABILITY.md lists them. Without it such an entry
// goes to FieldLogger, else to the printf method of its level as
// "message key=value ...". Entries that belong to no request (the
// lifecycles, the background goroutines) use the printf methods.
type ContextLogger interface {
	Logger

	DebugContext(ctx context.Context, msg string, keysAndValues ...any)
	InfoContext(ctx context.Context, msg string, keysAndValues ...any)
	WarnContext(ctx context.Context, msg string, keysAndValues ...any)
	ErrorContext(ctx context.Context, msg string, keysAndValues ...any)
}

// NewSlogLogger wraps a slog.Handler. The result implements [FieldLogger] and
// [ContextLogger], so the library logs structured fields through it; messages
// are only built when the handler is enabled for their level. A nil handler
// returns a no-op logger.
func NewSlogLogger(h slog.Handler) Logger {
	if h == nil {
		return nopLogger{}
	}
	return &slogLogger{h: h, l: slog.New(h)}
}

// NewSlogFieldLogger is [NewSlogLogger] with the result typed as a
// [FieldLogger], for callers that want to add fields with With before handing
// the logger to a controller or device. A nil handler returns a no-op logger.
func NewSlogFieldLogger(h slog.Handler) FieldLogger {
	if h == nil {
		return nopFieldLogger{}
	}
	return &slogLogger{h: h, l: slog.New(h)}
}

type nopFieldLogger struct{ nopLogger }

func (n nopFieldLogger) With(...any) FieldLogger { return n }
func (nopFieldLogger) DebugKV(string, ...any)    {}
func (nopFieldLogger) InfoKV(string, ...any)     {}
func (nopFieldLogger) WarnKV(string, ...any)     {}
func (nopFieldLogger) ErrorKV(string, ...any)    {}

type slogLogger struct {
	h slog.Handler
	l *slog.Logger
}

func (s *slogLogger) logf(level slog.Level, f string, a []any) {
	if s.h.Enabled(context.Background(), level) {
		s.l.Log(context.Background(), level, fmt.Sprintf(f, a...))
	}
}

func (s *slogLogger) Debugf(f string, a ...any) { s.logf(slog.LevelDebug, f, a) }
func (s *slogLogger) Infof(f string, a ...any)  { s.logf(slog.LevelInfo, f, a) }
func (s *slogLogger) Warnf(f string, a ...any)  { s.logf(slog.LevelWarn, f, a) }
func (s *slogLogger) Errorf(f string, a ...any) { s.logf(slog.LevelError, f, a) }

func (s *slogLogger) With(kv ...any) FieldLogger {
	l := s.l.With(kv...)
	return &slogLogger{h: l.Handler(), l: l}
}

func (s *slogLogger) DebugKV(msg string, kv ...any) { s.l.Debug(msg, kv...) }
func (s *slogLogger) InfoKV(msg string, kv ...any)  { s.l.Info(msg, kv...) }
func (s *slogLogger) WarnKV(msg string, kv ...any)  { s.l.Warn(msg, kv...) }
func (s *slogLogger) ErrorKV(msg string, kv ...any) { s.l.Error(msg, kv...) }

func (s *slogLogger) DebugContext(ctx context.Context, msg string, kv ...any) {
	s.l.DebugContext(ctx, msg, kv...)
}
func (s *slogLogger) InfoContext(ctx context.Context, msg string, kv ...any) {
	s.l.InfoContext(ctx, msg, kv...)
}
func (s *slogLogger) WarnContext(ctx context.Context, msg string, kv ...any) {
	s.l.WarnContext(ctx, msg, kv...)
}
func (s *slogLogger) ErrorContext(ctx context.Context, msg string, kv ...any) {
	s.l.ErrorContext(ctx, msg, kv...)
}

// DebugEnabled reports whether the handler takes debug entries. Enabled
// answers for every level and is used when present.
func (s *slogLogger) DebugEnabled() bool { return s.h.Enabled(context.Background(), slog.LevelDebug) }

// Enabled reports whether the handler takes entries of level l. A
// component that logs through a Logger with this method skips, without
// building them, the entries of every level the handler does not take;
// it asks again at most once a second, on the goroutine that delivers
// its entries, never on a protocol goroutine.
func (s *slogLogger) Enabled(ctx context.Context, l slog.Level) bool { return s.h.Enabled(ctx, l) }
