// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

// decodeModes decodes in from a byte slice and through a one-byte reader
// and calls check with the rendered tokens and the error of each mode.
func decodeModes(t *testing.T, in string, opts []Options, check func(mode, got string, err error)) {
	t.Helper()
	for _, mode := range []string{"bytes", "reader"} {
		d := new(Decoder)
		if mode == "bytes" {
			d.reset([]byte(in), nil, opts...)
		} else {
			d.Reset(iotest.OneByteReader(strings.NewReader(in)), opts...)
		}
		got, err := readAllTokens(d)
		check(mode, got, err)
	}
}

// decoderCase is a table entry for runDecoderCases.
type decoderCase struct {
	name    string
	in      string
	opts    []Options
	want    string // tokens rendered by tokenString, if no error is expected
	wantErr string // substring of the error message
	errIs   error
}

// runDecoderCases runs each case through decodeModes and checks the tokens
// or the error.
func runDecoderCases(t *testing.T, tests []decoderCase) {
	t.Helper()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			decodeModes(t, tt.in, tt.opts, func(mode, got string, err error) {
				switch {
				case tt.wantErr == "" && tt.errIs == nil:
					if err != nil {
						t.Fatalf("%s: unexpected error: %v (tokens: %s)", mode, err, got)
					}
					if got != tt.want {
						t.Errorf("%s: tokens mismatch:\ngot:  %q\nwant: %q", mode, got, tt.want)
					}
				case err == nil:
					t.Errorf("%s: got tokens %q, want error %q", mode, got, tt.wantErr)
				default:
					var se *SyntacticError
					if !errors.As(err, &se) {
						t.Errorf("%s: error %v is %T, want *SyntacticError", mode, err, err)
					}
					if tt.errIs != nil && !errors.Is(err, tt.errIs) {
						t.Errorf("%s: error %v does not match %v", mode, err, tt.errIs)
					}
					if !strings.Contains(err.Error(), tt.wantErr) {
						t.Errorf("%s: error %q does not contain %q", mode, err, tt.wantErr)
					}
				}
			})
		})
	}
}

// TestDecoderByteOrderMark checks where a byte order mark is allowed: at the
// start of a document, before a marker or directive, and inside quoted scalars
// ([2] nb-json, 5.2). Anywhere else it is an error.
func TestDecoderByteOrderMark(t *testing.T) {
	const bom = "\uFEFF"
	runDecoderCases(t, []decoderCase{
		{name: "StreamStart", in: bom + "a", want: `":a`},
		{name: "Only", in: bom, want: ""},
		{name: "OnlyWithComment", in: bom + "# c\n", want: ""},
		{name: "EachDocument", in: bom + "a\n...\n" + bom + "b\n", want: `":a ":b`},
		{name: "BeforeDirectivesEnd", in: bom + "--- a\n" + bom + "--- b\n", want: `":a ":b`},
		{name: "AfterBareDocument", in: "a\n" + bom + "--- b\n", want: `":a ":b`},
		{name: "AfterBlockMapping", in: "a: 1\n" + bom + "--- b\n", want: `{ ":a 0:1 } ":b`},
		{name: "AfterBlockScalar", in: "--- |\nx\n" + bom + "--- b\n", want: "\":x\n \":b"},
		{name: "BeforeDocumentEnd", in: "a\n" + bom + "...\nb\n", want: `":a ":b`},
		{name: "AfterComments", in: "# c\n" + bom + "--- a\n", want: `":a`},
		{name: "BeforeDirective", in: bom + "%YAML 1.2\n--- a\n", want: `":a`},
		{name: "Twice", in: bom + bom + "a", wantErr: "byte order mark"},
		{name: "TwiceBeforeMarker", in: bom + bom + "--- a", wantErr: "byte order mark"},
		{name: "Indented", in: "  " + bom + "a", wantErr: "byte order mark"},
		{name: "PlainStart", in: "a: " + bom + "b", wantErr: "byte order mark"},
		{name: "PlainContinuation", in: "a\n" + bom + "b\n", wantErr: "byte order mark"},
		{name: "Key", in: bom + "a: 1\n" + bom + "b: 2\n", wantErr: "byte order mark"},
		{name: "Comment", in: "a # " + bom + "\n", wantErr: "byte order mark"},
		{name: "PrefixComment", in: "# " + bom + "\na", wantErr: "byte order mark"},
		{name: "BlockScalar", in: "|\n  x" + bom + "\n", wantErr: "byte order mark"},
		{name: "FlowSequence", in: "[a,\n" + bom + "b]", wantErr: "byte order mark"},
		{name: "Anchor", in: "&a" + bom + " x", wantErr: "invalid character U+FEFF in anchor name"},
		// [2] nb-json allows a byte order mark inside quoted scalars (5.2).
		{name: "Quoted", in: `["` + bom + `", '` + bom + `x']`, want: "[ \":" + bom + " \":" + bom + "x ]"},
		{name: "QuotedLineStart", in: "\"a\n" + bom + "--- b\"", want: "\":a " + bom + "--- b"},
		{name: "QuotedKey", in: "{\"" + bom + "\": x}", want: "{ \":" + bom + " \":x }"},
		{name: "UTF16", in: utf16Bytes(bom+"a\n...\n"+bom+"b", false), want: `":a ":b`},
		{name: "UTF16Inside", in: utf16Bytes(bom+"a"+bom, true), wantErr: "byte order mark"},
	})
}

