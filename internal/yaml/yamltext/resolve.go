// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"math"
	"strconv"
	"unsafe"
)

// This file decides the kind of a scalar from its tag, style and content
// under the YAML 1.2 core schema (10.3), and checks explicit tags against
// the kind of a node.

// Tags of the YAML 1.2 failsafe, JSON and core schemas, together with the
// widely used binary tag from the YAML type repository.
const (
	TagMap    = "tag:yaml.org,2002:map"
	TagSeq    = "tag:yaml.org,2002:seq"
	TagStr    = "tag:yaml.org,2002:str"
	TagNull   = "tag:yaml.org,2002:null"
	TagBool   = "tag:yaml.org,2002:bool"
	TagInt    = "tag:yaml.org,2002:int"
	TagFloat  = "tag:yaml.org,2002:float"
	TagBinary = "tag:yaml.org,2002:binary"
)

// tagPrefix is the prefix bound to the "!!" secondary tag handle by default.
const tagPrefix = "tag:yaml.org,2002:"

// unsafeString returns a string sharing memory with b. The result must not
// be retained beyond the lifetime of b's contents.
func unsafeString(b []byte) string {
	return unsafe.String(unsafe.SliceData(b), len(b))
}

// numberClass classifies the content of a scalar by the integer and
// floating-point regular expressions of the YAML 1.2 core schema.
type numberClass uint8

const (
	notNumber   numberClass = iota
	intDecimal              // [-+]? [0-9]+
	intOctal                // 0o [0-7]+
	intHex                  // 0x [0-9a-fA-F]+
	floatNumber             // [-+]? ( \. [0-9]+ | [0-9]+ ( \. [0-9]* )? ) ( [eE] [-+]? [0-9]+ )?
	floatInf                // [-+]? ( \.inf | \.Inf | \.INF )
	floatNaN                // \.nan | \.NaN | \.NAN
)

func (c numberClass) isInt() bool   { return c == intDecimal || c == intOctal || c == intHex }
func (c numberClass) isFloat() bool { return c >= floatNumber }

// numberClassOf returns the class of a number with the given explicit tag
// ("" if none) and content as resolved by the Decoder: the content of a
// "!!float" decimal integer is a float.
func numberClassOf(tag, s string) numberClass {
	c := classifyNumber(s)
	if c == intDecimal && tag == TagFloat {
		c = floatNumber
	}
	return c
}

func isDigit(c byte) bool { return '0' <= c && c <= '9' }

func isHexDigit(c byte) bool {
	return isDigit(c) || ('a' <= c && c <= 'f') || ('A' <= c && c <= 'F')
}

// hexDigitValue returns the value of a validated hexadecimal digit.
func hexDigitValue(c byte) byte {
	switch {
	case isDigit(c):
		return c - '0'
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10
	default:
		return c - 'A' + 10
	}
}

// classifyNumber classifies s according to the YAML 1.2 core schema.
func classifyNumber(s string) numberClass {
	n := len(s)
	if n == 0 {
		return notNumber
	}
	if n > 2 && s[0] == '0' {
		switch s[1] {
		case 'o':
			for i := 2; i < n; i++ {
				if s[i] < '0' || s[i] > '7' {
					return notNumber
				}
			}
			return intOctal
		case 'x':
			for i := 2; i < n; i++ {
				if !isHexDigit(s[i]) {
					return notNumber
				}
			}
			return intHex
		}
	}

	i := 0
	if s[0] == '+' || s[0] == '-' {
		i++
	}
	if i == n {
		return notNumber
	}
	if s[i] == '.' {
		switch s[i+1:] {
		case "inf", "Inf", "INF":
			return floatInf
		case "nan", "NaN", "NAN":
			if i == 0 {
				return floatNaN
			}
			return notNumber
		}
	}

	start := i
	for i < n && isDigit(s[i]) {
		i++
	}
	intDigits := i - start
	if i == n {
		return intDecimal
	}
	if s[i] == '.' {
		i++
		fracStart := i
		for i < n && isDigit(s[i]) {
			i++
		}
		if intDigits == 0 && i == fracStart {
			return notNumber
		}
	} else if intDigits == 0 {
		return notNumber
	}
	if i < n && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < n && (s[i] == '+' || s[i] == '-') {
			i++
		}
		expStart := i
		for i < n && isDigit(s[i]) {
			i++
		}
		if i == expStart {
			return notNumber
		}
	}
	if i != n {
		return notNumber
	}
	return floatNumber
}

// ResolveKind returns the kind that an untagged plain scalar with the given
// text resolves to under the YAML 1.2 core schema (10.3.2):
//
//   - [KindNull] for "", "~", "null", "Null" and "NULL";
//   - [KindTrue] for "true", "True" and "TRUE";
//   - [KindFalse] for "false", "False" and "FALSE";
//   - [KindNumber] for decimal integers ("8080", "-1"), "0o" octal and
//     "0x" hexadecimal integers, floats ("1.5", "1e3", ".5"), and
//     ".inf", "-.inf", ".nan" and their other capitalizations;
//   - [KindString] for everything else, including "yes", "0b1", "1_000"
//     and "-.nan".
//
// It does not check that text could be written as a plain scalar (for
// example, "a: b" is a [KindString] that needs quotes).
func ResolveKind(text string) Kind {
	return resolvePlain(text)
}

