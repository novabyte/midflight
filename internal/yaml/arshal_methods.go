// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2020 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

package yaml

import (
	"encoding"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"unsafe"

	"github.com/novabyte/midflight/internal/yaml/internal/yamlopts"
	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// errNonTextValue reports a YAML collection or an unexpanded alias
// unmarshaled into an encoding.TextUnmarshaler.
var errNonTextValue = errors.New("YAML value must be a string, number or boolean")

var (
	yamlMarshalerType       = reflect.TypeFor[Marshaler]()
	yamlMarshalerToType     = reflect.TypeFor[MarshalerTo]()
	yamlUnmarshalerType     = reflect.TypeFor[Unmarshaler]()
	yamlUnmarshalerFromType = reflect.TypeFor[UnmarshalerFrom]()
	textAppenderType        = reflect.TypeFor[encoding.TextAppender]()
	textMarshalerType       = reflect.TypeFor[encoding.TextMarshaler]()
	textUnmarshalerType     = reflect.TypeFor[encoding.TextUnmarshaler]()

	allMarshalerTypes   = []reflect.Type{yamlMarshalerToType, yamlMarshalerType, textAppenderType, textMarshalerType}
	allUnmarshalerTypes = []reflect.Type{yamlUnmarshalerFromType, yamlUnmarshalerType, textUnmarshalerType}
	allMethodTypes      = append(allMarshalerTypes, allUnmarshalerTypes...)
)

// Marshaler is implemented by types that can marshal themselves.
// It is recommended that types implement [MarshalerTo] unless the
// implementation is trying to avoid a hard dependency on the yamltext
// package.
//
// MarshalYAML must return a single YAML node (a scalar, mapping or
// sequence, in block or flow style) as a standalone document without
// document markers. The output is validated and re-encoded at the current
// position of the encoder, so its indentation does not matter. It is
// recommended that implementations return a buffer that is safe for the
// caller to retain and potentially mutate.
//
// A method with a pointer receiver may be called on a temporary copy that
// is reused after the call (see [Marshal]). Implementations must not keep
// the address of their receiver.
//
// Implementations must not return [errors.ErrUnsupported].
//
// A method named MarshalYAML with another signature (such as
// "MarshalYAML() (any, error)" from other YAML libraries) is not ignored.
// Marshaling the type reports a [SemanticError], unless a function in
// [WithMarshalers] handles the type or the type implements [MarshalerTo].
type Marshaler interface {
	MarshalYAML() ([]byte, error)
}

// MarshalerTo is implemented by types that can marshal themselves.
// It is recommended that types implement MarshalerTo instead of [Marshaler]
// since this is both more performant and flexible.
// If a type implements both Marshaler and MarshalerTo,
// then MarshalerTo takes precedence. In such a case, both implementations
// should aim to have equivalent behavior for the default marshal options.
//
// The implementation must write only one YAML node to the Encoder.
// Alternatively, it may return [errors.ErrUnsupported] (or an error
// wrapping it) without writing anything, in which case the value is
// marshaled according to the next applicable rule of [Marshal] (e.g. a
// [Marshaler] method or the default representation). Returning
// errors.ErrUnsupported after writing to the Encoder is an error.
// Implementations must not retain the pointer to [yamltext.Encoder], nor
// the address of their receiver, which may be a temporary copy (see
// [Marshaler]).
//
// The MarshalYAMLTo method should not be called directly, since it may
// return errors.ErrUnsupported. Call [MarshalEncode] instead.
type MarshalerTo interface {
	MarshalYAMLTo(*yamltext.Encoder) error
}

// Unmarshaler is implemented by types that can unmarshal themselves.
// It is recommended that types implement [UnmarshalerFrom] unless the
// implementation is trying to avoid a hard dependency on the yamltext
// package.
//
// The input is a single YAML node re-encoded as a standalone document in
// compact flow style (see [yamltext.Decoder.ReadValue]), with aliases
// expanded and anchors removed. It can be passed to [Unmarshal]. An empty
// node (e.g. "key:" with no value) is written as "null", so UnmarshalYAML
// cannot tell it from an explicit null; [UnmarshalerFrom] can, from the
// text of the null token.
//
// It is recommended that UnmarshalYAML implement merge semantics when
// unmarshaling into a pre-populated value.
//
// Implementations must not mutate the input []byte, and must copy it to
// keep it after returning, also in a returned error or a panic value: it
// may be reused for later input.
//
// The receiver may be a temporary copy that is reused after the call (see
// [Unmarshal]). Implementations must not keep its address.
//
// Implementations must not return [errors.ErrUnsupported].
//
// A method named UnmarshalYAML with another signature (such as
// "UnmarshalYAML(func(any) error) error" from other YAML libraries) is not
// ignored. Unmarshaling into the type reports a [SemanticError], unless a
// function in [WithUnmarshalers] handles the type or the type implements
// [UnmarshalerFrom].
type Unmarshaler interface {
	UnmarshalYAML([]byte) error
}

// UnmarshalerFrom is implemented by types that can unmarshal themselves.
// It is recommended that types implement UnmarshalerFrom instead of
// [Unmarshaler] since this is both more performant and flexible.
// If a type implements both Unmarshaler and UnmarshalerFrom,
// then UnmarshalerFrom takes precedence. In such a case, both implementations
// should aim to have equivalent behavior for the default unmarshal options.
//
// The implementation must read only one YAML node from the Decoder.
// It is recommended that UnmarshalYAMLFrom implement merge semantics when
// unmarshaling into a pre-populated value. Alternatively, it may return
// [errors.ErrUnsupported] (or an error wrapping it) without reading
// anything (peeking with [yamltext.Decoder.PeekKind] is allowed), in which
// case the value is unmarshaled according to the next applicable rule of
// [Unmarshal]. Returning errors.ErrUnsupported after reading from the
// Decoder is an error.
//
// An empty node (e.g. "key:" with no value) is read as a
// [yamltext.KindNull] token with empty text and no tag, while an explicit
// null has the text "null", "~" (and so on) or a tag. The default
// representation treats an empty node as absent and leaves the value
// unchanged.
//
// Implementations must not retain the pointer to [yamltext.Decoder], nor
// the address of their receiver, which may be a temporary copy (see
// [Unmarshaler]). The UnmarshalYAMLFrom method should not be called
// directly, since it may return errors.ErrUnsupported. Call
// [UnmarshalDecode] instead.
type UnmarshalerFrom interface {
	UnmarshalYAMLFrom(*yamltext.Decoder) error
}

// makeMethodArshaler wraps fncs with arshalers that call the marshal and
// unmarshal methods implemented by t (or *t), in order of increasing
// precedence so that the method with the highest precedence is outermost.
func makeMethodArshaler(fncs *arshaler, t reflect.Type) *arshaler {
	// Methods are attached to the arshaler of the non-pointer type, whose
	// values are always addressable, so that a method is never called on a
	// nil pointer or interface receiver.
	if t.Kind() == reflect.Pointer || t.Kind() == reflect.Interface {
		return fncs
	}

	if ok := implementsAny(t, textMarshalerType); ok {
		fncs.nonDefault = true
		fncs.marshal = func(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct) error {
			marshaler, _ := reflect.TypeAssert[encoding.TextMarshaler](va.Addr())
			b, err := marshaler.MarshalText()
			if err != nil {
				return newMarshalErrorBefore(enc, t, wrapErrUnsupported(err, "MarshalText method"))
			}
			return writeToken(enc, t, yamltext.String(string(b)))
		}
	}

	if ok := implementsAny(t, textAppenderType); ok {
		fncs.nonDefault = true
		fncs.marshal = func(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct) error {
			appender, _ := reflect.TypeAssert[encoding.TextAppender](va.Addr())
			bp := scratchPool.get(0)
			b, err := appender.AppendText(*bp)
			if err != nil {
				scratchPool.put(bp)
				return newMarshalErrorBefore(enc, t, wrapErrUnsupported(err, "AppendText method"))
			}
			s := string(b)
			*bp = b
			scratchPool.put(bp)
			return writeToken(enc, t, yamltext.String(s))
		}
	}

	// A method with the name of a marshal method of this package but
	// another signature (e.g. for another YAML library) is an error, not
	// ignored silently.
	if err := badMethodError(t, true); err != nil {
		fncs.nonDefault = true
		fncs.marshal = func(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct) error {
			return newMarshalErrorBefore(enc, t, err)
		}
	}

	if ok := implementsAny(t, yamlMarshalerType); ok {
		fncs.nonDefault = true
		fncs.marshal = func(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct) error {
			marshaler, _ := reflect.TypeAssert[Marshaler](va.Addr())
			val, err := marshaler.MarshalYAML()
			return writeMarshaledValue(enc, t, val, wrapErrUnsupported(err, "MarshalYAML method"))
		}
	}

	if ok := implementsAny(t, yamlMarshalerToType); ok {
		fncs.nonDefault = true
		prevMarshal := fncs.marshal
		fncs.marshal = func(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct) error {
			call := beginEncoderCall(enc)
			marshaler, _ := reflect.TypeAssert[MarshalerTo](va.Addr())
			err := marshaler.MarshalYAMLTo(enc)
			if err = call.end(enc, t, err); err != nil && errors.Is(err, errors.ErrUnsupported) {
				return prevMarshal(enc, va, mo)
			}
			return err
		}
	}

	if ok := implementsAny(t, textUnmarshalerType); ok {
		fncs.nonDefault = true
		fncs.unmarshal = func(dec *yamltext.Decoder, va addressableValue, uo *yamlopts.Struct) error {
			tok, err := dec.ReadToken()
			if err != nil {
				return err
			}
			switch tok.Kind() {
			case yamltext.KindNull:
				if !isEmptyNode(tok) {
					va.SetZero()
				}
				return nil
			case yamltext.KindString, yamltext.KindNumber, yamltext.KindTrue, yamltext.KindFalse:
				// A number or boolean passes its text as written (e.g.
				// 0x10 or True), so a type that parses its own text gets
				// the same text from a plain scalar as from a quoted one.
			default:
				return newUnmarshalErrorAfterWithValue(dec, t, tok, errNonTextValue)
			}
			s, ok := export.TokenText(tok)
			if !ok {
				s = tok.String()
			}
			unmarshaler, _ := reflect.TypeAssert[encoding.TextUnmarshaler](va.Addr())
			if err := unmarshaler.UnmarshalText(unsafeBytes(s)); err != nil {
				err = wrapErrUnsupported(err, "UnmarshalText method")
				if !isSemanticError(err) && !isSyntacticError(err) {
					err = newUnmarshalErrorAfterWithValue(dec, t, tok, err)
				}
				return err
			}
			return nil
		}
	}

	if err := badMethodError(t, false); err != nil {
		fncs.nonDefault = true
		fncs.unmarshal = func(dec *yamltext.Decoder, va addressableValue, uo *yamlopts.Struct) error {
			return newUnmarshalErrorBefore(dec, t, err)
		}
	}

	if ok := implementsAny(t, yamlUnmarshalerType); ok {
		fncs.nonDefault = true
		fncs.unmarshal = func(dec *yamltext.Decoder, va addressableValue, uo *yamlopts.Struct) error {
			start := captureValueStart(dec)
			val, err := dec.ReadValue()
			if err != nil {
				return err // must be a syntactic or I/O error
			}
			unmarshaler, _ := reflect.TypeAssert[Unmarshaler](va.Addr())
			if err := unmarshaler.UnmarshalYAML(val); err != nil {
				return newUnmarshalValueError(dec, t, &start, err, "UnmarshalYAML method")
			}
			return nil
		}
	}

	if ok := implementsAny(t, yamlUnmarshalerFromType); ok {
		fncs.nonDefault = true
		prevUnmarshal := fncs.unmarshal
		fncs.unmarshal = func(dec *yamltext.Decoder, va addressableValue, uo *yamlopts.Struct) error {
			call := beginDecoderCall(dec)
			unmarshaler, _ := reflect.TypeAssert[UnmarshalerFrom](va.Addr())
			err := unmarshaler.UnmarshalYAMLFrom(dec)
			if err = call.end(dec, t, err); err != nil && errors.Is(err, errors.ErrUnsupported) {
				return prevUnmarshal(dec, va, uo)
			}
			return err
		}
	}

	return fncs
}

// yamlMethods lists the marshal and unmarshal methods of this package.
// Each is looked up by a constant name, because a MethodByName call with a
// name the linker cannot see makes it keep every exported method of every
// type in the program.
var yamlMethods = [...]struct {
	name    string
	lookup  func(reflect.Type) (reflect.Method, bool) // MethodByName(name)
	iface   reflect.Type
	marshal bool   // whether it is a marshal method
	want    string // the expected signature
}{
	{"MarshalYAML", func(t reflect.Type) (reflect.Method, bool) { return t.MethodByName("MarshalYAML") },
		yamlMarshalerType, true, "MarshalYAML() ([]byte, error)"},
	{"MarshalYAMLTo", func(t reflect.Type) (reflect.Method, bool) { return t.MethodByName("MarshalYAMLTo") },
		yamlMarshalerToType, true, "MarshalYAMLTo(*yamltext.Encoder) error"},
	{"UnmarshalYAML", func(t reflect.Type) (reflect.Method, bool) { return t.MethodByName("UnmarshalYAML") },
		yamlUnmarshalerType, false, "UnmarshalYAML([]byte) error"},
	{"UnmarshalYAMLFrom", func(t reflect.Type) (reflect.Method, bool) { return t.MethodByName("UnmarshalYAMLFrom") },
		yamlUnmarshalerFromType, false, "UnmarshalYAMLFrom(*yamltext.Decoder) error"},
}

// badMethodError returns an error for a marshal method (if marshal is set)
// or unmarshal method of t or *t that has the name of a method of this
// package but not its signature, or nil if there is none. Such methods are
// usually written for another YAML library, e.g.
// "MarshalYAML() (any, error)".
func badMethodError(t reflect.Type, marshal bool) error {
	pt := reflect.PointerTo(t)
	for _, m := range yamlMethods {
		if m.marshal != marshal {
			continue
		}
		if method, ok := m.lookup(pt); ok && !implementsAny(t, m.iface) {
			return fmt.Errorf("method %s does not implement yaml.%s: has signature %s, want %s",
				m.name, m.iface.Name(), methodSignature(method), m.want)
		}
	}
	return nil
}

// methodSignature formats the signature of m without its receiver,
// e.g. "MarshalYAML() (interface {}, error)".
func methodSignature(m reflect.Method) string {
	var sb strings.Builder
	sb.WriteString(m.Name)
	sb.WriteByte('(')
	mt := m.Type
	for i := 1; i < mt.NumIn(); i++ { // skip the receiver
		if i > 1 {
			sb.WriteString(", ")
		}
		if i == mt.NumIn()-1 && mt.IsVariadic() {
			sb.WriteString("...")
			sb.WriteString(mt.In(i).Elem().String())
		} else {
			sb.WriteString(mt.In(i).String())
		}
	}
	sb.WriteByte(')')
	switch mt.NumOut() {
	case 0:
	case 1:
		sb.WriteByte(' ')
		sb.WriteString(mt.Out(0).String())
	default:
		sb.WriteString(" (")
		for i := range mt.NumOut() {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(mt.Out(i).String())
		}
		sb.WriteByte(')')
	}
	return sb.String()
}

// implementsAny reports whether t or *t implements any of the interfaces.
func implementsAny(t reflect.Type, ifaceTypes ...reflect.Type) bool {
	for _, ifaceType := range ifaceTypes {
		if t.Implements(ifaceType) || reflect.PointerTo(t).Implements(ifaceType) {
			return true
		}
	}
	return false
}

// unsafeBytes returns the bytes of s without copying. The result must not
// be mutated.
func unsafeBytes(s string) []byte {
	if len(s) == 0 {
		return []byte{}
	}
	return unsafe.Slice(unsafe.StringData(s), len(s))
}