// TestDecoderNumberClass checks that a number's tag decides whether it is an
// integer or a float, for duplicate keys, token methods, aliases, raw tokens
// and the Encoder's key checks.
func TestDecoderNumberClass(t *testing.T) {
	runDecoderCases(t, []decoderCase{
		{name: "FloatTagIntKey", in: "{!!float 1: a, 1: b}", want: `{ 0:1<tag:yaml.org,2002:float> ":a 0:1 ":b }`},
		{name: "FloatTagFloatKey", in: "{!!float 1: a, 1.0: b}", errIs: ErrDuplicateKey},
		{name: "FloatTagExponent", in: "{!!float 1000: a, !!float 1e3: b}", errIs: ErrDuplicateKey},
		{name: "IntTag", in: "{!!int 16: a, 0x10: b}", errIs: ErrDuplicateKey},
		{name: "IntTagSigned", in: "{!!int -0: a, 0: b}", errIs: ErrDuplicateKey},
		{name: "BigInt", in: "{18446744073709551616: a, 0x10000000000000000: b}", errIs: ErrDuplicateKey},
		{name: "BigIntOctal", in: "{0o2000000000000000000000: a, +18446744073709551616: b}", errIs: ErrDuplicateKey},
		{name: "BigIntLeadingZeros", in: "{00018446744073709551616: a, 18446744073709551616: b}", errIs: ErrDuplicateKey},
		{name: "BigIntHexCase", in: "{0xABCDEF0123456789AB: a, 0xabcdef0123456789ab: b}", errIs: ErrDuplicateKey},
		{name: "BigIntDistinct", in: "{-18446744073709551616: a, 18446744073709551616: b, 18446744073709551617: c}",
			want: `{ 0:-18446744073709551616 ":a 0:18446744073709551616 ":b 0:18446744073709551617 ":c }`},
		{name: "BigIntNotFloat", in: "{18446744073709551616: a, 18446744073709551616.0: b}",
			want: `{ 0:18446744073709551616 ":a 0:18446744073709551616.0 ":b }`},
	})

	// The class of a tagged number is carried on the token and replayed
	// with aliases.
	d := NewDecoder(strings.NewReader("[!!float 1, &a !!float 2, *a, !!int 0x10, 7, 1.5, 0o17]"))
	d.ReadToken()
	wantInt := []bool{false, false, false, true, true, false, true}
	for i, want := range wantInt {
		tok, err := d.ReadToken()
		if err != nil {
			t.Fatal(err)
		}
		if got := tok.isInt(); got != want {
			t.Errorf("token %d (%s): isInt = %v, want %v", i, tokenString(tok), got, want)
		}
		f, err := tok.Float()
		if err != nil {
			t.Errorf("token %d (%s): Float error %v", i, tokenString(tok), err)
		}
		n, err := tok.Int()
		switch {
		case want && (err != nil || float64(n) != f):
			t.Errorf("token %d (%s): Int = %v, %v, want %v", i, tokenString(tok), n, err, f)
		case !want && !errors.Is(err, strconv.ErrSyntax):
			t.Errorf("token %d (%s): Int error = %v, want ErrSyntax for a float", i, tokenString(tok), err)
		}
		if _, err := tok.Uint(); want != (err == nil) {
			t.Errorf("token %d (%s): Uint error = %v", i, tokenString(tok), err)
		}
		if c := tok.Clone(); c.isInt() != want {
			t.Errorf("token %d (%s): Clone().isInt = %v, want %v", i, tokenString(tok), c.isInt(), want)
		}
	}

	// Tokens not produced by a Decoder are classified from their text.
	if tok := newRawToken(KindNumber, StylePlain, []byte("1"), TagFloat, ""); tok.isInt() {
		t.Errorf("raw !!float 1: isInt = true")
	}
	if tok := newRawToken(KindNumber, StylePlain, []byte("1"), "", ""); !tok.isInt() {
		t.Errorf("raw 1: isInt = false")
	}

	// The Encoder applies the same rules to keys.
	var s keyStack
	s.push()
	if !s.insert(KindNumber, TagFloat, "1") || !s.insert(KindNumber, "", "1") || s.insert(KindNumber, "", "1.0") {
		t.Errorf("keyStack does not tell !!float 1 from 1")
	}
}

