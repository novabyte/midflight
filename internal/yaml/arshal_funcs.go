// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2020 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

package yaml

import (
	"errors"
	"fmt"
	"reflect"
	"sync"

	"github.com/novabyte/midflight/internal/yaml/internal/yamlflags"
	"github.com/novabyte/midflight/internal/yaml/internal/yamlopts"
	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

var (
	errUnsupportedMutation = errors.New("unsupported calls must not read or write any tokens")
	errNonSingularValue    = errors.New("must read or write exactly one value")
)

// Marshalers is a list of functions that may override the marshal behavior
// of specific types. Populate [WithMarshalers] to use it with [Marshal],
// [MarshalWrite] or [MarshalEncode]. A nil *Marshalers is equivalent to an
// empty list. There are no exported fields or methods on Marshalers.
type Marshalers struct {
	typedArshalers[yamltext.Encoder]
}

// JoinMarshalers constructs a flattened list of marshal functions.
// If multiple functions in the list are applicable for a value of a given
// type, then those earlier in the list take precedence over those that come
// later. If a function returns [errors.ErrUnsupported], then the next
// applicable function is called, otherwise the default marshaling behavior
// is used.
//
// For example:
//
//	m1 := JoinMarshalers(f1, f2)
//	m2 := JoinMarshalers(f0, m1, f3)     // equivalent to m3
//	m3 := JoinMarshalers(f0, f1, f2, f3) // equivalent to m2
func JoinMarshalers(ms ...*Marshalers) *Marshalers {
	var m Marshalers
	for _, m2 := range ms {
		if m2 != nil {
			m.join(&m2.typedArshalers)
		}
	}
	if len(m.fncVals) == 0 {
		return nil
	}
	return &m
}

// Unmarshalers is a list of functions that may override the unmarshal
// behavior of specific types. Populate [WithUnmarshalers] to use it with
// [Unmarshal], [UnmarshalRead] or [UnmarshalDecode]. A nil *Unmarshalers
// is equivalent to an empty list. There are no exported fields or methods
// on Unmarshalers.
type Unmarshalers struct {
	typedArshalers[yamltext.Decoder]
}

// JoinUnmarshalers constructs a flattened list of unmarshal functions.
// If multiple functions in the list are applicable for a value of a given
// type, then those earlier in the list take precedence over those that come
// later. If a function returns [errors.ErrUnsupported], then the next
// applicable function is called, otherwise the default unmarshaling
// behavior is used.
//
// For example:
//
//	u1 := JoinUnmarshalers(f1, f2)
//	u2 := JoinUnmarshalers(f0, u1, f3)     // equivalent to u3
//	u3 := JoinUnmarshalers(f0, f1, f2, f3) // equivalent to u2
func JoinUnmarshalers(us ...*Unmarshalers) *Unmarshalers {
	var u Unmarshalers
	for _, u2 := range us {
		if u2 != nil {
			u.join(&u2.typedArshalers)
		}
	}
	if len(u.fncVals) == 0 {
		return nil
	}
	return &u
}

// typedArshalers holds the type-specific functions of a [Marshalers] or
// [Unmarshalers].
type typedArshalers[Coder any] struct {
	//lint:ignore U1000 marker field: the struct is not comparable with ==
	nonComparable

	fncVals  []typedArshaler[Coder]
	fncCache sync.Map // map[reflect.Type]func(*Coder, addressableValue, *yamlopts.Struct) error

	// fromAny reports whether a function matches any of the Go types that
	// represent arbitrary YAML values (any, bool, string, int64, uint64,
	// float64, []byte, map[string]any or []any). The default any arshaler
	// uses it to take a fast path.
	fromAny bool
}

// typedArshaler is a user function on values of type typ. maySkip reports
// whether it may fall through by returning errors.ErrUnsupported.
type typedArshaler[Coder any] struct {
	typ     reflect.Type
	fnc     func(*Coder, addressableValue, *yamlopts.Struct) error
	maySkip bool
}

// join appends the functions of a2 to a.
func (a *typedArshalers[Coder]) join(a2 *typedArshalers[Coder]) {
	a.fncVals = append(a.fncVals, a2.fncVals...)
	a.fromAny = a.fromAny || a2.fromAny
}

// lookup returns a function that calls the applicable user functions for t,
// falling back on fnc, and reports whether any user function applies.
func (a *typedArshalers[Coder]) lookup(fnc func(*Coder, addressableValue, *yamlopts.Struct) error, t reflect.Type) (func(*Coder, addressableValue, *yamlopts.Struct) error, bool) {
	if a == nil {
		return fnc, false
	}
	if v, ok := a.fncCache.Load(t); ok {
		if v == nil {
			return fnc, false
		}
		return v.(func(*Coder, addressableValue, *yamlopts.Struct) error), true
	}

	// Gather the applicable functions in order. Only a function that may
	// return errors.ErrUnsupported can be followed by another one.
	var fncs []func(*Coder, addressableValue, *yamlopts.Struct) error
	for _, fncVal := range a.fncVals {
		if !castableTo(t, fncVal.typ) {
			continue
		}
		fncs = append(fncs, fncVal.fnc)
		if !fncVal.maySkip {
			break // subsequent arshalers will never be called
		}
	}

	if len(fncs) == 0 {
		a.fncCache.Store(t, nil) // no function applies
		return fnc, false
	}

	fncDefault := fnc
	fnc = func(c *Coder, v addressableValue, o *yamlopts.Struct) error {
		for _, fnc := range fncs {
			if err := fnc(c, v, o); !errors.Is(err, errors.ErrUnsupported) {
				return err // may be nil or non-nil
			}
		}
		return fncDefault(c, v, o)
	}

	// Concurrent lookups may race; keep whichever function was stored first.
	v, _ := a.fncCache.LoadOrStore(t, fnc)
	return v.(func(*Coder, addressableValue, *yamlopts.Struct) error), true
}

// MarshalFunc constructs a type-specific marshaler that specifies how to
// marshal values of type T. T can be any type except a named pointer. The
// function is always provided with a non-nil pointer value if T is an
// interface or pointer type.
//
// The function must marshal exactly one YAML node, which is validated and
// then written to the encoder, and must follow the requirements of
// [Marshaler]. In particular, it must not return [errors.ErrUnsupported],
// which is reported as an error; use [MarshalToFunc] to fall through to the
// next applicable function or the default behavior. The value of T must
// not be retained outside the function call.
func MarshalFunc[T any](fn func(T) ([]byte, error)) *Marshalers {
	t := reflect.TypeFor[T]()
	assertCastableTo(t, true)
	typFnc := typedArshaler[yamltext.Encoder]{
		typ: t,
		fnc: func(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct) error {
			v, _ := reflect.TypeAssert[T](va.castTo(t))
			val, err := fn(v)
			return writeMarshaledValue(enc, t, val, wrapErrUnsupported(err, "marshal function of type func(T) ([]byte, error)"))
		},
	}
	return newMarshalers(typFnc, t)
}

// MarshalToFunc constructs a type-specific marshaler that specifies how to
// marshal values of type T. T can be any type except a named pointer. The
// function is always provided with a non-nil pointer value if T is an
// interface or pointer type.
//
// The function must marshal exactly one YAML node by calling write methods
// on the provided encoder, following the requirements of [MarshalerTo].
// Alternatively, it may return [errors.ErrUnsupported] (or an error
// wrapping it) without writing anything, in which case marshaling moves on
// to the next applicable function or the default behavior. Returning
// errors.ErrUnsupported after writing to the encoder is an error. The
// pointer to [yamltext.Encoder] and the value of T must not be retained
// outside the function call.
func MarshalToFunc[T any](fn func(*yamltext.Encoder, T) error) *Marshalers {
	t := reflect.TypeFor[T]()
	assertCastableTo(t, true)
	typFnc := typedArshaler[yamltext.Encoder]{
		typ: t,
		fnc: func(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct) error {
			call := beginEncoderCall(enc)
			v, _ := reflect.TypeAssert[T](va.castTo(t))
			err := fn(enc, v)
			return call.end(enc, t, err)
		},
		maySkip: true,
	}
	return newMarshalers(typFnc, t)
}

// UnmarshalFunc constructs a type-specific unmarshaler that specifies how
// to unmarshal values of type T. T must be an unnamed pointer or an
// interface type. The function is always provided with a non-nil pointer
// value.
//
// The function must unmarshal exactly one YAML node, provided as a
// standalone [yamltext.Value] in flow style, and must follow the
// requirements of [Unmarshaler]. In particular, it must not return
// [errors.ErrUnsupported], which is reported as an error; use
// [UnmarshalFromFunc] to fall through to the next applicable function or
// the default behavior. The input []byte must not be mutated or retained,
// also in a returned error or a panic value, since it may be reused for
// later input. The value of T must not be retained outside the function
// call.
// Like [Unmarshaler], the function cannot tell an empty node from an
// explicit null.
func UnmarshalFunc[T any](fn func([]byte, T) error) *Unmarshalers {
	t := reflect.TypeFor[T]()
	assertCastableTo(t, false)
	typFnc := typedArshaler[yamltext.Decoder]{
		typ: t,
		fnc: func(dec *yamltext.Decoder, va addressableValue, uo *yamlopts.Struct) error {
			start := captureValueStart(dec)
			val, err := dec.ReadValue()
			if err != nil {
				return err // must be a syntactic or I/O error
			}
			v, _ := reflect.TypeAssert[T](va.castTo(t))
			if err := fn(val, v); err != nil {
				return newUnmarshalValueError(dec, t, &start, err, "unmarshal function of type func([]byte, T) error")
			}
			return nil
		},
	}
	return newUnmarshalers(typFnc, t)
}

// UnmarshalFromFunc constructs a type-specific unmarshaler that specifies
// how to unmarshal values of type T. T must be an unnamed pointer or an
// interface type. The function is always provided with a non-nil pointer
// value.
//
// The function must unmarshal exactly one YAML node by calling read methods
// on the provided decoder, following the requirements of [UnmarshalerFrom].
// Alternatively, it may return [errors.ErrUnsupported] (or an error
// wrapping it) without reading anything, in which case unmarshaling moves
// on to the next applicable function or the default behavior. Peeking with
// [yamltext.Decoder.PeekKind] does not count as reading. Returning
// errors.ErrUnsupported after reading from the decoder is an error. The
// pointer to [yamltext.Decoder] and the value of T must not be retained
// outside the function call.
// The function can tell an empty node from an explicit null, as described
// for [UnmarshalerFrom].
func UnmarshalFromFunc[T any](fn func(*yamltext.Decoder, T) error) *Unmarshalers {
	t := reflect.TypeFor[T]()
	assertCastableTo(t, false)
	typFnc := typedArshaler[yamltext.Decoder]{
		typ: t,
		fnc: func(dec *yamltext.Decoder, va addressableValue, uo *yamlopts.Struct) error {
			call := beginDecoderCall(dec)
			v, _ := reflect.TypeAssert[T](va.castTo(t))
			err := fn(dec, v)
			return call.end(dec, t, err)
		},
		maySkip: true,
	}
	return newUnmarshalers(typFnc, t)
}

// newMarshalers returns a list holding the single function f on type t.
func newMarshalers(f typedArshaler[yamltext.Encoder], t reflect.Type) *Marshalers {
	return &Marshalers{typedArshalers[yamltext.Encoder]{fncVals: []typedArshaler[yamltext.Encoder]{f}, fromAny: castableToFromAny(t)}}
}

// newUnmarshalers returns a list holding the single function f on type t.
func newUnmarshalers(f typedArshaler[yamltext.Decoder], t reflect.Type) *Unmarshalers {
	return &Unmarshalers{typedArshalers[yamltext.Decoder]{fncVals: []typedArshaler[yamltext.Decoder]{f}, fromAny: castableToFromAny(t)}}
}

// The arshalers of user functions (MarshalFunc, ...) and methods
// (MarshalYAML, ...) share the helpers below, which check what the user
// code wrote or read and report its errors. Callbacks given a coder
// (MarshalToFunc, UnmarshalFromFunc, MarshalYAMLTo and UnmarshalYAMLFrom)
// may fall through by returning errors.ErrUnsupported without writing or
// reading; the others report it as an error (see wrapErrUnsupported).

// writeMarshaledValue writes val, the YAML node returned with err by a
// user marshal function or method, and reports errors as semantic errors
// about t.
func writeMarshaledValue(enc *yamltext.Encoder, t reflect.Type, val []byte, err error) error {
	if err != nil {
		err = newMarshalErrorBefore(enc, t, err)
		return collapseSemanticErrors(err)
	}
	if err := enc.WriteValue(val); err != nil {
		if isSyntacticError(err) {
			err = newMarshalErrorBefore(enc, t, err)
		}
		return err
	}
	return nil
}

// newUnmarshalValueError returns err, returned by a user unmarshal function
// or method given the value read at start, as an error at the start of that
// value. A SyntacticError, presumably about the value given to the user
// code, is relocated to that value in dec.
func newUnmarshalValueError(dec *yamltext.Decoder, t reflect.Type, start *valueStart, err error, what string) error {
	err = wrapErrUnsupported(err, what)
	if serr, ok := err.(*yamltext.SyntacticError); ok {
		err = relocateSyntacticError(serr, start.pointer(dec))
	}
	err = newUnmarshalErrorAtStart(dec, t, start, &SemanticError{Err: err})
	return collapseSemanticErrors(err)
}

// encoderCall records the state of an Encoder before a user function or
// method writes a value to it.
type encoderCall struct {
	depth  int
	length int64
	within bool // whether WithinMarshalCall was already set
}

// beginEncoderCall records the state of enc and marks it as within a user
// marshal call.
func beginEncoderCall(enc *yamltext.Encoder) (c encoderCall) {
	c.depth, c.length = encoderPosition(enc)
	xo := export.EncoderOptions(enc)
	c.within = xo.Flags.Get(yamlflags.WithinMarshalCall)
	xo.Flags.Set(yamlflags.WithinMarshalCall | 1)
	return c
}

// end restores the state set by beginEncoderCall and returns the error to
// report for the call, which returned err while marshaling a value of type
// t. An error matching errors.ErrUnsupported is returned as is if the call
// wrote nothing.
func (c *encoderCall) end(enc *yamltext.Encoder, t reflect.Type, err error) error {
	if !c.within {
		export.EncoderOptions(enc).Flags.Set(yamlflags.WithinMarshalCall)
	}
	depth, length := encoderPosition(enc)
	err = checkCallResult(err, c.depth, c.length, depth, length)
	if err != nil && !errors.Is(err, errors.ErrUnsupported) {
		return newSemanticErrorWithPosition(enc, t, err)
	}
	return err
}

// decoderCall records the state of a Decoder before a user function or
// method reads a value from it.
type decoderCall struct {
	start  valueStart
	within bool // whether WithinMarshalCall was already set
}

// beginDecoderCall records the state of dec and marks it as within a user
// unmarshal call.
func beginDecoderCall(dec *yamltext.Decoder) (c decoderCall) {
	c.start = captureValueStart(dec)
	xo := export.DecoderOptions(dec)
	c.within = xo.Flags.Get(yamlflags.WithinMarshalCall)
	xo.Flags.Set(yamlflags.WithinMarshalCall | 1)
	return c
}

// end restores the state set by beginDecoderCall and returns the error to
// report for the call, which returned err while unmarshaling into a value
// of type t. An error matching errors.ErrUnsupported is returned as is if
// the call read nothing.
func (c *decoderCall) end(dec *yamltext.Decoder, t reflect.Type, err error) error {
	if !c.within {
		export.DecoderOptions(dec).Flags.Set(yamlflags.WithinMarshalCall)
	}
	depth, length := decoderPosition(dec)
	err = checkCallResult(err, c.start.depth, c.start.length, depth, length)
	if err != nil && !errors.Is(err, errors.ErrUnsupported) && !isSyntacticError(err) {
		return newUnmarshalErrorAtStart(dec, t, &c.start, err)
	}
	return err
}

// checkCallResult returns the error to report for a user function or
// method that may fall through, which returned err after moving the coder
// from prevDepth and prevLength to depth and length (see encoderPosition).
// The call must have written or read exactly one value, or nothing and
// returned an error matching errors.ErrUnsupported, which is then returned
// as is.
func checkCallResult(err error, prevDepth int, prevLength int64, depth int, length int64) error {
	switch {
	case err == nil:
		if prevDepth != depth || prevLength+1 != length {
			return errNonSingularValue
		}
		return nil
	case !errors.Is(err, errors.ErrUnsupported):
		return err
	case prevDepth != depth || prevLength != length:
		return errUnsupportedMutation
	default:
		return err
	}
}

// encoderPosition returns the current depth and the length of the
// innermost collection (or the number of documents at the top level).
func encoderPosition(enc *yamltext.Encoder) (int, int64) {
	depth := enc.StackDepth()
	_, n := enc.StackIndex(depth)
	return depth, n
}

// decoderPosition is like encoderPosition for a Decoder.
func decoderPosition(dec *yamltext.Decoder) (int, int64) {
	depth := dec.StackDepth()
	_, n := dec.StackIndex(depth)
	return depth, n
}

// assertCastableTo panics unless a function on type "to" can ever apply to
// a Go value. Interfaces and unnamed pointer types (as made by taking an
// address) are always accepted. Other types are accepted for marshaling
// only, since an unmarshal function could not modify its argument.
func assertCastableTo(to reflect.Type, marshal bool) {
	switch to.Kind() {
	case reflect.Interface:
		return
	case reflect.Pointer:
		if to.Name() == "" {
			return
		}
	default:
		if marshal {
			return
		}
	}
	if marshal {
		panic(fmt.Sprintf("yaml: input type %v must be an interface type, an unnamed pointer type, or a non-pointer type", to))
	}
	panic(fmt.Sprintf("yaml: input type %v must be an interface type or an unnamed pointer type", to))
}

// castableTo reports whether a function on type "to" applies to an
// addressable value of type "from": "to" is an interface implemented by
// *from, the pointer type *from, or from itself. It must agree with
// addressableValue.castTo.
func castableTo(from, to reflect.Type) bool {
	switch to.Kind() {
	case reflect.Interface:
		return reflect.PointerTo(from).Implements(to)
	case reflect.Pointer:
		return reflect.PointerTo(from) == to
	default:
		return from == to
	}
}

// castTo converts va to type "to", where castableTo(va.Type(), to) holds.
// Interface results always hold a non-nil pointer to the value.
func (va addressableValue) castTo(to reflect.Type) reflect.Value {
	switch to.Kind() {
	case reflect.Interface:
		return va.Addr().Convert(to)
	case reflect.Pointer:
		return va.Addr()
	default:
		return va.Value
	}
}

// castableToFromAny reports whether any of the dynamic types that represent
// arbitrary YAML can be cast to "to".
func castableToFromAny(to reflect.Type) bool {
	for _, from := range []reflect.Type{anyType, boolType, stringType, int64Type, uint64Type, float64Type, bytesType, mapStringAnyType, sliceAnyType} {
		if castableTo(from, to) {
			return true
		}
	}
	return false
}
