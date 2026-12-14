// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2020 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

package yaml

import (
	"reflect"
	"sync"

	"github.com/novabyte/midflight/internal/yaml/internal/yamlflags"
	"github.com/novabyte/midflight/internal/yaml/internal/yamlopts"
	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// structFieldsCache holds the fields of a struct type under one naming
// style, computed on first use.
type structFieldsCache struct {
	once   sync.Once
	fields structFields
	err    *SemanticError
}

// get returns the fields of the struct type t named with naming.
func (c *structFieldsCache) get(t reflect.Type, naming Naming) (*structFields, *SemanticError) {
	c.once.Do(func() { c.fields, c.err = makeStructFields(t, naming) })
	return &c.fields, c.err
}

func makeStructArshaler(t reflect.Type) *arshaler {
	var fncs arshaler
	var caches [numNamings]structFieldsCache // by KeyNaming
	fncs.marshal = func(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct) error {
		if err := rejectFormat(enc, t, mo); err != nil {
			return err
		}
		naming := keyNaming(mo)
		fields, errInit := caches[naming].get(t, naming)
		if errInit != nil {
			return newMarshalErrorBefore(enc, errInit.GoType, errInit.Err)
		}
		if err := enc.WriteToken(yamltext.BeginMapping); err != nil {
			return err
		}
		omitZeroAll := mo.Flags.Get(yamlflags.OmitZeroStructFields)
		// Field names are distinct, so the Encoder need not compare them,
		// unless keys of an inlined fallback field are written as well.
		uniqueNames := fields.inlinedFallback == nil
		// Keys of an inlined fallback field must not duplicate the known
		// fields that were written, including under case-insensitive rules.
		var known knownNames
		checkFallback := fields.inlinedFallback != nil && !mo.Flags.Get(yamlflags.AllowDuplicateKeys)
		if checkFallback {
			known = knownNames{fields: fields, caseInsensitive: mo.Flags.Get(yamlflags.MatchCaseInsensitiveKeys)}
		}
		for i := range fields.flattened {
			f := &fields.flattened[i]
			v := addressableValue{va.Field(f.index0)} // addressable if struct value is addressable
			if len(f.index) > 0 {
				v = v.fieldByIndex(f.index, false)
				if !v.IsValid() {
					continue // implies a nil inlined field
				}
			}

			// omitzero skips the field if the Go value is zero, which needs
			// no call to the marshaler.
			if (f.omitzero || omitZeroAll) &&
				((f.isZero == nil && v.IsZero()) || (f.isZero != nil && f.isZero(v))) {
				continue
			}

			marshal := f.fncs.marshal
			nonDefault := f.fncs.nonDefault
			if mo.Marshalers != nil {
				var ok bool
				marshal, ok = mo.Marshalers.(*Marshalers).lookup(marshal, f.typ)
				nonDefault = nonDefault || ok
			}

			flagsOriginal := setFieldFormat(mo, f.format)
			if f.flow {
				// Restored with the format by resetFieldFormat.
				mo.Flags.Set(yamlflags.FlowStyle | 1)
			}

			// omitempty skips the field if it would marshal as null, "", {}
			// or []. This is usually known up front; otherwise the entry is
			// written, then removed if the value turns out empty.
			checkEmpty := false
			if f.omitempty {
				known := false
				if !nonDefault && f.isEmpty != nil && f.format == "" {
					var empty bool
					if empty, known = f.isEmpty(v); known && empty {
						resetFieldFormat(mo, flagsOriginal)
						continue
					}
				}
				checkEmpty = !known
			}
			if checkEmpty {
				written, err := marshalUnlessEmpty(enc, t, f, uniqueNames, v, mo, marshal)
				resetFieldFormat(mo, flagsOriginal)
				if err != nil {
					return err
				}
				if written && checkFallback {
					known.written.insert(uint(f.id))
				}
				continue
			}

			if err := writeKey(enc, t, f.name, uniqueNames, f.plainKey); err != nil {
				resetFieldFormat(mo, flagsOriginal)
				return err
			}
			err := marshal(enc, v, mo)
			resetFieldFormat(mo, flagsOriginal)
			if err != nil {
				return err
			}
			if checkFallback {
				known.written.insert(uint(f.id))
			}
		}
		if fields.inlinedFallback != nil {
			var check *knownNames
			if checkFallback {
				check = &known
			}
			if err := marshalInlinedFallbackAll(enc, va, mo, fields.inlinedFallback, check); err != nil {
				return err
			}
		}
		return enc.WriteToken(yamltext.EndMapping)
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
		case yamltext.KindBeginMapping:
			naming := keyNaming(uo)
			fields, errInit := caches[naming].get(t, naming)
			if errInit != nil {
				return newUnmarshalErrorAfter(dec, errInit.GoType, k, errInit.Err)
			}
			var fb inlinedValueBuilder
			defer fb.release()

			var seenIdxs uintSet
			checkDup := !uo.Flags.Get(yamlflags.AllowDuplicateKeys)
			caseInsensitive := uo.Flags.Get(yamlflags.MatchCaseInsensitiveKeys)
			skipNull := uo.Flags.Get(yamlflags.SkipNullFields)
			// When trusted, the Decoder leaves duplicate keys to this loop.
			// For the Decoder, a key without a custom tag that names a field
			// exactly equals another key if and only if that key names the
			// same field the same way, which seenIdxs detects. Other keys
			// go to CheckKey, and checkedIdxs records the fields they name.
			trusted := trustKeys(dec, checkDup)
			var checkedIdxs uintSet
			for {
				tok, err := dec.ReadToken()
				if err != nil {
					return err
				}
				if tok.Kind() == yamltext.KindEndMapping {
					break
				}
				if tok.Kind() != yamltext.KindString {
					return newUnmarshalErrorAfter(dec, t, tok.Kind(), yamltext.ErrNonStringKey)
				}
				name, _ := export.TokenText(tok)
				f := fields.byActualName[name]
				exact := f != nil && impliedStringTag(tok.Tag())
				if trusted && !exact {
					if err := export.CheckKey(dec, tok); err != nil {
						return err
					}
				}
				if f == nil && fields.hasFolded {
					var numMatch int
					for _, f2 := range fields.lookupByFoldedName(name) {
						if f2.matchFoldedName(caseInsensitive) {
							if f == nil {
								f = f2 // use the first match in breadth-first order
							}
							numMatch++
						}
					}
					if numMatch > 1 {
						return newUnmarshalErrorAfter(dec, t, yamltext.KindString, errAmbiguousKey)
					}
				}
				if f == nil {
					if uo.Flags.Get(yamlflags.RejectUnknownKeys) {
						err := newUnmarshalErrorAfter(dec, t, yamltext.KindString, ErrUnknownKey)
						report, _ := uo.ReportUnknownKeys.(func(error))
						if report == nil {
							return err
						}
						report(err)
						if err := dec.SkipValue(); err != nil {
							return err
						}
						continue
					}
					if fields.inlinedFallback == nil {
						if err := dec.SkipValue(); err != nil {
							return err
						}
						continue
					}
					if err := unmarshalInlinedFallbackNext(dec, va, uo, fields.inlinedFallback, name, &fb); err != nil {
						return err
					}
					continue
				}
				if checkDup && !seenIdxs.insert(uint(f.id)) {
					if exact && trusted && !checkedIdxs.has(uint(f.id)) {
						return export.DuplicateKeyError(dec, tok)
					}
					return newUnmarshalErrorAfter(dec, t, yamltext.KindString, yamltext.ErrDuplicateKey)
				}
				if trusted && !exact {
					checkedIdxs.insert(uint(f.id))
				}
				if skipNull && dec.PeekKind() == yamltext.KindNull {
					// The field keeps its value. This comes before the
					// path to an embedded field allocates anything.
					if _, err := dec.ReadToken(); err != nil {
						return err
					}
					continue
				}

				unmarshal := f.fncs.unmarshal
				if uo.Unmarshalers != nil {
					unmarshal, _ = uo.Unmarshalers.(*Unmarshalers).lookup(unmarshal, f.typ)
				}
				v := addressableValue{va.Field(f.index0)}
				if len(f.index) > 0 {
					v = v.fieldByIndex(f.index, true)
					if !v.IsValid() {
						return newUnmarshalErrorAfter(dec, t, yamltext.KindString, errNilField)
					}
				}
				flagsOriginal := setFieldFormat(uo, f.format)
				err = unmarshal(dec, v, uo)
				resetFieldFormat(uo, flagsOriginal)
				if err != nil {
					return err
				}
			}
			return fb.finish(dec, va, fields.inlinedFallback)
		default:
			return newUnmarshalErrorAfter(dec, t, k, nil)
		}
	}
	return &fncs
}

