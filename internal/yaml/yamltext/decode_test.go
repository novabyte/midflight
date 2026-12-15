// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"time"
	"unicode/utf16"
	"unsafe"
)

// tokenString renders a token compactly for tests: the kind, the text for
// scalars and aliases, the tag in angle brackets and the anchor after '&'.
func tokenString(t Token) string {
	var b strings.Builder
	switch k := t.Kind(); k {
	case KindBeginMapping, KindEndMapping, KindBeginSequence, KindEndSequence:
		b.WriteByte(byte(k))
	case KindAlias:
		b.WriteString("*" + t.String())
	default:
		fmt.Fprintf(&b, "%c:%s", k, t.String())
	}
	if t.Tag() != "" {
		b.WriteString("<" + t.Tag() + ">")
	}
	if t.Anchor() != "" {
		b.WriteString("&" + t.Anchor())
	}
	return b.String()
}

// readAllTokens reads all tokens from d and renders them with tokenString.
func readAllTokens(d *Decoder) (string, error) {
	var out []string
	for {
		tok, err := d.ReadToken()
		if err == io.EOF {
			return strings.Join(out, " "), nil
		}
		if err != nil {
			return strings.Join(out, " "), err
		}
		out = append(out, tokenString(tok))
	}
}

// TestDecoderTokens checks the tokens or the error that the Decoder gives for a
// table of inputs covering the YAML grammar.
func TestDecoderTokens(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		opts    []Options
		want    string
		wantErr string // substring of the error message
		errIs   error
	}{
		{name: "Empty", in: "", want: ""},
		{name: "OnlyComments", in: "# a\n\n  # b\n", want: ""},
		{name: "DocumentEndOnly", in: "...\n", want: ""},
		{name: "EmptyDocument", in: "---\n...\n", want: "n:"},
		{name: "EmptyExplicitDocuments", in: "---\n---\n", want: "n: n:"},
		{name: "ScalarDocument", in: "hello", want: `":hello`},
		{name: "BlockMapping", in: "a: 1\nb: x\n", want: `{ ":a 0:1 ":b ":x }`},
		{name: "FlowMapping", in: "{a: 1, b: [x, y]}", want: `{ ":a 0:1 ":b [ ":x ":y ] }`},
		{name: "CoreSchema", in: "[null, Null, NULL, ~, true, True, TRUE, false, False, FALSE, 0, -1, +2, 0o17, 0x1F, 1.5, -.5e3, .inf, -.Inf, .NAN, nul, yes, 0x, 1_000]",
			want: `[ n:null n:Null n:NULL n:~ t:true t:True t:TRUE f:false f:False f:FALSE 0:0 0:-1 0:+2 0:0o17 0:0x1F 0:1.5 0:-.5e3 0:.inf 0:-.Inf 0:.NAN ":nul ":yes ":0x ":1_000 ]`},
		{name: "QuotedAreStrings", in: `["null", 'true', "1", |-
  2
]`, wantErr: "block scalars are not allowed in flow context"},
		{name: "QuotedAndBlockAreStrings", in: "- \"null\"\n- 'true'\n- |-\n  1\n- >-\n  .inf\n", want: `[ ":null ":true ":1 ":.inf ]`},
		{name: "Tags", in: "[!!str 1, !!int \"42\", !!float 1, !!float .5, !!bool True, !!null '', !custom 1, ! 12, !<tag:x.org,1:y> z, !!binary aGk=]",
			want: `[ ":1<tag:yaml.org,2002:str> 0:42<tag:yaml.org,2002:int> 0:1<tag:yaml.org,2002:float> 0:.5<tag:yaml.org,2002:float> t:True<tag:yaml.org,2002:bool> n:<tag:yaml.org,2002:null> ":1<!custom> ":12<!> ":z<tag:x.org,1:y> ":aGk=<tag:yaml.org,2002:binary> ]`},
		{name: "TagDirective", in: "%TAG !e! tag:example.com,2000:app/\n---\n!e!tag%21 x", want: `":x<tag:example.com,2000:app/tag!>`},
		{name: "TagDirectiveScope", in: "%TAG !e! tag:e/\n--- !e!a x\n...\n--- !e!b y", wantErr: `undefined tag handle "!e!"`},
		{name: "SecondaryHandleOverride", in: "%TAG !! tag:other/\n--- !!int x", want: `":x<tag:other/int>`},
		{name: "InvalidInt", in: "!!int abc", wantErr: `invalid int value "abc"`},
		{name: "InvalidIntFloat", in: "!!int 1.5", wantErr: "invalid int value"},
		{name: "InvalidFloat", in: "!!float 0x1", wantErr: "invalid float value"},
		{name: "InvalidBool", in: "!!bool yes", wantErr: "invalid bool value"},
		{name: "InvalidNull", in: "!!null x", wantErr: "invalid null value"},
		{name: "ImplicitNulls", in: "a:\nb: !!str\nc: &x\n? d\n- \n", wantErr: "block sequence entries are not allowed in a block mapping"},
		{name: "ImplicitNullValues", in: "a:\nb: !!str\nc: &x\n? d\n", want: `{ ":a n: ":b ":<tag:yaml.org,2002:str> ":c n:&x ":d n: }`},
		{name: "ImplicitNullEntries", in: "-\n- \n- # c\n-", want: "[ n: n: n: n: ]"},
		{name: "MultipleDocuments", in: "a\n---\nb\n...\n--- c\n", want: `":a ":b ":c`},
		{name: "DuplicateKey", in: "{a: 1, a: 2}", errIs: ErrDuplicateKey, wantErr: `line 1, column 8: duplicate mapping key "a" (at "/a")`},
		{name: "DuplicateKeyBlock", in: "x:\n  a: 1\n  b: 2\n  a: 3\n", errIs: ErrDuplicateKey},
		{name: "DuplicateKeyCanonical", in: "{0x10: a, 16: b}", errIs: ErrDuplicateKey},
		{name: "DuplicateKeyNull", in: "{~: a, null: b}", errIs: ErrDuplicateKey},
		{name: "DuplicateKeyLarge", in: "{a0: 0, a1: 1, a2: 2, a3: 3, a4: 4, a5: 5, a6: 6, a7: 7, a8: 8, a9: 9, a10: 10, a11: 11, a12: 12, a13: 13, a14: 14, a15: 15, a16: 16, a17: 17, a5: x}", errIs: ErrDuplicateKey},
		{name: "DistinctKeyKinds", in: "{1: a, \"1\": b, 1.0: c, !x 1: d}", want: `{ 0:1 ":a ":1 ":b 0:1.0 ":c ":1<!x> ":d }`},
		{name: "DuplicateKeysAllowed", in: "{a: 1, a: 2}", opts: []Options{AllowDuplicateKeys(true)}, want: `{ ":a 0:1 ":a 0:2 }`},
		{name: "CollectionKeys", in: "{[a]: 1, [a]: 2}", want: `{ [ ":a ] 0:1 [ ":a ] 0:2 }`},
		{name: "NestedKeysScope", in: "a: {a: {a: 1}}\nb: {a: 2}\n", want: `{ ":a { ":a { ":a 0:1 } } ":b { ":a 0:2 } }`},
		{name: "AliasExpansion", in: "a: &x [1, {b: c}]\nd: *x\ne: &y s\nf: *y\n",
			want: `{ ":a [&x 0:1 { ":b ":c } ] ":d [ 0:1 { ":b ":c } ] ":e ":s&y ":f ":s }`},
		{name: "AliasNested", in: "- &a [x]\n- &b [*a, *a]\n- *b\n", want: `[ [&a ":x ] [&b [ ":x ] [ ":x ] ] [ [ ":x ] [ ":x ] ] ]`},
		{name: "AliasRedefined", in: "[&a x, *a, &a y, *a]", want: `[ ":x&a ":x ":y&a ":y ]`},
		{name: "AliasNoExpand", in: "[&a x, *a]", opts: []Options{ExpandAliases(false)}, want: `[ ":x&a *a ]`},
		{name: "AliasRecursive", in: "&a [b, *a]", wantErr: `line 1, column 8: alias refers to an enclosing node: "a"`},
		{name: "AliasUndefined", in: "[*b]", wantErr: `undefined alias "b"`},
		{name: "AliasUndefinedNoExpand", in: "[*b]", opts: []Options{ExpandAliases(false)}, wantErr: `undefined alias "b"`},
		{name: "AliasPerDocument", in: "&a x\n---\n*a\n", wantErr: `undefined alias "a"`},
		{name: "AliasDuplicateKey", in: "{&k a: 1, *k : 2}", errIs: ErrDuplicateKey},
		{name: "AliasDuplicateKeyNoExpand", in: "{&k a: 1, *k : 2}", opts: []Options{ExpandAliases(false)}, want: `{ ":a&k 0:1 *k 0:2 }`},
		{name: "BillionLaughs", in: billionLaughs, wantErr: "alias expansion exceeds the limit"},
		{name: "DepthLimit", in: "[[[x]]]", opts: []Options{WithDepthLimit(2)}, wantErr: "exceeded max depth"},
		{name: "DepthLimitOK", in: "[[x]]", opts: []Options{WithDepthLimit(2)}, want: `[ [ ":x ] ]`},
		{name: "DepthLimitAlias", in: "a: &x [[1]]\nb: [*x]\n", opts: []Options{WithDepthLimit(3)}, wantErr: "exceeded max depth"},
		{name: "DepthLimitDefault", in: strings.Repeat("[", 10001), wantErr: "exceeded max depth"},
		{name: "ByteLimit", in: "abcdefgh", opts: []Options{WithByteLimit(5)}, wantErr: "exceeds the configured byte limit"},
		{name: "ByteLimitOK", in: "abc", opts: []Options{WithByteLimit(3)}, want: `":abc`},
		{name: "YAMLDirective", in: "%YAML 1.2\n---\na", want: `":a`},
		{name: "YAMLDirectiveFuture", in: "%YAML 1.3\n---\na", want: `":a`},
		{name: "YAMLDirectiveMajor", in: "%YAML 2.0\n---\na", wantErr: `unsupported YAML version "2.0"`},
		{name: "YAMLDirectiveDuplicate", in: "%YAML 1.2\n%YAML 1.2\n---\na", wantErr: "duplicate %YAML directive"},
		{name: "ReservedDirective", in: "%FOO bar baz # c\n---\na", want: `":a`},
		{name: "DirectiveWithoutDocument", in: "%YAML 1.2\n", wantErr: "directives must be followed by a document start marker"},
		{name: "InvalidUTF8", in: "a: \xff", wantErr: "line 1, column 4: invalid UTF-8"},
		{name: "AllowInvalidUTF8", in: "a: b\xffc", opts: []Options{AllowInvalidUTF8(true)}, want: "{ \":a \":b\uFFFDc }"},
		{name: "ControlCharacter", in: "a: b\x01", wantErr: "invalid control character 0x01"},
		{name: "PlainDEL", in: "a: b\x7fc", wantErr: "line 1, column 5: invalid character 0x7F"},
		{name: "PlainC1", in: "a: b\u0080", wantErr: "line 1, column 5: invalid character U+0080"},
		{name: "PlainNEL", in: "a: b\u0085c", want: "{ \":a \":b\u0085c }"},
		{name: "PlainNoncharacter", in: "- b\ufffe", wantErr: "invalid character U+FFFE"},
		{name: "PlainBOM", in: "- b\ufeffc", wantErr: "line 1, column 4: byte order mark not at the start of a document"},
		{name: "CommentNoncharacter", in: "a # \uffff\n", wantErr: "line 1, column 5: invalid character U+FFFF"},
		{name: "CommentDEL", in: "# \x7f\na", wantErr: "line 1, column 3: invalid character 0x7F"},
		{name: "BlockScalarC1", in: "|\n  x\u009f\n", wantErr: "line 2, column 4: invalid character U+009F"},
		{name: "DirectiveC1", in: "%FOO \u0081\n---\na", wantErr: "invalid character U+0081"},
		{name: "TagC1", in: "!a\u0080 x", wantErr: "node property must be followed by white space"},
		{name: "QuotedNbJSON", in: "[\"\x7f\u0080\ufffe\uffff\", '\x7f\u0085\u009f\uffff']", want: "[ \":\x7f\u0080\ufffe\uffff \":\x7f\u0085\u009f\uffff ]"},
		{name: "QuotedMultilineNbJSON", in: "k: \"a\n  \u0080b\"\nl: 'c\n  \x7f'\n", want: "{ \":k \":a \u0080b \":l \":c \x7f }"},
		{name: "QuotedKeyNbJSON", in: "{\"\x7f\": x, '\u0080': y}", want: "{ \":\x7f \":x \":\u0080 \":y }"},
		{name: "QuotedControl", in: "\"\x01\"", wantErr: "invalid control character 0x01"},
		{name: "AfterQuotedDEL", in: "- \"a\" # \x7f\n", wantErr: "line 1, column 9: invalid character 0x7F"},
		{name: "BeforeQuotedC1", in: "# \u0080\n\"a\"", wantErr: "line 1, column 3: invalid character U+0080"},
		{name: "ByteOrderMark", in: "\uFEFFa: 1\n...\n\uFEFF--- b", want: `{ ":a 0:1 } ":b`},
		{name: "UTF16LE", in: utf16Bytes("\uFEFFa: é😀", false), want: `{ ":a ":é😀 }`},
		{name: "UTF16BE", in: utf16Bytes("\uFEFFa: é😀", true), want: `{ ":a ":é😀 }`},
		{name: "UTF16LENoBOM", in: utf16Bytes("a: b", false), want: `{ ":a ":b }`},
		{name: "UTF16BENoBOM", in: utf16Bytes("a: b", true), want: `{ ":a ":b }`},
		{name: "UTF32LE", in: utf32Bytes("\uFEFFa: é😀", false), want: `{ ":a ":é😀 }`},
		{name: "UTF32BENoBOM", in: utf32Bytes("a: b", true), want: `{ ":a ":b }`},
		{name: "DoubleQuotedEscapes", in: `"\0\a\b\t\	\n\v\f\r\e\ \"\/\\\N\_\L\P\x41\u00e9\U0001F600\ud83d\ude00"`,
			want: "\":\x00\a\b\t\t\n\v\f\r\x1b \"/\\\u0085\u00a0\u2028\u2029Aé😀😀"},
		{name: "DoubleQuotedFolding", in: "\"a  \n  b\n\n  c \\\n  d\\\n\n  e\"", want: "\":a b\nc d\ne"},
		{name: "InvalidEscape", in: `"\q"`, wantErr: "invalid escape sequence"},
		{name: "UnterminatedDoubleQuoted", in: "\"abc\n", wantErr: "unexpected end of input in double-quoted scalar"},
		{name: "SingleQuoted", in: "'it''s\n\n  a  \n b'", want: "\":it's\na b"},
		{name: "PlainMultiline", in: "a: b\n  c\n\n  d\n", want: "{ \":a \":b c\nd }"},
		{name: "LiteralChomping", in: "- |\n  a\n\n- |-\n  a\n\n- |+\n  a\n\n- |2\n   a\n", want: "[ \":a\n \":a \":a\n\n \": a\n ]"},
		{name: "Folded", in: ">\n  a\n  b\n\n  c\n    d\n  e\n", want: "\":a b\nc\n  d\ne\n"},
		{name: "InvalidIndentation", in: "a:\n  b: 1\n c: 2\n", wantErr: "invalid indentation"},
		{name: "TabIndentation", in: "a:\n\tb: 1\n", wantErr: "tab character used for indentation"},
		{name: "MappingNotAllowed", in: "a: b: c", wantErr: "mapping values are not allowed in this context"},
		{name: "UnclosedFlow", in: "[a, b", wantErr: "unexpected end of input in flow collection"},
		{name: "SequenceInMapping", in: "a: 1\n- b", wantErr: "block sequence entries are not allowed in a block mapping"},
		{name: "ExtraContent", in: "- a\nb", wantErr: "invalid indentation or unexpected content"},
		{name: "PlainContinuationDash", in: "a\n- b", want: `":a - b`},
		{name: "FlowKeyColonAfterSequence", in: "{a: [], :y: 1}", want: `{ ":a [ ] "::y 0:1 }`},
		{name: "FlowKeyColonAfterMapping", in: "{a: {}, :y: 1}", want: `{ ":a { } "::y 0:1 }`},
		{name: "FlowKeyColonAfterEntries", in: "{a: [b], :y: 1}", want: `{ ":a [ ":b ] "::y 0:1 }`},
		{name: "FlowAdjacentValues", in: `["a":b, [c]:d, {e: f}:g, :h]`, want: `[ { ":a ":b } { [ ":c ] ":d } { { ":e ":f } ":g } "::h ]`},
		{name: "FlowPairQuoteInPlain", in: "[{a 'b: c}: d]", want: `[ { { ":a 'b ":c } ":d } ]`},
		{name: "FlowPairQuotesInKeys", in: `[{t '1: x, ? ['#b''']: {}, ? {"'": a}: 1}]`, want: `[ { ":t '1 ":x [ ":#b' ] { } { ":' ":a } 0:1 } ]`},
		{name: "AnchorDEL", in: "&\x7f a", wantErr: "invalid character 0x7F in anchor name"},
		{name: "AnchorC1", in: "&a\u0080 a", wantErr: "invalid character U+0080 in anchor name"},
		{name: "AnchorBOM", in: "[&\ufeff a]", wantErr: "invalid character U+FEFF in anchor name"},
		{name: "AliasDEL", in: "[&a x, *a\x7f]", wantErr: "invalid character 0x7F in anchor name"},
		{name: "AnchorUnicode", in: "[&é x, *é]", want: `[ ":x&é ":x ]`},
		{name: "TagDEL", in: "!a\x7f x", wantErr: "node property must be followed by white space"},
		{name: "LongImplicitKey", in: strings.Repeat("k", 1025) + ": v", wantErr: "mapping values are not allowed in this context"},
		{name: "LongImplicitKeyOK", in: strings.Repeat("k", 1024) + ": v", want: `{ ":` + strings.Repeat("k", 1024) + ` ":v }`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, mode := range []string{"bytes", "reader"} {
				d := new(Decoder)
				if mode == "bytes" {
					d.reset([]byte(tt.in), nil, tt.opts...)
				} else {
					d.Reset(iotest.OneByteReader(strings.NewReader(tt.in)), tt.opts...)
				}
				got, err := readAllTokens(d)
				switch {
				case tt.wantErr == "" && tt.errIs == nil:
					if err != nil {
						t.Fatalf("%s: unexpected error: %v (tokens: %s)", mode, err, got)
					}
					if got != tt.want {
						t.Errorf("%s: tokens mismatch:\ngot:  %q\nwant: %q", mode, got, tt.want)
					}
				case err == nil:
					t.Errorf("%s: got tokens %q, want error", mode, got)
				default:
					var se *SyntacticError
					if !errors.As(err, &se) {
						t.Errorf("%s: error is %T, want *SyntacticError", mode, err)
					}
					if tt.errIs != nil && !errors.Is(err, tt.errIs) {
						t.Errorf("%s: error %v does not match %v", mode, err, tt.errIs)
					}
					if !strings.Contains(err.Error(), tt.wantErr) {
						t.Errorf("%s: error %q does not contain %q", mode, err, tt.wantErr)
					}
					// Errors are sticky.
					if _, err2 := d.ReadToken(); err2 != err {
						t.Errorf("%s: second ReadToken error = %v, want %v", mode, err2, err)
					}
				}
			}
		})
	}
}

