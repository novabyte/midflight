// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"cmp"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"time"
)

// This file holds the checks that the package provides as VarOptions, and
// how Define turns a check option into a function of the var's type. Their
// errors show the value; for a secret, base.redact keeps only their reason.

// A checkReason is the error of a check of the package. Its message shows
// the value, and its reason, such as "must be positive", does not.
type checkReason struct{ msg, reason string }

func (e *checkReason) Error() string { return e.msg }

// errEmpty is the error of NotEmpty, which shows no value.
var errEmpty = &checkReason{"must not be empty", "must not be empty"}

// Between returns a VarOption that accepts only values from lo to hi,
// inclusive. lo and hi must have the type of the var: write 1.0, not 1,
// for a float64 var, and Between[uint](1, 10) for a uint var. Define
// panics otherwise, with the code to write.
func Between[T cmp.Ordered](lo, hi T) VarOption {
	return typedCheck("Between", func(v T) error {
		if !(lo <= v && v <= hi) { // rejects NaN
			return &checkReason{fmt.Sprintf("%v is not between %v and %v", v, lo, hi), fmt.Sprintf("must be between %v and %v", lo, hi)}
		}
		return nil
	}, lo, hi)
}

// Min returns a VarOption that accepts only values of at least lo, such as
// Min(time.Second). lo must have the type of the var, as for [Between].
func Min[T cmp.Ordered](lo T) VarOption {
	return typedCheck("Min", func(v T) error {
		if !(v >= lo) { // rejects NaN
			return &checkReason{fmt.Sprintf("%v is less than %v", v, lo), fmt.Sprintf("must be at least %v", lo)}
		}
		return nil
	}, lo)
}

// Max returns a VarOption that accepts only values of at most hi. hi must
// have the type of the var, as for [Between].
func Max[T cmp.Ordered](hi T) VarOption {
	return typedCheck("Max", func(v T) error {
		if !(v <= hi) { // rejects NaN
			return &checkReason{fmt.Sprintf("%v is greater than %v", v, hi), fmt.Sprintf("must be at most %v", hi)}
		}
		return nil
	}, hi)
}

// Positive returns a VarOption that accepts only values greater than zero,
// for a var whose type is an integer or a float, or based on one, such as
// [time.Duration]:
//
//	timeout := cfg.Define("server.timeout", 5*time.Second, "request timeout", midflight.Positive())
//
// Define panics if the var is not such a number.
func Positive() VarOption { return positiveOption }

// NonNegative returns a VarOption that accepts only values that are zero or
// greater, for the vars that [Positive] accepts. Define panics if the var
// is not a number.
func NonNegative() VarOption { return nonNegativeOption }

// NotEmpty returns a VarOption that rejects empty strings, slices and maps,
// nil or of length zero:
//
//	seeds := cfg.Define("cluster.seeds", []string{"localhost:7946"}, "members to join", midflight.NotEmpty())
//
// Define panics if the var is not a string, slice or map, or a pointer to
// one; a nil pointer is empty. A setting with no default, such as a
// database URL, should be [Required] too: Define then does not check its
// empty default, and Init fails unless a source sets it. See [OrZero] for
// NotEmpty given to it.
func NotEmpty() VarOption { return notEmptyOption }

var (
	positiveOption    = VarOption{&option{kind: optPositive, name: "Positive"}}
	nonNegativeOption = VarOption{&option{kind: optNonNegative, name: "NonNegative"}}
	notEmptyOption    = VarOption{&option{kind: optNotEmpty, name: "NotEmpty"}}
)

// OneOf returns a VarOption that accepts only the given values, such as
// OneOf("json", "text"). The values must have the type of the var, as for
// [Between]: for a var of a named string type Format, write
// OneOf[Format]("json", "text").
//
// OneOf panics if no value is given.
func OneOf[T comparable](values ...T) VarOption {
	if len(values) == 0 {
		panic("midflight: OneOf called without values")
	}
	args := make([]any, len(values))
	for i, x := range values {
		args[i] = x
	}
	return typedCheck("OneOf", func(v T) error {
		for _, x := range values {
			if v == x {
				return nil
			}
		}
		list := make([]string, len(values))
		for i, x := range values {
			list[i] = fmt.Sprintf("%v", x)
		}
		joined := strings.Join(list, ", ")
		return &checkReason{fmt.Sprintf("%v is not one of %s", v, joined), "must be one of " + joined}
	}, args...)
}

