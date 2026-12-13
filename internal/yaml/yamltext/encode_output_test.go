// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/novabyte/midflight/internal/yaml/internal/yamlopts"
)

// TestEncoderSingleQuotes checks that single-line text that cannot be plain
// and contains a backslash or a double quote is single-quoted unless it
// needs escapes.
func TestEncoderSingleQuotes(t *testing.T) {
	requireDecoder(t)
	tests := []struct {
		text  string
		block string // as a block mapping value
		flow  string // as a flow sequence entry
	}{
		{`^\d+: \w+$`, `'^\d+: \w+$'`, `'^\d+: \w+$'`},
		{`"quoted"`, `'"quoted"'`, `'"quoted"'`},
		{`it's \d: x`, `'it''s \d: x'`, `'it''s \d: x'`},
		{`'\'`, `'''\'''`, `'''\'''`},
		{` a\b `, `' a\b '`, `' a\b '`},
		{"\ta\"b\t", "'\ta\"b\t'", "'\ta\"b\t'"},
		{`\ `, `'\ '`, `'\ '`},
		{`"`, `'"'`, `'"'`},
		{`a\b`, `a\b`, `a\b`},                 // plain
		{`a"b`, `a"b`, `a"b`},                 // plain
		{`[a\b]`, `'[a\b]'`, `'[a\b]'`},       // plain only in block context... but starts with "["
		{`a,"b"`, `a,"b"`, `'a,"b"'`},         // plain in block context only
		{"a\\\x01", `"a\\\x01"`, `"a\\\x01"`}, // needs an escape
		{"a\"\u2028", `"a\"\L"`, `"a\"\L"`},
		{"a: b", `"a: b"`, `"a: b"`}, // no backslash or double quote
		{" a ", `" a "`, `" a "`},
		{"a'b c: d", `"a'b c: d"`, `"a'b c: d"`},
		{"\\\n\"", "|-\n  \\\n  \"", `"\\\n\""`}, // multi-line
		{"\\ \n\"", `"\\ \n\""`, `"\\ \n\""`},    // multi-line with trailing space
	}
	for _, tt := range tests {
		t.Run(tt.text, func(t *testing.T) {
			out := checkRoundTrip(t, nil, BeginMapping, String("k"), String(tt.text), EndMapping)
			if want := "k: " + tt.block + "\n"; out != want {
				t.Errorf("block value:\ngot  %q\nwant %q", out, want)
			}
			out = checkRoundTrip(t, nil, seqFlow(), String(tt.text), EndSequence)
			if want := "[" + tt.flow + "]\n"; out != want {
				t.Errorf("flow entry:\ngot  %q\nwant %q", out, want)
			}
			// As keys, in block and flow context.
			checkRoundTrip(t, nil, BeginMapping, String(tt.text), Int(1), EndMapping)
			checkRoundTrip(t, nil, BeginMapping.WithStyle(StyleFlow), String(tt.text), Int(1), EndMapping)
			// At the top level, with properties.
			checkRoundTrip(t, nil, String(tt.text).WithTag("!t").WithAnchor("a"))
		})
	}

	// Requested styles are honoured.
	for _, tt := range []struct {
		tok  Token
		want string
	}{
		{String(`a\b`).WithStyle(StyleDoubleQuoted), `"a\\b"`},
		{String(`"a`).WithStyle(StyleDoubleQuoted), `"\"a"`},
		{String(`a"b`).WithStyle(StyleSingleQuoted), `'a"b'`},
		{String("\"a\nb").WithStyle(StyleSingleQuoted), `"\"a\nb"`},
		{String(`"a`).WithStyle(StylePlain), `'"a'`},
	} {
		out := checkRoundTrip(t, nil, tt.tok)
		if out != tt.want+"\n" {
			t.Errorf("%v: got %q, want %q", tt.tok, out, tt.want+"\n")
		}
	}
}

