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
// but [Set.Sync] called from the delivery goroutine while updates wait
// returns an error that wraps [ErrReentrant]. They should return quickly,
// as they delay the update, the updater or the later updates.
//
// A panic in a hook is recovered (see [PanicError]). Init returns it;
// after Init, it is logged at Error and reported to Panicked. A panic of
// Panicked is only logged; one of QueueDepth or Folded is logged and
// reported to Panicked, also during Init.
//
// Keys and the values of [Source], [Trigger], [RejectReason] and
// [PanicKind] are few and suit metric labels. Paths, origins and errors
// are unbounded and belong in logs. Gauges such as "loaded" come from
// [Set.Status], read when the metrics are collected.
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
	//   - err: the error of a failed read, which changed nothing. It may
	//     hold the panic of a check or an unmarshaler, never one of an
	//     observer.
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
	// unknown keys, flags set after Init, calls that get ErrReentrant,
	// and calls whose context is done before they apply anything.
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
	// Panicked is called for each panic of the program's code that the
	// Set recovered (see PanicError), whether it failed an update or
	// came once the values were applied, also past the 100 errors that
	// Init and Reload return. It is called by the delivery goroutine for
	// code run there after Init, otherwise by the goroutine whose call
	// caused it.
	//   - key: the key of the var whose check, Equal or Clone function,
	//     marshaler, unmarshaler or observer panicked, or the only var of
	//     a Set.OnOverride call that panicked. It is "" for the checks and
	//     observers of the Set, a Set.OnOverride call with several
	//     operations, and the hooks of MetricsHooks.
	//   - kind: the kind of code that panicked.
	//   - err: the *Error of the panic; its Err is a *PanicError with
	//     the value and stack.
	Panicked func(key string, kind PanicKind, err error)
	// QueueDepth is called when the number of updates applied and not
	// yet delivered changes, those being delivered included: by the
	// goroutine that made an update, once it is applied, and by the
	// delivery goroutine, once it has delivered some. Its calls never
	// overlap and follow the changes in order, but a number that changes
	// again before it is reported may be skipped. The last call gives the
	// current number, 0 once every update is delivered; Set.Sync does
	// not wait for that call. A number that stays high means that
	// observers, Set.OnOverride functions, the logger or Changed are too
	// slow for the rate of updates. Folded updates count one each, so the
	// number may grow past 1024 while the memory they hold does not.
	//   - depth: the number of updates.
	QueueDepth func(depth int)
	// Folded is called when updates are folded: once 1024 notifications
	// wait to be delivered, as when an observer is stuck, the next
	// updates merge into one (see "Observing changes" in the package
	// docs). It is called by the same goroutines as QueueDepth, just
	// before it when both report, and their calls never overlap. The
	// first fold of an episode is also logged at Warn. An episode lasts
	// until a run is delivered without folding and leaves no folded
	// update waiting, or no update waits. A program that replicates its
	// overrides should then resync its peers with Set.Overrides, as
	// the Set.OnOverride functions got only the latest operation of each
	// var.
	//   - updates: the number of updates folded since the previous call.
	//     The sum is the number of updates delivered folded; the first
	//     call of an episode counts at least the 1025 merged at once.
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
// added.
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
	// RejectPanic means code of the program that the update called, such
	// as a check or an unmarshaler, panicked (see PanicError).
	RejectPanic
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
	case RejectPanic:
		return "panic"
	case RejectRequired:
		return "required"
	default:
		return "unknown"
	}
}

// A PanicKind is the kind of the program's code whose panic a Set
// recovered, reported to [MetricsHooks].Panicked. Values never change
// meaning; new ones may be added.
type PanicKind int

const (
	// PanicCheck is a check of a var (see Check).
	PanicCheck PanicKind = iota + 1
	// PanicSetCheck is a check of the Set (see Set.Check).
	PanicSetCheck
	// PanicEqual is a function of WithEqual, which compares a value with
	// the current one.
	PanicEqual
	// PanicUnmarshal is an unmarshaler, such as an UnmarshalText or
	// UnmarshalYAML method, called to read a value from a file or text.
	PanicUnmarshal
	// PanicObserver is an observer (see Var.Observe, Set.Observe and
	// Group.Observe), called once the values are applied.
	PanicObserver
	// PanicMetrics is a function of MetricsHooks.
	PanicMetrics
	// PanicOnOverride is a function given to Set.OnOverride, called once
	// the override is applied.
	PanicOnOverride
	// PanicClone is a function of WithClone, called to copy a value given
	// to Var.Override or Tx.Override, the value that a source of a struct
	// or map var is read onto, or a value given to an observer or a
	// Set.OnOverride function (see "Reading values" in the package docs).
	PanicClone
	// PanicMarshal is a method that formats a value as text, such as
	// MarshalText or MarshalYAML, called to log a value of an update. The
	// update stays applied, and the record shows a placeholder.
	PanicMarshal
)

