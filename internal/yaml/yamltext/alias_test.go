// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"github.com/novabyte/midflight/internal/yaml/internal/yamltest"
)

// lazyAnchorInputs exercise the recording of anchored nodes: unused,
// nested and redefined anchors, aliases within anchored nodes (to nodes
// before them, within them, or within an enclosing node that is still
// open), and every kind of content an anchored collection may hold.
var lazyAnchorInputs = []string{
	"a: &r\n  x: 1\n  y: [2, 3]\nb: 4\n",
	"a: &r\n  x: 1\n  y: [2, 3]\nb: *r\nc: *r\n",
	"a: &x [1, {b: c}]\nd: *x\ne: &y s\nf: *y\n",
	"- &a [x]\n- &b [*a, *a]\n- *b\n",
	"[&a x, *a, &a y, *a]",
	"[&a [x], *a, &a [y], *a]",
	"- &x 1\n- &o [*x, &x 2, *x]\n- *o\n- *x\n",
	"- &x [1]\n- &o [*x, &x [2], *x]\n- *o\n- *x\n",
	"- &x [1]\n- &o [a, *x, b]\n- *o\n- *x\n",
	"- &c [&x [1]]\n- &o [*x]\n- *o\n- *c\n- *x\n",
	"- &a1 [&a2 [&a3 [x]]]\n- *a3\n- *a2\n- *a1\n",
	"- &a1 [&a2 [&a3 [x]]]\n- *a1\n- *a2\n- *a3\n",
	"- &o [&p [&q [1], *q, z], y]\n- *o\n- *p\n- *q\n",
	"- &o\n  - &p\n    - &q {k: v}\n    - *q\n  - *p\n- *o\n",
	"a: &b\n  x: &a [1, 2]\n  y: *a\n  z: [*a]\nc: *b\n",
	"a: &o {x: &i [1], y: 2}\nb: *i\nc: *o\nd: *i\n",
	"k: &a\n- 1\n- 2\nj: *a\n",
	"k: &a\n  - 1\n  - [2, {x: y}]\nj: *a\n",
	"[&a [x: y], *a]",
	"[&p {a: b}: c, *p]",
	"{&a [k]: v, *a : w}",
	"? &k [a, b]\n: v\nx: *k\n",
	"a: &a\n  t: |\n    text\n    more\n  u: >\n    folded\n    text\n  v: |-\n    kept\nb: *a\n",
	"a: &a [\"a\\tb\", 'it''s', \"multi\n  line\"]\nb: *a\n",
	"a: &a\n  x: multi\n    line plain\n  y: 2\nb: *a\n",
	"a: &a # c\n  # c\n  x: 1 # c\n\n  # c\n  y: 2\nb: *a # c\n",
	"a: &a !!map {x: !!int 1, y: !custom z, !!str k: v, f: !!float 3}\nb: *a\n",
	"%TAG !e! tag:example.com,2000:\n---\na: &a !e!foo [!e!bar x, !<!verbatim> y]\nb: *a\n",
	"a: &a\n  x:\n  y:\n  ? z\nb: *a\n",
	"a: &a\nb: *a\n",
	"a: &a {}\nb: &b []\nc: [*a, *b]\n",
	"&a [1]\n---\n*a\n",
	"&a [1]\n--- &a [2]\n...\n--- [&a [3], *a]\n",
	"- &a [1]\n- &a [2, *a]\n- *a\n",
	"&a [b, *a]",
	"- &a [b]\n- *b\n",
	"- &k a\n- &m {*k : 1, a: 2}\n",
	"- &m {k: 1, j: 2}\n- [*m, *m]\n- {a: *m, b: *m}\n",
	"a: &a [[[1]]]\nb: [*a]\n",
	"a: &a\n  b: &b\n    c: &c [1]\n    d: *c\n  e: *b\nf: *a\ng: *c\n",
	"a: &a [x\xffy, \"q\xfe\"]\nb: *a\n",
	"a: &a [1, 2\nb: *a\n",
	"a: &a {x: 1, x: 2}\nb: *a\n",
	"- &s [\"" + strings.Repeat("x", 300) + "\", " + strings.Repeat("y", 5000) + "]\n- *s\n- [*s, *s]\n",
	aliasBomb(1 << 10),
	billionLaughs,
}

