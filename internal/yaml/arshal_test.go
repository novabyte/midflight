// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yaml

import (
	"bytes"
	"encoding"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"reflect"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/novabyte/midflight/internal/yaml/internal"
	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// Types used by the table-driven tests.
type (
	namedBool    bool
	namedString  string
	namedInt64   int64
	namedUint64  uint64
	namedFloat64 float64
	namedByte    byte
	namedBytes   []byte

	structEmpty struct{}

	structScalars struct {
		Bool   bool
		String string
		Int    int
		Int8   int8
		Uint   uint
		Uint16 uint16
		Float  float64
		Float3 float32
	}

	structTags struct {
		Renamed  string `yaml:"renamed"`
		Quoted   string `yaml:"'a,b'"`
		Dash     string `yaml:"'-'"`
		Ignored  string `yaml:"-"`
		Default  string `yaml:",omitzero"`
		internal string //lint:ignore U1000 tests that unexported fields are skipped
	}

	structOmit struct {
		ZeroInt    int            `yaml:",omitzero"`
		ZeroStr    string         `yaml:",omitzero"`
		ZeroPtr    *int           `yaml:",omitzero"`
		ZeroTime   time.Time      `yaml:",omitzero"`
		ZeroStruct structScalars  `yaml:",omitzero"`
		EmptyStr   string         `yaml:",omitempty"`
		EmptySlice []int          `yaml:",omitempty"`
		EmptyMap   map[string]int `yaml:",omitempty"`
		EmptyPtr   *string        `yaml:",omitempty"`
		EmptyIface any            `yaml:",omitempty"`
		EmptyBool  bool           `yaml:",omitempty"`
		EmptyVal   yamltext.Value `yaml:",omitempty"`
		EmptyText  textString     `yaml:",omitempty"`
		EmptyInner structEmpty    `yaml:",omitempty"`
		Kept       int
	}

	structIsZero struct {
		V isZeroValue `yaml:",omitzero"`
		P *isZeroPtr  `yaml:",omitzero"`
	}

	structNested struct {
		Name     string
		Children []structNested `yaml:",omitempty"`
	}

	structInlined struct {
		A int
		structInlinedEmbedded
		Named structInlinedNamed `yaml:",inline"`
	}
	structInlinedEmbedded struct {
		B int
		C int
	}
	structInlinedNamed struct {
		C int // conflicts with structInlinedEmbedded.C at the same depth
		D int
	}

	structInlinedPointer struct {
		A int
		*structInlinedEmbedded
	}

	structDominant struct {
		structInlinedEmbedded
		B string // shallower, dominates structInlinedEmbedded.B
	}

	structUnknownMap struct {
		A       int
		Unknown map[string]any `yaml:",unknown"`
	}

	structUnknownValue struct {
		A       int
		Unknown yamltext.Value `yaml:",unknown"`
	}

	structCase struct {
		FooBar   int
		NoCase   int `yaml:"no_case,nocase"`
		Strict   int `yaml:",strictcase"`
		LastName int `yaml:"last_name"`
	}

	structFormats struct {
		Base64    []byte       `yaml:",format:base64"`
		Base64URL []byte       `yaml:",format:base64url"`
		Base32    []byte       `yaml:",format:base32"`
		Base32Hex []byte       `yaml:",format:base32hex"`
		Hex       []byte       `yaml:",format:hex"`
		Array     []byte       `yaml:",format:array"`
		Fixed     [2]byte      `yaml:",format:hex"`
		NilSlice  []int        `yaml:",format:emitnull"`
		NilMap    *map[int]int `yaml:",format:emitnull"`
		EmptyMap  map[int]int  `yaml:",format:emitempty"`
	}

	structDurations struct {
		Default time.Duration
		Units   time.Duration `yaml:",format:units"`
		Sec     time.Duration `yaml:",format:sec"`   //lint:ignore ST1011 named after its format, pinned as the key
		Milli   time.Duration `yaml:",format:milli"` //lint:ignore ST1011 named after its format, pinned as the key
		Micro   time.Duration `yaml:",format:micro"`
		Nano    time.Duration `yaml:",format:nano"`
	}

	structTimes struct {
		Default   time.Time
		RFC3339   time.Time `yaml:",format:RFC3339"`
		DateOnly  time.Time `yaml:",format:DateOnly"`
		Custom    time.Time `yaml:",format:'2006/01/02 15h04'"`
		Unix      time.Time `yaml:",format:unix"`
		UnixMilli time.Time `yaml:",format:unixmilli"`
		UnixMicro time.Time `yaml:",format:unixmicro"`
		UnixNano  time.Time `yaml:",format:unixnano"`
	}

	structBadFormat struct {
		I int `yaml:",format:hex"`
	}
	structConflict struct {
		A int `yaml:"x"`
		B int `yaml:"x"`
	}
	//lint:ignore U1000 tests a struct with no exported fields
	structOnlyUnexported struct{ a, b int }

	structAll struct {
		Value   yamltext.Value
		Any     any
		Ptr     *int
		Iface   fmt.Stringer
		Text    textString
		Pointer *structAll `yaml:",omitzero"`
	}

	recursiveSlice []recursiveSlice
	recursiveMap   map[string]recursiveMap
	recursivePtr   struct{ P *recursivePtr }

	// textString implements encoding.TextMarshaler and TextUnmarshaler.
	textString struct{ s string }
	// textAppender implements encoding.TextAppender.
	textAppender struct{ s string }

	isZeroValue struct{ N int }
	isZeroPtr   struct{ N int }

	// methodsTo implements MarshalerTo and UnmarshalerFrom (as a pointer).
	methodsTo struct{ a, b string }
	// methodsBytes implements Marshaler and Unmarshaler.
	methodsBytes struct{ v string }
	// methodsBoth implements MarshalerTo and Marshaler; MarshalerTo wins.
	methodsBoth struct{}
	// methodsBad writes two values.
	methodsBad struct{}
	// methodsErr returns errors.
	methodsErr struct{}
)

func (t textString) MarshalText() ([]byte, error) { return []byte("T:" + t.s), nil }
func (t *textString) UnmarshalText(b []byte) error {
	s, ok := strings.CutPrefix(string(b), "T:")
	if !ok {
		return errors.New("missing prefix")
	}
	t.s = s
	return nil
}

func (t textAppender) AppendText(b []byte) ([]byte, error) { return append(b, "A:"+t.s...), nil }

func (v isZeroValue) IsZero() bool { return v.N <= 0 }
func (v *isZeroPtr) IsZero() bool  { return v.N <= 0 }

func (m methodsTo) MarshalYAMLTo(enc *yamltext.Encoder) error {
	return enc.WriteToken(yamltext.String(m.a + "+" + m.b))
}
func (m *methodsTo) UnmarshalYAMLFrom(dec *yamltext.Decoder) error {
	tok, err := dec.ReadToken()
	if err != nil {
		return err
	}
	m.a, m.b, _ = strings.Cut(tok.String(), "+")
	return nil
}

func (m methodsBytes) MarshalYAML() ([]byte, error) {
	return []byte("{v: " + strconv.Quote(m.v) + "}"), nil
}
func (m *methodsBytes) UnmarshalYAML(b []byte) error {
	var v struct {
		V string `yaml:"v"`
	}
	if err := Unmarshal(b, &v); err != nil {
		return err
	}
	m.v = v.V
	return nil
}

func (methodsBoth) MarshalYAMLTo(enc *yamltext.Encoder) error {
	return enc.WriteToken(yamltext.String("to"))
}
func (methodsBoth) MarshalYAML() ([]byte, error) { return []byte("bytes"), nil }

func (methodsBad) MarshalYAMLTo(enc *yamltext.Encoder) error {
	enc.WriteToken(yamltext.BeginSequence)
	return nil
}
func (*methodsBad) UnmarshalYAMLFrom(dec *yamltext.Decoder) error { return nil }

var errMethod = errors.New("method error")

func (methodsErr) MarshalYAML() ([]byte, error)  { return nil, errMethod }
func (*methodsErr) UnmarshalYAML(b []byte) error { return errMethod }

var (
	_ encoding.TextMarshaler   = textString{}
	_ encoding.TextUnmarshaler = (*textString)(nil)
	_ encoding.TextAppender    = textAppender{}
	_ MarshalerTo              = methodsTo{}
	_ UnmarshalerFrom          = (*methodsTo)(nil)
	_ Marshaler                = methodsBytes{}
	_ Unmarshaler              = (*methodsBytes)(nil)
)

// addr returns a pointer to a copy of v.
func addr[T any](v T) *T { return &v }

// errorCheck describes an expected error. It must match is (if not nil), be
// a *SemanticError if semantic is set, have the pointer ptr (if not empty)
// and a message containing contains.
type errorCheck struct {
	is       error
	semantic bool
	ptr      yamltext.Pointer
	contains string
}

// check reports an error if err does not match c, or is not nil for a nil
// c.
func (c *errorCheck) check(t *testing.T, err error) {
	t.Helper()
	if c == nil {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		return
	}
	if err == nil {
		t.Fatalf("error is nil, want %v", c.is)
	}
	if c.is != nil && !errors.Is(err, c.is) {
		t.Errorf("error = %v, want errors.Is(%v)", err, c.is)
	}
	var serr *SemanticError
	if c.semantic && !errors.As(err, &serr) {
		t.Errorf("error = %T %v, want *SemanticError", err, err)
	}
	if c.ptr != "" {
		var p yamltext.Pointer
		switch e := err.(type) {
		case *SemanticError:
			p = e.YAMLPointer
		case *yamltext.SyntacticError:
			p = e.YAMLPointer
		}
		if p != c.ptr {
			t.Errorf("error pointer = %q, want %q (error: %v)", p, c.ptr, err)
		}
	}
	if c.contains != "" && !strings.Contains(err.Error(), c.contains) {
		t.Errorf("error = %q, want substring %q", err.Error(), c.contains)
	}
}

// semanticErr returns a check for a SemanticError at ptr that matches is.
func semanticErr(is error, ptr yamltext.Pointer) *errorCheck {
	return &errorCheck{is: is, semantic: true, ptr: ptr}
}

// TestMarshal checks the output of Marshal and MarshalWrite for scalars,
// collections, structs, methods and cycles.
func TestMarshal(t *testing.T) {
	ts := time.Date(2024, 3, 9, 13, 4, 5, 120000000, time.UTC)
	tests := []struct {
		name    string
		opts    []Options
		in      any
		want    string
		wantErr *errorCheck
	}{
		// Scalars.
		{name: "Nil", in: nil, want: "null\n"},
		{name: "NilPointer", in: (*int)(nil), want: "null\n"},
		{name: "Bool/True", in: true, want: "true\n"},
		{name: "Bool/Named", in: namedBool(false), want: "false\n"},
		{name: "String", in: "hello", want: "hello\n"},
		{name: "String/Empty", in: "", want: "\"\"\n"},
		{name: "String/LooksLikeBool", in: "true", want: "\"true\"\n"},
		{name: "String/LooksLikeNumber", in: "0x1F", want: "\"0x1F\"\n"},
		{name: "String/LooksLikeNull", in: "~", want: "\"~\"\n"},
		{name: "String/Named", in: namedString("x"), want: "x\n"},
		{name: "String/Multiline", in: "a\nb\n", want: "|\n  a\n  b\n"},
		{name: "Int", in: -42, want: "-42\n"},
		{name: "Int/Min", in: int64(math.MinInt64), want: "-9223372036854775808\n"},
		{name: "Int/Named", in: namedInt64(7), want: "7\n"},
		{name: "Uint/Max", in: uint64(math.MaxUint64), want: "18446744073709551615\n"},
		{name: "Uint/Named", in: namedUint64(7), want: "7\n"},
		{name: "Float", in: 1.5, want: "1.5\n"},
		{name: "Float/Integral", in: 2.0, want: "2.0\n"},
		{name: "Float/Named", in: namedFloat64(0.25), want: "0.25\n"},
		{name: "Float32", in: float32(0.1), want: "0.1\n"},
		{name: "Float/Inf", in: math.Inf(+1), want: ".inf\n"},
		{name: "Float/NegInf", in: math.Inf(-1), want: "-.inf\n"},
		{name: "Float/NaN", in: math.NaN(), want: ".nan\n"},
		{name: "Bytes", in: []byte("hello"), want: "!!binary aGVsbG8=\n"},
		{name: "Bytes/Nil", in: []byte(nil), want: "!!binary \"\"\n"},
		{name: "Bytes/NilAsNull", opts: []Options{FormatNilSliceAsNull(true)}, in: []byte(nil), want: "null\n"},
		{name: "Bytes/Array", in: [3]byte{1, 2, 3}, want: "!!binary AQID\n"},
		{name: "Bytes/Named", in: namedBytes("hi"), want: "!!binary aGk=\n"},
		{name: "Bytes/NamedElem", in: []namedByte{1, 2}, want: "- 1\n- 2\n"},
		{name: "Complex", in: complex(1, 2), wantErr: semanticErr(nil, "")},
		{name: "Chan", in: make(chan int), wantErr: semanticErr(nil, "")},
		{name: "Func", in: map[string]any{"f": func() {}}, wantErr: semanticErr(nil, "/f")},

		// Collections.
		{name: "Slice", in: []int{1, 2}, want: "- 1\n- 2\n"},
		{name: "Slice/Nil", in: []int(nil), want: "[]\n"},
		{name: "Slice/NilAsNull", opts: []Options{FormatNilSliceAsNull(true)}, in: []int(nil), want: "null\n"},
		{name: "Slice/EmptyNotNull", opts: []Options{FormatNilSliceAsNull(true)}, in: []int{}, want: "[]\n"},
		{name: "Slice/Nested", in: [][]int{{1}, {}}, want: "- - 1\n- []\n"},
		{name: "Array", in: [2]string{"a", "b"}, want: "- a\n- b\n"},
		{name: "Array/Empty", in: [0]int{}, want: "[]\n"},
		{name: "Map", in: map[string]int{"b": 2, "a": 1, "c": 3}, opts: []Options{Deterministic(true)}, want: "a: 1\nb: 2\nc: 3\n"},
		{name: "Map/Nil", in: map[string]int(nil), want: "{}\n"},
		{name: "Map/NilAsNull", opts: []Options{FormatNilMapAsNull(true)}, in: map[string]int(nil), want: "null\n"},
		{name: "Map/IntKeys", opts: []Options{Deterministic(true)}, in: map[int]string{10: "x", -1: "y", 2: "z"}, want: "-1: y\n2: z\n10: x\n"},
		{name: "Map/UintKeys", opts: []Options{Deterministic(true)}, in: map[uint8]bool{3: true, 1: false}, want: "1: false\n3: true\n"},
		{name: "Map/FloatKeys", opts: []Options{Deterministic(true)}, in: map[float64]int{1.5: 1, -2: 2}, want: "-2.0: 2\n1.5: 1\n"},
		{name: "Map/BoolKeys", opts: []Options{Deterministic(true)}, in: map[bool]int{true: 1, false: 0}, want: "false: 0\ntrue: 1\n"},
		{name: "Map/StringKeysQuoted", opts: []Options{Deterministic(true)}, in: map[string]int{"1": 1, "true": 2}, want: "\"1\": 1\n\"true\": 2\n"},
		{name: "Map/TextKeys", opts: []Options{Deterministic(true)}, in: map[textString]int{{"b"}: 2, {"a"}: 1}, want: "T:a: 1\nT:b: 2\n"},
		{name: "Map/AddrKeys", in: map[netip.Addr]int{netip.MustParseAddr("::1"): 1}, want: "::1: 1\n"},
		{name: "Map/StructKey", in: map[structEmpty]int{{}: 1}, wantErr: semanticErr(errUnsupportedKey, "")},
		{name: "Map/AnyKeySlice", in: map[any]int{[1]int{1}: 1}, wantErr: semanticErr(errUnsupportedKey, "")},
		{name: "Map/AnyKeyStruct", in: map[any]int{structEmpty{}: 1}, wantErr: semanticErr(errUnsupportedKey, "")},
		{name: "Map/AnyKeyPointerToStruct", in: map[any]int{&structEmpty{}: 1}, wantErr: semanticErr(errUnsupportedKey, "")},
		{name: "Map/AnyKeyNested", in: map[string]any{"m": map[any]int{[1]string{"x"}: 1}}, wantErr: semanticErr(errUnsupportedKey, "/m")},
		{name: "Map/AnyKeyDeterministic", opts: []Options{Deterministic(true)}, in: map[any]int{"a": 1, [1]int{1}: 2}, wantErr: semanticErr(errUnsupportedKey, "")},
		{name: "Map/AnyKeyScalars", opts: []Options{Deterministic(true)}, in: map[any]int{"a": 1, 2: 2, true: 3, [2]byte{1, 2}: 4, nil: 5, textString{"t"}: 6},
			want: "!!binary AQI=: 4\n2: 2\nT:t: 6\na: 1\nnull: 5\ntrue: 3\n"},
		{name: "Map/PointerToSliceKey", in: map[*[]int]int{{}: 1}, wantErr: semanticErr(errUnsupportedKey, "")},
		{name: "Map/AnyValues", opts: []Options{Deterministic(true)}, in: map[string]any{"a": []any{1, "x"}, "b": map[string]any{"c": nil}}, want: "a:\n  - 1\n  - x\nb:\n  c: null\n"},
		{name: "Pointer", in: addr(addr(5)), want: "5\n"},
		{name: "Interface", in: []any{nil, 1, "s", 1.5, true, []byte("x"), int8(3)}, want: "- null\n- 1\n- s\n- 1.5\n- true\n- !!binary eA==\n- 3\n"},
		{name: "Value", in: yamltext.Value("{a: [1, 2]}"), want: "a:\n  - 1\n  - 2\n"},
		{name: "Value/Empty", in: yamltext.Value(nil), want: "null\n"},
		{name: "Value/Invalid", in: struct{ V yamltext.Value }{yamltext.Value("[")}, wantErr: semanticErr(nil, "/V")},

		// Structs.
		{name: "Struct/Empty", in: structEmpty{}, want: "{}\n"},
		{name: "Struct/Scalars", in: structScalars{true, "s", -1, 8, 2, 16, 1.25, 0.5}, want: "Bool: true\nString: s\nInt: -1\nInt8: 8\nUint: 2\nUint16: 16\nFloat: 1.25\nFloat3: 0.5\n"},
		{name: "Struct/Tags", in: structTags{Renamed: "r", Quoted: "q", Dash: "d", Ignored: "i"}, want: "renamed: r\na,b: q\n-: d\n"},
		{name: "Struct/Omit", in: structOmit{EmptyInner: structEmpty{}}, want: "EmptyBool: false\nEmptyText: \"T:\"\nKept: 0\n"},
		{name: "Struct/OmitEmptyNonEmpty", in: structOmit{EmptyBool: false, EmptyStr: "x", EmptyPtr: addr(""), EmptyIface: 0, EmptyText: textString{"x"}}, want: "EmptyStr: x\nEmptyIface: 0\nEmptyBool: false\nEmptyText: T:x\nKept: 0\n"},
		{name: "Struct/OmitEmptyPtrToEmpty", in: struct {
			P *string `yaml:",omitempty"`
			S *[]int  `yaml:",omitempty"`
		}{addr(""), addr([]int{})}, want: "{}\n"},
		{name: "Struct/OmitEmptyValueNull", in: struct {
			V yamltext.Value `yaml:",omitempty"`
		}{yamltext.Value("null")}, want: "{}\n"},
		{name: "Struct/OmitZeroOption", opts: []Options{OmitZeroStructFields(true)}, in: structScalars{Int: 1}, want: "Int: 1\n"},
		{name: "Struct/IsZero", in: []structIsZero{{V: isZeroValue{-1}, P: &isZeroPtr{0}}, {V: isZeroValue{1}, P: &isZeroPtr{1}}}, want: "- {}\n- V:\n    N: 1\n  P:\n    N: 1\n"},
		{name: "Struct/Nested", in: structNested{"a", []structNested{{Name: "b"}}}, want: "Name: a\nChildren:\n  - Name: b\n"},
		{name: "Struct/Inlined", in: structInlined{A: 1, structInlinedEmbedded: structInlinedEmbedded{B: 2, C: 3}, Named: structInlinedNamed{C: 4, D: 5}}, want: "A: 1\nB: 2\nD: 5\n"},
		{name: "Struct/InlinedNilPointer", in: structInlinedPointer{A: 1}, want: "A: 1\n"},
		{name: "Struct/InlinedPointer", in: structInlinedPointer{A: 1, structInlinedEmbedded: &structInlinedEmbedded{B: 2}}, want: "A: 1\nB: 2\nC: 0\n"},
		{name: "Struct/Dominant", in: structDominant{structInlinedEmbedded{B: 1, C: 2}, "x"}, want: "C: 2\nB: x\n"},
		{name: "Struct/UnknownMap", opts: []Options{Deterministic(true)}, in: structUnknownMap{A: 1, Unknown: map[string]any{"z": 1, "y": []any{}}}, want: "A: 1\ny: []\nz: 1\n"},
		{name: "Struct/UnknownValue", in: structUnknownValue{A: 1, Unknown: yamltext.Value("{x: 1, y: [a]}")}, want: "A: 1\nx: 1\ny:\n  - a\n"},
		{name: "Struct/UnknownValueFlowOption", opts: []Options{yamltext.FlowStyle(true)}, in: structUnknownValue{A: 1, Unknown: yamltext.Value("{x: 1, y: [a]}")}, want: "{A: 1, x: 1, y: [a]}\n"},
		{name: "Struct/UnknownValueBlockInput", in: structUnknownValue{Unknown: yamltext.Value("x:\n  - {a: b}\n")}, want: "A: 0\nx:\n  - a: b\n"},
		{name: "Struct/UnknownValueNotMapping", in: structUnknownValue{Unknown: yamltext.Value("[1]")}, wantErr: semanticErr(errInlinedNotMapping, "")},
		{name: "Struct/UnknownDuplicate", in: structUnknownMap{A: 1, Unknown: map[string]any{"A": 2}}, wantErr: &errorCheck{is: yamltext.ErrDuplicateKey}},
		{name: "Struct/Formats", in: structFormats{
			Base64: []byte{0xff}, Base64URL: []byte{0xff, 0xfe}, Base32: []byte("a"), Base32Hex: []byte("a"),
			Hex: []byte{0xab}, Array: []byte{1, 2}, Fixed: [2]byte{1, 2},
		}, want: "Base64: !!binary /w==\nBase64URL: __4=\nBase32: ME======\nBase32Hex: C4======\nHex: ab\nArray:\n  - 1\n  - 2\nFixed: \"0102\"\nNilSlice: null\nNilMap: null\nEmptyMap: {}\n"},
		{name: "Struct/FormatEmitEmpty", opts: []Options{FormatNilMapAsNull(true)}, in: structFormats{}, want: "Base64: !!binary \"\"\nBase64URL: \"\"\nBase32: \"\"\nBase32Hex: \"\"\nHex: \"\"\nArray: []\nFixed: \"0000\"\nNilSlice: null\nNilMap: null\nEmptyMap: {}\n"},
		{name: "Struct/BadFormat", in: structBadFormat{}, wantErr: semanticErr(nil, "/I")},
		{name: "Struct/Conflict", in: structConflict{}, wantErr: semanticErr(nil, "")},
		{name: "Struct/OnlyUnexported", in: structOnlyUnexported{}, wantErr: semanticErr(errNoExportedFields, "")},
		{name: "Struct/All", in: structAll{Value: yamltext.Value("[1]"), Any: map[string]any{"k": "v"}, Ptr: addr(3), Iface: netip.MustParseAddr("127.0.0.1"), Text: textString{"t"}},
			want: "Value:\n  - 1\nAny:\n  k: v\nPtr: 3\nIface: 127.0.0.1\nText: T:t\n"},

		// Methods.
		{name: "Method/TextMarshaler", in: textString{"x"}, want: "T:x\n"},
		{name: "Method/TextAppender", in: textAppender{"x"}, want: "A:x\n"},
		{name: "Method/MarshalerTo", in: methodsTo{"a", "b"}, want: "a+b\n"},
		{name: "Method/MarshalerToPointer", in: &methodsTo{"a", "b"}, want: "a+b\n"},
		{name: "Method/Marshaler", in: methodsBytes{"x"}, want: "v: \"x\"\n"},
		{name: "Method/MarshalerInSequence", in: []methodsBytes{{"x"}}, want: "- v: \"x\"\n"},
		{name: "Method/Precedence", in: methodsBoth{}, want: "to\n"},
		{name: "Method/NonSingular", in: methodsBad{}, wantErr: semanticErr(errNonSingularValue, "")},
		{name: "Method/Error", in: []methodsErr{{}}, wantErr: semanticErr(errMethod, "/0")},
		{name: "Method/Duration", in: 90 * time.Minute, want: "1h30m0s\n"},
		{name: "Method/Time", in: ts, want: "2024-03-09T13:04:05.12Z\n"},
		{name: "Method/TimeYearRange", in: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC), wantErr: semanticErr(errTimeYearRange, "")},
		{name: "Durations", in: structDurations{time.Second, time.Minute, 1500 * time.Millisecond, -2 * time.Millisecond, 3 * time.Microsecond, 4},
			want: "Default: 1s\nUnits: 1m0s\nSec: 1.5\nMilli: -2\nMicro: 3\nNano: 4\n"},
		{name: "Times", in: structTimes{ts, ts, ts, ts, ts, ts, ts, time.Unix(-1, 5e8)},
			want: "Default: 2024-03-09T13:04:05.12Z\nRFC3339: 2024-03-09T13:04:05Z\nDateOnly: 2024-03-09\nCustom: 2024/03/09 13h04\nUnix: 1709989445.12\nUnixMilli: 1709989445120\nUnixMicro: 1709989445120000\nUnixNano: -500000000\n"},

		// Cycles.
		{name: "Cycle/Slice", in: func() any { s := make(recursiveSlice, 1); s[0] = s; return s }(), wantErr: semanticErr(internal.ErrCycle, "")},
		{name: "Cycle/Map", in: func() any { m := recursiveMap{}; m["k"] = m; return m }(), wantErr: semanticErr(internal.ErrCycle, "")},
		{name: "Cycle/Pointer", in: func() any { p := &recursivePtr{}; p.P = p; return p }(), wantErr: semanticErr(internal.ErrCycle, "")},
		{name: "Cycle/Any", in: func() any { m := map[string]any{}; m["k"] = m; return m }(), wantErr: semanticErr(internal.ErrCycle, "")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Marshal(tt.in, tt.opts...)
			if tt.wantErr != nil {
				tt.wantErr.check(t, err)
				return
			}
			if err != nil {
				t.Fatalf("Marshal error: %v", err)
			}
			if string(got) != tt.want {
				t.Errorf("Marshal:\ngot  %q\nwant %q", got, tt.want)
			}

			// MarshalWrite must produce identical output.
			var buf bytes.Buffer
			if err := MarshalWrite(&buf, tt.in, tt.opts...); err != nil {
				t.Fatalf("MarshalWrite error: %v", err)
			}
			if buf.String() != tt.want {
				t.Errorf("MarshalWrite:\ngot  %q\nwant %q", buf.String(), tt.want)
			}
		})
	}
}

