// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yaml

import (
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"testing"

	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

var errNegative = fmt.Errorf("negative: %w", errors.ErrUnsupported)

type (
	// fallDefault falls through to the default representation (a
	// mapping) for negative numbers.
	fallDefault struct{ N int }
	// fallText falls through to its text methods for negative numbers.
	fallText struct{ N int }
	// fallBytes falls through to MarshalYAML and UnmarshalYAML for
	// negative numbers.
	fallBytes struct{ N int }
	// fallAfterIO returns errors.ErrUnsupported after writing or reading.
	fallAfterIO struct{ N int }
	// unsupportedMethods returns errors.ErrUnsupported from methods that
	// cannot fall through.
	unsupportedMethods struct{}
	// unsupportedText returns errors.ErrUnsupported from text methods.
	unsupportedText struct{}
	// unsupportedAppender returns errors.ErrUnsupported from AppendText.
	unsupportedAppender struct{}
)

func (f fallDefault) MarshalYAMLTo(enc *yamltext.Encoder) error {
	if f.N < 0 {
		return errNegative
	}
	return enc.WriteToken(yamltext.Int(int64(f.N)))
}

func (f *fallDefault) UnmarshalYAMLFrom(dec *yamltext.Decoder) error {
	if dec.PeekKind() != yamltext.KindNumber {
		return errors.ErrUnsupported
	}
	tok, err := dec.ReadToken()
	if err != nil {
		return err
	}
	n, err := tok.Int()
	f.N = int(n)
	return err
}

func (f fallText) MarshalYAMLTo(enc *yamltext.Encoder) error {
	return fallDefault(f).MarshalYAMLTo(enc)
}
func (f *fallText) UnmarshalYAMLFrom(dec *yamltext.Decoder) error {
	return (*fallDefault)(f).UnmarshalYAMLFrom(dec)
}
func (f fallText) MarshalText() ([]byte, error) { return []byte("text" + strconv.Itoa(f.N)), nil }
func (f *fallText) UnmarshalText(b []byte) error {
	n, err := strconv.Atoi(strings.TrimPrefix(string(b), "text"))
	f.N = n
	return err
}

func (f fallBytes) MarshalYAMLTo(enc *yamltext.Encoder) error {
	return fallDefault(f).MarshalYAMLTo(enc)
}
func (f *fallBytes) UnmarshalYAMLFrom(dec *yamltext.Decoder) error {
	return (*fallDefault)(f).UnmarshalYAMLFrom(dec)
}
func (f fallBytes) MarshalYAML() ([]byte, error) {
	return []byte("bytes" + strconv.Itoa(f.N)), nil
}
func (f *fallBytes) UnmarshalYAML(b []byte) error {
	var v []any
	if err := Unmarshal(b, &v); err != nil {
		return err
	}
	f.N = len(v)
	return nil
}

func (f fallAfterIO) MarshalYAMLTo(enc *yamltext.Encoder) error {
	if f.N == 0 {
		enc.WriteToken(yamltext.Int(0))
	} else {
		enc.WriteToken(yamltext.BeginSequence)
	}
	return errors.ErrUnsupported
}

func (f *fallAfterIO) UnmarshalYAMLFrom(dec *yamltext.Decoder) error {
	dec.ReadToken()
	return errors.ErrUnsupported
}

func (unsupportedMethods) MarshalYAML() ([]byte, error)  { return nil, errors.ErrUnsupported }
func (*unsupportedMethods) UnmarshalYAML(b []byte) error { return errNegative }

func (unsupportedText) MarshalText() ([]byte, error)  { return nil, errors.ErrUnsupported }
func (*unsupportedText) UnmarshalText(b []byte) error { return errors.ErrUnsupported }

func (unsupportedAppender) AppendText(b []byte) ([]byte, error) { return nil, errors.ErrUnsupported }

// TestMethodsFallThrough checks that MarshalYAMLTo and UnmarshalYAMLFrom fall
// through to the next applicable rule when they return
// errors.ErrUnsupported untouched, and that other methods may not.
func TestMethodsFallThrough(t *testing.T) {
	marshalTests := []struct {
		name    string
		in      any
		want    string
		wantErr *errorCheck
	}{
		{name: "Handled", in: fallDefault{5}, want: "5\n"},
		{name: "ToDefault", in: fallDefault{-1}, want: "N: -1\n"},
		{name: "ToText", in: []fallText{{1}, {-2}}, want: "- 1\n- text-2\n"},
		{name: "ToMarshaler", in: map[string]fallBytes{"a": {-1}}, want: "a: bytes-1\n"},
		{name: "ToDefaultPointer", in: &fallDefault{-1}, want: "N: -1\n"},
		{name: "MapKey", in: map[fallText]int{{-3}: 1}, want: "text-3: 1\n"},
		{name: "AfterWrite", in: []fallAfterIO{{0}}, wantErr: &errorCheck{is: errUnsupportedMutation, semantic: true, ptr: "/0"}},
		{name: "AfterBegin", in: fallAfterIO{1}, wantErr: &errorCheck{is: errUnsupportedMutation, semantic: true}},
		{name: "Marshaler", in: unsupportedMethods{}, wantErr: &errorCheck{semantic: true, contains: "MarshalYAML method may not return errors.ErrUnsupported"}},
		{name: "TextMarshaler", in: unsupportedText{}, wantErr: &errorCheck{semantic: true, contains: "MarshalText method may not return errors.ErrUnsupported"}},
		{name: "TextAppender", in: unsupportedAppender{}, wantErr: &errorCheck{semantic: true, contains: "AppendText method may not return errors.ErrUnsupported"}},
	}
	for _, tt := range marshalTests {
		t.Run("Marshal/"+tt.name, func(t *testing.T) {
			got, err := Marshal(tt.in)
			if tt.wantErr != nil {
				tt.wantErr.check(t, err)
				if errors.Is(err, errors.ErrUnsupported) {
					t.Errorf("error %v matches errors.ErrUnsupported", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}

	unmarshalTests := []struct {
		name    string
		in      string
		inVal   any
		want    any
		wantErr *errorCheck
	}{
		{name: "Handled", in: "5", inVal: new(fallDefault), want: fallDefault{5}},
		{name: "ToDefault", in: "N: 7", inVal: new(fallDefault), want: fallDefault{7}},
		{name: "ToText", in: "[1, text-2]", inVal: new([]fallText), want: []fallText{{1}, {-2}}},
		{name: "ToUnmarshaler", in: "a: [x, y, z]", inVal: new(map[string]fallBytes), want: map[string]fallBytes{"a": {3}}},
		{name: "MapKey", in: "text4: 1", inVal: new(map[fallText]int), want: map[fallText]int{{4}: 1}},
		{name: "AfterRead", in: "[1]", inVal: new([]fallAfterIO), wantErr: &errorCheck{is: errUnsupportedMutation, semantic: true, ptr: "/0"}},
		{name: "Unmarshaler", in: "x", inVal: new(unsupportedMethods), wantErr: &errorCheck{semantic: true, contains: "UnmarshalYAML method may not return errors.ErrUnsupported"}},
		{name: "TextUnmarshaler", in: "x", inVal: new(unsupportedText), wantErr: &errorCheck{semantic: true, contains: "UnmarshalText method may not return errors.ErrUnsupported"}},
	}
	for _, tt := range unmarshalTests {
		t.Run("Unmarshal/"+tt.name, func(t *testing.T) {
			v := clonePointer(tt.inVal)
			err := Unmarshal([]byte(tt.in), v.Interface())
			if tt.wantErr != nil {
				tt.wantErr.check(t, err)
				if errors.Is(err, errors.ErrUnsupported) {
					t.Errorf("error %v matches errors.ErrUnsupported", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := v.Elem().Interface(); !equalValues(got, tt.want) {
				t.Errorf("got %#v, want %#v", got, tt.want)
			}
		})
	}
}

type (
	// v3Marshaler has go-yaml v3 style methods.
	v3Marshaler struct{ S string }
	// v3Unmarshaler has a go-yaml v2 style unmarshal method only.
	v3Unmarshaler struct{ S string }
	// v3WithTo has a v3 MarshalYAML method and a correct MarshalYAMLTo
	// that falls through for an empty S.
	v3WithTo struct{ S string }
	// otherTo has MarshalYAMLTo and UnmarshalYAMLFrom methods with
	// other signatures.
	otherTo struct{ S string }
	// v3Text has a v3 MarshalYAML method and text methods.
	v3Text struct{ S string }
	// v3String is a string kind with a v3 MarshalYAML method.
	v3String string
)

func (v v3Marshaler) MarshalYAML() (any, error)                        { return v.S, nil }
func (v *v3Marshaler) UnmarshalYAML(func(any) error) error             { return nil }
func (v *v3Unmarshaler) UnmarshalYAML(unmarshal func(any) error) error { return nil }
func (v v3WithTo) MarshalYAML() (any, error)                           { return v.S, nil }
func (v v3WithTo) MarshalYAMLTo(enc *yamltext.Encoder) error {
	if v.S == "" {
		return errors.ErrUnsupported
	}
	return enc.WriteToken(yamltext.String("to:" + v.S))
}
func (otherTo) MarshalYAMLTo(enc any) error                   { return nil }
func (*otherTo) UnmarshalYAMLFrom(dec any, opts ...any) error { return nil }
func (v v3Text) MarshalYAML() (any, error)                    { return v.S, nil }
func (v v3Text) MarshalText() ([]byte, error)                 { return []byte(v.S), nil }
func (v v3String) MarshalYAML() (any, error)                  { return string(v), nil }

// TestWrongSignatureMethods checks that a method named like a method of this
// package but with another signature is an error that shows both
// signatures, unless a correct method or a function handles the type.
func TestWrongSignatureMethods(t *testing.T) {
	marshalTests := []struct {
		name     string
		in       any
		opts     []Options
		want     string
		contains string // expected error substring, if any
	}{
		{name: "V3", in: v3Marshaler{"x"}, contains: "method MarshalYAML does not implement yaml.Marshaler: has signature MarshalYAML() (interface {}, error), want MarshalYAML() ([]byte, error)"},
		{name: "V3Pointer", in: &v3Marshaler{"x"}, contains: "want MarshalYAML() ([]byte, error)"},
		{name: "V3Field", in: struct{ F *v3Marshaler }{&v3Marshaler{}}, contains: "Go yaml.v3Marshaler"},
		{name: "V3OmitEmpty", in: struct {
			F *v3Marshaler `yaml:",omitempty"`
		}{&v3Marshaler{}}, contains: "MarshalYAML does not implement"},
		{name: "V3OmitEmptyString", in: struct {
			P *v3String `yaml:",omitempty"`
		}{P: new(v3String)}, contains: "MarshalYAML does not implement"},
		{name: "V3NilPointer", in: struct{ F *v3Marshaler }{}, want: "F: null\n"},
		{name: "UnmarshalOnly", in: v3Unmarshaler{"x"}, want: "S: x\n"},
		{name: "WithTo", in: v3WithTo{"x"}, want: "to:x\n"},
		{name: "WithToFallThrough", in: v3WithTo{}, contains: "MarshalYAML does not implement"},
		{name: "OtherTo", in: otherTo{}, contains: "has signature MarshalYAMLTo(interface {}) error, want MarshalYAMLTo(*yamltext.Encoder) error"},
		{name: "WithText", in: v3Text{"x"}, contains: "MarshalYAML does not implement"},
		{name: "Func", in: v3Marshaler{"x"}, opts: []Options{WithMarshalers(MarshalFunc(func(v v3Marshaler) ([]byte, error) {
			return []byte(v.S), nil
		}))}, want: "x\n"},
		{name: "FuncFallThrough", in: v3Marshaler{"x"}, opts: []Options{WithMarshalers(MarshalToFunc(func(*yamltext.Encoder, v3Marshaler) error {
			return errors.ErrUnsupported
		}))}, contains: "MarshalYAML does not implement"},
	}
	for _, tt := range marshalTests {
		t.Run("Marshal/"+tt.name, func(t *testing.T) {
			got, err := Marshal(tt.in, tt.opts...)
			if tt.contains != "" {
				(&errorCheck{semantic: true, contains: tt.contains}).check(t, err)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}

	unmarshalTests := []struct {
		name     string
		in       string
		inVal    any
		opts     []Options
		want     any
		contains string
	}{
		{name: "V3", in: "S: x", inVal: new(v3Marshaler), contains: "method UnmarshalYAML does not implement yaml.Unmarshaler: has signature UnmarshalYAML(func(interface {}) error) error, want UnmarshalYAML([]byte) error"},
		{name: "V2", in: "S: x", inVal: new(v3Unmarshaler), contains: "want UnmarshalYAML([]byte) error"},
		{name: "Field", in: "F: [{S: x}]", inVal: new(struct{ F []v3Unmarshaler }), contains: "UnmarshalYAML does not implement"},
		{name: "OtherFrom", in: "S: x", inVal: new(otherTo), contains: "has signature UnmarshalYAMLFrom(interface {}, ...interface {}) error, want UnmarshalYAMLFrom(*yamltext.Decoder) error"},
		{name: "MarshalOnly", in: "S: x", inVal: new(v3WithTo), want: v3WithTo{"x"}},
		{name: "Func", in: "x", inVal: new(v3Unmarshaler), opts: []Options{WithUnmarshalers(UnmarshalFunc(func(b []byte, v *v3Unmarshaler) error {
			v.S = string(b)
			return nil
		}))}, want: v3Unmarshaler{"x"}},
	}
	for _, tt := range unmarshalTests {
		t.Run("Unmarshal/"+tt.name, func(t *testing.T) {
			v := clonePointer(tt.inVal)
			err := Unmarshal([]byte(tt.in), v.Interface(), tt.opts...)
			if tt.contains != "" {
				(&errorCheck{semantic: true, contains: tt.contains}).check(t, err)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := v.Elem().Interface(); !equalValues(got, tt.want) {
				t.Errorf("got %#v, want %#v", got, tt.want)
			}
		})
	}
}

// textSeen records the text that its UnmarshalText method receives.
type textSeen struct{ text string }

func (t *textSeen) UnmarshalText(b []byte) error {
	t.text = string(b)
	return nil
}

// byteSize is a number of bytes written as an integer in any base.
type byteSize int64

func (s byteSize) MarshalText() ([]byte, error) { return strconv.AppendInt(nil, int64(s), 10), nil }

func (s *byteSize) UnmarshalText(b []byte) error {
	n, err := strconv.ParseInt(string(b), 0, 64)
	*s = byteSize(n)
	return err
}

// TestTextUnmarshalerScalars checks that UnmarshalText receives the text of
// numbers and booleans as written, as for strings, that nulls keep their
// meaning, and that collections are rejected, for values and map keys
// alike.
func TestTextUnmarshalerScalars(t *testing.T) {
	for _, tt := range []struct{ in, want string }{
		{"1024", "1024"},
		{"0x10", "0x10"},
		{"0o17", "0o17"},
		{"1e3", "1e3"},
		{"-1.50", "-1.50"},
		{".inf", ".inf"},
		{"true", "true"},
		{"True", "True"},
		{"FALSE", "FALSE"},
		{"!!int 5", "5"},
		{"!!int '5'", "5"},
		{"!!float 1", "1"},
		{"!!bool true", "true"},
		{`"quoted"`, "quoted"},
		{"'1024'", "1024"},
		{"&a 7", "7"},
		{"1_000", "1_000"},
	} {
		var v struct{ X, Y textSeen }
		in := "X: " + tt.in + "\nY: " + strings.TrimPrefix(tt.in, "&a ") + "\n"
		if err := Unmarshal([]byte(in), &v); err != nil || v.X.text != tt.want || v.Y.text != tt.want {
			t.Errorf("%q: got %q, %q, %v; want %q", tt.in, v.X.text, v.Y.text, err, tt.want)
		}
		if strings.HasPrefix(tt.in, "&a ") {
			if err := Unmarshal([]byte("a: "+tt.in+"\nb: *a\n"), new(map[string]textSeen)); err != nil {
				t.Errorf("alias to %q: %v", tt.in, err)
			}
		}
	}

	type config struct {
		Size byteSize
		Max  *byteSize
		Text textSeen
	}
	tests := []struct {
		name string
		in   string
		want config
		err  error // error matching, if any
	}{
		{"Decimal", "Size: 1024\nMax: 2048\n", config{Size: 1024, Max: addr(byteSize(2048)), Text: textSeen{"x"}}, nil},
		{"Hex", "Size: 0x10\n", config{Size: 16, Max: addr(byteSize(1)), Text: textSeen{"x"}}, nil},
		{"Tagged", "Size: !!int 5\n", config{Size: 5, Max: addr(byteSize(1)), Text: textSeen{"x"}}, nil},
		{"Quoted", "Size: \"64\"\n", config{Size: 64, Max: addr(byteSize(1)), Text: textSeen{"x"}}, nil},
		{"Bool", "Text: true\n", config{Size: 1, Max: addr(byteSize(1)), Text: textSeen{"true"}}, nil},
		{"Null", "Size: null\nMax: ~\nText: !!null\n", config{}, nil},
		{"Empty", "Size:\nMax:\nText:\n", config{Size: 1, Max: addr(byteSize(1)), Text: textSeen{"x"}}, nil},
		{"Sequence", "Size: [1]\n", config{}, errNonTextValue},
		{"Mapping", "Text: {a: 1}\n", config{}, errNonTextValue},
		{"AliasToSequence", "a: &a [1]\nSize: *a\n", config{}, errNonTextValue},
		{"NotANumber", "Size: true\n", config{}, strconv.ErrSyntax},
	}
	for _, tt := range tests {
		v := config{Size: 1, Max: addr(byteSize(1)), Text: textSeen{"x"}}
		err := Unmarshal([]byte(tt.in), &v)
		if tt.err != nil {
			if !errors.Is(err, tt.err) || !isSemanticError(err) {
				t.Errorf("%s: error = %v, want a SemanticError matching %v", tt.name, err, tt.err)
			}
			continue
		}
		if err != nil || fmt.Sprint(v.Size, *nilSafe(v.Max), v.Max == nil, v.Text) != fmt.Sprint(tt.want.Size, *nilSafe(tt.want.Max), tt.want.Max == nil, tt.want.Text) {
			t.Errorf("%s: got %+v (max %v), %v; want %+v (max %v)", tt.name, v, v.Max, err, tt.want, tt.want.Max)
		}
	}
	if err := Unmarshal([]byte("a: &a 1\nSize: *a\n"), new(config), yamltext.ExpandAliases(false)); !errors.Is(err, errNonTextValue) {
		t.Errorf("unexpanded alias: error = %v, want %v", err, errNonTextValue)
	}
	wantMsg := `yaml: line 1, column 7: cannot unmarshal YAML sequence into Go yaml.byteSize: YAML value must be a string, number or boolean (at "/Size")`
	if err := Unmarshal([]byte("Size: [1]\n"), new(config)); err == nil || err.Error() != wantMsg {
		t.Errorf("error = %v, want %s", err, wantMsg)
	}

	// big.Int implements encoding.TextUnmarshaler.
	var b struct{ N *big.Int }
	if err := Unmarshal([]byte("N: 123\n"), &b); err != nil || b.N == nil || b.N.String() != "123" {
		t.Errorf("big.Int = %v, %v; want 123", b.N, err)
	}
	if err := Unmarshal([]byte("N: 123456789012345678901234567890\n"), &b); err != nil || b.N.String() != "123456789012345678901234567890" {
		t.Errorf("big.Int = %v, %v", b.N, err)
	}

	// Map keys behave as values: numbers and booleans pass their text.
	var sizes map[byteSize]string
	if err := Unmarshal([]byte("1024: a\n0x10: b\n\"7\": c\n!!int 8: d\n"), &sizes); err != nil || fmt.Sprint(sizes) != "map[7:c 8:d 16:b 1024:a]" {
		t.Errorf("map[byteSize]string = %v, %v", sizes, err)
	}
	var seen map[textSeen]int
	if err := Unmarshal([]byte("true: 1\n1.5: 2\nx: 3\n"), &seen); err != nil || fmt.Sprint(seen) != "map[{1.5}:2 {true}:1 {x}:3]" {
		t.Errorf("map[textSeen]int = %v, %v", seen, err)
	}
	// Keys that are distinct in YAML but the same Go value are duplicates.
	if err := Unmarshal([]byte("1024: a\n0x400: b\n"), new(map[byteSize]string)); !errors.Is(err, yamltext.ErrDuplicateKey) {
		t.Errorf("duplicate byteSize keys: error = %v, want %v", err, yamltext.ErrDuplicateKey)
	}
	if err := Unmarshal([]byte("? [1]\n: a\n"), new(map[byteSize]string)); !errors.Is(err, errNonTextValue) {
		t.Errorf("collection key: error = %v, want %v", err, errNonTextValue)
	}
	// They round-trip: MarshalText writes a string.
	out, err := Marshal(map[byteSize]string{1024: "a"})
	if err != nil || string(out) != "\"1024\": a\n" {
		t.Errorf("Marshal = %q, %v", out, err)
	}
}

// nilSafe returns p, or a new zero value if p is nil.
func nilSafe[T any](p *T) *T {
	if p == nil {
		return new(T)
	}
	return p
}

// nestedCodec calls MarshalEncode and UnmarshalDecode from its methods.
type nestedCodec struct{ M map[string]int }

func (n nestedCodec) MarshalYAMLTo(enc *yamltext.Encoder) error {
	return MarshalEncode(enc, n.M, Deterministic(true))
}

func (n *nestedCodec) UnmarshalYAMLFrom(dec *yamltext.Decoder) error {
	return UnmarshalDecode(dec, &n.M)
}

// TestNestedCalls checks that methods may call MarshalEncode and
// UnmarshalDecode, and that a nested error has the full YAML pointer.
func TestNestedCalls(t *testing.T) {
	in := []nestedCodec{{map[string]int{"b": 2, "a": 1}}}
	b, err := Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if want := "- a: 1\n  b: 2\n"; string(b) != want {
		t.Errorf("got %q, want %q", b, want)
	}
	var out []nestedCodec
	if err := Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if !equalValues(in, out) {
		t.Errorf("got %v, want %v", out, in)
	}
	err = Unmarshal([]byte("- a: x"), &out)
	var serr *SemanticError
	if !errors.As(err, &serr) || serr.YAMLPointer != "/0/a" {
		t.Errorf("error = %v, want a SemanticError at /0/a", err)
	}
}