// lazyAnchorOptions are the option sets the inputs are decoded with.
var lazyAnchorOptions = [][]Options{
	nil,
	{AllowDuplicateKeys(true)},
	{WithDepthLimit(4)},
	{AllowInvalidUTF8(true)},
	{WithByteLimit(40)},
	{ExpandAliases(false)},
	{WithAliasLimit(40)},
	{WithAliasLimit(1000)},
}

// aliasCost is what alias expansion charged to the budget relative to the
// input over the stream, and to WithAliasLimit in the last document.
type aliasCost struct{ replayed, expanded int64 }

// tokenTrace records the tokens of a stream with their properties, style,
// number class and positions, and the final error.
func tokenTrace(d *Decoder, peek bool) (trace []string, replayed aliasCost, err error) {
	for {
		if peek {
			pt, perr := d.PeekToken()
			if perr == nil {
				trace = append(trace, "peek "+tokenString(pt))
			}
		}
		var tok Token
		tok, err = d.ReadToken()
		if err != nil {
			break
		}
		pos := d.TokenPosition()
		trace = append(trace, fmt.Sprintf("%s style=%v class=%d int=%v at=%d:%d+%d end=%d ptr=%s depth=%d",
			tokenString(tok), tok.Style(), tok.class, tok.IsInt(), pos.Line, pos.Column, pos.ByteOffset,
			d.InputOffset(), d.StackPointer(), d.StackDepth()))
	}
	return trace, aliasCost{d.s.replayed, d.s.expanded}, err
}

func errString(err error) string {
	if err == nil {
		return "<nil>"
	}
	return err.Error()
}

// compareLazyAnchors decodes in from a byte slice, where anchored
// collections are recorded lazily, and from readers returning tiny chunks,
// where they are recorded as they are read, and compares the results,
// including the cost charged to the alias budget and to the alias limit.
func compareLazyAnchors(t *testing.T, in string, opts ...Options) {
	t.Helper()
	d := new(Decoder)
	d.reset([]byte(in), nil, opts...)
	want, wantReplayed, wantErr := tokenTrace(d, false)

	d.reset([]byte(in), nil, opts...)
	got, gotReplayed, err := tokenTrace(d, true)
	var unpeeked []string
	for _, s := range got {
		if !strings.HasPrefix(s, "peek ") {
			unpeeked = append(unpeeked, s)
		}
	}
	if errString(err) != errString(wantErr) || gotReplayed != wantReplayed || !equalTraces(unpeeked, want) {
		t.Errorf("%q %v: with PeekToken:\n%s\nerror %v, replayed %v\nwant:\n%s\nerror %v, replayed %v",
			in, opts, strings.Join(unpeeked, "\n"), err, gotReplayed, strings.Join(want, "\n"), wantErr, wantReplayed)
	}

	if len(opts) == 1 && opts[0] == WithByteLimit(40) {
		// A reader stops at a line crossing the byte limit, while a byte
		// slice is read up to the limit (see TestDecoderByteLimitPerDocument).
		return
	}
	chunks := []int{1, 3, 4096}
	if raceEnabled {
		chunks = []int{1, 4096} // keep -race runs short
	}
	for _, n := range chunks {
		d.Reset(&chunkReader{r: strings.NewReader(in), n: n}, opts...)
		got, gotReplayed, err := tokenTrace(d, false)
		if errString(err) != errString(wantErr) || gotReplayed != wantReplayed || !equalTraces(got, want) {
			t.Errorf("%q %v: reader with %d-byte chunks:\n%s\nerror %v, replayed %v\nwant (bytes):\n%s\nerror %v, replayed %v",
				in, opts, n, strings.Join(got, "\n"), err, gotReplayed, strings.Join(want, "\n"), wantErr, wantReplayed)
		}
	}
}