// TestMarshalEncodeDocuments checks that repeated MarshalEncode calls write
// separate documents, and that options passed to a call apply to it only.
func TestMarshalEncodeDocuments(t *testing.T) {
	var buf bytes.Buffer
	enc := yamltext.NewEncoder(&buf)
	for _, v := range []any{map[string]int{"a": 1}, []int{2}, "three"} {
		if err := MarshalEncode(enc, v); err != nil {
			t.Fatal(err)
		}
	}
	want := "a: 1\n---\n- 2\n--- three\n"
	if buf.String() != want {
		t.Errorf("got %q, want %q", buf.String(), want)
	}

	// Options passed to MarshalEncode apply only for that call.
	buf.Reset()
	enc = yamltext.NewEncoder(&buf, FormatNilSliceAsNull(true))
	if err := MarshalEncode(enc, []int(nil), FormatNilSliceAsNull(false)); err != nil {
		t.Fatal(err)
	}
	if err := MarshalEncode(enc, []int(nil)); err != nil {
		t.Fatal(err)
	}
	if want := "[]\n--- null\n"; buf.String() != want {
		t.Errorf("got %q, want %q", buf.String(), want)
	}
}

// TestMarshalWriteError checks that MarshalWrite reports an error of its
// io.Writer.
func TestMarshalWriteError(t *testing.T) {
	err := MarshalWrite(failWriter{}, strings.Repeat("x", 1<<20))
	if err == nil {
		t.Fatal("expected error")
	}
}