// TestDecoderCollectionTags checks that a core schema tag must match the kind
// of its node: !!map and !!seq reject scalars and the other collection, and
// scalar tags reject collections.
func TestDecoderCollectionTags(t *testing.T) {
	runDecoderCases(t, []decoderCase{
		{name: "MapScalar", in: "!!map a", wantErr: `invalid map value "a"`},
		{name: "SeqScalar", in: "- !!seq a", wantErr: `line 1, column 3: invalid seq value "a" (at "/0")`},
		{name: "MapEmpty", in: "a: !!map\n", wantErr: `invalid map value ""`},
		{name: "StrSequence", in: "!!str [a]", wantErr: "invalid str value: a sequence"},
		{name: "IntMapping", in: "x: !!int {a: 1}", wantErr: `line 1, column 4: invalid int value: a mapping (at "/x")`},
		{name: "FloatSequence", in: "!!float\n- 1\n", wantErr: "invalid float value: a sequence"},
		{name: "BoolMapping", in: "!!bool\na: 1\n", wantErr: "invalid bool value: a mapping"},
		{name: "NullSequence", in: "!!null []", wantErr: "invalid null value: a sequence"},
		{name: "BinarySequence", in: "!!binary [a]", wantErr: "invalid binary value: a sequence"},
		{name: "MapSequence", in: "!!map [a]", wantErr: "invalid map value: a sequence"},
		{name: "SeqMapping", in: "!!seq {a: 1}", wantErr: "invalid seq value: a mapping"},
		{name: "SeqBlockMapping", in: "--- !!seq\na: 1\n", wantErr: "invalid seq value: a mapping"},
		{name: "Valid", in: "[!!map {a: 1}, !!seq [b], !foo [c], ! {d: e}, !foo f, !!str g]",
			want: `[ {<tag:yaml.org,2002:map> ":a 0:1 } [<tag:yaml.org,2002:seq> ":b ] [<!foo> ":c ] {<!> ":d ":e } ":f<!foo> ":g<tag:yaml.org,2002:str> ]`},
		{name: "AliasNoRecheck", in: "a: &x !!seq [1]\nb: *x\n", want: `{ ":a [<tag:yaml.org,2002:seq>&x 0:1 ] ":b [<tag:yaml.org,2002:seq> 0:1 ] }`},
	})
}

// TestDecoderVerbatimTags checks Examples 6.24 and 6.25: a verbatim tag must be
// a local tag or a URI with a scheme.
func TestDecoderVerbatimTags(t *testing.T) {
	runDecoderCases(t, []decoderCase{
		// Example 6.25 Invalid Verbatim Tags.
		{name: "NonSpecific", in: "- !<!> foo", wantErr: "invalid verbatim tag"},
		{name: "NotURI", in: "- !<$:?> bar", wantErr: "invalid verbatim tag"},
		{name: "NoScheme", in: "!<foo> x", wantErr: "invalid verbatim tag"},
		{name: "SchemeDigit", in: "!<1a:b> x", wantErr: "invalid verbatim tag"},
		{name: "Empty", in: "!<> x", wantErr: "invalid verbatim tag"},
		// Example 6.24 Verbatim Tags.
		{name: "Global", in: "!<tag:yaml.org,2002:str> foo", want: `":foo<tag:yaml.org,2002:str>`},
		{name: "Local", in: "!<!bar> baz", want: `":baz<!bar>`},
		{name: "Scheme", in: "!<a+b.c-d:x%21> y", want: `":y<a+b.c-d:x%21>`},
	})
}

