// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yaml

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/novabyte/midflight/internal/yaml/internal"
	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// TestUnmarshal checks that Unmarshal and UnmarshalRead give the same
// value or error for each kind of Go value.
func TestUnmarshal(t *testing.T) {
	ts := time.Date(2024, 3, 9, 13, 4, 5, 120000000, time.UTC)
	tests := []struct {
		name    string
		opts    []Options
		in      string
		inVal   any // initial value to unmarshal into (a pointer)
		want    any // expected dereferenced value
		wantErr *errorCheck
	}{
		// Top-level handling.
		{name: "Empty", in: "", inVal: addr(5), want: 5},
		{name: "OnlyComments", in: "# nothing\n", inVal: addr("keep"), want: "keep"},
		{name: "EmptyDocument", in: "---\n...\n", inVal: addr(5), want: 5},
		{name: "NullDocument", in: "--- null\n...\n", inVal: addr(5), want: 0},
		{name: "MultipleDocuments", in: "1\n---\n2\n", inVal: new(int), wantErr: &errorCheck{}},
		{name: "SyntaxError", in: "[1, 2", inVal: new([]int), wantErr: &errorCheck{}},
		{name: "NilPointer", in: "1", inVal: (*int)(nil), wantErr: &errorCheck{is: internal.ErrNonNilReference, semantic: true}},
		{name: "NonPointer", in: "1", inVal: 1, wantErr: &errorCheck{is: internal.ErrNonNilReference, semantic: true}},

		// Booleans.
		{name: "Bool", in: "true", inVal: new(bool), want: true},
		{name: "Bool/Title", in: "False", inVal: addr(true), want: false},
		{name: "Bool/Null", in: "~", inVal: addr(true), want: false},
		{name: "Bool/Named", in: "true", inVal: new(namedBool), want: namedBool(true)},
		{name: "Bool/FromString", in: `"true"`, inVal: new(bool), wantErr: semanticErr(nil, "")},
		{name: "Bool/Yes", in: "yes", inVal: new(bool), wantErr: semanticErr(nil, "")},

		// Strings.
		{name: "String", in: "hello world", inVal: new(string), want: "hello world"},
		{name: "String/Quoted", in: `"a\tb"`, inVal: new(string), want: "a\tb"},
		{name: "String/Block", in: "|\n  a\n  b\n", inVal: new(string), want: "a\nb\n"},
		{name: "String/Tagged", in: "!!str 123", inVal: new(string), want: "123"},
		{name: "String/CustomTag", in: "!foo bar", inVal: new(string), want: "bar"},
		{name: "String/Null", in: "null", inVal: addr("x"), want: ""},
		{name: "String/FromNumber", in: "123", inVal: new(string), wantErr: semanticErr(nil, "")},
		{name: "String/FromBool", in: "true", inVal: new(string), wantErr: semanticErr(nil, "")},
		{name: "String/FromMapping", in: "a: 1", inVal: new(string), wantErr: semanticErr(nil, "")},
		{name: "String/Named", in: "x", inVal: new(namedString), want: namedString("x")},

		// Integers.
		{name: "Int", in: "-42", inVal: new(int), want: -42},
		{name: "Int/Hex", in: "0x1F", inVal: new(int), want: 31},
		{name: "Int/Octal", in: "0o17", inVal: new(int), want: 15},
		{name: "Int/Plus", in: "+7", inVal: new(int), want: 7},
		{name: "Int/Tagged", in: "!!int 3", inVal: new(int), want: 3},
		{name: "Int/Min", in: "-128", inVal: new(int8), want: int8(-128)},
		{name: "Int/Overflow", in: "128", inVal: new(int8), wantErr: semanticErr(strconv.ErrRange, "")},
		{name: "Int/Overflow64", in: "9223372036854775808", inVal: new(int64), wantErr: semanticErr(strconv.ErrRange, "")},
		{name: "Int/Float", in: "1.5", inVal: new(int), wantErr: semanticErr(strconv.ErrSyntax, "")},
		{name: "Int/IntegralFloat", in: "1.0", inVal: new(int), wantErr: semanticErr(strconv.ErrSyntax, "")},
		{name: "Int/String", in: `"1"`, inVal: new(int), wantErr: semanticErr(nil, "")},
		{name: "Int/Null", in: "null", inVal: addr(1), want: 0},
		{name: "Int/Named", in: "5", inVal: new(namedInt64), want: namedInt64(5)},
		{name: "Uint", in: "18446744073709551615", inVal: new(uint64), want: uint64(math.MaxUint64)},
		{name: "Uint/Hex", in: "0xff", inVal: new(uint8), want: uint8(255)},
		{name: "Uint/Overflow", in: "256", inVal: new(uint8), wantErr: semanticErr(strconv.ErrRange, "")},
		{name: "Uint/Negative", in: "-1", inVal: new(uint), wantErr: semanticErr(nil, "")},
		{name: "Uint/Named", in: "5", inVal: new(namedUint64), want: namedUint64(5)},

		// Floats.
		{name: "Float", in: "1.5", inVal: new(float64), want: 1.5},
		{name: "Float/Exponent", in: "1e3", inVal: new(float64), want: 1000.0},
		{name: "Float/Integer", in: "0x10", inVal: new(float64), want: 16.0},
		{name: "Float/Inf", in: ".inf", inVal: new(float64), want: math.Inf(1)},
		{name: "Float/NegInf", in: "-.Inf", inVal: new(float32), want: float32(math.Inf(-1))},
		{name: "Float/Overflow32", in: "1e39", inVal: new(float32), wantErr: semanticErr(strconv.ErrRange, "")},
		{name: "Float/Overflow64", in: "1e400", inVal: new(float64), wantErr: semanticErr(strconv.ErrRange, "")},
		{name: "Float/String", in: `"1.5"`, inVal: new(float64), wantErr: semanticErr(nil, "")},
		{name: "Float/Named", in: "2", inVal: new(namedFloat64), want: namedFloat64(2)},

		// Binary.
		{name: "Bytes", in: "!!binary aGVsbG8=", inVal: new([]byte), want: []byte("hello")},
		{name: "Bytes/Untagged", in: "aGVsbG8=", inVal: new([]byte), want: []byte("hello")},
		{name: "Bytes/Folded", in: "!!binary |\n  aGVs\n  bG8=\n", inVal: new([]byte), want: []byte("hello")},
		{name: "Bytes/Spaces", in: `"aGVs bG8="`, inVal: new([]byte), want: []byte("hello")},
		{name: "Bytes/Empty", in: `""`, inVal: new([]byte), want: []byte{}},
		{name: "Bytes/Null", in: "null", inVal: addr([]byte("x")), want: []byte(nil)},
		{name: "Bytes/Invalid", in: "not*base64", inVal: new([]byte), wantErr: semanticErr(nil, "")},
		{name: "Bytes/Unpadded", in: "aGk", inVal: new([]byte), wantErr: semanticErr(nil, "")},
		{name: "Bytes/Array", in: "AQID", inVal: new([3]byte), want: [3]byte{1, 2, 3}},
		{name: "Bytes/ArrayLength", in: "AQI=", inVal: new([3]byte), wantErr: semanticErr(nil, "")},
		{name: "Bytes/Sequence", in: "[1, 2]", inVal: new([]byte), wantErr: semanticErr(nil, "")},
		{name: "Bytes/NamedElem", in: "[1, 2]", inVal: new([]namedByte), want: []namedByte{1, 2}},
		{name: "Bytes/Formats", in: "{Base64: /w==, Base64URL: __4=, Base32: ME======, Base32Hex: C4======, Hex: AB, Array: [1, 2], Fixed: '0102'}", inVal: new(structFormats),
			want: structFormats{Base64: []byte{0xff}, Base64URL: []byte{0xff, 0xfe}, Base32: []byte("a"), Base32Hex: []byte("a"), Hex: []byte{0xab}, Array: []byte{1, 2}, Fixed: [2]byte{1, 2}}},

		// Sequences.
		{name: "Slice", in: "[1, 2, 3]", inVal: new([]int), want: []int{1, 2, 3}},
		{name: "Slice/Block", in: "- a\n- b\n", inVal: new([]string), want: []string{"a", "b"}},
		{name: "Slice/Empty", in: "[]", inVal: new([]int), want: []int{}},
		{name: "Slice/Replace", in: "[9]", inVal: &[]int{1, 2, 3}, want: []int{9}},
		{name: "Slice/Null", in: "null", inVal: &[]int{1}, want: []int(nil)},
		{name: "Slice/ImplicitNull", in: "- \n- 1\n", inVal: new([]*int), want: []*int{nil, addr(1)}},
		{name: "Slice/ElemError", in: "[1, x]", inVal: new([]int), wantErr: semanticErr(nil, "/1")},
		{name: "Slice/FromMapping", in: "{a: 1}", inVal: new([]int), wantErr: semanticErr(nil, "")},
		{name: "Array", in: "[1, 2]", inVal: new([2]int), want: [2]int{1, 2}},
		{name: "Array/Underflow", in: "[1]", inVal: new([2]int), wantErr: semanticErr(errArrayUnderflow, "")},
		{name: "Array/Overflow", in: "[1, 2, 3]", inVal: new([2]int), wantErr: semanticErr(errArrayOverflow, "")},
		{name: "Array/Null", in: "~", inVal: &[2]int{1, 2}, want: [2]int{}},

		// Mappings.
		{name: "Map", in: "a: 1\nb: 2\n", inVal: new(map[string]int), want: map[string]int{"a": 1, "b": 2}},
		{name: "Map/Merge", in: "b: 3\nc: 4\n", inVal: &map[string]int{"a": 1, "b": 2}, want: map[string]int{"a": 1, "b": 3, "c": 4}},
		{name: "Map/MergeValues", in: "x: {b: 2}", inVal: &map[string]map[string]int{"x": {"a": 1}}, want: map[string]map[string]int{"x": {"a": 1, "b": 2}}},
		{name: "Map/Null", in: "null", inVal: &map[string]int{"a": 1}, want: map[string]int(nil)},
		{name: "Map/Empty", in: "{}", inVal: new(map[string]int), want: map[string]int{}},
		{name: "Map/IntKeys", in: "1: a\n0x10: b\n-3: c\n", inVal: new(map[int]string), want: map[int]string{1: "a", 16: "b", -3: "c"}},
		{name: "Map/UintKeys", in: "1: a", inVal: new(map[uint16]string), want: map[uint16]string{1: "a"}},
		{name: "Map/FloatKeys", in: "1.5: a\n.inf: b\n", inVal: new(map[float64]string), want: map[float64]string{1.5: "a", math.Inf(1): "b"}},
		{name: "Map/FloatKeysDuplicate", in: "1: a\n1.0: b\n", inVal: new(map[float64]string), wantErr: semanticErr(yamltext.ErrDuplicateKey, "")},
		{name: "Map/StringKeysDuplicateByTag", in: "a: 1\n!foo a: 2\n", inVal: new(map[string]int), wantErr: semanticErr(yamltext.ErrDuplicateKey, "/a")},
		{name: "Map/StringKeysDuplicateByTags", in: "!bar a: 1\n! a: 2\n", inVal: new(map[namedString]int), wantErr: semanticErr(yamltext.ErrDuplicateKey, "")},
		{name: "Map/StringKeysDuplicateMerge", in: "b: 1\n!foo b: 2\n", inVal: &map[string]int{"a": 0}, wantErr: semanticErr(yamltext.ErrDuplicateKey, "")},
		{name: "Map/StringKeysMergeExisting", in: "a: 1\n!foo b: 2\n", inVal: &map[string]int{"a": 0, "b": 0}, want: map[string]int{"a": 1, "b": 2}},
		{name: "Map/StringKeysDuplicateAllowed", opts: []Options{yamltext.AllowDuplicateKeys(true)}, in: "a: 1\n!foo a: 2\n", inVal: new(map[string]int), want: map[string]int{"a": 2}},
		{name: "Map/TextKeysDuplicateByTag", in: "T:a: 1\n!x T:a: 2\n", inVal: new(map[textString]int), wantErr: semanticErr(yamltext.ErrDuplicateKey, "")},
		{name: "Map/NestedStringKeysDuplicateByTag", in: "x: {a: 1, !t a: 2}", inVal: new(map[string]map[string]int), wantErr: semanticErr(yamltext.ErrDuplicateKey, "/x/a")},
		{name: "Map/BoolKeys", in: "true: 1\nfalse: 0\n", inVal: new(map[bool]int), want: map[bool]int{true: 1, false: 0}},
		{name: "Map/TextKeys", in: "T:a: 1", inVal: new(map[textString]int), want: map[textString]int{{"a"}: 1}},
		{name: "Map/AddrKeys", in: "127.0.0.1: x", inVal: new(map[netip.Addr]string), want: map[netip.Addr]string{netip.MustParseAddr("127.0.0.1"): "x"}},
		{name: "Map/NonStringKey", in: "1: a", inVal: new(map[string]string), wantErr: semanticErr(yamltext.ErrNonStringKey, "/1")},
		{name: "Map/NullKey", in: "~: a", inVal: new(map[string]string), wantErr: semanticErr(yamltext.ErrNonStringKey, "")},
		{name: "Map/CollectionKey", in: "? [a]\n: b\n", inVal: new(map[string]string), wantErr: semanticErr(yamltext.ErrNonStringKey, "")},
		{name: "Map/StringKeyForInt", in: "a: 1", inVal: new(map[int]int), wantErr: semanticErr(nil, "")},
		{name: "Map/TextKeyNumber", in: "1: 1", inVal: new(map[textString]int), wantErr: &errorCheck{semantic: true, contains: "Go yaml.textString: missing prefix"}},
		{name: "Map/TextKeyCollection", in: "? [T:a]\n: 1\n", inVal: new(map[textString]int), wantErr: semanticErr(errNonTextValue, "")},
		{name: "Map/StructKey", in: "{}", inVal: new(map[structEmpty]int), wantErr: semanticErr(errUnsupportedKey, "")},
		{name: "Map/AnyKeys", in: "1: a\nb: 2\n", inVal: new(map[any]any), want: map[any]any{int64(1): "a", "b": int64(2)}},
		{name: "Map/AnyCollectionKey", in: "? [a]\n: b\n", inVal: new(map[any]any), wantErr: semanticErr(nil, "")},
		{name: "Map/ValueError", in: "a: {b: x}", inVal: new(map[string]map[string]int), wantErr: semanticErr(nil, "/a/b")},
		{name: "Map/FromSequence", in: "[1]", inVal: new(map[string]int), wantErr: semanticErr(nil, "")},
		{name: "Map/Alias", in: "a: &x 1\nb: *x\n", inVal: new(map[string]int), want: map[string]int{"a": 1, "b": 1}},
		{name: "Map/MergeKeyIsPlainKey", in: "<<: {a: 1}", inVal: new(map[string]any), want: map[string]any{"<<": map[string]any{"a": int64(1)}}},

		// Pointers and interfaces.
		{name: "Pointer", in: "5", inVal: new(*int), want: addr(5)},
		{name: "Pointer/Existing", in: "5", inVal: addr(addr(1)), want: addr(5)},
		{name: "Pointer/Null", in: "null", inVal: addr(addr(1)), want: (*int)(nil)},
		{name: "Pointer/Double", in: "5", inVal: new(**int), want: addr(addr(5))},
		{name: "Any/Null", in: "~", inVal: addr(any(1)), want: nil},
		{name: "Any/Scalars", in: "[true, x, -1, 18446744073709551615, 1.5, .nan, !!binary aGk=, '1', ~]", inVal: new(any),
			want: []any{true, "x", int64(-1), uint64(math.MaxUint64), 1.5, math.NaN(), []byte("hi"), "1", nil}},
		{name: "Any/IntOverflow", in: "18446744073709551616", inVal: new(any), wantErr: semanticErr(strconv.ErrRange, "")},
		{name: "Any/Mapping", in: "a:\n  b: [1]\n", inVal: new(any), want: map[string]any{"a": map[string]any{"b": []any{int64(1)}}}},
		{name: "Any/NonStringKey", in: "a:\n  1: x\n", inVal: new(any), wantErr: semanticErr(yamltext.ErrNonStringKey, "/a/1")},
		{name: "Any/DuplicateByTag", in: "a: 1\n!foo a: 2\n", inVal: new(any), wantErr: semanticErr(yamltext.ErrDuplicateKey, "")},
		{name: "Any/MergeMap", in: "b: 2\nc: {d: 4}\n", inVal: addr(any(map[string]any{"a": int64(1), "c": map[string]any{"e": int64(5)}})),
			want: map[string]any{"a": int64(1), "b": int64(2), "c": map[string]any{"d": int64(4), "e": int64(5)}}},
		{name: "Any/ReplaceScalar", in: "{a: 1}", inVal: addr(any("x")), want: map[string]any{"a": int64(1)}},
		{name: "Any/ReplaceMapEntryKind", in: "a: x", inVal: addr(any(map[string]any{"a": int64(1)})), want: map[string]any{"a": "x"}},
		{name: "Any/ReplaceSlice", in: "[3]", inVal: addr(any([]any{1, 2})), want: []any{int64(3)}},
		{name: "Any/IntoPointer", in: "{Name: x}", inVal: addr(any(&structNested{})), want: &structNested{Name: "x"}},
		{name: "Interface/Nil", in: "x", inVal: new(fmtStringer), wantErr: semanticErr(errNilInterface, "")},
		{name: "Interface/Existing", in: "T:x", inVal: addr(fmtStringer(&textString{})), want: fmtStringer(&textString{"x"})},
		{name: "Interface/Null", in: "null", inVal: addr(fmtStringer(&textString{})), want: fmtStringer(nil)},

		// Values.
		{name: "Value", in: "a: [1, 'b']\n", inVal: new(yamltext.Value), want: yamltext.Value("{a: [1, 'b']}")},
		{name: "Value/Null", in: "~", inVal: new(yamltext.Value), want: yamltext.Value("~")},
		{name: "Value/Field", in: "V: {x: *a}\nA: &a 1\n", inVal: new(struct {
			A int
			V yamltext.Value
		}), wantErr: &errorCheck{}},
		{name: "Value/Alias", in: "A: &a 1\nV: {x: *a}\n", inVal: new(struct {
			A int
			V yamltext.Value
		}), want: struct {
			A int
			V yamltext.Value
		}{1, yamltext.Value("{x: 1}")}},

		// Structs.
		{name: "Struct", in: "Bool: true\nString: s\nInt: -1\nInt8: 8\nUint: 2\nUint16: 16\nFloat: 1.25\nFloat3: 0.5\n", inVal: new(structScalars),
			want: structScalars{true, "s", -1, 8, 2, 16, 1.25, 0.5}},
		{name: "Struct/Merge", in: "Int: 2", inVal: &structScalars{String: "keep", Int: 1}, want: structScalars{String: "keep", Int: 2}},
		{name: "Struct/Null", in: "null", inVal: &structScalars{Int: 1}, want: structScalars{}},
		{name: "Struct/FlowStyle", in: "{Int: 1, String: x}", inVal: new(structScalars), want: structScalars{Int: 1, String: "x"}},
		{name: "Struct/Tags", in: "renamed: r\n'a,b': q\n'-': d\nIgnored: i\nDefault: x\n", inVal: new(structTags), want: structTags{Renamed: "r", Quoted: "q", Dash: "d", Default: "x"}},
		{name: "Struct/CaseSensitive", in: "foobar: 1\nFooBar: 2\n", inVal: new(structCase), want: structCase{FooBar: 2}},
		{name: "Struct/NoCase", in: "NO-CASE: 3", inVal: new(structCase), want: structCase{NoCase: 3}},
		{name: "Struct/CaseInsensitive", opts: []Options{MatchCaseInsensitiveKeys(true)}, in: "foo_bar: 1\nstrict: 2\nLastName: 3\n", inVal: new(structCase), want: structCase{FooBar: 1, LastName: 3}},
		{name: "Struct/CaseDuplicate", opts: []Options{MatchCaseInsensitiveKeys(true)}, in: "foobar: 1\nFooBar: 2\n", inVal: new(structCase), wantErr: semanticErr(yamltext.ErrDuplicateKey, "/FooBar")},
		{name: "Struct/CaseDuplicateAllowed", opts: []Options{MatchCaseInsensitiveKeys(true), yamltext.AllowDuplicateKeys(true)}, in: "foobar: 1\nFooBar: 2\n", inVal: new(structCase), want: structCase{FooBar: 2}},
		{name: "Struct/Unknown", in: "Int: 1\nOther: [1, 2]\n", inVal: new(structScalars), want: structScalars{Int: 1}},
		{name: "Struct/RejectUnknown", opts: []Options{RejectUnknownKeys(true)}, in: "Int: 1\nOther: [1, 2]\n", inVal: new(structScalars), wantErr: semanticErr(ErrUnknownKey, "/Other")},
		{name: "Struct/NonStringKey", in: "1: x", inVal: new(structScalars), wantErr: semanticErr(yamltext.ErrNonStringKey, "/1")},
		{name: "Struct/FromSequence", in: "[1]", inVal: new(structScalars), wantErr: semanticErr(nil, "")},
		{name: "Struct/FieldError", in: "Children: [{Name: 1}]", inVal: new(structNested), wantErr: semanticErr(nil, "/Children/0/Name")},
		{name: "Struct/Inlined", in: "A: 1\nB: 2\nC: 3\nD: 4\n", inVal: new(structInlined), want: structInlined{A: 1, structInlinedEmbedded: structInlinedEmbedded{B: 2}, Named: structInlinedNamed{D: 4}}},
		{name: "Struct/InlinedUnexportedPointer", in: "B: 2", inVal: new(structInlinedPointer), wantErr: semanticErr(errNilField, "/B")},
		{name: "Struct/InlinedUnexportedPointerExisting", in: "B: 2", inVal: &structInlinedPointer{structInlinedEmbedded: &structInlinedEmbedded{C: 3}}, want: structInlinedPointer{structInlinedEmbedded: &structInlinedEmbedded{B: 2, C: 3}}},
		{name: "Struct/UnknownMap", in: "A: 1\nx: 2\ny: [a]\n", inVal: new(structUnknownMap), want: structUnknownMap{A: 1, Unknown: map[string]any{"x": int64(2), "y": []any{"a"}}}},
		{name: "Struct/UnknownMapDuplicateByTag", in: "x: 1\n!t x: 2\n", inVal: new(structUnknownMap), wantErr: semanticErr(yamltext.ErrDuplicateKey, "/x")},
		{name: "Struct/UnknownMapDuplicateByTagMerge", in: "x: 1\n!t x: 2\n", inVal: &structUnknownMap{Unknown: map[string]any{"w": 1}}, wantErr: semanticErr(yamltext.ErrDuplicateKey, "/x")},
		{name: "Struct/UnknownMapMergeExisting", in: "x: 1\n", inVal: &structUnknownMap{Unknown: map[string]any{"x": int64(0)}}, want: structUnknownMap{Unknown: map[string]any{"x": int64(1)}}},
		{name: "Struct/UnknownValueDuplicateByTag", in: "x: 1\n!t x: 2\n", inVal: new(structUnknownValue), wantErr: &errorCheck{is: yamltext.ErrDuplicateKey, semantic: true}},
		{name: "Struct/FieldDuplicateByTag", in: "Int: 1\n!t Int: 2\n", inVal: new(structScalars), wantErr: semanticErr(yamltext.ErrDuplicateKey, "/Int")},
		{name: "Struct/UnknownMapMerge", in: "x: 2", inVal: &structUnknownMap{Unknown: map[string]any{"w": "v"}}, want: structUnknownMap{Unknown: map[string]any{"w": "v", "x": int64(2)}}},
		{name: "Struct/UnknownMapReject", opts: []Options{RejectUnknownKeys(true)}, in: "x: 2", inVal: new(structUnknownMap), wantErr: semanticErr(ErrUnknownKey, "/x")},
		{name: "Struct/UnknownValue", in: "A: 1\nx: 2\ny: [a, {b: c}]\n", inVal: new(structUnknownValue), want: structUnknownValue{A: 1, Unknown: yamltext.Value("{x: 2, y: [a, {b: c}]}")}},
		{name: "Struct/UnknownValueMerge", in: "y: 3", inVal: &structUnknownValue{Unknown: yamltext.Value("{x: 1}")}, want: structUnknownValue{Unknown: yamltext.Value("{x: 1, y: 3}")}},
		{name: "Struct/UnknownValueReplace", in: "x: 2\nz: 3\n", inVal: &structUnknownValue{Unknown: yamltext.Value("{x: 1, y: [1]}")}, want: structUnknownValue{Unknown: yamltext.Value("{x: 2, y: [1], z: 3}")}},
		{name: "Struct/UnknownValueReplaceNested", in: "y:\n  b: 2\n", inVal: &structUnknownValue{Unknown: yamltext.Value("{x: 1, y: {a: 1}}")}, want: structUnknownValue{Unknown: yamltext.Value("{x: 1, y: {b: 2}}")}},
		{name: "Struct/UnknownValueBlockInput", in: "x:\n  a: [1, 2]\n  b: |\n    text\n", inVal: new(structUnknownValue), want: structUnknownValue{Unknown: yamltext.Value(`{x: {a: [1, 2], b: "text\n"}}`)}},
		{name: "Struct/UnknownValueAllowDuplicates", opts: []Options{yamltext.AllowDuplicateKeys(true)}, in: "x: 1\ny: 2\n!t x: 3\n", inVal: new(structUnknownValue), want: structUnknownValue{Unknown: yamltext.Value("{x: 3, y: 2}")}},
		{name: "Struct/UnknownValueDuplicatePosition", in: "A: 1\nx: 1\n!t x: 2\n", inVal: new(structUnknownValue), wantErr: &errorCheck{is: yamltext.ErrDuplicateKey, semantic: true, ptr: "/x", contains: "line 3, column 1"}},
		{name: "Struct/UnknownValueNotMapping", in: "x: 1\n", inVal: &structUnknownValue{Unknown: yamltext.Value("[1]")}, wantErr: semanticErr(errInlinedNotMapping, "/x")},
		{name: "Struct/UnknownValueNone", in: "A: 1", inVal: &structUnknownValue{Unknown: yamltext.Value("{x: 1}")}, want: structUnknownValue{A: 1, Unknown: yamltext.Value("{x: 1}")}},
		{name: "Struct/BadFormat", in: "I: 1", inVal: new(structBadFormat), wantErr: semanticErr(nil, "/I")},
		{name: "Struct/Conflict", in: "{}", inVal: new(structConflict), wantErr: semanticErr(nil, "")},
		{name: "Struct/FormatsNull", in: "NilSlice: [1]\nEmptyMap: {1: 2}\n", inVal: new(structFormats), want: structFormats{NilSlice: []int{1}, EmptyMap: map[int]int{1: 2}}},

		// Methods.
		{name: "Method/TextUnmarshaler", in: "T:x", inVal: new(textString), want: textString{"x"}},
		{name: "Method/TextUnmarshalerNull", in: "null", inVal: &textString{"x"}, want: textString{}},
		{name: "Method/TextUnmarshalerError", in: "[T:x, x]", inVal: new([]textString), wantErr: semanticErr(nil, "/1")},
		{name: "Method/TextUnmarshalerNumber", in: "1", inVal: new(textString), wantErr: &errorCheck{semantic: true, contains: "YAML number 1 into Go yaml.textString: missing prefix"}},
		{name: "Method/TextUnmarshalerSequence", in: "[T:x]", inVal: new(textString), wantErr: semanticErr(errNonTextValue, "")},
		{name: "Method/UnmarshalerFrom", in: "a+b", inVal: new(methodsTo), want: methodsTo{"a", "b"}},
		{name: "Method/Unmarshaler", in: "v: hello", inVal: new(methodsBytes), want: methodsBytes{"hello"}},
		{name: "Method/UnmarshalerNested", in: "- v: [1]\n", inVal: new([]methodsBytes), wantErr: semanticErr(nil, "/0/v")},
		{name: "Method/NonSingular", in: "x", inVal: new(methodsBad), wantErr: semanticErr(errNonSingularValue, "")},
		{name: "Method/Error", in: "x", inVal: new(methodsErr), wantErr: semanticErr(errMethod, "")},
		{name: "Duration", in: "1h30m", inVal: new(time.Duration), want: 90 * time.Minute},
		{name: "Duration/Invalid", in: "1 hour", inVal: new(time.Duration), wantErr: semanticErr(nil, "")},
		{name: "Duration/Number", in: "5", inVal: new(time.Duration), wantErr: semanticErr(nil, "")},
		{name: "Duration/Zero", in: "0", inVal: addr(time.Minute), want: time.Duration(0)},
		{name: "Duration/ZeroFloat", in: "0.0", inVal: new(time.Duration), wantErr: semanticErr(nil, "")},
		{name: "Durations", in: "Sec: 1.5\nMilli: -2\nMicro: 3\nNano: 0x10\nUnits: 1m\n", inVal: new(structDurations),
			want: structDurations{Units: time.Minute, Sec: 1500 * time.Millisecond, Milli: -2 * time.Millisecond, Micro: 3 * time.Microsecond, Nano: 16}},
		{name: "Durations/Overflow", in: "Sec: 1e30", inVal: new(structDurations), wantErr: semanticErr(nil, "/Sec")},
		{name: "Durations/RangeError", in: "Sec: 9223372037", inVal: new(structDurations), wantErr: semanticErr(strconv.ErrRange, "/Sec")},
		{name: "Time", in: "2024-03-09T13:04:05.12Z", inVal: new(time.Time), want: ts},
		{name: "Time/Invalid", in: "2024-03-09", inVal: new(time.Time), wantErr: semanticErr(nil, "")},
		{name: "Times", in: "RFC3339: 2024-03-09T13:04:05Z\nDateOnly: 2024-03-09\nCustom: 2024/03/09 13h04\nUnix: 1709989445.12\nUnixMilli: 1709989445120\nUnixMicro: 1709989445120000\nUnixNano: -500000000\n",
			inVal: new(structTimes),
			want: structTimes{RFC3339: ts.Truncate(time.Second), DateOnly: ts.Truncate(24 * time.Hour), Custom: ts.Truncate(time.Minute),
				Unix: time.Unix(1709989445, 12e7), UnixMilli: time.Unix(1709989445, 12e7), UnixMicro: time.Unix(1709989445, 12e7), UnixNano: time.Unix(-1, 5e8)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			check := func(name string, err error, got reflect.Value) {
				t.Helper()
				if tt.wantErr != nil {
					tt.wantErr.check(t, err)
					return
				}
				if err != nil {
					t.Fatalf("%s error: %v", name, err)
				}
				if !equalValues(got.Elem().Interface(), tt.want) {
					t.Errorf("%s:\ngot  %#v\nwant %#v", name, got.Elem().Interface(), tt.want)
				}
			}
			v1 := clonePointer(tt.inVal)
			err := Unmarshal([]byte(tt.in), v1.Interface(), tt.opts...)
			check("Unmarshal", err, v1)

			v2 := clonePointer(tt.inVal)
			err = UnmarshalRead(strings.NewReader(tt.in), v2.Interface(), tt.opts...)
			check("UnmarshalRead", err, v2)
		})
	}
}

