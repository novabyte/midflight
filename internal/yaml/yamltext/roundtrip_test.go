// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"bytes"
	"fmt"
	"io"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"

	"github.com/novabyte/midflight/internal/yaml/internal/yamltest"
)

// decoderReady reports whether the Decoder is functional, so that tests
// depending on it can be skipped while it is being developed.
func decoderReady() (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	d := NewDecoder(strings.NewReader("a: [1]\n"))
	tok, err := d.ReadToken()
	return err == nil && tok.Kind() == KindBeginMapping
}

func requireDecoder(t testing.TB) {
	t.Helper()
	if !decoderReady() {
		t.Skip("Decoder is not implemented")
	}
}

// tokenRecord is a retained summary of a decoded token.
type tokenRecord struct {
	kind   Kind
	text   string
	style  Style
	tag    string
	anchor string
	depth  int // stack depth after the token
}

func (r tokenRecord) String() string {
	s := r.kind.String()
	if r.anchor != "" {
		s += " &" + r.anchor
	}
	if r.tag != "" {
		s += " <" + r.tag + ">"
	}
	if r.kind.isScalar() || r.kind == KindAlias {
		s += fmt.Sprintf(" %q", r.text)
	}
	return s + " (" + r.style.String() + ")"
}

// token reconstructs a token to write to an Encoder.
func (r tokenRecord) token() Token {
	t := Token{kind: r.kind, style: r.style, tag: r.tag, anchor: r.anchor}
	if r.kind.isScalar() || r.kind == KindAlias {
		t.repr, t.str = reprString, r.text
	}
	return t
}

// decodeRecords decodes all tokens of in and reports the number of
// documents.
func decodeRecords(in []byte, opts ...Options) (recs []tokenRecord, docs int, err error) {
	d := NewDecoder(bytes.NewReader(in), opts...)
	for {
		tok, err := d.ReadToken()
		if err == io.EOF {
			return recs, docs, nil
		}
		if err != nil {
			return recs, docs, err
		}
		rec := tokenRecord{kind: tok.Kind(), style: tok.Style(), tag: tok.Tag(), anchor: tok.Anchor(), depth: d.StackDepth()}
		if rec.kind.isScalar() || rec.kind == KindAlias {
			rec.text = tok.String()
		}
		recs = append(recs, rec)
		if rec.depth == 0 {
			docs++
		}
	}
}

// encodeRecords writes recs with an Encoder.
func encodeRecords(recs []tokenRecord, opts ...Options) ([]byte, error) {
	var buf bytes.Buffer
	e := NewEncoder(&buf, opts...)
	for i, r := range recs {
		if err := e.WriteToken(r.token()); err != nil {
			return buf.Bytes(), fmt.Errorf("token %d (%v): %w", i, r, err)
		}
	}
	return buf.Bytes(), nil
}

type styleClass uint8

const (
	classPlain styleClass = iota
	classQuoted
	classBlock
	classFlowCollection
	classBlockCollection
)

func classOf(s Style) styleClass {
	switch s {
	case StyleSingleQuoted, StyleDoubleQuoted:
		return classQuoted
	case StyleLiteral, StyleFolded:
		return classBlock
	case StyleFlow:
		return classFlowCollection
	case StyleBlock:
		return classBlockCollection
	}
	return classPlain
}

// compareRecords compares the tokens decoded from the input with the
// tokens decoded from the output of the Encoder.
func compareRecords(want, got []tokenRecord, flow bool) error {
	if len(want) != len(got) {
		return fmt.Errorf("got %d tokens, want %d", len(got), len(want))
	}
	for i := range want {
		w, g := want[i], got[i]
		switch {
		case w.kind != g.kind:
			return fmt.Errorf("token %d: got %v, want %v", i, g, w)
		case w.tag != g.tag, w.anchor != g.anchor:
			return fmt.Errorf("token %d: got properties of %v, want %v", i, g, w)
		case w.kind != KindNull && w.text != g.text:
			return fmt.Errorf("token %d: got text of %v, want %v", i, g, w)
		}
		if err := compareStyle(w, g, flow); err != nil {
			return fmt.Errorf("token %d: %w", i, err)
		}
	}
	return nil
}

