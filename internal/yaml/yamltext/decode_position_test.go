// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/novabyte/midflight/internal/yaml/internal/yamltest"
)

// TestPositionString checks the formatting of a Position.
func TestPositionString(t *testing.T) {
	tests := []struct {
		pos  Position
		want string
	}{
		{Position{}, "offset 0"},
		{Position{ByteOffset: 120}, "offset 120"},
		{Position{ByteOffset: 7, Line: 2, Column: 3}, "2:3"},
		{Position{ByteOffset: 0, Line: 1, Column: 1}, "1:1"},
	}
	for _, tt := range tests {
		if got := tt.pos.String(); got != tt.want {
			t.Errorf("%#v.String() = %q, want %q", tt.pos, got, tt.want)
		}
	}
}

// lineColumn returns the 1-based line and byte column of offset off in
// in, counting CRLF, CR and LF as line breaks.
func lineColumn(in []byte, off int64) (line, col int) {
	line, start := 1, 0
	for i := 0; i < int(off); i++ {
		switch in[i] {
		case '\n':
			line, start = line+1, i+1
		case '\r':
			if i+1 < len(in) && in[i+1] == '\n' {
				continue
			}
			line, start = line+1, i+1
		}
	}
	return line, int(off) - start + 1
}

// checkPosition reports an error if the line and column of p do not
// match its byte offset in in.
func checkPosition(t *testing.T, in []byte, what string, p Position) {
	t.Helper()
	if p.ByteOffset < 0 || p.ByteOffset > int64(len(in)) {
		t.Errorf("%s = %v: offset %d out of range", what, p, p.ByteOffset)
		return
	}
	if line, col := lineColumn(in, p.ByteOffset); p.Line != line || p.Column != col {
		t.Errorf("%s = %v at offset %d, want %d:%d", what, p, p.ByteOffset, line, col)
	}
}

// positionTrace reads all tokens of d and renders, for each token, the
// token, its position and the positions of the stack levels after
// reading it. It checks the properties shared by the position methods:
// PeekPosition reports the position that TokenPosition reports once the
// token is read, StackPosition(i) reports the position of the token that
// began level i (and that of the root value at level 0), and line and
// column match the offset in the input in (unless in is nil).
func positionTrace(t *testing.T, in []byte, d *Decoder) string {
	t.Helper()
	var out []string
	var begins []Position // positions of the open collections
	var root Position
	for i := 0; ; i++ {
		peek := d.PeekPosition()
		depth := d.StackDepth()
		tok, err := d.ReadToken()
		if err != nil {
			if err != io.EOF {
				t.Fatalf("token %d: %v", i, err)
			}
			if peek != (Position{}) {
				t.Errorf("PeekPosition at the end = %v, want the zero Position", peek)
			}
			return strings.Join(out, "\n")
		}
		pos := d.TokenPosition()
		if peek != pos {
			t.Errorf("token %d: PeekPosition = %#v, TokenPosition = %#v", i, peek, pos)
		}
		if in != nil {
			checkPosition(t, in, "TokenPosition", pos)
		}
		if depth == 0 {
			root = pos
		}
		switch tok.Kind() {
		case KindBeginMapping, KindBeginSequence:
			begins = append(begins, pos)
		case KindEndMapping, KindEndSequence:
			begins = begins[:len(begins)-1]
		}
		if d.StackDepth() != len(begins) {
			t.Fatalf("token %d: StackDepth = %d, want %d", i, d.StackDepth(), len(begins))
		}
		if got := d.StackPosition(0); got != root {
			t.Errorf("token %d: StackPosition(0) = %v, want %v", i, got, root)
		}
		line := fmt.Sprintf("%s@%d:%d [", tokenString(tok), pos.Line, pos.Column)
		for level := 1; level <= d.StackDepth(); level++ {
			got := d.StackPosition(level)
			if got != begins[level-1] {
				t.Errorf("token %d: StackPosition(%d) = %v, want %v", i, level, got, begins[level-1])
			}
			if level > 1 {
				line += " "
			}
			line += fmt.Sprintf("%d:%d", got.Line, got.Column)
		}
		out = append(out, line+"]")
	}
}