// fmtStringer is an interface that *textString implements.
type fmtStringer interface{ String() string }

func (t *textString) String() string { return t.s }

// clonePointer returns a pointer to a shallow copy of the value p points
// to, so that each unmarshal variant starts from the same state. A nil
// pointer or a non-pointer is returned unchanged.
func clonePointer(p any) reflect.Value {
	v := reflect.ValueOf(p)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return v
	}
	c := reflect.New(v.Type().Elem())
	c.Elem().Set(deepCopy(v.Elem()))
	return c
}

// deepCopy copies maps, which merging mutates, deeply enough for the
// tests.
func deepCopy(v reflect.Value) reflect.Value {
	switch v.Kind() {
	case reflect.Map:
		if v.IsNil() {
			return v
		}
		m := reflect.MakeMap(v.Type())
		for iter := v.MapRange(); iter.Next(); {
			m.SetMapIndex(iter.Key(), deepCopy(iter.Value()))
		}
		return m
	case reflect.Interface:
		if v.IsNil() {
			return v
		}
		c := reflect.New(v.Type()).Elem()
		c.Set(deepCopy(v.Elem()))
		return c
	case reflect.Pointer:
		if v.IsNil() {
			return v
		}
		c := reflect.New(v.Type().Elem())
		c.Elem().Set(deepCopy(v.Elem()))
		return c
	case reflect.Slice:
		if v.IsNil() {
			return v
		}
		c := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := range v.Len() {
			c.Index(i).Set(deepCopy(v.Index(i)))
		}
		return c
	case reflect.Struct:
		c := reflect.New(v.Type()).Elem()
		c.Set(v)
		for i := range v.NumField() {
			if c.Field(i).CanSet() {
				c.Field(i).Set(deepCopy(v.Field(i)))
			}
		}
		return c
	}
	return v
}

