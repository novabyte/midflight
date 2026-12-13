// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

// TestTrimValue checks that trimValue removes the final line break of a
// single-line document only.
func TestTrimValue(t *testing.T) {
	for in, want := range map[string]string{
		"":             "",
		"a\n":          "a",
		"a":            "a",
		"a: 1\nb: 2\n": "a: 1\nb: 2\n",
		"|+\n  a\n\n":  "|+\n  a\n\n",
	} {
		if got := string(trimValue([]byte(in))); got != want {
			t.Errorf("trimValue(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestWriteValue checks WriteValue interleaved with WriteToken, and that an
// invalid value is an error that changes nothing.
func TestWriteValue(t *testing.T) {
	requireDecoder(t)
	var e Encoder
	e.reset(nil, nil)
	steps := []struct {
		tok     Token
		value   string
		isValue bool
		wantErr bool
	}{
		{tok: BeginMapping},
		{tok: String("a")},
		{value: "{x: [1, 2], y: \"q\"}", isValue: true},
		{value: "b", isValue: true},
		{value: "{", isValue: true, wantErr: true},
		{value: "c\n--- d", isValue: true, wantErr: true},
		{value: "", isValue: true, wantErr: true},
		{value: "[&x 1, *x]", isValue: true},
		{value: "b", isValue: true, wantErr: true},                 // duplicate key
		{value: "[x, {y: z, y: w}]", isValue: true, wantErr: true}, // nested duplicate key
		{value: "{a: [1, 2], b: [}", isValue: true, wantErr: true},
		{value: "'c'", isValue: true},
		{value: "|\n  text\n", isValue: true},
		{tok: EndMapping},
	}
	for i, step := range steps {
		if !step.isValue {
			if err := e.WriteToken(step.tok); err != nil {
				t.Fatalf("%d: WriteToken error: %v", i, err)
			}
			continue
		}
		before, ptr, depth := string(e.bytes()), e.StackPointer(), e.StackDepth()
		err := e.WriteValue(Value(step.value))
		if !step.wantErr {
			if err != nil {
				t.Fatalf("%d: WriteValue(%q) error: %v", i, step.value, err)
			}
			continue
		}
		var serr *SyntacticError
		if !errors.As(err, &serr) {
			t.Errorf("%d: WriteValue(%q) error = %v, want SyntacticError", i, step.value, err)
		}
		if got := string(e.bytes()); got != before {
			t.Errorf("%d: output changed after error: %q", i, got)
		}
		if e.StackPointer() != ptr || e.StackDepth() != depth {
			t.Errorf("%d: state changed after error: %q at depth %d", i, e.StackPointer(), e.StackDepth())
		}
	}
	want := "a:\n  x:\n    - 1\n    - 2\n  y: \"q\"\nb:\n  - 1\n  - 1\n'c': |\n  text\n"
	if got := string(e.bytes()); got != want {
		t.Errorf("output:\ngot  %q\nwant %q", got, want)
	}
}

// TestValueMethods checks IsValid, Kind, Compact and Format of a Value.
func TestValueMethods(t *testing.T) {
	requireDecoder(t)
	v := Value("a: [1, 'b']\nc: {d: e}\n")
	if !v.IsValid() || v.Kind() != KindBeginMapping {
		t.Fatalf("IsValid = %v, Kind = %v", v.IsValid(), v.Kind())
	}
	if err := v.Compact(); err != nil || string(v) != "{a: [1, 'b'], c: {d: e}}" {
		t.Errorf("Compact = %q, %v", v, err)
	}
	if err := v.Format(); err != nil || string(v) != "a:\n  - 1\n  - 'b'\nc:\n  d: e\n" {
		t.Errorf("Format = %q, %v", v, err)
	}
	if err := v.Format(WithIndent(4)); err != nil || string(v) != "a:\n    - 1\n    - 'b'\nc:\n    d: e\n" {
		t.Errorf("Format(WithIndent) = %q, %v", v, err)
	}
	for _, s := range []string{"", "a\n---\nb", "[", "a: 1\na: 2"} {
		if Value(s).IsValid() {
			t.Errorf("Value(%q).IsValid() = true", s)
		}
	}
	if !Value("a: 1\na: 2").IsValid(AllowDuplicateKeys(true)) {
		t.Errorf("IsValid(AllowDuplicateKeys) = false")
	}
	v = Value("[")
	if err := v.Format(); err == nil || string(v) != "[" {
		t.Errorf("Format of invalid value = %q, %v", v, err)
	}
}

// TestReadValue checks the values that ReadValue returns, with aliases expanded
// and anchors dropped, its error at the end of a mapping, and that an
// unexpanded alias is an error.
func TestReadValue(t *testing.T) {
	requireDecoder(t)
	in := "a: &x [1, {b: \"y z\"}]\nc: *x\nd: !t |\n  multi\n  line\n---\n- k: v\n"
	d := NewDecoder(strings.NewReader(in))
	tok, err := d.ReadToken()
	if err != nil || tok.Kind() != KindBeginMapping {
		t.Fatalf("ReadToken = %v, %v", tok.Kind(), err)
	}
	var got []string
	for d.PeekKind() != KindEndMapping {
		v, err := d.ReadValue()
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, string(v))
	}
	if _, err := d.ReadValue(); err == nil {
		t.Errorf("ReadValue at end of mapping succeeded")
	}
	if _, err := d.ReadToken(); err != nil {
		t.Fatal(err)
	}
	v, err := d.ReadValue()
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, string(v))
	if _, err := d.ReadValue(); err != io.EOF {
		t.Errorf("ReadValue at end = %v, want io.EOF", err)
	}
	want := []string{"a", "[1, {b: \"y z\"}]", "c", "[1, {b: \"y z\"}]", "d", "!t \"multi\\nline\\n\"", "[{k: v}]"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("values:\ngot  %q\nwant %q", got, want)
	}

	// Aliases cannot be represented without expansion.
	d = NewDecoder(strings.NewReader("[&a 1, *a]"), ExpandAliases(false))
	if _, err := d.ReadValue(); !errors.Is(err, errAliasInValue) {
		t.Errorf("ReadValue with unexpanded alias error = %v", err)
	}
}

// TestReadValueAllocs checks that ReadValue does not allocate once warmed up.
func TestReadValueAllocs(t *testing.T) {
	skipAllocsUnderRace(t)
	requireDecoder(t)
	in := []byte(strings.Repeat("- {name: x, value: [1, 2, 3], nested: {a: b}}\n", 10))
	d := NewDecoder(bytes.NewReader(in))
	read := func() {
		d.reset(in, nil)
		if _, err := d.ReadValue(); err != nil {
			t.Fatal(err)
		}
	}
	read()
	if n := testing.AllocsPerRun(100, read); n > 0 {
		t.Errorf("allocations per ReadValue = %v, want 0", n)
	}
}

// TestValueFormatUnexpandedAliases checks that Format and Compact keep the
// anchors that unexpanded aliases refer to, so that the result stays valid.
func TestValueFormatUnexpandedAliases(t *testing.T) {
	requireDecoder(t)
	noExpand := ExpandAliases(false)
	tests := []struct {
		in          string
		format      string // Format(ExpandAliases(false))
		compact     string // Compact(ExpandAliases(false))
		formatExpan string // Format() with aliases expanded
	}{{
		in:          "a: &x [1, 2]\nb: *x\n",
		format:      "a: &x\n  - 1\n  - 2\nb: *x\n",
		compact:     "{a: &x [1, 2], b: *x}",
		formatExpan: "a:\n  - 1\n  - 2\nb:\n  - 1\n  - 2\n",
	}, {
		in:          "[&s v, *s, &t {k: *s}, *t]",
		format:      "- &s v\n- *s\n- &t\n  k: *s\n- *t\n",
		compact:     "[&s v, *s, &t {k: *s}, *t]",
		formatExpan: "- v\n- v\n- k: v\n- k: v\n",
	}, {
		in:          "&unused {&k key: value, *k : again}",
		format:      "&unused\n&k key: value\n*k : again\n",
		compact:     "&unused {&k key: value, *k : again}",
		formatExpan: "key: value\nkey: again\n",
	}}
	for _, tt := range tests {
		v := Value(tt.in)
		if err := v.Format(noExpand, AllowDuplicateKeys(true)); err != nil || string(v) != tt.format {
			t.Errorf("Format(%q, ExpandAliases(false)) = %q, %v, want %q", tt.in, v, err, tt.format)
		}
		checkSameTokens(t, tt.in, string(v))
		v = Value(tt.in)
		if err := v.Compact(noExpand, AllowDuplicateKeys(true)); err != nil || string(v) != tt.compact {
			t.Errorf("Compact(%q, ExpandAliases(false)) = %q, %v, want %q", tt.in, v, err, tt.compact)
		}
		checkSameTokens(t, tt.in, string(v))
		v = Value(tt.in)
		if err := v.Format(AllowDuplicateKeys(true)); err != nil || string(v) != tt.formatExpan {
			t.Errorf("Format(%q) = %q, %v, want %q", tt.in, v, err, tt.formatExpan)
		}
		checkSameTokens(t, tt.in, string(v))
		if !Value(tt.in).IsValid(noExpand, AllowDuplicateKeys(true)) {
			t.Errorf("Value(%q).IsValid(ExpandAliases(false)) = false", tt.in)
		}
	}

	// ReadValue still produces a standalone value, and WriteValue still
	// expands aliases.
	d := NewDecoder(strings.NewReader("a: &x 1\nb: *x\n"), noExpand)
	if _, err := d.ReadValue(); !errors.Is(err, errAliasInValue) {
		t.Errorf("ReadValue with ExpandAliases(false) error = %v, want %v", err, errAliasInValue)
	}
	e := getBufferedEncoder(noExpand)
	defer putBufferedEncoder(e)
	if err := e.WriteValue(Value("[&x 1, *x]")); err != nil || string(e.bytes()) != "- 1\n- 1\n" {
		t.Errorf("WriteValue = %q, %v", e.bytes(), err)
	}
}

// checkSameTokens checks that got decodes, with aliases expanded, to the
// same scalar contents and structure as want.
func checkSameTokens(t *testing.T, want, got string) {
	t.Helper()
	read := func(s string) (out []string) {
		d := NewDecoder(strings.NewReader(s), AllowDuplicateKeys(true))
		for {
			tok, err := d.ReadToken()
			if err == io.EOF {
				return out
			}
			if err != nil {
				t.Errorf("decoding %q: %v", s, err)
				return out
			}
			out = append(out, tok.Kind().String()+":"+tok.String())
		}
	}
	w, g := read(want), read(got)
	if strings.Join(w, " ") != strings.Join(g, " ") {
		t.Errorf("tokens of %q = %v, want those of %q = %v", got, g, want, w)
	}
}

// TestReadValueErrorPosition checks that the errors of ReadValue carry the
// line and column of the offending token, like other Decoder errors.
func TestReadValueErrorPosition(t *testing.T) {
	requireDecoder(t)
	tests := []struct {
		name        string
		in          string
		opts        []Options
		reads       int // tokens read with ReadToken before ReadValue
		values      int // values read with ReadValue before the failing one
		want        error
		line, col   int
		offset      int64 // checked unless zero
		wantPointer Pointer
	}{
		{name: "FlowEnd", in: "a: 1\nb: [x, y]\n", reads: 5, values: 2, want: errValueAtEnd,
			line: 2, col: 9, offset: 13, wantPointer: "/b/1"},
		{name: "BlockEnd", in: "a:\n  - 1\nb: 2\n", reads: 3, values: 1, want: errValueAtEnd},
		{name: "MappingEnd", in: "a: 1\n", reads: 1, values: 2, want: errValueAtEnd},
		{name: "Alias", in: "a: &x 1\nb: [2, *x]\n", opts: []Options{ExpandAliases(false)}, reads: 1, values: 3,
			want: errAliasInValue, line: 2, col: 8, offset: 15, wantPointer: "/b/1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := NewDecoder(strings.NewReader(tt.in), tt.opts...)
			for range tt.reads {
				if _, err := d.ReadToken(); err != nil {
					t.Fatal(err)
				}
			}
			for range tt.values {
				if _, err := d.ReadValue(); err != nil {
					t.Fatal(err)
				}
			}
			_, err := d.ReadValue()
			var serr *SyntacticError
			if !errors.As(err, &serr) || !errors.Is(err, tt.want) {
				t.Fatalf("ReadValue error = %v, want SyntacticError wrapping %v", err, tt.want)
			}
			if serr.Line <= 0 || serr.Column <= 0 {
				t.Errorf("ReadValue error at line %d, column %d, want a position", serr.Line, serr.Column)
			}
			if tt.line > 0 && (serr.Line != tt.line || serr.Column != tt.col) {
				t.Errorf("ReadValue error at line %d, column %d, want line %d, column %d",
					serr.Line, serr.Column, tt.line, tt.col)
			}
			if tt.offset != 0 && serr.ByteOffset != tt.offset {
				t.Errorf("ReadValue error at offset %d, want %d", serr.ByteOffset, tt.offset)
			}
			if tt.wantPointer != "" && serr.YAMLPointer != tt.wantPointer {
				t.Errorf("ReadValue error pointer = %q, want %q", serr.YAMLPointer, tt.wantPointer)
			}
		})
	}
}