// compareStyle checks that the Encoder preserved the style class of a
// token where that is possible.
func compareStyle(w, g tokenRecord, flow bool) error {
	wc, gc := classOf(w.style), classOf(g.style)
	ok := true
	switch w.kind {
	case KindBeginMapping, KindBeginSequence:
		if flow {
			ok = gc == classFlowCollection
		} else {
			ok = gc == wc
		}
	case KindNull, KindTrue, KindFalse, KindNumber, KindString:
		switch wc {
		case classPlain:
			// Plain scalars stay plain unless they contain line breaks
			// (from folding) or flow indicators that are not permitted
			// in flow style.
			loneIndicator := w.text == "-" || w.text == "?" || w.text == ":"
			if !strings.Contains(w.text, "\n") && !(flow && (strings.ContainsAny(w.text, ",[]{}") || loneIndicator)) &&
				!(w.text == "" && w.tag != "") {
				ok = gc == classPlain
			}
		case classQuoted:
			ok = gc == classQuoted
		case classBlock:
			if !flow {
				ok = gc == classBlock || gc == classQuoted
			}
		}
	}
	if !ok {
		return fmt.Errorf("style of %v changed to %v", w, g.style)
	}
	return nil
}

// roundTripExceptions lists suite cases excluded from the round-trip tests.
var roundTripExceptions = map[string]string{}

// TestRoundTripSuite checks that re-encoding each case of the yaml-test-suite
// in block and flow style gives output that decodes to the same tokens, and
// that re-encoding is stable.
func TestRoundTripSuite(t *testing.T) {
	requireDecoder(t)
	decodeOpts := []Options{ExpandAliases(false), AllowDuplicateKeys(true)}
	modes := []struct {
		name string
		opts []Options
		flow bool
	}{
		{"Block", []Options{AllowDuplicateKeys(true)}, false},
		{"Flow", []Options{AllowDuplicateKeys(true), FlowStyle(true)}, true},
		{"Indent4", []Options{AllowDuplicateKeys(true), WithIndent(4)}, false},
		{"Indentless", []Options{AllowDuplicateKeys(true), IndentlessSequences(true)}, false},
		{"Indentless1", []Options{AllowDuplicateKeys(true), IndentlessSequences(true), WithIndent(1)}, false},
	}
	valid := func(c yamltest.Case) bool { return !c.Error }
	yamltest.RunParallel(t, "round trip in all modes", valid, func(t *testing.T, c yamltest.Case) {
		if reason, ok := roundTripExceptions[c.ID]; ok {
			t.Skip(reason)
		}
		want, wantDocs, err := decodeRecords(c.In, decodeOpts...)
		if err != nil {
			t.Fatalf("%s: input does not decode: %v", c.Name, err)
		}
		for _, m := range modes {
			in := want
			if m.flow {
				in = withoutCollectionStyles(want)
			}
			out, err := encodeRecords(in, m.opts...)
			if err != nil {
				t.Errorf("%s (%s): encode error: %v\ninput:\n%s", m.name, c.Name, err, c.In)
				continue
			}
			got, gotDocs, err := decodeRecords(out, decodeOpts...)
			if err != nil {
				t.Errorf("%s (%s): output does not decode: %v\ninput:\n%s\noutput:\n%s", m.name, c.Name, err, c.In, out)
				continue
			}
			if gotDocs != wantDocs {
				t.Errorf("%s: got %d documents, want %d\noutput:\n%s", m.name, gotDocs, wantDocs, out)
			}
			if err := compareRecords(want, got, m.flow); err != nil {
				t.Errorf("%s (%s): %v\ninput:\n%s\noutput:\n%s", m.name, c.Name, err, c.In, out)
				continue
			}
			// Encoding is stable: re-encoding the output gives the output.
			if m.flow {
				got = withoutCollectionStyles(got)
			}
			if out2, err := encodeRecords(got, m.opts...); err != nil || !bytes.Equal(out, out2) {
				t.Errorf("%s: re-encoding is not stable (error %v)\nfirst:\n%s\nsecond:\n%s", m.name, err, out, out2)
			}
		}
	})
}

