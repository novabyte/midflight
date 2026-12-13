// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"unicode/utf8"
)

type (
	namedString string
	namedBytes  []byte
)

// TestAppendQuote checks the escapes that AppendQuote writes and the offset of
// its error for invalid UTF-8.
func TestAppendQuote(t *testing.T) {
	tests := []struct {
		in, want  string
		errOffset int64 // -1 if no error is expected
	}{
		{"", `""`, -1},
		{"hello, world", `"hello, world"`, -1},
		{`say "hi" \ bye`, `"say \"hi\" \\ bye"`, -1},
		{"a\nb\tc\rd", `"a\nb\tc\rd"`, -1},
		{"\x00\a\b\v\f\x1b\x01\x7f", `"\0\a\b\v\f\e\x01\x7F"`, -1},
		{"\u0085\u2028\u2029\ufeff", `"\N\L\P\uFEFF"`, -1},
		{"\u0080\u009f\u00a0é日本\U0001F600", `"\x80\x9F` + "\u00a0é日本\U0001F600" + `"`, -1},
		{"\ufffe\uffff\ufffd", `"\uFFFE\uFFFF` + "\ufffd" + `"`, -1},
		{"  lead and trail  ", `"  lead and trail  "`, -1},
		{"a\xffb\xc3", `"a` + "\ufffd" + `b` + "\ufffd" + `"`, 1},
		{"\xff", `"` + "\ufffd" + `"`, 0},
	}
	for _, tt := range tests {
		check := func(name string, got []byte, err error) {
			t.Helper()
			if !strings.HasPrefix(string(got), "prefix:") || string(got[len("prefix:"):]) != tt.want {
				t.Errorf("%s(%q) = %q, want %q", name, tt.in, got, "prefix:"+tt.want)
			}
			if tt.errOffset < 0 {
				if err != nil {
					t.Errorf("%s(%q) error: %v", name, tt.in, err)
				}
				return
			}
			var serr *SyntacticError
			if !errors.As(err, &serr) || !errors.Is(err, errInvalidUTF8) || serr.ByteOffset != tt.errOffset {
				t.Errorf("%s(%q) error = %v, want invalid UTF-8 at offset %d", name, tt.in, err, tt.errOffset)
			}
		}
		got, err := AppendQuote([]byte("prefix:"), tt.in)
		check("AppendQuote[string]", got, err)
		got, err = AppendQuote([]byte("prefix:"), []byte(tt.in))
		check("AppendQuote[[]byte]", got, err)
		got, err = AppendQuote([]byte("prefix:"), namedString(tt.in))
		check("AppendQuote[namedString]", got, err)
		got, err = AppendQuote([]byte("prefix:"), namedBytes(tt.in))
		check("AppendQuote[namedBytes]", got, err)
	}
}

// quoteSamples are strings that exercise every escaping rule.
func quoteSamples() []string {
	samples := []string{
		"", " ", "a", "null", "true", "0x10", "- a", "a: b", "# c", "'", `"`, `\`,
		"\n", "\n\n", " a\n b ", "a\r\nb", "\t", "\ufeffbom", "x\u2028y", "---", "...",
		strings.Repeat("long text ", 200),
	}
	var all strings.Builder
	for r := rune(0); r < 0x3000; r++ {
		all.WriteRune(r)
	}
	for _, r := range []rune{0xd7ff, 0xe000, 0xfeff, 0xfffd, 0xfffe, 0xffff, 0x10000, 0x10ffff} {
		all.WriteRune(r)
	}
	return append(samples, all.String())
}

// TestAppendQuoteRoundTrip checks that the output of AppendQuote is one line
// that decodes back to the input.
func TestAppendQuoteRoundTrip(t *testing.T) {
	requireDecoder(t)
	for _, s := range quoteSamples() {
		q, err := AppendQuote(nil, s)
		if err != nil {
			t.Fatalf("AppendQuote(%q) error: %v", s, err)
		}
		if bytes.ContainsAny(q, "\n\r") {
			t.Errorf("AppendQuote(%q) = %q, spans multiple lines", s, q)
		}
		got, err := AppendUnquote(nil, q)
		if err != nil || string(got) != s {
			t.Errorf("AppendUnquote(AppendQuote(%q)) = %q, %v", s, got, err)
		}
		// The quoted scalar is also a valid document holding the string.
		d := NewDecoder(bytes.NewReader(q))
		tok, err := d.ReadToken()
		if err != nil || tok.Kind() != KindString || tok.Style() != StyleDoubleQuoted || tok.String() != s {
			t.Errorf("decoding %q = %v %v %q, %v", q, tok.Kind(), tok.Style(), tok.String(), err)
		}
	}
}

// TestAppendUnquote checks the content that AppendUnquote gives for
// double-quoted, single-quoted and plain scalars.
func TestAppendUnquote(t *testing.T) {
	requireDecoder(t)
	tests := []struct {
		in, want string
	}{
		{`""`, ""},
		{`''`, ""},
		{`"a\tb\x41\u00e9\U0001F600\N\L\P\0\e\/\ \""`, "a\tbAé\U0001F600\u0085\u2028\u2029\x00\x1b/ \""},
		{`'it''s \n'`, `it's \n`},
		{"plain text", "plain text"},
		{"a:b", "a:b"},
		{"null", "null"},
		{"~", "~"},
		{"0x10", "0x10"},
		{"-.inf", "-.inf"},
		{"a\n  b\n\n  c", "a b\nc"},
		{"a\nb", "a b"},
		{"\"multi\n  line\n\n  text\"", "multi line\ntext"},
		{"\"escaped \\\n  break\"", "escaped break"},
		{"'single\n\n\n  folded'", "single\n\nfolded"},
		{"日本語", "日本語"},
	}
	for _, tt := range tests {
		for _, in := range []any{tt.in, []byte(tt.in), namedString(tt.in), namedBytes(tt.in)} {
			var got []byte
			var err error
			switch in := in.(type) {
			case string:
				got, err = AppendUnquote([]byte("prefix:"), in)
			case []byte:
				got, err = AppendUnquote([]byte("prefix:"), in)
			case namedString:
				got, err = AppendUnquote([]byte("prefix:"), in)
			case namedBytes:
				got, err = AppendUnquote([]byte("prefix:"), in)
			}
			if err != nil || string(got) != "prefix:"+tt.want {
				t.Errorf("AppendUnquote(%T(%q)) = %q, %v, want %q", in, tt.in, got, err, "prefix:"+tt.want)
			}
		}
	}
}