const billionLaughs = `a: &a ["lol","lol","lol","lol","lol","lol","lol","lol","lol"]
b: &b [*a,*a,*a,*a,*a,*a,*a,*a,*a]
c: &c [*b,*b,*b,*b,*b,*b,*b,*b,*b]
d: &d [*c,*c,*c,*c,*c,*c,*c,*c,*c]
e: &e [*d,*d,*d,*d,*d,*d,*d,*d,*d]
f: &f [*e,*e,*e,*e,*e,*e,*e,*e,*e]
g: &g [*f,*f,*f,*f,*f,*f,*f,*f,*f]
h: &h [*g,*g,*g,*g,*g,*g,*g,*g,*g]
i: &i [*h,*h,*h,*h,*h,*h,*h,*h,*h]
`

func utf16Bytes(s string, big bool) string {
	var b []byte
	for _, u := range utf16.Encode([]rune(s)) {
		if big {
			b = append(b, byte(u>>8), byte(u))
		} else {
			b = append(b, byte(u), byte(u>>8))
		}
	}
	return string(b)
}

func utf32Bytes(s string, big bool) string {
	var b []byte
	for _, r := range s {
		if big {
			b = append(b, byte(r>>24), byte(r>>16), byte(r>>8), byte(r))
		} else {
			b = append(b, byte(r), byte(r>>8), byte(r>>16), byte(r>>24))
		}
	}
	return string(b)
}

