// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"bytes"
	"strings"
	"testing"
)

// emptyNodeText reports whether b, the output of a single node written as a
// mapping value, is an empty value for omitempty. It is the reference for the
// emptiness that the Encoder tracks, and the check package yaml used before.
// After an optional ":" of an explicit key and any tags and anchors, the rest
// must be nothing, an empty quoted scalar, {}, [], the header of a block scalar
// without content (which the Encoder never writes), or a null word, untagged or
// tagged !!null.
func emptyNodeText(b []byte) bool {
	isSpace := func(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }
	trim := func(b []byte) []byte {
		for len(b) > 0 && isSpace(b[0]) {
			b = b[1:]
		}
		for len(b) > 0 && isSpace(b[len(b)-1]) {
			b = b[:len(b)-1]
		}
		return b
	}
	b = trim(b)
	if len(b) > 0 && b[0] == ':' && (len(b) == 1 || isSpace(b[1])) {
		b = trim(b[1:])
	}
	var tag []byte
	for len(b) > 0 && (b[0] == '!' || b[0] == '&') {
		i := 0
		for i < len(b) && !isSpace(b[i]) {
			i++
		}
		if b[0] == '!' {
			tag = b[:i]
		}
		b = trim(b[i:])
	}
	switch string(b) {
	case "", `""`, "''", "{}", "[]", "|", "|-", ">", ">-":
		return true
	case "null", "Null", "NULL", "~":
		return tag == nil || string(tag) == "!!null"
	}
	return false
}

// decodeValueTokens returns the tokens of the single node in src.
func decodeValueTokens(t *testing.T, src string) []Token {
	t.Helper()
	d := NewDecoder(strings.NewReader(src), ExpandAliases(false))
	var toks []Token
	for {
		tok, err := d.ReadToken()
		if err != nil {
			t.Fatalf("%q: %v", src, err)
		}
		toks = append(toks, tok.Clone())
		if d.StackDepth() == 0 {
			return toks
		}
	}
}

// TestEncoderLastNodeEmpty checks the EncoderLastNodeEmpty hook against
// the output of mapping values in various contexts.
func TestEncoderLastNodeEmpty(t *testing.T) {
	requireDecoder(t)
	var values [][]Token
	for _, src := range []string{
		"---", "~", "null", "Null", "NULL", "''", `""`, "!!null", "!!null null", "!!null ~", "!!null ''",
		`!!null ""`, "!!str", "!!str null", "!!str ''", "!foo", "!foo ~", "! ~", "!foo ''", "&a", "&a ~",
		"&a !!null NULL", "{}", "[]", "!!map {}", "&a []", "!foo {}", "[a]", "{a: b}", "[[]]", "{a: }",
		"[~]", "a", "0", "false", `"null"`, "'~'", "\"\\n\"", "\"\\t\"", "\" \\n\"", "\"\\n\\n\"", "\" \"",
		"|+\n\n", "|-\n  a\n", ">+\n\n\n", "\"\\t\\n\"", "\" \\t\\n\"", "\"\\n \"", "\"\\n\\t\"",
	} {
		values = append(values, decodeValueTokens(t, src))
	}
	for _, text := range []string{"", "\n", "\t\n", " \n", "\n\n", "  ", "\t", "\n\t", "a\n", "\r\n", " a"} {
		for _, style := range []Style{StyleAny, StylePlain, StyleSingleQuoted, StyleDoubleQuoted, StyleLiteral, StyleFolded} {
			values = append(values, []Token{String(text).WithStyle(style)})
			values = append(values, []Token{String(text).WithStyle(style).WithTag("!t")})
		}
	}
	values = append(values,
		[]Token{Null}, []Token{Null.WithTag(TagNull)}, []Token{Null.WithAnchor("n")}, []Token{Alias("x")},
		[]Token{String("")}, []Token{BeginMapping.WithTag("!m"), EndMapping},
		[]Token{BeginSequence, EndSequence}, []Token{BeginSequence.WithStyle(StyleBlock), EndSequence},
		[]Token{BeginMapping, String(""), Null, EndMapping},
	)

	longKey := strings.Repeat("k", 1100) // written as an explicit key
	for _, flow := range []bool{false, true} {
		for _, key := range []string{"key", longKey} {
			for _, val := range values {
				var bb bytes.Buffer
				e := NewEncoder(&bb, FlowStyle(flow))
				for _, tok := range []Token{BeginMapping, String("anchor"), String("v").WithAnchor("x"), String("m"), BeginMapping, String(key)} {
					if err := e.WriteToken(tok); err != nil {
						t.Fatal(err)
					}
				}
				start := e.OutputOffset()
				ok := true
				for _, tok := range val {
					if err := e.WriteToken(tok); err != nil {
						ok = false // the value cannot be written in this context
						break
					}
				}
				if !ok {
					continue
				}
				out := e.s.buf[start-e.s.baseOffset:]
				if got, want := (export{}).EncoderLastNodeEmpty(e), emptyNodeText(out); got != want {
					t.Errorf("flow=%v key=%d value %v: EncoderLastNodeEmpty = %v, want %v (output %q)",
						flow, len(key), val, got, want, out)
				}
			}
		}
	}
}

// TestEncoderLastNodeEmptyRestore checks that a failed write and a rollback
// restore the emptiness of the node completed last.
func TestEncoderLastNodeEmptyRestore(t *testing.T) {
	var e Encoder
	e.reset(nil, nil)
	for _, tok := range []Token{BeginMapping, String("a"), Null} {
		if err := e.WriteToken(tok); err != nil {
			t.Fatal(err)
		}
	}
	if !e.s.empty {
		t.Fatal("null value not reported as empty")
	}
	if err := e.WriteToken(String("a")); err == nil {
		t.Fatal("duplicate key not reported")
	}
	if err := e.WriteToken(EndSequence); err == nil {
		t.Fatal("mismatched end not reported")
	}
	if !e.s.empty {
		t.Error("failed writes changed the emptiness")
	}
	c, err := e.checkpoint()
	if err != nil || !c.valid {
		t.Fatalf("checkpoint = %v, %v", c.valid, err)
	}
	e.WriteToken(String("b"))
	e.WriteToken(String("x"))
	if e.s.empty {
		t.Fatal(`"x" reported as empty`)
	}
	if !e.rollback(&c) {
		t.Fatal("rollback failed")
	}
	if !e.s.empty {
		t.Error("rollback did not restore the emptiness")
	}
}
