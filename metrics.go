// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"errors"
	"time"
)

// MetricsHooks receives the events of a Set that an application counts,
// times or alerts on, with any metrics library. Pass it with
// [WithMetricsHooks]. Every field is optional, and midflight ships no
// implementation. New fields may be added, so set fields by name (see
// "Status, metrics and logs" in the package docs).
//
// The hooks are called with no lock of the Set held, possibly several at
// once, so they must be safe for concurrent use. They may call the Set,
// but not [Set.Sync] (see "Errors and panics" in the package docs). They
// should return quickly, as they delay the update, the updater or the
// later updates.
//
// A panic in Changed is recovered and logged at Error with its stack (see
// [PanicError]); Init returns one of Changed for the values it delivers.
// Read, Rejected, WatchFailed and Folded must not panic: a panic reaches
// the goroutine that calls the hook, such as the caller of an update, and
// [Watch] and [Signal] recover and log those of their calls (see "Errors
// and panics" in the package docs).
//
// Keys and the values of [Source], [Trigger] and [RejectReason] are few
// and suit metric labels. Paths, origins and errors are unbounded and
// belong in logs. Gauges come from [Set.Status], read when the metrics are
// collected: "loaded" from [Status].Loaded, and the number of updates
// waiting to be delivered from [Status].Pending.
type MetricsHooks struct {
	// Read is called by the goroutine of each Init or Reload that reads
	// the sources, success or not. For Init, and the first successful
	// read after a failed Init, it comes once the observers have run, or
	// once its context is done while it waits for them; for other
	// reloads, possibly before them. A read stopped by its context, also
	// while it waits for another update to apply its values, is a failed
	// read; an Init or Reload whose context is done before it reads, also
	// while it waits for another reload, is not reported.
	//   - trigger: what read the sources.
	//   - d: how long reading the sources and applying them took, waits
	//     for other updates included.
	//   - changes: the number of values changed; 0 if the read failed.
	//   - err: the error of a failed read, which changed nothing.
	Read func(trigger Trigger, d time.Duration, changes int, err error)
	// Changed is called by the delivery goroutine for each value changed
	// by an update, before the observers of the var, one call at a time,
	// in the order the values were applied. For folded updates (see
	// Folded), each var gives one call, for its latest value, in the
	// order of the vars' latest changes.
	//   - key: the key of the var.
	//   - src: the source of the new value.
	Changed func(key string, src Source)
	// Rejected is called by the goroutine that made the change when an
	// override, the clearing of an override, a Set.Update (once for all
	// its changes) or a flag is refused. Errors of Init and Reload go to
	// Read. Errors of the program, not of values, are not reported:
	// unknown keys, flags set after Init, calls whose context is done
	// before they apply anything, and panics, which reach the caller.
	//   - key: the key of the var. For Set.Update, the var whose change
	//     was refused; if the checks of the Set refused the update, its
	//     only var, or "" if it changes several.
	//   - src: SourceOverride or SourceFlag.
	//   - reason: why the update was refused.
	//   - err: the error returned to the caller or to the flag package.
	Rejected func(key string, src Source, reason RejectReason, err error)
	// WatchFailed is called by the Watch updater when it starts failing
	// to find or read a file, and again when the error changes.
	// Set.Status reports the failure until the file is back.
	//   - path: the path of the file (see Set.Files).
	//   - err: why it cannot be watched.
	WatchFailed func(path string, err error)
	// Folded is called when updates are folded: once 1024 updates, or
	// 65,536 changes, wait to be delivered, as when an observer is stuck,
	// the next updates merge into one (see "Observing changes" in the
	// package docs). It is called by the goroutine that made an update
	// that folded (an override, the clearing of one, a Set.Update or a
	// reload), once the update is applied and has released its locks,
	// before it returns. Calls for several updates may overlap and come
	// in any order. A panic reaches the caller of the update, whose values
	// stay applied. The first fold of an episode is also logged at Warn.
	// An episode lasts until a run is delivered
	// without folding and leaves no folded update waiting, or no update
	// waits. A program that replicates its overrides should then resync
	// its peers with Set.Overrides, as the Set.OnOverride functions got
	// only the latest operation of each var.
	//   - updates: the number of updates that the update folded: all
	//     those merged at once when it starts a fold (1025 when 1024
	//     updates wait), or 1 when it merges into a fold that waits. The
	//     sum is the number of updates delivered folded.
	Folded func(updates int)
}

// A Trigger is what made a Set read its sources, reported to
// [MetricsHooks].Read. Values never change meaning; new ones may be added.
type Trigger int

const (
	// TriggerInit is a call to Set.Init.
	TriggerInit Trigger = iota + 1
	// TriggerReload is a call to Set.Reload, by the program or by one of
	// its own updaters.
	TriggerReload
	// TriggerWatch is the Watch updater, after a file changed.
	TriggerWatch
	// TriggerSignal is the Signal updater, after a signal.
	TriggerSignal
)

