// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"

	"github.com/novabyte/midflight/internal/yaml"
	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// redactedText is the text that shows a value that must not be shown: the
// value of a secret var (see Secret) and a Redacted.
const redactedText = "[redacted]"

// A Redacted holds a value of type T that it never shows, so that a config
// struct can be printed or logged whole. It prints as "[redacted]" with
// every verb and flag of package [fmt], in [log/slog], in [encoding/json]
// and in the encoders that use [encoding.TextMarshaler].
// [Redacted.Reveal] returns the value, and [Redact] makes one:
//
//	token := cfg.Define("api.token", midflight.Redact(""), "API token")
//
// A var of type Redacted[T], or of a field of that type, is secret and
// reads its values as a var of type T does (see "Secrets" in the package
// docs); reading the same value again is no change. Its checks take
// Redacted[T] values and call Reveal, as in Check(func(v
// midflight.Redacted[string]) error). Define panics for the checks of the
// package that take or compare values, such as [NotEmpty] or [Between];
// [OrZero] runs its checks on values that hold more than the zero value
// of T.
//
// The zero Redacted holds the zero value of T. A Redacted never changes:
// its copies share the value held, and Reveal returns a shallow copy of
// it. Two Redacted are == only if they share the value held, so compare
// the values that Reveal returns.
//
// In a struct or map var that is not secret, a Redacted shows as
// "[redacted]" in the logs and in [Info.Text], which then does not read
// back as the value, and YAML errors do not quote it. A YAML alias in a
// file may still copy it into another field.
//
// Not protected: Reveal, and code that reads the value by reflection.
// Package fmt prints a Redacted in an unexported struct field, or given to
// %p, as a pointer, an address or <nil> (which shows a zero value); a
// debugger may show the value. Package [encoding/gob] refuses a Redacted,
// which has no exported field.
type Redacted[T any] struct {
	// secret points to the value held, which never changes. It is nil for
	// the zero value of T, so that two Redacted of equal values are equal
	// for reflect.DeepEqual (see Redact).
	secret *T
}

// Redact returns a Redacted that holds v.
func Redact[T any](v T) Redacted[T] {
	if reflect.ValueOf(&v).Elem().IsZero() {
		return Redacted[T]{}
	}
	return Redacted[T]{&v}
}

// Reveal returns the value that r holds.
func (r Redacted[T]) Reveal() T {
	if r.secret == nil {
		var zero T
		return zero
	}
	return *r.secret
}

// String returns "[redacted]".
func (Redacted[T]) String() string { return redactedText }

// GoString implements [fmt.GoStringer]: it returns "[redacted]".
func (Redacted[T]) GoString() string { return redactedText }

// Format implements [fmt.Formatter]: it writes "[redacted]" for every verb,
// whatever its flags, width and precision.
func (Redacted[T]) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, redactedText) }

// LogValue implements [slog.LogValuer]: it returns "[redacted]".
func (Redacted[T]) LogValue() slog.Value { return slog.StringValue(redactedText) }

// MarshalJSON implements [encoding/json.Marshaler]: it returns the JSON
// string "[redacted]".
func (Redacted[T]) MarshalJSON() ([]byte, error) { return []byte(`"` + redactedText + `"`), nil }

// MarshalText implements [encoding.TextMarshaler]: it returns "[redacted]"
// and no error, so that a value that holds a Redacted can be encoded and
// formatted for the logs of the package.
func (Redacted[T]) MarshalText() ([]byte, error) { return []byte(redactedText), nil }

// redactedValue is implemented by every Redacted[T], for the code that
// handles a Redacted whose T it does not know: parsing, copying and
// comparing values (see asRedacted). A struct that embeds a Redacted
// implements it too, through the methods of the Redacted.
type redactedValue interface {
	// redactedTypes returns Redacted[T] and T.
	redactedTypes() (self, plain reflect.Type)
	// revealAny returns the value held, as Reveal does.
	revealAny() any
	// redactAny returns the Redacted[T] that holds v, a T, as Redact
	// does. It holds the zero value of T if v is not a T.
	redactAny(v any) any
	// equalTo reports whether other, a Redacted[T], holds a value equal
	// to the one held, using the WithEqual functions of funcs (see
	// equalWith).
	equalTo(other any, funcs *valueFuncs) bool
	// copyWith returns a copy of the Redacted[T] whose value held is
	// copied by fn, the copyFunc of T, with seen (see copyFunc).
	copyWith(fn copyFunc, seen map[uintptr]reflect.Value) any
}

func (Redacted[T]) redactedTypes() (self, plain reflect.Type) {
	return reflect.TypeFor[Redacted[T]](), reflect.TypeFor[T]()
}

func (r Redacted[T]) revealAny() any { return r.Reveal() }

func (Redacted[T]) redactAny(v any) any {
	x, _ := v.(T)
	return Redact(x)
}

func (r Redacted[T]) equalTo(other any, funcs *valueFuncs) bool {
	o, _ := other.(Redacted[T])
	return equalWith(funcs, r.Reveal(), o.Reveal())
}

