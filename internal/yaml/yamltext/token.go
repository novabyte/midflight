// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2020 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

package yamltext

import (
	"math"
	"strconv"
	"strings"
)

// nonComparable prevents a struct from being comparable with ==.
type nonComparable [0]func()

// requireKeyedLiterals prevents a struct from being constructed with
// unkeyed composite literals.
type requireKeyedLiterals struct{}

// Token represents a lexical YAML token, which may be one of the following:
//   - a scalar (null, false, true, string or number)
//   - the start or end of a mapping
//   - the start or end of a sequence
//   - an alias to an anchored node
//
// A scalar or the start of a collection may also carry an explicit tag
// ([Token.Tag]), an anchor ([Token.Anchor]) and a presentation style
// ([Token.Style]).
//
// Within a mapping, tokens alternate between keys and values. Unlike JSON,
// a key may be any node, including a collection.
//
// A Token cannot represent an entire mapping or sequence, while a [Value]
// can. No Token represents comments or document markers; the [Decoder]
// treats each document of a stream as one top-level value.
//
// A Token returned by [Decoder.ReadToken] is only valid until the next
// call to a method of the Decoder. Use [Token.Clone] to retain it. The
// zero Token has a kind of [KindInvalid].
type Token struct {
	_ nonComparable

	kind  Kind
	style Style
	repr  tokenRepr
	class numberClass // of a decoded number, or notNumber if unknown

	num    uint64 // reprInt, reprUint, reprFloat, reprFloat32
	str    string // reprString, or reprBorrowed: valid until the next Decoder call
	tag    string
	anchor string
}

// tokenRepr records how the value of a Token is stored.
type tokenRepr uint8

const (
	reprNone     tokenRepr = iota // value is derived from the kind
	reprString                    // value is in str
	reprBorrowed                  // value is in str, which shares memory owned by a Decoder
	reprInt                       // value is int64(num)
	reprUint                      // value is num
	reprFloat                     // value is math.Float64frombits(num)
	reprFloat32                   // value is math.Float32frombits(uint32(num))
)

// Predefined tokens for the YAML null and booleans, and for the start and
// end of mappings and sequences. They have no tag, anchor or style; use
// [Token.WithTag], [Token.WithAnchor] or [Token.WithStyle] to add one.
var (
	Null          = Token{kind: KindNull}
	False         = Token{kind: KindFalse}
	True          = Token{kind: KindTrue}
	BeginMapping  = Token{kind: KindBeginMapping}
	EndMapping    = Token{kind: KindEndMapping}
	BeginSequence = Token{kind: KindBeginSequence}
	EndSequence   = Token{kind: KindEndSequence}
)

// Bool constructs a Token representing a YAML boolean.
func Bool(b bool) Token {
	if b {
		return True
	}
	return False
}

// String constructs a Token representing a YAML string. The provided
// string should contain valid UTF-8, otherwise invalid characters may be
// mangled as the Unicode replacement character.
func String(s string) Token {
	return Token{kind: KindString, repr: reprString, str: s}
}

// Int constructs a Token representing a YAML integer.
func Int(n int64) Token {
	return Token{kind: KindNumber, repr: reprInt, num: uint64(n)}
}

// Uint constructs a Token representing a YAML integer.
func Uint(n uint64) Token {
	return Token{kind: KindNumber, repr: reprUint, num: n}
}

// Float constructs a Token representing a YAML float.
// NaN and ±Inf are represented as .nan and ±.inf.
func Float(n float64) Token {
	return Token{kind: KindNumber, repr: reprFloat, num: math.Float64bits(n)}
}

// Float32 constructs a Token representing a YAML float with the shortest
// representation that round-trips as a float32.
func Float32(n float32) Token {
	return Token{kind: KindNumber, repr: reprFloat32, num: uint64(math.Float32bits(n))}
}

// Scalar constructs a Token holding text, with the kind that an untagged
// plain scalar with this text resolves to under the YAML 1.2 core schema
// (see [ResolveKind]). It gives text from outside YAML, such as an
// environment variable or a flag, the kind YAML would give it:
// Scalar("8080") is a [KindNumber] written as 8080, Scalar("true") is
// [KindTrue], Scalar("abc") is a [KindString] and Scalar("") is a
// [KindNull].
//
// [Token.String] returns text unchanged ("~" for Scalar("~"), "" for
// Scalar("")). To get a string whatever the text looks like, including an
// empty string rather than a null, use [String].
func Scalar(text string) Token {
	kind, class := resolvePlainClass(text)
	return Token{kind: kind, repr: reprString, str: text, class: class}
}