// TestDecoderErrorPosition checks the offset, line, column, pointer and message
// of syntax errors.
func TestDecoderErrorPosition(t *testing.T) {
	tests := []struct {
		in        string
		offset    int64
		line, col int
		ptr       Pointer
		msg       string
	}{
		// Errors raised while reading a value point at that value.
		{"a: 1\nb:\n  c: [1, 2\n", 19, 4, 1, "/b/c/2", "unexpected end of input in flow collection"},
		{"a: 1\nb:\n  - x\n - y\n", 15, 4, 2, "", "invalid indentation of block mapping entry"},
		{"- \"abc\n", 7, 2, 1, "/0", "unexpected end of input in double-quoted scalar"},
		{"- 1\n- !!int x", 6, 2, 3, "/1", "invalid int value"},
		{"a: 1\nb:\n  - !!int x", 12, 3, 5, "/b/0", "invalid int value"},
		{"k: v\nk: w\n", 5, 2, 1, "/k", "duplicate mapping key"},
		{"x: !!int 1.5", 3, 1, 4, "/x", "invalid int value"},
	}
	for _, tt := range tests {
		d := NewDecoder(strings.NewReader(tt.in))
		_, err := readAllTokens(d)
		var se *SyntacticError
		if !errors.As(err, &se) {
			t.Errorf("%q: error = %v, want *SyntacticError", tt.in, err)
			continue
		}
		if se.ByteOffset != tt.offset || se.Line != tt.line || se.Column != tt.col || se.YAMLPointer != tt.ptr || !strings.Contains(se.Error(), tt.msg) {
			t.Errorf("%q: error = %v (offset %d, line %d, column %d, pointer %q), want offset %d, line %d, column %d, pointer %q, message %q",
				tt.in, se, se.ByteOffset, se.Line, se.Column, se.YAMLPointer, tt.offset, tt.line, tt.col, tt.ptr, tt.msg)
		}
	}
}