// marshalUnlessEmpty writes the mapping entry for name and the value v,
// then removes it if the value was written as null, "", {} or []. It
// reports whether the entry was kept.
func marshalUnlessEmpty(enc *yamltext.Encoder, t reflect.Type, f *structField, unique bool, v addressableValue, mo *yamlopts.Struct, marshal marshaler) (bool, error) {
	cp, err := export.EncoderCheckpoint(enc)
	if err != nil {
		return false, err
	}
	if err := writeKey(enc, t, f.name, unique, f.plainKey); err != nil {
		return false, err
	}
	if err := marshal(enc, v, mo); err != nil {
		return false, err
	}
	if export.EncoderLastNodeEmpty(enc) {
		// Rollback fails only if a streaming encoder flushed the entry,
		// which needs a very long key. The entry is then kept.
		return !export.EncoderRollback(enc, &cp), nil
	}
	return true, nil
}

// knownNames records the known fields of a struct written to a mapping, to
// detect keys of the inlined fallback field that duplicate them.
type knownNames struct {
	fields          *structFields
	written         uintSet // IDs of the fields written, or matched by a fallback key
	caseInsensitive bool    // MatchCaseInsensitiveKeys is set
}

// insert reports whether the fallback key name matches no known field that
// was written or matched by an earlier fallback key. A key matches a field
// with the same name, or with the same folded name if the field matches
// case-insensitively under the current options.
func (kn *knownNames) insert(name string) bool {
	if f := kn.fields.byActualName[name]; f != nil {
		return kn.written.insert(uint(f.id))
	}
	if kn.fields.hasFolded {
		for _, f := range kn.fields.lookupByFoldedName(name) {
			if f.matchFoldedName(kn.caseInsensitive) {
				return kn.written.insert(uint(f.id))
			}
		}
	}
	return true
}

