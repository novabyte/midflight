// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2020 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

package yaml

import (
	"bytes"
	"encoding"
	"io"
	"iter"
	"reflect"
	"sync"
	"time"

	"github.com/novabyte/midflight/internal/yaml/internal"
	"github.com/novabyte/midflight/internal/yaml/internal/yamlflags"
	"github.com/novabyte/midflight/internal/yaml/internal/yamlopts"
	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// Reference the encoding and time packages so that pkgsite links to them.
var (
	_ encoding.TextMarshaler
	_ encoding.TextAppender
	_ encoding.TextUnmarshaler
	_ time.Time
	_ time.Duration
)

// export gives access to the internals of package yamltext.
var export = yamltext.Internal.Export(&internal.AllowInternalUse)

// Marshal serializes a Go value as a []byte according to the provided
// marshal and encode options (while ignoring unmarshal or decode options).
// The output is a single YAML document.
//
// Type-specific marshal functions and methods take precedence over the
// default representation of a value. Functions or methods that operate on
// *T are only called when encoding a value of type T (by taking its
// address) or a non-nil value of *T. Marshal ensures that a value is always
// addressable (by copying the value if necessary) so that these functions
// and methods can be consistently called. For performance, pass Marshal a
// non-nil pointer to the value.
//
// Such a copy (of an input not passed by pointer, a map key or value, or a
// value held in an interface) is a temporary that is reused after the
// call. Functions and methods, text methods included, must not keep the
// address they are given.
//
// The input value is encoded as YAML according to the following rules:
//
//   - If any type-specific functions in a [WithMarshalers] option match
//     the value type, then those functions are called to encode the value.
//     If all applicable functions return [errors.ErrUnsupported],
//     then the value is encoded according to subsequent rules.
//
//   - If the value type implements [MarshalerTo],
//     then the MarshalYAMLTo method is called to encode the value.
//     If the method returns [errors.ErrUnsupported],
//     then the value is encoded according to subsequent rules.
//
//   - If the value type has a method named MarshalYAML or MarshalYAMLTo
//     that does not implement [Marshaler] or [MarshalerTo] (e.g. one
//     written for another YAML library), this fails with a [SemanticError].
//
//   - If the value type implements [Marshaler], then the MarshalYAML
//     method is called to encode the value. The result must be a single
//     valid YAML node.
//
//   - If the value type implements [encoding.TextAppender] or
//     [encoding.TextMarshaler] (checked in this order), then AppendText or
//     MarshalText is called and its result is encoded as a YAML string.
//
//   - Otherwise, the value is encoded according to the value's type
//     as described below.
//
// Most Go types have a default YAML representation as follows:
//
//   - A Go boolean is encoded as a YAML boolean (true or false).
//
//   - A Go string is encoded as a YAML string. The encoder quotes it
//     if it would otherwise resolve to another kind (e.g. "true" or "1").
//
//   - A Go []byte or [N]byte is encoded as a YAML string tagged !!binary
//     holding the base64 encoding of the bytes (RFC 4648, section 4).
//
//   - A Go integer is encoded as a YAML integer in decimal notation.
//
//   - A Go float is encoded as a YAML float. NaN and ±Inf are encoded as
//     .nan, .inf and -.inf.
//
//   - A Go map is encoded as a YAML mapping, where each Go map key and
//     value is recursively encoded as a key and value pair. Keys keep their
//     natural kind (e.g. integer keys become YAML integers) and must encode
//     as YAML scalars. The map is traversed in a non-deterministic order
//     unless the [Deterministic] option is specified. A nil map is encoded
//     as an empty mapping unless [FormatNilMapAsNull] is specified.
//
//   - A Go struct is encoded as a YAML mapping (see "YAML Representation
//     of Go structs" in the package docs).
//
//   - A Go slice or array is encoded as a YAML sequence of its recursively
//     encoded elements. A nil slice is encoded as an empty sequence unless
//     [FormatNilSliceAsNull] is specified.
//
//   - A Go pointer or interface is encoded as a YAML null if nil, and
//     otherwise as the recursively encoded underlying value.
//
//   - A Go [time.Time] is encoded as a YAML string holding the time in
//     RFC 3339 format with nanosecond precision.
//
//   - A Go [time.Duration] is encoded as a YAML string in the format of
//     [time.Duration.String] (e.g. "1h30m0s").
//
//   - A [yamltext.Value] is written verbatim (re-encoded by the encoder).
//
//   - All other Go types (e.g. complex numbers, channels and functions)
//     have no default representation and result in a [SemanticError].
//
// Cyclic data structures are detected and result in a [SemanticError].
func Marshal(in any, opts ...Options) (out []byte, err error) {
	enc := export.GetBufferedEncoder(opts...)
	done := false
	defer func() {
		// After a panic, the panic value may hold memory lent by the
		// encoder, so the encoder is not reused.
		if done {
			export.PutBufferedEncoder(enc)
		}
	}()
	err = marshalEncode(enc, in, export.EncoderOptions(enc))
	done = true
	if err != nil {
		return nil, err
	}
	return bytes.Clone(export.EncoderBytes(enc)), nil
}

// MarshalWrite serializes a Go value into an [io.Writer] according to the
// provided marshal and encode options (while ignoring unmarshal or decode
// options). The output is a single YAML document.
// See [Marshal] for details about the conversion of a Go value into YAML.
func MarshalWrite(out io.Writer, in any, opts ...Options) error {
	enc := export.GetStreamingEncoder(out, opts...)
	done := false
	defer func() {
		if done { // see Marshal
			export.PutStreamingEncoder(enc)
		}
	}()
	err := marshalEncode(enc, in, export.EncoderOptions(enc))
	done = true
	return err
}

// MarshalEncode serializes a Go value into a [yamltext.Encoder] according to
// the provided marshal options (while ignoring unmarshal, encode, or decode
// options). Any marshal-relevant options already specified on the
// [yamltext.Encoder] take lower precedence than the set of options provided
// by the caller. Unlike [Marshal] and [MarshalWrite], encode options are
// ignored because they must have already been specified on the provided
// [yamltext.Encoder].
//
// Each call at the top level of the stream writes one YAML document, and
// the encoder separates documents with "---". See [Marshal] for details
// about the conversion of a Go value into YAML.
//
// If a panic from a marshal method or function unwinds through
// MarshalEncode, the options of out are restored, but its position and
// output are unspecified. The caller must then reset out with
// [yamltext.Encoder.Reset] or discard it.
func MarshalEncode(out *yamltext.Encoder, in any, opts ...Options) error {
	mo := export.EncoderOptions(out)
	optsOriginal := *mo
	done := false
	defer func() {
		*mo = optsOriginal
		if !done {
			// A panic is unwinding, and its value may hold memory that out
			// lent to the code that panicked.
			export.AbandonEncoder(out)
		}
	}()
	clearFormat(mo) // a format only applies to a single struct field
	if len(opts) > 0 {
		mo.JoinWithoutCoderOptions(opts...)
	}
	err := marshalEncode(out, in, mo)
	done = true
	return err
}

func marshalEncode(out *yamltext.Encoder, in any, mo *yamlopts.Struct) error {
	v := reflect.ValueOf(in)
	if !v.IsValid() || (v.Kind() == reflect.Pointer && v.IsNil()) {
		return out.WriteToken(yamltext.Null)
	}
	// Methods with pointer receivers need an addressable value, so a
	// non-pointer input is copied into a pooled temporary.
	var va addressableValue
	done := false
	if v.Kind() != reflect.Pointer {
		temps := lookupTypePool(v.Type())
		tmp := temps.getTemp()
		defer func() {
			if done { // see typePool.putTemp
				temps.putTemp(tmp)
			}
		}()
		tmp.Set(v)
		va = *tmp
	} else {
		va = addressableValue{v.Elem()} // dereferenced pointer is always addressable
	}
	t := va.Type()

	marshal := lookupArshaler(t).marshal
	if mo.Marshalers != nil {
		marshal, _ = mo.Marshalers.(*Marshalers).lookup(marshal, t)
	}
	err := marshal(out, va, mo)
	done = true
	return err
}

// Unmarshal decodes a []byte input into a Go value according to the provided
// unmarshal and decode options (while ignoring marshal or encode options).
// The input must be a YAML stream with at most one document. If it holds no
// documents (e.g. it is empty or only has comments), Unmarshal succeeds and
// leaves out unchanged. The output must be a non-nil pointer.
//
// Type-specific unmarshal functions and methods take precedence over the
// default representation of a value. Functions or methods that operate on
// *T are only called when decoding a value of type T (by taking its
// address) or a non-nil value of *T. Unmarshal ensures that a value is
// always addressable (by copying the value if necessary) so that these
// functions and methods can be consistently called.
//
// A map key or value, or a value held in an interface, is unmarshaled into
// a temporary copy, which is then stored and may be reused. Functions and
// methods, text methods included, must not keep the address they are given.
//
// The input is decoded into the output according to the following rules:
//
//   - If any type-specific functions in a [WithUnmarshalers] option match
//     the value type, then those functions are called to decode the YAML
//     value. If all applicable functions return [errors.ErrUnsupported],
//     then the input is decoded according to subsequent rules.
//
//   - If the value type implements [UnmarshalerFrom],
//     then the UnmarshalYAMLFrom method is called to decode the YAML value.
//     If the method returns [errors.ErrUnsupported],
//     then the input is decoded according to subsequent rules.
//
//   - If the value type has a method named UnmarshalYAML or
//     UnmarshalYAMLFrom that does not implement [Unmarshaler] or
//     [UnmarshalerFrom] (e.g. one written for another YAML library),
//     this fails with a [SemanticError].
//
//   - If the value type implements [Unmarshaler], then the UnmarshalYAML
//     method is called with the YAML value as a standalone
//     [yamltext.Value] in flow style.
//
//   - If the value type implements [encoding.TextUnmarshaler], then the
//     UnmarshalText method is called with the decoded value of a YAML
//     string, or with the text of a YAML number or boolean as written in
//     the input (e.g. 1024, 0x10, 1e3 or True; for !!int 5, the text after
//     the tag). An explicit null stores the zero value and an empty node
//     leaves the value unchanged, without calling the method. A YAML
//     mapping or sequence fails with a [SemanticError]. The method must
//     copy the text to keep it, also in a returned error or a panic value,
//     because the text may lie in memory reused for later input.
//
//   - Otherwise, the YAML value is decoded according to the value's type
//     as described below.
//
// An explicit YAML null ("null", "~", "Null", "NULL" or a node tagged
// !!null) may be decoded into every supported Go value, and stores its
// zero value, unless [DeleteNullMapEntries] or [SkipNullFields] says
// otherwise for a map entry or a struct field. An empty node is a null
// too, but it leaves the Go value unchanged (see "Empty values" in the
// package docs). Functions and methods receive it as a null like any other
// node, except where those options apply.
//
// Kinds are matched strictly: if the Go value type does not handle the
// YAML kind (e.g. a YAML number into a Go string), this fails with a
// [SemanticError]. Unless otherwise specified, the decoded value replaces
// any pre-existing value.
//
// The representation of each type is as follows:
//
//   - A Go boolean is decoded from a YAML boolean.
//
//   - A Go string is decoded from a YAML string (a quoted, block or tagged
//     scalar, or a plain scalar that does not resolve to another kind).
//
//   - A Go []byte or [N]byte is decoded from a YAML string holding base64
//     data, with or without the !!binary tag. Whitespace and line breaks
//     in the data are ignored. For a [N]byte, the input must decode to
//     exactly N bytes, otherwise it fails with a [SemanticError].
//
//   - A Go integer is decoded from a YAML integer (decimal, 0o octal or
//     0x hexadecimal). It fails with a [SemanticError] if the number is a
//     float or overflows the Go integer type.
//
//   - A Go float is decoded from a YAML integer or float, including
//     .inf, -.inf and .nan. It fails if it overflows the Go float type.
//
//   - A Go map is decoded from a YAML mapping, where each YAML key and
//     value pair is recursively decoded as the Go map key and value. Maps
//     are not cleared, and a nil map is allocated. If the decoded key
//     matches an existing entry, the YAML value is decoded into the entry
//     value, so an empty value keeps it; a new entry with an empty value
//     stores the zero value. Keys of a Go string kind must be YAML strings,
//     otherwise this fails with a [SemanticError] wrapping
//     [yamltext.ErrNonStringKey].
//
//   - A Go struct is decoded from a YAML mapping (see "YAML Representation
//     of Go structs" in the package docs).
//
//   - A Go slice is decoded from a YAML sequence, where each YAML entry is
//     recursively decoded and appended to the Go slice. A nil slice is
//     allocated, and otherwise its length is reset to zero first. An empty
//     entry appends the zero value.
//
//   - A Go array is decoded from a YAML sequence, where each YAML entry is
//     recursively decoded into the corresponding Go array element. Each
//     element is zeroed first, except that an empty entry leaves it
//     unchanged. It fails with a [SemanticError] if the sequence does not
//     have exactly as many entries as the array.
//
//   - A Go pointer stores nil for an explicit YAML null. Otherwise, a nil
//     pointer is allocated and the input is decoded into the value it
//     points to.
//
//   - A Go interface stores nil for an explicit YAML null. Otherwise, a nil
//     empty interface is set to a Go bool, string, int64, uint64, float64,
//     []byte, map[string]any or []any according to the YAML node (see the
//     package docs). A non-empty interface must already hold a non-nil
//     value to decode into, otherwise this fails with a [SemanticError].
//
//   - A Go [time.Time] is decoded from a YAML string holding the time in
//     RFC 3339 format.
//
//   - A Go [time.Duration] is decoded from a YAML string in the format of
//     [time.ParseDuration], or from the YAML integer 0 written exactly so.
//     Other numbers need a numeric format option, e.g. format:sec.
//
//   - A [yamltext.Value] receives a copy of the YAML node re-encoded in
//     flow style (see [yamltext.Decoder.ReadValue]).
//
//   - All other Go types (e.g. complex numbers, channels and functions)
//     have no default representation and result in a [SemanticError].
//
// In general, unmarshaling follows merge semantics (similar to RFC 7396):
// for any YAML kind other than a mapping, the decoded Go value replaces
// the destination value, while a YAML mapping is merged into it, with
// matching keys merged recursively.
func Unmarshal(in []byte, out any, opts ...Options) error {
	dec := export.GetBufferedDecoder(in, opts...)
	done := false
	defer func() {
		// After a panic, the panic value may hold memory lent by the
		// decoder (e.g. the bytes given to UnmarshalText), so the decoder
		// is not reused.
		if done {
			export.PutBufferedDecoder(dec)
		}
	}()
	keepStringCache(dec)
	err := unmarshalDecode(dec, out, export.DecoderOptions(dec), true)
	done = true
	return err
}

// UnmarshalRead deserializes a Go value from an [io.Reader] according to the
// provided unmarshal and decode options (while ignoring marshal or encode
// options). The input must be a YAML stream with at most one document.
// It consumes the entirety of [io.Reader] until [io.EOF] is encountered,
// without reporting an error for EOF. If the stream holds no documents,
// UnmarshalRead succeeds and leaves out unchanged. The output must be a
// non-nil pointer. See [Unmarshal] for details about the conversion of YAML
// into a Go value.
func UnmarshalRead(in io.Reader, out any, opts ...Options) error {
	dec := export.GetStreamingDecoder(in, opts...)
	done := false
	defer func() {
		if done { // see Unmarshal
			export.PutStreamingDecoder(dec)
		}
	}()
	keepStringCache(dec)
	err := unmarshalDecode(dec, out, export.DecoderOptions(dec), true)
	done = true
	return err
}

// UnmarshalDecode deserializes a Go value from a [yamltext.Decoder] according
// to the provided unmarshal options (while ignoring marshal, encode, or decode
// options). Any unmarshal options already specified on the [yamltext.Decoder]
// take lower precedence than the set of options provided by the caller.
// Unlike [Unmarshal] and [UnmarshalRead], decode options are ignored because
// they must have already been specified on the provided [yamltext.Decoder].
//
// The input may be a stream of zero or more YAML documents. At the top
// level of the stream, UnmarshalDecode unmarshals only the next document,
// and reports [io.EOF] if there are no more. The output must be a non-nil
// pointer. See [Unmarshal] for details about the conversion of YAML into a
// Go value.
//
// If a panic from an unmarshal method or function, or from the
// [io.Reader] of in, unwinds through UnmarshalDecode, the options of in
// are restored but its position is unspecified. Every later read from in
// then reports an error until the caller resets it with
// [yamltext.Decoder.Reset] or discards it.
func UnmarshalDecode(in *yamltext.Decoder, out any, opts ...Options) error {
	uo := export.DecoderOptions(in)
	optsOriginal := *uo
	done := false
	defer func() {
		*uo = optsOriginal
		if !done {
			// A panic is unwinding, and its value may hold memory that in
			// lent to the code that panicked.
			export.AbandonDecoder(in)
		}
	}()
	clearFormat(uo) // a format only applies to a single struct field
	if len(opts) > 0 {
		uo.JoinWithoutCoderOptions(opts...)
	}
	err := unmarshalDecode(in, out, uo, false)
	done = true
	return err
}

// Documents returns an iterator over the remaining documents of the stream
// read by dec, which must be at the top level of the stream (between
// documents). Each iteration unmarshals the next document into a new value
// of type T with the provided unmarshal options, as [UnmarshalDecode] does,
// and yields it.
//
// A document without content (only "---" or comments) is skipped. A
// document holding an explicit null (e.g. "--- null") is unmarshaled like
// any other, which yields the zero value of T unless a function or method
// for T decides otherwise.
//
// Iteration stops at the end of the stream, which is not reported, or
// after yielding the zero value of T and the first error. If the loop
// exits early, dec is positioned after the last document yielded, ready to
// be read further.
//
// For example:
//
//	dec := yamltext.NewDecoder(r)
//	for cfg, err := range yaml.Documents[Config](dec) {
//		if err != nil {
//			return err
//		}
//		...
//	}
func Documents[T any](dec *yamltext.Decoder, opts ...Options) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var zero T
		for {
			if dec.StackDepth() == 0 && peekEmptyNode(dec) {
				// Skip a document without content.
				if _, err := dec.ReadToken(); err != nil {
					yield(zero, err)
					return
				}
				continue
			}
			var v T
			switch err := UnmarshalDecode(dec, &v, opts...); {
			case err == io.EOF:
				return
			case err != nil:
				yield(zero, err)
				return
			}
			if !yield(v, nil) {
				return
			}
		}
	}
}