func equalTraces(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestDecoderLazyAnchors checks that lazy and eager recording of anchored
// collections give the same results for lazyAnchorInputs, with LF and CRLF line
// breaks.
func TestDecoderLazyAnchors(t *testing.T) {
	for _, in := range lazyAnchorInputs {
		for _, opts := range lazyAnchorOptions {
			compareLazyAnchors(t, in, opts...)
			if crlf := strings.ReplaceAll(in, "\n", "\r\n"); crlf != in {
				compareLazyAnchors(t, crlf, opts...)
			}
		}
	}
}

// TestDecoderLazyAnchorsUsed checks that anchored collections read from a
// byte slice are recorded lazily: only those that an alias needs, each at
// most once.
func TestDecoderLazyAnchorsUsed(t *testing.T) {
	tests := []struct {
		in       string
		recorded []bool // per anchor, in order
	}{
		{"a: &r {x: 1}\nb: 2\n", []bool{false}},
		{"a: &r {x: 1}\nb: *r\n", []bool{true}},
		{"- &a [x]\n- &b [y]\n- *b\n", []bool{false, true}},
		{"- &o [&i [1], 2]\n- *i\n", []bool{true, true}}, // the enclosing node is recorded with it
		{"- &o [&i [1], 2]\n- &p [3]\n- *o\n", []bool{true, true, false}},
		{"- &o [&i [1], *i]\n- &p [3]\n", []bool{true, true, false}}, // recorded as read after *i
		{"- &s x\n- &o [1]\n", []bool{true, false}},                  // scalars are recorded when read
	}
	for _, tt := range tests {
		d := new(Decoder)
		d.reset([]byte(tt.in), nil)
		if _, err := readAllTokens(d); err != nil {
			t.Errorf("%q: %v", tt.in, err)
			continue
		}
		var got []bool
		for _, r := range d.s.ranges {
			got = append(got, r.lazy < 0)
		}
		if fmt.Sprint(got) != fmt.Sprint(tt.recorded) {
			t.Errorf("%q: recorded = %v, want %v", tt.in, got, tt.recorded)
		}
	}
}

// TestDecoderLazyAnchorsSuite checks that lazy and eager recording of anchored
// collections give the same results over the yaml-test-suite.
func TestDecoderLazyAnchorsSuite(t *testing.T) {
	requireDecoder(t)
	yamltest.RunParallel(t, "lazy anchors", nil, func(t *testing.T, c yamltest.Case) {
		compareLazyAnchors(t, string(c.In))
	})
}

// anchorMemory returns the fewest bytes allocated by five reads of in with
// d, warmed up, so that what the runtime allocates during one read does not
// count.
func anchorMemory(d *Decoder, in []byte, r func([]byte) io.Reader) uint64 {
	read := func() {
		if r != nil {
			d.Reset(r(in))
		} else {
			d.reset(in, nil)
		}
		for {
			if _, err := d.ReadToken(); err != nil {
				return
			}
		}
	}
	read()
	least := uint64(math.MaxUint64)
	for range 5 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		read()
		runtime.ReadMemStats(&after)
		least = min(least, after.TotalAlloc-before.TotalAlloc)
	}
	return least
}