// failWriter fails every write.
type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

type recursiveOmitEmpty struct {
	Next *recursiveOmitEmpty `yaml:",omitempty"`
	V    any                 `yaml:",omitempty"`
}

// TestMarshalCycleThroughOmitEmpty checks that cycles through omitempty
// pointer and interface fields are errors, and non-cyclic values marshal.
func TestMarshalCycleThroughOmitEmpty(t *testing.T) {
	p := &recursiveOmitEmpty{}
	p.Next = p
	_, err := Marshal(p)
	semanticErr(internal.ErrCycle, "").check(t, err)

	q := &recursiveOmitEmpty{}
	q.V = q
	_, err = Marshal(q)
	semanticErr(internal.ErrCycle, "").check(t, err)

	// Non-cyclic values are unaffected.
	b, err := Marshal(&recursiveOmitEmpty{Next: &recursiveOmitEmpty{V: 1}})
	if err != nil || string(b) != "Next:\n  V: 1\n" {
		t.Errorf("Marshal = %q, %v", b, err)
	}
}

// selfPointer is a pointer type whose element is itself.
type selfPointer *selfPointer

// TestMarshalOmitEmptyRecursivePointer checks that omitempty handles a
// recursive pointer type, whose emptiness is unknown when it is not nil.
func TestMarshalOmitEmptyRecursivePointer(t *testing.T) {
	type s struct {
		P selfPointer `yaml:",omitempty"`
		Q **string    `yaml:",omitempty"`
	}
	empty := ""
	b, err := Marshal(s{P: new(selfPointer), Q: addr(&empty)})
	if err != nil || string(b) != "{}\n" {
		t.Errorf("Marshal = %q, %v; want {}", b, err)
	}
	x := "x"
	b, err = Marshal(s{Q: addr(&x)})
	if err != nil || string(b) != "Q: x\n" {
		t.Errorf("Marshal = %q, %v; want Q: x", b, err)
	}
	isEmpty := makeIsEmpty(reflect.TypeFor[selfPointer]())
	v := newAddressableValue(reflect.TypeFor[selfPointer]())
	if empty, known := isEmpty(v); !empty || !known {
		t.Errorf("isEmpty(nil) = %v, %v; want true, true", empty, known)
	}
	p := new(selfPointer)
	*p = new(selfPointer)
	v.Set(reflect.ValueOf(p))
	if _, known := isEmpty(v); known {
		t.Errorf("isEmpty(non-nil) is known, want unknown for a recursive pointer type")
	}
}