// OrZero returns a VarOption that runs the checks opts only on values other
// than the zero value of the var, so that zero can mean "unset" or
// "disabled":
//
//	url := cfg.Define("auth.jwks_url", "", "JWKS URL, empty for none", midflight.OrZero(midflight.Check(httpURL)))
//	window := cfg.Define("restore_window", time.Minute, "0 to disable", midflight.OrZero(midflight.Positive()))
//
// OrZero is about the value, not its source: zero passes whether it is the
// default or comes from a source. [Required] is about the source; with
// Required(), OrZero(Check(httpURL)), a deployment must set the URL, and
// may set it empty to have none.
//
// In OrZero, [NotEmpty] accepts a nil pointer, slice or map but refuses an
// empty one. Define panics for OrZero(NotEmpty()) on a string var, which it
// would never refuse; give Required() and NotEmpty() instead.
//
// OrZero panics if opts is empty, or if one of them is the zero VarOption
// or not a check (Check, Between, Min, Max, Positive, NonNegative,
// NotEmpty, OneOf or OrZero), such as Required, Secret or Dynamic.
func OrZero(opts ...VarOption) VarOption {
	if len(opts) == 0 {
		panic("midflight: OrZero called without options")
	}
	for _, opt := range opts {
		switch op := opt.o; {
		case op == nil:
			panic("midflight: OrZero called with a zero VarOption")
		case op.kind == optEnv:
			panic(fmt.Sprintf("midflight: OrZero called with EnvVar(%q), which is not a check", op.env))
		case op.kind == optAlias:
			panic(fmt.Sprintf("midflight: OrZero called with Alias(%q), which is not a check", op.alias))
		case op.kind == optSecret || op.kind == optDynamic || op.kind == optEnvFile || op.kind == optRequired:
			panic(fmt.Sprintf("midflight: OrZero called with %s(), which is not a check", op.name))
		}
	}
	return VarOption{&option{kind: optOrZero, name: "OrZero", inner: append([]VarOption(nil), opts...)}}
}

// typedCheck returns the VarOption of the check fn, made by the function
// name with the values args, for Define to match with the var's type.
func typedCheck[A any](name string, fn func(A) error, args ...any) VarOption {
	return VarOption{&option{kind: optCheck, name: name, fn: fn, arg: reflect.TypeFor[A](), args: args}}
}

// appendChecks appends to dst the checks of op, a check option, for a var
// of type T, or returns why op does not apply to T. Every type assertion
// and kind test is made here, once, so that a check costs no more per
// value than the function it runs.
func appendChecks[T any](dst []func(T) error, op *option) ([]func(T) error, string) {
	t := reflect.TypeFor[T]()
	if msg := redactedMismatch(op, t); msg != "" {
		return dst, msg
	}
	switch op.kind {
	case optCheck:
		fn, ok := op.fn.(func(T) error)
		if !ok {
			return dst, mismatch(op, t)
		}
		return append(dst, fn), ""
	case optPositive, optNonNegative:
		sign := signFunc[T]()
		if sign == nil {
			return dst, fmt.Sprintf("%s() given to a var of type %v, which is not a number", op.name, t)
		}
		if op.kind == optPositive {
			return append(dst, func(v T) error {
				if sign(v) <= 0 {
					return &checkReason{fmt.Sprintf("%v is not positive", v), "must be positive"}
				}
				return nil
			}), ""
		}
		return append(dst, func(v T) error {
			if sign(v) < 0 {
				return &checkReason{fmt.Sprintf("%v is negative", v), "must not be negative"}
			}
			return nil
		}), ""
	case optNotEmpty:
		elem := t
		for elem.Kind() == reflect.Pointer {
			elem = elem.Elem()
		}
		switch elem.Kind() {
		case reflect.String, reflect.Slice, reflect.Map:
		default:
			return dst, fmt.Sprintf("NotEmpty() given to a var of type %v, which is not a string, slice or map", t)
		}
		return append(dst, func(v T) error {
			rv := reflect.ValueOf(&v).Elem()
			for rv.Kind() == reflect.Pointer {
				if rv.IsNil() {
					return errEmpty
				}
				rv = rv.Elem()
			}
			if rv.Len() == 0 {
				return errEmpty
			}
			return nil
		}), ""
	case optOrZero:
		var inner []func(T) error
		for _, opt := range op.inner {
			if opt.o.kind == optNotEmpty && t.Kind() == reflect.String {
				return dst, fmt.Sprintf("OrZero(NotEmpty()) given to a var of type %v, which it never refuses, as its only empty value is the zero value; write Required(), NotEmpty() to require a value that is not empty", t)
			}
			var msg string
			if inner, msg = appendChecks(inner, opt.o); msg != "" {
				return dst, msg
			}
		}
		for _, fn := range inner {
			dst = append(dst, func(v T) error {
				if reflect.ValueOf(&v).Elem().IsZero() {
					return nil
				}
				return fn(v)
			})
		}
		return dst, ""
	}
	panic(fmt.Sprintf("midflight: %s is not a check", op.name))
}

