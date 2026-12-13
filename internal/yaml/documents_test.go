// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yaml

import (
	"errors"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// docResult is a pair yielded by Documents.
type docResult[T any] struct {
	val T
	err error
}

// collectDocuments returns every pair yielded by Documents over in, read
// from a []byte or, if streaming, one byte at a time from an io.Reader.
func collectDocuments[T any](in string, streaming bool, opts ...Options) []docResult[T] {
	var dec *yamltext.Decoder
	if streaming {
		dec = yamltext.NewDecoder(iotest.OneByteReader(strings.NewReader(in)))
	} else {
		dec = yamltext.NewDecoder(strings.NewReader(in))
	}
	var out []docResult[T]
	for v, err := range Documents[T](dec, opts...) {
		out = append(out, docResult[T]{v, err})
	}
	return out
}

// TestDocuments checks that Documents yields one value per document, from
// bytes and from a reader, skips documents without content, and stops after
// the first error.
func TestDocuments(t *testing.T) {
	type doc struct{ A int }
	tests := []struct {
		name    string
		in      string
		opts    []Options
		want    []doc
		wantErr error // the error of the last result, if any
		anyErr  bool  // the last result must be an error
	}{
		{name: "Empty", in: "", want: nil},
		{name: "OnlyComments", in: "# nothing\n", want: nil},
		{name: "Single", in: "A: 1\n", want: []doc{{1}}},
		{name: "Several", in: "A: 1\n---\nA: 2\n...\n--- {A: 3}\n", want: []doc{{1}, {2}, {3}}},
		{name: "EmptyDocuments", in: "---\n---\n# only a comment\n---\nA: 1\n---\n...\n--- # c\n", want: []doc{{1}}},
		{name: "OnlyEmptyDocuments", in: "---\n...\n---\n", want: nil},
		{name: "NullDocuments", in: "A: 1\n--- null\n--- ~\n--- !!null\n", want: []doc{{1}, {}, {}, {}}},
		{name: "FreshValues", in: "A: 1\n--- {}\n", want: []doc{{1}, {}}},
		{name: "Options", in: "a: 1\n", opts: []Options{KeyNaming(SnakeCase)}, want: []doc{{1}}},
		{name: "SemanticError", in: "A: 1\n---\nA: x\n---\nA: 3\n", want: []doc{{1}, {}}, anyErr: true},
		{name: "UnknownKey", in: "A: 1\n---\nB: 2\n---\nA: 3\n", opts: []Options{RejectUnknownKeys(true)}, want: []doc{{1}, {}}, wantErr: ErrUnknownKey},
		{name: "SyntaxError", in: "A: 1\n---\n[A\n---\nA: 3\n", want: []doc{{1}, {}}, anyErr: true},
		{name: "ErrorAfterEmpty", in: "---\n--- [\n", want: []doc{{}}, anyErr: true},
	}
	for _, tt := range tests {
		for _, streaming := range []bool{false, true} {
			name := tt.name
			if streaming {
				name += "/Reader"
			}
			t.Run(name, func(t *testing.T) {
				got := collectDocuments[doc](tt.in, streaming, tt.opts...)
				if len(got) != len(tt.want) {
					t.Fatalf("got %d results %+v, want %d", len(got), got, len(tt.want))
				}
				for i, r := range got {
					if r.val != tt.want[i] {
						t.Errorf("result %d = %+v, want %+v", i, r.val, tt.want[i])
					}
					last := i == len(got)-1
					switch {
					case last && (tt.anyErr || tt.wantErr != nil):
						if r.err == nil || (tt.wantErr != nil && !errors.Is(r.err, tt.wantErr)) {
							t.Errorf("result %d error = %v, want %v", i, r.err, tt.wantErr)
						}
					case r.err != nil:
						t.Errorf("result %d error = %v", i, r.err)
					}
				}
			})
		}
	}
}

// TestDocumentsTypes checks how pointer, map, any and string documents
// unmarshal, and that unmarshal functions see explicit null documents but
// not empty ones.
func TestDocumentsTypes(t *testing.T) {
	ints := collectDocuments[*int]("1\n--- null\n---\n--- 2\n", false)
	if len(ints) != 3 || *ints[0].val != 1 || ints[1].val != nil || *ints[2].val != 2 {
		t.Errorf("pointers = %+v", ints)
	}
	maps := collectDocuments[map[string]any]("a: 1\n--- null\n--- {b: }\n", true)
	if len(maps) != 3 || !equalValues(maps[0].val, map[string]any{"a": int64(1)}) || maps[1].val != nil ||
		!equalValues(maps[2].val, map[string]any{"b": nil}) {
		t.Errorf("maps = %+v", maps)
	}
	anys := collectDocuments[any]("x\n---\n--- [1]\n", false)
	if len(anys) != 2 || anys[0].val != "x" || !equalValues(anys[1].val, []any{int64(1)}) {
		t.Errorf("anys = %+v", anys)
	}
	var calls int
	u := UnmarshalFromFunc(func(dec *yamltext.Decoder, p *string) error {
		calls++
		tok, err := dec.ReadToken()
		*p = "<" + tok.String() + ">"
		return err
	})
	// Functions see explicit null documents, but not empty ones.
	strs := collectDocuments[string]("a\n---\n--- b\n--- null\n", false, WithUnmarshalers(u))
	if len(strs) != 3 || strs[0].val != "<a>" || strs[1].val != "<b>" || strs[2].val != "<null>" || calls != 3 {
		t.Errorf("strings = %+v, %d calls", strs, calls)
	}
}

// TestDocumentsBreak checks that after an early break the Decoder is
// positioned after the last document yielded.
func TestDocumentsBreak(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		r := strings.NewReader("A: 1\n---\n---\nA: 2\n---\nA: 3\n")
		var dec *yamltext.Decoder
		if streaming {
			dec = yamltext.NewDecoder(iotest.OneByteReader(r))
		} else {
			dec = yamltext.NewDecoder(r)
		}
		var got []int
		for v, err := range Documents[struct{ A int }](dec) {
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, v.A)
			break
		}
		// The decoder resumes after the last document yielded.
		for v, err := range Documents[struct{ A int }](dec) {
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, v.A)
			if v.A == 2 {
				break
			}
		}
		var last struct{ A int }
		if err := UnmarshalDecode(dec, &last); err != nil || last.A != 3 {
			t.Errorf("streaming=%v: next document = %+v, %v", streaming, last, err)
		}
		if len(got) != 2 || got[0] != 1 || got[1] != 2 {
			t.Errorf("streaming=%v: got %v, want [1 2]", streaming, got)
		}
		for v, err := range Documents[struct{ A int }](dec) {
			t.Errorf("streaming=%v: unexpected result %+v, %v at the end of the stream", streaming, v, err)
		}
	}
}