// resolvePlain returns the kind of an untagged plain scalar with content s
// according to the YAML 1.2 core schema.
func resolvePlain(s string) Kind {
	k, _ := resolvePlainClass(s)
	return k
}

// resolvePlainClass is like resolvePlain but also returns the number class
// of a [KindNumber] scalar.
func resolvePlainClass(s string) (Kind, numberClass) {
	if len(s) == 0 {
		return KindNull, notNumber
	}
	switch s[0] {
	case '~':
		if len(s) == 1 {
			return KindNull, notNumber
		}
	case 'n', 'N':
		if isNull(s) {
			return KindNull, notNumber
		}
	case 't', 'T':
		if s == "true" || s == "True" || s == "TRUE" {
			return KindTrue, notNumber
		}
	case 'f', 'F':
		if s == "false" || s == "False" || s == "FALSE" {
			return KindFalse, notNumber
		}
	case '+', '-', '.', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		if c := classifyNumber(s); c != notNumber {
			return KindNumber, c
		}
	}
	return KindString, notNumber
}

// resolveUntagged returns the kind and number class of an untagged scalar
// with the given style and content s: a plain scalar is resolved by
// resolvePlainClass, and any other scalar is a string.
func resolveUntagged(style Style, s string) (Kind, numberClass) {
	if style == StylePlain {
		return resolvePlainClass(s)
	}
	return KindString, notNumber
}

// resolveTagged returns the kind and number class of a scalar with the
// explicit tag and content s, and reports whether s is valid for the tag
// (10.3.2). The content of !!null, !!bool, !!int and !!float must match
// their regular expression, and !!map and !!seq never apply to a scalar.
// The non-specific tag "!" and all other tags resolve to a string.
func resolveTagged(tag, s string) (Kind, numberClass, bool) {
	switch tag {
	case TagNull:
		return KindNull, notNumber, isNull(s)
	case TagBool:
		v, ok := parseBool(s)
		if v {
			return KindTrue, notNumber, ok
		}
		return KindFalse, notNumber, ok
	case TagInt:
		c := classifyNumber(s)
		return KindNumber, c, c.isInt()
	case TagFloat:
		c := numberClassOf(TagFloat, s)
		return KindNumber, c, c.isFloat()
	case TagMap, TagSeq:
		return KindInvalid, notNumber, false
	}
	return KindString, notNumber, true
}

// collectionTagMatches reports whether a collection of the given kind
// ([KindBeginMapping] or [KindBeginSequence]) may have the explicit tag. A
// core schema tag must denote that kind of node (10.3.2); other tags are
// not checked.
func collectionTagMatches(tag string, kind Kind) bool {
	switch tag {
	case TagStr, TagNull, TagBool, TagInt, TagFloat, TagBinary:
		return false
	case TagMap:
		return kind == KindBeginMapping
	case TagSeq:
		return kind == KindBeginSequence
	}
	return true
}

// isNull reports whether s matches the core schema null regular expression,
// including the empty string.
func isNull(s string) bool {
	switch s {
	case "", "~", "null", "Null", "NULL":
		return true
	}
	return false
}

// parseBool parses s according to the core schema bool regular expression.
func parseBool(s string) (v, ok bool) {
	switch s {
	case "true", "True", "TRUE":
		return true, true
	case "false", "False", "FALSE":
		return false, true
	}
	return false, false
}

// parseUintDigits parses s, which holds only digits of base, as an
// unsigned integer. On overflow it saturates to math.MaxUint64 and reports
// false.
func parseUintDigits(s string, base uint64) (uint64, bool) {
	var v uint64
	for i := 0; i < len(s); i++ {
		d := uint64(hexDigitValue(s[i]))
		if v > (math.MaxUint64-d)/base {
			return math.MaxUint64, false
		}
		v = v*base + d
	}
	return v, true
}

// parseIntegral parses s, which must have been classified as an integer,
// into its sign and absolute value. It reports false on overflow.
func parseIntegral(s string, class numberClass) (neg bool, abs uint64, ok bool) {
	switch class {
	case intOctal:
		abs, ok = parseUintDigits(s[2:], 8)
	case intHex:
		abs, ok = parseUintDigits(s[2:], 16)
	default:
		switch s[0] {
		case '-':
			neg, s = true, s[1:]
		case '+':
			s = s[1:]
		}
		abs, ok = parseUintDigits(s, 10)
	}
	return neg, abs, ok
}

// parseInt parses s as a core schema integer into an int64. It reports an
// error matching [strconv.ErrSyntax] if s is not an integer (a float is
// then truncated toward zero), and [strconv.ErrRange] if it is out of
// range (the value is then saturated).
func parseInt(s string) (int64, error) {
	return parseIntClass(s, classifyNumber(s))
}