// TestDecoderEOF checks that every read method keeps reporting io.EOF at the
// end of the stream.
func TestDecoderEOF(t *testing.T) {
	d := NewDecoder(strings.NewReader("a"))
	if tok, err := d.ReadToken(); err != nil || tok.String() != "a" {
		t.Fatalf("ReadToken = %v, %v", tok, err)
	}
	for range 3 {
		if _, err := d.ReadToken(); err != io.EOF {
			t.Fatalf("ReadToken error = %v, want io.EOF", err)
		}
		if k := d.PeekKind(); k != KindInvalid {
			t.Fatalf("PeekKind = %v, want KindInvalid", k)
		}
		if err := d.SkipValue(); err != io.EOF {
			t.Fatalf("SkipValue error = %v, want io.EOF", err)
		}
	}
}

// errReader returns data followed by an error.
type errReader struct {
	data []byte
	err  error
}

func (r *errReader) Read(b []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(b, r.data)
	r.data = r.data[n:]
	return n, nil
}

// TestDecoderReaderError checks that a read error is returned as is.
func TestDecoderReaderError(t *testing.T) {
	errBroken := errors.New("broken pipe")
	d := NewDecoder(&errReader{data: []byte("[a, b"), err: errBroken})
	_, err := readAllTokens(d)
	if err != errBroken {
		t.Fatalf("error = %v, want %v", err, errBroken)
	}
}