// TestDecoderUnusedAnchorMemory checks that an anchor on a large mapping
// that no alias refers to costs no memory on byte slice input, and that an
// alias to it costs memory in proportion to the mapping.
func TestDecoderUnusedAnchorMemory(t *testing.T) {
	skipAllocsUnderRace(t)
	plain := anchoredMapping(1<<20, false)
	plain = bytes.Replace(plain, []byte("&r"), []byte("  "), 1)
	unused := anchoredMapping(1<<20, false)
	used := anchoredMapping(1<<20, true)
	d := new(Decoder)
	base := anchorMemory(d, plain, nil)
	if extra := int64(anchorMemory(d, unused, nil)) - int64(base); extra > 4<<10 {
		t.Errorf("an unused anchor on a %d-byte mapping allocates %d bytes, want at most %d", len(unused), extra, 4<<10)
	}
	if extra := int64(anchorMemory(d, used, nil)) - int64(base); extra < int64(len(used)) || extra > 8*int64(len(used)) {
		t.Errorf("an alias to a %d-byte mapping allocates %d bytes, want %d to %d", len(used), extra, len(used), 8*len(used))
	}
	// Reader input records anchored nodes as they are read.
	tiny := func(b []byte) io.Reader { return &chunkReader{r: bytes.NewReader(b), n: 7} }
	base = anchorMemory(d, plain, tiny)
	if extra := int64(anchorMemory(d, unused, tiny)) - int64(base); extra < int64(len(unused))/2 || extra > 8*int64(len(unused)) {
		t.Errorf("reader: an unused anchor on a %d-byte mapping allocates %d bytes, want %d to %d", len(unused), extra, len(unused)/2, 8*len(unused))
	}
}

// TestDecoderLazyAnchorParsedAhead checks that lazy recording does not depend
// on how far the parser read ahead of the alias (see parser.fill). Here the
// parser has already failed at the byte limit, and the error comes after the
// tokens of the aliases.
func TestDecoderLazyAnchorParsedAhead(t *testing.T) {
	d := new(Decoder)
	d.reset([]byte("- &a [x]\n- &b [*a, *a]\n- *b\n"), nil, WithByteLimit(24))
	got, err := readAllTokens(d)
	if want := `[ [&a ":x ] [&b [ ":x ] [ ":x ] ]`; got != want {
		t.Errorf("tokens = %s, want %s", got, want)
	}
	if want := "yaml: line 3, column 2: input exceeds the configured byte limit (at \"/2\")"; err == nil || err.Error() != want {
		t.Errorf("error = %v, want %s", err, want)
	}
}

// TestDecoderLazyAnchorErrors checks the errors of aliases to nodes
// recorded lazily, which are located at the alias.
func TestDecoderLazyAnchorErrors(t *testing.T) {
	tests := []struct {
		in   string
		opts []Options
		err  error
		msg  string
	}{
		{"a: &a [[1]]\nb: [*a]\n", []Options{WithDepthLimit(3)}, ErrDepthLimit, `line 2, column 5: exceeded max depth (at "/b/0/0")`},
		{"- &k a\n- &m {x: 1}\n- {*m : 1, *k : 2, a: 3}\n", nil, ErrDuplicateKey, `line 3, column 20: duplicate mapping key "a" (at "/2/a")`},
		{"&a [b, &c [*a]]", nil, nil, `line 1, column 12: alias refers to an enclosing node: "a"`},
		{billionLaughs, nil, ErrAliasLimit, ""},
	}
	for _, tt := range tests {
		for _, mode := range []string{"bytes", "reader"} {
			d := new(Decoder)
			if mode == "bytes" {
				d.reset([]byte(tt.in), nil, tt.opts...)
			} else {
				d.Reset(&chunkReader{r: strings.NewReader(tt.in), n: 2}, tt.opts...)
			}
			_, err := readAllTokens(d)
			if err == nil || tt.err != nil && !errors.Is(err, tt.err) || tt.msg != "" && !strings.Contains(err.Error(), tt.msg) {
				t.Errorf("%s %q: error = %v, want %v %q", mode, tt.in, err, tt.err, tt.msg)
			}
		}
	}
}

// TestArenaTokenSize checks that arenaToken stays at most 12 bytes.
func TestArenaTokenSize(t *testing.T) {
	if n := unsafe.Sizeof(arenaToken{}); n > 12 {
		t.Errorf("arenaToken is %d bytes, want at most 12", n)
	}
}
