// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"unicode/utf8"
)

// readAll reads every token of the stream in d and returns the first error
// other than io.EOF.
func readAll(d *Decoder) error {
	for {
		if _, err := d.ReadToken(); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

// decoders returns Decoders reading in from a []byte and from readers.
func decoders(in string, opts ...Options) map[string]*Decoder {
	return map[string]*Decoder{
		"bytes":   getBufferedDecoder([]byte(in), opts...),
		"reader":  NewDecoder(strings.NewReader(in), opts...),
		"onebyte": NewDecoder(iotest.OneByteReader(strings.NewReader(in)), opts...),
		"half":    NewDecoder(iotest.HalfReader(strings.NewReader(in)), opts...),
	}
}

// TestUnexpectedEOFErrors checks the messages of errors for input that ends
// inside a construct, and that they match io.ErrUnexpectedEOF.
func TestUnexpectedEOFErrors(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{`"abc`, `yaml: line 1, column 5: unexpected end of input in double-quoted scalar`},
		{`'abc`, `yaml: line 1, column 5: unexpected end of input in single-quoted scalar`},
		{`a: "abc\`, `yaml: line 1, column 8: unexpected end of input in double-quoted scalar (at "/a")`},
		{"- \"abc\n  ", `yaml: line 2, column 3: unexpected end of input in double-quoted scalar (at "/0")`},
		{"[1, 2", `yaml: line 1, column 6: unexpected end of input in flow collection (at "/2")`},
		{"{a: [1, {b: 2", `yaml: line 1, column 14: unexpected end of input in flow collection (at "/a/1")`},
		{"a: [\n  1,\n", `yaml: line 3, column 1: unexpected end of input in flow collection (at "/a/1")`},
	}
	for _, tt := range tests {
		for name, d := range decoders(tt.in) {
			err := readAll(d)
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Errorf("%s %q: error = %v, want io.ErrUnexpectedEOF", name, tt.in, err)
			}
			if _, ok := err.(*SyntacticError); !ok {
				t.Errorf("%s %q: error %T is not a *SyntacticError", name, tt.in, err)
			}
			if fmt.Sprint(err) != tt.want {
				t.Errorf("%s %q:\ngot  %v\nwant %v", name, tt.in, err, tt.want)
			}
		}

		var d Decoder
		d.reset([]byte(tt.in), nil)
		var err error
		for err == nil {
			_, err = d.ReadValue()
		}
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("ReadValue %q: error = %v, want io.ErrUnexpectedEOF", tt.in, err)
		}
		if _, err := AppendFormat(nil, tt.in); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("AppendFormat %q: error = %v, want io.ErrUnexpectedEOF", tt.in, err)
		}
		v := Value(tt.in)
		if err := v.Compact(); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("Compact %q: error = %v, want io.ErrUnexpectedEOF", tt.in, err)
		}
	}
	for _, in := range []string{`"abc`, `'abc`} {
		if _, err := AppendUnquote(nil, in); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("AppendUnquote %q: error = %v, want io.ErrUnexpectedEOF", in, err)
		}
	}

	// Other syntax errors, including truncated or invalid encodings, do not
	// match io.ErrUnexpectedEOF.
	for _, in := range []string{"a: b: c", "[1, 2]]", "a: \xff", "\xff\xfea\x00b"} {
		d := getBufferedDecoder([]byte(in))
		if err := readAll(d); err == nil || errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("%q: error = %v, want an error other than io.ErrUnexpectedEOF", in, err)
		}
	}
}