func unmarshalDecode(in *yamltext.Decoder, out any, uo *yamlopts.Struct, last bool) error {
	v := reflect.ValueOf(out)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return &SemanticError{action: "unmarshal", GoType: reflect.TypeOf(out), Err: internal.ErrNonNilReference}
	}
	va := addressableValue{v.Elem()} // dereferenced pointer is always addressable
	t := va.Type()

	// The stream has no (further) documents.
	if in.StackDepth() == 0 && in.PeekKind() == yamltext.KindInvalid {
		_, err := in.ReadToken()
		if err == io.EOF && last {
			return nil
		}
		return err
	}

	unmarshal := lookupArshaler(t).unmarshal
	if uo.Unmarshalers != nil {
		unmarshal, _ = uo.Unmarshalers.(*Unmarshalers).lookup(unmarshal, t)
	}
	if export.DecoderCache(in) == nil {
		// A Decoder of the caller holds a string cache only during the
		// outermost call.
		sc := stringCachePool.get()
		export.SetDecoderCache(in, sc)
		defer func() {
			export.SetDecoderCache(in, nil)
			stringCachePool.put(sc)
		}()
	}
	if err := unmarshal(in, va, uo); err != nil {
		if err == io.EOF {
			pos := in.TokenPosition()
			return &yamltext.SyntacticError{ByteOffset: pos.ByteOffset, Line: pos.Line, Column: pos.Column, Err: io.ErrUnexpectedEOF}
		}
		return err
	}
	if last {
		return export.CheckEOF(in)
	}
	return nil
}