// Alias constructs a Token representing an alias to the node with the
// given anchor name (without the leading '*').
func Alias(name string) Token {
	return Token{kind: KindAlias, repr: reprString, str: name}
}

// WithTag returns a copy of t with the given explicit tag. The tag may be:
//   - a full URI, such as "tag:yaml.org,2002:str";
//   - a shorthand with the secondary handle, such as "!!str", expanded to
//     the full URI;
//   - a local tag, such as "!foo";
//   - the non-specific tag "!".
//
// An empty tag removes any explicit tag. Tags are only meaningful for
// scalars and the start of collections.
func (t Token) WithTag(tag string) Token {
	if strings.HasPrefix(tag, "!!") {
		tag = tagPrefix + tag[len("!!"):]
	}
	t.tag = tag
	t.class = notNumber // the class may depend on the tag
	return t
}

// WithAnchor returns a copy of t with the given anchor name (without the
// leading '&'). An empty name removes the anchor. Anchors are only
// meaningful for scalars and the start of collections.
func (t Token) WithAnchor(name string) Token {
	t.anchor = name
	return t
}

// WithStyle returns a copy of t with the given presentation style.
func (t Token) WithStyle(s Style) Token {
	t.style = s
	return t
}

// Kind returns the token kind.
func (t Token) Kind() Kind {
	return t.kind
}

// Style returns the presentation style of the token. A decoded token
// reports the style used in the input.
func (t Token) Style() Style {
	return t.style
}

// Tag returns the explicit tag of the token in its fully resolved form,
// such as "tag:yaml.org,2002:str" for "!!str", or "!foo" for a local tag.
// It returns "!" for the non-specific tag, and "" if there is no tag (the
// tag is then implied by [Token.Kind]).
func (t Token) Tag() string {
	return t.tag
}

// Anchor returns the anchor name of the token (without the leading '&'),
// or "" if there is none.
func (t Token) Anchor() string {
	return t.anchor
}

// Clone makes a copy of the Token such that its value remains valid even
// after a subsequent [Decoder] call.
func (t Token) Clone() Token {
	if t.repr == reprBorrowed {
		t.str = strings.Clone(t.str)
		t.repr = reprString
	}
	return t
}

// text returns the textual content of a token that has one, without
// allocating. The result must not be retained.
func (t Token) text() (string, bool) {
	if t.repr == reprString || t.repr == reprBorrowed {
		return t.str, true
	}
	return "", false
}

// Bool returns the value for a YAML boolean. It panics if the token kind
// is not a YAML boolean.
func (t Token) Bool() bool {
	switch t.kind {
	case KindTrue:
		return true
	case KindFalse:
		return false
	}
	panic("yaml: invalid token kind: " + t.kind.String())
}

// String returns the unescaped string value for a YAML scalar, after
// processing escapes, line folding and block scalar indicators. For an
// alias it returns the anchor name it refers to. For other tokens it
// returns a textual representation of the token. Numbers constructed with
// [Int], [Uint], [Float] or [Float32] are formatted so that they resolve to
// the same kind under the YAML 1.2 core schema.
func (t Token) String() string {
	switch t.repr {
	case reprString:
		return t.str
	case reprBorrowed:
		return strings.Clone(t.str)
	case reprInt:
		return strconv.FormatInt(int64(t.num), 10)
	case reprUint:
		return strconv.FormatUint(t.num, 10)
	case reprFloat:
		return string(appendFloat(nil, math.Float64frombits(t.num), 64))
	case reprFloat32:
		return string(appendFloat(nil, float64(math.Float32frombits(uint32(t.num))), 32))
	}
	switch t.kind {
	case KindNull:
		return "null"
	case KindFalse:
		return "false"
	case KindTrue:
		return "true"
	case KindBeginMapping, KindEndMapping, KindBeginSequence, KindEndSequence:
		return string(t.kind)
	case KindString, KindNumber, KindAlias:
		return ""
	}
	return "<invalid yamltext.Token>"
}

// appendText appends the textual representation of t as returned by
// [Token.String] without intermediate allocations.
func (t Token) appendText(dst []byte) []byte {
	switch t.repr {
	case reprString, reprBorrowed:
		return append(dst, t.str...)
	case reprInt:
		return strconv.AppendInt(dst, int64(t.num), 10)
	case reprUint:
		return strconv.AppendUint(dst, t.num, 10)
	case reprFloat:
		return appendFloat(dst, math.Float64frombits(t.num), 64)
	case reprFloat32:
		return appendFloat(dst, float64(math.Float32frombits(uint32(t.num))), 32)
	}
	return append(dst, t.String()...)
}

