// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"bytes"
	"errors"
	"math"
	"strconv"
	"strings"
	"testing"
)

// resolveTests are plain scalars and the kind they resolve to under the
// core schema.
var resolveTests = []struct {
	in   string
	want Kind
}{
	{"", KindNull},
	{"~", KindNull},
	{"null", KindNull},
	{"Null", KindNull},
	{"NULL", KindNull},
	{"nULL", KindString},
	{"~~", KindString},
	{"true", KindTrue},
	{"True", KindTrue},
	{"TRUE", KindTrue},
	{"tRUE", KindString},
	{"false", KindFalse},
	{"False", KindFalse},
	{"FALSE", KindFalse},
	{"yes", KindString},
	{"no", KindString},
	{"on", KindString},
	{"y", KindString},
	{"0", KindNumber},
	{"-0", KindNumber},
	{"+12", KindNumber},
	{"007", KindNumber},
	{"0o17", KindNumber},
	{"0o", KindString},
	{"0o8", KindString},
	{"0O17", KindString},
	{"-0o17", KindString},
	{"0x1F", KindNumber},
	{"0xfg", KindString},
	{"0X1F", KindString},
	{"+0x1", KindString},
	{"1.", KindNumber},
	{".5", KindNumber},
	{"-.5", KindNumber},
	{".", KindString},
	{"+.", KindString},
	{"1e3", KindNumber},
	{"1E-3", KindNumber},
	{"1e", KindString},
	{"e3", KindString},
	{"1.5e+10", KindNumber},
	{"1_000", KindString},
	{"1:20", KindString},
	{".inf", KindNumber},
	{"-.Inf", KindNumber},
	{"+.INF", KindNumber},
	{".iNF", KindString},
	{".nan", KindNumber},
	{".NaN", KindNumber},
	{".NAN", KindNumber},
	{"-.nan", KindString},
	{"hello", KindString},
	{"2001-12-14", KindString},
	{"8080", KindNumber},
	{"-1.5e-3", KindNumber},
	{"0x", KindString},
	{"0b101", KindString},
	{"1,000", KindString},
	{"$1", KindString},
	{"1.2.3", KindString},
	{"12abc", KindString},
	{"0x1.8p1", KindString},
	{"Infinity", KindString},
	{"NaN", KindString},
	{"inf", KindString},
	{"+-1", KindString},
	{" 1", KindString},
	{"1 ", KindString},
	{"none", KindString},
	{"nil", KindString},
	{"off", KindString},
	{"a: b", KindString},
	{"- a", KindString},
	{"#c", KindString},
	{"line\nbreak", KindString},
}

// TestResolveKind checks ResolveKind against the table and against the
// Decoder, for texts that can be written as a plain scalar.
func TestResolveKind(t *testing.T) {
	for _, tt := range resolveTests {
		if got := ResolveKind(tt.in); got != tt.want {
			t.Errorf("ResolveKind(%q) = %v, want %v", tt.in, got, tt.want)
		}
		d := NewDecoder(strings.NewReader("[" + tt.in + "]"))
		d.ReadToken()
		tok, err := d.ReadToken()
		if err != nil || tok.String() != tt.in || tok.Style() != StylePlain {
			continue // not a plain scalar in flow context
		}
		if tok.Kind() != tt.want {
			t.Errorf("decoded plain %q is %v, ResolveKind = %v", tt.in, tok.Kind(), tt.want)
		}
	}
}

