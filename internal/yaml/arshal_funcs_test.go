// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yaml

import (
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// TestMarshalFuncs checks that marshal functions apply to values, map keys,
// interface values and struct fields, take precedence over methods, may
// fall through, and report their errors.
func TestMarshalFuncs(t *testing.T) {
	upper := MarshalFunc(func(s string) ([]byte, error) {
		return []byte(strconv.Quote(strings.ToUpper(s))), nil
	})
	skipEmpty := MarshalToFunc(func(enc *yamltext.Encoder, s string) error {
		if s != "" {
			return errors.ErrUnsupported
		}
		return enc.WriteToken(yamltext.String("<empty>"))
	})
	doubleInt := MarshalToFunc(func(enc *yamltext.Encoder, n *int) error {
		return enc.WriteToken(yamltext.Int(int64(*n) * 2))
	})
	stringer := MarshalFunc(func(v fmtStringer) ([]byte, error) {
		return []byte("stringer"), nil
	})
	badSkip := MarshalToFunc(func(enc *yamltext.Encoder, n int) error {
		enc.WriteToken(yamltext.Int(1))
		return errors.ErrUnsupported
	})
	failing := MarshalFunc(func(n int) ([]byte, error) { return nil, errMethod })
	invalid := MarshalFunc(func(n int) ([]byte, error) { return []byte("[1, 2"), nil })

	tests := []struct {
		name    string
		m       *Marshalers
		in      any
		want    string
		wantErr *errorCheck
	}{
		{name: "MarshalFunc", m: upper, in: []string{"a", "b"}, want: "- \"A\"\n- \"B\"\n"},
		{name: "Skip", m: JoinMarshalers(skipEmpty, upper), in: []string{"", "b"}, want: "- <empty>\n- \"B\"\n"},
		{name: "SkipToDefault", m: skipEmpty, in: []string{"", "b"}, want: "- <empty>\n- b\n"},
		{name: "Pointer", m: doubleInt, in: map[string]int{"a": 2}, want: "a: 4\n"},
		{name: "MapKeys", m: doubleInt, in: map[int]int{1: 1}, want: "2: 2\n"},
		{name: "Interface", m: stringer, in: []any{&textString{"x"}, textString{"y"}}, want: "- stringer\n- stringer\n"},
		{name: "OverridesMethods", m: MarshalFunc(func(v textString) ([]byte, error) { return []byte("func"), nil }), in: textString{"x"}, want: "func\n"},
		{name: "AnyValues", m: upper, in: map[string]any{"k": "v"}, want: "\"K\": \"V\"\n"},
		{name: "StructFields", m: doubleInt, in: struct{ A, B int }{1, 2}, want: "A: 2\nB: 4\n"},
		{name: "NilMarshalers", m: nil, in: 1, want: "1\n"},
		{name: "BadSkip", m: badSkip, in: []int{1}, wantErr: semanticErr(errUnsupportedMutation, "")},
		{name: "Error", m: failing, in: []int{1}, wantErr: semanticErr(errMethod, "/0")},
		{name: "InvalidYAML", m: invalid, in: []int{1}, wantErr: semanticErr(nil, "/0")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Marshal(tt.in, WithMarshalers(tt.m))
			if tt.wantErr != nil {
				tt.wantErr.check(t, err)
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
}

// TestUnmarshalFuncs checks that unmarshal functions apply to values, map
// keys, struct fields and the natural types of an any, and that a function
// that misreads or wrongly falls through is an error.
func TestUnmarshalFuncs(t *testing.T) {
	upper := UnmarshalFunc(func(b []byte, s *string) error {
		var v string
		if err := Unmarshal(b, &v); err != nil {
			return err
		}
		*s = strings.ToUpper(v)
		return nil
	})
	fromTok := UnmarshalFromFunc(func(dec *yamltext.Decoder, n *int) error {
		if dec.PeekKind() != yamltext.KindString {
			return errors.ErrUnsupported
		}
		tok, err := dec.ReadToken()
		if err != nil {
			return err
		}
		*n = len(tok.String())
		return nil
	})
	alwaysSkip := UnmarshalFromFunc(func(dec *yamltext.Decoder, n *int) error { return errors.ErrUnsupported })
	badSkip := UnmarshalFromFunc(func(dec *yamltext.Decoder, n *int) error {
		dec.ReadToken()
		return errors.ErrUnsupported
	})
	noRead := UnmarshalFromFunc(func(dec *yamltext.Decoder, n *int) error { return nil })
	funcSkip := UnmarshalFunc(func(b []byte, n *int) error { return errors.ErrUnsupported })
	anyBool := UnmarshalFunc(func(b []byte, v *bool) error { *v = !strings.HasPrefix(string(b), "t"); return nil })
	anyInt64 := UnmarshalFunc(func(b []byte, v *int64) error { *v = 99; return nil })
	anyIface := UnmarshalFromFunc(func(dec *yamltext.Decoder, v *any) error {
		if dec.PeekKind() != yamltext.KindString {
			return errors.ErrUnsupported
		}
		tok, err := dec.ReadToken()
		*v = "any:" + tok.String()
		return err
	})

	tests := []struct {
		name    string
		u       *Unmarshalers
		in      string
		inVal   any
		want    any
		wantErr *errorCheck
	}{
		{name: "UnmarshalFunc", u: upper, in: "[a, b]", inVal: new([]string), want: []string{"A", "B"}},
		{name: "UnmarshalFromFunc", u: JoinUnmarshalers(alwaysSkip, fromTok), in: "[abc, 5]", inVal: new([]int), want: []int{3, 5}},
		{name: "MapKeys", u: fromTok, in: "abcd: x", inVal: new(map[int]string), want: map[int]string{4: "x"}},
		{name: "StructFields", u: upper, in: "S: x", inVal: new(struct{ S string }), want: struct{ S string }{"X"}},
		{name: "AnyScalars", u: JoinUnmarshalers(anyBool, anyInt64), in: "[true, 1, x, 1.5]", inVal: new(any), want: []any{false, int64(99), "x", 1.5}},
		{name: "AnyInterface", u: anyIface, in: "{a: [x, 1]}", inVal: new(any), want: map[string]any{"a": []any{"any:x", int64(1)}}},
		{name: "BadSkip", u: badSkip, in: "1", inVal: new(int), wantErr: semanticErr(errUnsupportedMutation, "")},
		{name: "NoRead", u: noRead, in: "[1]", inVal: new([]int), wantErr: semanticErr(errNonSingularValue, "")},
		{name: "UnmarshalFuncSkip", u: funcSkip, in: "1", inVal: new(int), wantErr: semanticErr(nil, "")},
		{name: "NestedError", u: upper, in: "a: [1]", inVal: new(map[string]string), wantErr: semanticErr(nil, "/a")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := clonePointer(tt.inVal)
			err := Unmarshal([]byte(tt.in), v.Interface(), WithUnmarshalers(tt.u))
			if tt.wantErr != nil {
				tt.wantErr.check(t, err)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !equalValues(v.Elem().Interface(), tt.want) {
				t.Errorf("got %#v, want %#v", v.Elem().Interface(), tt.want)
			}
		})
	}
}

// TestFuncsPanicOnInvalidType checks that MarshalFunc panics for a named pointer
// type, and the unmarshal functions for a type that is not a pointer or an
// interface.
func TestFuncsPanicOnInvalidType(t *testing.T) {
	type namedPtr *int
	for name, f := range map[string]func(){
		"MarshalFunc":     func() { MarshalFunc(func(namedPtr) ([]byte, error) { return nil, nil }) },
		"UnmarshalFunc":   func() { UnmarshalFunc(func([]byte, int) error { return nil }) },
		"UnmarshalFromFn": func() { UnmarshalFromFunc(func(*yamltext.Decoder, string) error { return nil }) },
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("expected panic")
				}
			}()
			f()
		})
	}
}

