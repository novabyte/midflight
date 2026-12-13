// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

// limitReaders returns decoders reading in from a byte slice and from
// readers returning various numbers of bytes per call.
func limitReaders(in string, opts ...Options) map[string]*Decoder {
	ds := map[string]*Decoder{}
	d := new(Decoder)
	d.reset([]byte(in), nil, opts...)
	ds["bytes"] = d
	ds["OneByteReader"] = NewDecoder(iotest.OneByteReader(strings.NewReader(in)), opts...)
	ds["HalfReader"] = NewDecoder(iotest.HalfReader(strings.NewReader(in)), opts...)
	for _, n := range []int{2, 3, 5, 7, 4096} {
		ds[fmt.Sprintf("chunk%d", n)] = NewDecoder(&chunkReader{strings.NewReader(in), n}, opts...)
	}
	ds["bufferedReader"] = NewDecoder(struct{ io.Reader }{strings.NewReader(in)}, opts...)
	return ds
}

// TestDecoderByteLimitPerDocument checks that the byte limit applies to
// each document of a stream: the count restarts after each document.
func TestDecoderByteLimitPerDocument(t *testing.T) {
	long := strings.Repeat("x", 40)
	tests := []struct {
		name    string
		in      string
		limit   int64
		want    string // tokens, if no error is expected
		wantErr string // tokens that may be read before the error
		errAt   string // line:column of the error
	}{{
		name:  "ManyDocuments",
		in:    strings.Repeat("--- {a: 1, b: [x, y]}\n", 200),
		limit: 22,
		want:  strings.TrimSuffix(strings.Repeat(`{ ":a 0:1 ":b [ ":x ":y ] } `, 200), " "),
	}, {
		name:  "ManyDocumentsEndMarkers",
		in:    strings.Repeat("a: 1\n...\n# comment\n", 100),
		limit: 19,
		want:  strings.TrimSuffix(strings.Repeat(`{ ":a 0:1 } `, 100), " "),
	}, {
		name:  "ManyBlockDocuments",
		in:    strings.Repeat("---\nkey: value\nlist:\n  - item\n", 100),
		limit: 30,
		want:  strings.TrimSuffix(strings.Repeat(`{ ":key ":value ":list [ ":item ] } `, 100), " "),
	}, {
		name:  "ExactLimit",
		in:    "--- abc\n--- def\n",
		limit: 8,
		want:  `":abc ":def`,
	}, {
		name:    "OneByteOver",
		in:      "--- abc\n--- defg\n--- hij\n",
		limit:   8,
		wantErr: `":abc`,
		errAt:   "2:9",
	}, {
		name:    "FirstDocumentOver",
		in:      "--- [" + long + "]\n--- small\n",
		limit:   20,
		wantErr: `[`,
		errAt:   "1:21",
	}, {
		name:    "LaterDocumentOver",
		in:      "--- a\n--- b\n--- [" + long + "]\n--- c\n",
		limit:   20,
		wantErr: `":a ":b [`,
		errAt:   "3:21",
	}, {
		// The first line of the second document straddles the limit of
		// the first one.
		name:  "MarkerAcrossLimit",
		in:    "a: 1234567890\n--- " + strings.Repeat("y", 20) + "\n--- end\n",
		limit: 30,
		want:  `{ ":a 0:1234567890 } ":` + strings.Repeat("y", 20) + ` ":end`,
	}, {
		// The limit falls within the marker of the next document.
		name:  "LimitInMarker",
		in:    "--- abcdefgh\n--- " + strings.Repeat("z", 10) + "\n",
		limit: 15,
		want:  `":abcdefgh ":` + strings.Repeat("z", 10),
	}, {
		name:  "LimitAfterMarker",
		in:    "--- abcdefgh\n---\n" + strings.Repeat("z", 10) + "\n",
		limit: 17,
		want:  `":abcdefgh ":` + strings.Repeat("z", 10),
	}, {
		name:  "EndMarkerAcrossLimit",
		in:    "abcdefgh\n... # comment\nbare\n",
		limit: 16,
		want:  `":abcdefgh ":bare`,
	}, {
		// A line that only looks like a document marker does not restart
		// the count.
		name:    "NotAMarker",
		in:      "abc: 1\n---x: 2\n",
		limit:   10,
		wantErr: `{ ":abc 0:1`,
		errAt:   "2:4",
	}, {
		name:    "MarkerInDocument",
		in:      "- a\n- b\n- c\n- d\n- e\n",
		limit:   10,
		wantErr: `[ ":a ":b`,
		errAt:   "3:3",
	}, {
		name:    "EndMarkerLineOver",
		in:      "abcdefgh\n... # a comment after the end\nbare\n",
		limit:   16,
		wantErr: `":abcdefgh`,
		errAt:   "2:17",
	}, {
		// Comments and directives between documents are counted from
		// the end of the previous document to the next "---" marker,
		// where the count restarts.
		name:  "CommentsBeforeDocument",
		in:    "a\n...\n# 0123456789\n%YAML 1.2\n--- b\n",
		limit: 24,
		want:  `":a ":b`,
	}, {
		name:    "CommentsBeforeDocumentOver",
		in:      "a\n...\n# " + long + "\n--- b\n",
		limit:   26,
		wantErr: `":a`,
		errAt:   "3:26",
	}, {
		// Without a "---" marker, a document is counted from the end of
		// the previous one.
		name:    "BareDocumentOver",
		in:      "a\n...\n# 0123456789\nbcdefghijklmn\n",
		limit:   24,
		wantErr: `":a`,
		errAt:   "4:11",
	}, {
		name:  "BareDocument",
		in:    "a\n...\n# 0123456789\nbcdefghijklmn\n",
		limit: 28,
		want:  `":a ":bcdefghijklmn`,
	}, {
		name:  "TrailingComments",
		in:    "a\n# 012345\n--- b\n",
		limit: 11,
		want:  `":a ":b`,
	}, {
		name:  "CRLF",
		in:    strings.Repeat("--- {a: 1}\r\n", 50),
		limit: 12,
		want:  strings.TrimSuffix(strings.Repeat(`{ ":a 0:1 } `, 50), " "),
	}, {
		name:  "ByteOrderMarks",
		in:    strings.Repeat("\uFEFF--- abcdef\n", 20),
		limit: 15,
		want:  strings.TrimSuffix(strings.Repeat(`":abcdef `, 20), " "),
	}, {
		name:  "NoLimit",
		in:    "[" + strings.Repeat(long+", ", 1000) + "]",
		limit: 0,
		want:  "[ " + strings.Repeat(`":`+long+" ", 1000) + "]",
	}, {
		name:  "NegativeLimit",
		in:    "[" + strings.Repeat(long+", ", 1000) + "]",
		limit: -1,
		want:  "[ " + strings.Repeat(`":`+long+" ", 1000) + "]",
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for mode, d := range limitReaders(tt.in, WithByteLimit(tt.limit)) {
				got, err := readAllTokens(d)
				if tt.errAt == "" {
					if err != nil {
						t.Fatalf("%s: unexpected error: %v (tokens: %s)", mode, err, got)
					}
					if got != tt.want {
						t.Errorf("%s: tokens mismatch:\ngot:  %q\nwant: %q", mode, got, tt.want)
					}
					continue
				}
				var se *SyntacticError
				if !errors.As(err, &se) || !strings.Contains(err.Error(), "byte limit") {
					t.Fatalf("%s: error = %v (tokens: %s), want a byte limit error", mode, err, got)
				}
				if at := fmt.Sprintf("%d:%d", se.Line, se.Column); at != tt.errAt {
					t.Errorf("%s: error at %s, want %s: %v", mode, at, tt.errAt, err)
				}
				// The error is reported as soon as the parser sees a line
				// crossing the limit, which may be before some tokens
				// preceding the line are returned.
				if !strings.HasPrefix(tt.wantErr, got) {
					t.Errorf("%s: tokens before the error:\ngot:  %q\nwant a prefix of %q", mode, got, tt.wantErr)
				}
			}
		})
	}
}