// String returns the name of the trigger, such as "watch", stable for use
// as a metric label.
func (t Trigger) String() string {
	switch t {
	case TriggerInit:
		return "init"
	case TriggerReload:
		return "reload"
	case TriggerWatch:
		return "watch"
	case TriggerSignal:
		return "signal"
	default:
		return "unknown"
	}
}

// A RejectReason is why an update was refused, reported to
// [MetricsHooks].Rejected. Values never change meaning; new ones may be
// added. The value 5, which RejectPanic had, is unused, so the others keep
// their values.
type RejectReason int

const (
	// RejectParse means the text of the value does not parse as its type.
	RejectParse RejectReason = iota + 1
	// RejectCheck means the value fails a check of its var (see Check
	// and Between).
	RejectCheck
	// RejectSetCheck means the values the update would give fail a check
	// of the Set (see Set.Check).
	RejectSetCheck
	// RejectRestartOnly means the var is restart-only (not Dynamic) and
	// the sources have been read.
	RejectRestartOnly
	_ // RejectPanic, removed: a panic of a check now reaches the caller
	// RejectRequired means the var is Required and the update, which
	// clears its override, would leave no source but its default to set
	// it (see Required).
	RejectRequired
)

// String returns the name of the reason, such as "set_check", stable for
// use as a metric label.
func (r RejectReason) String() string {
	switch r {
	case RejectParse:
		return "parse"
	case RejectCheck:
		return "check"
	case RejectSetCheck:
		return "set_check"
	case RejectRestartOnly:
		return "restart_only"
	case RejectRequired:
		return "required"
	default:
		return "unknown"
	}
}

// WithMetricsHooks returns an Option that reports the events of the Set to
// h (see [MetricsHooks]).
func WithMetricsHooks(h MetricsHooks) Option { return Option{func(o *options) { o.metrics = h }} }

// A checkError is the error of a check of a var, told apart from a parse
// error for the RejectReason.
type checkError struct{ err error }

func (e *checkError) Error() string { return e.err.Error() }
func (e *checkError) Unwrap() error { return e.err }

// rejectReason returns the reason of an error of parsing or checking text.
func rejectReason(err error) RejectReason {
	if _, ok := errors.AsType[*checkError](err); ok {
		return RejectCheck
	}
	return RejectParse
}

// hook calls fn, which calls the hook of s.metrics with the given name, and
// returns its panic, if any, as an *Error (see PanicError). Only the hooks
// that the delivery goroutine calls go through it: Changed. No lock of s
// may be held.
func (s *Set) hook(name string, fn func()) error {
	if p := catch(panicHook, fn); p != nil {
		return &Error{Origin: "MetricsHooks." + name, Err: p}
	}
	return nil
}

// metricRead reports a read of the sources by trigger that took d, changed
// changes values and failed with err, if not nil. A panic of the hook
// reaches the caller.
func (s *Set) metricRead(trigger Trigger, d time.Duration, changes int, err error) {
	if s.metrics.Read != nil {
		s.metrics.Read(trigger, d, changes, err)
	}
}

// metricChanged reports that the value of the var with the given key
// changed to one from src. It returns the panic of the hook, if any, as
// only the delivery goroutine calls it.
func (s *Set) metricChanged(key string, src Source) error {
	if s.metrics.Changed == nil {
		return nil
	}
	return s.hook("Changed", func() { s.metrics.Changed(key, src) })
}

// metricRejected reports an update refused with err. A panic of the hook
// reaches the caller.
func (s *Set) metricRejected(key string, src Source, reason RejectReason, err error) {
	if s.metrics.Rejected != nil {
		s.metrics.Rejected(key, src, reason, err)
	}
}

// metricWatchFailed reports a file that Watch cannot read. A panic of the
// hook reaches the caller, the Watch updater.
func (s *Set) metricWatchFailed(path string, err error) {
	if s.metrics.WatchFailed != nil {
		s.metrics.WatchFailed(path, err)
	}
}

// logPanics logs at Error, with its stack, each panic that err holds (see
// PanicError), such as those of the observers of an update that no Init
// waits for. No lock of s may be held, as the logger is user code.
func (s *Set) logPanics(err error) {
	if err == nil {
		return
	}
	for e := range Errors(err) {
		if p, ok := panicOf(e); ok {
			s.logPanic(e, p)
		}
	}
}

// logPanic logs e, the *Error of the panic p, at Error with its stack.
func (s *Set) logPanic(e *Error, p *PanicError) {
	msg := "midflight: observer panicked, values applied"
	switch p.kind {
	case panicHook:
		msg = "midflight: metrics hook panicked"
	case panicOnOverride:
		msg = "midflight: OnOverride function panicked, override applied"
	}
	args := make([]any, 0, 8)
	if e.Key != "" {
		args = append(args, "key", e.Key)
	}
	if e.Origin != "" {
		args = append(args, "origin", e.Origin)
	}
	args = append(args, "err", e)
	if len(p.Stack) > 0 { // none for a secret
		args = append(args, "stack", string(p.Stack))
	}
	s.logger().Error(msg, args...)
}