// newDuplicateFallbackKeyError returns an error for a key of an inlined
// fallback field that duplicates a known field of the struct type t.
func newDuplicateFallbackKeyError(enc *yamltext.Encoder, t reflect.Type, name string) error {
	return &SemanticError{action: "marshal", GoType: t, Err: yamltext.ErrDuplicateKey,
		ByteOffset:  enc.OutputOffset(),
		YAMLPointer: nextEncoderPointer(enc).AppendToken(name)}
}

// fieldByIndex follows the index path through inlined structs, allocating
// nil pointers on the way if mayAlloc is set. It returns an invalid value
// if a nil pointer cannot be followed.
func (va addressableValue) fieldByIndex(index []int, mayAlloc bool) addressableValue {
	for _, i := range index {
		va = va.indirect(mayAlloc)
		if !va.IsValid() {
			return va
		}
		va = addressableValue{va.Field(i)} // addressable if struct value is addressable
	}
	return va
}

// indirect dereferences a pointer, allocating it if nil and mayAlloc is
// set. It returns an invalid value if the pointer is nil and cannot be
// allocated.
func (va addressableValue) indirect(mayAlloc bool) addressableValue {
	if va.Kind() == reflect.Pointer {
		if va.IsNil() {
			if !mayAlloc || !va.CanSet() {
				return addressableValue{}
			}
			va.Set(reflect.New(va.Type().Elem()))
		}
		va = addressableValue{va.Elem()} // dereferenced pointer is always addressable
	}
	return va
}

// uintSet is a set of small unsigned integers, fastest for integers below
// 64.
type uintSet struct {
	lo uint64
	hi []uint64
}

// has reports whether i is in the set.
func (s *uintSet) has(i uint) bool {
	if i < 64 {
		return s.lo&(1<<i) != 0
	}
	i -= 64
	hi, lo := int(i/64), i%64
	return hi < len(s.hi) && s.hi[hi]&(1<<lo) != 0
}

// insert adds i to the set and reports whether it was absent.
func (s *uintSet) insert(i uint) bool {
	if i < 64 {
		had := s.lo&(1<<i) != 0
		s.lo |= 1 << i
		return !had
	}
	i -= 64
	hi, lo := int(i/64), i%64
	if hi >= len(s.hi) {
		s.hi = append(s.hi, make([]uint64, hi+1-len(s.hi))...)
	}
	had := s.hi[hi]&(1<<lo) != 0
	s.hi[hi] |= 1 << lo
	return !had
}
