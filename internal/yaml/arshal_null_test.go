// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yaml

import (
	"errors"
	"reflect"
	"testing"

	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// TestDeleteNullMapEntries checks that with DeleteNullMapEntries an
// explicit null deletes a Go map entry at any depth and for any value type,
// while a null for a whole value or a struct field sets the zero value and
// an empty node adds or changes nothing. Without the option, both store
// the zero value.
func TestDeleteNullMapEntries(t *testing.T) {
	t.Parallel()
	type withMap struct {
		Name   string
		Port   *int
		Labels map[string]string
	}
	one := 1
	tests := []struct {
		name      string
		in        string
		into      func() any // a pointer to the value to unmarshal onto
		want      any        // with DeleteNullMapEntries
		wantPlain any        // without it
	}{{
		name:      "Strings",
		in:        "{a: null, b: ~, c: !!null '', d: x, e:}",
		into:      func() any { return &map[string]string{"a": "1", "b": "2", "c": "3", "e": "5", "f": "6"} },
		want:      map[string]string{"d": "x", "e": "5", "f": "6"},
		wantPlain: map[string]string{"a": "", "b": "", "c": "", "d": "x", "e": "5", "f": "6"},
	}, {
		name:      "Missing",
		in:        "{a: null, b: 2, c:}",
		into:      func() any { return new(map[string]int) },
		want:      map[string]int{"b": 2},
		wantPlain: map[string]int{"a": 0, "b": 2, "c": 0},
	}, {
		name:      "Nested",
		in:        "x: {a: null}\ny: null\n",
		into:      func() any { return &map[string]map[string]int{"x": {"a": 1, "b": 2}, "y": {"c": 3}, "z": {"d": 4}} },
		want:      map[string]map[string]int{"x": {"b": 2}, "z": {"d": 4}},
		wantPlain: map[string]map[string]int{"x": {"a": 0, "b": 2}, "y": nil, "z": {"d": 4}},
	}, {
		name:      "Pointers",
		in:        "{a: null, b: 2}",
		into:      func() any { return &map[string]*int{"a": &one} },
		want:      map[string]*int{"b": new(2)},
		wantPlain: map[string]*int{"a": nil, "b": new(2)},
	}, {
		name:      "Floats",
		in:        "{1: null, 2.5: 3}",
		into:      func() any { return &map[float64]int{1: 1, 2: 2} },
		want:      map[float64]int{2: 2, 2.5: 3},
		wantPlain: map[float64]int{1: 0, 2: 2, 2.5: 3},
	}, {
		name:      "Whole",
		in:        "null",
		into:      func() any { return &map[string]int{"a": 1} },
		want:      map[string]int(nil),
		wantPlain: map[string]int(nil),
	}, {
		name:      "StructFields",
		in:        "{Name: null, Port: null, Labels: {a: null}}",
		into:      func() any { return &withMap{Name: "n", Port: &one, Labels: map[string]string{"a": "1", "b": "2"}} },
		want:      withMap{Labels: map[string]string{"b": "2"}},
		wantPlain: withMap{Labels: map[string]string{"a": "", "b": "2"}},
	}, {
		name:      "StructFieldMapNull",
		in:        "{Labels: null}",
		into:      func() any { return &withMap{Labels: map[string]string{"a": "1"}} },
		want:      withMap{},
		wantPlain: withMap{},
	}, {
		name:      "Sequence",
		in:        "[{a: null, b: 1}]",
		into:      func() any { return &[]map[string]int{{"a": 1, "c": 3}} },
		want:      []map[string]int{{"b": 1}},
		wantPlain: []map[string]int{{"a": 0, "b": 1}},
	}, {
		name:      "AnyNew",
		in:        "{a: null, b: {c: null, d: 1}, e: [{f: null}], g:}",
		into:      func() any { return new(any) },
		want:      map[string]any{"b": map[string]any{"d": int64(1)}, "e": []any{map[string]any{}}},
		wantPlain: map[string]any{"a": nil, "b": map[string]any{"c": nil, "d": int64(1)}, "e": []any{map[string]any{"f": nil}}, "g": nil},
	}, {
		name: "AnyMerged",
		in:   "{a: null, b: {c: null}}",
		into: func() any {
			var v any = map[string]any{"a": int64(1), "b": map[string]any{"c": int64(2), "d": int64(3)}, "e": int64(4)}
			return &v
		},
		want:      map[string]any{"b": map[string]any{"d": int64(3)}, "e": int64(4)},
		wantPlain: map[string]any{"a": nil, "b": map[string]any{"c": nil, "d": int64(3)}, "e": int64(4)},
	}, {
		name:      "MapOfAny",
		in:        "{a: null, b: 2, c:, d:}",
		into:      func() any { return &map[string]any{"a": int64(1), "c": int64(3)} },
		want:      map[string]any{"b": int64(2), "c": int64(3)},
		wantPlain: map[string]any{"a": nil, "b": int64(2), "c": int64(3), "d": nil},
	}, {
		name:      "UnknownField",
		in:        "{Name: x, z: null}",
		into:      func() any { return new(emptyInlined) },
		want:      emptyInlined{Name: "x", Extra: map[string]int{"z": 0}},
		wantPlain: emptyInlined{Name: "x", Extra: map[string]int{"z": 0}},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			for _, deleteNull := range []bool{true, false} {
				ptr := tt.into()
				want := tt.want
				var opts []Options
				if deleteNull {
					opts = append(opts, DeleteNullMapEntries(true))
				} else {
					want = tt.wantPlain
				}
				if err := Unmarshal([]byte(tt.in), ptr, opts...); err != nil {
					t.Fatalf("DeleteNullMapEntries(%v): Unmarshal(%q): %v", deleteNull, tt.in, err)
				}
				if got := reflect.ValueOf(ptr).Elem().Interface(); !reflect.DeepEqual(got, want) {
					t.Errorf("DeleteNullMapEntries(%v): Unmarshal(%q) = %#v, want %#v", deleteNull, tt.in, got, want)
				}
			}
		})
	}
}

