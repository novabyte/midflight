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

// raw constructs a token as the Decoder would report it.
func raw(kind Kind, style Style, text string) Token {
	return newRawToken(kind, style, []byte(text), "", "")
}

// emptyNull is the token for an empty node, such as the value in "key:".
var emptyNull = raw(KindNull, StylePlain, "")

func seqFlow() Token { return BeginSequence.WithStyle(StyleFlow) }

// encodeTokens writes toks with a buffered Encoder.
func encodeTokens(opts []Options, toks ...Token) (string, error) {
	var e Encoder
	e.reset(nil, nil, opts...)
	for _, tok := range toks {
		if err := e.WriteToken(tok); err != nil {
			return string(e.bytes()), err
		}
	}
	return string(e.bytes()), nil
}

var encoderTests = []struct {
	name string
	opts []Options
	toks []Token
	want string
}{
	// Scalars.
	{name: "PlainString", toks: []Token{String("hello world")}, want: "hello world\n"},
	{name: "Int", toks: []Token{Int(-12)}, want: "-12\n"},
	{name: "Uint", toks: []Token{Uint(12)}, want: "12\n"},
	{name: "Float", toks: []Token{Float(1)}, want: "1.0\n"},
	{name: "FloatInf", toks: []Token{Float(negInf)}, want: "-.inf\n"},
	{name: "Null", toks: []Token{Null}, want: "null\n"},
	{name: "Bools", toks: []Token{True, False}, want: "true\n--- false\n"},
	{name: "RawNumber", toks: []Token{raw(KindNumber, StylePlain, "0x1F")}, want: "0x1F\n"},
	{name: "RawNull", toks: []Token{raw(KindNull, StylePlain, "~")}, want: "~\n"},
	{name: "StringTrue", toks: []Token{String("true")}, want: "\"true\"\n"},
	{name: "StringNumber", toks: []Token{String("123")}, want: "\"123\"\n"},
	{name: "StringNull", toks: []Token{String("null")}, want: "\"null\"\n"},
	{name: "StringEmpty", toks: []Token{String("")}, want: "\"\"\n"},
	{name: "StringTilde", toks: []Token{String("~")}, want: "\"~\"\n"},
	{name: "StringFloatLike", toks: []Token{String(".5")}, want: "\".5\"\n"},
	{name: "StringNotNumber", toks: []Token{String("1.2.3")}, want: "1.2.3\n"},
	{name: "ColonSpace", toks: []Token{String("a: b")}, want: "\"a: b\"\n"},
	{name: "ColonEnd", toks: []Token{String("a:")}, want: "\"a:\"\n"},
	{name: "ColonEndKey", toks: []Token{BeginMapping, String("a:"), String("b:"), EndMapping, BeginMapping.WithStyle(StyleFlow), String("a:"), String("b:"), EndMapping},
		want: "a:: \"b:\"\n--- {a:: \"b:\"}\n"},
	{name: "IndicatorKeys", toks: []Token{BeginMapping, String("-"), String("-"), String("?"), String("?"), String(":"), String(":"), EndMapping},
		want: "-: \"-\"\n?: \"?\"\n:: \":\"\n"},
	{name: "ColonInside", toks: []Token{String("a:b")}, want: "a:b\n"},
	{name: "URL", toks: []Token{String("http://x.org/#f")}, want: "http://x.org/#f\n"},
	{name: "Comment", toks: []Token{String("a #b")}, want: "\"a #b\"\n"},
	{name: "DashSpace", toks: []Token{String("- a")}, want: "\"- a\"\n"},
	{name: "DashWord", toks: []Token{String("-a")}, want: "-a\n"},
	{name: "Dash", toks: []Token{String("-")}, want: "\"-\"\n"},
	{name: "Question", toks: []Token{String("?x")}, want: "?x\n"},
	{name: "Indicators", toks: []Token{String("&a"), String("*a"), String("!a"), String("%a"), String("@a"), String("`a"), String("|"), String(">"), String("'a"), String("\"a"), String("#a"), String("[a"), String("{a")},
		want: "\"&a\"\n--- \"*a\"\n--- \"!a\"\n--- \"%a\"\n--- \"@a\"\n--- \"`a\"\n--- \"|\"\n--- \">\"\n--- \"'a\"\n--- '\"a'\n--- \"#a\"\n--- \"[a\"\n--- \"{a\"\n"},
	{name: "DocumentMarker", toks: []Token{String("---"), String("... x"), String("---a")}, want: "\"---\"\n--- \"... x\"\n--- ---a\n"},
	{name: "LeadingSpace", toks: []Token{String(" a")}, want: "\" a\"\n"},
	{name: "TrailingSpace", toks: []Token{String("a ")}, want: "\"a \"\n"},
	{name: "InnerTab", toks: []Token{String("a\tb")}, want: "a\tb\n"},
	{name: "Escapes", toks: []Token{String("\x00\a\b\t\v\f\r\x1b\x01\x7f\"\\\u0085\u00a0\u2028\u2029\ufeff\ufffe")},
		want: "\"\\0\\a\\b\\t\\v\\f\\r\\e\\x01\\x7F\\\"\\\\\\N\u00a0\\L\\P\\uFEFF\\uFFFE\"\n"},
	{name: "Unicode", toks: []Token{String("héllo wörld ✓ 😀")}, want: "héllo wörld ✓ 😀\n"},
	{name: "FlowIndicatorsBlock", toks: []Token{String("a,b[c]{d}")}, want: "a,b[c]{d}\n"},

	// Requested scalar styles.
	{name: "SingleQuoted", toks: []Token{String("it's").WithStyle(StyleSingleQuoted)}, want: "'it''s'\n"},
	{name: "SingleQuotedMultiline", toks: []Token{String("a\nb").WithStyle(StyleSingleQuoted)}, want: "\"a\\nb\"\n"},
	{name: "DoubleQuoted", toks: []Token{String("a").WithStyle(StyleDoubleQuoted)}, want: "\"a\"\n"},
	{name: "PlainRejected", toks: []Token{String("a: b").WithStyle(StylePlain)}, want: "\"a: b\"\n"},
	{name: "QuotedNumberRejected", toks: []Token{Int(1).WithStyle(StyleDoubleQuoted)}, want: "1\n"},
	{name: "CoreTags", toks: []Token{BeginSequence, raw(KindNull, StylePlain, "~").WithTag("!!null"), raw(KindTrue, StylePlain, "True").WithTag("!!bool"),
		raw(KindNumber, StylePlain, "0o7").WithTag("!!int"), raw(KindNumber, StylePlain, "1").WithTag("!!float"), raw(KindString, StylePlain, "x").WithTag("!!binary"), EndSequence},
		want: "- !!null ~\n- !!bool True\n- !!int 0o7\n- !!float 1\n- !!binary x\n"},
	{name: "TaggedQuotedNumber", toks: []Token{raw(KindNumber, StyleDoubleQuoted, "1").WithTag("!!int")}, want: "!!int \"1\"\n"},
	{name: "TaggedPlainString", toks: []Token{raw(KindString, StylePlain, "1").WithTag("!!str")}, want: "!!str 1\n"},
	{name: "NonSpecificTag", toks: []Token{raw(KindString, StylePlain, "1").WithTag("!")}, want: "! 1\n"},
	{name: "LiteralRequested", toks: []Token{BeginMapping, String("a"), String("x").WithStyle(StyleLiteral), EndMapping}, want: "a: |-\n  x\n"},
	{name: "FoldedRequested", toks: []Token{BeginMapping, String("a"), String("a b\nc\n\nd\n  e\nf").WithStyle(StyleFolded), EndMapping},
		want: "a: >-\n  a b\n\n  c\n\n\n  d\n    e\n  f\n"},
	{name: "FoldedTrailingSpace", toks: []Token{BeginMapping, String("a"), String("a \nb").WithStyle(StyleFolded), EndMapping}, want: "a: |-\n  a \n  b\n"},
	{name: "LiteralInFlow", toks: []Token{seqFlow(), String("a\nb").WithStyle(StyleLiteral), EndSequence}, want: "[\"a\\nb\"]\n"},

	// Block scalars.
	{name: "LiteralStrip", toks: []Token{String("a\nb")}, want: "|-\n  a\n  b\n"},
	{name: "LiteralClip", toks: []Token{String("a\nb\n")}, want: "|\n  a\n  b\n"},
	{name: "LiteralKeep", toks: []Token{String("a\n\n")}, want: "|+\n  a\n\n"},
	{name: "LiteralKeepThenDoc", toks: []Token{String("a\n\n\n"), String("b")}, want: "|+\n  a\n\n\n--- b\n"},
	{name: "LiteralEmptyLines", toks: []Token{String("\na\n\nb")}, want: "|-\n\n  a\n\n  b\n"},
	{name: "LiteralIndicator", toks: []Token{BeginMapping, String("k"), String(" a\nb"), EndMapping}, want: "k: |2-\n   a\n  b\n"},
	{name: "LiteralIndicatorTopLevel", toks: []Token{String(" a\nb")}, want: "\" a\\nb\"\n"},
	{name: "LiteralInSequence", toks: []Token{BeginSequence, String("a\nb\n"), String("c"), EndSequence}, want: "- |\n  a\n  b\n- c\n"},
	{name: "LiteralNested", toks: []Token{BeginSequence, BeginMapping, String("k"), String("a\nb\n"), EndMapping, EndSequence}, want: "- k: |\n    a\n    b\n"},
	{name: "LiteralWhitespaceLine", toks: []Token{String("a\n  \nb")}, want: "\"a\\n  \\nb\"\n"},
	{name: "LiteralOnlyBreaks", toks: []Token{String("\n\n")}, want: "\"\\n\\n\"\n"},
	{name: "LiteralCR", toks: []Token{String("a\r\nb")}, want: "\"a\\r\\nb\"\n"},
	{name: "LiteralTabs", toks: []Token{String("\ta\nb\tc")}, want: "|-\n  \ta\n  b\tc\n"},
	{name: "LiteralTrailingTab", toks: []Token{String("\ta\nb\t")}, want: "\"\\ta\\nb\\t\"\n"},
	{name: "LiteralDocMarkers", toks: []Token{String("---\n...\n")}, want: "|\n  ---\n  ...\n"},
	{name: "LiteralWithProps", toks: []Token{BeginMapping, String("k"), String("a\nb").WithTag("!t").WithAnchor("x"), EndMapping}, want: "k: &x !t |-\n  a\n  b\n"},

	// Block collections.
	{name: "Mapping", toks: []Token{BeginMapping, String("a"), Int(1), String("b"), String("x"), EndMapping}, want: "a: 1\nb: x\n"},
	{name: "SequenceInMapping", toks: []Token{BeginMapping, String("a"), BeginSequence, String("x"), String("y"), EndSequence, String("b"), Null, EndMapping},
		want: "a:\n  - x\n  - y\nb: null\n"},
	{name: "NestedMapping", toks: []Token{BeginMapping, String("a"), BeginMapping, String("b"), BeginMapping, String("c"), String("d"), EndMapping, EndMapping, EndMapping},
		want: "a:\n  b:\n    c: d\n"},
	{name: "SequenceOfMappings", toks: []Token{BeginSequence, BeginMapping, String("a"), Int(1), String("b"), Int(2), EndMapping, BeginMapping, String("c"), Int(3), EndMapping, EndSequence},
		want: "- a: 1\n  b: 2\n- c: 3\n"},
	{name: "SequenceOfSequences", toks: []Token{BeginSequence, BeginSequence, String("a"), String("b"), EndSequence, BeginSequence, String("c"), EndSequence, EndSequence},
		want: "- - a\n  - b\n- - c\n"},
	{name: "EmptyCollections", toks: []Token{BeginMapping, String("a"), BeginMapping, EndMapping, String("b"), BeginSequence, EndSequence, EndMapping},
		want: "a: {}\nb: []\n"},
	{name: "EmptyTopLevel", toks: []Token{BeginMapping, EndMapping, BeginSequence, EndSequence}, want: "{}\n--- []\n"},
	{name: "EmptyInSequence", toks: []Token{BeginSequence, BeginSequence, EndSequence, BeginMapping, EndMapping, EndSequence}, want: "- []\n- {}\n"},
	{name: "MultipleDocuments", toks: []Token{BeginMapping, String("a"), Int(1), EndMapping, BeginSequence, Int(2), EndSequence, String("c")},
		want: "a: 1\n---\n- 2\n--- c\n"},
	{name: "Indent4", opts: []Options{WithIndent(4)}, toks: []Token{BeginMapping, String("a"), BeginMapping, String("b"), BeginSequence, String("c"), EndSequence, EndMapping, EndMapping},
		want: "a:\n    b:\n        - c\n"},
	{name: "Indent4Literal", opts: []Options{WithIndent(4)}, toks: []Token{BeginMapping, String("a"), String(" x\ny\n"), EndMapping},
		want: "a: |4\n     x\n    y\n"},
	{name: "Indent1", opts: []Options{WithIndent(1)}, toks: []Token{BeginMapping, String("a"), BeginSequence, String("c"), EndSequence, EndMapping},
		want: "a:\n - c\n"},

	// Keys.
	{name: "CollectionKey", toks: []Token{BeginMapping, BeginSequence, String("a"), String("b"), EndSequence, String("c"), EndMapping},
		want: "? - a\n  - b\n: c\n"},
	{name: "CollectionKeyAndValue", toks: []Token{BeginMapping, BeginSequence, String("a"), EndSequence, BeginMapping, String("b"), String("c"), EndMapping, EndMapping},
		want: "? - a\n: b: c\n"},
	{name: "EmptyCollectionKey", toks: []Token{BeginMapping, BeginMapping, EndMapping, String("c"), EndMapping}, want: "? {}\n: c\n"},
	{name: "FlowCollectionKey", toks: []Token{BeginMapping, seqFlow(), String("a"), EndSequence, String("c"), EndMapping}, want: "? [a]\n: c\n"},
	{name: "MultilineKey", toks: []Token{BeginMapping, String("a\nb"), String("c"), String("d"), String("e"), EndMapping}, want: "\"a\\nb\": c\nd: e\n"},
	{name: "LiteralKey", toks: []Token{BeginMapping, String("a\nb").WithStyle(StyleLiteral), String("c"), EndMapping}, want: "? |-\n  a\n  b\n: c\n"},
	{name: "LongKey", toks: []Token{BeginMapping, String(strings.Repeat("k", 1100)), String("v"), EndMapping}, want: "? " + strings.Repeat("k", 1100) + "\n: v\n"},
	{name: "LongEscapedKey", toks: []Token{BeginMapping, String(strings.Repeat("\x01", 300)), String("v"), EndMapping},
		want: "? \"" + strings.Repeat(`\x01`, 300) + "\"\n: v\n"},
	{name: "NullKey", toks: []Token{BeginMapping, Null, Int(1), emptyNull, Int(2), EndMapping}, opts: []Options{AllowDuplicateKeys(true)}, want: "null: 1\n: 2\n"},
	{name: "NumberKeys", toks: []Token{BeginMapping, Int(1), True, Float(2.5), False, EndMapping}, want: "1: true\n2.5: false\n"},
	{name: "QuotedKey", toks: []Token{BeginMapping, String("a: b"), String("c"), EndMapping}, want: "\"a: b\": c\n"},
	{name: "CompactMappingWithExplicitKey", toks: []Token{BeginSequence, BeginMapping, BeginSequence, String("a"), EndSequence, String("b"), EndMapping, EndSequence},
		want: "- ? - a\n  : b\n"},
	{name: "ExplicitKeyEmptyValue", toks: []Token{BeginMapping, BeginSequence, String("a"), EndSequence, emptyNull, EndMapping}, want: "? - a\n:\n"},

	// Empty nodes.
	{name: "EmptyValue", toks: []Token{BeginMapping, String("a"), emptyNull, String("b"), emptyNull, EndMapping}, want: "a:\nb:\n"},
	{name: "EmptyEntry", toks: []Token{BeginSequence, emptyNull, emptyNull, EndSequence}, want: "-\n-\n"},
	{name: "EmptyFlowEntry", toks: []Token{seqFlow(), emptyNull, EndSequence}, want: "[null]\n"},
	{name: "EmptyFlowValue", toks: []Token{BeginMapping.WithStyle(StyleFlow), String("a"), emptyNull, String("b"), emptyNull, EndMapping}, want: "{a:, b:}\n"},
	{name: "EmptyFlowKey", toks: []Token{BeginMapping.WithStyle(StyleFlow), emptyNull, String("a"), EndMapping}, want: "{: a}\n"},
	{name: "EmptyDocuments", toks: []Token{emptyNull, emptyNull}, want: "null\n---\n"},
	{name: "EmptyWithProps", toks: []Token{BeginMapping, String("a"), emptyNull.WithTag("!!null"), emptyNull.WithAnchor("x"), Int(1), EndMapping},
		want: "a: !!null\n&x : 1\n"},
	{name: "EmptyWithPropsFlow", toks: []Token{seqFlow(), emptyNull.WithAnchor("x"), raw(KindString, StylePlain, "").WithTag("!!str"), EndSequence},
		want: "[&x null, !!str \"\"]\n"},
	{name: "EmptyTaggedString", toks: []Token{BeginMapping, String("a"), raw(KindString, StylePlain, "").WithTag("!!str"), EndMapping}, want: "a: !!str\n"},
	{name: "EmptyDocumentWithProps", toks: []Token{emptyNull.WithTag("!!null")}, want: "!!null\n"},

	// Flow style.
	{name: "FlowStyle", opts: []Options{FlowStyle(true)},
		toks: []Token{BeginMapping, String("a"), BeginSequence, Int(1), Int(2), EndSequence, String("b"), BeginMapping, String("c"), String("d"), EndMapping, String("e"), BeginMapping, EndMapping, EndMapping},
		want: "{a: [1, 2], b: {c: d}, e: {}}\n"},
	{name: "FlowStyleDocuments", opts: []Options{FlowStyle(true)}, toks: []Token{BeginSequence, EndSequence, BeginSequence, String("x"), EndSequence},
		want: "[]\n--- [x]\n"},
	{name: "FlowInBlock", toks: []Token{BeginMapping, String("a"), seqFlow(), Int(1), BeginMapping, String("b"), String("c"), EndMapping, EndSequence, EndMapping},
		want: "a: [1, {b: c}]\n"},
	{name: "BlockInFlowStyle", opts: []Options{FlowStyle(true)}, toks: []Token{BeginMapping.WithStyle(StyleBlock), String("a"), BeginSequence, Int(1), EndSequence, EndMapping},
		want: "a: [1]\n"},
	{name: "BlockRequestInFlow", toks: []Token{seqFlow(), BeginSequence.WithStyle(StyleBlock), Int(1), EndSequence, EndSequence}, want: "[[1]]\n"},
	{name: "FlowQuoting", opts: []Options{FlowStyle(true)}, toks: []Token{BeginSequence, String("a,b"), String("[c"), String("d}"), String("a:b"), String("x y"), EndSequence},
		want: "[\"a,b\", \"[c\", \"d}\", a:b, x y]\n"},
	{name: "FlowMultiline", opts: []Options{FlowStyle(true)}, toks: []Token{BeginSequence, String("a\nb"), EndSequence, String("c\nd")},
		want: "[\"a\\nb\"]\n--- \"c\\nd\"\n"},
	{name: "FlowCollectionKey", opts: []Options{FlowStyle(true)}, toks: []Token{BeginMapping, BeginSequence, String("a"), EndSequence, String("b"), EndMapping},
		want: "{? [a]: b}\n"},
	{name: "FlowLongKey", opts: []Options{FlowStyle(true)}, toks: []Token{BeginMapping, String(strings.Repeat("k", 1100)), String("v"), EndMapping},
		want: "{? " + strings.Repeat("k", 1100) + ": v}\n"},
	{name: "FlowAliasKey", opts: []Options{FlowStyle(true)}, toks: []Token{BeginSequence, String("a").WithAnchor("x"), BeginMapping, Alias("x"), String("b"), EndMapping, EndSequence},
		want: "[&x a, {*x : b}]\n"},
	{name: "FlowProps", opts: []Options{FlowStyle(true)}, toks: []Token{BeginMapping.WithTag("!m").WithAnchor("a"), String("k"), BeginSequence.WithTag("!!seq"), EndSequence, EndMapping},
		want: "&a !m {k: !!seq []}\n"},

	// Properties and aliases.
	{name: "Anchors", toks: []Token{BeginSequence, String("a").WithAnchor("x"), Alias("x"), EndSequence}, want: "- &x a\n- *x\n"},
	{name: "AliasKey", toks: []Token{BeginMapping, String("a").WithAnchor("k"), Int(1), Alias("k"), Int(2), EndMapping}, want: "&k a: 1\n*k : 2\n"},
	{name: "TaggedMappingValue", toks: []Token{BeginMapping, String("a"), BeginMapping.WithTag("!t"), String("b"), String("c"), EndMapping, EndMapping},
		want: "a: !t\n  b: c\n"},
	{name: "TaggedRoot", toks: []Token{BeginMapping.WithTag("!t"), String("b"), String("c"), EndMapping, BeginSequence.WithAnchor("s"), Int(1), EndSequence},
		want: "!t\nb: c\n--- &s\n- 1\n"},
	{name: "AnchoredSequenceEntry", toks: []Token{BeginSequence, BeginMapping.WithAnchor("m"), String("a"), Int(1), EndMapping, EndSequence},
		want: "- &m\n  a: 1\n"},
	{name: "AnchoredEmptyCollection", toks: []Token{BeginSequence, BeginMapping.WithAnchor("m"), EndMapping, EndSequence}, want: "- &m {}\n"},
	{name: "Tags", toks: []Token{BeginSequence,
		String("v").WithTag("tag:example.com,2000:x"),
		String("v").WithTag("!local"),
		String("v").WithTag("tag:yaml.org,2002:a b!"),
		String("v").WithTag("!a,b"),
		String("v").WithTag("tag:ex.com,2000:%3Cx%3E"),
		String("v").WithTag("tag:yaml.org,2002:"),
		EndSequence},
		want: "- !<tag:example.com,2000:x> v\n- !local v\n- !!a%20b%21 v\n- !a%2Cb v\n- !<tag:ex.com,2000:%3Cx%3E> v\n- !<tag:yaml.org,2002:> v\n"},

	// Invalid UTF-8.
	{name: "AllowInvalidUTF8", opts: []Options{AllowInvalidUTF8(true)}, toks: []Token{String("a\xffb")}, want: "a\ufffdb\n"},
	{name: "AllowInvalidUTF8Quoted", opts: []Options{AllowInvalidUTF8(true)}, toks: []Token{String("\xff\x01")}, want: "\"\ufffd\\x01\"\n"},
	{name: "AllowDuplicateKeys", opts: []Options{AllowDuplicateKeys(true)}, toks: []Token{BeginMapping, String("a"), Int(1), String("a"), Int(2), EndMapping}, want: "a: 1\na: 2\n"},
}

