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
// return an *Error or the joined errors of the Set checks that failed. A
// recovered panic is an *Error whose Err is a [*PanicError]. [Errors]
// lists the problems, so that a program can log one record per problem:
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
	// panicked, it names the function ("MetricsHooks.Read"). It is empty
	// for Set checks, Set observers and a Required var that no source
	// sets.
	Origin string
	// Err is the problem itself, without the key and the origin: a YAML
	// error (for errors.As), the error of a check, ErrUnknownKey,
	// ErrRestartOnly, an error that wraps ErrRequired, ErrReentrant, a
	// *PanicError, or an error of the operating system. It never shows the
	// value of a secret var.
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

// allErrors is Errors, but it follows the count of the problems not
// reported with those of them that hold a panic (see errorList), so that
// every panic is reported and logged.
func allErrors(err error) iter.Seq[*Error] {
	return func(yield func(*Error) bool) {
		for e := range Errors(err) {
			if !yield(e) {
				return
			}
			if m, ok := errors.AsType[*moreErrors](e); ok {
				for _, p := range m.panics {
					if !eachError(p, yield) {
						return
					}
				}
			}
		}
	}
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
// strconv.Quote, so that it cannot forge log lines or reorder text.
func quote(s string) string { return strconv.Quote(truncate(s)) }

// A PanicError is a panic of user code that a Set recovered while it
// updated values: a check, a [WithEqual] or [WithClone] function, an
// unmarshaler, a marshaler called to log a value, an observer, a
// [Set.OnOverride] function or a [MetricsHooks] function. It is the Err
// of an [*Error] that names the key and the origin of the value the code
// was given, if any. Test for it with [errors.As].
//
// A panic before the values of an update are applied, as in a check or
// an unmarshaler, fails the update, which changes nothing. A panic after,
// as in an observer, keeps them: [Set.Init] returns it for the calls that
// deliver its values, and otherwise it is logged at Error with its stack.
// Every recovered panic is reported once to [MetricsHooks.Panicked]. For
// a secret var, or a Set check that read one, the panic value is replaced
// and the stack left out. See "Errors and panics" in the package docs.
type PanicError struct {
	// Value is the value given to panic.
	Value any
	// Stack is the stack of the goroutine that panicked, as returned by
	// runtime/debug.Stack.
	Stack []byte

	kind PanicKind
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

// catch calls fn and returns its panic, if any, as a *PanicError of the
// given kind.
func catch(kind PanicKind, fn func()) (p *PanicError) {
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

// panicOf returns the *PanicError of err, if it has one.
func panicOf(err error) (*PanicError, bool) { return errors.AsType[*PanicError](err) }