// TestMarshalIndirectCycle checks cycles made only of pointers and
// interfaces, which never deepen the encoder.
func TestMarshalIndirectCycle(t *testing.T) {
	p := new(selfPointer)
	*p = p
	var x any
	x = &x
	var a, b any
	a, b = &b, &a
	for _, in := range []any{p, x, a} {
		enc := yamltext.NewEncoder(io.Discard)
		err := MarshalEncode(enc, in)
		semanticErr(internal.ErrCycle, "").check(t, err)
		if n := *export.EncoderIndirect(enc); n != 0 {
			t.Errorf("%T: indirect count after the error = %d, want 0", in, n)
		}
	}

	// Long chains that are not cycles still marshal.
	var q selfPointer
	for range 3 * startDetectingCyclesAfter {
		next := new(selfPointer)
		*next = q
		q = next
	}
	var y any = 1
	for range 3 * startDetectingCyclesAfter {
		prev := y
		y = &prev
	}
	for _, tt := range []struct {
		in   any
		want string
	}{{q, "null\n"}, {y, "1\n"}} {
		var out bytes.Buffer
		enc := yamltext.NewEncoder(&out)
		if err := MarshalEncode(enc, tt.in); err != nil || out.String() != tt.want {
			t.Errorf("%T chain: Marshal = %q, %v; want %q", tt.in, out.String(), err, tt.want)
		}
		if n := *export.EncoderIndirect(enc); n != 0 {
			t.Errorf("%T chain: indirect count = %d, want 0", tt.in, n)
		}
	}
}