// equalValues is like reflect.DeepEqual, but NaNs are equal and time.Time
// values are compared with Equal.
func equalValues(x, y any) bool {
	return equalReflect(reflect.ValueOf(x), reflect.ValueOf(y))
}

// equalReflect implements equalValues.
func equalReflect(x, y reflect.Value) bool {
	if !x.IsValid() || !y.IsValid() {
		return x.IsValid() == y.IsValid()
	}
	if x.Type() != y.Type() {
		return false
	}
	if x.Type() == timeTimeType {
		return x.Interface().(time.Time).Equal(y.Interface().(time.Time))
	}
	switch x.Kind() {
	case reflect.Float32, reflect.Float64:
		fx, fy := x.Float(), y.Float()
		return fx == fy || (math.IsNaN(fx) && math.IsNaN(fy))
	case reflect.Interface, reflect.Pointer:
		if x.IsNil() || y.IsNil() {
			return x.IsNil() == y.IsNil()
		}
		return equalReflect(x.Elem(), y.Elem())
	case reflect.Slice:
		if x.IsNil() != y.IsNil() || x.Len() != y.Len() {
			return false
		}
		for i := range x.Len() {
			if !equalReflect(x.Index(i), y.Index(i)) {
				return false
			}
		}
		return true
	case reflect.Array:
		for i := range x.Len() {
			if !equalReflect(x.Index(i), y.Index(i)) {
				return false
			}
		}
		return true
	case reflect.Map:
		if x.IsNil() != y.IsNil() || x.Len() != y.Len() {
			return false
		}
		for iter := x.MapRange(); iter.Next(); {
			yv := y.MapIndex(iter.Key())
			if !yv.IsValid() || !equalReflect(iter.Value(), yv) {
				return false
			}
		}
		return true
	case reflect.Struct:
		for i := range x.NumField() {
			if !equalReflect(x.Field(i), y.Field(i)) {
				return false
			}
		}
		return true
	}
	if x.CanInterface() {
		return reflect.DeepEqual(x.Interface(), y.Interface())
	}
	// Unexported fields.
	switch x.Kind() {
	case reflect.String:
		return x.String() == y.String()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return x.Int() == y.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return x.Uint() == y.Uint()
	case reflect.Bool:
		return x.Bool() == y.Bool()
	}
	return false
}