// TestDecoderPositions checks the token and stack positions after each token
// for a table of inputs (see positionTrace).
func TestDecoderPositions(t *testing.T) {
	tests := []struct {
		name string
		in   string
		opts []Options
		want string
	}{{
		name: "Block",
		in:   "a:\n  b: [1, {c: d}]\n  e:\n    - x\n    - !!str &y z\n",
		want: `{@1:1 [1:1]
":a@1:1 [1:1]
{@2:3 [1:1 2:3]
":b@2:3 [1:1 2:3]
[@2:6 [1:1 2:3 2:6]
0:1@2:7 [1:1 2:3 2:6]
{@2:10 [1:1 2:3 2:6 2:10]
":c@2:11 [1:1 2:3 2:6 2:10]
":d@2:14 [1:1 2:3 2:6 2:10]
}@2:15 [1:1 2:3 2:6]
]@2:16 [1:1 2:3]
":e@3:3 [1:1 2:3]
[@4:5 [1:1 2:3 4:5]
":x@4:7 [1:1 2:3 4:5]
":z<tag:yaml.org,2002:str>&y@5:7 [1:1 2:3 4:5]
]@6:1 [1:1 2:3]
}@6:1 [1:1]
}@6:1 []`,
	}, {
		name: "BlockSequenceOfMappings",
		in:   "- a: 1\n  b: 2\n- c\n- - d\n",
		want: `[@1:1 [1:1]
{@1:3 [1:1 1:3]
":a@1:3 [1:1 1:3]
0:1@1:6 [1:1 1:3]
":b@2:3 [1:1 1:3]
0:2@2:6 [1:1 1:3]
}@3:1 [1:1]
":c@3:3 [1:1]
[@4:3 [1:1 4:3]
":d@4:5 [1:1 4:3]
]@5:1 [1:1]
]@5:1 []`,
	}, {
		name: "Properties",
		in:   "--- !!map &m\na: !t &s [x]\n? &k b\n: &v\n",
		want: `{<tag:yaml.org,2002:map>&m@1:5 [1:5]
":a@2:1 [1:5]
[<!t>&s@2:4 [1:5 2:4]
":x@2:11 [1:5 2:4]
]@2:12 [1:5]
":b&k@3:3 [1:5]
n:&v@4:3 [1:5]
}@5:1 []`,
	}, {
		name: "Flow",
		in:   "{a: [b, {c: d}], [e]: f, g}",
		want: `{@1:1 [1:1]
":a@1:2 [1:1]
[@1:5 [1:1 1:5]
":b@1:6 [1:1 1:5]
{@1:9 [1:1 1:5 1:9]
":c@1:10 [1:1 1:5 1:9]
":d@1:13 [1:1 1:5 1:9]
}@1:14 [1:1 1:5]
]@1:15 [1:1]
[@1:18 [1:1 1:18]
":e@1:19 [1:1 1:18]
]@1:20 [1:1]
":f@1:23 [1:1]
":g@1:26 [1:1]
n:@1:27 [1:1]
}@1:27 []`,
	}, {
		name: "FlowMultiLine",
		in:   "[\n  a,\n  &x {b: c},\n  *x\n]\n",
		opts: []Options{ExpandAliases(false)},
		want: `[@1:1 [1:1]
":a@2:3 [1:1]
{&x@3:3 [1:1 3:3]
":b@3:7 [1:1 3:3]
":c@3:10 [1:1 3:3]
}@3:11 [1:1]
*x@4:3 [1:1]
]@5:1 []`,
	}, {
		// Replayed tokens report the position of the alias, including
		// the start of the collections they open.
		name: "AliasReplay",
		in:   "a: &s [1, {b: c}]\nd: [*s]\n",
		want: `{@1:1 [1:1]
":a@1:1 [1:1]
[&s@1:4 [1:1 1:4]
0:1@1:8 [1:1 1:4]
{@1:11 [1:1 1:4 1:11]
":b@1:12 [1:1 1:4 1:11]
":c@1:15 [1:1 1:4 1:11]
}@1:16 [1:1 1:4]
]@1:17 [1:1]
":d@2:1 [1:1]
[@2:4 [1:1 2:4]
[@2:5 [1:1 2:4 2:5]
0:1@2:5 [1:1 2:4 2:5]
{@2:5 [1:1 2:4 2:5 2:5]
":b@2:5 [1:1 2:4 2:5 2:5]
":c@2:5 [1:1 2:4 2:5 2:5]
}@2:5 [1:1 2:4 2:5]
]@2:5 [1:1 2:4]
]@2:7 [1:1]
}@3:1 []`,
	}, {
		name: "AliasScalar",
		in:   "- &k a\n- *k\n",
		want: `[@1:1 [1:1]
":a&k@1:3 [1:1]
":a@2:3 [1:1]
]@3:1 []`,
	}, {
		name: "Documents",
		in:   "# c\n--- 1\n--- [a]\n...\n%YAML 1.2\n---\nb: c\n...\n",
		want: `0:1@2:5 []
[@3:5 [3:5]
":a@3:6 [3:5]
]@3:7 []
{@7:1 [7:1]
":b@7:1 [7:1]
":c@7:4 [7:1]
}@8:1 []`,
	}, {
		name: "EmptyDocuments",
		in:   "---\n--- # c\n",
		want: `n:@1:4 []
n:@2:4 []`,
	}, {
		name: "BlockScalars",
		in:   "a: |\n  x\nb: >-\n  y\n  z\n",
		want: `{@1:1 [1:1]
":a@1:1 [1:1]
":x
@1:4 [1:1]
":b@3:1 [1:1]
":y z@3:4 [1:1]
}@6:1 []`,
	}, {
		name: "Tabs",
		in:   "a:\t[\tb ]\n",
		want: `{@1:1 [1:1]
":a@1:1 [1:1]
[@1:4 [1:1 1:4]
":b@1:6 [1:1 1:4]
]@1:8 [1:1]
}@2:1 []`,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			variants := []struct {
				name string
				in   string
			}{{"LF", tt.in}, {"CRLF", strings.ReplaceAll(tt.in, "\n", "\r\n")}}
			for _, v := range variants {
				in := []byte(v.in)
				d := new(Decoder)
				d.reset(in, nil, tt.opts...)
				if got := d.TokenPosition(); got != (Position{}) {
					t.Errorf("%s: TokenPosition before reading = %v, want the zero Position", v.name, got)
				}
				if got := d.StackPosition(0); got != (Position{}) {
					t.Errorf("%s: StackPosition(0) before reading = %v, want the zero Position", v.name, got)
				}
				got := positionTrace(t, in, d)
				want := tt.want
				if v.name == "CRLF" {
					// Line breaks in scalar content are normalized.
					want = strings.ReplaceAll(want, "\r\n", "\n")
				}
				if got != want {
					t.Errorf("%s: positions mismatch:\ngot:\n%s\nwant:\n%s", v.name, got, want)
				}
				for _, size := range []int{1, 3, 4096} {
					r := NewDecoder(&chunkReader{strings.NewReader(v.in), size}, tt.opts...)
					if got2 := positionTrace(t, in, r); got2 != got {
						t.Errorf("%s: reader input (%d-byte reads) positions mismatch:\ngot:\n%s\nwant:\n%s", v.name, size, got2, got)
					}
				}
			}
		})
	}
}