// TestAppendUnquoteErrors checks that AppendUnquote rejects anything but a
// single flow scalar and leaves dst unchanged.
func TestAppendUnquoteErrors(t *testing.T) {
	requireDecoder(t)
	tests := []struct {
		in      string
		wantErr error // nil to accept any syntax error
	}{
		{"", io.ErrUnexpectedEOF},
		{"# only a comment", io.ErrUnexpectedEOF},
		{" a", errUnquoteBefore},
		{"\ufeffa", errUnquoteBefore},
		{"--- a", errUnquoteBefore},
		{"%YAML 1.2\n--- a", errUnquoteBefore},
		{"a ", errUnquoteAfter},
		{"a\n", errUnquoteAfter},
		{`"a" `, errUnquoteAfter},
		{"a # comment", errUnquoteAfter},
		{"a\n...", errUnquoteAfter},
		{"a\n--- b", errUnquoteAfter},
		{"'a'b", nil},
		{"a: b", errUnquoteNotScalar},
		{"- a", errUnquoteNotScalar},
		{"[a]", errUnquoteNotScalar},
		{"{a: b}", errUnquoteNotScalar},
		{`"a": b`, errUnquoteNotScalar},
		{"|\n  text\n", errUnquoteBlock},
		{">-\n  text", errUnquoteBlock},
		{"!!str a", errUnquoteProperties},
		{"&x a", errUnquoteProperties},
		{"! a", errUnquoteProperties},
		{"*x", nil},
		{`"unterminated`, nil},
		{`"bad \q escape"`, nil},
		{"'unterminated", nil},
		{"!!int a", nil},
	}
	for _, tt := range tests {
		got, err := AppendUnquote([]byte("prefix:"), tt.in)
		var serr *SyntacticError
		switch {
		case !errors.As(err, &serr):
			t.Errorf("AppendUnquote(%q) error = %v, want SyntacticError", tt.in, err)
		case tt.wantErr != nil && !errors.Is(err, tt.wantErr):
			t.Errorf("AppendUnquote(%q) error = %v, want %v", tt.in, err, tt.wantErr)
		}
		if string(got) != "prefix:" {
			t.Errorf("AppendUnquote(%q) = %q, want dst unchanged", tt.in, got)
		}
	}

	// Trailing content is reported at its offset.
	_, err := AppendUnquote(nil, "abc # comment")
	if serr, ok := err.(*SyntacticError); !ok || serr.ByteOffset != 3 {
		t.Errorf("AppendUnquote trailing content error = %#v, want offset 3", err)
	}
}