// TestUnmarshalDecodeDocuments checks that UnmarshalDecode reads one document
// per call and then io.EOF, and that options passed to a call apply to it
// only.
func TestUnmarshalDecodeDocuments(t *testing.T) {
	in := "a: 1\n---\n- 2\n--- three\n...\n---\n"
	dec := yamltext.NewDecoder(strings.NewReader(in))
	var got []any
	for {
		var v any
		err := UnmarshalDecode(dec, &v)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, v)
	}
	want := []any{map[string]any{"a": int64(1)}, []any{int64(2)}, "three", nil}
	if !equalValues(got, want) {
		t.Errorf("got %#v, want %#v", got, want)
	}

	// An empty stream reports io.EOF immediately.
	dec = yamltext.NewDecoder(strings.NewReader("# empty\n"))
	var v any
	if err := UnmarshalDecode(dec, &v); err != io.EOF {
		t.Errorf("UnmarshalDecode(empty) = %v, want io.EOF", err)
	}

	// Options passed to UnmarshalDecode apply only for that call.
	dec = yamltext.NewDecoder(strings.NewReader("x: 1\n---\nx: 1\n"), RejectUnknownKeys(true))
	var s struct{ Y int }
	if err := UnmarshalDecode(dec, &s, RejectUnknownKeys(false)); err != nil {
		t.Errorf("UnmarshalDecode with option override: %v", err)
	}
	if err := UnmarshalDecode(dec, &s); !errors.Is(err, ErrUnknownKey) {
		t.Errorf("UnmarshalDecode = %v, want ErrUnknownKey", err)
	}
}