// TestDecoderPositionsLarge checks positions on reader input that is
// compacted many times while it is read.
func TestDecoderPositionsLarge(t *testing.T) {
	in := benchConfig(64 << 10)
	in = append(in, "list:\n"...)
	for i := range 2000 {
		in = fmt.Appendf(in, "  - {k: v%d, n: [%d, &a%d x, *a%d]}\r\n", i, i, i, i)
	}
	want := new(Decoder)
	want.reset(in, nil, ExpandAliases(false))
	got := NewDecoder(iotest.OneByteReader(bytes.NewReader(in)), ExpandAliases(false))
	if a, b := positionTrace(t, nil, want), positionTrace(t, nil, got); a != b {
		t.Errorf("reader positions differ from []byte positions")
	}
}

// TestDecoderPositionsZero checks that the zero Decoder reports zero positions.
func TestDecoderPositionsZero(t *testing.T) {
	var d Decoder
	if got := d.TokenPosition(); got != (Position{}) {
		t.Errorf("TokenPosition = %v, want the zero Position", got)
	}
	if got := d.PeekPosition(); got != (Position{}) {
		t.Errorf("PeekPosition = %v, want the zero Position", got)
	}
	if got := d.StackPosition(0); got != (Position{}) {
		t.Errorf("StackPosition(0) = %v, want the zero Position", got)
	}
}

