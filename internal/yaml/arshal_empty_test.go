// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yaml

import (
	"strings"
	"testing"
	"time"

	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

type (
	emptyNested struct{ A, B int }

	emptyDefaults struct {
		Name    string
		Port    int
		Ratio   float64
		Debug   bool
		Count   uint
		Timeout time.Duration
		When    time.Time
		Tags    []string
		Fixed   [2]int
		Labels  map[string]string
		Ptr     *int
		NilPtr  *int
		Nested  emptyNested
		NestedP *emptyNested
		Any     any
		NilAny  any
		Text    textString
		Raw     []byte
		Iface   fmtStringer
	}

	emptyInlined struct {
		Name  string
		Extra map[string]int `yaml:",unknown"`
	}

	emptyInlinedValue struct {
		Name  string
		Extra yamltext.Value `yaml:",unknown"`
	}

	emptyValueField struct{ V yamltext.Value }
)

// newEmptyDefaults returns a value with every field set to a non-zero
// default, except NilPtr and NilAny.
func newEmptyDefaults() *emptyDefaults {
	return &emptyDefaults{
		Name:    "name",
		Port:    8080,
		Ratio:   0.5,
		Debug:   true,
		Count:   3,
		Timeout: 5 * time.Second,
		When:    time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC),
		Tags:    []string{"a"},
		Fixed:   [2]int{1, 2},
		Labels:  map[string]string{"a": "x"},
		Ptr:     addr(7),
		Nested:  emptyNested{A: 1, B: 2},
		NestedP: &emptyNested{A: 3, B: 4},
		Any:     "keep",
		Text:    textString{"t"},
		Raw:     []byte("raw"),
		Iface:   &textString{"i"},
	}
}

// allKeys returns a block mapping with every field of emptyDefaults set
// to value.
func allKeys(value string) string {
	var sb strings.Builder
	for _, name := range []string{"Name", "Port", "Ratio", "Debug", "Count", "Timeout", "When", "Tags", "Fixed", "Labels",
		"Ptr", "NilPtr", "Nested", "NestedP", "Any", "NilAny", "Text", "Raw", "Iface"} {
		sb.WriteString(name + ":" + value + "\n")
	}
	return sb.String()
}