// TestReportUnknownKeys checks that ReportUnknownKeys reports the unknown
// keys that RejectUnknownKeys rejects, with the error and position of each,
// skips them and goes on, at any depth, and that it does nothing without
// RejectUnknownKeys.
func TestReportUnknownKeys(t *testing.T) {
	type inner struct{ A int }
	type outer struct {
		In    inner
		List  []inner
		After string
	}
	in := "In: {A: 1, B: [1, {C: 2}]}\nList: [{A: 2, D: x}]\nE: 3\nAfter: done\n"
	var reported []string
	report := func(err error) {
		var se *SemanticError
		if !errors.As(err, &se) || !errors.Is(err, ErrUnknownKey) {
			t.Errorf("reported %v, not a SemanticError wrapping ErrUnknownKey", err)
			return
		}
		reported = append(reported, fmt.Sprintf("%d:%d %s", se.Line, se.Column, se.YAMLPointer))
	}
	var v outer
	if err := Unmarshal([]byte(in), &v, RejectUnknownKeys(true), ReportUnknownKeys(report)); err != nil {
		t.Fatal(err)
	}
	want := outer{In: inner{A: 1}, List: []inner{{A: 2}}, After: "done"}
	if !reflect.DeepEqual(v, want) {
		t.Errorf("got %+v, want %+v", v, want)
	}
	if want := []string{"1:12 /In/B", "2:15 /List/0/D", "3:1 /E"}; !slices.Equal(reported, want) {
		t.Errorf("reported %q, want %q", reported, want)
	}

	reported = nil
	if err := Unmarshal([]byte(in), new(outer), ReportUnknownKeys(report)); err != nil || reported != nil {
		t.Errorf("without RejectUnknownKeys: %v, reported %q", err, reported)
	}
	err := Unmarshal([]byte(in), new(outer), RejectUnknownKeys(true), ReportUnknownKeys(report), ReportUnknownKeys(nil))
	if !errors.Is(err, ErrUnknownKey) || reported != nil {
		t.Errorf("with a nil function: %v, reported %q", err, reported)
	}

	// A Decoder made with the option keeps it for UnmarshalDecode.
	dec := yamltext.NewDecoder(strings.NewReader(in), RejectUnknownKeys(true), ReportUnknownKeys(report))
	if err := UnmarshalDecode(dec, new(outer)); err != nil || len(reported) != 3 {
		t.Errorf("UnmarshalDecode: %v, reported %q", err, reported)
	}
}