var negInf = -1 / zero()

func zero() float64 { return 0 }

// TestEncoder checks the output of the Encoder for encoderTests.
func TestEncoder(t *testing.T) {
	for _, tt := range encoderTests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := encodeTokens(tt.opts, tt.toks...)
			if err != nil {
				t.Fatalf("WriteToken error: %v\noutput so far:\n%s", err, got)
			}
			if got != tt.want {
				t.Errorf("output mismatch:\ngot:\n%s\nwant:\n%s\ngot  %q\nwant %q", got, tt.want, got, tt.want)
			}
		})
	}
}

// TestEncoderErrors checks that an invalid token is an error with the expected
// pointer that leaves the output unchanged.
func TestEncoderErrors(t *testing.T) {
	tests := []struct {
		name    string
		opts    []Options
		toks    []Token // all but the last must succeed
		want    string  // output before the failing token
		wantErr error
		wantPtr Pointer
	}{
		{name: "EndAtTopLevel", toks: []Token{EndMapping}},
		{name: "Mismatched", toks: []Token{BeginMapping, EndSequence}},
		{name: "MissingValue", toks: []Token{BeginMapping, String("a"), EndMapping}, want: "a:", wantPtr: "/a"},
		{name: "InvalidKind", toks: []Token{{}}},
		{name: "TopLevelAlias", toks: []Token{Alias("a")}},
		{name: "InvalidAlias", toks: []Token{BeginSequence, Alias("a,b")}},
		{name: "InvalidAnchor", toks: []Token{String("a").WithAnchor("a b")}},
		{name: "InvalidTag", toks: []Token{String("a").WithTag("tag:x,2000:<x>")}, wantErr: errInvalidTag},
		{name: "InvalidUTF8", toks: []Token{BeginSequence, String("a"), String("\xff")}, want: "- a", wantErr: errInvalidUTF8, wantPtr: "/0"},
		{name: "KindNotResolving", toks: []Token{raw(KindTrue, StylePlain, "yes")}, wantErr: errKindNotResolving},
		{name: "TagKindMismatch", toks: []Token{Int(1).WithTag("!x")}, wantErr: errTagKindMismatch},
		{name: "TagKindMismatchCore", toks: []Token{String("abc").WithTag("!!int")}, wantErr: errTagKindMismatch},
		{name: "TagContentMismatch", toks: []Token{raw(KindNumber, StylePlain, "1.5").WithTag("!!int")}, wantErr: errTagKindMismatch},
		{name: "EmptyNumber", toks: []Token{raw(KindNumber, StylePlain, "")}, wantErr: errKindNotResolving},
		{name: "AliasTag", toks: []Token{BeginSequence, Null.WithAnchor("a"), Alias("a").WithTag("!x")},
			want: "- &a null", wantErr: errAliasProps, wantPtr: "/0"},
		{name: "AliasAnchor", toks: []Token{BeginSequence, Null.WithAnchor("a"), Alias("a").WithAnchor("b")},
			want: "- &a null", wantErr: errAliasProps, wantPtr: "/0"},
		{name: "UndefinedAlias", toks: []Token{BeginMapping, String("a"), Alias("nope")}, want: "a:", wantErr: errUndefinedAlias, wantPtr: "/a"},
		{name: "EndMappingTag", toks: []Token{BeginMapping, EndMapping.WithTag("!x")}, wantErr: errEndProps},
		{name: "EndSequenceAnchor", toks: []Token{BeginSequence, EndSequence.WithAnchor("a")}, wantErr: errEndProps},
		{name: "MappingSeqTag", toks: []Token{BeginMapping.WithTag("!!seq")}, wantErr: errCollectionTag},
		{name: "MappingIntTag", toks: []Token{BeginMapping.WithTag("!!int")}, wantErr: errCollectionTag},
		{name: "SequenceStrTag", toks: []Token{BeginSequence.WithTag("!!str")}, wantErr: errCollectionTag},
		{name: "SequenceMapTag", toks: []Token{BeginSequence.WithTag("!!map")}, wantErr: errCollectionTag},
		{name: "SequenceBinaryTag", toks: []Token{BeginSequence.WithTag("!!binary")}, wantErr: errCollectionTag},
		{name: "ScalarMapTag", toks: []Token{String("a").WithTag("!!map")}, wantErr: errTagKindMismatch},
		{name: "ScalarSeqTag", toks: []Token{Null.WithTag("!!seq")}, wantErr: errTagKindMismatch},
		{name: "NonPrintableTag", toks: []Token{String("a").WithTag("!a\nb")}, wantErr: errInvalidTag},
		{name: "DuplicateKey", toks: []Token{BeginMapping, String("a"), Int(1), String("b"), Int(2), String("a")},
			want: "a: 1\nb: 2", wantErr: ErrDuplicateKey, wantPtr: "/a"},
		{name: "DuplicateNumberKey", toks: []Token{BeginMapping, raw(KindNumber, StylePlain, "0x10"), Int(1), Int(16)},
			want: "0x10: 1", wantErr: ErrDuplicateKey, wantPtr: "/16"},
		{name: "DuplicateNestedKey", toks: []Token{BeginSequence, BeginMapping, String("a"), BeginMapping, String("x"), Int(1), String("x")},
			want: "- a:\n    x: 1", wantErr: ErrDuplicateKey, wantPtr: "/0/a/x"},
		{name: "DepthLimit", opts: []Options{WithDepthLimit(2)}, toks: []Token{BeginSequence, BeginSequence, BeginSequence},
			want: "-", wantErr: ErrDepthLimit, wantPtr: "/0"},
		{name: "ByteLimit", opts: []Options{WithByteLimit(10)}, toks: []Token{BeginSequence, String("abc"), String("abcdef")},
			want: "- abc", wantErr: errOutputLimit, wantPtr: "/0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var e Encoder
			e.reset(nil, nil, tt.opts...)
			n := len(tt.toks) - 1
			for _, tok := range tt.toks[:n] {
				if err := e.WriteToken(tok); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
			depth, ptr, offset := e.StackDepth(), e.StackPointer(), e.OutputOffset()
			err := e.WriteToken(tt.toks[n])
			var serr *SyntacticError
			if !errors.As(err, &serr) {
				t.Fatalf("error = %v, want SyntacticError", err)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Errorf("error = %v, want %v", err, tt.wantErr)
			}
			if serr.YAMLPointer != tt.wantPtr {
				t.Errorf("pointer = %q, want %q", serr.YAMLPointer, tt.wantPtr)
			}
			if got := string(e.bytes()); got != tt.want {
				t.Errorf("output after error = %q, want %q", got, tt.want)
			}
			if e.StackDepth() != depth || e.StackPointer() != ptr || e.OutputOffset() != offset {
				t.Errorf("state changed after error")
			}
		})
	}
}