// isEmptyNode reports whether tok, a null token read from a Decoder, is an
// empty node ("key:" or "- " with no value, or a document with no content)
// rather than an explicit null such as "null", "~" or a node tagged
// !!null. The default unmarshalers leave the destination unchanged for an
// empty node, and set it to its zero value for an explicit null.
func isEmptyNode(tok yamltext.Token) bool {
	if tok.Tag() != "" {
		return false
	}
	s, ok := export.TokenText(tok)
	return ok && s == ""
}

// peekEmptyNode reports whether the next value of dec is an empty node
// (see isEmptyNode).
func peekEmptyNode(dec *yamltext.Decoder) bool {
	if dec.PeekKind() != yamltext.KindNull {
		return false
	}
	tok, err := dec.PeekToken()
	return err == nil && isEmptyNode(tok)
}

// addressableValue wraps a reflect.Value known to be addressable, so that
// Addr and Set may be called on it. The compiler cannot check this; the type
// only makes every construction site explicit, so that it can be audited.
type addressableValue struct{ reflect.Value }

// newAddressableValue returns a new addressable zero value of type t.
func newAddressableValue(t reflect.Type) addressableValue {
	return addressableValue{reflect.New(t).Elem()}
}

// All marshal and unmarshal behavior is implemented with these signatures.
// The *yamlopts.Struct argument is the live option set of the Encoder or
// Decoder, which may also hold semantic options. Arshalers may modify it
// temporarily (e.g. to pass a `format` tag option to a field).
type (
	marshaler   = func(*yamltext.Encoder, addressableValue, *yamlopts.Struct) error
	unmarshaler = func(*yamltext.Decoder, addressableValue, *yamlopts.Struct) error
)