// TestDeleteNullMapEntriesDuplicates checks that a key whose null deleted
// its entry still counts for the duplicate key check, and that the last of
// repeated keys wins with AllowDuplicateKeys.
func TestDeleteNullMapEntriesDuplicates(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		in   string
		into func() any
	}{
		{"{a: null, a: 1}", func() any { return new(map[string]int) }},
		{"{a: null, !!str a: 1}", func() any { return new(map[string]int) }},
		{"{a: null, !!str a: 1}", func() any { return &map[string]int{"a": 2} }},
		{"{1: null, 1.0: 2}", func() any { return new(map[float64]int) }},
		{"{1: null, 1.0: 2}", func() any { return &map[float64]int{1: 3} }},
		{"{a: null, a: 1}", func() any { return new(any) }},
		{"{a: null, !!str a: 1}", func() any { return new(any) }},
		{"{a: null, !!str a: 1}", func() any { return new(map[string]any) }},
		{"{a:, !!str a: 1}", func() any { return new(map[string]int) }},
		{"{a:, a: 1}", func() any { return new(any) }},
	} {
		err := Unmarshal([]byte(tt.in), tt.into(), DeleteNullMapEntries(true))
		if !errors.Is(err, yamltext.ErrDuplicateKey) {
			t.Errorf("Unmarshal(%q) into %T: %v, want a duplicate key", tt.in, tt.into(), err)
		}
	}
	for _, tt := range []struct {
		in   string
		into func() any
		want any
	}{
		{"{a: 1, a: null}", func() any { return &map[string]int{"b": 2} }, map[string]int{"b": 2}},
		{"{a: null, a: 1}", func() any { return &map[string]int{"a": 3} }, map[string]int{"a": 1}},
		{"{a: 1, a: null}", func() any { return new(any) }, map[string]any{}},
		{"{a: null, a: 1}", func() any { return new(any) }, map[string]any{"a": int64(1)}},
	} {
		ptr := tt.into()
		if err := Unmarshal([]byte(tt.in), ptr, DeleteNullMapEntries(true), yamltext.AllowDuplicateKeys(true)); err != nil {
			t.Errorf("Unmarshal(%q) with AllowDuplicateKeys: %v", tt.in, err)
			continue
		}
		if got := reflect.ValueOf(ptr).Elem().Interface(); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("Unmarshal(%q) with AllowDuplicateKeys = %#v, want %#v", tt.in, got, tt.want)
		}
	}
	if v, ok := GetOption(DefaultOptions(), DeleteNullMapEntries); v || !ok {
		t.Errorf("default DeleteNullMapEntries = %v, %v; want false, true", v, ok)
	}
}
