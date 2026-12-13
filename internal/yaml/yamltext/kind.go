// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2020 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

package yamltext

import "strconv"

// A Kind represents the kind of a YAML token.
//
// Scalar kinds are resolved with the YAML 1.2 core schema:
//   - an untagged plain scalar is classified by its content ("null", "~"
//     and "" are [KindNull], "true" is [KindTrue], "0x1F" and ".inf" are
//     [KindNumber]);
//   - any other untagged scalar is a [KindString];
//   - a tagged scalar is classified by its tag ("!!int" is [KindNumber]; an
//     unknown tag gives [KindString]).
//
// As in jsontext, a kind is a single byte, a character that commonly
// starts the token.
type Kind byte

const (
	KindInvalid       Kind = 0   // invalid kind
	KindNull          Kind = 'n' // null scalar
	KindFalse         Kind = 'f' // false scalar
	KindTrue          Kind = 't' // true scalar
	KindString        Kind = '"' // string scalar
	KindNumber        Kind = '0' // int or float scalar
	KindBeginMapping  Kind = '{' // begin mapping
	KindEndMapping    Kind = '}' // end mapping
	KindBeginSequence Kind = '[' // begin sequence
	KindEndSequence   Kind = ']' // end sequence
	KindAlias         Kind = '*' // alias to an anchored node
)

// String prints the kind in a humanly readable fashion.
func (k Kind) String() string {
	switch k {
	case KindNull:
		return "null"
	case KindFalse:
		return "false"
	case KindTrue:
		return "true"
	case KindString:
		return "string"
	case KindNumber:
		return "number"
	case KindBeginMapping:
		return "{"
	case KindEndMapping:
		return "}"
	case KindBeginSequence:
		return "["
	case KindEndSequence:
		return "]"
	case KindAlias:
		return "alias"
	default:
		return "<invalid yamltext.Kind: " + strconv.QuoteRune(rune(k)) + ">"
	}
}

// isScalar reports whether k is a scalar kind.
func (k Kind) isScalar() bool {
	switch k {
	case KindNull, KindFalse, KindTrue, KindString, KindNumber:
		return true
	}
	return false
}

// A Style is the presentation style of a node.
//
// A [Decoder] reports the style used in the input. An [Encoder] takes the
// style of a token as a preference. It falls back to another style if the
// requested one cannot represent the content or is not allowed where the
// token goes (such as block style inside a flow collection).
type Style uint8

const (
	// StyleAny is the zero value, which lets the Encoder choose a style.
	StyleAny Style = iota

	// Scalar styles.
	StylePlain        // unquoted
	StyleSingleQuoted // 'single quoted'
	StyleDoubleQuoted // "double quoted"
	StyleLiteral      // | block scalar
	StyleFolded       // > block scalar

	// Collection styles.
	StyleFlow  // [a, b] or {a: b}
	StyleBlock // indentation based
)

// String prints the style in a humanly readable fashion.
func (s Style) String() string {
	switch s {
	case StyleAny:
		return "any"
	case StylePlain:
		return "plain"
	case StyleSingleQuoted:
		return "single-quoted"
	case StyleDoubleQuoted:
		return "double-quoted"
	case StyleLiteral:
		return "literal"
	case StyleFolded:
		return "folded"
	case StyleFlow:
		return "flow"
	case StyleBlock:
		return "block"
	default:
		return "<invalid yamltext.Style: " + strconv.Itoa(int(s)) + ">"
	}
}