// TestDecoderBlockScalarTabComment checks that lines starting with a tab and
// holding only white space and comments may follow a block scalar only if the
// document ends there. They are then [78] l-comment lines of the stream (see
// commentsToDocEnd).
func TestDecoderBlockScalarTabComment(t *testing.T) {
	runDecoderCases(t, []decoderCase{
		{name: "Comment", in: "a: |\n  x\n\t# comment\n", want: "{ \":a \":x\n }"},
		{name: "WhiteLine", in: "--- |\n  x\n\t\n", want: "\":x\n"},
		{name: "KeepChomping", in: "- |+\n  x\n\n\t# c\n", want: "[ \":x\n\n ]"},
		{name: "Nested", in: "a:\n  b: |\n    x\n  \t# c\n\n# d\n", want: "{ \":a { \":b \":x\n } }"},
		{name: "BeforeDocument", in: "a: >\n  x\n\t# c\n--- b\n", want: "{ \":a \":x\n } \":b"},
		{name: "BeforeDocumentEnd", in: "a: |-\n  x\n \t\n...\n", want: "{ \":a \":x }"},
		{name: "EmptyScalar", in: "a: |\n\t# c\n", want: `{ ":a ": }`},
		{name: "AfterTrailComment", in: "a: |\n  x\n# c\n\t# d\nb: 1\n", want: "{ \":a \":x\n \":b 0:1 }"},
		{name: "CommentThenKey", in: "a: |\n  x\n \t# comment\nb: 1\n", wantErr: "tab character used for indentation"},
		{name: "EmptyThenKey", in: "a: |\n\t# c\nb: 1\n", wantErr: "tab character used for indentation"},
		{name: "TabContent", in: "a: |\n  x\n\ty\n", wantErr: "tab character used for indentation"},
		{name: "TabFirstContent", in: "a: |\n\ty\n", wantErr: "tab character used for indentation"},
		{name: "ContentAfterWhiteLine", in: "a: |\n  x\n\t\n  y\n", wantErr: "tab character used for indentation"},
	})
}

// TestDecoderImplicitKeyLength checks [154]: an implicit key and the white
// space before ':' are at most 1024 characters, for the first key of a mapping
// as for later ones.
func TestDecoderImplicitKeyLength(t *testing.T) {
	key := func(chars string, n, spaces int) string {
		return strings.Repeat(chars, n) + strings.Repeat(" ", spaces)
	}
	for _, tt := range []struct {
		key string
		ok  bool
	}{
		{key("k", 1024, 0), true},
		{key("k", 1025, 0), false},
		{key("k", 1020, 4), true},
		{key("k", 1020, 5), false},
		{key("é", 1024, 0), true},
		{key("é", 1020, 4), true},
		{key("é", 1025, 0), false},
		{key("é", 1020, 5), false},
	} {
		for _, in := range []string{tt.key + ": v\n", "a: 1\n" + tt.key + ": v\n", "- " + tt.key + ": v\n  " + tt.key + ": w\n"} {
			_, err := readAllTokens(NewDecoder(strings.NewReader(in), AllowDuplicateKeys(true)))
			if (err == nil) != tt.ok {
				t.Errorf("key of %d bytes in %.20q...: error = %v, want ok = %v", len(tt.key), in, err, tt.ok)
			}
		}
	}
}