// TestEncoderTrailingWhiteLiteral checks that multi-line text with a line
// that ends with white space is not written as a literal block scalar unless
// that is requested.
func TestEncoderTrailingWhiteLiteral(t *testing.T) {
	requireDecoder(t)
	tests := []struct {
		tok  Token
		want string // as a block mapping value
	}{
		{String("a \nb"), `"a \nb"`},
		{String("a\nb\t"), `"a\nb\t"`},
		{String("a\nb \n"), `"a\nb \n"`},
		{String("a\n\nb \n\n"), `"a\n\nb \n\n"`},
		{String(" a\nb "), `" a\nb "`},
		{String("a\\\nb "), `"a\\\nb "`},
		{String("a\n b"), "|-\n    a\n     b"},
		{String("\ta\nb"), "|-\n    \ta\n    b"},
		{String("a \nb").WithStyle(StyleLiteral), "|-\n    a \n    b"},
		{String("a\nb\t\n").WithStyle(StyleLiteral), "|\n    a\n    b\t"},
		{String("a \nb").WithStyle(StyleFolded), "|-\n    a \n    b"},
		{String("a \nb").WithStyle(StyleDoubleQuoted), `"a \nb"`},
	}
	for _, tt := range tests {
		toks := []Token{BeginMapping, String("k"), BeginMapping, String("v"), tt.tok, EndMapping, EndMapping}
		out := checkRoundTrip(t, nil, toks...)
		if want := "k:\n  v: " + tt.want + "\n"; out != want {
			t.Errorf("%q (%v):\ngot  %q\nwant %q", tt.tok.String(), tt.tok.Style(), out, want)
		}
		checkRoundTrip(t, []Options{FlowStyle(true)}, toks...)
		checkRoundTrip(t, nil, BeginSequence, tt.tok, EndSequence)
	}
}

// TestEncoderMultilineKey checks that multi-line keys are double-quoted
// implicit keys if they fit the 1024 character limit of implicit keys, as
// counted by the Decoder, and explicit keys otherwise.
func TestEncoderMultilineKey(t *testing.T) {
	requireDecoder(t)
	// The text written for key(c, n) is n+5 characters long: "c...c\nb".
	key := func(c string, n int) string { return strings.Repeat(c, n) + "\nb" }
	tests := []struct {
		name     string
		key      Token
		explicit bool
		literal  bool // written as a literal block scalar
	}{
		{"Short", String("a\nb"), false, false},
		{"TrailingBreak", String("a\n"), false, false},
		{"Under", String(key("x", 1019)), false, false},
		{"Over", String(key("x", 1020)), true, true},
		{"UnderMultiByte", String(key("é", 1019)), false, false},
		{"OverMultiByte", String(key("é", 1020)), true, true},
		{"UnderAnchor", String(key("x", 1016)).WithAnchor("a"), false, false},
		{"OverAnchor", String(key("x", 1017)).WithAnchor("a"), true, true},
		{"UnderEscaped", String(key("\x01", 254)), false, false},
		{"OverEscaped", String(key("\x01", 255)), true, false},
		{"Literal", String("a\nb").WithStyle(StyleLiteral), true, true},
		{"Folded", String("a\nb").WithStyle(StyleFolded), true, false},
		{"TrailingSpaceOver", String(key("x", 1018) + " \nc"), true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			toks := []Token{BeginMapping, String("a"), Int(0), tt.key, Int(1), EndMapping}
			out := checkRoundTrip(t, nil, toks...)
			body := strings.TrimPrefix(out, "a: 0\n")
			if explicit := strings.HasPrefix(body, "? "); explicit != tt.explicit {
				t.Errorf("explicit = %v, want %v\n%s", explicit, tt.explicit, out)
			}
			if literal := strings.Contains(body, "|"); literal != tt.literal {
				t.Errorf("literal = %v, want %v\n%s", literal, tt.literal, out)
			}
			if !tt.explicit && strings.Count(body, "\n") != 1 {
				t.Errorf("implicit key is not on one line\n%s", out)
			}

			// The first key of a mapping and a key in a sequence entry.
			checkRoundTrip(t, nil, BeginMapping, tt.key, Int(1), EndMapping)
			checkRoundTrip(t, nil, BeginSequence, BeginMapping, tt.key, BeginSequence, Int(1), EndSequence, EndMapping, EndSequence)

			// Flow context: always double-quoted, with "? " when too long.
			out = checkRoundTrip(t, []Options{FlowStyle(true)}, toks...)
			if strings.Contains(out, "|") || strings.Count(out, "\n") != 1 {
				t.Errorf("flow output is not one line\n%s", out)
			}
			checkRoundTrip(t, nil, BeginMapping.WithStyle(StyleFlow), tt.key, Int(1), EndMapping)
		})
	}

	out := checkRoundTrip(t, nil, BeginMapping, String("a\nb"), String("c\nd"), EndMapping)
	if want := "\"a\\nb\": |-\n  c\n  d\n"; out != want {
		t.Errorf("multi-line key and value:\ngot  %q\nwant %q", out, want)
	}
	out = checkRoundTrip(t, []Options{FlowStyle(true)}, BeginMapping, String("a\nb"), Int(1), EndMapping)
	if want := "{\"a\\nb\": 1}\n"; out != want {
		t.Errorf("flow:\ngot  %q\nwant %q", out, want)
	}
}