// TestLimitSentinels checks that exceeding each limit gives an error that
// matches its sentinel, with the expected message, from every decoder and from
// AppendFormat.
func TestLimitSentinels(t *testing.T) {
	var billion strings.Builder
	billion.WriteString("a: &a [x, x, x, x, x, x, x, x, x, x]\n")
	for c := 'b'; c <= 'j'; c++ {
		p := string(c - 1)
		fmt.Fprintf(&billion, "%c: &%c [%s]\n", c, c, strings.TrimSuffix(strings.Repeat("*"+p+", ", 10), ", "))
	}
	tests := []struct {
		name string
		in   string
		opts []Options
		is   error
		msg  string
	}{
		{"Depth", "[[[1]]]", []Options{WithDepthLimit(2)}, ErrDepthLimit,
			`yaml: line 1, column 3: exceeded max depth (at "/0/0")`},
		{"DepthBlock", "a:\n  b:\n    c: 1\n", []Options{WithDepthLimit(2)}, ErrDepthLimit,
			`yaml: line 3, column 5: exceeded max depth (at "/a/b")`},
		{"Bytes", "a: " + strings.Repeat("x", 100) + "\n", []Options{WithByteLimit(50)}, ErrByteLimit,
			`yaml: line 1, column 51: input exceeds the configured byte limit`},
		{"BytesLaterDocument", "a\n---\n" + strings.Repeat("x", 100) + "\n", []Options{WithByteLimit(50)}, ErrByteLimit,
			`yaml: line 3, column 47: input exceeds the configured byte limit`},
		{"Alias", billion.String(), nil, ErrAliasLimit, ``},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for name, d := range decoders(tt.in, tt.opts...) {
				err := readAll(d)
				if !errors.Is(err, tt.is) {
					t.Errorf("%s: error = %v, want %v", name, err, tt.is)
				}
				if tt.msg != "" && fmt.Sprint(err) != tt.msg {
					t.Errorf("%s:\ngot  %v\nwant %v", name, err, tt.msg)
				}
			}
			if _, err := AppendFormat(nil, tt.in, tt.opts...); !errors.Is(err, tt.is) {
				t.Errorf("AppendFormat: error = %v, want %v", err, tt.is)
			}
		})
	}

	// Encoder limits.
	var buf bytes.Buffer
	e := NewEncoder(&buf, WithDepthLimit(2))
	e.WriteToken(BeginSequence)
	e.WriteToken(BeginSequence)
	if err := e.WriteToken(BeginSequence); !errors.Is(err, ErrDepthLimit) {
		t.Errorf("WriteToken: error = %v, want %v", err, ErrDepthLimit)
	}
	if err := e.WriteValue(Value("[1]")); !errors.Is(err, ErrDepthLimit) {
		t.Errorf("WriteValue: error = %v, want %v", err, ErrDepthLimit)
	}
	e = NewEncoder(&buf, WithByteLimit(10))
	err := e.WriteToken(String(strings.Repeat("x", 20)))
	if !errors.Is(err, ErrByteLimit) {
		t.Errorf("WriteToken: error = %v, want %v", err, ErrByteLimit)
	}
	if want := "yaml: output exceeds the configured byte limit"; fmt.Sprint(err) != want {
		t.Errorf("WriteToken:\ngot  %v\nwant %v", err, want)
	}
	if err := e.WriteValue(Value(strings.Repeat("y", 20))); !errors.Is(err, ErrByteLimit) {
		t.Errorf("WriteValue: error = %v, want %v", err, ErrByteLimit)
	}
	v := Value("[[[1]]]")
	if err := v.Format(WithDepthLimit(2)); !errors.Is(err, ErrDepthLimit) {
		t.Errorf("Format: error = %v, want %v", err, ErrDepthLimit)
	}
}

// TestQuoteText checks how text from the input is quoted in error
// messages: as by strconv.Quote, with the middle of long text elided
// between characters and escape sequences.
func TestQuoteText(t *testing.T) {
	for _, s := range []string{"", "a", "a\"b\\c", "\u202e\u2028\x00\xff", strings.Repeat("é", 50), strings.Repeat("x", maxQuotedLen)} {
		if got, want := quoteText(s), strconv.Quote(s); got != want {
			t.Errorf("quoteText(%q) = %s, want %s", s, got, want)
		}
	}
	tests := []struct {
		in, want string
	}{
		{strings.Repeat("x", maxQuotedLen+1), `"` + strings.Repeat("x", 50) + "…" + strings.Repeat("x", 50) + `"`},
		{"head" + strings.Repeat("x", 1<<20) + "tail", `"head` + strings.Repeat("x", 46) + "…" + strings.Repeat("x", 46) + `tail"`},
		{strings.Repeat("\u202e", 100), `"` + strings.Repeat(`\u202e`, 8) + "…" + strings.Repeat(`\u202e`, 8) + `"`},
		{strings.Repeat("é", 100), `"` + strings.Repeat("é", 25) + "…" + strings.Repeat("é", 25) + `"`},
		{strings.Repeat("\xff", 100), `"` + strings.Repeat(`\xff`, 12) + "…" + strings.Repeat(`\xff`, 12) + `"`},
		{strings.Repeat("ab\n", 100), `"` + strings.Repeat(`ab\n`, 12) + `ab…\n` + strings.Repeat(`ab\n`, 12) + `"`},
	}
	for _, tt := range tests {
		got := quoteText(tt.in)
		if got != tt.want {
			t.Errorf("quoteText(%.20q...) = %s, want %s", tt.in, got, tt.want)
		}
		if !utf8.ValidString(got) || len(got) > maxQuotedLen+len(`"…"`) {
			t.Errorf("quoteText(%.20q...) = %s: %d bytes, valid UTF-8 %v", tt.in, got, len(got), utf8.ValidString(got))
		}
	}
}