// TestDecoderInvalidCodePoints checks the errors for unpaired surrogates,
// truncated input and code points out of range in UTF-16, UTF-32 and escape
// sequences, and their replacement with AllowInvalidUTF8.
func TestDecoderInvalidCodePoints(t *testing.T) {
	le16 := func(units ...uint16) string {
		var b []byte
		for _, u := range units {
			b = append(b, byte(u), byte(u>>8))
		}
		return string(b)
	}
	le32 := func(units ...uint32) string {
		var b []byte
		for _, u := range units {
			b = append(b, byte(u), byte(u>>8), byte(u>>16), byte(u>>24))
		}
		return string(b)
	}
	allow := []Options{AllowInvalidUTF8(true)}
	runDecoderCases(t, []decoderCase{
		{name: "UTF16LoneHigh", in: le16('a', ':', ' ', 0xD800, 'b'), wantErr: "line 1, column 4: invalid UTF-16 (unpaired surrogate)"},
		{name: "UTF16LoneLow", in: le16('a', ':', ' ', 0xDC00), wantErr: "invalid UTF-16 (unpaired surrogate)"},
		{name: "UTF16HighAtEnd", in: le16('a', 0xD800), wantErr: "invalid UTF-16 (unpaired surrogate)"},
		{name: "UTF16Pair", in: le16('a', ':', ' ', 0xD83D, 0xDE00), want: `{ ":a ":😀 }`},
		{name: "UTF16LoneAllowed", in: le16('a', ':', ' ', 0xD800, 'b'), opts: allow, want: "{ \":a \":\uFFFDb }"},
		{name: "UTF16Odd", in: le16('a', ':', ' ', 'b') + "c", wantErr: "line 1, column 5: truncated UTF-16 input"},
		{name: "UTF16OddAllowed", in: le16('a', ':', ' ', 'b') + "c", opts: allow, want: "{ \":a \":b\uFFFD }"},
		{name: "UTF32TooLarge", in: le32('a', ':', ' ', 0x110000), wantErr: "invalid UTF-32 code point"},
		{name: "UTF32Surrogate", in: le32('a', ':', ' ', 0xD800), wantErr: "invalid UTF-32 code point"},
		{name: "UTF32Allowed", in: le32('a', ':', ' ', 0x110000), opts: allow, want: "{ \":a \":\uFFFD }"},
		{name: "UTF32Truncated", in: le32('a', ':', ' ', 'b') + "c\x00", wantErr: "truncated UTF-32 input"},
		{name: "EscapeLoneHigh", in: `"a\ud800b"`, wantErr: "line 1, column 3: invalid code point in escape sequence"},
		{name: "EscapeLoneLow", in: `"\udc00"`, wantErr: "invalid code point in escape sequence"},
		{name: "EscapeHighThenOther", in: `"\ud83d\u0041"`, wantErr: "invalid code point in escape sequence"},
		{name: "EscapeTooLarge", in: `"\UFFFFFFFF"`, wantErr: "invalid code point in escape sequence"},
		{name: "EscapeSurrogate32", in: `"\U0000D800"`, wantErr: "invalid code point in escape sequence"},
		{name: "EscapeAllowed", in: `["\ud800", "\U00110000", "\ud83d\u0041", "\ud83d\ude00"]`, opts: allow, want: "[ \":\uFFFD \":\uFFFD \":\uFFFDA \":😀 ]"},
	})
}

// emptyReader returns (0, nil) for n calls and then reads from r.
type emptyReader struct {
	n int // negative for ever
	r io.Reader
}

func (r *emptyReader) Read(b []byte) (int, error) {
	if r.n != 0 {
		r.n--
		return 0, nil
	}
	return r.r.Read(b)
}

// TestDecoderReaderErrors checks that a read error is reported wherever the
// input stops, and that a reader that keeps returning (0, nil) fails with
// io.ErrNoProgress.
func TestDecoderReaderErrors(t *testing.T) {
	errBroken := errors.New("broken pipe")
	for _, in := range []string{
		"\"abc",
		"a: 1\nb: \"abc\n",
		"a: 1\nb: 'abc\n",
		"- [a,\n",
		"- {a: b,\n",
		"%YAML 1.2\n",
		"a: |\n  x\n",
		"a:\n  b: 'c\n",
	} {
		for _, chunk := range []int{1, 1 << 20} {
			d := NewDecoder(&chunkReader{&errReader{data: []byte(in), err: errBroken}, chunk})
			_, err := readAllTokens(d)
			if !errors.Is(err, errBroken) {
				t.Errorf("%q (chunks of %d): error = %v, want %v", in, chunk, err, errBroken)
			}
		}
	}

	// A reader that makes no progress.
	d := NewDecoder(&emptyReader{n: -1})
	if _, err := d.ReadToken(); !errors.Is(err, io.ErrNoProgress) {
		t.Errorf("reader returning (0, nil): error = %v, want io.ErrNoProgress", err)
	}
	d = NewDecoder(&chunkReader{io.MultiReader(strings.NewReader("a: [1,\n"), &emptyReader{n: -1}), 3})
	if _, err := readAllTokens(d); !errors.Is(err, io.ErrNoProgress) {
		t.Errorf("reader returning (0, nil) mid value: error = %v, want io.ErrNoProgress", err)
	}
	// A few empty reads are fine.
	d = NewDecoder(&emptyReader{n: 50, r: strings.NewReader("a: 1")})
	if got, err := readAllTokens(d); err != nil || got != `{ ":a 0:1 }` {
		t.Errorf("reader returning (0, nil) 50 times: got %q, %v", got, err)
	}
}