// emptyMarshaler marshals as the given YAML text.
type emptyMarshaler string

func (m emptyMarshaler) MarshalYAML() ([]byte, error) { return []byte(m), nil }

// emptyMarshalerTo writes the given tokens.
type emptyMarshalerTo []yamltext.Token

func (m emptyMarshalerTo) MarshalYAMLTo(enc *yamltext.Encoder) error {
	for _, tok := range m {
		if err := enc.WriteToken(tok); err != nil {
			return err
		}
	}
	return nil
}

// TestMarshalOmitEmptySlowPath checks that omitempty fields whose emptiness
// needs marshaling are written or omitted correctly, in block and flow
// style and with MarshalWrite.
func TestMarshalOmitEmptySlowPath(t *testing.T) {
	type inner struct {
		A string `yaml:",omitempty"`
	}
	type outer struct {
		First   int
		Ptr     *inner           `yaml:",omitempty"`
		Struct  inner            `yaml:",omitempty"`
		Iface   any              `yaml:",omitempty"`
		Method  emptyMarshaler   `yaml:",omitempty"`
		MethodT emptyMarshalerTo `yaml:",omitempty"`
		Last    int
	}
	tests := []struct {
		name string
		in   outer
		want string
	}{
		{"AllEmpty", outer{Ptr: &inner{}, Iface: map[string]any{}, Method: "null", MethodT: emptyMarshalerTo{yamltext.String("")}},
			"First: 0\nLast: 0\n"},
		{"EmptyForms", outer{Iface: []int{}, Method: "''", MethodT: emptyMarshalerTo{yamltext.BeginSequence, yamltext.EndSequence}},
			"First: 0\nLast: 0\n"},
		{"TaggedEmpty", outer{Iface: []byte{}, Method: "!!null ~", MethodT: emptyMarshalerTo{yamltext.String("").WithTag("!x").WithAnchor("a")}},
			"First: 0\nLast: 0\n"},
		{"TaggedNotEmpty", outer{Method: "!!str null", MethodT: emptyMarshalerTo{yamltext.String("null")}},
			"First: 0\nMethod: !!str null\nMethodT: \"null\"\nLast: 0\n"},
		{"NotEmpty", outer{Ptr: &inner{"x"}, Struct: inner{"y"}, Iface: 0, Method: "[1]", MethodT: emptyMarshalerTo{yamltext.Int(0)}},
			"First: 0\nPtr:\n  A: x\nStruct:\n  A: y\nIface: 0\nMethod:\n  - 1\nMethodT: 0\nLast: 0\n"},
		{"Nested", outer{Iface: outer{Ptr: &inner{}, Method: "{}", MethodT: emptyMarshalerTo{yamltext.Null}}, Method: "~", MethodT: emptyMarshalerTo{yamltext.Null}}, "First: 0\nIface:\n  First: 0\n  Last: 0\nLast: 0\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, opts := range [][]Options{nil, {yamltext.FlowStyle(true)}} {
				got, err := Marshal(&tt.in, opts...)
				if err != nil {
					t.Fatal(err)
				}
				want := tt.want
				if opts != nil {
					// Compare the flow output by its meaning.
					var g, w any
					if err := Unmarshal(got, &g); err != nil {
						t.Fatalf("invalid output %q: %v", got, err)
					}
					Unmarshal([]byte(tt.want), &w)
					if !equalValues(g, w) {
						t.Errorf("flow: got %q, want equivalent of %q", got, want)
					}
					continue
				}
				if string(got) != want {
					t.Errorf("got %q, want %q", got, want)
				}
				var buf bytes.Buffer
				if err := MarshalWrite(&buf, &tt.in); err != nil || buf.String() != want {
					t.Errorf("MarshalWrite = %q, %v", buf.String(), err)
				}
			}
		})
	}
}