// TestUnmarshalAliases checks that aliases are expanded by default, and are
// a SemanticError without expansion.
func TestUnmarshalAliases(t *testing.T) {
	in := "base: &b {x: 1, y: [a, b]}\ncopy: *b\n"
	var v map[string]map[string]any
	if err := Unmarshal([]byte(in), &v); err != nil {
		t.Fatal(err)
	}
	if !equalValues(v["base"], v["copy"]) {
		t.Errorf("alias not expanded: %#v", v)
	}
	// Without alias expansion, aliases cannot be unmarshaled.
	err := Unmarshal([]byte(in), &v, yamltext.ExpandAliases(false))
	var serr *SemanticError
	if !errors.As(err, &serr) || serr.YAMLKind != yamltext.KindAlias {
		t.Errorf("Unmarshal without alias expansion = %v, want a SemanticError for an alias", err)
	}
}

// TestUnmarshalErrorPosition checks the pointer, line, column and offset of a
// SemanticError, and that syntax errors stay SyntacticErrors.
func TestUnmarshalErrorPosition(t *testing.T) {
	in := "a:\n  b:\n    - 1\n    - two\n"
	var v map[string]map[string][]int
	err := Unmarshal([]byte(in), &v)
	var serr *SemanticError
	if !errors.As(err, &serr) {
		t.Fatalf("error %v is not a SemanticError", err)
	}
	if serr.YAMLPointer != "/a/b/1" || serr.Line != 4 || serr.Column != 7 || serr.ByteOffset != int64(strings.Index(in, "two")) {
		t.Errorf("got pointer %q, line %d, column %d, offset %d", serr.YAMLPointer, serr.Line, serr.Column, serr.ByteOffset)
	}

	// Syntactic errors are reported unchanged.
	var w any
	err = Unmarshal([]byte("a: [1, 2\n"), &w)
	var synErr *yamltext.SyntacticError
	if !errors.As(err, &synErr) || isSemanticError(err) {
		t.Errorf("error = %T %v, want *yamltext.SyntacticError", err, err)
	}
}

// TestRoundTrip checks that a struct with many kinds of fields survives
// Marshal and Unmarshal with several encoder options.
func TestRoundTrip(t *testing.T) {
	type config struct {
		Name     string            `yaml:"name"`
		Ports    []uint16          `yaml:"ports"`
		Labels   map[string]string `yaml:"labels,omitempty"`
		Weights  map[int]float64   `yaml:"weights"`
		Timeout  time.Duration     `yaml:"timeout"`
		Started  time.Time         `yaml:"started"`
		Secret   []byte            `yaml:"secret"`
		Nested   *config           `yaml:"nested,omitzero"`
		Anything any               `yaml:"anything"`
	}
	in := config{
		Name:     "multi\nline: with # special chars",
		Ports:    []uint16{80, 443},
		Labels:   map[string]string{"": "empty", "yes": "no", "null": "~", " lead": "trail "},
		Weights:  map[int]float64{1: 0.5, -2: math.Inf(1)},
		Timeout:  1500 * time.Millisecond,
		Started:  time.Date(2020, 1, 2, 3, 4, 5, 6, time.FixedZone("x", 3600)),
		Secret:   bytes.Repeat([]byte{0, 1, 2, 255}, 40),
		Nested:   &config{Name: "inner", Ports: []uint16{}, Weights: map[int]float64{}, Secret: []byte{}},
		Anything: []any{map[string]any{"k": []any{}}, "0o17", int64(-5), 2.5},
	}
	for _, opts := range [][]Options{nil, {Deterministic(true)}, {yamltext.FlowStyle(true)}, {yamltext.WithIndent(4)}} {
		b, err := Marshal(&in, opts...)
		if err != nil {
			t.Fatal(err)
		}
		var out config
		if err := Unmarshal(b, &out); err != nil {
			t.Fatalf("Unmarshal error: %v\ninput:\n%s", err, b)
		}
		if !equalValues(in, out) {
			t.Errorf("round trip mismatch:\ngot  %#v\nwant %#v\nYAML:\n%s", out, in, b)
		}
	}
}