// redactedMismatch returns why Define refuses op for a var of type t, with
// the code to write, if t is a Redacted and op a check of the package that
// takes or compares values; otherwise it returns "". The checks of a
// Redacted take Redacted values (see Redacted). Check and OrZero apply as
// they do to other types.
func redactedMismatch(op *option, t reflect.Type) string {
	if redactedElem(t) == nil {
		return ""
	}
	var given string
	switch op.kind {
	case optCheck:
		if op.name == "Check" {
			return ""
		}
		given = fmt.Sprintf("%s(%v)", op.name, op.arg)
	case optPositive, optNonNegative, optNotEmpty:
		given = op.name + "()"
	default:
		return ""
	}
	return fmt.Sprintf("%s given to a var of type %v, whose checks take Redacted values; write Check(func(v %v) error { ... v.Reveal() ... })",
		given, t, t)
}

// signFunc returns a function that gives the sign of a T, or nil if T is
// not an integer or a float. NaN is -1, so that it is neither positive
// nor zero.
func signFunc[T any]() func(T) int {
	switch reflect.TypeFor[T]().Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return func(v T) int { return cmp.Compare(reflect.ValueOf(&v).Elem().Int(), 0) }
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return func(v T) int { return cmp.Compare(reflect.ValueOf(&v).Elem().Uint(), 0) }
	case reflect.Float32, reflect.Float64:
		return func(v T) int { return cmp.Compare(reflect.ValueOf(&v).Elem().Float(), 0) }
	}
	return nil
}

// mismatch returns why Define refuses the check op, whose values are not
// of type t, the var's type. It includes the code to write when the values
// given convert to t without loss.
func mismatch(op *option, t reflect.Type) string {
	if op.name == "Check" {
		return fmt.Sprintf("Check(func(%v) error) given to a var of type %v; give a func(%v) error", op.arg, t, t)
	}
	msg := fmt.Sprintf("%s(%v) given to a var of type %v", op.name, op.arg, t)
	lits := literals(op.args, t)
	switch {
	case lits == "":
		return fmt.Sprintf("%s; give values of type %v", msg, t)
	case t == reflect.TypeFor[time.Duration]():
		return fmt.Sprintf("%s; write %s[time.Duration](%s) for nanoseconds, or a duration such as %s(time.Second)", msg, op.name, lits, op.name)
	case t == reflect.TypeFor[int]() || t == reflect.TypeFor[float64]() || t == reflect.TypeFor[string]() || t == reflect.TypeFor[bool]():
		// The default types of untyped constants, which Go infers.
		return fmt.Sprintf("%s; write %s(%s)", msg, op.name, lits)
	}
	return fmt.Sprintf("%s; write %s[%v](%s)", msg, op.name, t, lits)
}

// literals returns args as Go literals of type t separated by commas, or
// "" if one does not convert to t or t is not a number, string or bool.
// An integer must keep its value; a float may be rounded, as the constant
// would be, but not overflow.
func literals(args []any, t reflect.Type) string {
	group := kindGroup(t.Kind())
	if group == 0 {
		return ""
	}
	lits := make([]string, len(args))
	for i, a := range args {
		v := reflect.ValueOf(a)
		if kindGroup(v.Kind()) != group || !v.CanConvert(t) {
			return ""
		}
		c := v.Convert(t)
		switch {
		case c.Kind() == reflect.String:
			lits[i] = strconv.Quote(c.String())
		case c.Kind() == reflect.Bool:
			lits[i] = strconv.FormatBool(c.Bool())
		case c.CanFloat():
			if math.IsInf(c.Float(), 0) || math.IsNaN(c.Float()) {
				return "" // overflows t, or has no literal
			}
			lits[i] = floatLiteral(v)
		case !c.Convert(v.Type()).Equal(v) || negative(c) != negative(v):
			return "" // the integer would change
		case c.CanInt():
			lits[i] = strconv.FormatInt(c.Int(), 10)
		default:
			lits[i] = strconv.FormatUint(c.Uint(), 10)
		}
	}
	return strings.Join(lits, ", ")
}

// floatLiteral returns v, a number, as a float literal (1.0 rather than
// 1, which Go would infer as an int).
func floatLiteral(v reflect.Value) string {
	var s string
	switch {
	case v.CanInt():
		s = strconv.FormatInt(v.Int(), 10)
	case v.CanUint():
		s = strconv.FormatUint(v.Uint(), 10)
	default:
		s = strconv.FormatFloat(v.Float(), 'g', -1, v.Type().Bits())
	}
	if !strings.ContainsAny(s, ".e") {
		s += ".0"
	}
	return s
}

// kindGroup returns 1 for the kinds of numbers, 2 for strings, 3 for
// bools and 0 for others. The values given to a check are converted
// within a group only, as an integer converts to a string of one rune.
func kindGroup(k reflect.Kind) int {
	switch k {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64:
		return 1
	case reflect.String:
		return 2
	case reflect.Bool:
		return 3
	}
	return 0
}

// negative reports whether v, a number, is less than zero, so that a
// conversion between signed and unsigned integers that wraps around is
// not taken as one without loss.
func negative(v reflect.Value) bool {
	switch {
	case v.CanInt():
		return v.Int() < 0
	case v.CanFloat():
		return v.Float() < 0
	}
	return false
}