// TestDecoderZeroValue checks that the zero Decoder reads an empty stream and
// can be reset.
func TestDecoderZeroValue(t *testing.T) {
	var d Decoder
	for range 2 {
		if tok, err := d.ReadToken(); err != io.EOF || tok.Kind() != KindInvalid {
			t.Fatalf("ReadToken = %v, %v, want io.EOF", tok, err)
		}
		if k := d.PeekKind(); k != KindInvalid {
			t.Errorf("PeekKind = %v, want KindInvalid", k)
		}
		if err := d.SkipValue(); err != io.EOF {
			t.Errorf("SkipValue = %v, want io.EOF", err)
		}
		if n := d.StackDepth(); n != 0 {
			t.Errorf("StackDepth = %d, want 0", n)
		}
		if k, n := d.StackIndex(0); k != 0 || n != 0 {
			t.Errorf("StackIndex(0) = %v, %d, want 0, 0", k, n)
		}
		if p := d.StackPointer(); p != "" {
			t.Errorf("StackPointer = %q, want empty", p)
		}
		if n := d.InputOffset(); n != 0 {
			t.Errorf("InputOffset = %d, want 0", n)
		}
		if err := d.checkEOF(); err != nil {
			t.Errorf("checkEOF = %v, want nil", err)
		}
		if _, _, _, err := d.nextTokenPosition(); err != io.EOF {
			t.Errorf("nextTokenPosition error = %v, want io.EOF", err)
		}
	}
	var d2 Decoder
	if _, err := d2.ReadValue(); err != io.EOF {
		t.Errorf("ReadValue = %v, want io.EOF", err)
	}
	// The zero Decoder can still be reset.
	d.Reset(strings.NewReader("a"))
	if got, err := readAllTokens(&d); err != nil || got != `":a` {
		t.Errorf("after Reset: %q, %v", got, err)
	}
}

// TestDecoderErrorPointer checks that an error raised while reading a value
// points at that value, not the previous one. While a mapping awaits a key, the
// error points at the mapping, as in jsontext.
func TestDecoderErrorPointer(t *testing.T) {
	for _, tt := range []struct {
		in  string
		ptr Pointer
	}{
		{"a: 1\nb: [1, \"x\n", "/b/1"},
		{"a: [1, *u]", "/a/1"},
		{"a: 1\nb: !!int x", "/b"},
		{"a: 1\n!!int x: 2", ""},
		{"a:\n  b: 1\n  !!int x: 2", "/a"},
		{"[[1], [!!int x]]", "/1/0"},
		{"{[a, !!int x]: 1}", "//1"},
		{"!!int x", ""},
		{"a: 1\nb: 2\na: 3", "/a"}, // a duplicate key is the key that was read
	} {
		_, err := readAllTokens(NewDecoder(strings.NewReader(tt.in)))
		var se *SyntacticError
		if !errors.As(err, &se) {
			t.Errorf("%q: error = %v, want *SyntacticError", tt.in, err)
			continue
		}
		if se.YAMLPointer != tt.ptr {
			t.Errorf("%q: pointer = %q, want %q (%v)", tt.in, se.YAMLPointer, tt.ptr, err)
		}
	}
}

// aliasBomb returns a document with an anchored scalar of n bytes aliased
// 200 times in an anchored sequence, which is aliased 4 times.
func aliasBomb(n int) string {
	var b strings.Builder
	b.WriteString("a: &a " + strings.Repeat("x", n) + "\n")
	b.WriteString("b: &b [" + strings.Repeat("*a,", 199) + "*a]\n")
	b.WriteString("c: [*b,*b,*b,*b]\n")
	return b.String()
}

