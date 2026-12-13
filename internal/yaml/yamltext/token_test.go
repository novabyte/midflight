// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unsafe"
)

// newRawToken constructs a Token whose text borrows raw, as the Decoder
// does for the tokens it returns.
func newRawToken(kind Kind, style Style, raw []byte, tag, anchor string) Token {
	return Token{kind: kind, style: style, repr: reprBorrowed, str: unsafeString(raw), tag: tag, anchor: anchor}
}

// TestTokenAccessors checks the accessor and number methods of constructed
// tokens.
func TestTokenAccessors(t *testing.T) {
	if got := Int(-5).String(); got != "-5" {
		t.Errorf("Int(-5).String() = %q", got)
	}
	if got := Uint(math.MaxUint64).String(); got != "18446744073709551615" {
		t.Errorf("Uint(max).String() = %q", got)
	}
	if got := Float(2).String(); got != "2.0" {
		t.Errorf("Float(2).String() = %q", got)
	}
	if got := Float32(0.1).String(); got != "0.1" {
		t.Errorf("Float32(0.1).String() = %q", got)
	}
	if got := Null.String(); got != "null" {
		t.Errorf("Null.String() = %q", got)
	}
	if got := BeginMapping.String(); got != "{" {
		t.Errorf("BeginMapping.String() = %q", got)
	}
	if got := Alias("a").String(); got != "a" || Alias("a").Kind() != KindAlias {
		t.Errorf("Alias(a) = %q (%v)", got, Alias("a").Kind())
	}
	if !Bool(true).Bool() || Bool(false).Bool() {
		t.Errorf("Bool round trip failed")
	}

	tok := String("x").WithTag("!!str").WithAnchor("a").WithStyle(StyleDoubleQuoted)
	if tok.Tag() != TagStr || tok.Anchor() != "a" || tok.Style() != StyleDoubleQuoted {
		t.Errorf("properties = (%q, %q, %v)", tok.Tag(), tok.Anchor(), tok.Style())
	}
	if got := String("x").WithTag("!local").Tag(); got != "!local" {
		t.Errorf("local tag = %q", got)
	}

	if v, err := Float(3).Int(); v != 3 || err != nil {
		t.Errorf("Float(3).Int() = (%v, %v)", v, err)
	}
	if _, err := Float(3.5).Int(); !errors.Is(err, strconv.ErrSyntax) {
		t.Errorf("Float(3.5).Int() error = %v", err)
	}
	if _, err := Int(-1).Uint(); !errors.Is(err, strconv.ErrSyntax) {
		t.Errorf("Int(-1).Uint() error = %v", err)
	}
	if v, err := Uint(math.MaxUint64).Int(); v != math.MaxInt64 || !errors.Is(err, strconv.ErrRange) {
		t.Errorf("Uint(max).Int() = (%v, %v)", v, err)
	}
	if v, err := Float(1e300).Uint(); v != math.MaxUint64 || !errors.Is(err, strconv.ErrRange) {
		t.Errorf("Float(1e300).Uint() = (%v, %v)", v, err)
	}
}

// TestRawToken checks the number methods of a token made by newRawToken.
func TestRawToken(t *testing.T) {
	buf := []byte("0x10")
	tok := newRawToken(KindNumber, StylePlain, buf, "", "")
	if v, err := tok.Int(); v != 16 || err != nil {
		t.Errorf("Int() = (%v, %v)", v, err)
	}
	if v, err := tok.Float(); v != 16 || err != nil {
		t.Errorf("Float() = (%v, %v)", v, err)
	}
	if !tok.isInt() {
		t.Errorf("isInt() = false")
	}
	clone := tok.Clone()
	copy(buf, "0x20")
	if got := clone.String(); got != "0x10" {
		t.Errorf("Clone().String() = %q after buffer reuse", got)
	}
	if got := tok.String(); got != "0x20" {
		t.Errorf("String() = %q, want view of the decoder buffer", got)
	}
}

// TestTokenSize checks that Token stays at most 64 bytes.
func TestTokenSize(t *testing.T) {
	if n := unsafe.Sizeof(Token{}); n > 64 {
		t.Errorf("Token is %d bytes, want at most 64", n)
	}
}