// arshaler holds the marshal and unmarshal functions of a type.
type arshaler struct {
	marshal    marshaler
	unmarshal  unmarshaler
	nonDefault bool // whether a method or special type overrides the default
}

var lookupArshalerCache sync.Map // map[reflect.Type]*arshaler

// lookupArshaler returns the cached marshal and unmarshal functions for t.
func lookupArshaler(t reflect.Type) *arshaler {
	if v, ok := lookupArshalerCache.Load(t); ok {
		return v.(*arshaler)
	}

	fncs := makeDefaultArshaler(t)
	fncs = makeMethodArshaler(fncs, t)
	fncs = makeTimeArshaler(fncs, t)

	// Use the stored arshaler, so that a duplicate made by a concurrent
	// call can be garbage collected.
	v, _ := lookupArshalerCache.LoadOrStore(t, fncs)
	return v.(*arshaler)
}

// A `format` tag option applies to the value of a single struct field. The
// struct arshaler sets it in the options while it processes the field (see
// setFieldFormat), and the arshaler of the field type interprets it.
// Arshalers of collections clear it so that it does not reach their
// elements, while pointers pass it on to the value they point to.

// fieldFormat returns the `format` tag option that applies to the current
// value, and reports whether there is one.
func fieldFormat(o *yamlopts.Struct) (string, bool) {
	if !o.Flags.Has(yamlflags.FormatTag) {
		return "", false
	}
	return o.Format, true
}