// TestMarshalOmitEmptyRollbackState checks that removing an empty field
// leaves the Encoder consistent: for later duplicate key checks, in large
// mappings, for long keys, and when streaming.
func TestMarshalOmitEmptyRollbackState(t *testing.T) {
	// The key of an omitted field does not duplicate an unknown key written
	// later.
	type withUnknown struct {
		X       *structEmpty   `yaml:"x,omitempty"`
		Unknown map[string]int `yaml:",unknown"`
	}
	b, err := Marshal(withUnknown{X: &structEmpty{}, Unknown: map[string]int{"x": 1}})
	if err != nil || string(b) != "x: 1\n" {
		t.Errorf("Marshal = %q, %v", b, err)
	}

	// Large mappings use a hash table for duplicate detection.
	fields := make([]reflect.StructField, 40)
	for i := range fields {
		fields[i] = reflect.StructField{Name: "F" + strconv.Itoa(i), Type: reflect.TypeFor[any](), Tag: `yaml:",omitempty"`}
	}
	typ := reflect.StructOf(append(fields, reflect.StructField{Name: "Unknown", Type: reflect.TypeFor[map[string]int](), Tag: `yaml:",unknown"`}))
	v := reflect.New(typ).Elem()
	var want strings.Builder
	for i := range 40 {
		if i%3 == 0 {
			v.Field(i).Set(reflect.ValueOf(i))
			fmt.Fprintf(&want, "F%d: %d\n", i, i)
		} else {
			v.Field(i).Set(reflect.ValueOf(map[string]any{}))
		}
	}
	v.Field(40).Set(reflect.ValueOf(map[string]int{"F1": 1}))
	want.WriteString("F1: 1\n")
	b, err = Marshal(v.Interface())
	if err != nil || string(b) != want.String() {
		t.Errorf("Marshal = %q, %v\nwant %q", b, err, want.String())
	}

	// A long key is written with the explicit "? " indicator.
	long := strings.Repeat("k", 2000)
	typ = reflect.StructOf([]reflect.StructField{
		{Name: "A", Type: reflect.TypeFor[any](), Tag: reflect.StructTag(`yaml:"` + long + `,omitempty"`)},
		{Name: "B", Type: reflect.TypeFor[any](), Tag: reflect.StructTag(`yaml:"` + long + `b,omitempty"`)},
	})
	v = reflect.New(typ).Elem()
	v.Field(0).Set(reflect.ValueOf([]any{}))
	v.Field(1).Set(reflect.ValueOf(1))
	b, err = Marshal(v.Interface())
	var m map[string]int
	if err != nil || Unmarshal(b, &m) != nil || len(m) != 1 || m[long+"b"] != 1 {
		t.Errorf("Marshal = %.40q..., %v; decoded %d entries", b, err, len(m))
	}

	// Streaming output larger than the flush threshold.
	type item struct {
		S string       `yaml:"s"`
		P *structEmpty `yaml:"p,omitempty"`
	}
	items := make([]item, 5000)
	for i := range items {
		items[i] = item{S: strings.Repeat("x", 20), P: &structEmpty{}}
	}
	var buf bytes.Buffer
	if err := MarshalWrite(&buf, items); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "p:") {
		t.Error("empty field was not omitted in streaming mode")
	}
	b, _ = Marshal(items)
	if buf.String() != string(b) {
		t.Error("MarshalWrite and Marshal differ")
	}
	buf.Reset()
	if err := MarshalWrite(writerOnly{&buf}, items); err != nil || buf.String() != string(b) {
		t.Errorf("MarshalWrite to a plain io.Writer differs: %v", err)
	}
}