// TestEncoderRecoversAfterError checks that the state is unchanged after an
// error by continuing to write.
func TestEncoderRecoversAfterError(t *testing.T) {
	var e Encoder
	e.reset(nil, nil)
	write := func(tok Token, wantErr bool) {
		t.Helper()
		if err := e.WriteToken(tok); (err != nil) != wantErr {
			t.Fatalf("WriteToken(%v) error = %v, want error %v", tok.Kind(), err, wantErr)
		}
	}
	write(BeginMapping, false)
	write(String("a"), false)
	write(BeginSequence, false)
	write(String("x"), false)
	write(EndMapping, true)
	write(String("\xff"), true)
	write(EndSequence, false)
	write(String("a"), true) // duplicate
	write(Alias("a b"), true)
	write(String("b"), false)
	write(BeginMapping, false)
	write(String("c"), false)
	write(String("long\nvalue\n"), false)
	write(String("c"), true)
	write(EndMapping, false)
	write(EndMapping, false)
	want := "a:\n  - x\nb:\n  c: |\n    long\n    value\n"
	if got := string(e.bytes()); got != want {
		t.Errorf("output:\ngot  %q\nwant %q", got, want)
	}
}

// TestEncoderStack checks StackDepth and StackPointer after each token written.
func TestEncoderStack(t *testing.T) {
	var e Encoder
	e.reset(nil, nil)
	type state struct {
		depth int
		ptr   Pointer
	}
	steps := []struct {
		tok  Token
		want state
	}{
		{BeginMapping, state{1, ""}},
		{String("a/b"), state{1, "/a~1b"}},
		{BeginSequence, state{2, "/a~1b"}},
		{String("x"), state{2, "/a~1b/0"}},
		{BeginMapping, state{3, "/a~1b/1"}},
		{BeginSequence, state{4, "/a~1b/1/"}},
		{Int(1), state{4, "/a~1b/1//0"}},
		{EndSequence, state{3, "/a~1b/1/"}},
		{Int(5), state{3, "/a~1b/1/"}},
		{Int(7), state{3, "/a~1b/1/7"}},
		{String("v"), state{3, "/a~1b/1/7"}},
		{EndMapping, state{2, "/a~1b/1"}},
		{EndSequence, state{1, "/a~1b"}},
		{String("c"), state{1, "/c"}},
		{Null, state{1, "/c"}},
		{EndMapping, state{0, ""}},
	}
	for i, step := range steps {
		if err := e.WriteToken(step.tok); err != nil {
			t.Fatalf("%d: WriteToken error: %v", i, err)
		}
		if got := (state{e.StackDepth(), e.StackPointer()}); got != step.want {
			t.Errorf("%d: state = %+v, want %+v", i, got, step.want)
		}
	}
	if k, n := e.StackIndex(0); k != 0 || n != 1 {
		t.Errorf("StackIndex(0) = (%v, %d), want (0, 1)", k, n)
	}
	if got := e.OutputOffset(); got != int64(len(e.bytes())) {
		t.Errorf("OutputOffset = %d, want %d", got, len(e.bytes()))
	}
}