// parseIntClass is like parseInt for s of the given class.
func parseIntClass(s string, class numberClass) (int64, error) {
	switch {
	case class.isInt():
		neg, abs, ok := parseIntegral(s, class)
		switch {
		case neg && (!ok || abs > -math.MinInt64):
			return math.MinInt64, newNumError("Int", s, strconv.ErrRange)
		case neg:
			return -int64(abs), nil
		case !ok || abs > math.MaxInt64:
			return math.MaxInt64, newNumError("Int", s, strconv.ErrRange)
		default:
			return int64(abs), nil
		}
	case class.isFloat():
		f, _ := parseFloatClass(s, class)
		return f64toi64(f), newNumError("Int", s, strconv.ErrSyntax)
	default:
		return 0, newNumError("Int", s, strconv.ErrSyntax)
	}
}

// parseUint parses s as a core schema integer into a uint64. It reports an
// error matching [strconv.ErrSyntax] if s is not a non-negative integer,
// and [strconv.ErrRange] if it is out of range (the value is then
// saturated).
func parseUint(s string) (uint64, error) {
	return parseUintClass(s, classifyNumber(s))
}

// parseUintClass is like parseUint for s of the given class.
func parseUintClass(s string, class numberClass) (uint64, error) {
	switch {
	case class.isInt():
		neg, abs, ok := parseIntegral(s, class)
		switch {
		case neg && abs != 0:
			return 0, newNumError("Uint", s, strconv.ErrSyntax)
		case !ok:
			return math.MaxUint64, newNumError("Uint", s, strconv.ErrRange)
		default:
			return abs, nil
		}
	case class.isFloat():
		f, _ := parseFloatClass(s, class)
		return f64tou64(f), newNumError("Uint", s, strconv.ErrSyntax)
	default:
		return 0, newNumError("Uint", s, strconv.ErrSyntax)
	}
}

// parseFloat parses s as a core schema integer or float into a float64. It
// reports an error matching [strconv.ErrSyntax] if s is not a number, and
// [strconv.ErrRange] if it overflows (it then returns ±Inf).
func parseFloat(s string) (float64, error) {
	return parseFloatClass(s, classifyNumber(s))
}

// parseFloatClass is like parseFloat for s of the given class.
func parseFloatClass(s string, class numberClass) (float64, error) {
	switch class {
	case intOctal, intHex:
		if _, abs, ok := parseIntegral(s, class); ok {
			return float64(abs), nil
		}
		// Integers overflowing uint64 do not necessarily overflow float64.
		base := 16.0
		if class == intOctal {
			base = 8.0
		}
		var f float64
		for i := 2; i < len(s); i++ {
			f = f*base + float64(hexDigitValue(s[i]))
		}
		return f, nil
	case intDecimal, floatNumber:
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return f, newNumError("Float", s, strconv.ErrRange)
		}
		return f, nil
	case floatInf:
		if s[0] == '-' {
			return math.Inf(-1), nil
		}
		return math.Inf(+1), nil
	case floatNaN:
		return math.NaN(), nil
	default:
		return 0, newNumError("Float", s, strconv.ErrSyntax)
	}
}

func f64toi64(f float64) int64 {
	switch {
	case math.IsNaN(f):
		return 0
	case f >= math.MaxInt64:
		return math.MaxInt64
	case f <= math.MinInt64:
		return math.MinInt64
	default:
		return int64(f)
	}
}

func f64tou64(f float64) uint64 {
	switch {
	case math.IsNaN(f), f <= 0:
		return 0
	case f >= math.MaxUint64:
		return math.MaxUint64
	default:
		return uint64(f)
	}
}

// appendFloat appends a representation of f that resolves to a float
// according to the YAML 1.2 core schema, using the shortest decimal
// representation that round-trips for the given bit size.
func appendFloat(dst []byte, f float64, bits int) []byte {
	switch {
	case math.IsNaN(f):
		return append(dst, ".nan"...)
	case math.IsInf(f, +1):
		return append(dst, ".inf"...)
	case math.IsInf(f, -1):
		return append(dst, "-.inf"...)
	}
	start := len(dst)
	abs := math.Abs(f)
	if abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		dst = strconv.AppendFloat(dst, f, 'e', -1, bits)
		// Trim the leading zero of a two digit negative exponent
		// (e.g., "1e-07" becomes "1e-7").
		if n := len(dst); n-start >= 4 && dst[n-4] == 'e' && dst[n-3] == '-' && dst[n-2] == '0' {
			dst[n-2] = dst[n-1]
			dst = dst[:n-1]
		}
		return dst
	}
	dst = strconv.AppendFloat(dst, f, 'f', -1, bits)
	for _, c := range dst[start:] {
		if c == '.' {
			return dst
		}
	}
	// Ensure an integral float does not resolve as an integer.
	return append(dst, ".0"...)
}

// numError is the error returned by the numeric accessors of [Token].
type numError struct {
	accessor string
	quoted   string // the text of the token, quoted (see quoteText)
	err      error
}

func newNumError(accessor, value string, err error) error {
	return &numError{accessor: accessor, quoted: quoteText(value), err: err}
}

func (e *numError) Error() string {
	return "yaml: " + e.accessor + "(" + e.quoted + "): " + e.err.Error()
}

func (e *numError) Unwrap() error { return e.err }