// TestUnmarshalEmptyValues checks that an empty node leaves every kind of
// destination unchanged, while an explicit null sets it to its zero value,
// including in maps, slices, arrays and documents without content.
func TestUnmarshalEmptyValues(t *testing.T) {
	defaults := newEmptyDefaults()
	modify := func(f func(v *emptyDefaults)) emptyDefaults {
		v := newEmptyDefaults()
		f(v)
		return *v
	}
	tests := []struct {
		name  string
		opts  []Options
		in    string
		inVal any
		want  any
	}{
		// Every kind of destination is left unchanged by an empty node,
		// and set to its zero value by an explicit null.
		{name: "Fields/Empty", in: allKeys(""), inVal: newEmptyDefaults(), want: *defaults},
		{name: "Fields/EmptyWithComment", in: allKeys(" # nothing"), inVal: newEmptyDefaults(), want: *defaults},
		{name: "Fields/EmptyFlow", in: "{Name:, Port: , Tags:, Labels:, Ptr:, Any:}", inVal: newEmptyDefaults(), want: *defaults},
		{name: "Fields/Null", in: allKeys(" null"), inVal: newEmptyDefaults(), want: emptyDefaults{}},
		{name: "Fields/Tilde", in: allKeys(" ~"), inVal: newEmptyDefaults(), want: emptyDefaults{}},
		{name: "Fields/NullTitle", in: allKeys(" Null"), inVal: newEmptyDefaults(), want: emptyDefaults{}},
		{name: "Fields/NullUpper", in: allKeys(" NULL"), inVal: newEmptyDefaults(), want: emptyDefaults{}},
		{name: "Fields/TaggedEmpty", in: allKeys(" !!null ''"), inVal: newEmptyDefaults(), want: emptyDefaults{}},
		{name: "Fields/TaggedEmptyNode", in: allKeys(" !!null"), inVal: newEmptyDefaults(), want: emptyDefaults{}},
		{name: "Fields/AnchoredEmpty", in: "Name: &e\nPort: *e\n", inVal: newEmptyDefaults(), want: *defaults},

		// Nested values.
		{name: "Nested/Empty", in: "Nested:\nNestedP:\n", inVal: newEmptyDefaults(), want: *defaults},
		{name: "Nested/EmptyFields", in: "Nested: {A:}\nNestedP: {B:}\n", inVal: newEmptyDefaults(), want: *defaults},
		{name: "Nested/Merge", in: "Nested: {A: 5, B:}\n", inVal: newEmptyDefaults(),
			want: modify(func(v *emptyDefaults) { v.Nested.A = 5 })},
		{name: "Nested/NullField", in: "Nested: {A: null}\n", inVal: newEmptyDefaults(),
			want: modify(func(v *emptyDefaults) { v.Nested.A = 0 })},

		// Pointers.
		{name: "Pointer/NilStaysNil", in: "", inVal: new(*int), want: (*int)(nil)},
		{name: "Pointer/EmptyNil", in: "---\n", inVal: new(*int), want: (*int)(nil)},
		{name: "Pointer/EmptyKeeps", in: "---\n", inVal: addr(addr(5)), want: addr(5)},
		{name: "Pointer/NullClears", in: "--- null\n", inVal: addr(addr(5)), want: (*int)(nil)},

		// Maps keep the existing value of a key, or else store the zero value.
		{name: "Map/KeepExisting", in: "a:\nb:\n", inVal: &map[string]string{"a": "x"}, want: map[string]string{"a": "x", "b": ""}},
		{name: "Map/NullExisting", in: "a: null\n", inVal: &map[string]string{"a": "x"}, want: map[string]string{"a": ""}},
		{name: "Map/IntValues", in: "a:\nb: 2\n", inVal: &map[string]int{"a": 1}, want: map[string]int{"a": 1, "b": 2}},
		{name: "Map/PointerValues", in: "a:\nb:\n", inVal: &map[string]*int{"a": addr(1)}, want: map[string]*int{"a": addr(1), "b": nil}},
		{name: "Map/Nil", in: "---\n", inVal: new(map[string]int), want: map[string]int(nil)},
		{name: "Map/EmptyKeeps", in: "---\n", inVal: &map[string]int{"a": 1}, want: map[string]int{"a": 1}},
		{name: "Map/StructValues", in: "a:\nb: {A: 1}\n", inVal: &map[string]emptyNested{"a": {A: 1, B: 2}, "b": {B: 3}},
			want: map[string]emptyNested{"a": {A: 1, B: 2}, "b": {A: 1, B: 3}}},
		{name: "Map/DuplicateKeepsFirst", opts: []Options{yamltext.AllowDuplicateKeys(true)}, in: "a: 1\na:\n", inVal: new(map[string]int), want: map[string]int{"a": 1}},
		{name: "Map/DuplicateNullClears", opts: []Options{yamltext.AllowDuplicateKeys(true)}, in: "a: 1\na: ~\n", inVal: new(map[string]int), want: map[string]int{"a": 0}},
		{name: "Map/UnknownField", in: "Name:\nx:\ny: 2\n", inVal: &emptyInlined{Name: "n", Extra: map[string]int{"x": 1}},
			want: emptyInlined{Name: "n", Extra: map[string]int{"x": 1, "y": 2}}},
		{name: "Map/UnknownFieldNew", in: "x:\n", inVal: new(emptyInlined), want: emptyInlined{Extra: map[string]int{"x": 0}}},

		// Slices append the zero value; arrays leave the element unchanged.
		{name: "Slice/Entries", in: "- x\n-\n- y\n", inVal: &[]string{"old", "stale", "values"}, want: []string{"x", "", "y"}},
		{name: "Slice/Pointers", in: "-\n- 1\n", inVal: new([]*int), want: []*int{nil, addr(1)}},
		{name: "Slice/Structs", in: "-\n- {A: 1}\n", inVal: &[]emptyNested{{A: 9, B: 9}}, want: []emptyNested{{}, {A: 1}}},
		{name: "Slice/EmptyKeeps", in: "---\n", inVal: &[]int{1}, want: []int{1}},
		{name: "Slice/NullClears", in: "--- ~\n", inVal: &[]int{1}, want: []int(nil)},
		{name: "Array/Entries", in: "-\n- 5\n", inVal: &[2]int{1, 2}, want: [2]int{1, 5}},
		{name: "Array/NullEntry", in: "- null\n-\n", inVal: &[2]int{1, 2}, want: [2]int{0, 2}},
		{name: "Array/StructEntry", in: "- {A: 5}\n-\n", inVal: &[2]emptyNested{{A: 1, B: 1}, {A: 2, B: 2}}, want: [2]emptyNested{{A: 5}, {A: 2, B: 2}}},
		{name: "Array/EmptyKeeps", in: "---\n", inVal: &[2]int{1, 2}, want: [2]int{1, 2}},

		// Values capture explicit nulls, while empty nodes are absent.
		{name: "Value/Empty", in: "---\n", inVal: addr(yamltext.Value("x")), want: yamltext.Value("x")},
		{name: "Value/Null", in: "--- ~\n", inVal: addr(yamltext.Value("x")), want: yamltext.Value("~")},
		{name: "Value/EmptyField", in: "V:\n", inVal: &emptyValueField{V: yamltext.Value("[1]")}, want: emptyValueField{V: yamltext.Value("[1]")}},
		{name: "Value/EmptyFieldNil", in: "V:\n", inVal: new(emptyValueField), want: emptyValueField{}},
		{name: "Value/UnknownField", in: "a:\nc:\nb: 3\nName:\n", inVal: &emptyInlinedValue{Name: "n", Extra: yamltext.Value("{a: 1, b: 2}")},
			want: emptyInlinedValue{Name: "n", Extra: yamltext.Value("{a: 1, b: 3, c: null}")}},
		{name: "Value/UnknownFieldNew", in: "a:\n", inVal: new(emptyInlinedValue), want: emptyInlinedValue{Extra: yamltext.Value("{a: null}")}},
		{name: "Value/UnknownFieldDuplicate", opts: []Options{yamltext.AllowDuplicateKeys(true)}, in: "a: 1\na:\nb:\nb: 2\n", inVal: new(emptyInlinedValue),
			want: emptyInlinedValue{Extra: yamltext.Value("{a: 1, b: 2}")}},

		// Interfaces.
		{name: "Any/NilStaysNil", in: "---\n", inVal: new(any), want: nil},
		{name: "Any/Keeps", in: "---\n", inVal: addr(any(1)), want: any(1)},
		{name: "Any/NullClears", in: "--- null\n", inVal: addr(any(1)), want: nil},
		{name: "Any/NewMap", in: "a:\nb: 1\n", inVal: new(any), want: map[string]any{"a": nil, "b": int64(1)}},
		{name: "Any/MergeMap", in: "a:\nb:\nc: null\n", inVal: addr(any(map[string]any{"a": "x", "c": "y"})),
			want: map[string]any{"a": "x", "b": nil, "c": nil}},
		{name: "Any/NewSlice", in: "-\n- 1\n", inVal: new(any), want: []any{nil, int64(1)}},
		{name: "Any/DuplicateKeepsFirst", opts: []Options{yamltext.AllowDuplicateKeys(true)}, in: "a: 1\na:\nb:\n", inVal: new(any),
			want: map[string]any{"a": int64(1), "b": nil}},
		{name: "Any/DuplicateNullClears", opts: []Options{yamltext.AllowDuplicateKeys(true)}, in: "a: 1\na: null\n", inVal: new(any),
			want: map[string]any{"a": nil}},
		{name: "MapStringAny/Fields", in: "a:\nb:\n", inVal: &map[string]any{"a": 1}, want: map[string]any{"a": 1, "b": nil}},
		{name: "Interface/Keeps", in: "---\n", inVal: addr(fmtStringer(&textString{"x"})), want: fmtStringer(&textString{"x"})},

		// Scalars with defaults, at the top level.
		{name: "Duration/Empty", in: "---\n", inVal: addr(5 * time.Second), want: 5 * time.Second},
		{name: "Duration/Null", in: "null", inVal: addr(5 * time.Second), want: time.Duration(0)},
		{name: "Duration/EmptyFormat", in: "D:\n", inVal: &struct {
			D time.Duration `yaml:",format:sec"`
		}{D: time.Second}, want: struct {
			D time.Duration `yaml:",format:sec"`
		}{D: time.Second}},
		{name: "Time/Empty", in: "---\n", inVal: &defaults.When, want: defaults.When},
		{name: "Bytes/Empty", in: "---\n", inVal: addr([]byte("x")), want: []byte("x")},
		{name: "Bytes/Null", in: "~", inVal: addr([]byte("x")), want: []byte(nil)},
		{name: "ByteArray/Empty", in: "---\n", inVal: &[2]byte{1, 2}, want: [2]byte{1, 2}},
		{name: "Text/Empty", in: "---\n", inVal: &textString{"x"}, want: textString{"x"}},

		// Documents without content.
		{name: "Document/Marker", in: "---\n", inVal: newEmptyDefaults(), want: *defaults},
		{name: "Document/MarkerEnd", in: "---\n...\n", inVal: newEmptyDefaults(), want: *defaults},
		{name: "Document/Comments", in: "--- # c\n# only comments\n", inVal: newEmptyDefaults(), want: *defaults},
		{name: "Document/NoDocuments", in: "# only comments\n", inVal: newEmptyDefaults(), want: *defaults},
		{name: "Document/Null", in: "--- null\n", inVal: newEmptyDefaults(), want: emptyDefaults{}},
		{name: "Document/TaggedNull", in: "--- !!null\n", inVal: newEmptyDefaults(), want: emptyDefaults{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, read := range []bool{false, true} {
				v := clonePointer(tt.inVal)
				var err error
				if read {
					err = UnmarshalRead(strings.NewReader(tt.in), v.Interface(), tt.opts...)
				} else {
					err = Unmarshal([]byte(tt.in), v.Interface(), tt.opts...)
				}
				if err != nil {
					t.Fatalf("read=%v: error: %v", read, err)
				}
				if got := v.Elem().Interface(); !equalValues(got, tt.want) {
					t.Errorf("read=%v:\ngot  %#v\nwant %#v", read, got, tt.want)
				}
			}
		})
	}
}