// TestEncoderStackIndex checks the kind and length that StackIndex reports for
// each level.
func TestEncoderStackIndex(t *testing.T) {
	var e Encoder
	e.reset(nil, nil)
	for _, tok := range []Token{BeginMapping, String("a"), Int(1), String("b"), BeginSequence, Int(1), Int(2), Int(3)} {
		if err := e.WriteToken(tok); err != nil {
			t.Fatal(err)
		}
	}
	if k, n := e.StackIndex(1); k != KindBeginMapping || n != 3 {
		t.Errorf("StackIndex(1) = (%v, %d)", k, n)
	}
	if k, n := e.StackIndex(2); k != KindBeginSequence || n != 3 {
		t.Errorf("StackIndex(2) = (%v, %d)", k, n)
	}
}

// chunkWriter records each call to Write.
type chunkWriter struct{ chunks []string }

func (w *chunkWriter) Write(b []byte) (int, error) {
	w.chunks = append(w.chunks, string(b))
	return len(b), nil
}

// TestEncoderStreaming checks that a streaming Encoder flushes after each
// top-level value, and before the end of a large value.
func TestEncoderStreaming(t *testing.T) {
	var w chunkWriter
	e := NewEncoder(&w)
	for _, tok := range []Token{BeginMapping, String("a"), Int(1), EndMapping} {
		if err := e.WriteToken(tok); err != nil {
			t.Fatal(err)
		}
	}
	if len(w.chunks) != 1 || w.chunks[0] != "a: 1\n" {
		t.Fatalf("chunks after first document = %q", w.chunks)
	}
	if err := e.WriteToken(String("b")); err != nil {
		t.Fatal(err)
	}
	if len(w.chunks) != 2 || w.chunks[1] != "--- b\n" {
		t.Fatalf("chunks after second document = %q", w.chunks)
	}
	if e.OutputOffset() != int64(len("a: 1\n--- b\n")) {
		t.Errorf("OutputOffset = %d", e.OutputOffset())
	}
	if e.bytes() != nil {
		t.Errorf("bytes() in streaming mode = %q, want nil", e.bytes())
	}

	// A large value is flushed before it is complete.
	w.chunks = nil
	e.Reset(&w)
	e.WriteToken(BeginSequence)
	for range 10000 {
		e.WriteToken(String("abcdefghij"))
	}
	if len(w.chunks) == 0 {
		t.Errorf("large value not flushed before completion")
	}
	e.WriteToken(EndSequence)
	if got := strings.Join(w.chunks, ""); got != strings.Repeat("- abcdefghij\n", 10000) {
		t.Errorf("unexpected streamed output of length %d", len(got))
	}
}

