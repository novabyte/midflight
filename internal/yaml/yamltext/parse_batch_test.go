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

	"github.com/novabyte/midflight/internal/yaml/internal/yamltest"
)

// fastPathInputs exercise the parsing of the value of a block mapping entry
// in the step of its plain key (sameLineValue) and the reuse of the extents
// of flow collections by the lookahead for implicit keys (flowSpans).
var fastPathInputs = []string{
	// Entries whose value is on the line of the key.
	"a: b\nc: d\n",
	"a: b # comment\nc: d #\n#e: f\ng: h\n",
	"a: b  \t\nc: d\t\n",
	"a:\tb\nc:\t\td\n",
	"a: b:c\nd: e::f\ng: h: i\n",
	"a: b: c\n",
	"a: b#c\nd: e#\n",
	"a: c:\nd: e\n",
	"a: http://example.com/x?y=1#z\n",
	"a: - b\nc: ? d\ne: : f\n",
	"a: -b\nc: ?d\ne: :f\n",
	"a: b\n  c\nd: e\n",
	"a: b\n\n  c\n\n\nd: e\n",
	"a: b\n  # comment\nc: d\n",
	"a: b\n c: d\n",
	"a: b\n  c: d\n",
	"a: b\n- c\n",
	"a: b\n  - c\n",
	"x:\n  a: b\n  c: d\n e: f\n",
	"- a: b\n  c: d\n- e: f\n",
	"a: 'b'\nc: \"d\"\ne: 'f''g'\nh: \"i\\tj\"\n",
	"a: 'b\n  c'\nd: \"e\n\n  f\"\n",
	"a: \"b\\x\"\nc: d\n",
	"a: \"b\nc: d\n",
	"a: [b, c]\nd: {e: f}\ng: [h\n  , i]\nj: {k: [l]}: m\n",
	"a: [b\nc: d\n",
	"a: &x b\nc: *x\nd: !t e\nf: &y [g]\nh: *y\ni: !!str 1\n",
	"a: |\n  b\nc: >\n  d\ne: f\n",
	"a: -1\nb: .5\nc: 0x1F\nd: ~\ne: null\nf: true\ng: 1e3\n",
	"a: b\n---\nc: d\n...\ne: f\n--- g: h\n",
	"a: b\n--- \nc: d\n",
	"a: b\n%YAML 1.2\n---\nc: d\n",
	"\u00e9: \u00fc\n\u00f1: \u00e7 \u20ac\n\U0001F600: \U0001F600\n",
	"a: b\tc\n",
	"a: b\n\tc: d\n",
	"a: b\n \tc: d\n",
	"? a\n: b\nc: d\n",
	"a: b\r\nc: d # e\r\nf: g\r\n  h\r\n",
	"a: b\rc: d\r",
	"a: b",
	"a: ",
	"a:",
	"a: b\n",
	"a: \"b\"",
	"a: \xff\nb\xfe: c\n",
	"a: \x01b\nc: d\n",
	"a: b\x7f\nc: d\n",
	"a: \ufeffb\nc: d\n",
	strings.Repeat("k", 1024) + ": v\n" + strings.Repeat("k", 1025) + ": v\n",
	strings.Repeat("k", 1023) + " : v\n" + strings.Repeat("k", 1024) + " : v\n",
	strings.Repeat("\u00e9", 1024) + ": v\n" + strings.Repeat("\u00e9", 1025) + ": w\n",
	"a: " + strings.Repeat("v", 2000) + "\nb: c\n",
	"a: " + strings.Repeat("v ", 600) + "\nb: c\n",
	strings.Repeat("k: v\n", 40),
	strings.Repeat("ab: cd\nef: [g]\n", 30),

	// Flow collections looked ahead for an implicit key.
	"[{a: 1}, {b: 2}, [c, d], {e: [f, {g: h}]}]\n",
	"[{a: 1}: x, [b]: y, {c: d}]\n",
	"[[[[a]]], [[b]]: c, [[d]]]\n",
	"[{\"a\": \"b\\\"]\"}, {'c': 'd'']'}, [\"e\"]: f]\n",
	"[{a: 1,\n b: 2}, {c: 3}]\n",
	"- [{a: b}, {c: d}]\n- {e: [f]}\n",
	"[" + strings.Repeat("{a: b}, ", 200) + "{c: d}]\n",
	"[" + strings.Repeat("[x], ", 300) + "[y]: z]\n",
	"[" + strings.Repeat("[[x], [y]], ", 120) + "[[z]]: w]\n",
	"[" + strings.Repeat("[\u00e9], ", 300) + "[y]: z]\n",
	"[[" + strings.Repeat("[x], ", 200) + "[y]]: z]\n",
	"{a: [{b: c}, {d: e}], f: [[g], {h: i}]}\n",
	"[{a: 1} # c\n, {b: 2}]\n",
	"[{a: [1, 2]}, {b: {c: [3]}}]: v\n",
	"[&a {b: c}, *a, !t [d], &e [f]: g]\n",
	"[? {a: b} : c, {d: e}]\n",
	"[{a: b}x, {c: d}]\n",
	"[{a: b}\n: c]\n",
	"[{a: b} : c, [d]  :e, {f: g}:h]\n",
	"[[a, b]: c, [d, e]]\n[[f]: g]\n",
}