// TestAppendUnquoteInvalidUTF8 checks that AppendUnquote replaces invalid UTF-8
// and reports the offset of the first invalid byte.
func TestAppendUnquoteInvalidUTF8(t *testing.T) {
	requireDecoder(t)
	for _, tt := range []struct {
		in, want string
		offset   int64
	}{
		{"a\xffb", "a\ufffdb", 1},
		{"\"x\xc3\"", "x\ufffd", 2},
		{"'\xff\xfe'", "\ufffd\ufffd", 1},
	} {
		got, err := AppendUnquote([]byte("prefix:"), tt.in)
		if string(got) != "prefix:"+tt.want {
			t.Errorf("AppendUnquote(%q) = %q, want %q", tt.in, got, "prefix:"+tt.want)
		}
		var serr *SyntacticError
		if !errors.As(err, &serr) || !errors.Is(err, errInvalidUTF8) || serr.ByteOffset != tt.offset {
			t.Errorf("AppendUnquote(%q) error = %v, want invalid UTF-8 at offset %d", tt.in, err, tt.offset)
		}
	}
	// Structural errors take precedence over invalid UTF-8.
	got, err := AppendUnquote([]byte("prefix:"), "[\xff]")
	if !errors.Is(err, errUnquoteNotScalar) || string(got) != "prefix:" {
		t.Errorf("AppendUnquote([\\xff]) = %q, %v", got, err)
	}
}

// TestAppendFormat checks the output of AppendFormat for single and multiple
// documents and options.
func TestAppendFormat(t *testing.T) {
	requireDecoder(t)
	tests := []struct {
		in   string
		opts []Options
		want string
	}{
		{in: "a", want: "a"},
		{in: "--- # comment\n'a'\n...\n", want: "'a'"},
		{in: "{a: [1, 'b'], c: {d: e}}", want: "a:\n  - 1\n  - 'b'\nc:\n  d: e\n"},
		{in: "a:\n- 1\n- b\n", opts: []Options{FlowStyle(true)}, want: "{a: [1, b]}"},
		{in: "a: {b: c}", opts: []Options{WithIndent(4)}, want: "a:\n    b: c\n"},
		{in: "a: 1\n---\n[x, y]\n--- z\n", want: "a: 1\n---\n- x\n- y\n--- z\n"},
		{in: "a: 1\n---\n[x, y]\n--- z\n", opts: []Options{FlowStyle(true)}, want: "{a: 1}\n--- [x, y]\n--- z\n"},
		{in: "---\n---\n", want: "null\n---\n"},
		{in: "a: &x [1]\nb: *x\n", want: "a:\n  - 1\nb:\n  - 1\n"},
		{in: "a: &x [1]\nb: *x\n", opts: []Options{ExpandAliases(false)}, want: "a: &x\n  - 1\nb: *x\n"},
		{in: "a: 1\na: 2", opts: []Options{AllowDuplicateKeys(true)}, want: "a: 1\na: 2\n"},
		{in: "%YAML 1.2\n%TAG !e! tag:example.com,2000:\n--- !e!x {k: v}\n", want: "!<tag:example.com,2000:x>\nk: v\n"},
	}
	for _, tt := range tests {
		got, err := AppendFormat([]byte("prefix:"), tt.in, tt.opts...)
		if err != nil || string(got) != "prefix:"+tt.want {
			t.Errorf("AppendFormat(%q) = %q, %v, want %q", tt.in, got, err, "prefix:"+tt.want)
		}
		got, err = AppendFormat(nil, []byte(tt.in), tt.opts...)
		if err != nil || string(got) != tt.want {
			t.Errorf("AppendFormat([]byte(%q)) = %q, %v, want %q", tt.in, got, err, tt.want)
		}
	}
}

// TestAppendFormatMatchesValueFormat checks that AppendFormat gives the same
// result as Value.Format for a single document.
func TestAppendFormatMatchesValueFormat(t *testing.T) {
	requireDecoder(t)
	for _, in := range []string{
		"a", "'a'", "[1, 2]", "{a: [1, {b: c}], d: |\n  text\n}", "a: &x 1\nb: *x",
		"? [complex, key]\n: value\n", "- |+\n  keep\n\n", "!!str 1",
	} {
		for _, opts := range [][]Options{nil, {FlowStyle(true)}, {WithIndent(3)}} {
			v := Value(in)
			verr := v.Format(opts...)
			got, err := AppendFormat(nil, in, opts...)
			if (err != nil) != (verr != nil) || string(got) != string(v) {
				t.Errorf("AppendFormat(%q, %v) = %q, %v; Value.Format = %q, %v", in, opts, got, err, v, verr)
			}
		}
	}
}