// TestDecoderAliasBudgetBytes checks that the alias budget bounds the text
// delivered relative to the input, while realistic documents with aliases
// decode.
func TestDecoderAliasBudgetBytes(t *testing.T) {
	in := aliasBomb(16 << 10)
	for _, mode := range []string{"bytes", "reader"} {
		d := new(Decoder)
		if mode == "bytes" {
			d.reset([]byte(in), nil)
		} else {
			d.Reset(strings.NewReader(in))
		}
		var text int
		var err error
		for {
			var tok Token
			if tok, err = d.ReadToken(); err != nil {
				break
			}
			text += len(tok.str)
		}
		if !errors.Is(err, ErrAliasLimit) {
			t.Errorf("%s: error = %v, want %v", mode, err, ErrAliasLimit)
		}
		// The scalar text delivered is bounded relative to the input.
		if limit := 8*replayBase + 8*replayFactor*len(in); text > limit {
			t.Errorf("%s: delivered %d bytes of text for %d bytes of input, want at most %d", mode, text, len(in), limit)
		}
	}

	// Configurations with a few aliases of moderately large nodes work.
	var b strings.Builder
	b.WriteString("defaults: &defaults\n")
	for i := range 100 {
		b.WriteString("  key" + strconv.Itoa(i) + ": " + strings.Repeat("v", 20) + "\n")
	}
	b.WriteString("text: &text " + strings.Repeat("t", 4096) + "\n")
	b.WriteString("services:\n")
	for i := range 30 {
		b.WriteString("  s" + strconv.Itoa(i) + ": {config: *defaults, text: *text}\n")
	}
	if _, err := readAllTokens(NewDecoder(strings.NewReader(b.String()))); err != nil {
		t.Errorf("configuration with aliases: %v", err)
	}
	// So do small documents that alias a lot relative to their size.
	small := "a: &a [x, y, z]\nb: [*a, *a, *a, *a, *a, *a, *a, *a, *a, *a]\nc: &c " + strings.Repeat("s", 1000) + "\nd: [*c, *c, *c, *c, *c, *c, *c, *c]\n"
	if _, err := readAllTokens(NewDecoder(strings.NewReader(small))); err != nil {
		t.Errorf("small document with aliases: %v", err)
	}
}

// TestDecoderRegressionAllocs checks that number keys, tagged numbers, a byte
// order mark and aliases decode without allocations once warmed up.
func TestDecoderRegressionAllocs(t *testing.T) {
	skipAllocsUnderRace(t)
	in := []byte("\uFEFF{1: a, 0x2: b, !!float 3: c, !!int 4: d, 5.5: e, \"\uFEFF\": f}\n---\n- &x [1, 2]\n- *x\n")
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

// tagDirectives returns a document with n %TAG directives of distinct
// handles, whose root node uses the last of them. The handles have the same
// length, so that comparing two of them costs the same however many there are.
func tagDirectives(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "%%TAG !t%05d! tag:example.com,2000:t%d/\n", i, i)
	}
	fmt.Fprintf(&b, "--- !t%05d!x a\n", n-1)
	return b.String()
}

// TestDecoderTagDirectiveLimit checks that a document may have 64 %TAG
// directives, that the 65th is an error at its position, and that the
// count starts afresh with each document. Before, the directives were
// unbounded and each one compared its handle with all those before it, so
// 40,000 of them (1.7 MB) took a second to decode.
func TestDecoderTagDirectiveLimit(t *testing.T) {
	const tag = `":a<tag:example.com,2000:t63/x>`
	runDecoderCases(t, []decoderCase{{
		name: "AtLimit",
		in:   tagDirectives(64),
		want: tag,
	}, {
		name: "PerDocument",
		in:   tagDirectives(64) + "...\n" + tagDirectives(64),
		want: tag + " " + tag,
	}, {
		name:    "OverLimit",
		in:      tagDirectives(65),
		wantErr: "yaml: line 65, column 1: too many %TAG directives (at most 64 per document)",
	}, {
		name:    "OverLimitSecondDocument",
		in:      tagDirectives(64) + "...\n" + tagDirectives(65),
		wantErr: "yaml: line 131, column 1: too many %TAG directives (at most 64 per document)",
	}, {
		name:    "Many",
		in:      tagDirectives(40000),
		wantErr: "yaml: line 65, column 1: too many %TAG directives (at most 64 per document)",
	}})
}

