// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"errors"
	"fmt"
	"iter"
	"runtime/debug"
	"strconv"
	"unicode/utf8"
)

// An Error is one problem found while reading or setting values, such as
// an invalid value, an unknown key, a file that cannot be read or parsed,
// a [Required] var that no source sets, or a failed Set check.
//
// [Set.Init] and [Set.Reload] return every problem they find, joined with
// [errors.Join]. [Var.Override], [Var.ClearOverride] and [Set.Update]
// return an *Error or the joined errors of the Set checks that failed. The
// panic of an observer that Init returns, and that of a reload that
// [Watch] or [Signal] recovers, is an *Error whose Err is a
// [*PanicError]. [Errors] lists the problems, so that a program can log one
// record per problem:
//
//	for e := range midflight.Errors(err) {
//		logger.Error("invalid config", "key", e.Key, "origin", e.Origin, "err", e.Err)
//	}
//
// See "Errors and panics" in the package docs.
type Error struct {
	// Key is the key of the invalid var, or the unknown key, cut to 100
	// bytes. It is empty for problems of a whole file and for Set checks.
	Key string
	// Source is where the value comes from: SourceFile (also for problems
	// of a whole file), SourceEnv, SourceFlag or SourceOverride. It is
	// SourceDefault for an observer of a var called with its default, and
	// for a Required var that no other source sets. It is the zero Source
	// (none) for Set checks and Set observers, which read several values,
	// for MetricsHooks functions, and for the errors that Errors wraps.
	Source Source
	// Origin tells where the problem is: the file, line and column
	// ("config.yaml:3:9"), the file alone, the environment variable
	// ("$MYAPP_SERVER_PORT"), the flag ("-server.port"), or the origin
	// given to Override or ClearOverride. For a MetricsHooks function that
	// panicked, it names the function ("MetricsHooks.Changed"). It is empty
	// for Set checks, Set observers and a Required var that no source
	// sets.
	Origin string
	// Err is the problem itself, without the key and the origin: a YAML
	// error (for errors.As), the error of a check, ErrUnknownKey,
	// ErrRestartOnly, an error that wraps ErrRequired, a *PanicError, or
	// an error of the operating system. It leaves out the value of a secret
	// var, with the exceptions listed in "Secrets" in the package docs.
	Err error

	msg string // the message of Error, if not the default layout
}

// Error returns the message of e: "midflight: ORIGIN: KEY: ERR", without
// the parts that are empty or already named by Err.
func (e *Error) Error() string {
	if e.msg != "" {
		return e.msg
	}
	msg := "midflight: "
	if e.Origin != "" {
		msg += e.Origin + ": "
	}
	if e.Key != "" {
		msg += e.Key + ": "
	}
	if e.Err != nil {
		msg += e.Err.Error()
	}
	return msg
}

// Unwrap returns e.Err.
func (e *Error) Unwrap() error { return e.Err }

// Errors returns the problems of err, one [*Error] per problem, in order
// (see [Error]). err is an error returned by Init, Reload, Override,
// ClearOverride, Update or the flag of a var, possibly wrapped, as by
// [fmt.Errorf] with %w. A nil err has no problems.
//
// A problem that is not an *Error, such as the final count of the
// problems not reported ("midflight: and 3 more errors") or the error of
// Init called before the flags were parsed, comes as an *Error with that
// error as Err, no key or origin, and the message of that error.
func Errors(err error) iter.Seq[*Error] {
	return func(yield func(*Error) bool) { eachError(err, yield) }
}

// eachError calls yield with each problem of err (see Errors) and reports
// whether yield asked for more.
func eachError(err error, yield func(*Error) bool) bool {
	for outer := err; err != nil; {
		switch x := err.(type) {
		case *Error:
			return yield(x)
		case interface{ Unwrap() []error }:
			for _, err := range x.Unwrap() {
				if !eachError(err, yield) {
					return false
				}
			}
			return true
		}
		if err = errors.Unwrap(err); err == nil {
			return yield(newErrorMsg("", 0, "", outer, outer.Error()))
		}
	}
	return true
}

// newError returns the *Error of err, the problem of key from src at
// origin, laid out as "midflight: ORIGIN: KEY: ERR".
func newError(key string, src Source, origin string, err error) *Error {
	return &Error{Key: key, Source: src, Origin: origin, Err: err}
}