// TestTokenCloneOwnership checks that Clone and String of a decoded token share
// no memory with the input or the Decoder, and that the property and style
// methods return independent copies that keep the number class.
func TestTokenCloneOwnership(t *testing.T) {
	in := []byte("{k: &a !!int 0x10, s: \"a\\tb\", p: plain}")
	d := new(Decoder)
	d.reset(in, nil)
	inside := func(s string) bool {
		p := uintptr(unsafe.Pointer(unsafe.StringData(s)))
		start := uintptr(unsafe.Pointer(&in[0]))
		return p >= start && p < start+uintptr(len(in))
	}
	var kept []Token
	var views []string
	for {
		tok, err := d.ReadToken()
		if err != nil {
			break
		}
		if s, ok := tok.text(); ok && s != "" {
			views = append(views, s)
			if c := tok.Clone(); inside(c.str) || c.repr != reprString {
				t.Errorf("Clone of %q shares the input or is not owned (repr %d)", s, c.repr)
			}
			if inside(tok.String()) {
				t.Errorf("String of %q shares the input", s)
			}
		}
		kept = append(kept, tok.Clone())
	}
	if len(views) == 0 || !inside(views[0]) {
		t.Fatalf("decoded keys do not borrow the input: %q", views)
	}
	for i := range in {
		in[i] = 'X'
	}
	var got []string
	for _, tok := range kept {
		got = append(got, tok.String())
	}
	want := []string{"{", "k", "0x10", "s", "a\tb", "p", "plain", "}"}
	if !slices.Equal(got, want) {
		t.Errorf("cloned tokens = %q, want %q", got, want)
	}

	num := kept[2]
	if num.Tag() != TagInt || num.Anchor() != "a" || num.class == notNumber {
		t.Fatalf("number token = %q %q class %d", num.Tag(), num.Anchor(), num.class)
	}
	if v, err := num.Int(); v != 16 || err != nil {
		t.Errorf("cloned Int() = (%v, %v)", v, err)
	}
	styled := num.WithStyle(StyleDoubleQuoted).WithAnchor("b")
	if styled.class != num.class || styled.Tag() != TagInt || styled.Anchor() != "b" || styled.Style() != StyleDoubleQuoted {
		t.Errorf("WithStyle/WithAnchor = class %d tag %q anchor %q style %v", styled.class, styled.Tag(), styled.Anchor(), styled.Style())
	}
	if num.Anchor() != "a" || num.Style() != StylePlain {
		t.Errorf("WithAnchor/WithStyle modified the original token")
	}
	retagged := num.WithTag("!!float")
	if retagged.class != notNumber || retagged.IsInt() || num.Tag() != TagInt || !num.IsInt() {
		t.Errorf("WithTag: class %d IsInt %v, original tag %q", retagged.class, retagged.IsInt(), num.Tag())
	}
}

// TestTokenPanics checks that Int panics for a token that is not a number.
func TestTokenPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Errorf("String(\"x\").Int() did not panic")
		}
	}()
	String("x").Int()
}

// TestTokenIsInt checks IsInt for decoded and constructed numbers, with and
// without tags.
func TestTokenIsInt(t *testing.T) {
	decoded := []struct {
		in   string
		want bool
	}{
		{"1", true},
		{"-42", true},
		{"+7", true},
		{"007", true},
		{"0o17", true},
		{"0x1F", true},
		{"99999999999999999999999", true},
		{"1.0", false},
		{"1.", false},
		{".5", false},
		{"1e3", false},
		{".inf", false},
		{"-.Inf", false},
		{".nan", false},
		{"!!float 1", false},
		{"!!float -0", false},
		{"!!float 1.5", false},
		{"!!int 1", true},
		{"!!int 0x10", true},
		{"!!int 0o7", true},
		{"tag:yaml.org,2002:int 1", false}, // not a tag: the string "tag:..."
		{"!<tag:yaml.org,2002:float> 2", false},
		{"!<tag:yaml.org,2002:int> 2", true},
		{"'1'", false},
		{"\"1\"", false},
		{"!!str 1", false},
		{"! 1", false},
		{"!custom 1", false},
		{"true", false},
		{"null", false},
		{"---", false},
		{"abc", false},
		{"0x", false},
		{"1_000", false},
		{"[1]", false},
		{"{1: 2}", false},
	}
	for _, tt := range decoded {
		d := NewDecoder(strings.NewReader(tt.in))
		tok, err := d.ReadToken()
		if err != nil {
			t.Fatalf("%q: %v", tt.in, err)
		}
		if got := tok.IsInt(); got != tt.want {
			t.Errorf("IsInt of decoded %q (%s) = %v, want %v", tt.in, tokenString(tok), got, tt.want)
		}
		if got := tok.Clone().IsInt(); got != tt.want {
			t.Errorf("IsInt of cloned %q = %v, want %v", tt.in, got, tt.want)
		}
	}

	constructed := []struct {
		name string
		tok  Token
		want bool
	}{
		{"Int", Int(-1), true},
		{"Uint", Uint(math.MaxUint64), true},
		{"Float", Float(1), false},
		{"Float32", Float32(1), false},
		{"FloatInf", Float(math.Inf(1)), false},
		{"String", String("1"), false},
		{"ScalarHex", Scalar("0xFF"), true},
		{"ScalarFloat", Scalar("1.0"), false},
		{"ScalarString", Scalar("abc"), false},
		{"ScalarWithFloatTag", Scalar("1").WithTag("!!float"), false},
		{"ScalarWithIntTag", Scalar("0x10").WithTag("!!int"), true},
		{"IntWithFloatTag", Int(1).WithTag("!!float"), false},
		{"IntWithIntTag", Int(1).WithTag("!!int"), true},
		{"StringWithIntTag", String("1").WithTag("!!int"), false},
		{"Null", Null, false},
		{"True", True, false},
		{"BeginMapping", BeginMapping, false},
		{"Alias", Alias("a"), false},
		{"Zero", Token{}, false},
	}
	for _, tt := range constructed {
		if got := tt.tok.IsInt(); got != tt.want {
			t.Errorf("%s: IsInt = %v, want %v", tt.name, got, tt.want)
		}
	}
}