// pointStart is unmarshaled by a method that reads the whole value and
// then reports an error of its own.
type pointStart struct{}

var errPointStart = errors.New("bad point")

func (*pointStart) UnmarshalYAMLFrom(dec *yamltext.Decoder) error {
	if err := dec.SkipValue(); err != nil {
		return err
	}
	return errPointStart
}

// pointLong fails for a sequence of three entries.
type pointLong struct{}

func (*pointLong) UnmarshalYAMLFrom(dec *yamltext.Decoder) error {
	var v []any
	if err := UnmarshalDecode(dec, &v); err != nil {
		return err
	}
	if len(v) == 3 {
		return errPointStart
	}
	return nil
}

// pointEarly fails before reading anything.
type pointEarly struct{}

func (*pointEarly) UnmarshalYAMLFrom(dec *yamltext.Decoder) error { return errPointStart }

// pointPartial fails after reading part of a sequence.
type pointPartial struct{}

func (*pointPartial) UnmarshalYAMLFrom(dec *yamltext.Decoder) error {
	dec.ReadToken()
	dec.ReadToken()
	return errPointStart
}

// TestUnmarshalErrorAtValueStart checks that an error of an unmarshal method
// or function is located at the start of the value it was given, wherever
// it stopped reading.
func TestUnmarshalErrorAtValueStart(t *testing.T) {
	in := "a:\n  b: x\n  c:\n    - [1]\n    - [2, 3, 4]\n"
	type pos struct {
		ptr          yamltext.Pointer
		line, column int
		offset       int
	}
	wantSeq := pos{"/a/c/1", 5, 7, strings.Index(in, "[2")}
	wantMap := pos{"/a", 2, 3, strings.Index(in, "b: x")}
	// The functions fail for a sequence of three integers.
	fromFunc := UnmarshalFromFunc(func(dec *yamltext.Decoder, v *[]int) error {
		var tmp []int64 // a different type, to avoid calling this function again
		if err := UnmarshalDecode(dec, &tmp); err != nil {
			return err
		}
		if len(tmp) == 3 {
			return errPointStart
		}
		return nil
	})
	bytesFunc := UnmarshalFunc(func(b []byte, v *[]int) error {
		if err := Unmarshal(b, v); err != nil {
			return err
		}
		if len(*v) == 3 {
			return errPointStart
		}
		return nil
	})
	check := func(t *testing.T, err error, want pos) {
		t.Helper()
		var serr *SemanticError
		if !errors.As(err, &serr) || !errors.Is(err, errPointStart) {
			t.Fatalf("error = %v, want a SemanticError wrapping errPointStart", err)
		}
		got := pos{serr.YAMLPointer, serr.Line, serr.Column, int(serr.ByteOffset)}
		if got != want {
			t.Errorf("got %+v, want %+v (error: %v)", got, want, err)
		}
	}
	type seqOf[T any] struct {
		A struct {
			B string `yaml:"b"`
			C []T    `yaml:"c"`
		} `yaml:"a"`
	}
	t.Run("Method", func(t *testing.T) {
		check(t, Unmarshal([]byte(in), new(seqOf[pointStart])), pos{"/a/c/0", 4, 7, strings.Index(in, "[1]")})
	})
	t.Run("MethodSecond", func(t *testing.T) {
		check(t, Unmarshal([]byte(in), new(seqOf[pointLong])), wantSeq)
	})
	t.Run("Early", func(t *testing.T) {
		check(t, Unmarshal([]byte(in), new(seqOf[pointEarly])), pos{"/a/c/0", 4, 7, strings.Index(in, "[1]")})
	})
	t.Run("Partial", func(t *testing.T) {
		var v struct {
			A struct {
				B string          `yaml:"b"`
				C [2]pointPartial `yaml:"c"`
			} `yaml:"a"`
		}
		err := Unmarshal([]byte("a:\n  b: x\n  c: [[1, 2], [3, 4]]\n"), &v)
		check(t, err, pos{"/a/c/0", 3, 7, strings.Index("a:\n  b: x\n  c: [[1, 2], [3, 4]]\n", "[1")})
	})
	t.Run("MappingValue", func(t *testing.T) {
		check(t, Unmarshal([]byte(in), new(map[string]pointStart)), wantMap)
	})
	t.Run("UnmarshalFromFunc", func(t *testing.T) {
		check(t, Unmarshal([]byte(in), new(seqOf[[]int]), WithUnmarshalers(fromFunc)), wantSeq)
	})
	t.Run("UnmarshalFunc", func(t *testing.T) {
		check(t, Unmarshal([]byte(in), new(seqOf[[]int]), WithUnmarshalers(bytesFunc)), wantSeq)
	})
	t.Run("TopLevel", func(t *testing.T) {
		check(t, Unmarshal([]byte("# comment\n  [1]\n"), new(pointStart)), pos{"", 2, 3, len("# comment\n  ")})
	})
	t.Run("NestedSemanticErrorKeepsPosition", func(t *testing.T) {
		// A SemanticError from a nested UnmarshalDecode keeps its own, more
		// precise position.
		err := Unmarshal([]byte("p: [1, x]\n"), new(map[string]nestedCodecInts))
		var serr *SemanticError
		if !errors.As(err, &serr) || serr.YAMLPointer != "/p/1" || serr.Column != 8 {
			t.Errorf("error = %v", err)
		}
	})
}

// nestedCodecInts unmarshals with a nested UnmarshalDecode.
type nestedCodecInts struct{ v []int }

func (n *nestedCodecInts) UnmarshalYAMLFrom(dec *yamltext.Decoder) error {
	return UnmarshalDecode(dec, &n.v)
}

