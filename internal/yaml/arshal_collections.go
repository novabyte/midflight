// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2020 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

package yaml

import (
	"cmp"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/novabyte/midflight/internal/yaml/internal"
	"github.com/novabyte/midflight/internal/yaml/internal/yamlflags"
	"github.com/novabyte/midflight/internal/yaml/internal/yamlopts"
	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// startDetectingCyclesAfter is the nesting depth after which pointers,
// maps and slices are tracked to detect cycles while marshaling.
const startDetectingCyclesAfter = 1000

// seenPointers is the set of pointers currently being marshaled.
type seenPointers = map[typedPointer]struct{}

type typedPointer struct {
	typ reflect.Type
	ptr any // always stores unsafe.Pointer, but avoids depending on unsafe
	len int // remember slice length to avoid false positives
}

// seenPointersByEncoder maps an Encoder to the set of pointers being
// marshaled into it. An entry exists only while values deeper than
// startDetectingCyclesAfter are being marshaled.
var seenPointersByEncoder sync.Map // map[*yamltext.Encoder]*seenPointers

// visitPointer visits the pointer of v, and returns an error if it is
// already being marshaled. After a successful visit, the caller must call
// leavePointer.
func visitPointer(enc *yamltext.Encoder, v reflect.Value) error {
	p := typedPointer{v.Type(), v.UnsafePointer(), sliceLen(v)}
	m, _ := seenPointersByEncoder.Load(enc)
	if m == nil {
		m, _ = seenPointersByEncoder.LoadOrStore(enc, &seenPointers{})
	}
	seen := m.(*seenPointers)
	if _, ok := (*seen)[p]; ok {
		return internal.ErrCycle
	}
	(*seen)[p] = struct{}{}
	return nil
}

func leavePointer(enc *yamltext.Encoder, v reflect.Value) {
	m, _ := seenPointersByEncoder.Load(enc)
	if m == nil {
		return
	}
	seen := m.(*seenPointers)
	delete(*seen, typedPointer{v.Type(), v.UnsafePointer(), sliceLen(v)})
	if len(*seen) == 0 {
		seenPointersByEncoder.Delete(enc)
	}
}

func sliceLen(v reflect.Value) int {
	if v.Kind() == reflect.Slice {
		return v.Len()
	}
	return 0
}

var (
	errUnsupportedKey = errors.New("map key type must marshal as a YAML scalar")
	errNilField       = errors.New("cannot set embedded pointer to unexported struct type")
	errArrayUnderflow = errors.New("too few sequence entries")
	errArrayOverflow  = errors.New("too many sequence entries")
	errNilInterface   = errors.New("cannot derive concrete type for nil interface with finite type set")
)

// isScalarKeyType reports whether values of t may be map keys, which must
// be YAML scalars.
func isScalarKeyType(t reflect.Type) bool {
	if implementsAny(t, allMethodTypes...) || t == timeTimeType || t == timeDurationType {
		return true
	}
	switch t.Kind() {
	case reflect.Bool, reflect.String,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Interface:
		return true
	case reflect.Pointer:
		return isScalarKeyType(t.Elem())
	case reflect.Array:
		return t.Elem().Kind() == reflect.Uint8 && t.Elem().PkgPath() == ""
	}
	return false
}

// mapKeyWithUniqueRepresentation reports whether YAML scalars that the
// syntactic duplicate key check finds distinct always unmarshal to
// distinct Go values of kind k.
func mapKeyWithUniqueRepresentation(k reflect.Kind) bool {
	// Strings are not listed: keys that differ only by a custom tag
	// (e.g. "a" and "!foo a") are distinct YAML keys but the same Go string.
	switch k {
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return true
	}
	return false
}

func makeMapArshaler(t reflect.Type) *arshaler {
	// Map entries are not addressable, so they are shallow-copied to
	// addressable temporaries and stored back afterwards.
	var fncs arshaler
	var (
		once    sync.Once
		keyFncs *arshaler
		valFncs *arshaler
	)
	// Temporaries holding a key and a value.
	var keyTemps, valTemps *typePool
	init := func() {
		keyFncs = lookupArshaler(t.Key())
		valFncs = lookupArshaler(t.Elem())
		keyTemps = lookupTypePool(t.Key())
		valTemps = lookupTypePool(t.Elem())
	}
	keyType := t.Key()
	scalarKey := isScalarKeyType(keyType)
	stringKey := keyType.Kind() == reflect.String
	uniqueKey := mapKeyWithUniqueRepresentation(keyType.Kind())

	// marshalEntries writes the n > 0 entries of the map va. Methods with
	// pointer receivers are called on temporaries, which go back to their
	// pools only on a clean exit (see typePool.putTemp).
	marshalEntries := func(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct, n int, nonDefaultKey bool, marshalKey, marshalVal marshaler) error {
		kp, vp := keyTemps.getTemp(), valTemps.getTemp()
		var valsp *addressableValue // the values, if sorted by string key
		var entries *[]namedIndex
		done := false
		defer func() {
			if entries != nil {
				namedIndexPool.put(entries)
			}
			if done {
				keyTemps.putTemp(kp)
				valTemps.putTemp(vp)
				if valsp != nil {
					valTemps.putSlice(valsp)
				}
			}
		}()
		k, v := *kp, *vp

		var err error
		switch {
		case !mo.Flags.Get(yamlflags.Deterministic) || n <= 1:
			// Distinct Go strings are distinct keys.
			uniqueKey := stringKey && !nonDefaultKey
			for iter := va.MapRange(); iter.Next(); {
				k.SetIterKey(iter)
				if uniqueKey {
					err = writeKey(enc, keyType, k.String(), true, false)
				} else {
					err = marshalKey(enc, k, mo)
				}
				if err != nil {
					break
				}
				v.SetIterValue(iter)
				if err = marshalVal(enc, v, mo); err != nil {
					break
				}
			}
		case !nonDefaultKey && stringKey:
			// Copy the values into a slice while iterating, since looking
			// up each value by key would allocate a copy.
			entries = namedIndexPool.get(n)
			valsp = valTemps.getSlice(n)
			vals := valsp.Value
			for i, iter := 0, va.MapRange(); i < n && iter.Next(); i++ {
				k.SetIterKey(iter)
				vals.Index(i).SetIterValue(iter)
				(*entries)[i] = namedIndex{k.String(), i}
			}
			slices.SortFunc(*entries, func(x, y namedIndex) int { return strings.Compare(x.name, y.name) })
			for _, e := range *entries {
				if err = writeKey(enc, keyType, e.name, true, false); err != nil {
					break
				}
				if err = marshalVal(enc, addressableValue{vals.Index(e.index)}, mo); err != nil {
					break
				}
			}
		default:
			err = marshalSortedEntries(enc, va, mo, t, nonDefaultKey, marshalKey, marshalVal)
		}
		done = true
		return err
	}

	isMapStringAny := t == mapStringAnyType
	fncs.marshal = func(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct) error {
		// Use the reflection-free implementation for map[string]any
		// unless the options need the general one.
		_, hasFormat := fieldFormat(mo)
		if isMapStringAny && !hasFormat &&
			(mo.Marshalers == nil || !mo.Marshalers.(*Marshalers).fromAny) {
			m, _ := reflect.TypeAssert[map[string]any](va.Value)
			return marshalMappingAny(enc, m, mo)
		}
		if enc.StackDepth() > startDetectingCyclesAfter {
			if err := visitPointer(enc, va.Value); err != nil {
				return newMarshalErrorBefore(enc, t, err)
			}
			defer leavePointer(enc, va.Value)
		}

		emitNull, ok := takeNilFormat(mo, mo.Flags.Get(yamlflags.FormatNilMapAsNull))
		if !ok {
			return newInvalidFormatError(enc, t, mo)
		}
		if !scalarKey {
			return newMarshalErrorBefore(enc, t, errUnsupportedKey)
		}

		n := va.Len()
		if n == 0 && emitNull && va.IsNil() {
			return enc.WriteToken(yamltext.Null)
		}

		once.Do(init)
		if err := enc.WriteToken(yamltext.BeginMapping); err != nil {
			return err
		}
		if n > 0 {
			nonDefaultKey := keyFncs.nonDefault
			marshalKey := keyFncs.marshal
			marshalVal := valFncs.marshal
			if mo.Marshalers != nil {
				var ok bool
				marshalKey, ok = mo.Marshalers.(*Marshalers).lookup(marshalKey, keyType)
				marshalVal, _ = mo.Marshalers.(*Marshalers).lookup(marshalVal, t.Elem())
				nonDefaultKey = nonDefaultKey || ok
			}
			if keyType.Kind() == reflect.Interface {
				marshalKey = checkDynamicKey(marshalKey)
			}
			if err := marshalEntries(enc, va, mo, n, nonDefaultKey, marshalKey, marshalVal); err != nil {
				return err
			}
		}
		return enc.WriteToken(yamltext.EndMapping)
	}

	// unmarshalEntries reads the entries of a mapping whose start has been
	// read into the map va, through the temporaries k and v.
	unmarshalEntries := func(dec *yamltext.Decoder, va addressableValue, uo *yamlopts.Struct, k, v addressableValue, nonDefaultKey bool, unmarshalKey, unmarshalVal unmarshaler) error {
		fastStringKey := stringKey && !nonDefaultKey

		// The syntactic layer rejects duplicate scalar keys, but keys that
		// differ syntactically may unmarshal to the same Go value (e.g.
		// 1.0 and 1 into a float64 key, or "a" and "!foo a" into a string
		// key). An existing entry reveals them. If the map was not empty
		// at first, or a null may delete an entry (DeleteNullMapEntries),
		// the keys of this mapping are tracked in seen instead.
		deleteNull := uo.Flags.Get(yamlflags.DeleteNullMapEntries)
		checkDup := !uo.Flags.Get(yamlflags.AllowDuplicateKeys) && (nonDefaultKey || !uniqueKey)
		mergeDup := checkDup && (va.Len() > 0 || deleteNull)
		var seen reflect.Value
		var seenStrings map[string]struct{}
		if mergeDup && !fastStringKey {
			seen = reflect.MakeMap(reflect.MapOf(keyType, emptyStructType))
		}
		var sc *stringCache
		if fastStringKey {
			sc = decoderStringCache(dec)
		}
		// When trusted, the Decoder leaves duplicate keys to this loop, as
		// for a map[string]any (see unmarshalMappingAny).
		trusted := fastStringKey && trustKeys(dec, checkDup)
		var tagged map[string]struct{}

		for {
			var tok yamltext.Token
			var name string
			implied := true
			if fastStringKey {
				var err error
				if tok, err = dec.ReadToken(); err != nil {
					return err
				}
				if tok.Kind() == yamltext.KindEndMapping {
					return nil
				}
				if tok.Kind() != yamltext.KindString {
					return newUnmarshalErrorAfter(dec, t, tok.Kind(), yamltext.ErrNonStringKey)
				}
				if trusted {
					if implied = impliedStringTag(tok.Tag()); !implied {
						if err := export.CheckKey(dec, tok); err != nil {
							return err
						}
					}
				}
				text, _ := export.TokenText(tok)
				name = sc.make(text)
				k.SetString(name)
			} else {
				if dec.PeekKind() == yamltext.KindEndMapping {
					_, err := dec.ReadToken()
					return err
				}
				k.SetZero()
				if err := unmarshalKey(dec, k, uo); err != nil {
					if serr, ok := err.(*SemanticError); ok && serr.Err == nil && stringKey {
						serr.Err = yamltext.ErrNonStringKey
					}
					return err
				}
				if k.Kind() == reflect.Interface && !k.IsNil() && !k.Elem().Type().Comparable() {
					return newUnmarshalErrorAfter(dec, t, 0, fmt.Errorf("invalid incomparable key type %v", k.Elem().Type()))
				}
			}

			// With deleteNull, a key seen in this mapping may have no
			// entry, so seen is checked for every key.
			if v2 := va.MapIndex(k.Value); v2.IsValid() || deleteNull {
				if checkDup {
					dup := !mergeDup
					switch {
					case seen.IsValid():
						dup = seen.MapIndex(k.Value).IsValid()
					case mergeDup:
						_, dup = seenStrings[name]
					}
					if dup {
						if _, ok := tagged[name]; trusted && implied && !ok {
							return export.DuplicateKeyError(dec, tok)
						}
						return newUnmarshalErrorAfter(dec, t, 0, yamltext.ErrDuplicateKey)
					}
				}
				if v2.IsValid() {
					v.Set(v2)
				} else {
					v.SetZero()
				}
			} else {
				v.SetZero()
			}
			if trusted && !implied {
				if tagged == nil {
					tagged = make(map[string]struct{})
				}
				tagged[name] = struct{}{}
			}

			var err error
			if deleteNull && dec.PeekKind() == yamltext.KindNull {
				// An explicit null deletes the entry, and an empty node
				// leaves it as it is: neither adds one.
				var null yamltext.Token
				if null, err = dec.ReadToken(); err == nil && !isEmptyNode(null) {
					va.SetMapIndex(k.Value, reflect.Value{})
				}
			} else {
				err = unmarshalVal(dec, v, uo)
				va.SetMapIndex(k.Value, v.Value)
			}
			switch {
			case seen.IsValid():
				seen.SetMapIndex(k.Value, reflect.Zero(emptyStructType))
			case mergeDup:
				if seenStrings == nil {
					seenStrings = make(map[string]struct{})
				}
				seenStrings[name] = struct{}{}
			}
			if err != nil {
				return err
			}
		}
	}

	fncs.unmarshal = func(dec *yamltext.Decoder, va addressableValue, uo *yamlopts.Struct) error {
		if _, ok := takeNilFormat(uo, false); !ok {
			return newInvalidFormatError(dec, t, uo)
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
		case yamltext.KindBeginMapping:
			if !scalarKey {
				return newUnmarshalErrorAfter(dec, t, k, errUnsupportedKey)
			}
			once.Do(init)
			if va.IsNil() {
				va.Set(reflect.MakeMap(t))
			}

			nonDefaultKey := keyFncs.nonDefault
			unmarshalKey := keyFncs.unmarshal
			unmarshalVal := valFncs.unmarshal
			if uo.Unmarshalers != nil {
				var ok bool
				unmarshalKey, ok = uo.Unmarshalers.(*Unmarshalers).lookup(unmarshalKey, keyType)
				unmarshalVal, _ = uo.Unmarshalers.(*Unmarshalers).lookup(unmarshalVal, t.Elem())
				nonDefaultKey = nonDefaultKey || ok
			}
			kp, vp := keyTemps.getTemp(), valTemps.getTemp()
			done := false
			defer func() {
				if done { // see typePool.putTemp
					keyTemps.putTemp(kp)
					valTemps.putTemp(vp)
				}
			}()
			err := unmarshalEntries(dec, va, uo, *kp, *vp, nonDefaultKey, unmarshalKey, unmarshalVal)
			done = true
			return err
		default:
			return newUnmarshalErrorAfter(dec, t, k, nil)
		}
	}
	return &fncs
}

// checkDynamicKey wraps the marshaler of an interface map key type so that
// it rejects keys holding a collection (which would be written as a complex
// "? " key), as unmarshaling does.
func checkDynamicKey(marshal marshaler) marshaler {
	return func(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct) error {
		if !va.IsNil() {
			if et := va.Elem().Type(); !isScalarKeyType(et) {
				return newMarshalErrorBefore(enc, et, errUnsupportedKey)
			}
		}
		return marshal(enc, va, mo)
	}
}

// marshalSortedEntries writes the entries of a map with at least two
// entries in a deterministic order. Numeric and boolean keys without marshal
// methods are ordered by value, and other keys by their marshaled text.
func marshalSortedEntries(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct, t reflect.Type, nonDefaultKey bool, marshalKey, marshalVal marshaler) error {
	n := va.Len()
	keyTemps, valTemps := lookupTypePool(t.Key()), lookupTypePool(t.Elem())
	keysp, valsp := keyTemps.getSlice(n), valTemps.getSlice(n)
	entries := namedIndexPool.get(n)
	done := false
	defer func() {
		namedIndexPool.put(entries)
		if done { // see typePool.putTemp
			keyTemps.putSlice(keysp)
			valTemps.putSlice(valsp)
		}
	}()
	keys, vals := keysp.Value, valsp.Value
	for i, iter := 0, va.MapRange(); i < n && iter.Next(); i++ {
		keys.Index(i).SetIterKey(iter)
		vals.Index(i).SetIterValue(iter)
		(*entries)[i] = namedIndex{index: i}
	}
	err := sortEntries(*entries, keys, mo, nonDefaultKey, marshalKey)
	if err == nil {
		for _, e := range *entries {
			if err = marshalKey(enc, addressableValue{keys.Index(e.index)}, mo); err != nil {
				break
			}
			if err = marshalVal(enc, addressableValue{vals.Index(e.index)}, mo); err != nil {
				break
			}
		}
	}
	done = true
	return err
}

// sortEntries sorts the entries of a map by their keys, held in keys at the
// indexes of the entries (see marshalSortedEntries).
func sortEntries(entries []namedIndex, keys reflect.Value, mo *yamlopts.Struct, nonDefaultKey bool, marshalKey marshaler) error {
	key := func(e namedIndex) reflect.Value { return keys.Index(e.index) }
	kind := keys.Type().Elem().Kind()
	switch {
	case !nonDefaultKey && kind >= reflect.Int && kind <= reflect.Int64:
		slices.SortFunc(entries, func(x, y namedIndex) int { return cmp.Compare(key(x).Int(), key(y).Int()) })
	case !nonDefaultKey && kind >= reflect.Uint && kind <= reflect.Uintptr:
		slices.SortFunc(entries, func(x, y namedIndex) int { return cmp.Compare(key(x).Uint(), key(y).Uint()) })
	case !nonDefaultKey && (kind == reflect.Float32 || kind == reflect.Float64):
		slices.SortFunc(entries, func(x, y namedIndex) int { return cmp.Compare(key(x).Float(), key(y).Float()) })
	case !nonDefaultKey && kind == reflect.Bool:
		slices.SortFunc(entries, func(x, y namedIndex) int { return compareBool(key(x).Bool(), key(y).Bool()) })
	default:
		// Order by the marshaled representation of the keys.
		for i := range entries {
			e := &entries[i]
			tmp := export.GetBufferedEncoder()
			if err := marshalKey(tmp, addressableValue{key(*e)}, mo); err != nil {
				export.PutBufferedEncoder(tmp)
				return err
			}
			e.name = string(export.EncoderBytes(tmp))
			export.PutBufferedEncoder(tmp)
		}
		slices.SortStableFunc(entries, func(x, y namedIndex) int { return strings.Compare(x.name, y.name) })
	}
	return nil
}

func makeSliceArshaler(t reflect.Type) *arshaler {
	var fncs arshaler
	var (
		once    sync.Once
		valFncs *arshaler
	)
	init := func() {
		valFncs = lookupArshaler(t.Elem())
	}
	fncs.marshal = func(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct) error {
		if enc.StackDepth() > startDetectingCyclesAfter {
			if err := visitPointer(enc, va.Value); err != nil {
				return newMarshalErrorBefore(enc, t, err)
			}
			defer leavePointer(enc, va.Value)
		}

		emitNull, ok := takeNilFormat(mo, mo.Flags.Get(yamlflags.FormatNilSliceAsNull))
		if !ok {
			return newInvalidFormatError(enc, t, mo)
		}

		n := va.Len()
		if n == 0 && emitNull && va.IsNil() {
			return enc.WriteToken(yamltext.Null)
		}

		once.Do(init)
		if err := enc.WriteToken(yamltext.BeginSequence); err != nil {
			return err
		}
		marshal := valFncs.marshal
		if mo.Marshalers != nil {
			marshal, _ = mo.Marshalers.(*Marshalers).lookup(marshal, t.Elem())
		}
		for i := range n {
			v := addressableValue{va.Index(i)} // indexed slice element is always addressable
			if err := marshal(enc, v, mo); err != nil {
				return err
			}
		}
		return enc.WriteToken(yamltext.EndSequence)
	}
	emptySlice := reflect.MakeSlice(t, 0, 0)
	fncs.unmarshal = func(dec *yamltext.Decoder, va addressableValue, uo *yamlopts.Struct) error {
		if _, ok := takeNilFormat(uo, false); !ok {
			return newInvalidFormatError(dec, t, uo)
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
		case yamltext.KindBeginSequence:
			once.Do(init)
			unmarshal := valFncs.unmarshal
			if uo.Unmarshalers != nil {
				unmarshal, _ = uo.Unmarshalers.(*Unmarshalers).lookup(unmarshal, t.Elem())
			}
			mustZero := true // the unused capacity may hold stale values
			cap := va.Cap()
			if cap > 0 {
				va.SetLen(cap)
			}
			var i int
			for dec.PeekKind() != yamltext.KindEndSequence {
				if i == cap {
					va.Grow(1)
					cap = va.Cap()
					va.SetLen(cap)
					mustZero = false // Grow zero-initializes the new capacity
				}
				v := addressableValue{va.Index(i)} // indexed slice element is always addressable
				i++
				if mustZero {
					v.SetZero()
				}
				if err := unmarshal(dec, v, uo); err != nil {
					va.SetLen(i)
					return err
				}
			}
			if i == 0 {
				va.Set(emptySlice)
			} else {
				va.SetLen(i)
			}
			_, err := dec.ReadToken()
			return err
		default:
			return newUnmarshalErrorAfter(dec, t, k, nil)
		}
	}
	return &fncs
}

func makeArrayArshaler(t reflect.Type) *arshaler {
	var fncs arshaler
	var (
		once    sync.Once
		valFncs *arshaler
	)
	init := func() {
		valFncs = lookupArshaler(t.Elem())
	}
	n := t.Len()
	fncs.marshal = func(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct) error {
		if err := rejectFormat(enc, t, mo); err != nil {
			return err
		}
		once.Do(init)
		if err := enc.WriteToken(yamltext.BeginSequence); err != nil {
			return err
		}
		marshal := valFncs.marshal
		if mo.Marshalers != nil {
			marshal, _ = mo.Marshalers.(*Marshalers).lookup(marshal, t.Elem())
		}
		for i := range n {
			v := addressableValue{va.Index(i)} // indexed array element is addressable if array is addressable
			if err := marshal(enc, v, mo); err != nil {
				return err
			}
		}
		return enc.WriteToken(yamltext.EndSequence)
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
				va.SetZero()
			}
			return nil
		case yamltext.KindBeginSequence:
			once.Do(init)
			unmarshal := valFncs.unmarshal
			if uo.Unmarshalers != nil {
				unmarshal, _ = uo.Unmarshalers.(*Unmarshalers).lookup(unmarshal, t.Elem())
			}
			var i int
			for dec.PeekKind() != yamltext.KindEndSequence {
				if i >= n {
					if _, err := dec.ReadToken(); err != nil {
						return err
					}
					return newUnmarshalErrorAfter(dec, t, 0, errArrayOverflow)
				}
				v := addressableValue{va.Index(i)}
				// An element is merged into, except that an empty node
				// leaves it unchanged.
				if dec.PeekKind() != yamltext.KindNull {
					v.SetZero()
				}
				if err := unmarshal(dec, v, uo); err != nil {
					return err
				}
				i++
			}
			if _, err := dec.ReadToken(); err != nil {
				return err
			}
			if i < n {
				for j := i; j < n; j++ {
					va.Index(j).SetZero()
				}
				return newUnmarshalErrorAfter(dec, t, yamltext.KindEndSequence, errArrayUnderflow)
			}
			return nil
		default:
			return newUnmarshalErrorAfter(dec, t, k, nil)
		}
	}
	return &fncs
}