// TestAppendFormatErrors checks that AppendFormat appends src unchanged on
// error, including for a src without documents.
func TestAppendFormatErrors(t *testing.T) {
	requireDecoder(t)
	for _, tt := range []struct {
		in   string
		opts []Options
	}{
		{in: ""},
		{in: "# only a comment\n"},
		{in: "["},
		{in: "a: 1\n--- [\n"},
		{in: "a: 1\na: 2"},
		{in: "a: [[1]]", opts: []Options{WithDepthLimit(1)}},
		{in: "a: 1", opts: []Options{WithByteLimit(2)}},
	} {
		got, err := AppendFormat([]byte("prefix:"), tt.in, tt.opts...)
		var serr *SyntacticError
		if !errors.As(err, &serr) {
			t.Errorf("AppendFormat(%q) error = %v, want SyntacticError", tt.in, err)
		}
		if string(got) != "prefix:"+tt.in {
			t.Errorf("AppendFormat(%q) = %q, want src appended unchanged", tt.in, got)
		}
	}
}

// TestAppendFormatOverlap checks that AppendFormat works when dst and src
// overlap, on success and on error.
func TestAppendFormatOverlap(t *testing.T) {
	requireDecoder(t)
	// Format a value in place, as Value.Format does.
	buf := make([]byte, 0, 64)
	buf = append(buf, "{a: [1, 2], b: c}"...)
	got, err := AppendFormat(buf[:0], buf)
	if want := "a:\n  - 1\n  - 2\nb: c\n"; err != nil || string(got) != want {
		t.Errorf("AppendFormat in place = %q, %v, want %q", got, err, want)
	}
	// On error, src is appended even if it lies in the capacity of dst.
	buf = append(buf[:0], "prefix:[a"...)
	got, err = AppendFormat(buf[:len("prefix:")], buf[len("prefix:"):])
	if err == nil || string(got) != "prefix:[a" {
		t.Errorf("AppendFormat overlapping error = %q, %v", got, err)
	}
}

// TestAppendQuoteAllocs checks that AppendQuote does not allocate for strings
// and byte slices.
func TestAppendQuoteAllocs(t *testing.T) {
	skipAllocsUnderRace(t)
	s := "text with \"quotes\", \\ escapes,\nline breaks and unicode: \u2028 é"
	b := []byte(s)
	dst := make([]byte, 0, 1024)
	if n := testing.AllocsPerRun(100, func() { dst, _ = AppendQuote(dst[:0], s) }); n != 0 {
		t.Errorf("AppendQuote[string] allocs = %v, want 0", n)
	}
	if n := testing.AllocsPerRun(100, func() { dst, _ = AppendQuote(dst[:0], b) }); n != 0 {
		t.Errorf("AppendQuote[[]byte] allocs = %v, want 0", n)
	}
	bad := "invalid \xff UTF-8"
	if n := testing.AllocsPerRun(100, func() { dst, _ = AppendQuote(dst[:0], bad) }); n > 1 {
		t.Errorf("AppendQuote with invalid UTF-8 allocs = %v, want at most 1 (the error)", n)
	}
}

// TestAppendUnquoteAllocs checks that AppendUnquote does not allocate.
func TestAppendUnquoteAllocs(t *testing.T) {
	requireDecoder(t)
	skipAllocsUnderRace(t)
	dst := make([]byte, 0, 1024)
	for _, s := range []string{
		`"escaped \"text\"\twith\nbreaks \u00e9 and \
		  folded lines"`,
		"'single ''quoted''\n  folded'",
		"plain multi-line\n  scalar text",
		"plain",
	} {
		b := []byte(s)
		if n := testing.AllocsPerRun(100, func() { dst, _ = AppendUnquote(dst[:0], s) }); n != 0 {
			t.Errorf("AppendUnquote[string](%q) allocs = %v, want 0", s, n)
		}
		if n := testing.AllocsPerRun(100, func() { dst, _ = AppendUnquote(dst[:0], b) }); n != 0 {
			t.Errorf("AppendUnquote[[]byte](%q) allocs = %v, want 0", s, n)
		}
	}
}

// TestFirstInvalidUTF8 checks firstInvalidUTF8 against a reference built on
// utf8.ValidString.
func TestFirstInvalidUTF8(t *testing.T) {
	for _, s := range []string{"", "abc", "é", "a\xff", "\xc3", "ab\xed\xa0\x80"} {
		want := len(s)
		if !utf8.ValidString(s) {
			for i := range len(s) {
				if !utf8.ValidString(s[i:]) && utf8.ValidString(s[:i]) {
					r, size := utf8.DecodeRuneInString(s[i:])
					if r == utf8.RuneError && size == 1 {
						want = i
						break
					}
				}
			}
		}
		if got := firstInvalidUTF8(s); got != want {
			t.Errorf("firstInvalidUTF8(%q) = %d, want %d", s, got, want)
		}
	}
}