// TestDecoderPositionsAfterValue checks the positions after values read
// with ReadValue and SkipValue, and at the end of the stream.
func TestDecoderPositionsAfterValue(t *testing.T) {
	in := "a: [1, 2]\nb: !t {c: d}\ne: f\n"
	d := NewDecoder(strings.NewReader(in))
	for _, step := range []struct {
		do        func() error
		tok, peek Position
		stack     []Position
	}{
		{func() error { _, err := d.ReadToken(); return err }, // {
			Position{0, 1, 1}, Position{0, 1, 1}, []Position{{0, 1, 1}, {0, 1, 1}}},
		{func() error { _, err := d.ReadToken(); return err }, // a
			Position{0, 1, 1}, Position{3, 1, 4}, []Position{{0, 1, 1}, {0, 1, 1}}},
		{func() error { _, err := d.ReadValue(); return err }, // [1, 2]
			Position{8, 1, 9}, Position{10, 2, 1}, []Position{{0, 1, 1}, {0, 1, 1}}},
		{func() error { _, err := d.ReadToken(); return err }, // b
			Position{10, 2, 1}, Position{13, 2, 4}, []Position{{0, 1, 1}, {0, 1, 1}}},
		{d.SkipValue, // !t {c: d}
			Position{21, 2, 12}, Position{23, 3, 1}, []Position{{0, 1, 1}, {0, 1, 1}}},
		{func() error { _, err := d.ReadToken(); return err }, // e
			Position{23, 3, 1}, Position{26, 3, 4}, []Position{{0, 1, 1}, {0, 1, 1}}},
		{func() error { _, err := d.ReadToken(); return err }, // f
			Position{26, 3, 4}, Position{28, 4, 1}, []Position{{0, 1, 1}, {0, 1, 1}}},
		{func() error { _, err := d.ReadToken(); return err }, // }
			Position{28, 4, 1}, Position{}, []Position{{0, 1, 1}}},
	} {
		if err := step.do(); err != nil {
			t.Fatal(err)
		}
		if got := d.TokenPosition(); got != step.tok {
			t.Errorf("TokenPosition = %#v, want %#v", got, step.tok)
		}
		if got := d.PeekPosition(); got != step.peek {
			t.Errorf("PeekPosition = %#v, want %#v", got, step.peek)
		}
		for i, want := range step.stack {
			if got := d.StackPosition(i); got != want {
				t.Errorf("StackPosition(%d) = %#v, want %#v", i, got, want)
			}
		}
	}
	if _, err := d.ReadToken(); err != io.EOF {
		t.Fatalf("ReadToken at the end = %v, want io.EOF", err)
	}
	if got := d.TokenPosition(); got != (Position{28, 4, 1}) {
		t.Errorf("TokenPosition after io.EOF = %#v, want the last token", got)
	}
}