// TestDecoderByteLimitMemory checks that reader input is held back at the byte
// limit of the current document. A long stream of small documents then needs a
// small buffer, and an oversized document fails before it is read in full.
func TestDecoderByteLimitMemory(t *testing.T) {
	doc := "--- {name: example, values: [1, 2, 3]}\n"
	const n = 20000
	r := &countingReader{r: strings.NewReader(strings.Repeat(doc, n))}
	d := NewDecoder(r, WithByteLimit(int64(len(doc))))
	for i := 0; ; i++ {
		if err := d.SkipValue(); err != nil {
			if err != io.EOF || i != n {
				t.Fatalf("document %d: %v", i, err)
			}
			break
		}
	}
	if c := cap(d.s.p.buf); c > 64<<10 {
		t.Errorf("buffer capacity = %d after reading %d bytes", c, r.n)
	}

	huge := &countingReader{r: io.MultiReader(strings.NewReader("--- a\n--- ["), infiniteReader{})}
	d = NewDecoder(huge, WithByteLimit(1000))
	if _, err := readAllTokens(d); err == nil || !strings.Contains(err.Error(), "byte limit") {
		t.Fatalf("error = %v, want a byte limit error", err)
	}
	if huge.n > 64<<10 {
		t.Errorf("read %d bytes of an oversized document", huge.n)
	}
}

type countingReader struct {
	r io.Reader
	n int
}