// TestScalar checks that Scalar resolves the kind of its text, keeps the text,
// and makes tokens that Clone and the Encoder handle.
func TestScalar(t *testing.T) {
	for _, tt := range resolveTests {
		tok := Scalar(tt.in)
		if tok.Kind() != tt.want || tok.String() != tt.in || tok.Tag() != "" || tok.Anchor() != "" || tok.Style() != StyleAny {
			t.Errorf("Scalar(%q) = %s (style %v), want kind %v and the same text", tt.in, tokenString(tok), tok.Style(), tt.want)
		}
		if c := tok.Clone(); !sameToken(c, tok) {
			t.Errorf("Scalar(%q).Clone() = %s, want %s", tt.in, tokenString(c), tokenString(tok))
		}

		// The encoder writes the token so that it decodes with the same
		// kind and text (an empty null may be written as "null").
		var buf bytes.Buffer
		e := NewEncoder(&buf)
		if err := e.WriteToken(tok); err != nil {
			t.Errorf("WriteToken(Scalar(%q)): %v", tt.in, err)
			continue
		}
		d := NewDecoder(&buf)
		got, err := d.ReadToken()
		if err != nil {
			t.Errorf("Scalar(%q): decode %q: %v", tt.in, buf.String(), err)
			continue
		}
		if got.Kind() != tt.want || (got.String() != tt.in && !(tt.in == "" && tt.want == KindNull)) {
			t.Errorf("Scalar(%q) encoded as %q decodes as %s", tt.in, buf.String(), tokenString(got))
		}
		if tt.want == KindString || tt.in == "" {
			continue
		}
		var out bytes.Buffer
		e = NewEncoder(&out)
		if err := e.WriteToken(tok); err != nil || out.String() != tt.in+"\n" {
			t.Errorf("Scalar(%q) encoded as %q, %v, want the text as a plain scalar", tt.in, out.String(), err)
		}
	}

	// Typed accessors work on the resolved kinds.
	if n, err := Scalar("8080").Int(); n != 8080 || err != nil {
		t.Errorf("Scalar(\"8080\").Int() = %v, %v", n, err)
	}
	if n, err := Scalar("0x1F").Uint(); n != 31 || err != nil {
		t.Errorf("Scalar(\"0x1F\").Uint() = %v, %v", n, err)
	}
	if f, err := Scalar("-.inf").Float(); !math.IsInf(f, -1) || err != nil {
		t.Errorf("Scalar(\"-.inf\").Float() = %v, %v", f, err)
	}
	if !Scalar("TRUE").Bool() || Scalar("False").Bool() {
		t.Errorf("Scalar booleans have the wrong value")
	}
	if !Scalar("8080").IsInt() || Scalar("8080.0").IsInt() {
		t.Errorf("Scalar IsInt is wrong")
	}
	if tok := String(""); tok.Kind() != KindString {
		t.Errorf("String(\"\") kind = %v, want KindString", tok.Kind())
	}
}