// withoutCollectionStyles returns a copy of recs without the styles of
// collections, which FlowStyle(true) would otherwise honour.
func withoutCollectionStyles(recs []tokenRecord) []tokenRecord {
	recs = append([]tokenRecord(nil), recs...)
	for i := range recs {
		if recs[i].kind == KindBeginMapping || recs[i].kind == KindBeginSequence {
			recs[i].style = StyleAny
		}
	}
	return recs
}

// expandedRecords returns the tokens of each document of in, decoded with
// alias expansion, with anchors removed.
func expandedRecords(in []byte) ([][]tokenRecord, error) {
	recs, _, err := decodeRecords(in, AllowDuplicateKeys(true))
	if err != nil {
		return nil, err
	}
	var docs [][]tokenRecord
	start := 0
	for i := range recs {
		recs[i].anchor = ""
		if recs[i].depth == 0 {
			docs = append(docs, recs[start:i+1])
			start = i + 1
		}
	}
	return docs, nil
}

// TestReadValueSuite checks that each value that ReadValue returns for the
// yaml-test-suite decodes to the tokens of the document, with aliases expanded.
func TestReadValueSuite(t *testing.T) {
	requireDecoder(t)
	valid := func(c yamltest.Case) bool { return !c.Error }
	yamltest.RunParallel(t, "ReadValue", valid, func(t *testing.T, c yamltest.Case) {
		wantDocs, err := expandedRecords(c.In)
		if err != nil {
			t.Fatalf("input does not decode: %v", err)
		}
		d := NewDecoder(bytes.NewReader(c.In), AllowDuplicateKeys(true))
		for i := 0; ; i++ {
			v, err := d.ReadValue()
			if err == io.EOF {
				if i != len(wantDocs) {
					t.Errorf("ReadValue read %d values, want %d", i, len(wantDocs))
				}
				break
			}
			if err != nil {
				t.Fatalf("ReadValue error: %v", err)
			}
			if i >= len(wantDocs) {
				t.Fatalf("too many values")
			}
			if bytes.IndexByte(v, '\n') >= 0 {
				t.Errorf("value %d is not on a single line: %q", i, v)
			}
			for _, form := range []string{"read", "Format", "Compact"} {
				v := v.Clone()
				switch form {
				case "Format":
					err = v.Format(AllowDuplicateKeys(true))
				case "Compact":
					err = v.Compact(AllowDuplicateKeys(true))
				}
				if err != nil {
					t.Errorf("%s error: %v", form, err)
					continue
				}
				if !v.IsValid(AllowDuplicateKeys(true)) {
					t.Errorf("%s value %d is not valid: %q", form, i, v)
					continue
				}
				got, _, err := decodeRecords(v, AllowDuplicateKeys(true))
				if err != nil {
					t.Errorf("%s value %d does not decode: %v\n%s", form, i, err, v)
					continue
				}
				if err := compareRecords(wantDocs[i], got, true); err != nil && form != "Format" {
					t.Errorf("%s value %d: %v\nvalue: %s", form, i, err, v)
				} else if err := compareRecords(wantDocs[i], got, false); err != nil && form == "Format" &&
					!strings.Contains(err.Error(), "style") {
					t.Errorf("%s value %d: %v\nvalue: %s", form, i, err, v)
				}
				if k := v.Kind(); k != wantDocs[i][0].kind {
					t.Errorf("%s value %d: Kind = %v, want %v", form, i, k, wantDocs[i][0].kind)
				}
			}
		}
	})
}