// indentTokens is a document with block collections nested in several ways.
var indentTokens = []Token{
	BeginMapping,
	String("seq"), BeginSequence, String("a"), String("b"), EndSequence,
	String("maps"), BeginSequence,
	BeginMapping, String("x"), Int(1), String("y"), BeginSequence, Int(2), EndSequence, EndMapping,
	BeginMapping, String("z"), BeginMapping, String("w"), String("v"), EndMapping, EndMapping,
	EndSequence,
	String("seqs"), BeginSequence,
	BeginSequence, Int(1), Int(2), EndSequence,
	BeginSequence, BeginSequence, Int(3), EndSequence, EndSequence,
	EndSequence,
	String("empty"), BeginSequence, EndSequence,
	String("tagged"), BeginSequence.WithTag("!t").WithAnchor("s"), String("c"), EndSequence,
	String("nested"), BeginMapping, String("in"), BeginSequence, String("d"), String("e\nf"), EndSequence, EndMapping,
	BeginSequence, String("key"), EndSequence, BeginSequence, String("value"), EndSequence,
	String("flow"), BeginSequence.WithStyle(StyleFlow), Int(1), EndSequence,
	EndMapping,
}

// TestEncoderIndentlessSequences checks the output of IndentlessSequences for
// sequences in mappings, sequences and explicit keys.
func TestEncoderIndentlessSequences(t *testing.T) {
	requireDecoder(t)
	tests := []struct {
		opts []Options
		want string
	}{{
		opts: []Options{IndentlessSequences(true)},
		want: `seq:
- a
- b
maps:
- x: 1
  y:
  - 2
- z:
    w: v
seqs:
- - 1
  - 2
- - - 3
empty: []
tagged: &s !t
- c
nested:
  in:
  - d
  - |-
    e
    f
? - key
: - value
flow: [1]
`,
	}, {
		opts: []Options{IndentlessSequences(true), WithIndent(4)},
		want: `seq:
- a
- b
maps:
- x: 1
  y:
  - 2
- z:
      w: v
seqs:
- - 1
  - 2
- - - 3
empty: []
tagged: &s !t
- c
nested:
    in:
    - d
    - |-
        e
        f
? - key
: - value
flow: [1]
`,
	}, {
		opts: []Options{IndentlessSequences(false), WithIndent(3)},
		want: `seq:
   - a
   - b
maps:
   - x: 1
     y:
        - 2
   - z:
        w: v
seqs:
   - - 1
     - 2
   - - - 3
empty: []
tagged: &s !t
   - c
nested:
   in:
      - d
      - |-
         e
         f
? - key
: - value
flow: [1]
`,
	}, {
		opts: []Options{IndentlessSequences(true), FlowStyle(true)},
		want: "{seq: [a, b], maps: [{x: 1, y: [2]}, {z: {w: v}}], seqs: [[1, 2], [[3]]], empty: [], tagged: &s !t [c], " +
			"nested: {in: [d, \"e\\nf\"]}, ? [key]: [value], flow: [1]}\n",
	}}
	for i, tt := range tests {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			out := checkRoundTrip(t, tt.opts, indentTokens...)
			if out != tt.want {
				t.Errorf("output:\n%s\nwant:\n%s\ngot  %q\nwant %q", out, tt.want, out, tt.want)
			}
		})
	}

	// A sequence that is the value of an explicit key, with properties so
	// that it is not written in the compact form.
	out := checkRoundTrip(t, []Options{IndentlessSequences(true)},
		BeginMapping, BeginSequence, Int(1), EndSequence, BeginSequence.WithTag("!t"), Int(2), EndSequence, EndMapping)
	if want := "? - 1\n: !t\n- 2\n"; out != want {
		t.Errorf("explicit key: got %q, want %q", out, want)
	}

	if v, ok := yamlopts.GetOption(IndentlessSequences(true), IndentlessSequences); !v || !ok {
		t.Errorf("GetOption(IndentlessSequences) = %v, %v", v, ok)
	}
}