func makePointerArshaler(t reflect.Type) *arshaler {
	var fncs arshaler
	var (
		once    sync.Once
		valFncs *arshaler
	)
	init := func() {
		valFncs = lookupArshaler(t.Elem())
	}
	// A cycle through pointers and interfaces only never deepens the
	// encoder. Every such cycle has a pointer to a pointer or to an
	// interface (an interface cannot hold an interface), so those pointers
	// count their own nesting, and other pointers do no extra work.
	indirect := t.Elem().Kind() == reflect.Pointer || t.Elem().Kind() == reflect.Interface
	fncs.marshal = func(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct) error {
		var n *int
		if indirect {
			n = export.EncoderIndirect(enc)
			*n++
			// Deferred, so that a panic in user code below does not leave
			// the count raised on a caller-owned Encoder.
			defer func() { *n-- }()
		}
		if enc.StackDepth() > startDetectingCyclesAfter || (indirect && *n > startDetectingCyclesAfter) {
			if err := visitPointer(enc, va.Value); err != nil {
				return newMarshalErrorBefore(enc, t, err)
			}
			defer leavePointer(enc, va.Value)
		}
		// A `format` tag option passes on to the value pointed to.
		if va.IsNil() {
			return enc.WriteToken(yamltext.Null)
		}
		once.Do(init)
		marshal := valFncs.marshal
		if mo.Marshalers != nil {
			marshal, _ = mo.Marshalers.(*Marshalers).lookup(marshal, t.Elem())
		}
		return marshal(enc, addressableValue{va.Elem()}, mo)
	}
	fncs.unmarshal = func(dec *yamltext.Decoder, va addressableValue, uo *yamlopts.Struct) error {
		// A `format` tag option passes on to the value pointed to.
		if dec.PeekKind() == yamltext.KindNull {
			tok, err := dec.ReadToken()
			if err != nil {
				return err
			}
			if !isEmptyNode(tok) {
				va.SetZero()
			}
			return nil
		}
		once.Do(init)
		unmarshal := valFncs.unmarshal
		if uo.Unmarshalers != nil {
			unmarshal, _ = uo.Unmarshalers.(*Unmarshalers).lookup(unmarshal, t.Elem())
		}
		if va.IsNil() {
			va.Set(reflect.New(t.Elem()))
		}
		return unmarshal(dec, addressableValue{va.Elem()}, uo)
	}
	return &fncs
}