// parseEvents parses in with a parser alone, reading from r if it is not
// nil, and describes its events and the error after them. With single
// set, the parser fills its queue one event at a time, so that no step
// parses two events, and the extents of flow collections are forgotten
// before each event.
func parseEvents(in []byte, r io.Reader, limit int64, allowInvalid, single bool) string {
	var b strings.Builder
	var p parser
	p.resetParser(in, r, limit, allowInvalid)
	for range 1 << 20 {
		if single {
			p.spans.reset()
			p.fill(1)
		} else {
			p.fill(queueSize)
		}
		for _, ev := range p.queue[:p.n] {
			fmt.Fprintf(&b, "%d %d %d %d %v %q %q %q %v %d\n", ev.typ, ev.kind, ev.style, ev.class, ev.explicit, ev.value, ev.tag, ev.anchor, ev.pos, ev.end)
		}
		if p.qerr != nil {
			var se *SyntacticError
			if errors.As(p.qerr, &se) {
				fmt.Fprintf(&b, "error %d %d:%d %v\n", se.ByteOffset, se.Line, se.Column, p.qerr)
			} else {
				fmt.Fprintf(&b, "error %v\n", p.qerr)
			}
			break
		}
		if p.n == 0 || p.queue[p.n-1].typ == evStreamEnd {
			break
		}
	}
	return b.String()
}

// checkBatchEquivalence checks that a parser filling its queue in batches
// produces the events and errors that it produces one event at a time.
func checkBatchEquivalence(t *testing.T, in []byte) {
	t.Helper()
	sizes := []int{1, 2, 3, 5, 4096}
	if testing.Short() || raceEnabled {
		sizes = []int{1, 4096}
	}
	for _, limit := range []int64{0, 7, 24} {
		for _, allowInvalid := range []bool{false, true} {
			want := parseEvents(in, nil, limit, allowInvalid, true)
			if got := parseEvents(in, nil, limit, allowInvalid, false); got != want {
				t.Fatalf("%q (limit %d, invalid %v): batches give\n%s\none at a time\n%s", in, limit, allowInvalid, got, want)
			}
			for _, n := range sizes {
				want := parseEvents(nil, &chunkReader{r: bytes.NewReader(in), n: n}, limit, allowInvalid, true)
				r := &chunkReader{r: bytes.NewReader(in), n: n}
				if got := parseEvents(nil, r, limit, allowInvalid, false); got != want {
					t.Fatalf("%q (limit %d, invalid %v, %d-byte reads): batches give\n%s\none at a time\n%s", in, limit, allowInvalid, n, got, want)
				}
			}
		}
	}
}

// TestParserBatchEquivalence runs checkBatchEquivalence on the fast path, lazy
// anchor and benchmark inputs, with LF and CRLF line breaks.
func TestParserBatchEquivalence(t *testing.T) {
	inputs := append([]string(nil), fastPathInputs...)
	inputs = append(inputs, lazyAnchorInputs...)
	inputs = append(inputs, string(benchConfig(4<<10)))
	for _, in := range inputs {
		checkBatchEquivalence(t, []byte(in))
		checkBatchEquivalence(t, bytes.ReplaceAll([]byte(in), []byte("\n"), []byte("\r\n")))
	}
}

// TestParserBatchEquivalenceSuite runs checkBatchEquivalence over the
// yaml-test-suite.
func TestParserBatchEquivalenceSuite(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	yamltest.RunParallel(t, "batched parsing", nil, func(t *testing.T, c yamltest.Case) {
		checkBatchEquivalence(t, c.In)
		if c.JSON != nil {
			checkBatchEquivalence(t, c.JSON)
		}
	})
}