// TestDecoderPeekKind checks that PeekKind reports the kind of the next token
// without consuming it.
func TestDecoderPeekKind(t *testing.T) {
	d := NewDecoder(strings.NewReader("--- {a: [1, *x]}\n"))
	wantKinds := []Kind{KindBeginMapping, KindString, KindBeginSequence, KindNumber}
	for _, want := range wantKinds {
		for range 2 {
			if got := d.PeekKind(); got != want {
				t.Fatalf("PeekKind = %v, want %v", got, want)
			}
		}
		if tok, err := d.ReadToken(); err != nil || tok.Kind() != want {
			t.Fatalf("ReadToken = %v, %v, want kind %v", tok, err, want)
		}
	}
	if got := d.PeekKind(); got != KindInvalid {
		t.Fatalf("PeekKind = %v, want KindInvalid for the undefined alias", got)
	}
	_, err := d.ReadToken()
	if err == nil || !strings.Contains(err.Error(), "undefined alias") {
		t.Fatalf("ReadToken error = %v, want undefined alias", err)
	}
}

// TestDecoderSkipValue checks that SkipValue skips a whole collection.
func TestDecoderSkipValue(t *testing.T) {
	d := NewDecoder(strings.NewReader("a: {b: [1, 2], c: d}\ne: f\n"))
	read := func(want string) {
		t.Helper()
		tok, err := d.ReadToken()
		if err != nil || tokenString(tok) != want {
			t.Fatalf("ReadToken = %s, %v, want %s", tokenString(tok), err, want)
		}
	}
	read("{")
	read(`":a`)
	if err := d.SkipValue(); err != nil {
		t.Fatal(err)
	}
	if got := d.StackDepth(); got != 1 {
		t.Fatalf("StackDepth = %d, want 1", got)
	}
	read(`":e`)
	if err := d.SkipValue(); err != nil {
		t.Fatal(err)
	}
	err := d.SkipValue()
	var se *SyntacticError
	if !errors.As(err, &se) || !errors.Is(err, errSkipEnd) {
		t.Fatalf("SkipValue at end = %v, want SyntacticError", err)
	}
	read("}") // the state is unchanged after the error
}

// TestDecoderStack checks StackDepth, StackPointer, InputOffset and the token
// position after each token of a two-document stream.
func TestDecoderStack(t *testing.T) {
	in := "a: [x, {b: c, [k]: v, 7: w}]\n---\n- y\n"
	type state struct {
		tok     string
		depth   int
		pointer Pointer
		offset  int64
		line    int
		col     int
	}
	want := []state{
		{"{", 1, "", 0, 1, 1},
		{`":a`, 1, "/a", 1, 1, 1},
		{"[", 2, "/a", 4, 1, 4},
		{`":x`, 2, "/a/0", 5, 1, 5},
		{"{", 3, "/a/1", 8, 1, 8},
		{`":b`, 3, "/a/1/b", 9, 1, 9},
		{`":c`, 3, "/a/1/b", 12, 1, 12},
		{"[", 4, "/a/1/", 15, 1, 15},
		{`":k`, 4, "/a/1//0", 16, 1, 16},
		{"]", 3, "/a/1/", 17, 1, 17},
		{`":v`, 3, "/a/1/", 20, 1, 20},
		{`0:7`, 3, "/a/1/7", 23, 1, 23},
		{`":w`, 3, "/a/1/7", 26, 1, 26},
		{"}", 2, "/a/1", 27, 1, 27},
		{"]", 1, "/a", 28, 1, 28},
		{"}", 0, "", 29, 2, 1},
		{"[", 1, "", 33, 3, 1},
		{`":y`, 1, "/0", 36, 3, 3},
		{"]", 0, "", 37, 4, 1},
	}
	d := NewDecoder(strings.NewReader(in))
	for i, w := range want {
		tok, err := d.ReadToken()
		if err != nil {
			t.Fatalf("token %d: %v", i, err)
		}
		got := state{tokenString(tok), d.StackDepth(), d.StackPointer(), d.InputOffset(), 0, 0}
		_, got.line, got.col = d.lastTokenPosition()
		if got != w {
			t.Errorf("token %d: got %+v, want %+v", i, got, w)
		}
	}
	if k, n := d.StackIndex(0); k != 0 || n != 2 {
		t.Errorf("StackIndex(0) = %v, %d, want 0, 2", k, n)
	}
}

// TestDecoderStackIndex checks the kind and length that StackIndex reports for
// each level.
func TestDecoderStackIndex(t *testing.T) {
	d := NewDecoder(strings.NewReader("{a: [1, 2, 3], b: c}"))
	for range 5 {
		d.ReadToken()
	}
	if k, n := d.StackIndex(1); k != KindBeginMapping || n != 2 {
		t.Errorf("StackIndex(1) = %v, %d, want {, 2", k, n)
	}
	if k, n := d.StackIndex(2); k != KindBeginSequence || n != 2 {
		t.Errorf("StackIndex(2) = %v, %d, want [, 2", k, n)
	}
	if k, n := d.StackIndex(0); k != 0 || n != 1 {
		t.Errorf("StackIndex(0) = %v, %d, want 0, 1", k, n)
	}
}

// TestDecoderLastTokenPosition checks that the position of a token includes the
// properties before it.
func TestDecoderLastTokenPosition(t *testing.T) {
	d := NewDecoder(strings.NewReader("key:\n  &anchor !tag\n  value\n"))
	d.ReadToken()
	d.ReadToken()
	tok, err := d.ReadToken()
	if err != nil || tok.String() != "value" {
		t.Fatalf("ReadToken = %v, %v", tok, err)
	}
	if off, line, col := d.lastTokenPosition(); off != 7 || line != 2 || col != 3 {
		t.Errorf("lastTokenPosition = %d, %d, %d, want 7, 2, 3", off, line, col)
	}
	if off := d.InputOffset(); off != 27 {
		t.Errorf("InputOffset = %d, want 27", off)
	}
}