// TestErrorTextBounded checks that errors quoting long text from the input
// (alias names, keys, values, tag handles, version numbers) stay short,
// and that alias names are escaped.
func TestErrorTextBounded(t *testing.T) {
	long := strings.Repeat("x", 1<<20)
	tests := []struct {
		name string
		in   string
		opts []Options
		want string // the message with long replaced by "<long>"
	}{
		{"UndefinedAlias", "a: *" + long + "\n", nil, `undefined alias "xxx…xxx" (at "/a")`},
		{"UndefinedAliasNoExpand", "a: *" + long + "\n", []Options{ExpandAliases(false)}, `undefined alias "xxx…xxx" (at "/a")`},
		{"RecursiveAlias", "&" + long + " [*" + long + "]", nil, `alias refers to an enclosing node: "xxx…xxx" (at "/0")`},
		{"DuplicateExplicitKey", "? " + long + "\n: 1\n? " + long + "\n: 2\n", nil, `duplicate mapping key "xxx…xxx" (at "/xxx…xxx")`},
		{"InvalidInt", "a: !!int " + long + "\n", nil, `invalid int value "xxx…xxx" (at "/a")`},
		{"InvalidIntQuoted", "a: !!int \"" + long + "\"\n", nil, `invalid int value "xxx…xxx" (at "/a")`},
		{"TagHandle", "!" + strings.Repeat("h", 1<<16) + "!x y\n", nil, `undefined tag handle "!hhh…hhh!"`},
		{"YAMLVersion", "%YAML " + strings.Repeat("2", 1<<16) + ".0\n--- a\n", nil, `unsupported YAML version "222…22.0"`},
	}
	elide := strings.NewReplacer(strings.Repeat("x", 50), "xxx", strings.Repeat("x", 49), "xxx", strings.Repeat("h", 49), "hhh", strings.Repeat("2", 50), "222", strings.Repeat("2", 48), "22")
	for _, tt := range tests {
		for name, d := range decoders(tt.in, tt.opts...) {
			err := readAll(d)
			if err == nil {
				t.Errorf("%s %s: no error", tt.name, name)
				continue
			}
			msg := err.Error()
			if len(msg) > 300 {
				t.Errorf("%s %s: error message of %d bytes: %.400s", tt.name, name, len(msg), msg)
				continue
			}
			if got := elide.Replace(msg); !strings.HasSuffix(got, tt.want) {
				t.Errorf("%s %s: error = %s\nwant suffix %s", tt.name, name, got, tt.want)
			}
		}
	}

	// Alias names are escaped like strconv.Quote, so that characters such
	// as U+202E (right-to-left override) and U+2028 (line separator) do
	// not appear as such in a message.
	for _, in := range []string{"a: *x\u202ey\u2028z\n", "&x\u202ey\u2028z [*x\u202ey\u2028z]"} {
		err := readAll(NewDecoder(strings.NewReader(in)))
		if err == nil || !strings.Contains(err.Error(), `"x\u202ey\u2028z"`) || strings.ContainsAny(err.Error(), "\u202e\u2028") {
			t.Errorf("%q: error = %v, want the alias name escaped", in, err)
		}
	}

	// The errors of the numeric accessors of Token are bounded too.
	if _, err := Scalar(strings.Repeat("9", 1<<20)).Int(); err == nil || len(err.Error()) > 200 {
		t.Errorf("Int error of %d bytes", len(fmt.Sprint(err)))
	}

	// So are those of the Encoder for an alias to an anchor it has not
	// written.
	e := NewEncoder(io.Discard)
	if err := e.WriteToken(BeginSequence); err != nil {
		t.Fatal(err)
	}
	if err := e.WriteToken(Alias("y\u202e" + long)); err == nil || len(err.Error()) > 300 || !strings.Contains(err.Error(), `"y\u202exxx`) {
		t.Errorf("WriteToken(Alias) error = %.400v", err)
	}
}

// TestSyntacticError checks the message of a SyntacticError, with and without a
// position and pointer, and with a long pointer shortened.
func TestSyntacticError(t *testing.T) {
	long := Pointer(strings.Repeat("/abcdefghij", 20))
	tests := []struct {
		err  *SyntacticError
		want string
	}{
		{&SyntacticError{ByteOffset: 10, Line: 2, Column: 3, YAMLPointer: "/a", Err: errors.New("bad thing")},
			`yaml: line 2, column 3: bad thing (at "/a")`},
		{&SyntacticError{ByteOffset: 10, Err: errors.New("bad thing")},
			`yaml: offset 10: bad thing`},
		{&SyntacticError{ByteOffset: 10, YAMLPointer: "/a/0", Err: errors.New("bad thing")},
			`yaml: offset 10: bad thing (at "/a/0")`},
		{&SyntacticError{Err: errors.New("bad thing")},
			`yaml: bad thing`},
		{&SyntacticError{YAMLPointer: "/a~1b", Err: errors.New("bad thing")},
			`yaml: bad thing (at "/a~1b")`},
		{&SyntacticError{Line: 1, Column: 1},
			`yaml: line 1, column 1: syntax error`},
		{&SyntacticError{Line: 3, Column: 1, YAMLPointer: long, Err: errors.New("bad thing")},
			`yaml: line 3, column 1: bad thing (at "/abcdefghij/abcdefghij/abcdefghij/abcdefghij/…/abcdefghij/abcdefghij/abcdefghij/abcdefghij")`},
		{&SyntacticError{Line: 3, Column: 1, YAMLPointer: Pointer("/" + strings.Repeat("é", 60)), Err: errors.New("bad thing")},
			`yaml: line 3, column 1: bad thing (at "/` + strings.Repeat("é", 24) + `…` + strings.Repeat("é", 25) + `")`},
	}
	for _, tt := range tests {
		if got := tt.err.Error(); got != tt.want {
			t.Errorf("Error() = %q, want %q", got, tt.want)
		}
	}
}