// String returns the name of the kind, such as "set_check", stable for
// use as a metric label.
func (k PanicKind) String() string {
	switch k {
	case PanicCheck:
		return "check"
	case PanicSetCheck:
		return "set_check"
	case PanicEqual:
		return "equal"
	case PanicUnmarshal:
		return "unmarshal"
	case PanicObserver:
		return "observer"
	case PanicMetrics:
		return "metrics"
	case PanicOnOverride:
		return "on_override"
	case PanicClone:
		return "clone"
	case PanicMarshal:
		return "marshal"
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
	if _, ok := panicOf(err); ok {
		return RejectPanic
	}
	if _, ok := errors.AsType[*checkError](err); ok {
		return RejectCheck
	}
	return RejectParse
}

// hook calls fn, which calls the hook of s.metrics with the given name, and
// returns its panic, if any, as an *Error. No lock of s may be held.
func (s *Set) hook(name string, fn func()) error {
	if p := catch(PanicMetrics, fn); p != nil {
		return &Error{Origin: "MetricsHooks." + name, Err: p}
	}
	return nil
}

// metricRead reports a read of the sources by trigger that took d, changed
// changes values and failed with err, if not nil. It returns the panic of
// the hook, if any.
func (s *Set) metricRead(trigger Trigger, d time.Duration, changes int, err error) error {
	if s.metrics.Read == nil {
		return nil
	}
	return s.hook("Read", func() { s.metrics.Read(trigger, d, changes, err) })
}

// metricChanged reports that the value of the var with the given key
// changed to one from src. It returns the panic of the hook, if any.
func (s *Set) metricChanged(key string, src Source) error {
	if s.metrics.Changed == nil {
		return nil
	}
	return s.hook("Changed", func() { s.metrics.Changed(key, src) })
}

// metricRejected reports an update refused with err, and the panics that
// err holds. It logs and reports the panic of the hook, if any.
func (s *Set) metricRejected(key string, src Source, reason RejectReason, err error) {
	s.reportPanics(err, false)
	if s.metrics.Rejected == nil {
		return
	}
	s.reportPanics(s.hook("Rejected", func() { s.metrics.Rejected(key, src, reason, err) }), true)
}

// metricWatchFailed reports a file that Watch cannot read. It logs and
// reports the panic of the hook, if any.
func (s *Set) metricWatchFailed(path string, err error) {
	if s.metrics.WatchFailed == nil {
		return
	}
	s.reportPanics(s.hook("WatchFailed", func() { s.metrics.WatchFailed(path, err) }), true)
}

// reportPanics reports each panic that err holds to MetricsHooks.Panicked,
// including those past the errors that err counts (see allErrors). If log
// is true, as for panics once the values are applied, it also logs each
// at Error with its stack.
func (s *Set) reportPanics(err error, log bool) {
	if err == nil {
		return
	}
	for e := range allErrors(err) {
		p, ok := panicOf(e)
		if !ok {
			continue
		}
		if log {
			s.logPanic(e, p)
		}
		if s.metrics.Panicked != nil {
			if err := s.hook("Panicked", func() { s.metrics.Panicked(e.Key, p.kind, e) }); err != nil {
				e := err.(*Error)
				s.logPanic(e, e.Err.(*PanicError)) // only logged, so it cannot recur
			}
		}
	}
}

// logPanic logs e, the *Error of the panic p, at Error with its stack.
func (s *Set) logPanic(e *Error, p *PanicError) {
	msg := "midflight: observer panicked, values applied"
	switch p.kind {
	case PanicMetrics:
		msg = "midflight: metrics hook panicked"
	case PanicOnOverride:
		msg = "midflight: OnOverride function panicked, override applied"
	case PanicClone:
		msg = "midflight: Clone function panicked, values applied"
	case PanicMarshal:
		msg = "midflight: marshaler panicked, values applied"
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