// Int returns the signed integer value for a YAML number.
//
// It reports an error that matches [strconv.ErrSyntax] (by [errors.Is]) if
// the number is not an integer in the core schema (decimal, "0o" octal or
// "0x" hexadecimal); the value is then truncated toward zero. It reports an
// error that matches [strconv.ErrRange] if the integer is outside the range
// of an int64; the value is then saturated.
//
// It panics if the token kind is not a YAML number.
func (t Token) Int() (int64, error) {
	if t.kind != KindNumber {
		panic("yaml: invalid token kind: " + t.kind.String())
	}
	switch t.repr {
	case reprInt:
		return int64(t.num), nil
	case reprUint:
		if t.num > math.MaxInt64 {
			return math.MaxInt64, newNumError("Int", t.String(), strconv.ErrRange)
		}
		return int64(t.num), nil
	case reprFloat, reprFloat32:
		f := t.float()
		i := f64toi64(f)
		switch {
		case math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f:
			return i, newNumError("Int", t.String(), strconv.ErrSyntax)
		case f >= math.MaxInt64 || f < math.MinInt64:
			return i, newNumError("Int", t.String(), strconv.ErrRange)
		}
		return i, nil
	}
	s, _ := t.text()
	return parseIntClass(s, t.numberClass(s))
}

// Uint returns the unsigned integer value for a YAML number.
//
// It reports an error that matches [strconv.ErrSyntax] (by [errors.Is]) if
// the number is not a non-negative integer in the core schema; the value is
// then truncated toward zero, and a negative value becomes zero. It reports
// an error that matches [strconv.ErrRange] if the integer is outside the
// range of a uint64; the value is then saturated.
//
// It panics if the token kind is not a YAML number.
func (t Token) Uint() (uint64, error) {
	if t.kind != KindNumber {
		panic("yaml: invalid token kind: " + t.kind.String())
	}
	switch t.repr {
	case reprUint:
		return t.num, nil
	case reprInt:
		if int64(t.num) < 0 {
			return 0, newNumError("Uint", t.String(), strconv.ErrSyntax)
		}
		return t.num, nil
	case reprFloat, reprFloat32:
		f := t.float()
		u := f64tou64(f)
		switch {
		case math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f || math.Signbit(f):
			return u, newNumError("Uint", t.String(), strconv.ErrSyntax)
		case f >= math.MaxUint64:
			return u, newNumError("Uint", t.String(), strconv.ErrRange)
		}
		return u, nil
	}
	s, _ := t.text()
	return parseUintClass(s, t.numberClass(s))
}

// Float returns the floating-point value for a YAML number, which may be
// an integer or a float in the core schema, including .inf, -.inf and
// .nan.
//
// It reports an error that matches [strconv.ErrRange] (by [errors.Is]) if
// the number overflows a float64, and returns ±Inf.
//
// It panics if the token kind is not a YAML number.
func (t Token) Float() (float64, error) {
	if t.kind != KindNumber {
		panic("yaml: invalid token kind: " + t.kind.String())
	}
	switch t.repr {
	case reprInt:
		return float64(int64(t.num)), nil
	case reprUint:
		return float64(t.num), nil
	case reprFloat, reprFloat32:
		return t.float(), nil
	}
	s, _ := t.text()
	return parseFloatClass(s, t.numberClass(s))
}

// IsInt reports whether t is a number that is an integer under the YAML 1.2
// core schema, as opposed to a float, taking its tag into account. For
// example, 1, -42, 0o17 and 0x1F are integers, while 1.0, 1e3, .inf, .nan
// and "!!float 1" are floats. Numbers constructed with [Int] or [Uint] are
// integers unless tagged with [TagFloat]; those constructed with [Float]
// or [Float32] are not. IsInt reports false if the kind is not
// [KindNumber].
func (t Token) IsInt() bool {
	return t.kind == KindNumber && t.tag != TagFloat && t.isInt()
}

// isInt reports whether a number token holds an integer according to the
// core schema and its tag, as opposed to a float (e.g. "!!float 1").
func (t Token) isInt() bool {
	switch t.repr {
	case reprInt, reprUint:
		return true
	case reprFloat, reprFloat32:
		return false
	}
	s, _ := t.text()
	return t.numberClass(s).isInt()
}

// numberClass returns the class of a number token with textual content s,
// as resolved by the Decoder or else derived from its tag and content.
func (t Token) numberClass(s string) numberClass {
	if t.class != notNumber {
		return t.class
	}
	return numberClassOf(t.tag, s)
}

func (t Token) float() float64 {
	if t.repr == reprFloat32 {
		return float64(math.Float32frombits(uint32(t.num)))
	}
	return math.Float64frombits(t.num)
}