func (r Redacted[T]) copyWith(fn copyFunc, seen map[uintptr]reflect.Value) any {
	if r.secret == nil {
		return r
	}
	c := new(T)
	reflect.ValueOf(c).Elem().Set(fn(reflect.ValueOf(r.secret).Elem(), seen))
	return Redacted[T]{c}
}

var redactedValueType = reflect.TypeFor[redactedValue]()

// asRedacted returns v as a redactedValue if v is a Redacted, not a struct
// that embeds one.
func asRedacted(v any) (redactedValue, bool) {
	r, ok := v.(redactedValue)
	if !ok {
		return nil, false
	}
	if self, _ := r.redactedTypes(); reflect.TypeOf(v) != self {
		return nil, false
	}
	return r, true
}

// redactedElem returns T if t is Redacted[T], or nil.
func redactedElem(t reflect.Type) reflect.Type {
	if t.Kind() != reflect.Struct || !t.Implements(redactedValueType) {
		return nil
	}
	r, _ := asRedacted(reflect.Zero(t).Interface())
	if r == nil {
		return nil
	}
	_, plain := r.redactedTypes()
	return plain
}

// plainType returns T if t is Redacted[T], and t otherwise: the type whose
// rules a value of type t follows when it is read (see Redacted).
func plainType(t reflect.Type) reflect.Type {
	if e := redactedElem(t); e != nil {
		return e
	}
	return t
}

// unwrapType returns t without its pointers and Redacted wrappers, in any
// order, as package yaml reads a value of type t. Its kind tells how the
// value is read.
func unwrapType(t reflect.Type) reflect.Type {
	for {
		if t.Kind() == reflect.Pointer {
			t = t.Elem()
		} else if e := redactedElem(t); e != nil {
			t = e
		} else {
			return t
		}
	}
}

// reveal returns the value that v holds if v is a Redacted, and v
// otherwise.
func reveal(v any) any {
	if r, ok := asRedacted(v); ok {
		return r.revealAny()
	}
	return v
}

// redactLike returns x, a value of the type that like holds, in a
// Redacted of the type of like if like is a Redacted, and x otherwise.
func redactLike(like, x any) any {
	if r, ok := asRedacted(like); ok {
		return r.redactAny(x)
	}
	return x
}

// redactValue returns v, a value of type T, as t, a Redacted[T].
func redactValue(t reflect.Type, v reflect.Value) any {
	r, _ := asRedacted(reflect.Zero(t).Interface())
	return r.redactAny(v.Interface())
}

// redactedDecoder is implemented by a pointer to a Redacted, which
// redactedUnmarshaler reads.
type redactedDecoder interface {
	redactedTypes() (self, plain reflect.Type)
	decodeYAML(dec *yamltext.Decoder) error
}

// redactedUnmarshaler reads a Redacted from YAML as its T is read, with the
// options of the decoder (see yamlOptions), onto the value it holds, so
// that structs and maps merge into it. It must stay ahead of the
// leading-zeros unmarshaler in yamlOptions.
var redactedUnmarshaler = yaml.UnmarshalFromFunc(func(dec *yamltext.Decoder, r redactedDecoder) error {
	if self, _ := r.redactedTypes(); reflect.TypeOf(r).Elem() != self {
		return errors.ErrUnsupported // a struct that embeds a Redacted
	}
	return r.decodeYAML(dec)
})

// decodeYAML reads the value of r from dec onto a copy of the value it
// holds, and replaces r with a Redacted of the result, as a Redacted never
// changes. r is left as it was if the value is invalid. The copy is not
// deep, so package yaml merges into the slices and maps of the value
// held: r must be a copy made for the read (see Var.start), as the values
// of every var are. Its error does not show the value (see
// redactedValueError).
func (r *Redacted[T]) decodeYAML(dec *yamltext.Decoder) error {
	v := r.Reveal()
	if err := yaml.UnmarshalDecode(dec, &v); err != nil {
		return redactedValueError(err, reflect.TypeFor[T]())
	}
	*r = Redact(v)
	return nil
}

// errRedactedValue is the error of a value of a Redacted that cannot be
// read, in place of the error of package yaml, which may quote it.
var errRedactedValue = errors.New("invalid value (redacted)")

// redactedValueError returns err, an error of package yaml in reading a
// value of type t held by a Redacted, without the value. A semantic error
// keeps the kinds of the YAML and Go values, for the hints of yamlHint.
// It loses the YAML value, its error, and its position and pointer inside
// the Redacted, as the pointer may hold map keys; package yaml then
// reports it at the start of the Redacted. Other errors, of YAML syntax or
// of reading, do not depend on the value's type and are kept.
func redactedValueError(err error, t reflect.Type) error {
	se, ok := errors.AsType[*yaml.SemanticError](err)
	if !ok {
		return err
	}
	goType := se.GoType
	if goType == nil {
		goType = t
	}
	return &yaml.SemanticError{YAMLKind: se.YAMLKind, GoType: goType, Err: errRedactedValue}
}