// writerOnly hides the bytes.Buffer methods from the Encoder.
type writerOnly struct{ io.Writer }

// TestMarshalAllocs checks that Marshal allocates only its result and
// MarshalWrite nothing, once pools are warm.
func TestMarshalAllocs(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("allocation counts are not stable")
	}
	type entry struct {
		Name   string            `yaml:"name"`
		Labels map[string]string `yaml:"labels"`
		Ports  map[int]uint16    `yaml:"ports"`
		Tags   []string          `yaml:"tags"`
		Any    any               `yaml:"any"`
	}
	var large []entry
	for i := range 2000 {
		large = append(large, entry{
			Name:   "entry-" + strconv.Itoa(i),
			Labels: map[string]string{"a": "1", "b": "2"},
			Ports:  map[int]uint16{80: 8080, 443: 8443},
			Tags:   []string{"x", "y"},
			Any:    map[string]any{"k": []any{int64(1), "v"}},
		})
	}
	small := large[:3]
	// An IsZero method with a value receiver is called without boxing the
	// value.
	type omitZero struct {
		When time.Time `yaml:"when,omitzero"`
		N    int       `yaml:"n"`
	}
	omitZeros := []omitZero{{N: 1}, {N: 3}}
	// A time is formatted in a pooled buffer.
	times := []omitZero{{When: time.Date(2026, 12, 10, 8, 30, 0, 5, time.UTC), N: 1}, {When: time.Unix(0, 0).UTC()}}
	// Garbage collection empties the pools, which would make the counts
	// vary.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	for _, tt := range []struct {
		name string
		in   any
		opts []Options
	}{
		{"Small", &small, nil},
		{"Large", &large, nil},
		{"LargeDeterministic", &large, []Options{Deterministic(true)}},
		{"NonPointer", small, nil},
		{"OmitZero", &omitZeros, nil},
		{"Time", &times, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Marshal(tt.in, tt.opts...); err != nil {
				t.Fatal(err)
			}
			allocs := testing.AllocsPerRun(5, func() { Marshal(tt.in, tt.opts...) })
			want := 1.0 // the returned copy of the output
			if allocs > want {
				t.Errorf("Marshal allocated %v times, want at most %v", allocs, want)
			}
		})
	}
	t.Run("MarshalWrite", func(t *testing.T) {
		var buf bytes.Buffer
		var w io.Writer = writerOnly{&buf}
		allocs := testing.AllocsPerRun(5, func() { buf.Reset(); MarshalWrite(w, &large) })
		if allocs > 0 {
			t.Errorf("MarshalWrite allocated %v times, want 0", allocs)
		}
	})
}