// TestEncoderBytesBuffer checks that an Encoder appends to a bytes.Buffer after
// its existing content.
func TestEncoderBytesBuffer(t *testing.T) {
	var bb bytes.Buffer
	bb.WriteString("# header\n")
	e := NewEncoder(&bb)
	for _, tok := range []Token{BeginSequence, String("a"), EndSequence, String("b")} {
		if err := e.WriteToken(tok); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := bb.String(), "# header\n- a\n--- b\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

type errWriter struct{ n int }

func (w *errWriter) Write(b []byte) (int, error) {
	n := min(w.n, len(b))
	w.n -= n
	if n < len(b) {
		return n, io.ErrShortWrite
	}
	return n, nil
}

// TestEncoderWriteError checks that a short write is reported and the unwritten
// output is kept for the next flush.
func TestEncoderWriteError(t *testing.T) {
	w := &errWriter{n: 3}
	e := NewEncoder(w)
	if err := e.WriteToken(String("hello")); err != io.ErrShortWrite {
		t.Fatalf("error = %v, want %v", err, io.ErrShortWrite)
	}
	if got := string(e.s.buf); got != "lo\n" {
		t.Errorf("unflushed = %q, want %q", got, "lo\n")
	}
	w.n = 100
	if err := e.WriteToken(String("x")); err != nil {
		t.Fatal(err)
	}
	if e.OutputOffset() != int64(len("hello\n--- x\n")) {
		t.Errorf("OutputOffset = %d", e.OutputOffset())
	}
}

// TestEncoderReset checks that reset discards pending state and options,
// accepts the Options of an Encoder, and that the zero Encoder works.
func TestEncoderReset(t *testing.T) {
	var e Encoder
	e.reset(nil, nil, FlowStyle(true))
	e.WriteToken(BeginSequence)
	e.WriteToken(Int(1))
	e.reset(e.bytes()[:0], nil)
	for _, tok := range []Token{BeginSequence, Int(1), EndSequence} {
		if err := e.WriteToken(tok); err != nil {
			t.Fatal(err)
		}
	}
	if got := string(e.bytes()); got != "- 1\n" {
		t.Errorf("output after reset = %q", got)
	}
	// Options may be passed from another Encoder, including itself.
	e.reset(nil, nil, WithIndent(3))
	e.reset(nil, nil, e.Options())
	if got := e.s.IndentOrDefault(); got != 3 {
		t.Errorf("indent after self reset = %d", got)
	}

	var zero Encoder
	if err := zero.WriteToken(String("a")); err != nil {
		t.Fatal(err)
	}
	if got := string(zero.bytes()); got != "a\n" {
		t.Errorf("zero Encoder output = %q", got)
	}
}

// TestEncoderAllocs checks that writing tokens does not allocate once warmed
// up.
func TestEncoderAllocs(t *testing.T) {
	skipAllocsUnderRace(t)
	var e Encoder
	e.reset(nil, nil)
	toks := []Token{String("name"), String("value"), String("count"), Int(42), String("ratio"), Float(0.5),
		String("enabled"), True, String("multi"), String("line\ntext\n"), String("quoted"), String("a: b")}
	check := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	write := func() {
		e.reset(e.bytes()[:0], nil)
		check(e.WriteToken(BeginSequence))
		for range 10 {
			check(e.WriteToken(BeginMapping))
			for _, tok := range toks {
				check(e.WriteToken(tok))
			}
			check(e.WriteToken(String("list")))
			check(e.WriteToken(BeginSequence))
			check(e.WriteToken(String("x")))
			check(e.WriteToken(EndSequence))
			check(e.WriteToken(EndMapping))
		}
		check(e.WriteToken(EndSequence))
	}
	write()
	if n := testing.AllocsPerRun(100, write); n > 0 {
		t.Errorf("allocations per run = %v, want 0", n)
	}
}

// TestEncoderAvailableBuffer checks that a value built in AvailableBuffer is
// written by WriteValue, restyled where needed, and that the capacity follows
// the largest value written.
func TestEncoderAvailableBuffer(t *testing.T) {
	requireDecoder(t)
	var bb bytes.Buffer
	e := NewEncoder(&bb)
	if b := e.AvailableBuffer(); len(b) != 0 || cap(b) == 0 {
		t.Fatalf("AvailableBuffer: len %d, cap %d", len(b), cap(b))
	}
	if err := e.WriteToken(BeginMapping); err != nil {
		t.Fatal(err)
	}
	for _, kv := range [][2]string{{"a", "x\ny"}, {"b", "[1, 2]"}} {
		if err := e.WriteToken(String(kv[0])); err != nil {
			t.Fatal(err)
		}
		// The value is built in the Encoder's own buffer, while the
		// Encoder holds pending output.
		b := e.AvailableBuffer()
		if overlaps(b[:cap(b)], e.s.buf[:cap(e.s.buf)]) {
			t.Fatalf("AvailableBuffer overlaps the output buffer")
		}
		b, err := AppendQuote(b, kv[1])
		if err != nil {
			t.Fatal(err)
		}
		if kv[0] == "b" {
			b = append(b[:0], kv[1]...)
		}
		if err := e.WriteValue(b); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.WriteToken(EndMapping); err != nil {
		t.Fatal(err)
	}
	// Multi-line double-quoted text is restyled by WriteValue.
	if got, want := bb.String(), "a: |-\n  x\n  y\nb:\n  - 1\n  - 2\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}

	// The capacity follows the largest value written.
	large := "[" + strings.Repeat("item, ", 100) + "end]"
	if err := e.WriteValue(Value(large)); err != nil {
		t.Fatal(err)
	}
	if b := e.AvailableBuffer(); cap(b) < len(large) {
		t.Errorf("AvailableBuffer cap = %d after a value of length %d", cap(b), len(large))
	}
}

// TestWriteValueAliasingOutput checks that WriteValue copies a value built in
// the unused capacity of the bytes.Buffer it writes to before re-encoding it.
func TestWriteValueAliasingOutput(t *testing.T) {
	requireDecoder(t)
	const value = "[alpha, {beta: gamma}, \"delta\\tepsilon\"]"
	const want = "- alpha\n- beta: gamma\n- \"delta\\tepsilon\"\n"

	// The value is built in the unused capacity of the bytes.Buffer, which
	// the Encoder writes its output to.
	var bb bytes.Buffer
	bb.Grow(1024)
	bb.WriteString("# header\n")
	e := NewEncoder(&bb)
	v := append(bb.AvailableBuffer(), value...)
	if !overlaps(v, e.s.buf[:cap(e.s.buf)]) {
		t.Fatal("test value does not alias the output buffer")
	}
	if err := e.WriteValue(v); err != nil {
		t.Fatal(err)
	}
	if got := bb.String(); got != "# header\n"+want {
		t.Errorf("bytes.Buffer output = %q, want %q", got, "# header\n"+want)
	}

	// Within a document, the value is built in the spare capacity of the
	// output of a buffered Encoder.
	var e2 Encoder
	e2.reset(make([]byte, 0, 1024), nil)
	if err := e2.WriteToken(BeginMapping); err != nil {
		t.Fatal(err)
	}
	if err := e2.WriteToken(String("key")); err != nil {
		t.Fatal(err)
	}
	out := e2.bytes()
	v = append(out[len(out):], value...)
	if err := e2.WriteValue(v); err != nil {
		t.Fatal(err)
	}
	// An invalid aliasing value leaves the state unchanged.
	if err := e2.WriteToken(String("other")); err != nil {
		t.Fatal(err)
	}
	out = e2.bytes()
	before := string(out)
	v = append(out[len(out):], "[unterminated"...)
	if err := e2.WriteValue(v); err == nil {
		t.Fatal("WriteValue of an invalid value succeeded")
	}
	if got := string(e2.bytes()); got != before {
		t.Errorf("output changed after error: %q", got)
	}
	if err := e2.WriteValue(Value("x")); err != nil {
		t.Fatal(err)
	}
	if err := e2.WriteToken(EndMapping); err != nil {
		t.Fatal(err)
	}
	want2 := "key:\n  " + strings.ReplaceAll(strings.TrimSuffix(want, "\n"), "\n", "\n  ") + "\nother: x\n"
	if got := string(e2.bytes()); got != want2 {
		t.Errorf("buffered output = %q, want %q", got, want2)
	}
}

// TestWriteValueAvailableBufferAllocs checks that building a value in
// AvailableBuffer and writing it does not allocate.
func TestWriteValueAvailableBufferAllocs(t *testing.T) {
	requireDecoder(t)
	skipAllocsUnderRace(t)
	e := NewEncoder(io.Discard)
	if n := testing.AllocsPerRun(100, func() {
		b := e.AvailableBuffer()
		b = append(b, "[1, "...)
		b, _ = AppendQuote(b, "two\n")
		b = append(b, ']')
		if err := e.WriteValue(b); err != nil {
			t.Fatal(err)
		}
	}); n != 0 {
		t.Errorf("AvailableBuffer and WriteValue allocs = %v, want 0", n)
	}
}
