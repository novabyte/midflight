// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2020 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

package yaml

import (
	"bytes"
	"errors"
	"reflect"
	"slices"
	"unsafe"

	"github.com/novabyte/midflight/internal/yaml/internal/yamlflags"
	"github.com/novabyte/midflight/internal/yaml/internal/yamlopts"
	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// An inlined fallback field (marked with `inline` or `unknown`) is a Go map
// with a string key or a yamltext.Value holding a YAML mapping. It holds the
// mapping entries that match no known struct field.

var errInlinedNotMapping = errors.New("inlined yamltext.Value must be a YAML mapping")

// checkInlinedValue reports whether v, the value of an inlined fallback
// field, is empty, null or a mapping.
func checkInlinedValue(v yamltext.Value) error {
	if len(v) == 0 {
		return nil
	}
	dec := export.GetBufferedDecoder(v)
	defer export.PutBufferedDecoder(dec)
	switch k := dec.PeekKind(); k {
	case yamltext.KindNull, yamltext.KindBeginMapping:
		return nil
	case yamltext.KindInvalid:
		_, err := dec.ReadToken()
		return err
	}
	return errInlinedNotMapping
}

// marshalInlinedFallbackAll writes the entries of the inlined fallback
// field f of the struct va into the current mapping. If known is not nil,
// a key that duplicates a known field is an error.
func marshalInlinedFallbackAll(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct, f *structField, known *knownNames) error {
	v := addressableValue{va.Field(f.index0)} // addressable if struct value is addressable
	if len(f.index) > 0 {
		v = v.fieldByIndex(f.index, false)
		if !v.IsValid() {
			return nil // implies a nil inlined field
		}
	}
	v = v.indirect(false)
	if !v.IsValid() {
		return nil
	}

	if v.Type() == valueType {
		b, _ := reflect.TypeAssert[*yamltext.Value](v.Addr())
		if len(*b) == 0 {
			return nil
		}
		dec := export.GetBufferedDecoder(*b)
		defer export.PutBufferedDecoder(dec)
		tok, err := dec.ReadToken()
		if err != nil {
			return newMarshalErrorBefore(enc, valueType, err)
		}
		switch tok.Kind() {
		case yamltext.KindNull:
			return nil
		case yamltext.KindBeginMapping:
		default:
			return newMarshalErrorBefore(enc, valueType, errInlinedNotMapping)
		}
		for dec.PeekKind() != yamltext.KindEndMapping {
			if known != nil && dec.PeekKind() == yamltext.KindString {
				tok, err := dec.ReadToken()
				if err != nil {
					return newMarshalErrorBefore(enc, valueType, err)
				}
				if name, _ := export.TokenText(tok); !known.insert(name) {
					return newDuplicateFallbackKeyError(enc, va.Type(), name)
				}
				if err := writeToken(enc, valueType, tok); err != nil {
					return err
				}
				if err := copyNode(enc, dec); err != nil {
					if isSyntacticError(err) {
						err = newMarshalErrorBefore(enc, valueType, err)
					}
					return err
				}
				continue
			}
			for range 2 { // key and value
				if err := copyNode(enc, dec); err != nil {
					if isSyntacticError(err) {
						err = newMarshalErrorBefore(enc, valueType, err)
					}
					return err
				}
			}
		}
		if _, err := dec.ReadToken(); err != nil {
			return newMarshalErrorBefore(enc, valueType, err)
		}
		return nil
	}

	// Otherwise, the field is a map with a string key.
	if v.Len() == 0 {
		return nil
	}
	return marshalInlinedMap(enc, va.Type(), mo, f, v, known)
}

// marshalInlinedMap writes the entries of v, the non-empty map with string
// keys of the inlined fallback field f of a struct of type st (see
// marshalInlinedFallbackAll).
func marshalInlinedMap(enc *yamltext.Encoder, st reflect.Type, mo *yamlopts.Struct, f *structField, v addressableValue, known *knownNames) error {
	n := v.Len()
	mt := v.Type()
	marshalVal := f.fncs.marshal
	if mo.Marshalers != nil {
		marshalVal, _ = mo.Marshalers.(*Marshalers).lookup(marshalVal, mt.Elem())
	}
	keyTemps, valTemps := lookupTypePool(mt.Key()), lookupTypePool(mt.Elem())
	mkp, mvp := keyTemps.getTemp(), valTemps.getTemp()
	var names *[]string // the keys, if sorted
	done := false
	defer func() {
		if names != nil {
			stringsPool.put(names)
		}
		if done { // see typePool.putTemp
			keyTemps.putTemp(mkp)
			valTemps.putTemp(mvp)
		}
	}()
	mk, mv := *mkp, *mvp
	var err error
	if !mo.Flags.Get(yamlflags.Deterministic) || n <= 1 {
		for iter := v.MapRange(); iter.Next(); {
			mk.SetIterKey(iter)
			if known != nil && !known.insert(mk.String()) {
				err = newDuplicateFallbackKeyError(enc, st, mk.String())
				break
			}
			if err = writeKey(enc, mt, mk.String(), false, false); err != nil {
				break
			}
			mv.SetIterValue(iter)
			if err = marshalVal(enc, mv, mo); err != nil {
				break
			}
		}
	} else {
		names = stringsPool.get(n)
		for i, iter := 0, v.MapRange(); i < n && iter.Next(); i++ {
			mk.SetIterKey(iter)
			(*names)[i] = mk.String()
		}
		slices.Sort(*names)
		for _, name := range *names {
			if known != nil && !known.insert(name) {
				err = newDuplicateFallbackKeyError(enc, st, name)
				break
			}
			if err = writeKey(enc, mt, name, false, false); err != nil {
				break
			}
			mk.SetString(name)
			mv.Set(v.MapIndex(mk.Value))
			if err = marshalVal(enc, mv, mo); err != nil {
				break
			}
		}
	}
	done = true
	return err
}

// copyNode copies the next node from dec to enc token by token. Collection
// styles are cleared so that the style of enc applies, as with
// [yamltext.Encoder.WriteValue].
func copyNode(enc *yamltext.Encoder, dec *yamltext.Decoder) error {
	depth := dec.StackDepth()
	for {
		tok, err := dec.ReadToken()
		if err != nil {
			return err
		}
		if k := tok.Kind(); k == yamltext.KindBeginMapping || k == yamltext.KindBeginSequence {
			tok = tok.WithStyle(yamltext.StyleAny)
		}
		if err := enc.WriteToken(tok); err != nil {
			return err
		}
		if dec.StackDepth() == depth {
			return nil
		}
	}
}

// inlinedValueBuilder holds the state of the inlined fallback field while a
// mapping is unmarshaled into a struct. For a yamltext.Value field, it
// collects the unknown entries. For a map field, it detects keys that are
// distinct in YAML but equal as Go strings (e.g. "a" and "!foo a").
type inlinedValueBuilder struct {
	vals *inlinedValues // nil until the first entry for a yamltext.Value field

	started  bool                // whether a map entry has been stored
	mergeDup bool                // the map was not empty to begin with
	seen     map[string]struct{} // keys stored by this mapping if mergeDup
}

// inlinedValues holds the unknown entries for a yamltext.Value field in
// input order, with their values stored back to back in buf.
type inlinedValues struct {
	entries []inlinedEntry
	buf     []byte
	index   map[string]int // index of each entry by name, once there are many
}

// putInlinedValues resets v and returns it to its pool.
func putInlinedValues(v *inlinedValues) {
	if retainSlice(cap(v.entries), unsafe.Sizeof(inlinedEntry{})) && retainSlice(cap(v.buf), 1) {
		clear(v.entries) // avoid pinning a reference to each name
		v.entries = v.entries[:0]
		v.buf = v.buf[:0]
		v.index = nil
	} else {
		*v = inlinedValues{}
	}
	inlinedValuesPool.put(v)
}

// inlinedEntry is an unknown mapping entry for a yamltext.Value field.
type inlinedEntry struct {
	name     string
	start    int  // start of the value in buf
	end      int  // end of the value in buf
	replaced bool // whether the entry replaced the value of an existing entry
	absent   bool // whether the value is an empty node, which keeps an existing value
}

// minIndexedEntries is the number of entries from which lookups by name
// use a map instead of a linear search.
const minIndexedEntries = 16

// lookup returns the index of the entry with the given name, or -1.
func (b *inlinedValueBuilder) lookup(name string) int {
	v := b.vals
	if v == nil {
		return -1
	}
	if v.index != nil {
		if i, ok := v.index[name]; ok {
			return i
		}
		return -1
	}
	for i := range v.entries {
		if v.entries[i].name == name {
			return i
		}
	}
	return -1
}

// add records the value of an unknown entry, which is absent if it was an
// empty node. name must not be borrowed memory. A later entry with the same
// name replaces the earlier one in place, unless it is absent.
func (b *inlinedValueBuilder) add(name string, val yamltext.Value, absent bool) {
	if b.vals == nil {
		b.vals = inlinedValuesPool.get()
	}
	v := b.vals
	i := b.lookup(name)
	if i >= 0 && absent {
		return
	}
	start := len(v.buf)
	v.buf = append(v.buf, val...)
	if i >= 0 {
		v.entries[i].start, v.entries[i].end, v.entries[i].absent = start, len(v.buf), false
		return
	}
	v.entries = append(v.entries, inlinedEntry{name: name, start: start, end: len(v.buf), absent: absent})
	switch n := len(v.entries); {
	case n == minIndexedEntries:
		v.index = make(map[string]int, 2*n)
		for i, e := range v.entries {
			v.index[e.name] = i
		}
	case n > minIndexedEntries:
		v.index[name] = n - 1
	}
}

// finish stores the collected mapping into the inlined field of va. The
// entries of an existing value keep their order. An unknown entry whose
// name matches one of them replaces its value in place, and the other
// unknown entries follow in input order, so later keys win as in a map.
func (b *inlinedValueBuilder) finish(dec *yamltext.Decoder, va addressableValue, f *structField) error {
	if b.vals == nil {
		return nil
	}
	v := addressableValue{va.Field(f.index0)}
	if len(f.index) > 0 {
		v = v.fieldByIndex(f.index, true)
	}
	v = v.indirect(true)
	p, _ := reflect.TypeAssert[*yamltext.Value](v.Addr())
	enc := export.GetBufferedEncoder(yamltext.FlowStyle(true))
	defer export.PutBufferedEncoder(enc)
	if err := b.merge(enc, *p); err != nil {
		if isSyntacticError(err) || err == errInlinedNotMapping {
			err = newUnmarshalErrorAfter(dec, valueType, 0, err)
		}
		return err
	}
	out := bytes.TrimRight(export.EncoderBytes(enc), "\n")
	*p = yamltext.Value(bytes.Clone(out))
	return nil
}

// merge writes the entries of existing, updated with the unknown entries,
// as a single mapping into enc.
func (b *inlinedValueBuilder) merge(enc *yamltext.Encoder, existing yamltext.Value) error {
	if err := enc.WriteToken(yamltext.BeginMapping); err != nil {
		return err
	}
	if len(existing) > 0 {
		dec := export.GetBufferedDecoder(existing)
		defer export.PutBufferedDecoder(dec)
		tok, err := dec.ReadToken()
		if err != nil {
			return err
		}
		switch tok.Kind() {
		case yamltext.KindNull:
		case yamltext.KindBeginMapping:
			for dec.PeekKind() != yamltext.KindEndMapping {
				if dec.PeekKind() != yamltext.KindString {
					if err := copyNode(enc, dec); err != nil {
						return err
					}
				} else {
					tok, err := dec.ReadToken()
					if err != nil {
						return err
					}
					name, _ := export.TokenText(tok)
					if i := b.lookup(name); i >= 0 && !b.vals.entries[i].replaced {
						e := &b.vals.entries[i]
						e.replaced = true
						if err := enc.WriteToken(tok); err != nil {
							return err
						}
						if e.absent {
							// An empty node keeps the existing value.
							if err := copyNode(enc, dec); err != nil {
								return err
							}
							continue
						}
						if err := enc.WriteValue(b.vals.buf[e.start:e.end]); err != nil {
							return err
						}
						if err := dec.SkipValue(); err != nil {
							return err
						}
						continue
					}
					if err := enc.WriteToken(tok); err != nil {
						return err
					}
				}
				if err := copyNode(enc, dec); err != nil {
					return err
				}
			}
			if _, err := dec.ReadToken(); err != nil {
				return err
			}
		default:
			return errInlinedNotMapping
		}
	}
	for _, e := range b.vals.entries {
		if e.replaced {
			continue
		}
		if err := enc.WriteToken(yamltext.String(e.name)); err != nil {
			return err
		}
		if err := enc.WriteValue(b.vals.buf[e.start:e.end]); err != nil {
			return err
		}
	}
	return enc.WriteToken(yamltext.EndMapping)
}

func (b *inlinedValueBuilder) release() {
	if b.vals != nil {
		putInlinedValues(b.vals)
		b.vals = nil
	}
}

// unmarshalInlinedFallbackNext unmarshals the value of an unknown mapping
// entry with the given key into the inlined fallback field f of va. The key
// may be borrowed token text, valid until the next call to the decoder.
func unmarshalInlinedFallbackNext(dec *yamltext.Decoder, va addressableValue, uo *yamlopts.Struct, f *structField, name string, fb *inlinedValueBuilder) error {
	v := addressableValue{va.Field(f.index0)}
	if len(f.index) > 0 {
		v = v.fieldByIndex(f.index, true)
		if !v.IsValid() {
			return newUnmarshalErrorAfter(dec, va.Type(), yamltext.KindString, errNilField)
		}
	}
	v = v.indirect(true)

	if v.Type() == valueType {
		if fb.lookup(name) >= 0 && !uo.Flags.Get(yamlflags.AllowDuplicateKeys) {
			return newUnmarshalErrorAfter(dec, va.Type(), yamltext.KindString, yamltext.ErrDuplicateKey)
		}
		if fb.vals == nil {
			// Report an invalid existing value at the first unknown key.
			p, _ := reflect.TypeAssert[*yamltext.Value](v.Addr())
			if err := checkInlinedValue(*p); err != nil {
				return newUnmarshalErrorAfter(dec, valueType, yamltext.KindString, err)
			}
		}
		name = decoderStringCache(dec).make(name) // outlives the next decoder call
		absent := peekEmptyNode(dec)
		val, err := dec.ReadValue()
		if err != nil {
			return err
		}
		fb.add(name, val, absent)
		return nil
	}

	// Otherwise, the field is a map with a string key.
	mt := v.Type()
	if v.IsNil() {
		v.Set(reflect.MakeMap(mt))
	}
	unmarshal := f.fncs.unmarshal
	if uo.Unmarshalers != nil {
		unmarshal, _ = uo.Unmarshalers.(*Unmarshalers).lookup(unmarshal, mt.Elem())
	}
	name = decoderStringCache(dec).make(name)
	if !fb.started {
		fb.started = true
		fb.mergeDup = v.Len() > 0
	}
	checkDup := !uo.Flags.Get(yamlflags.AllowDuplicateKeys)
	keyTemps, valTemps := lookupTypePool(mt.Key()), lookupTypePool(mt.Elem())
	mkp, mvp := keyTemps.getTemp(), valTemps.getTemp()
	done := false
	defer func() {
		if done { // see typePool.putTemp
			keyTemps.putTemp(mkp)
			valTemps.putTemp(mvp)
		}
	}()
	mk, mv := *mkp, *mvp
	mk.SetString(name)
	if v2 := v.MapIndex(mk.Value); v2.IsValid() {
		if checkDup {
			dup := !fb.mergeDup
			if fb.mergeDup {
				_, dup = fb.seen[name]
			}
			if dup {
				done = true
				return newUnmarshalErrorAfter(dec, va.Type(), yamltext.KindString, yamltext.ErrDuplicateKey)
			}
		}
		mv.Set(v2)
	}
	err := unmarshal(dec, mv, uo)
	done = true
	v.SetMapIndex(mk.Value, mv.Value)
	if fb.mergeDup && checkDup {
		if fb.seen == nil {
			fb.seen = make(map[string]struct{})
		}
		fb.seen[name] = struct{}{}
	}
	return err
}