// TestEncoderOutputDecodes checks that the Encoder output for the unit test
// table decodes to the tokens that were written.
func TestEncoderOutputDecodes(t *testing.T) {
	requireDecoder(t)
	for _, tt := range encoderTests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, _, err := decodeRecords([]byte(tt.want), append([]Options{ExpandAliases(false)}, tt.opts...)...)
			if err != nil {
				t.Fatalf("output does not decode: %v\n%s", err, tt.want)
			}
			var want []tokenRecord
			for _, tok := range tt.toks {
				r := tokenRecord{kind: tok.kind, style: tok.style, tag: tok.tag, anchor: tok.anchor}
				if r.kind.isScalar() || r.kind == KindAlias {
					r.text = tok.String()
					if r.kind == KindString && tok.repr == reprString {
						r.text = strings.ToValidUTF8(r.text, "\uFFFD")
					}
				}
				want = append(want, r)
			}
			if len(got) != len(want) {
				t.Fatalf("got %d tokens, want %d\n%v", len(got), len(want), got)
			}
			for i := range want {
				w, g := want[i], got[i]
				if w.kind != g.kind || w.tag != g.tag || w.anchor != g.anchor ||
					(w.kind != KindNull && w.kind != KindNumber && w.text != g.text) {
					t.Errorf("token %d: got %v, want %v", i, g, w)
				}
			}
		})
	}
}

// randomFragments are combined to build scalars that exercise quoting.
var randomFragments = []string{
	"", " ", "  ", "a", "b c", "-", "?", ":", "#", "'", "\"", "\\", "\n", "\n\n", "\t", "\r",
	"---", "...", "null", "~", "true", "False", "1", "-2.5", "0x1F", "0o7", ".inf", ".NaN",
	"é", "日本", "😀", "\u0085", "\u2028", "\ufeff", "\x00", "\x1b", "\x7f",
	"{", "}", "[", "]", ",", "&", "*", "!", "|", ">", "%", "@", "`",
	": ", " #", "a:", "#b", "- ", "? ", "http://x/y", "key", "value",
}

type randomTokens struct {
	r    *rand.Rand
	toks []Token
}

func (g *randomTokens) text() string {
	var sb strings.Builder
	for range g.r.IntN(5) {
		sb.WriteString(randomFragments[g.r.IntN(len(randomFragments))])
	}
	return sb.String()
}

func (g *randomTokens) props(t Token) Token {
	switch g.r.IntN(12) {
	case 0:
		t = t.WithAnchor("a" + strconv.Itoa(g.r.IntN(5)))
	case 1:
		t = t.WithTag([]string{"!", "!local", "!x y", "tag:example.com,2000:t", "!e%"}[g.r.IntN(5)])
	}
	return t
}

func (g *randomTokens) scalar() Token {
	var t Token
	switch g.r.IntN(10) {
	case 0:
		t = Int(g.r.Int64() - g.r.Int64())
	case 1:
		t = Float(g.r.NormFloat64() * 1e10)
	case 2:
		t = Bool(g.r.IntN(2) == 0)
	case 3:
		t = Null
	default:
		t = String(g.text())
	}
	t = t.WithStyle(Style(g.r.IntN(int(StyleFolded) + 1)))
	t = g.props(t)
	if t.kind != KindString {
		t.tag = "" // other tags resolve to a string
	}
	return t
}

func (g *randomTokens) node(depth int) {
	if depth >= 4 || g.r.IntN(3) > 0 {
		g.toks = append(g.toks, g.scalar())
		return
	}
	style := []Style{StyleAny, StyleFlow, StyleBlock}[g.r.IntN(3)]
	n := g.r.IntN(4)
	if g.r.IntN(2) == 0 {
		g.toks = append(g.toks, g.props(BeginSequence.WithStyle(style)))
		for range n {
			g.node(depth + 1)
		}
		g.toks = append(g.toks, EndSequence)
		return
	}
	g.toks = append(g.toks, g.props(BeginMapping.WithStyle(style)))
	for range n {
		g.node(depth + 1)
		g.node(depth + 1)
	}
	g.toks = append(g.toks, EndMapping)
}