// TestUnmarshalEmptyKeepsPointer checks that an empty node leaves a
// non-nil pointer itself unchanged, not just the value it points to.
func TestUnmarshalEmptyKeepsPointer(t *testing.T) {
	v := newEmptyDefaults()
	p, np := v.Ptr, v.NestedP
	if err := Unmarshal([]byte("Ptr:\nNestedP:\n"), v); err != nil {
		t.Fatal(err)
	}
	if v.Ptr != p || v.NestedP != np || *p != 7 {
		t.Errorf("pointers changed: %p %p (want %p %p)", v.Ptr, v.NestedP, p, np)
	}
}

// emptyNodeRecorder records the null token it receives.
type emptyNodeRecorder struct {
	text  string
	style yamltext.Style
	calls int
}

func (r *emptyNodeRecorder) UnmarshalYAMLFrom(dec *yamltext.Decoder) error {
	tok, err := dec.ReadToken()
	if err != nil {
		return err
	}
	r.text, r.style = tok.String(), tok.Style()
	r.calls++
	return nil
}

// emptyBytesRecorder records the value it receives.
type emptyBytesRecorder struct{ val string }

func (r *emptyBytesRecorder) UnmarshalYAML(b []byte) error {
	r.val = string(b)
	return nil
}

// TestUnmarshalEmptyToUser checks that functions and methods still receive
// an empty node and decide what it means.
func TestUnmarshalEmptyToUser(t *testing.T) {
	t.Run("UnmarshalerFrom", func(t *testing.T) {
		var v struct{ A, B emptyNodeRecorder }
		if err := Unmarshal([]byte("A:\nB: null\n"), &v); err != nil {
			t.Fatal(err)
		}
		if v.A.calls != 1 || v.A.text != "" || v.A.style != yamltext.StylePlain {
			t.Errorf("A = %+v, want one call with an empty plain null", v.A)
		}
		if v.B.calls != 1 || v.B.text != "null" {
			t.Errorf("B = %+v, want one call with null", v.B)
		}
	})
	t.Run("Unmarshaler", func(t *testing.T) {
		var v struct{ A emptyBytesRecorder }
		v.A.val = "unset"
		if err := Unmarshal([]byte("A:\n"), &v); err != nil {
			t.Fatal(err)
		}
		if v.A.val == "unset" {
			t.Error("UnmarshalYAML was not called")
		}
	})
	t.Run("UnmarshalFromFunc", func(t *testing.T) {
		var calls []string
		u := UnmarshalFromFunc(func(dec *yamltext.Decoder, p *int) error {
			tok, err := dec.ReadToken()
			calls = append(calls, tok.String())
			*p = -1
			return err
		})
		v := map[string]int{"a": 5}
		if err := Unmarshal([]byte("a:\nb:\n"), &v, WithUnmarshalers(u)); err != nil {
			t.Fatal(err)
		}
		if len(calls) != 2 || calls[0] != "" || v["a"] != -1 || v["b"] != -1 {
			t.Errorf("calls = %q, map = %v", calls, v)
		}
	})
	t.Run("UnmarshalFunc", func(t *testing.T) {
		calls := 0
		u := UnmarshalFunc(func(b []byte, p *int) error {
			calls++
			*p = len(b)
			return nil
		})
		v := []int{}
		if err := Unmarshal([]byte("-\n- 1\n"), &v, WithUnmarshalers(u)); err != nil {
			t.Fatal(err)
		}
		if calls != 2 {
			t.Errorf("calls = %d, want 2", calls)
		}
	})
	t.Run("AnyFunc", func(t *testing.T) {
		// With functions on the natural Go types of an any, an empty
		// node is decoded through the general path and still absent.
		u := UnmarshalFunc(func(b []byte, p *int64) error { *p = 1; return nil })
		v := any(map[string]any{"a": "x"})
		if err := Unmarshal([]byte("a:\nb:\n"), &v, WithUnmarshalers(u)); err != nil {
			t.Fatal(err)
		}
		if want := map[string]any{"a": "x", "b": nil}; !equalValues(v, want) {
			t.Errorf("got %#v, want %#v", v, want)
		}
	})
}