// rejectFormat returns an error if a `format` tag option applies to the
// current value, of a type t that supports none.
func rejectFormat[C *yamltext.Encoder | *yamltext.Decoder](c C, t reflect.Type, o *yamlopts.Struct) error {
	if o.Flags.Has(yamlflags.FormatTag) {
		return newInvalidFormatError(c, t, o)
	}
	return nil
}

// takeNilFormat interprets and clears the `format` tag option, if any, of
// the current map or slice value. It returns whether a nil value is written
// as null (emitNull if there is no format), and whether the format is valid
// (emitnull, emitempty or none).
func takeNilFormat(o *yamlopts.Struct, emitNull bool) (bool, bool) {
	format, ok := fieldFormat(o)
	if !ok {
		return emitNull, true
	}
	switch format {
	case "emitnull":
		emitNull = true
	case "emitempty":
		emitNull = false
	default:
		return emitNull, false
	}
	clearFormat(o)
	return emitNull, true
}

// setFieldFormat sets the `format` tag option of a struct field in o, if
// format is not empty. It returns the flags to pass to resetFieldFormat.
func setFieldFormat(o *yamlopts.Struct, format string) yamlflags.Flags {
	saved := o.Flags
	if format != "" {
		o.Flags.Set(yamlflags.FormatTag | 1)
		o.Format = format
	}
	return saved
}

// resetFieldFormat restores the flags returned by setFieldFormat and
// clears the format.
func resetFieldFormat(o *yamlopts.Struct, flags yamlflags.Flags) {
	o.Flags = flags
	o.Format = ""
}

// clearFormat removes any `format` tag option from o.
func clearFormat(o *yamlopts.Struct) {
	o.Flags.Clear(yamlflags.FormatTag)
	o.Format = ""
}

// namedIndex associates a map key with the index of its value in a slice,
// for sorting map entries by key.
type namedIndex struct {
	name  string
	index int
}