// TestMarshalFallbackConflict checks that a key of an unknown field that
// matches a written field under the case rules in effect is a duplicate,
// and that omitted fields do not count.
func TestMarshalFallbackConflict(t *testing.T) {
	type mapFallback struct {
		Name string
		Rest map[string]any `yaml:",unknown"`
	}
	type valueFallback struct {
		Name string
		Rest yamltext.Value `yaml:",unknown"`
	}
	type nocaseField struct {
		Name string         `yaml:",nocase"`
		Rest map[string]any `yaml:",unknown"`
	}
	type strictField struct {
		Name string         `yaml:",strictcase"`
		Rest map[string]any `yaml:",unknown"`
	}
	type omittedField struct {
		Name string         `yaml:",omitempty"`
		Rest map[string]any `yaml:",unknown"`
	}
	type omittedSlowField struct {
		Name yamltext.Value `yaml:",omitempty"`
		Rest map[string]any `yaml:",unknown"`
	}
	nocase := MatchCaseInsensitiveKeys(true)
	dup := &errorCheck{is: yamltext.ErrDuplicateKey, semantic: true, ptr: "/name"}
	tests := []struct {
		name    string
		opts    []Options
		in      any
		want    string
		wantErr *errorCheck
	}{
		{name: "Map", opts: []Options{nocase}, in: mapFallback{Name: "x", Rest: map[string]any{"name": 1}}, wantErr: dup},
		{name: "MapSeparators", opts: []Options{nocase}, in: mapFallback{Name: "x", Rest: map[string]any{"n_a-me": 1}}, wantErr: &errorCheck{is: yamltext.ErrDuplicateKey, semantic: true, ptr: "/n_a-me"}},
		{name: "MapCaseSensitive", in: mapFallback{Name: "x", Rest: map[string]any{"name": 1}}, want: "Name: x\nname: 1\n"},
		{name: "MapAllowDuplicates", opts: []Options{nocase, yamltext.AllowDuplicateKeys(true)}, in: mapFallback{Name: "x", Rest: map[string]any{"name": 1}}, want: "Name: x\nname: 1\n"},
		{name: "MapDeterministic", opts: []Options{nocase, Deterministic(true)}, in: mapFallback{Name: "x", Rest: map[string]any{"a": 0, "name": 1}}, wantErr: dup},
		{name: "Value", opts: []Options{nocase}, in: valueFallback{Name: "x", Rest: yamltext.Value("{a: 0, name: 1}")}, wantErr: dup},
		{name: "ValueCaseSensitive", in: valueFallback{Name: "x", Rest: yamltext.Value("{a: 0, name: 1}")}, want: "Name: x\na: 0\nname: 1\n"},
		{name: "NocaseField", in: nocaseField{Name: "x", Rest: map[string]any{"name": 1}}, wantErr: dup},
		{name: "StrictcaseField", opts: []Options{nocase}, in: strictField{Name: "x", Rest: map[string]any{"name": 1}}, want: "Name: x\nname: 1\n"},
		{name: "OmittedField", opts: []Options{nocase}, in: omittedField{Rest: map[string]any{"name": 1}}, want: "name: 1\n"},
		{name: "OmittedFieldTwoMatches", opts: []Options{nocase, Deterministic(true)}, in: omittedField{Rest: map[string]any{"NAME": 1, "name": 2}}, wantErr: dup},
		{name: "RolledBackField", opts: []Options{nocase}, in: omittedSlowField{Name: yamltext.Value("null"), Rest: map[string]any{"name": 1}}, want: "name: 1\n"},
		{name: "WrittenSlowField", opts: []Options{nocase}, in: omittedSlowField{Name: yamltext.Value("x"), Rest: map[string]any{"name": 1}}, wantErr: dup},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Marshal(tt.in, tt.opts...)
			if tt.wantErr != nil {
				tt.wantErr.check(t, err)
				if err != nil && !strings.Contains(err.Error(), "duplicate mapping key") {
					t.Errorf("error = %q, want it to mention a duplicate mapping key", err)
				}
				return
			}
			if err != nil || string(got) != tt.want {
				t.Errorf("Marshal = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}
