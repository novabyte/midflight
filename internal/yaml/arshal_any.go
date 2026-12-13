// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2020 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

package yaml

import (
	"reflect"
	"slices"
	"strconv"

	"github.com/novabyte/midflight/internal/yaml/internal/yamlflags"
	"github.com/novabyte/midflight/internal/yaml/internal/yamlopts"
	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// Fast paths for the any type, used when the shape of the YAML is not known
// in advance (e.g. map[string]any). They avoid reflection for the natural
// Go representation of YAML values.

// marshalValueAny marshals a value held by an any.
func marshalValueAny(enc *yamltext.Encoder, val any, mo *yamlopts.Struct) error {
	switch val := val.(type) {
	case nil:
		return enc.WriteToken(yamltext.Null)
	case bool:
		return enc.WriteToken(yamltext.Bool(val))
	case string:
		return writeToken(enc, stringType, yamltext.String(val))
	case int64:
		return enc.WriteToken(yamltext.Int(val))
	case int:
		return enc.WriteToken(yamltext.Int(int64(val)))
	case uint64:
		return enc.WriteToken(yamltext.Uint(val))
	case float64:
		return enc.WriteToken(yamltext.Float(val))
	case map[string]any:
		return marshalMappingAny(enc, val, mo)
	case []any:
		return marshalSequenceAny(enc, val, mo)
	}

	return marshalDynamic(enc, reflect.ValueOf(val), mo)
}

// marshalDynamic marshals v, the value held by an interface, through an
// addressable temporary copy.
func marshalDynamic(enc *yamltext.Encoder, v reflect.Value, mo *yamlopts.Struct) error {
	t := v.Type()
	temps := lookupTypePool(t)
	tmp := temps.getTemp()
	done := false
	defer func() {
		if done { // see typePool.putTemp
			temps.putTemp(tmp)
		}
	}()
	tmp.Set(v)
	marshal := lookupArshaler(t).marshal
	if mo.Marshalers != nil {
		marshal, _ = mo.Marshalers.(*Marshalers).lookup(marshal, t)
	}
	err := marshal(enc, *tmp, mo)
	done = true
	return err
}

func marshalMappingAny(enc *yamltext.Encoder, m map[string]any, mo *yamlopts.Struct) error {
	if enc.StackDepth() > startDetectingCyclesAfter {
		v := reflect.ValueOf(m)
		if err := visitPointer(enc, v); err != nil {
			return newMarshalErrorBefore(enc, mapStringAnyType, err)
		}
		defer leavePointer(enc, v)
	}
	if m == nil && mo.Flags.Get(yamlflags.FormatNilMapAsNull) {
		return enc.WriteToken(yamltext.Null)
	}
	if err := enc.WriteToken(yamltext.BeginMapping); err != nil {
		return err
	}
	if !mo.Flags.Get(yamlflags.Deterministic) || len(m) <= 1 {
		for name, val := range m {
			if err := writeKey(enc, stringType, name, true, false); err != nil {
				return err
			}
			if err := marshalValueAny(enc, val, mo); err != nil {
				return err
			}
		}
	} else {
		names := stringsPool.get(len(m))
		var i int
		for name := range m {
			(*names)[i] = name
			i++
		}
		slices.Sort(*names)
		for _, name := range *names {
			if err := writeKey(enc, stringType, name, true, false); err != nil {
				stringsPool.put(names)
				return err
			}
			if err := marshalValueAny(enc, m[name], mo); err != nil {
				stringsPool.put(names)
				return err
			}
		}
		stringsPool.put(names)
	}
	return enc.WriteToken(yamltext.EndMapping)
}

func marshalSequenceAny(enc *yamltext.Encoder, s []any, mo *yamlopts.Struct) error {
	if enc.StackDepth() > startDetectingCyclesAfter {
		v := reflect.ValueOf(s)
		if err := visitPointer(enc, v); err != nil {
			return newMarshalErrorBefore(enc, sliceAnyType, err)
		}
		defer leavePointer(enc, v)
	}
	if s == nil && mo.Flags.Get(yamlflags.FormatNilSliceAsNull) {
		return enc.WriteToken(yamltext.Null)
	}
	if err := enc.WriteToken(yamltext.BeginSequence); err != nil {
		return err
	}
	for _, val := range s {
		if err := marshalValueAny(enc, val, mo); err != nil {
			return err
		}
	}
	return enc.WriteToken(yamltext.EndSequence)
}

// unmarshalValueAny unmarshals the next YAML node into its natural Go
// representation: nil, bool, string, int64, uint64, float64, []byte
// (for a string tagged !!binary), map[string]any, or []any.
func unmarshalValueAny(dec *yamltext.Decoder, uo *yamlopts.Struct, sc *stringCache) (any, error) {
	tok, err := dec.ReadToken()
	if err != nil {
		return nil, err
	}
	switch k := tok.Kind(); k {
	case yamltext.KindBeginMapping:
		return unmarshalMappingAny(dec, uo, sc)
	case yamltext.KindBeginSequence:
		return unmarshalSequenceAny(dec, uo, sc)
	default:
		return scalarAny(dec, tok, sc)
	}
}

// scalarAny converts tok, the most recently read scalar token, to its
// natural Go representation. Short strings are interned with sc, which may
// be nil.
func scalarAny(dec *yamltext.Decoder, tok yamltext.Token, sc *stringCache) (any, error) {
	switch k := tok.Kind(); k {
	case yamltext.KindNull:
		return nil, nil
	case yamltext.KindFalse:
		return false, nil
	case yamltext.KindTrue:
		return true, nil
	case yamltext.KindString:
		if tok.Tag() == yamltext.TagBinary {
			s, _ := export.TokenText(tok)
			v := newAddressableValue(bytesType)
			b, err := decodeBinary(&encodingBase64, v, s)
			if err != nil {
				return nil, newUnmarshalErrorAfterWithValue(dec, bytesType, tok, err)
			}
			if b == nil {
				b = []byte{}
			}
			return b, nil
		}
		s, _ := export.TokenText(tok)
		return sc.make(s), nil
	case yamltext.KindNumber:
		if tok.IsInt() {
			if n, err := tok.Int(); err == nil {
				return n, nil
			}
			if n, err := tok.Uint(); err == nil {
				return n, nil
			}
			return nil, newUnmarshalErrorAfterWithValue(dec, anyType, tok, strconv.ErrRange)
		}
		f, err := tok.Float()
		if err != nil {
			return nil, newUnmarshalErrorAfterWithValue(dec, anyType, tok, numberError(err))
		}
		return f, nil
	default:
		return nil, newUnmarshalErrorAfterWithValue(dec, anyType, tok, nil)
	}
}

// unmarshalMappingAny unmarshals the rest of a mapping whose start token
// has been read.
func unmarshalMappingAny(dec *yamltext.Decoder, uo *yamlopts.Struct, sc *stringCache) (map[string]any, error) {
	m := make(map[string]any)
	checkDup := !uo.Flags.Get(yamlflags.AllowDuplicateKeys)
	// When trusted, the Decoder leaves duplicate keys to this loop. For the
	// Decoder, keys without a custom tag are equal if and only if they are
	// the same Go string, which m detects. Other keys go to CheckKey, and
	// tagged records their names.
	trusted := trustKeys(dec, checkDup)
	var tagged map[string]struct{}
	// nulls holds the keys of the nulls of the mapping, which may have no
	// entry in m (see DeleteNullMapEntries), for the duplicate key check.
	deleteNull := uo.Flags.Get(yamlflags.DeleteNullMapEntries)
	var nulls map[string]struct{}
	for {
		tok, err := dec.ReadToken()
		if err != nil {
			return m, err
		}
		if tok.Kind() == yamltext.KindEndMapping {
			return m, nil
		}
		if tok.Kind() != yamltext.KindString {
			return m, newUnmarshalErrorAfter(dec, mapStringAnyType, tok.Kind(), yamltext.ErrNonStringKey)
		}
		implied := impliedStringTag(tok.Tag())
		if trusted && !implied {
			if err := export.CheckKey(dec, tok); err != nil {
				return m, err
			}
		}
		text, _ := export.TokenText(tok)
		name := sc.make(text)
		_, exists := m[name]
		if _, null := nulls[name]; checkDup && (exists || null) {
			if _, ok := tagged[name]; trusted && implied && !ok {
				return m, export.DuplicateKeyError(dec, tok)
			}
			// Keys that differ syntactically (e.g. by a custom tag) may
			// still be the same Go string.
			return m, newUnmarshalErrorAfter(dec, mapStringAnyType, yamltext.KindString, yamltext.ErrDuplicateKey)
		}
		if trusted && !implied {
			if tagged == nil {
				tagged = make(map[string]struct{})
			}
			tagged[name] = struct{}{}
		}
		if deleteNull && dec.PeekKind() == yamltext.KindNull {
			// An explicit null deletes the entry, and an empty node
			// leaves it as it is: neither adds one.
			tok, err := dec.ReadToken()
			if err != nil {
				return m, err
			}
			if !isEmptyNode(tok) {
				delete(m, name)
			}
			if checkDup {
				if nulls == nil {
					nulls = make(map[string]struct{})
				}
				nulls[name] = struct{}{}
			}
			continue
		}
		if exists && dec.PeekKind() == yamltext.KindNull {
			// An empty node keeps the value of a repeated key (with
			// AllowDuplicateKeys), as in other maps.
			tok, err := dec.ReadToken()
			if err != nil {
				return m, err
			}
			if !isEmptyNode(tok) {
				m[name] = nil
			}
			continue
		}
		val, err := unmarshalValueAny(dec, uo, sc)
		m[name] = val
		if err != nil {
			return m, err
		}
	}
}

// unmarshalSequenceAny unmarshals the rest of a sequence whose start token
// has been read.
func unmarshalSequenceAny(dec *yamltext.Decoder, uo *yamlopts.Struct, sc *stringCache) ([]any, error) {
	s := []any{}
	for dec.PeekKind() != yamltext.KindEndSequence {
		val, err := unmarshalValueAny(dec, uo, sc)
		s = append(s, val)
		if err != nil {
			return s, err
		}
	}
	_, err := dec.ReadToken()
	return s, err
}

// isAnyType reports whether an interface of type t can hold every Go
// value, i.e. t has no methods.
func isAnyType(t reflect.Type) bool {
	return t == anyType || anyType.Implements(t)
}

// replaceAny reports whether unmarshaling a YAML node of kind k into an
// empty interface holding a value of type et replaces the value instead of
// decoding into it. Values of the types that represent arbitrary YAML are
// replaced, except that a YAML mapping is merged into a map[string]any.
func replaceAny(et reflect.Type, k yamltext.Kind) bool {
	switch et {
	case mapStringAnyType:
		return k != yamltext.KindBeginMapping
	case sliceAnyType, boolType, stringType, int64Type, uint64Type, float64Type, bytesType:
		return true
	}
	return false
}

func makeInterfaceArshaler(t reflect.Type) *arshaler {
	// Values held by an interface are not addressable, so they are
	// shallow-copied to an addressable value and stored back afterwards.
	var fncs arshaler
	fncs.marshal = func(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct) error {
		if err := rejectFormat(enc, t, mo); err != nil {
			return err
		}
		if va.IsNil() {
			return enc.WriteToken(yamltext.Null)
		}
		// Fast path for the any type without marshal functions for it.
		if t == anyType && (mo.Marshalers == nil || !mo.Marshalers.(*Marshalers).fromAny) {
			return marshalValueAny(enc, va.Elem().Interface(), mo)
		}
		return marshalDynamic(enc, va.Elem(), mo)
	}
	fncs.unmarshal = func(dec *yamltext.Decoder, va addressableValue, uo *yamlopts.Struct) error {
		if err := rejectFormat(dec, t, uo); err != nil {
			return err
		}
		k := dec.PeekKind()
		if k == yamltext.KindNull {
			tok, err := dec.ReadToken()
			if err != nil {
				return err
			}
			if !isEmptyNode(tok) {
				va.SetZero()
			}
			return nil
		}
		var v addressableValue
		if va.IsNil() || (isAnyType(t) && replaceAny(va.Elem().Type(), k)) {
			if !isAnyType(t) {
				return newUnmarshalErrorBefore(dec, t, errNilInterface)
			}
			fromAny := uo.Unmarshalers != nil && uo.Unmarshalers.(*Unmarshalers).fromAny
			switch {
			case !fromAny:
				// Fast path without type-specific functions.
				val, err := unmarshalValueAny(dec, uo, decoderStringCache(dec))
				if val != nil {
					va.Set(reflect.ValueOf(val))
				} else if err == nil {
					va.SetZero()
				}
				return err
			case k == yamltext.KindBeginMapping:
				v = newAddressableValue(mapStringAnyType)
			case k == yamltext.KindBeginSequence:
				v = newAddressableValue(sliceAnyType)
			case k == yamltext.KindInvalid:
				_, err := dec.ReadToken() // report the cached error
				return err
			default:
				return unmarshalScalarAnyWithFuncs(dec, va, uo)
			}
		} else {
			// Shallow-copy the existing value to make it addressable. It is
			// stored back into the interface, so changes at its top level
			// are kept.
			v = newAddressableValue(va.Elem().Type())
			v.Set(va.Elem())
		}
		unmarshal := lookupArshaler(v.Type()).unmarshal
		if uo.Unmarshalers != nil {
			unmarshal, _ = uo.Unmarshalers.(*Unmarshalers).lookup(unmarshal, v.Type())
		}
		err := unmarshal(dec, v, uo)
		va.Set(v.Value)
		return err
	}
	return &fncs
}

// unmarshalScalarAnyWithFuncs unmarshals a scalar into a nil any, calling
// the type-specific unmarshal functions for the natural Go type of the
// scalar. Since the type depends on the token, the scalar is captured as a
// standalone value and then decoded again. Errors are located at the start
// of the scalar in dec, since positions in the copy mean nothing to the
// caller.
func unmarshalScalarAnyWithFuncs(dec *yamltext.Decoder, va addressableValue, uo *yamlopts.Struct) error {
	start := captureValueStart(dec)
	val, err := dec.ReadValue()
	if err != nil {
		return err
	}
	tmp := export.GetBufferedDecoder(val)
	defer export.PutBufferedDecoder(tmp)
	tok, err := tmp.ReadToken()
	if err != nil {
		return newUnmarshalErrorInCopy(dec, anyType, &start, err)
	}
	x, err := scalarAny(tmp, tok, nil)
	if err != nil || x == nil {
		va.SetZero()
		if err != nil {
			return newUnmarshalErrorInCopy(dec, anyType, &start, err)
		}
		return nil
	}
	xt := reflect.TypeOf(x)
	unmarshal, ok := uo.Unmarshalers.(*Unmarshalers).lookup(lookupArshaler(xt).unmarshal, xt)
	if !ok {
		va.Set(reflect.ValueOf(x))
		return nil
	}
	tmp2 := export.GetBufferedDecoder(val)
	done := false
	defer func() {
		// After a panic in a user function, the panic value may hold
		// memory lent by tmp2, so tmp2 is not reused.
		if done {
			export.PutBufferedDecoder(tmp2)
		}
	}()
	v := newAddressableValue(xt)
	err = unmarshal(tmp2, v, uo)
	done = true
	if err != nil {
		return newUnmarshalErrorInCopy(dec, xt, &start, err)
	}
	va.Set(v.Value)
	return nil
}
