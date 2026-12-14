// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"bytes"
	"errors"
	"strconv"
	"strings"
	"testing"
)

// checkRoundTrip encodes toks with opts, decodes the output with aliases
// unexpanded and checks that it gives the same tokens. It returns the output.
func checkRoundTrip(t *testing.T, opts []Options, toks ...Token) string {
	t.Helper()
	out, err := encodeTokens(opts, toks...)
	if err != nil {
		t.Fatalf("encode error: %v\noutput so far:\n%s", err, out)
	}
	got, _, err := decodeRecords([]byte(out), ExpandAliases(false), AllowDuplicateKeys(true))
	if err != nil {
		t.Fatalf("output does not decode: %v\noutput:\n%s", err, out)
	}
	if len(got) != len(toks) {
		t.Fatalf("got %d tokens, want %d: %v\noutput:\n%s", len(got), len(toks), got, out)
	}
	for i, tok := range toks {
		g := got[i]
		text := ""
		if tok.kind.isScalar() || tok.kind == KindAlias {
			text = tok.String()
		}
		if g.kind != tok.kind || g.tag != tok.tag || g.anchor != tok.anchor || (tok.kind != KindNull && g.text != text) {
			t.Fatalf("token %d: got %v, want %v %q\noutput:\n%s", i, g, tok.kind, text, out)
		}
	}
	return out
}

// TestEncoderLongAliasKey checks that an alias too long for an implicit key
// is written as an explicit key.
func TestEncoderLongAliasKey(t *testing.T) {
	requireDecoder(t)
	for _, n := range []int{1, 1022, 1023, 1024, 2000} {
		name := strings.Repeat("a", n)
		toks := []Token{
			BeginSequence,
			String("x").WithAnchor(name),
			BeginMapping, Alias(name), Int(1), EndMapping, // first key
			BeginMapping, String("k"), Int(0), Alias(name), Int(2), EndMapping, // later key
			BeginMapping, Alias(name), BeginSequence, Int(3), EndSequence, EndMapping,
			EndSequence,
		}
		for _, flow := range []bool{false, true} {
			t.Run(strconv.Itoa(n)+"/"+strconv.FormatBool(flow), func(t *testing.T) {
				out := checkRoundTrip(t, []Options{FlowStyle(flow)}, toks...)
				if explicit := strings.Contains(out, "? *"); explicit != (!flow && n >= maxImplicitKey-1) {
					t.Errorf("explicit key = %v for an alias of %d bytes\n%s", explicit, n, out)
				}
			})
		}
	}
}

// TestEncoderMergeKey checks that a string key << is quoted unless it is
// tagged or its token asks for the plain style, so that a YAML 1.1 reader,
// or Midflight, does not take it for a merge key. A value << stays plain.
func TestEncoderMergeKey(t *testing.T) {
	requireDecoder(t)
	tests := []struct {
		opts []Options
		toks []Token
		want string
	}{
		{nil, []Token{BeginMapping, String("<<"), String("<<"), EndMapping}, "\"<<\": <<\n"},
		{[]Options{FlowStyle(true)}, []Token{BeginMapping, String("<<"), Int(1), EndMapping}, "{\"<<\": 1}\n"},
		{nil, []Token{BeginSequence, BeginMapping, String("<<"), Int(1), EndMapping, EndSequence}, "- \"<<\": 1\n"},
		{nil, []Token{BeginMapping, String("<<").WithStyle(StylePlain), Int(1), EndMapping}, "<<: 1\n"},
		{nil, []Token{BeginMapping, String("<<").WithStyle(StyleSingleQuoted), Int(1), EndMapping}, "'<<': 1\n"},
		{nil, []Token{BeginMapping, String("<<").WithTag(TagStr), Int(1), EndMapping}, "!!str <<: 1\n"},
		{nil, []Token{BeginMapping, String("<<<"), Int(1), EndMapping}, "<<<: 1\n"},
	}
	for _, tt := range tests {
		if out := checkRoundTrip(t, tt.opts, tt.toks...); out != tt.want {
			t.Errorf("%v: output %q, want %q", tt.toks, out, tt.want)
		}
	}
	if plainKey("<<") {
		t.Error("plainKey(\"<<\") = true")
	}
}