// aliasTokens returns a document of about pad bytes of comments, then an
// anchored sequence of 1022 one-byte scalars (the first anchored as x) and
// a sequence of n aliases to it, which replay n<<10 tokens. The comments
// raise the budget relative to the input above the tokens replayed.
func aliasTokens(pad, n int) string {
	var b strings.Builder
	for b.Len() < pad {
		b.WriteString("# " + strings.Repeat("padding ", 15) + "\n")
	}
	b.WriteString("a: &a [&x x" + strings.Repeat(", x", 1021) + "]\n")
	b.WriteString("b: [*a" + strings.Repeat(", *a", n-1) + "]\n")
	return b.String()
}

// countTokens reads in from a byte slice or a reader (mode) to its end and
// returns the number of tokens read and the error, nil at the end.
func countTokens(mode, in string, opts ...Options) (int, error) {
	d := new(Decoder)
	if mode == "bytes" {
		d.reset([]byte(in), nil, opts...)
	} else {
		d.Reset(strings.NewReader(in), opts...)
	}
	for n := 0; ; n++ {
		if _, err := d.ReadToken(); err != nil {
			if err == io.EOF {
				err = nil
			}
			return n, err
		}
	}
}

// TestDecoderAliasTokenLimit checks that the aliases of a document replay
// at most maxReplayTokens tokens, whatever their size and whatever
// WithAliasLimit: exactly that many decode, in each document of a stream,
// and one more fails at the alias that replays it. Before, comments raised
// the budget relative to the input enough to replay millions of one-byte
// tokens, which cost far more memory to unmarshal than their text.
func TestDecoderAliasTokenLimit(t *testing.T) {
	atLimit := aliasTokens(64<<10, maxReplayTokens>>10)
	over := atLimit + "c: *x\n"
	wantErr := fmt.Sprintf(`yaml: line %d, column 4: alias expansion exceeds the limit (at "/c")`, strings.Count(atLimit, "\n")+1)
	for _, opts := range [][]Options{nil, {WithAliasLimit(1 << 40)}} {
		for _, mode := range []string{"bytes", "reader"} {
			if _, err := countTokens(mode, atLimit, opts...); err != nil {
				t.Errorf("%s %v: %d replayed tokens: %v", mode, opts, maxReplayTokens, err)
			}
			if _, err := countTokens(mode, atLimit+"---\n"+atLimit, opts...); err != nil {
				t.Errorf("%s %v: two documents of %d replayed tokens: %v", mode, opts, maxReplayTokens, err)
			}
			if _, err := countTokens(mode, over, opts...); !errors.Is(err, ErrAliasLimit) || err.Error() != wantErr {
				t.Errorf("%s %v: %d replayed tokens: error = %v, want %s", mode, opts, maxReplayTokens+1, err, wantErr)
			}
		}
	}
}

// TestDecoderAliasTokenLimitQuick checks that a "billion laughs" of
// one-byte scalars, which comments keep within the budget relative to the
// input for tens of millions of tokens, stops quickly at maxReplayTokens.
func TestDecoderAliasTokenLimitQuick(t *testing.T) {
	in := strings.ReplaceAll(paddedLaughs(1<<20), "lol", "x")
	for _, mode := range []string{"bytes", "reader"} {
		start := time.Now()
		n, err := countTokens(mode, in)
		elapsed := time.Since(start)
		if !errors.Is(err, ErrAliasLimit) {
			t.Fatalf("%s: error = %v, want %v", mode, err, ErrAliasLimit)
		}
		// The replayed tokens and the few that the input holds.
		if n <= maxReplayTokens || n > maxReplayTokens+1000 {
			t.Errorf("%s: read %d tokens, want %d replayed and a few more", mode, n, maxReplayTokens)
		}
		if testing.Short() || raceEnabled {
			continue // timings are not meaningful
		}
		t.Logf("%s: failed after %v", mode, elapsed)
		if elapsed > 500*time.Millisecond {
			t.Errorf("%s: took %v, want a quick failure", mode, elapsed)
		}
	}
}