// TestDecoderCheckEOF checks that checkEOF accepts trailing comments and
// document end markers, and rejects another document or invalid input.
func TestDecoderCheckEOF(t *testing.T) {
	tests := []struct {
		in      string
		wantErr string
	}{
		{"a", ""},
		{"a\n...\n# comment\n", ""},
		{"a\n---\n", "line 2, column 1: unexpected additional document"},
		{"a\n...\nb", "line 3, column 1: unexpected additional document"},
		{"a\n...\n]", "unexpected character ']'"},
	}
	for _, tt := range tests {
		d := NewDecoder(strings.NewReader(tt.in))
		if _, err := d.ReadToken(); err != nil {
			t.Fatal(err)
		}
		err := d.checkEOF()
		switch {
		case tt.wantErr == "" && err != nil:
			t.Errorf("%q: checkEOF = %v, want nil", tt.in, err)
		case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
			t.Errorf("%q: checkEOF = %v, want %q", tt.in, err, tt.wantErr)
		}
	}
	if err := NewDecoder(strings.NewReader("")).checkEOF(); err != nil {
		t.Errorf("checkEOF on empty stream = %v", err)
	}
}

// TestDecoderReset checks that Reset resets the options, and that reset(nil,
// nil) drops the input.
func TestDecoderReset(t *testing.T) {
	d := NewDecoder(strings.NewReader("[a, b]"), AllowDuplicateKeys(true))
	d.ReadToken()
	d.Reset(bytes.NewBufferString("{x: 1, x: 2}"))
	if _, err := readAllTokens(d); !errors.Is(err, ErrDuplicateKey) {
		t.Errorf("error = %v, want ErrDuplicateKey since options are reset", err)
	}
	d.reset(nil, nil)
	if d.s.p.buf != nil || d.s.p.rd != nil {
		t.Errorf("reset(nil, nil) retains the input")
	}
	if _, err := d.ReadToken(); err != io.EOF {
		t.Errorf("ReadToken after reset(nil, nil) = %v, want io.EOF", err)
	}
}

// TestDecoderBytesNoCopy checks that token text points into byte slice input.
func TestDecoderBytesNoCopy(t *testing.T) {
	in := []byte("key: value\n")
	d := new(Decoder)
	d.reset(in, nil)
	d.ReadToken()
	tok, _ := d.ReadToken()
	if unsafe.StringData(tok.str) != &in[0] {
		t.Errorf("key does not point into the input")
	}
}

// chunkReader returns at most n bytes per Read call.
type chunkReader struct {
	r io.Reader
	n int
}

func (r *chunkReader) Read(b []byte) (int, error) {
	return r.r.Read(b[:min(len(b), r.n)])
}

// gatedReader returns its chunks one at a time, each only once allowed.
type gatedReader struct {
	chunks  []string
	allowed int // number of chunks that may be read
	early   int // number of reads before the next chunk was allowed
}

var errGated = errors.New("read before the input was available")

func (r *gatedReader) Read(b []byte) (int, error) {
	switch {
	case len(r.chunks) == 0:
		return 0, io.EOF
	case r.allowed == 0:
		r.early++
		return 0, errGated
	}
	n := copy(b, r.chunks[0])
	if r.chunks[0] = r.chunks[0][n:]; r.chunks[0] == "" {
		r.chunks, r.allowed = r.chunks[1:], r.allowed-1
	}
	return n, nil
}

// TestDecoderReadAhead checks that the Decoder reads no further from an
// io.Reader than the tokens of a document need, although it parses events
// ahead of the tokens returned within a document.
func TestDecoderReadAhead(t *testing.T) {
	r := &gatedReader{chunks: []string{"a: 1\nb: [x, y]\n---\n", "c: 2\n...\n"}, allowed: 1}
	d := NewDecoder(r)
	for i, want := range []string{`{ ":a 0:1 ":b [ ":x ":y ] }`, `{ ":c 0:2 }`} {
		var got []string
		for range strings.Count(want, " ") + 1 {
			tok, err := d.ReadToken()
			if err != nil {
				t.Fatalf("document %d: %v", i, err)
			}
			got = append(got, tokenString(tok))
		}
		if strings.Join(got, " ") != want || r.early != 0 {
			t.Fatalf("document %d: tokens %q after %d early reads, want %s", i, got, r.early, want)
		}
		r.allowed++
	}
	if _, err := d.ReadToken(); err != io.EOF {
		t.Errorf("ReadToken at the end = %v, want io.EOF", err)
	}
}

// TestDecoderStreaming checks that reader input in chunks of any size gives the
// same tokens and offsets as byte slice input.
func TestDecoderStreaming(t *testing.T) {
	in := benchConfig(256 << 10)
	in = append(in, "long: \""+strings.Repeat("x", 20000)+"\"\n"...)
	in = append(in, "folded: >\n"+strings.Repeat("  "+strings.Repeat("y ", 50)+"\n", 500)...)
	want := new(Decoder)
	want.reset(in, nil)
	for _, n := range []int{1, 7, 100, 4096, 70000} {
		got := NewDecoder(&chunkReader{bytes.NewReader(in), n})
		for i := 0; ; i++ {
			tw, errw := want.ReadToken()
			tg, errg := got.ReadToken()
			if errw != errg {
				t.Fatalf("chunk %d: token %d: error %v, want %v", n, i, errg, errw)
			}
			if errw != nil {
				break
			}
			if tokenString(tw) != tokenString(tg) || want.InputOffset() != got.InputOffset() || want.StackPointer() != got.StackPointer() {
				t.Fatalf("chunk %d: token %d: got %s at %d, want %s at %d", n, i, tokenString(tg), got.InputOffset(), tokenString(tw), want.InputOffset())
			}
			ow, lw, cw := want.lastTokenPosition()
			og, lg, cg := got.lastTokenPosition()
			if ow != og || lw != lg || cw != cg {
				t.Fatalf("chunk %d: token %d: position %d:%d:%d, want %d:%d:%d", n, i, og, lg, cg, ow, lw, cw)
			}
		}
		want.reset(in, nil)
		if n > 1 && cap(got.s.p.buf) > 128<<10 {
			t.Errorf("chunk %d: buffer grew to %d bytes", n, cap(got.s.p.buf))
		}
	}
}

