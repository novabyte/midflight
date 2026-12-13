// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2020 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

package yaml

import (
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"

	"github.com/novabyte/midflight/internal/yaml/internal/yamlflags"
	"github.com/novabyte/midflight/internal/yaml/internal/yamlopts"
	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

var (
	// The Go types used to represent arbitrary YAML values in an any.
	anyType          = reflect.TypeFor[any]()
	boolType         = reflect.TypeFor[bool]()
	stringType       = reflect.TypeFor[string]()
	int64Type        = reflect.TypeFor[int64]()
	uint64Type       = reflect.TypeFor[uint64]()
	float64Type      = reflect.TypeFor[float64]()
	bytesType        = reflect.TypeFor[[]byte]()
	mapStringAnyType = reflect.TypeFor[map[string]any]()
	sliceAnyType     = reflect.TypeFor[[]any]()

	valueType       = reflect.TypeFor[yamltext.Value]()
	emptyStructType = reflect.TypeFor[struct{}]()
)

func makeDefaultArshaler(t reflect.Type) *arshaler {
	if t == valueType {
		return makeValueArshaler(t)
	}
	switch t.Kind() {
	case reflect.Bool:
		return makeBoolArshaler(t)
	case reflect.String:
		return makeStringArshaler(t)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return makeIntArshaler(t)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return makeUintArshaler(t)
	case reflect.Float32, reflect.Float64:
		return makeFloatArshaler(t)
	case reflect.Map:
		return makeMapArshaler(t)
	case reflect.Struct:
		return makeStructArshaler(t)
	case reflect.Slice:
		fncs := makeSliceArshaler(t)
		if t.Elem().Kind() == reflect.Uint8 {
			return makeBytesArshaler(t, fncs)
		}
		return fncs
	case reflect.Array:
		fncs := makeArrayArshaler(t)
		if t.Elem().Kind() == reflect.Uint8 {
			return makeBytesArshaler(t, fncs)
		}
		return fncs
	case reflect.Pointer:
		return makePointerArshaler(t)
	case reflect.Interface:
		return makeInterfaceArshaler(t)
	default:
		return makeInvalidArshaler(t)
	}
}

// writeToken writes tok, and reports a syntactic error (e.g. an invalid
// UTF-8 string) as a semantic error about t.
func writeToken(enc *yamltext.Encoder, t reflect.Type, tok yamltext.Token) error {
	if err := enc.WriteToken(tok); err != nil {
		if isSyntacticError(err) {
			err = newMarshalErrorBefore(enc, t, err)
		}
		return err
	}
	return nil
}

// writeKey writes name as a string mapping key, and reports a syntactic
// error as a semantic error about t. unique reports that name differs from
// the other keys of the mapping, and plain that export.PlainKey accepted it
// (see export.WriteKey).
func writeKey(enc *yamltext.Encoder, t reflect.Type, name string, unique, plain bool) error {
	if err := export.WriteKey(enc, name, unique, plain); err != nil {
		if isSyntacticError(err) {
			err = newMarshalErrorBefore(enc, t, err)
		}
		return err
	}
	return nil
}

// trustDecoderKeys is cleared by tests to compare the duplicate key
// detection of the semantic layer with that of the Decoder.
var trustDecoderKeys = true

// trustKeys reports whether the caller, rather than dec, detects the
// duplicate keys of the mapping whose start dec read last. It is false
// unless checkDup is set (see export.TrustKeys).
func trustKeys(dec *yamltext.Decoder, checkDup bool) bool {
	return checkDup && trustDecoderKeys && export.TrustKeys(dec)
}

// impliedStringTag reports whether tag, the tag of a string key, is implied
// by its kind. The duplicate key check of the Decoder then compares the key
// as the Go string it unmarshals to, while a key with a custom tag only
// equals keys with the same tag.
func impliedStringTag(tag string) bool {
	return tag == "" || tag == "!" || tag == yamltext.TagStr
}

func makeBoolArshaler(t reflect.Type) *arshaler {
	var fncs arshaler
	fncs.marshal = func(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct) error {
		if err := rejectFormat(enc, t, mo); err != nil {
			return err
		}
		return enc.WriteToken(yamltext.Bool(va.Bool()))
	}
	fncs.unmarshal = func(dec *yamltext.Decoder, va addressableValue, uo *yamlopts.Struct) error {
		if err := rejectFormat(dec, t, uo); err != nil {
			return err
		}
		tok, err := dec.ReadToken()
		if err != nil {
			return err
		}
		switch k := tok.Kind(); k {
		case yamltext.KindNull:
			if !isEmptyNode(tok) {
				va.SetBool(false)
			}
			return nil
		case yamltext.KindTrue, yamltext.KindFalse:
			va.SetBool(k == yamltext.KindTrue)
			return nil
		default:
			return newUnmarshalErrorAfterWithValue(dec, t, tok, nil)
		}
	}
	return &fncs
}

func makeStringArshaler(t reflect.Type) *arshaler {
	var fncs arshaler
	fncs.marshal = func(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct) error {
		if err := rejectFormat(enc, t, mo); err != nil {
			return err
		}
		return writeToken(enc, t, yamltext.String(va.String()))
	}
	fncs.unmarshal = func(dec *yamltext.Decoder, va addressableValue, uo *yamlopts.Struct) error {
		if err := rejectFormat(dec, t, uo); err != nil {
			return err
		}
		tok, err := dec.ReadToken()
		if err != nil {
			return err
		}
		switch k := tok.Kind(); k {
		case yamltext.KindNull:
			if !isEmptyNode(tok) {
				va.SetString("")
			}
			return nil
		case yamltext.KindString:
			text, _ := export.TokenText(tok)
			va.SetString(decoderStringCache(dec).make(text))
			return nil
		default:
			return newUnmarshalErrorAfterWithValue(dec, t, tok, nil)
		}
	}
	return &fncs
}

// numberError returns strconv.ErrRange or strconv.ErrSyntax according to
// err, the error of a Token number accessor.
func numberError(err error) error {
	if errors.Is(err, strconv.ErrRange) {
		return strconv.ErrRange
	}
	return strconv.ErrSyntax
}

// errNotInteger reports a YAML float (e.g. 1.5, 1e3 or .inf) unmarshaled
// into a Go integer. Like the error of [yamltext.Token.Int], it matches
// [strconv.ErrSyntax].
var errNotInteger error = notIntegerError{}

type notIntegerError struct{}

func (notIntegerError) Error() string        { return "number is not an integer" }
func (notIntegerError) Is(target error) bool { return target == strconv.ErrSyntax }

// integerError returns the error to report for err, the error of
// [yamltext.Token.Int] or [yamltext.Token.Uint] for the number tok. A float
// is not an integer, and an integer that cannot be parsed (e.g. a negative
// number into an unsigned integer) is out of range.
func integerError(tok yamltext.Token, err error) error {
	switch {
	case errors.Is(err, strconv.ErrRange):
		return strconv.ErrRange
	case !tok.IsInt():
		return errNotInteger
	default:
		return strconv.ErrRange
	}
}

func makeIntArshaler(t reflect.Type) *arshaler {
	var fncs arshaler
	bits := t.Bits()
	fncs.marshal = func(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct) error {
		if err := rejectFormat(enc, t, mo); err != nil {
			return err
		}
		return enc.WriteToken(yamltext.Int(va.Int()))
	}
	fncs.unmarshal = func(dec *yamltext.Decoder, va addressableValue, uo *yamlopts.Struct) error {
		if err := rejectFormat(dec, t, uo); err != nil {
			return err
		}
		tok, err := dec.ReadToken()
		if err != nil {
			return err
		}
		switch k := tok.Kind(); k {
		case yamltext.KindNull:
			if !isEmptyNode(tok) {
				va.SetInt(0)
			}
			return nil
		case yamltext.KindNumber:
			n, err := tok.Int()
			if err != nil {
				return newUnmarshalErrorAfterWithValue(dec, t, tok, integerError(tok, err))
			}
			if bits < 64 && n != (n<<(64-bits))>>(64-bits) {
				return newUnmarshalErrorAfterWithValue(dec, t, tok, strconv.ErrRange)
			}
			va.SetInt(n)
			return nil
		default:
			return newUnmarshalErrorAfterWithValue(dec, t, tok, nil)
		}
	}
	return &fncs
}

func makeUintArshaler(t reflect.Type) *arshaler {
	var fncs arshaler
	bits := t.Bits()
	fncs.marshal = func(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct) error {
		if err := rejectFormat(enc, t, mo); err != nil {
			return err
		}
		return enc.WriteToken(yamltext.Uint(va.Uint()))
	}
	fncs.unmarshal = func(dec *yamltext.Decoder, va addressableValue, uo *yamlopts.Struct) error {
		if err := rejectFormat(dec, t, uo); err != nil {
			return err
		}
		tok, err := dec.ReadToken()
		if err != nil {
			return err
		}
		switch k := tok.Kind(); k {
		case yamltext.KindNull:
			if !isEmptyNode(tok) {
				va.SetUint(0)
			}
			return nil
		case yamltext.KindNumber:
			n, err := tok.Uint()
			if err != nil {
				return newUnmarshalErrorAfterWithValue(dec, t, tok, integerError(tok, err))
			}
			if bits < 64 && n>>bits != 0 {
				return newUnmarshalErrorAfterWithValue(dec, t, tok, strconv.ErrRange)
			}
			va.SetUint(n)
			return nil
		default:
			return newUnmarshalErrorAfterWithValue(dec, t, tok, nil)
		}
	}
	return &fncs
}

func makeFloatArshaler(t reflect.Type) *arshaler {
	var fncs arshaler
	bits := t.Bits()
	fncs.marshal = func(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct) error {
		if err := rejectFormat(enc, t, mo); err != nil {
			return err
		}
		if bits == 32 {
			return enc.WriteToken(yamltext.Float32(float32(va.Float())))
		}
		return enc.WriteToken(yamltext.Float(va.Float()))
	}
	fncs.unmarshal = func(dec *yamltext.Decoder, va addressableValue, uo *yamlopts.Struct) error {
		if err := rejectFormat(dec, t, uo); err != nil {
			return err
		}
		tok, err := dec.ReadToken()
		if err != nil {
			return err
		}
		switch k := tok.Kind(); k {
		case yamltext.KindNull:
			if !isEmptyNode(tok) {
				va.SetFloat(0)
			}
			return nil
		case yamltext.KindNumber:
			f, err := tok.Float()
			if err != nil {
				return newUnmarshalErrorAfterWithValue(dec, t, tok, numberError(err))
			}
			if bits == 32 && !math.IsInf(f, 0) && math.Abs(f) > math.MaxFloat32 {
				return newUnmarshalErrorAfterWithValue(dec, t, tok, strconv.ErrRange)
			}
			va.SetFloat(f)
			return nil
		default:
			return newUnmarshalErrorAfterWithValue(dec, t, tok, nil)
		}
	}
	return &fncs
}

// binaryEncoding describes one of the encodings selectable with the
// `format` tag option of a []byte or [N]byte field.
type binaryEncoding struct {
	encode    func(dst, src []byte) []byte
	decode    func(dst, src []byte) ([]byte, error)
	encLen    func(n int) int
	tagBinary bool // whether the output is tagged !!binary
}

var (
	encodingBase64    = binaryEncoding{base64.StdEncoding.AppendEncode, base64.StdEncoding.AppendDecode, base64.StdEncoding.EncodedLen, true}
	encodingBase64URL = binaryEncoding{base64.URLEncoding.AppendEncode, base64.URLEncoding.AppendDecode, base64.URLEncoding.EncodedLen, false}
	encodingBase32    = binaryEncoding{base32.StdEncoding.AppendEncode, base32.StdEncoding.AppendDecode, base32.StdEncoding.EncodedLen, false}
	encodingBase32Hex = binaryEncoding{base32.HexEncoding.AppendEncode, base32.HexEncoding.AppendDecode, base32.HexEncoding.EncodedLen, false}
	encodingBase16    = binaryEncoding{hex.AppendEncode, hex.AppendDecode, hex.EncodedLen, false}
)

// lookupBinaryEncoding returns the encoding for a `format` tag value. ok is
// false for an unknown format, and asArray is true for "array".
func lookupBinaryEncoding(format string) (enc *binaryEncoding, asArray, ok bool) {
	switch format {
	case "base64":
		return &encodingBase64, false, true
	case "base64url":
		return &encodingBase64URL, false, true
	case "base32":
		return &encodingBase32, false, true
	case "base32hex":
		return &encodingBase32Hex, false, true
	case "base16", "hex":
		return &encodingBase16, false, true
	case "array":
		return nil, true, true
	}
	return nil, false, false
}

// isYAMLSpace reports whether c is whitespace or a line break, which binary
// data ignores.
func isYAMLSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func makeBytesArshaler(t reflect.Type, fncs *arshaler) *arshaler {
	// A []namedByte is treated as a sequence of named bytes ([]T)
	// rather than as binary data, as in json/v2.
	if t.Elem().PkgPath() != "" {
		return fncs
	}
	marshalArray := fncs.marshal
	unmarshalArray := fncs.unmarshal
	fncs.marshal = func(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct) error {
		be := &encodingBase64
		if format, ok := fieldFormat(mo); ok {
			e, asArray, ok := lookupBinaryEncoding(format)
			switch {
			case !ok:
				return newInvalidFormatError(enc, t, mo)
			case asArray:
				clearFormat(mo)
				return marshalArray(enc, va, mo)
			}
			be = e
		}
		if va.Kind() == reflect.Slice && va.IsNil() && mo.Flags.Get(yamlflags.FormatNilSliceAsNull) {
			return enc.WriteToken(yamltext.Null)
		}
		bp := scratchPool.get(0)
		b := be.encode(*bp, va.Bytes())
		tok := yamltext.String(string(b))
		*bp = b
		scratchPool.put(bp)
		if be.tagBinary {
			tok = tok.WithTag(yamltext.TagBinary)
		}
		return enc.WriteToken(tok)
	}
	fncs.unmarshal = func(dec *yamltext.Decoder, va addressableValue, uo *yamlopts.Struct) error {
		be := &encodingBase64
		if format, ok := fieldFormat(uo); ok {
			e, asArray, ok := lookupBinaryEncoding(format)
			switch {
			case !ok:
				return newInvalidFormatError(dec, t, uo)
			case asArray:
				clearFormat(uo)
				return unmarshalArray(dec, va, uo)
			}
			be = e
		}
		tok, err := dec.ReadToken()
		if err != nil {
			return err
		}
		switch k := tok.Kind(); k {
		case yamltext.KindNull:
			if !isEmptyNode(tok) {
				va.SetZero()
			}
			return nil
		case yamltext.KindString:
			s, _ := export.TokenText(tok)
			b, err := decodeBinary(be, va, s)
			if err != nil {
				return newUnmarshalErrorAfterWithValue(dec, t, tok, err)
			}
			if va.Kind() == reflect.Array {
				dst := va.Bytes()
				if len(b) != len(dst) {
					return newUnmarshalErrorAfterWithValue(dec, t, tok, fmt.Errorf("decoded length of %d mismatches array length of %d", len(b), len(dst)))
				}
				copy(dst, b)
				return nil
			}
			if b == nil {
				b = []byte{}
			}
			va.SetBytes(b)
			return nil
		default:
			return newUnmarshalErrorAfterWithValue(dec, t, tok, nil)
		}
	}
	return fncs
}

// decodeBinary decodes s with be after removing whitespace and line
// breaks. For a slice, the result reuses the capacity of the destination.
func decodeBinary(be *binaryEncoding, va addressableValue, s string) ([]byte, error) {
	src := unsafeBytes(s)
	for i := 0; i < len(src); i++ {
		if isYAMLSpace(src[i]) {
			compact := make([]byte, 0, len(src))
			for _, c := range src {
				if !isYAMLSpace(c) {
					compact = append(compact, c)
				}
			}
			src = compact
			break
		}
	}
	var dst []byte
	if va.Kind() == reflect.Slice {
		dst = va.Bytes()[:0]
	}
	b, err := be.decode(dst, src)
	if err != nil {
		return nil, err
	}
	// Reject unpadded input, which the decoders may otherwise accept.
	if len(src) != be.encLen(len(b)) {
		return nil, errors.New("illegal base64 data: invalid length")
	}
	return b, nil
}

func makeValueArshaler(t reflect.Type) *arshaler {
	var fncs arshaler
	fncs.nonDefault = true
	fncs.marshal = func(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct) error {
		if err := rejectFormat(enc, t, mo); err != nil {
			return err
		}
		v, _ := reflect.TypeAssert[*yamltext.Value](va.Addr())
		if len(*v) == 0 {
			return enc.WriteToken(yamltext.Null)
		}
		return writeMarshaledValue(enc, t, *v, nil)
	}
	fncs.unmarshal = func(dec *yamltext.Decoder, va addressableValue, uo *yamlopts.Struct) error {
		if err := rejectFormat(dec, t, uo); err != nil {
			return err
		}
		if peekEmptyNode(dec) {
			_, err := dec.ReadToken() // absent, like other default values
			return err
		}
		val, err := dec.ReadValue()
		if err != nil {
			return err
		}
		v, _ := reflect.TypeAssert[*yamltext.Value](va.Addr())
		*v = val.Clone()
		return nil
	}
	return &fncs
}

func makeInvalidArshaler(t reflect.Type) *arshaler {
	var fncs arshaler
	fncs.marshal = func(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct) error {
		return newMarshalErrorBefore(enc, t, nil)
	}
	fncs.unmarshal = func(dec *yamltext.Decoder, va addressableValue, uo *yamlopts.Struct) error {
		return newUnmarshalErrorBefore(dec, t, nil)
	}
	return &fncs
}