// TestFuncsFallThrough checks that MarshalToFunc and UnmarshalFromFunc fall
// through to the next function, a method or the default when they return
// errors.ErrUnsupported untouched, and that MarshalFunc and UnmarshalFunc
// may not.
func TestFuncsFallThrough(t *testing.T) {
	unsupported := func(n int) error { return fmt.Errorf("value %d: %w", n, errors.ErrUnsupported) }
	marshalTests := []struct {
		name    string
		m       *Marshalers
		in      any
		want    string
		wantErr *errorCheck
	}{
		{name: "ToNextFunc", m: JoinMarshalers(
			MarshalToFunc(func(enc *yamltext.Encoder, n int) error {
				if n%2 == 0 {
					return unsupported(n)
				}
				return enc.WriteToken(yamltext.String("odd"))
			}),
			MarshalToFunc(func(enc *yamltext.Encoder, n int) error {
				if n == 0 {
					return errors.ErrUnsupported
				}
				return enc.WriteToken(yamltext.String("even"))
			})), in: []int{1, 2, 0}, want: "- odd\n- even\n- 0\n"},
		{name: "ToMethod", m: MarshalToFunc(func(enc *yamltext.Encoder, v fallDefault) error {
			if v.N <= 0 {
				return errors.ErrUnsupported
			}
			return enc.WriteToken(yamltext.String("func"))
		}), in: []fallDefault{{1}, {0}, {-1}}, want: "- func\n- 0\n- N: -1\n"},
		{name: "PointerFunc", m: MarshalToFunc(func(enc *yamltext.Encoder, p *int) error { return errors.ErrUnsupported }), in: map[string]int{"a": 1}, want: "a: 1\n"},
		{name: "AnyValues", m: MarshalToFunc(func(enc *yamltext.Encoder, s string) error { return errors.ErrUnsupported }), in: map[string]any{"a": "b"}, want: "a: b\n"},
		{name: "AfterBegin", m: MarshalToFunc(func(enc *yamltext.Encoder, n int) error {
			enc.WriteToken(yamltext.BeginSequence)
			return errors.ErrUnsupported
		}), in: map[string]int{"a": 1}, wantErr: &errorCheck{is: errUnsupportedMutation, semantic: true, ptr: "/a"}},
		{name: "MarshalFunc", m: JoinMarshalers(
			MarshalFunc(func(n int) ([]byte, error) { return nil, unsupported(n) }),
			MarshalFunc(func(n int) ([]byte, error) { return []byte("second"), nil })),
			in: []int{1}, wantErr: &errorCheck{semantic: true, ptr: "/0", contains: "marshal function of type func(T) ([]byte, error) may not return errors.ErrUnsupported"}},
	}
	for _, tt := range marshalTests {
		t.Run("Marshal/"+tt.name, func(t *testing.T) {
			got, err := Marshal(tt.in, WithMarshalers(tt.m))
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
		u       *Unmarshalers
		in      string
		inVal   any
		want    any
		wantErr *errorCheck
	}{
		{name: "ToNextFunc", u: JoinUnmarshalers(
			UnmarshalFromFunc(func(dec *yamltext.Decoder, p *int) error {
				if dec.PeekKind() != yamltext.KindString {
					return unsupported(0)
				}
				tok, err := dec.ReadToken()
				*p = len(tok.String())
				return err
			}),
			UnmarshalFromFunc(func(dec *yamltext.Decoder, p *int) error {
				if dec.PeekKind() != yamltext.KindTrue {
					return errors.ErrUnsupported
				}
				_, err := dec.ReadToken()
				*p = 100
				return err
			})), in: "[abc, true, 7]", inVal: new([]int), want: []int{3, 100, 7}},
		{name: "ToMethod", u: UnmarshalFromFunc(func(dec *yamltext.Decoder, v *fallDefault) error {
			if dec.PeekKind() != yamltext.KindString {
				return errors.ErrUnsupported
			}
			_, err := dec.ReadToken()
			v.N = -100
			return err
		}), in: "[x, 1, {N: 2}]", inVal: new([]fallDefault), want: []fallDefault{{-100}, {1}, {2}}},
		{name: "AnyValues", u: UnmarshalFromFunc(func(dec *yamltext.Decoder, p *string) error { return errors.ErrUnsupported }),
			in: "{a: b, c: [d]}", inVal: new(any), want: map[string]any{"a": "b", "c": []any{"d"}}},
		{name: "AfterRead", u: UnmarshalFromFunc(func(dec *yamltext.Decoder, p *int) error {
			dec.ReadToken()
			return unsupported(0)
		}), in: "a: 1", inVal: new(map[string]int), wantErr: &errorCheck{is: errUnsupportedMutation, semantic: true, ptr: "/a"}},
		{name: "UnmarshalFunc", u: JoinUnmarshalers(
			UnmarshalFunc(func(b []byte, p *int) error { return unsupported(0) }),
			UnmarshalFunc(func(b []byte, p *int) error { *p = 1; return nil })),
			in: "[5]", inVal: new([]int), wantErr: &errorCheck{semantic: true, ptr: "/0", contains: "unmarshal function of type func([]byte, T) error may not return errors.ErrUnsupported"}},
	}
	for _, tt := range unmarshalTests {
		t.Run("Unmarshal/"+tt.name, func(t *testing.T) {
			v := clonePointer(tt.inVal)
			err := Unmarshal([]byte(tt.in), v.Interface(), WithUnmarshalers(tt.u))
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

// TestMarshalersOpaque checks that Marshalers and Unmarshalers are defined
// struct types that compose with JoinMarshalers and JoinUnmarshalers.
func TestMarshalersOpaque(t *testing.T) {
	if typ := reflect.TypeFor[Marshalers](); typ.Kind() != reflect.Struct || typ.Name() != "Marshalers" || typ.PkgPath() == "" {
		t.Errorf("Marshalers type = %v", typ)
	}
	if typ := reflect.TypeFor[Unmarshalers](); typ.Kind() != reflect.Struct || typ.Name() != "Unmarshalers" {
		t.Errorf("Unmarshalers type = %v", typ)
	}
	if JoinMarshalers() != nil || JoinMarshalers(nil, nil) != nil || JoinUnmarshalers(nil) != nil {
		t.Error("joining nothing is not nil")
	}
	m1 := MarshalFunc(func(n int) ([]byte, error) { return []byte("m1"), nil })
	m2 := MarshalFunc(func(s string) ([]byte, error) { return []byte("m2"), nil })
	m3 := MarshalFunc(func(n int) ([]byte, error) { return []byte("m3"), nil })
	joined := JoinMarshalers(nil, JoinMarshalers(m1, m2), m3)
	got, err := Marshal([]any{1, "s", true}, WithMarshalers(joined))
	if err != nil || string(got) != "- m1\n- m2\n- true\n" {
		t.Errorf("Marshal = %q, %v", got, err)
	}
	if v, ok := GetOption(WithMarshalers(joined), WithMarshalers); v != joined || !ok {
		t.Errorf("GetOption(WithMarshalers) = %v, %v", v, ok)
	}
	u1 := UnmarshalFunc(func(b []byte, p *int) error { *p = 1; return nil })
	u2 := UnmarshalFunc(func(b []byte, p *string) error { *p = "u2"; return nil })
	var v struct {
		N int
		S string
	}
	if err := Unmarshal([]byte("{N: 5, S: x}"), &v, WithUnmarshalers(JoinUnmarshalers(u1, nil, u2))); err != nil || v.N != 1 || v.S != "u2" {
		t.Errorf("Unmarshal = %+v, %v", v, err)
	}
}

// TestCheckCallResult checks the error reported for a function that may fall
// through, for each combination of its error and the values it wrote.
func TestCheckCallResult(t *testing.T) {
	other := errNotInteger
	wrapped := fmt.Errorf("not now: %w", errors.ErrUnsupported)
	tests := []struct {
		name   string
		err    error
		depth  int
		length int64
		want   error
	}{
		{name: "OneValue", length: 1, want: nil},
		{name: "NoValue", length: 0, want: errNonSingularValue},
		{name: "TwoValues", length: 2, want: errNonSingularValue},
		{name: "Unclosed", depth: 1, length: 1, want: errNonSingularValue},
		{name: "Error", err: other, length: 1, want: other},
		{name: "ErrorNoValue", err: other, want: other},
		{name: "Unsupported", err: errors.ErrUnsupported, want: errors.ErrUnsupported},
		{name: "UnsupportedWrapped", err: wrapped, want: wrapped},
		{name: "UnsupportedAfterWrite", err: errors.ErrUnsupported, length: 1, want: errUnsupportedMutation},
		{name: "UnsupportedAfterBegin", err: wrapped, depth: 1, want: errUnsupportedMutation},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := checkCallResult(tt.err, 0, 0, tt.depth, tt.length); got != tt.want {
				t.Errorf("checkCallResult = %v, want %v", got, tt.want)
			}
		})
	}
}