// TestDecoderAllocs checks that decoding a typical configuration document does
// not allocate once warmed up.
func TestDecoderAllocs(t *testing.T) {
	skipAllocsUnderRace(t)
	// A configuration document whose mappings have few keys. Larger
	// mappings allocate in the duplicate key check (see keyStack).
	in := []byte(`# Service configuration.
defaults: &defaults
  timeout: 30
  retries: 5
services:
  - name: "frontend"
    <<: *defaults
    image: registry.example.com/frontend:v1.2.3
    replicas: 3
    ports: [80, 443]
    labels: {tier: web, team: 'platform'}
    env:
      - {name: MODE, value: !!str production}
    script: |
      set -e
      exec server --port=8080
    description: >
      A folded
      description.
  - name: backend
    <<: *defaults
    enabled: true
    ratio: 0.75
    tags: [a, b, c, d]
...
--- second document
`)
	d := new(Decoder)
	read := func() {
		d.reset(in, nil)
		for {
			if _, err := d.ReadToken(); err != nil {
				if err != io.EOF {
					t.Fatal(err)
				}
				return
			}
		}
	}
	read()
	if n := testing.AllocsPerRun(100, read); n != 0 {
		t.Errorf("AllocsPerRun = %v, want 0", n)
	}
}

// linearInputs are inputs of size proportional to n that once exhibited
// or could exhibit super-linear decoding time. They decode to the end,
// except TagDirectives, which the limit of %TAG directives per document
// stops early; without the limit they take quadratic time.
var linearInputs = []struct {
	name string
	gen  func(n int) string
}{
	{"FlowSequences", func(n int) string { return strings.Repeat("[", n) + strings.Repeat("]", n) }},
	{"FlowMappings", func(n int) string { return strings.Repeat("{a: ", n) + strings.Repeat("}", n) }},
	{"FlowPairs", func(n int) string { return strings.Repeat("[a: ", n) + strings.Repeat("]", n) }},
	{"FlowSequencesKey", func(n int) string { return strings.Repeat("[", n) + "a: b" + strings.Repeat("]", n) }},
	{"FlowSequencesQuotes", func(n int) string { return strings.Repeat("['a', ", n) + strings.Repeat("]", n) }},
	{"FlowSequencesNonASCII", func(n int) string { return strings.Repeat("[é, ", n) + "é: é" + strings.Repeat("]", n) }},
	{"FlowEntries", func(n int) string { return "[" + strings.Repeat("a:b, 'c', ", n) + "]" }},
	{"FlowLongPlain", func(n int) string { return "[" + strings.Repeat("a :b ", n) + "]" }},
	{"BlockCompactSequences", func(n int) string { return strings.Repeat("- ", n) + "x" }},
	{"BlockCompactKeys", func(n int) string { return strings.Repeat("? ", n) + "x" }},
	{"BlockIndented", func(n int) string {
		var b strings.Builder
		for i := range n {
			b.WriteString(strings.Repeat(" ", i) + "k:\n")
		}
		return b.String()
	}},
	{"BlockDedent", func(n int) string {
		var b strings.Builder
		for i := range n / 10 {
			b.WriteString(strings.Repeat(" ", i) + "k:\n")
		}
		b.WriteString(strings.Repeat("\n", n) + "z: 1\n")
		return b.String()
	}},
	{"LongPlain", func(n int) string { return strings.Repeat("k :", n) + "v\n" }},
	{"LongKeys", func(n int) string { return strings.Repeat("- "+strings.Repeat("k", 1000)+": v\n", n/100) }},
	{"LongPlainLines", func(n int) string { return "a: " + strings.Repeat("word word word\n  ", n) + "\n" }},
	{"BlankLines", func(n int) string { return "a: b" + strings.Repeat("\n", n) + "c: d\n" }},
	{"ManyAnchors", func(n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "- &a%d [x]\n- *a%d\n- &a x\n- *a\n", i, i)
		}
		return b.String()
	}},
	{"NestedAnchors", func(n int) string { return strings.Repeat("[&a ", n) + strings.Repeat("]", n) }},
	{"ManyKeys", func(n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "key%d: %d\n", i, i)
		}
		return b.String()
	}},
	{"Comments", func(n int) string { return "a: b\n" + strings.Repeat("# comment\n", n) + "c: d\n" }},
	{"TagDirectives", tagDirectives},
}

// TestDecoderLinear checks that decoding time grows linearly with the size
// of inputs, including deeply nested ones.
func TestDecoderLinear(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("timing test")
	}
	perRead := func(d *Decoder, in []byte) time.Duration {
		read := func() {
			d.reset(in, nil, WithDepthLimit(1<<20))
			for {
				if _, err := d.ReadToken(); err != nil {
					if err != io.EOF && !errors.Is(err, errTagDirectives) {
						t.Fatal(err)
					}
					return
				}
			}
		}
		runs, start := 0, time.Now()
		for runs == 0 || time.Since(start) < 10*time.Millisecond {
			read()
			runs++
		}
		return time.Since(start) / time.Duration(runs)
	}
	const n = 1000
	for _, tt := range linearInputs {
		small, large := []byte(tt.gen(n)), []byte(tt.gen(16*n))
		// The sizes are timed in turn, so that a busy machine slows both.
		ds, dl := new(Decoder), new(Decoder)
		ts, tl := time.Duration(1<<62), time.Duration(1<<62)
		for range 5 {
			ts = min(ts, perRead(ds, small))
			tl = min(tl, perRead(dl, large))
		}
		// Compare the time per byte, which is constant for linear growth
		// and grows 16 times for quadratic growth in the nesting depth;
		// 8 leaves room for the noise of shared CI machines.
		perSmall := float64(max(ts, time.Microsecond)) / float64(len(small))
		perLarge := float64(tl) / float64(len(large))
		if ratio := perLarge / perSmall; ratio > 8 {
			t.Errorf("%s: decoding took %.1f times longer per byte for 16 times larger input (%v for %d bytes vs %v for %d bytes)",
				tt.name, ratio, tl, len(large), ts, len(small))
		}
	}
}