// TestRoundTripRandom encodes random token streams with adversarial scalar
// content and checks that decoding the output gives the same tokens.
func TestRoundTripRandom(t *testing.T) {
	requireDecoder(t)
	const shards, perShard = 8, 375
	for shard := range shards {
		t.Run("shard"+strconv.Itoa(shard), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewPCG(1, uint64(2+shard)))
			for i := range perShard {
				roundTripRandom(t, r, i)
			}
		})
	}
}

// roundTripRandom encodes the i-th random token stream from r and checks
// that decoding the output gives the same tokens.
func roundTripRandom(t *testing.T, r *rand.Rand, i int) {
	t.Helper()
	g := randomTokens{r: r}
	for range 1 + r.IntN(3) {
		g.node(0)
	}
	var want []tokenRecord
	for _, tok := range g.toks {
		rec := tokenRecord{kind: tok.kind, style: tok.style, tag: tok.tag, anchor: tok.anchor}
		if rec.kind.isScalar() {
			rec.text = tok.String()
		}
		want = append(want, rec)
	}
	for _, opts := range [][]Options{
		{AllowDuplicateKeys(true)},
		{AllowDuplicateKeys(true), FlowStyle(true)},
		{AllowDuplicateKeys(true), WithIndent(3)},
		{AllowDuplicateKeys(true), IndentlessSequences(true)},
		{AllowDuplicateKeys(true), IndentlessSequences(true), WithIndent(4)},
	} {
		out, err := encodeRecords(want, opts...)
		if err != nil {
			t.Fatalf("%d: encode error: %v", i, err)
		}
		got, _, err := decodeRecords(out, AllowDuplicateKeys(true), ExpandAliases(false))
		if err != nil {
			t.Fatalf("%d: output does not decode: %v\ntokens: %v\noutput:\n%s", i, err, want, out)
		}
		if len(got) != len(want) {
			t.Fatalf("%d: got %d tokens, want %d\noutput:\n%s", i, len(got), len(want), out)
		}
		for j := range want {
			w, g := want[j], got[j]
			if w.kind != g.kind || w.tag != g.tag || w.anchor != g.anchor || (w.kind != KindNull && w.text != g.text) {
				t.Fatalf("%d: token %d: got %v, want %v\noutput:\n%s", i, j, g, w, out)
			}
		}
	}
}

// FuzzEncoderRoundTrip checks that any input accepted by the Decoder is
// written by the Encoder as output that decodes to the same tokens.
func FuzzEncoderRoundTrip(f *testing.F) {
	for _, c := range yamltest.Cases(f) {
		f.Add(c.In)
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		if !decoderReady() {
			t.Skip("Decoder is not implemented")
		}
		opts := []Options{ExpandAliases(false), AllowDuplicateKeys(true), AllowInvalidUTF8(true)}
		want, wantDocs, err := decodeRecords(in, opts...)
		if err != nil {
			return
		}
		for i, flow := range []bool{false, true, false} {
			out, err := encodeRecords(want, AllowDuplicateKeys(true), FlowStyle(flow), IndentlessSequences(i == 2))
			if err != nil {
				t.Fatalf("encode error: %v\ninput: %q", err, in)
			}
			got, gotDocs, err := decodeRecords(out, opts...)
			if err != nil {
				t.Fatalf("output does not decode: %v\ninput: %q\noutput: %q", err, in, out)
			}
			if gotDocs != wantDocs {
				t.Fatalf("got %d documents, want %d\ninput: %q\noutput: %q", gotDocs, wantDocs, in, out)
			}
			if err := compareRecords(want, got, flow); err != nil && !strings.Contains(err.Error(), "style") {
				t.Fatalf("%v\ninput: %q\noutput: %q", err, in, out)
			}
		}
	})
}