// TestEncoderWithIndent checks that WithIndent defaults to 2 and is clamped to
// 16, and that the output uses the indent and reads back.
func TestEncoderWithIndent(t *testing.T) {
	requireDecoder(t)
	for _, tt := range []struct{ in, want int }{
		{-5, 2}, {0, 2}, {1, 1}, {2, 2}, {3, 3}, {9, 9}, {10, 10}, {16, 16}, {17, 16}, {1000, 16},
	} {
		if got, ok := yamlopts.GetOption(WithIndent(tt.in), WithIndent); got != tt.want || !ok {
			t.Errorf("GetOption(WithIndent(%d)) = %d, %v; want %d, true", tt.in, got, ok, tt.want)
		}
		for _, indentless := range []bool{false, true} {
			opts := []Options{WithIndent(tt.in), IndentlessSequences(indentless)}
			out := checkRoundTrip(t, opts, indentTokens...)
			if want := "nested:\n" + strings.Repeat(" ", tt.want) + "in:\n"; !strings.Contains(out, want) {
				t.Errorf("WithIndent(%d): output does not contain %q:\n%s", tt.in, want, out)
			}
			// Block scalars, including ones that need an indentation
			// indicator, which is at most 9.
			checkRoundTrip(t, opts, BeginMapping, String("a"), BeginSequence, String(" x\ny\n"), String("x\n y"), EndSequence,
				String("b"), String("  c\n"), EndMapping)
			checkRoundTrip(t, opts, String(" x\ny\n"))
		}
	}
	if _, ok := yamlopts.GetOption(FlowStyle(true), WithIndent); ok {
		t.Errorf("GetOption(WithIndent) reports an indent that was not set")
	}
}

// TestEncoderByteLimitPerDocument checks that the output byte limit applies
// to each document rather than to the whole stream.
func TestEncoderByteLimitPerDocument(t *testing.T) {
	var e Encoder
	e.reset(nil, nil, WithByteLimit(16))
	for i := range 100 {
		for _, tok := range []Token{BeginMapping, String("key"), Int(int64(i)), EndMapping} {
			if err := e.WriteToken(tok); err != nil {
				t.Fatalf("document %d: %v", i, err)
			}
		}
	}
	if err := e.WriteValue(Value("[ab, c]")); err != nil {
		t.Fatalf("WriteValue: %v", err)
	}
	if err := e.WriteToken(String(strings.Repeat("x", 11))); err != nil {
		t.Fatalf("document of 16 bytes: %v", err) // "--- " + 11 bytes + "\n"
	}

	// A document over the limit fails and leaves the state unchanged.
	for _, toks := range [][]Token{
		{String(strings.Repeat("x", 20))},
		{BeginSequence, String("abcdef"), String("abcdef"), String("abcdef")},
	} {
		before := len(e.bytes())
		var err error
		for _, tok := range toks {
			if err = e.WriteToken(tok); err != nil {
				break
			}
		}
		if !errors.Is(err, errOutputLimit) {
			t.Errorf("error = %v, want %v", err, errOutputLimit)
		}
		if e.StackDepth() > 0 {
			e.WriteToken(EndSequence)
		} else if len(e.bytes()) != before {
			t.Errorf("output changed after error")
		}
	}
	if err := e.WriteValue(Value(strings.Repeat("y", 30))); !errors.Is(err, errOutputLimit) {
		t.Errorf("WriteValue error = %v, want %v", err, errOutputLimit)
	}
	if err := e.WriteToken(String("ok")); err != nil {
		t.Errorf("document after errors: %v", err)
	}

	// No limit.
	for _, n := range []int64{0, -1} {
		e.reset(nil, nil, WithByteLimit(n))
		if err := e.WriteToken(String(strings.Repeat("x", 1<<16))); err != nil {
			t.Errorf("WithByteLimit(%d): %v", n, err)
		}
	}
}

// TestEncoderDepthLimitNone checks that a depth limit of zero or less
// means no limit.
func TestEncoderDepthLimitNone(t *testing.T) {
	for _, n := range []int{0, -1} {
		var e Encoder
		e.reset(nil, nil, WithDepthLimit(n))
		for i := range 20000 {
			if err := e.WriteToken(BeginSequence); err != nil {
				t.Fatalf("WithDepthLimit(%d): depth %d: %v", n, i, err)
			}
		}
	}
}