// BenchmarkDecoderNesting measures decoding of the deeply nested inputs of
// linearInputs.
func BenchmarkDecoderNesting(b *testing.B) {
	for _, tt := range linearInputs[:4] {
		in := []byte(tt.gen(8000))
		b.Run(tt.name, func(b *testing.B) {
			d := new(Decoder)
			b.ReportAllocs()
			b.SetBytes(int64(len(in)))
			for b.Loop() {
				d.reset(in, nil)
				for {
					if _, err := d.ReadToken(); err != nil {
						break
					}
				}
			}
		})
	}
}

// TestDecoderNextTokenPosition checks that nextTokenPosition is stable, matches
// the position of the token read next, and reports io.EOF at the end.
func TestDecoderNextTokenPosition(t *testing.T) {
	in := "# c\na: &x !t [1,\n  2]\nb: &y\n  - z\nc: *y\n"
	for _, mode := range []string{"bytes", "reader"} {
		d := new(Decoder)
		if mode == "bytes" {
			d.reset([]byte(in), nil)
		} else {
			d.Reset(iotest.OneByteReader(strings.NewReader(in)))
		}
		for i := 0; ; i++ {
			off, line, col, err := d.nextTokenPosition()
			// Peeking twice gives the same result.
			off2, line2, col2, err2 := d.nextTokenPosition()
			if off != off2 || line != line2 || col != col2 || err != err2 {
				t.Fatalf("%s: token %d: second call differs", mode, i)
			}
			_, rerr := d.ReadToken()
			if err != nil {
				if err != io.EOF || rerr != io.EOF {
					t.Fatalf("%s: token %d: errors %v and %v, want io.EOF", mode, i, err, rerr)
				}
				if off != int64(len(in)) || line != 7 || col != 1 {
					t.Errorf("%s: position at EOF = %d:%d:%d, want %d:7:1", mode, off, line, col, len(in))
				}
				break
			}
			if rerr != nil {
				t.Fatalf("%s: token %d: %v", mode, i, rerr)
			}
			loff, lline, lcol := d.lastTokenPosition()
			if off != loff || line != lline || col != lcol {
				t.Errorf("%s: token %d: next position %d:%d:%d, last position after read %d:%d:%d", mode, i, off, line, col, loff, lline, lcol)
			}
		}
	}

	// Properties and replayed aliases.
	d := NewDecoder(strings.NewReader("a: &x !t [1]\nb: *x\n"))
	want := []struct {
		off       int64
		line, col int
	}{{0, 1, 1}, {0, 1, 1}, {3, 1, 4}, {10, 1, 11}, {11, 1, 12}, {13, 2, 1}, {16, 2, 4}, {16, 2, 4}, {16, 2, 4}, {19, 3, 1}}
	for i, w := range want {
		off, line, col, err := d.nextTokenPosition()
		if err != nil || off != w.off || line != w.line || col != w.col {
			t.Errorf("token %d: nextTokenPosition = %d:%d:%d, %v, want %d:%d:%d", i, off, line, col, err, w.off, w.line, w.col)
		}
		d.ReadToken()
	}

	// Errors are cached and returned by the next read.
	d = NewDecoder(strings.NewReader("[a, *u]"))
	d.ReadToken()
	d.ReadToken()
	_, line, col, err := d.nextTokenPosition()
	if err == nil || line != 1 || col != 5 {
		t.Fatalf("nextTokenPosition = %d:%d, %v, want error at 1:5", line, col, err)
	}
	if _, err2 := d.ReadToken(); err2 != err {
		t.Errorf("ReadToken error = %v, want cached %v", err2, err)
	}

	// No allocations.
	in2 := []byte("a: [1, 2]\nb: {c: d}\n")
	d = new(Decoder)
	allocs := testing.AllocsPerRun(100, func() {
		d.reset(in2, nil)
		for {
			if _, _, _, err := d.nextTokenPosition(); err != nil {
				break
			}
			d.ReadToken()
		}
	})
	if allocs != 0 {
		t.Errorf("AllocsPerRun = %v, want 0", allocs)
	}
}

// TestDecoderProbeWindow checks implicit keys and plain scalars that reach the
// end of the lookahead window for implicit keys.
func TestDecoderProbeWindow(t *testing.T) {
	// A plain scalar in a flow sequence whose white space extends beyond
	// the lookahead window for implicit keys.
	in := "[abc" + strings.Repeat(" ", 1030) + "def, x]"
	got, err := readAllTokens(NewDecoder(strings.NewReader(in)))
	if want := `[ ":abc` + strings.Repeat(" ", 1030) + `def ":x ]`; err != nil || got != want {
		t.Errorf("got %q, %v, want %q", got, err, want)
	}
	// A key of fewer than 1024 characters but more bytes that contains a
	// ':' at the end of the byte window (found by FuzzEncoderRoundTrip).
	for _, n := range []int{307, 308, 309, 310} {
		key := strings.Repeat("0", 88) + strings.Repeat("\uFFFD", n) + "000000000:"
		for _, suffix := range []string{":", ": v\n", ":\n"} {
			in := key + suffix
			got, err := readAllTokens(NewDecoder(strings.NewReader(in)))
			if want := `{ ":` + key + ` n: }`; suffix == ": v\n" {
				want = `{ ":` + key + ` ":v }`
				if err != nil || got != want {
					t.Errorf("%d %q: got %q, %v, want %q", n, suffix, got, err, want)
				}
			} else if err != nil || got != want {
				t.Errorf("%d %q: got %q, %v, want %q", n, suffix, got, err, want)
			}
		}
	}
}