// TestParseNumbers checks parseInt, parseUint and parseFloat, including their
// errors, truncation and saturation.
func TestParseNumbers(t *testing.T) {
	ints := []struct {
		in      string
		want    int64
		wantErr error
	}{
		{"0", 0, nil},
		{"-12", -12, nil},
		{"+12", 12, nil},
		{"007", 7, nil},
		{"0o17", 15, nil},
		{"0x1F", 31, nil},
		{"0x7FFFFFFFFFFFFFFF", math.MaxInt64, nil},
		{"0x8000000000000000", math.MaxInt64, strconv.ErrRange},
		{"9223372036854775807", math.MaxInt64, nil},
		{"9223372036854775808", math.MaxInt64, strconv.ErrRange},
		{"-9223372036854775808", math.MinInt64, nil},
		{"-9223372036854775809", math.MinInt64, strconv.ErrRange},
		{"1.5", 1, strconv.ErrSyntax},
		{"-2.9", -2, strconv.ErrSyntax},
		{"abc", 0, strconv.ErrSyntax},
	}
	for _, tt := range ints {
		got, err := parseInt(tt.in)
		if got != tt.want || !errors.Is(err, tt.wantErr) || (err == nil) != (tt.wantErr == nil) {
			t.Errorf("parseInt(%q) = (%v, %v), want (%v, %v)", tt.in, got, err, tt.want, tt.wantErr)
		}
	}

	uints := []struct {
		in      string
		want    uint64
		wantErr error
	}{
		{"0", 0, nil},
		{"-0", 0, nil},
		{"+5", 5, nil},
		{"0xFFFFFFFFFFFFFFFF", math.MaxUint64, nil},
		{"0x10000000000000000", math.MaxUint64, strconv.ErrRange},
		{"18446744073709551616", math.MaxUint64, strconv.ErrRange},
		{"-1", 0, strconv.ErrSyntax},
		{"1e3", 1000, strconv.ErrSyntax},
	}
	for _, tt := range uints {
		got, err := parseUint(tt.in)
		if got != tt.want || !errors.Is(err, tt.wantErr) || (err == nil) != (tt.wantErr == nil) {
			t.Errorf("parseUint(%q) = (%v, %v), want (%v, %v)", tt.in, got, err, tt.want, tt.wantErr)
		}
	}

	floats := []struct {
		in      string
		want    float64
		wantErr error
	}{
		{"0", 0, nil},
		{"1.5", 1.5, nil},
		{"-.5", -0.5, nil},
		{"1.", 1, nil},
		{"1e3", 1000, nil},
		{"0x10", 16, nil},
		{"0o10", 8, nil},
		{"0x1FFFFFFFFFFFFFFFF", 0x1FFFFFFFFFFFFFFFF, nil},
		{".inf", math.Inf(+1), nil},
		{"-.Inf", math.Inf(-1), nil},
		{"1e999", math.Inf(+1), strconv.ErrRange},
		{"x", 0, strconv.ErrSyntax},
	}
	for _, tt := range floats {
		got, err := parseFloat(tt.in)
		if got != tt.want || !errors.Is(err, tt.wantErr) || (err == nil) != (tt.wantErr == nil) {
			t.Errorf("parseFloat(%q) = (%v, %v), want (%v, %v)", tt.in, got, err, tt.want, tt.wantErr)
		}
	}
	if got, err := parseFloat(".nan"); !math.IsNaN(got) || err != nil {
		t.Errorf("parseFloat(.nan) = (%v, %v), want (NaN, nil)", got, err)
	}
}

// TestAppendFloat checks that appendFloat writes the shortest form that
// resolves to a float.
func TestAppendFloat(t *testing.T) {
	tests := []struct {
		in   float64
		bits int
		want string
	}{
		{0, 64, "0.0"},
		{math.Copysign(0, -1), 64, "-0.0"},
		{1, 64, "1.0"},
		{-2, 64, "-2.0"},
		{1.5, 64, "1.5"},
		{0.1, 64, "0.1"},
		{0.1, 32, "0.1"},
		{1e20, 64, "100000000000000000000.0"},
		{1e21, 64, "1e+21"},
		{1e-7, 64, "1e-7"},
		{1.25e-300, 64, "1.25e-300"},
		{math.Inf(+1), 64, ".inf"},
		{math.Inf(-1), 64, "-.inf"},
		{math.NaN(), 64, ".nan"},
	}
	for _, tt := range tests {
		got := string(appendFloat(nil, tt.in, tt.bits))
		if got != tt.want {
			t.Errorf("appendFloat(%v, %d) = %q, want %q", tt.in, tt.bits, got, tt.want)
		}
		if resolvePlain(got) != KindNumber || classifyNumber(got).isInt() {
			t.Errorf("appendFloat(%v) = %q does not resolve as a float", tt.in, got)
		}
		if f, err := parseFloat(got); err != nil || (f != tt.in && !math.IsNaN(tt.in) && tt.bits == 64) {
			t.Errorf("parseFloat(%q) = (%v, %v), want %v", got, f, err, tt.in)
		}
	}
}

// TestResolveAllocs checks that resolving and parsing a number does not
// allocate.
func TestResolveAllocs(t *testing.T) {
	skipAllocsUnderRace(t)
	b := []byte("0x1F")
	allocs := testing.AllocsPerRun(100, func() {
		s := unsafeString(b)
		if resolvePlain(s) != KindNumber {
			t.Fatal("unexpected kind")
		}
		if _, err := parseInt(s); err != nil {
			t.Fatal(err)
		}
		if _, err := parseFloat(s); err != nil {
			t.Fatal(err)
		}
	})
	if allocs > 0 {
		t.Errorf("allocs = %v, want 0", allocs)
	}
}