func (r *countingReader) Read(b []byte) (int, error) {
	n, err := r.r.Read(b)
	r.n += n
	return n, err
}

type infiniteReader struct{}

func (infiniteReader) Read(b []byte) (int, error) {
	for i := range b {
		b[i] = 'x'
	}
	return len(b), nil
}

// TestDecoderByteLimitReadError checks that a read error that comes with
// data beyond the limit is held back with the data: it is reported once the
// parser reaches the data, as it is without a limit once the data is read.
func TestDecoderByteLimitReadError(t *testing.T) {
	errRead := errors.New("read failed")
	in := "--- abc\n--- def\n--- ghi"
	d := NewDecoder(&errAfterReader{in: in, err: errRead}, WithByteLimit(8))
	got, err := readAllTokens(d)
	if got != `":abc` || err != errRead {
		t.Errorf("tokens %s, error %v, want 1 document and %v", got, err, errRead)
	}
	d = NewDecoder(&errAfterReader{in: in, err: errRead})
	got, err = readAllTokens(d)
	if got != "" || err != errRead {
		t.Errorf("without a limit: tokens %s, error %v, want no tokens and %v", got, err, errRead)
	}
}

// errAfterReader returns all of in in one call together with err.
type errAfterReader struct {
	in   string
	err  error
	done bool
}

func (r *errAfterReader) Read(b []byte) (int, error) {
	if r.done {
		return 0, r.err
	}
	r.done = true
	return copy(b, r.in), r.err
}

// TestDecoderByteLimitTranscoded checks the byte limit with UTF-16 input, which
// is transcoded to UTF-8 in full. The limit counts UTF-8 bytes per document,
// and for reader input it also bounds the whole input read.
func TestDecoderByteLimitTranscoded(t *testing.T) {
	in := utf16Bytes("--- abc\n--- def\n--- ghi\n", false)
	d := new(Decoder)
	d.reset([]byte(in), nil, WithByteLimit(8))
	if got, err := readAllTokens(d); err != nil || got != `":abc ":def ":ghi` {
		t.Errorf("bytes: %s, %v", got, err)
	}
	d = NewDecoder(strings.NewReader(in), WithByteLimit(int64(len(in))))
	if got, err := readAllTokens(d); err != nil || got != `":abc ":def ":ghi` {
		t.Errorf("reader under the limit: %s, %v", got, err)
	}
	d = NewDecoder(strings.NewReader(in), WithByteLimit(20))
	if got, err := readAllTokens(d); err == nil || !strings.Contains(err.Error(), "byte limit") {
		t.Errorf("reader over the limit: %s, %v, want a byte limit error", got, err)
	}
}

// TestDecoderDepthLimit checks WithDepthLimit for block and flow input: zero or
// less means no limit, and the default limit stops deeper input.
func TestDecoderDepthLimit(t *testing.T) {
	const depth = 12000 // more than the default limit
	flow := strings.Repeat("[", depth) + strings.Repeat("]", depth)
	var block strings.Builder
	const blockDepth = 300 // block input grows quadratically with depth
	for i := range blockDepth {
		block.WriteString(strings.Repeat(" ", i))
		block.WriteString("k:\n")
	}
	for _, limit := range []int{0, -1, blockDepth + 1} {
		d := NewDecoder(strings.NewReader(block.String()), WithDepthLimit(limit))
		if _, err := readAllTokens(d); err != nil {
			t.Errorf("block, WithDepthLimit(%d): %v", limit, err)
		}
	}
	d := NewDecoder(strings.NewReader(block.String()), WithDepthLimit(blockDepth-1))
	if _, err := readAllTokens(d); err == nil || !strings.Contains(err.Error(), "exceeded max depth") {
		t.Errorf("block, WithDepthLimit(%d): error = %v, want exceeded max depth", blockDepth-1, err)
	}
	for _, limit := range []int{0, -1} {
		d := NewDecoder(strings.NewReader(flow), WithDepthLimit(limit))
		deepest := 0
		for {
			_, err := d.ReadToken()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("WithDepthLimit(%d): %v", limit, err)
			}
			deepest = max(deepest, d.StackDepth())
		}
		if deepest < depth {
			t.Errorf("WithDepthLimit(%d): maximum depth %d, want %d", limit, deepest, depth)
		}
	}
	d = NewDecoder(strings.NewReader(flow))
	if _, err := readAllTokens(d); err == nil || !strings.Contains(err.Error(), "exceeded max depth") {
		t.Errorf("default limit: error = %v, want exceeded max depth", err)
	}
	d = NewDecoder(strings.NewReader(flow), WithDepthLimit(depth+1))
	if _, err := readAllTokens(d); err != nil {
		t.Errorf("WithDepthLimit(%d): %v", depth+1, err)
	}
}