// newErrorMsg is newError with the message msg, for a problem whose error
// already names the key or that is laid out differently.
func newErrorMsg(key string, src Source, origin string, err error, msg string) *Error {
	return &Error{Key: key, Source: src, Origin: origin, Err: err, msg: msg}
}

// A messageError is an error with its own message that wraps another
// error, such as a YAML error laid out without its position.
type messageError struct {
	msg string
	err error
}

func (e *messageError) Error() string { return e.msg }
func (e *messageError) Unwrap() error { return e.err }

// maxQuoted is the most bytes of text from a file or a caller that an
// error shows, so that a malicious file cannot make huge errors.
const maxQuoted = 100

// truncate returns s cut to about maxQuoted bytes, on a UTF-8 boundary,
// with "..." in place of the rest.
func truncate(s string) string {
	if len(s) <= maxQuoted {
		return s
	}
	n := maxQuoted
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "..."
}

// quote returns s cut by truncate, then quoted and escaped by
// strconv.Quote, so that an error stays short and on one line, with its
// control and bidirectional characters escaped.
func quote(s string) string { return strconv.Quote(truncate(s)) }

// A PanicError is a panic of the program's code that a Set recovered on
// its delivery goroutine, in an observer, a [Set.OnOverride] function or
// [MetricsHooks].Changed, or in a reload by [Watch] or [Signal]. It is the
// Err of an [*Error] that names the key and the origin of the value the
// code was given, if known. Test for it with [errors.As].
//
// On the delivery goroutine, the values stay applied. [Set.Init] returns
// the PanicErrors of the calls that deliver its values; the others are
// logged at Error with their stack. For a secret var, the panic value is
// replaced and the stack left out. A reload by Watch or Signal that
// panics fails: the updater logs its PanicError at Error, value and stack
// included, and [Set.Status] and MetricsHooks.Read get it without them.
// See "Errors and panics" in the package docs.
type PanicError struct {
	// Value is the value given to panic.
	Value any
	// Stack is the stack of the goroutine that panicked, as returned by
	// runtime/debug.Stack.
	Stack []byte

	kind panicKind // what panicked, for the log record (see Set.logPanic)
}

// Error returns "panic: " and the value of the panic, cut to about 100
// bytes. It does not show the stack.
func (e *PanicError) Error() string { return "panic: " + truncate(fmt.Sprint(e.Value)) }

// Unwrap returns the panic value if it is an error, such as a
// [runtime.Error], or nil.
func (e *PanicError) Unwrap() error {
	err, _ := e.Value.(error)
	return err
}

// A panicKind is the kind of the program's code whose panic a Set
// recovered (see PanicError).
type panicKind uint8

const (
	panicObserver   panicKind = iota // an observer
	panicHook                        // MetricsHooks.Changed
	panicOnOverride                  // a function of Set.OnOverride
	panicUpdater                     // a reload or a poll of Watch or Signal (see Set.reloadAs)
)

// catch calls fn and returns its panic, if any, as a *PanicError of the
// given kind. Only the calls of the delivery goroutine to the program's
// code, and the reloads and polls of Watch and Signal, go through it (see
// "Errors and panics" in the package docs); every other panic reaches the
// caller.
func catch(kind panicKind, fn func()) (p *PanicError) {
	defer func() {
		if r := recover(); r != nil {
			p = &PanicError{Value: r, Stack: debug.Stack(), kind: kind}
		}
	}()
	fn()
	return nil
}

// redactPanic returns p, or p without its value and stack if the var is
// secret, since the code that panicked was given the secret value.
func (b *base) redactPanic(p *PanicError) *PanicError {
	if !b.secret {
		return p
	}
	return &PanicError{Value: fmt.Sprintf("(redacted, as %s is secret)", b.key), kind: p.kind}
}

// hidden returns e without its value and stack, for Status and
// MetricsHooks.Read, which a program may show outside its logs: the reload
// that panicked cannot tell which var the code was given (see
// Set.reloadAs).
func (e *PanicError) hidden() *PanicError {
	return &PanicError{Value: "(value and stack logged by the updater)", kind: e.kind}
}

// panicOf returns the *PanicError of err, if it has one.
func panicOf(err error) (*PanicError, bool) { return errors.AsType[*PanicError](err) }