// TestUnmarshalUnknownValueTwice checks that unmarshaling into a
// yamltext.Value unknown field again merges as a map field does, and that
// both marshal alike.
func TestUnmarshalUnknownValueTwice(t *testing.T) {
	type unknownTwice struct {
		A    int
		Rest yamltext.Value `yaml:",unknown"`
	}
	var v unknownTwice
	if err := Unmarshal([]byte("A: 1\nB: 2\nC: {x: y}\n"), &v); err != nil {
		t.Fatalf("first Unmarshal error: %v", err)
	}
	if err := Unmarshal([]byte("B: 3\n"), &v); err != nil {
		t.Fatalf("second Unmarshal error: %v", err)
	}
	if want := "{B: 3, C: {x: y}}"; string(v.Rest) != want || v.A != 1 {
		t.Errorf("Unmarshal = %+v, want A: 1 and Rest %s", v, want)
	}

	// The same data in a map field gives the same result.
	var m struct {
		A    int
		Rest map[string]any `yaml:",unknown"`
	}
	for _, in := range []string{"A: 1\nB: 2\nC: {x: y}\n", "B: 3\n"} {
		if err := Unmarshal([]byte(in), &m); err != nil {
			t.Fatalf("Unmarshal into map error: %v", err)
		}
	}
	vb, err := Marshal(v, Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	mb, err := Marshal(m, Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	if string(vb) != string(mb) || string(vb) != "A: 1\nB: 3\nC:\n  x: y\n" {
		t.Errorf("Marshal of yamltext.Value fallback = %q, of map fallback = %q", vb, mb)
	}

	// An unknown yamltext.Value re-marshals as a plain yamltext.Value field.
	plain, err := Marshal(struct{ C yamltext.Value }{yamltext.Value("{x: [y]}")})
	if err != nil {
		t.Fatal(err)
	}
	inlined, err := Marshal(struct {
		Rest yamltext.Value `yaml:",unknown"`
	}{yamltext.Value("{C: {x: [y]}}")})
	if err != nil || string(inlined) != string(plain) {
		t.Errorf("Marshal of unknown field = %q, %v; want %q as for a plain field", inlined, err, plain)
	}
}

// TestUnmarshalAnyFuncErrorPosition checks that an error of an unmarshal
// function on a natural type of an any is located at its value, and that
// conversion errors are located as without functions.
func TestUnmarshalAnyFuncErrorPosition(t *testing.T) {
	errRejected := errors.New("rejected")
	rejectString := func(reject string) Options {
		return WithUnmarshalers(UnmarshalFunc(func(b []byte, s *string) error {
			if string(b) == reject {
				return errRejected
			}
			return Unmarshal(b, s)
		}))
	}
	in := "a: 1\nb:\n  c: [x, y]\n  d: bad\n"
	tests := []struct {
		name         string
		opts         Options
		ptr          yamltext.Pointer
		line, column int
		offset       int
	}{
		// Mapping keys are strings too, so the first key fails.
		{"All", WithUnmarshalers(UnmarshalFunc(func([]byte, *string) error { return errRejected })), "/a", 1, 1, 0},
		{"FlowEntry", rejectString("x"), "/b/c/0", 3, 7, strings.Index(in, "x,")},
		{"FlowEntrySecond", rejectString("y"), "/b/c/1", 3, 10, strings.Index(in, "y]")},
		{"Value", rejectString("bad"), "/b/d", 4, 6, strings.Index(in, "bad")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var v any
			err := Unmarshal([]byte(in), &v, tt.opts)
			var serr *SemanticError
			if !errors.As(err, &serr) || !errors.Is(err, errRejected) {
				t.Fatalf("error = %v, want a SemanticError wrapping errRejected", err)
			}
			if serr.YAMLPointer != tt.ptr || serr.Line != tt.line || serr.Column != tt.column || serr.ByteOffset != int64(tt.offset) {
				t.Errorf("error at %q, line %d, column %d, offset %d; want %q, line %d, column %d, offset %d (error: %v)",
					serr.YAMLPointer, serr.Line, serr.Column, serr.ByteOffset, tt.ptr, tt.line, tt.column, tt.offset, err)
			}
			if want := fmt.Sprintf("line %d, column %d", tt.line, tt.column); !strings.Contains(err.Error(), want) {
				t.Errorf("error = %q, want %q in it", err, want)
			}
		})
	}

	// Errors from the conversion itself are reported as without functions.
	in = "x:\n  - 1\n  - !!binary '***'\n"
	var plain, withFuncs any
	errPlain := Unmarshal([]byte(in), &plain)
	errFuncs := Unmarshal([]byte(in), &withFuncs, rejectString("bad"))
	var s1, s2 *SemanticError
	if !errors.As(errPlain, &s1) || !errors.As(errFuncs, &s2) {
		t.Fatalf("errors = %v, %v; want SemanticErrors", errPlain, errFuncs)
	}
	if s1.YAMLPointer != s2.YAMLPointer || s1.Line != s2.Line || s1.Column != s2.Column || s1.ByteOffset != s2.ByteOffset || s1.GoType != s2.GoType {
		t.Errorf("with functions: %v\nwithout: %v", errFuncs, errPlain)
	}
	if s1.YAMLPointer != "/x/1" || s1.Line != 3 || s1.Column != 5 {
		t.Errorf("error = %v, want it at /x/1, line 3, column 5", errPlain)
	}
}

// TestUnmarshalNumberErrors checks the message and the strconv error matched
// for numbers that are not integers or are out of range.
func TestUnmarshalNumberErrors(t *testing.T) {
	tests := []struct {
		in    string
		inVal any
		is    error
		want  string
	}{
		{"1.5", new(int), strconv.ErrSyntax, "YAML number 1.5 into Go int: number is not an integer"},
		{"1e3", new(int64), strconv.ErrSyntax, "YAML number 1e3 into Go int64: number is not an integer"},
		{".inf", new(int), strconv.ErrSyntax, "YAML number .inf into Go int: number is not an integer"},
		{"!!float 1", new(int), strconv.ErrSyntax, "YAML number !!float 1 into Go int: number is not an integer"},
		{"1.5", new(uint), strconv.ErrSyntax, "YAML number 1.5 into Go uint: number is not an integer"},
		{"-1", new(uint8), strconv.ErrRange, "YAML number -1 into Go uint8: value out of range"},
		{"-1", new(uint64), strconv.ErrRange, "YAML number -1 into Go uint64: value out of range"},
		{"256", new(uint8), strconv.ErrRange, "YAML number 256 into Go uint8: value out of range"},
		{"0x100", new(int8), strconv.ErrRange, "YAML number 0x100 into Go int8: value out of range"},
		{"1e40", new(float32), strconv.ErrRange, "YAML number 1e40 into Go float32: value out of range"},
		{"99999999999999999999", new(any), strconv.ErrRange, "YAML number 99999999999999999999 into Go interface {}: value out of range"},
		{"-99999999999999999999", new(any), strconv.ErrRange, "YAML number -99999999999999999999 into Go interface {}: value out of range"},
		{"1e400", new(any), strconv.ErrRange, "YAML number 1e400 into Go interface {}: value out of range"},
	}
	for _, tt := range tests {
		err := Unmarshal([]byte(tt.in), tt.inVal)
		want := "yaml: line 1, column 1: cannot unmarshal " + tt.want
		if !errors.Is(err, tt.is) || fmt.Sprint(err) != want {
			t.Errorf("Unmarshal(%q, %T) error = %v, want %v and %q", tt.in, tt.inVal, err, tt.is, want)
		}
	}
}

// TestUnmarshalNonStringKeyType checks that a non-string key into an any
// reports map[string]any as the Go type, whether or not the any held a map.
func TestUnmarshalNonStringKeyType(t *testing.T) {
	var fresh any
	errFresh := Unmarshal([]byte("1: a\n"), &fresh)
	var existing any = map[string]any{"x": 1}
	errExisting := Unmarshal([]byte("1: a\n"), &existing)
	var s1, s2 *SemanticError
	if !errors.As(errFresh, &s1) || !errors.As(errExisting, &s2) || !errors.Is(errExisting, yamltext.ErrNonStringKey) {
		t.Fatalf("errors = %v, %v; want SemanticErrors", errFresh, errExisting)
	}
	if s1.GoType != mapStringAnyType || s2.GoType != mapStringAnyType {
		t.Errorf("GoType = %v and %v, want %v", s1.GoType, s2.GoType, mapStringAnyType)
	}
}

// TestUnmarshalTaggedFloatAny checks that !!float 1 unmarshals into an any as
// a float64.
func TestUnmarshalTaggedFloatAny(t *testing.T) {
	var v any
	if err := Unmarshal([]byte("!!float 1"), &v); err != nil {
		t.Fatal(err)
	}
	if f, ok := v.(float64); !ok || f != 1 {
		t.Errorf("Unmarshal(!!float 1) = %T %v, want float64(1)", v, v)
	}
}
