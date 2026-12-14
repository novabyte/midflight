// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"log/slog"
)

// LevelTrace is the level of the detailed records of a Set: the sources
// that Init and Reload read, the updates and their checks, the observers
// notified, and the polls and signals of the updaters. A Set writes them
// only if the handler of its logger (see [WithLogger]) enables this
// level, never without a logger:
//
//	h := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: midflight.LevelTrace})
//	cfg := midflight.New(midflight.WithLogger(slog.New(h)))
//
// Trace records show keys, sources and origins, never the value of a
// var. slog prints the level as DEBUG-4 unless a ReplaceAttr function
// names it. To switch tracing on and off at runtime, give the handler a
// [slog.LevelVar] and set it to LevelTrace.
const LevelTrace = slog.LevelDebug - 4

// defaultLogger is the logger of a Set without a logger of its own (see
// WithLogger). It sends the records at slog.LevelWarn and above to the
// handler of slog.Default, looked up for each record, and drops the
// others.
var defaultLogger = slog.New(defaultHandler{})

// A defaultHandler is the handler of defaultLogger. It enables the levels
// from slog.LevelWarn up that its destination enables, and passes their
// records to it. The destination is dest or, if dest is nil, the handler
// of slog.Default at the time of the call, so that a program that calls
// slog.SetDefault after New (as one with a package-level Set does) gets
// the records. It never enables slog.LevelInfo or LevelTrace, so a Set
// without a logger does none of the work of those records. Checking a
// level allocates nothing.
type defaultHandler struct {
	dest slog.Handler
}

// handler returns the destination of the records of h: h.dest, or the
// handler of slog.Default.
func (h defaultHandler) handler() slog.Handler {
	if h.dest != nil {
		return h.dest
	}
	return slog.Default().Handler()
}

// Enabled reports whether level is slog.LevelWarn or above and enabled by
// the destination of h.
func (h defaultHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= slog.LevelWarn && h.handler().Enabled(ctx, level)
}

// Handle passes r to the destination of h.
func (h defaultHandler) Handle(ctx context.Context, r slog.Record) error {
	return h.handler().Handle(ctx, r)
}

// WithAttrs returns a defaultHandler whose destination is the current
// destination of h with attrs added, or h itself if attrs is empty. Like
// slog.With, it fixes the default logger of the time it is called.
func (h defaultHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	return defaultHandler{dest: h.handler().WithAttrs(attrs)}
}

// WithGroup returns a defaultHandler whose destination is the current
// destination of h with the group name opened, as WithAttrs does, or h
// itself if name is empty.
func (h defaultHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return defaultHandler{dest: h.handler().WithGroup(name)}
}

// SetLogger makes l the logger of s, in place of the one given to
// [WithLogger] or to an earlier SetLogger, for a program that builds its
// logger from its configuration, after Init. A nil l gives s the logger of
// a Set without WithLogger: its Warn and Error records go to
// [slog.Default] (see "Status, metrics and logs" in the package docs).
//
// SetLogger may be called at any time, also while updates are applied or
// delivered, by an observer or by code that an update runs. It takes no
// lock and does not wait. Each record goes to the logger of s at the time
// it is written: a record written after SetLogger returns goes to l, also
// the record of a change applied before but delivered after. A record
// being written while SetLogger runs may go to either logger.
func (s *Set) SetLogger(l *slog.Logger) { s.log.Store(l) }

// logger returns the logger of s: the one given to SetLogger or, before
// SetLogger, to WithLogger, or else, if none or nil, defaultLogger. In
// tests, the logDest hook replaces slog.Default as its destination (see
// testHooks). It takes no lock, so that it can be called while any lock
// of s is held; a function that writes several records calls it for each,
// so that they follow SetLogger. Its result must not be called with s.mu
// held, as the logger is user code.
func (s *Set) logger() *slog.Logger {
	if l := s.log.Load(); l != nil {
		return l
	}
	if s.hooks != nil && s.hooks.logDefault != nil {
		return s.hooks.logDefault
	}
	return defaultLogger
}

// trace logs a record at LevelTrace, if the logger enables it. s.mu must
// not be held, as the logger is user code.
func (s *Set) trace(ctx context.Context, msg string, args ...any) {
	if l := s.logger(); l.Enabled(ctx, LevelTrace) {
		l.Log(ctx, LevelTrace, msg, args...)
	}
}