// TestDecoderPositionsError checks that PeekPosition reports the zero
// Position when the next token cannot be read, and that the error is
// reported by the next read.
func TestDecoderPositionsError(t *testing.T) {
	d := NewDecoder(strings.NewReader("a: [b\n"))
	for range 4 {
		if _, err := d.ReadToken(); err != nil {
			t.Fatal(err)
		}
	}
	last := d.TokenPosition()
	if got := d.PeekPosition(); got != (Position{}) {
		t.Errorf("PeekPosition before a syntax error = %v, want the zero Position", got)
	}
	if got := d.TokenPosition(); got != last {
		t.Errorf("TokenPosition changed by PeekPosition: %v, want %v", got, last)
	}
	_, err := d.ReadToken()
	se, ok := err.(*SyntacticError)
	if !ok {
		t.Fatalf("ReadToken = %v, want a *SyntacticError", err)
	}
	if se.Line != 2 || se.Column != 1 {
		t.Errorf("error at %d:%d, want 2:1", se.Line, se.Column)
	}
}

// TestDecoderPositionsSuite checks positionTrace over the yaml-test-suite, with
// and without alias expansion, from a byte slice and a reader. Cases with a
// byte order mark are skipped, since columns are counted after it.
func TestDecoderPositionsSuite(t *testing.T) {
	yamltest.RunParallel(t, "positions", nil, func(t *testing.T, c yamltest.Case) {
		if bytes.Contains(c.In, []byte("\uFEFF")) {
			t.Skip("byte order mark")
		}
		for _, expand := range []bool{false, true} {
			opts := []Options{ExpandAliases(expand), AllowDuplicateKeys(true)}
			read := func(d *Decoder) (string, error) {
				var b strings.Builder
				var begins []Position
				var root Position
				for {
					peek := d.PeekPosition()
					depth := d.StackDepth()
					tok, err := d.ReadToken()
					if err != nil {
						if err == io.EOF && peek != (Position{}) {
							t.Errorf("PeekPosition at the end = %v, want the zero Position", peek)
						}
						if err == io.EOF {
							err = nil
						}
						return b.String(), err
					}
					pos := d.TokenPosition()
					if peek != pos {
						t.Errorf("PeekPosition = %v, TokenPosition = %v", peek, pos)
					}
					checkPosition(t, c.In, "TokenPosition", pos)
					if depth == 0 {
						root = pos
					}
					switch tok.Kind() {
					case KindBeginMapping, KindBeginSequence:
						begins = append(begins, pos)
					case KindEndMapping, KindEndSequence:
						begins = begins[:len(begins)-1]
					}
					if got := d.StackPosition(0); got != root {
						t.Errorf("StackPosition(0) = %v, want %v", got, root)
					}
					for i := 1; i <= d.StackDepth(); i++ {
						if got := d.StackPosition(i); got != begins[i-1] {
							t.Errorf("StackPosition(%d) = %v, want %v", i, got, begins[i-1])
						}
					}
					fmt.Fprintf(&b, "%s@%v ", tokenString(tok), pos)
				}
			}
			d := new(Decoder)
			d.reset(c.In, nil, opts...)
			want, wantErr := read(d)
			got, gotErr := read(NewDecoder(iotest.OneByteReader(bytes.NewReader(c.In)), opts...))
			if got != want || (gotErr == nil) != (wantErr == nil) {
				t.Errorf("expand=%v: reader input differs from []byte input:\n%s (%v)\n%s (%v)", expand, got, gotErr, want, wantErr)
			}
			if c.Error != (wantErr != nil) && expand {
				t.Errorf("error = %v, want error: %v", wantErr, c.Error)
			}
		}
	})
}