// TestEncoderLongEmptyKey checks that the space written between an empty
// key's properties and ":" counts towards the implicit key limit.
func TestEncoderLongEmptyKey(t *testing.T) {
	requireDecoder(t)
	for _, n := range []int{1021, 1022, 1023, 1024} {
		tag := "!" + strings.Repeat("t", n-1)
		anchor := strings.Repeat("a", n-1)
		for _, key := range []Token{String("").WithTag(tag), emptyNull.WithAnchor(anchor)} {
			checkRoundTrip(t, nil, BeginMapping, String("k"), Int(0), key, Int(1), EndMapping)
			checkRoundTrip(t, nil, BeginMapping, key, Int(1), EndMapping)
		}
	}
}

// TestEncoderUndefinedAlias checks that an alias to an anchor not defined in
// the current document, or defined by a token that failed, is an error that
// leaves the output unchanged, while valid aliases are accepted.
func TestEncoderUndefinedAlias(t *testing.T) {
	tests := []struct {
		name string
		toks []Token // the last token must fail
	}{
		{"PreviousDocument", []Token{String("x").WithAnchor("a"), BeginSequence, Alias("a")}},
		{"OtherName", []Token{BeginSequence, String("x").WithAnchor("a"), Alias("b")}},
		{"FailedScalar", []Token{BeginSequence, String("\xff").WithAnchor("a"), Alias("a")}},
		{"FailedTag", []Token{BeginSequence, String("x").WithAnchor("a").WithTag("!\x01"), Alias("a")}},
		{"FailedCollection", []Token{BeginSequence, BeginMapping.WithAnchor("a").WithTag("!!seq"), Alias("a")}},
		{"DuplicateKey", []Token{BeginMapping, String("k"), Null, String("k").WithAnchor("a"), String("j"), Alias("a")}},
		{"Key", []Token{BeginMapping, Alias("a")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var e Encoder
			e.reset(nil, nil)
			n := len(tt.toks) - 1
			for _, tok := range tt.toks[:n] {
				e.WriteToken(tok) // some are expected to fail
			}
			before, offset := string(e.bytes()), e.OutputOffset()
			err := e.WriteToken(tt.toks[n])
			var serr *SyntacticError
			if !errors.As(err, &serr) || !errors.Is(err, errUndefinedAlias) {
				t.Fatalf("error = %v, want SyntacticError for an undefined alias", err)
			}
			if got := string(e.bytes()); got != before || e.OutputOffset() != offset {
				t.Errorf("output changed after error: %q", got)
			}
		})
	}

	requireDecoder(t)
	// Valid uses: within a document, after a redefinition, within the
	// anchored node itself, and after many anchors.
	checkRoundTrip(t, nil, BeginSequence, String("x").WithAnchor("a"), Alias("a"), EndSequence,
		BeginSequence.WithAnchor("a"), Alias("a"), EndSequence)
	checkRoundTrip(t, nil, BeginMapping.WithAnchor("m"), String("k").WithAnchor("a"), Alias("m"),
		String("j"), Alias("a"), EndMapping)
	var toks []Token
	toks = append(toks, BeginSequence)
	for i := range 100 {
		toks = append(toks, Int(int64(i)).WithAnchor("a"+strconv.Itoa(i)))
	}
	for i := range 100 {
		toks = append(toks, Alias("a"+strconv.Itoa(99-i)))
	}
	toks = append(toks, EndSequence)
	checkRoundTrip(t, nil, toks...)

	// Many anchors, then an undefined one.
	var e Encoder
	e.reset(nil, nil)
	for _, tok := range toks[:101] {
		if err := e.WriteToken(tok); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.WriteToken(Alias("a100")); !errors.Is(err, errUndefinedAlias) {
		t.Errorf("alias to an undefined anchor after 100 anchors: error = %v", err)
	}
}

// TestEncoderRollbackAnchor checks that a rolled back entry also forgets the
// anchors it defined.
func TestEncoderRollbackAnchor(t *testing.T) {
	for _, n := range []int{0, 20} { // anchors defined before the checkpoint
		var e Encoder
		e.reset(nil, nil)
		e.WriteToken(BeginMapping)
		for i := range n {
			e.WriteToken(String("k" + strconv.Itoa(i)))
			e.WriteToken(Int(int64(i)).WithAnchor("a" + strconv.Itoa(i)))
		}
		c, err := e.checkpoint()
		if err != nil || !c.valid {
			t.Fatalf("checkpoint = %v, %v", c.valid, err)
		}
		e.WriteToken(String("dropped"))
		e.WriteToken(String("x").WithAnchor("dropped"))
		if !e.rollback(&c) {
			t.Fatal("rollback failed")
		}
		e.WriteToken(String("next"))
		if err := e.WriteToken(Alias("dropped")); !errors.Is(err, errUndefinedAlias) {
			t.Errorf("%d: alias to a rolled back anchor: error = %v", n, err)
		}
		if n > 0 {
			if err := e.WriteToken(Alias("a0")); err != nil {
				t.Errorf("%d: alias to an earlier anchor: %v", n, err)
			}
		}
	}
}

// TestEncoderAnchorAllocs checks that writing many anchors and aliases does not
// allocate once warmed up.
func TestEncoderAnchorAllocs(t *testing.T) {
	skipAllocsUnderRace(t)
	var e Encoder
	e.reset(nil, nil)
	names := make([]string, 40)
	for i := range names {
		names[i] = "anchor" + strconv.Itoa(i)
	}
	write := func() {
		e.reset(e.bytes()[:0], nil)
		for range 2 {
			e.WriteToken(BeginSequence)
			for _, name := range names {
				e.WriteToken(String("v").WithAnchor(name))
			}
			for _, name := range names {
				if err := e.WriteToken(Alias(name)); err != nil {
					t.Fatal(err)
				}
			}
			e.WriteToken(EndSequence)
		}
	}
	write()
	if n := testing.AllocsPerRun(100, write); n > 0 {
		t.Errorf("allocations per run = %v, want 0", n)
	}
}

// TestEncoderTagsMatchDecoder checks that every tag accepted by the Encoder
// is read back unchanged, and that the others are rejected.
func TestEncoderTagsMatchDecoder(t *testing.T) {
	requireDecoder(t)
	for _, tag := range []string{
		"!", "!a", "!a b", "!a%b", "!é", "!\u0085", "!a!b", "!<x>", "!{a}",
		"tag:yaml.org,2002:str", "tag:yaml.org,2002:a b", "tag:yaml.org,2002:é",
		"tag:x.org,2000:a", "tag:x,2000:%41", "tag:yaml.org,2002:",
		"!\xff", "!a\x01", "!a\nb", "!a\tb", "!\ufeff", "!\u2028", "tag:yaml.org,2002:\x01",
		"tag:x,2000:a b", "tag:x,2000:é",
		"foo", "1a:b", ":a", "a%3Ab", "x:", "a+b.c-1:d", "urn:x",
	} {
		tok := String("x").WithTag(tag)
		out, err := encodeTokens(nil, BeginSequence, tok, EndSequence)
		if err != nil {
			if validTag(tag) {
				t.Errorf("tag %q: unexpected error: %v", tag, err)
			} else if !errors.Is(err, errInvalidTag) {
				t.Errorf("tag %q: error = %v, want %v", tag, err, errInvalidTag)
			}
			continue
		}
		recs, _, err := decodeRecords([]byte(out))
		if err != nil {
			t.Errorf("tag %q: output %q does not decode: %v", tag, out, err)
			continue
		}
		if len(recs) != 3 || recs[1].tag != tag {
			t.Errorf("tag %q: output %q decodes as %v", tag, out, recs)
		}
	}
}

// TestEncoderBytesBufferInterleaved checks that other code may write to, grow,
// reset or drain the bytes.Buffer of an Encoder between documents, and that
// OutputOffset counts only the Encoder's output.
func TestEncoderBytesBufferInterleaved(t *testing.T) {
	var bb bytes.Buffer
	e := NewEncoder(&bb)
	if err := e.WriteToken(String("doc1")); err != nil {
		t.Fatal(err)
	}
	bb.WriteString("# interleaved\n")
	if err := e.WriteToken(String("doc2")); err != nil {
		t.Fatal(err)
	}
	if got, want := bb.String(), "doc1\n# interleaved\n--- doc2\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
	if got, want := e.OutputOffset(), int64(len("doc1\n--- doc2\n")); got != want {
		t.Errorf("OutputOffset = %d, want %d", got, want)
	}

	// A large write reallocates the buffer, and writing a value built in
	// the buffer's spare capacity is permitted between documents.
	big := strings.Repeat("#", 1<<16) + "\n"
	bb.WriteString(big)
	v := append(bb.AvailableBuffer(), "[a, b]"...)
	if err := e.WriteValue(v); err != nil {
		t.Fatal(err)
	}
	bb.WriteString("# end\n")
	for _, tok := range []Token{BeginMapping, String("k"), String("v"), EndMapping} {
		if err := e.WriteToken(tok); err != nil {
			t.Fatal(err)
		}
	}
	want := "doc1\n# interleaved\n--- doc2\n" + big + "---\n- a\n- b\n# end\n---\nk: v\n"
	if got := bb.String(); got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
	if got, want := e.OutputOffset(), int64(len("doc1\n--- doc2\n---\n- a\n- b\n---\nk: v\n")); got != want {
		t.Errorf("OutputOffset = %d, want %d", got, want)
	}

	// The buffer may also be reset or drained between documents.
	bb.Reset()
	if err := e.WriteToken(Int(1)); err != nil {
		t.Fatal(err)
	}
	if got, want := bb.String(), "--- 1\n"; got != want {
		t.Errorf("output after Reset = %q, want %q", got, want)
	}
}

// TestValueLiteralRoundTrip checks that multi-line text that ReadValue
// double-quotes is written back as a literal block scalar in block style.
func TestValueLiteralRoundTrip(t *testing.T) {
	requireDecoder(t)
	const in = "run: |\n  echo a\n  echo b\n"
	d := NewDecoder(strings.NewReader(in))
	v, err := d.ReadValue()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(v), `{run: "echo a\necho b\n"}`; got != want {
		t.Fatalf("ReadValue = %q, want %q", got, want)
	}

	var e Encoder
	e.reset(nil, nil)
	if err := e.WriteValue(v); err != nil {
		t.Fatal(err)
	}
	if got := string(e.bytes()); got != in {
		t.Errorf("WriteValue output = %q, want %q", got, in)
	}

	f := v.Clone()
	if err := f.Format(); err != nil {
		t.Fatal(err)
	}
	if string(f) != in {
		t.Errorf("Format = %q, want %q", f, in)
	}
	if err := f.Compact(); err != nil {
		t.Fatal(err)
	}
	if string(f) != string(v) {
		t.Errorf("Compact = %q, want %q", f, v)
	}

	got, err := AppendFormat(nil, string(v)+"\n---\n"+string(v))
	if err != nil {
		t.Fatal(err)
	}
	if want := in + "---\n" + in; string(got) != want {
		t.Errorf("AppendFormat = %q, want %q", got, want)
	}

	// Text that a block scalar cannot hold stays double-quoted.
	f = Value(`["a\nb\r", "x"]`)
	if err := f.Format(); err != nil {
		t.Fatal(err)
	}
	if want := "- \"a\\nb\\r\"\n- \"x\"\n"; string(f) != want {
		t.Errorf("Format = %q, want %q", f, want)
	}
}
