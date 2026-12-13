// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/novabyte/midflight/internal/yaml/internal/yamlopts"
)

// paddedLaughs returns a document of about pad bytes of comments followed
// by a nested "billion laughs" of 10 levels of 10 entries under one key.
// The comments raise the budget relative to the input, which then allows
// an expansion far larger than the input.
func paddedLaughs(pad int) string {
	var b strings.Builder
	line := "# " + strings.Repeat("padding ", 15) + "\n"
	for b.Len() < pad {
		b.WriteString(line)
	}
	b.WriteString("config:\n")
	b.WriteString("  a: &a [lol, lol, lol, lol, lol, lol, lol, lol, lol, lol]\n")
	for c := 'b'; c <= 'j'; c++ {
		ref := strings.TrimSuffix(strings.Repeat(fmt.Sprintf("*%c, ", c-1), 10), ", ")
		fmt.Fprintf(&b, "  %c: &%c [%s]\n", c, c, ref)
	}
	return b.String()
}

// TestDecoderAliasLimitPadded checks that WithAliasLimit stops an expansion
// that padding lets the budget relative to the input allow. It stops it quickly
// and with memory bounded by the limit, however the value is read.
func TestDecoderAliasLimitPadded(t *testing.T) {
	in := paddedLaughs(1 << 20)
	reads := []struct {
		name string
		read func(d *Decoder) error
	}{
		{"ReadToken", func(d *Decoder) error {
			for {
				if _, err := d.ReadToken(); err != nil {
					return err
				}
			}
		}},
		{"SkipValue", func(d *Decoder) error {
			return d.SkipValue()
		}},
		{"SkipValueNested", func(d *Decoder) error {
			if _, err := d.ReadToken(); err != nil {
				return err
			}
			if _, err := d.ReadToken(); err != nil {
				return err
			}
			return d.SkipValue()
		}},
		{"ReadValue", func(d *Decoder) error {
			_, err := d.ReadValue()
			return err
		}},
	}
	for _, r := range reads {
		for _, mode := range []string{"bytes", "reader"} {
			t.Run(r.name+"/"+mode, func(t *testing.T) {
				d := new(Decoder)
				runtime.GC()
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				start := time.Now()
				if mode == "bytes" {
					d.reset([]byte(in), nil, WithAliasLimit(4<<20))
				} else {
					d.Reset(strings.NewReader(in), WithAliasLimit(4<<20))
				}
				err := r.read(d)
				elapsed := time.Since(start)
				runtime.ReadMemStats(&after)
				if !errors.Is(err, ErrAliasLimit) {
					t.Fatalf("error = %v, want %v", err, ErrAliasLimit)
				}
				if raceEnabled {
					return // allocations and timings are not meaningful
				}
				alloc := after.TotalAlloc - before.TotalAlloc
				t.Logf("allocated %d KiB in %v", alloc>>10, elapsed)
				if alloc > 64<<20 {
					t.Errorf("allocated %d MiB, want at most 64 MiB", alloc>>20)
				}
				if elapsed > 5*time.Second {
					t.Errorf("took %v, want a quick failure", elapsed)
				}
			})
		}
	}
}

// TestDecoderAliasLimitCount checks how WithAliasLimit counts (content plus one
// byte, twice inside an open anchored collection), and that exactly the limit
// succeeds while one byte more fails at the alias. Lazy (byte slice) and eager
// (reader) recording count alike.
func TestDecoderAliasLimitCount(t *testing.T) {
	tests := []struct {
		in    string
		bytes int64  // bytes of the expansion
		err   string // error with the limit one byte lower
	}{{
		// *a: [ + "xx" + "yyy" + ] = 1 + 3 + 4 + 1.
		in:    "a: &a [xx, yyy]\nb: *a\n",
		bytes: 9,
		err:   `yaml: line 2, column 4: alias expansion exceeds the limit (at "/b/2")`,
	}, {
		// 9 for b, twice 9 for the *a recorded within &c.
		in:    "a: &a [xx, yyy]\nb: *a\nc: &c [*a]\n",
		bytes: 27,
		err:   `yaml: line 3, column 8: alias expansion exceeds the limit (at "/c/0/2")`,
	}, {
		// A scalar: 5 + 1, then twice 6 within &s, then 1 + 12 + 1 for *s.
		in:    "a: &a hello\nb: *a\nc: &s [*a, *a]\nd: *s\n",
		bytes: 6 + 12 + 12 + 14,
		err:   `yaml: line 4, column 4: alias expansion exceeds the limit (at "/d/2")`,
	}, {
		// Nested anchors and an alias within a node recorded lazily.
		in:    "- &o [&i [ab], *i, c]\n- *o\n- *i\n",
		bytes: 2*(1+3+1) + (1 + (1 + 3 + 1) + (1 + 3 + 1) + 2 + 1) + (1 + 3 + 1),
		err:   `yaml: line 3, column 3: alias expansion exceeds the limit (at "/2/1")`,
	}, {
		in:    billionLaughs,
		bytes: -1, // the relative budget fails first
	}}
	for _, tt := range tests {
		for _, mode := range []string{"bytes", "reader"} {
			read := func(limit int64) (string, error) {
				d := new(Decoder)
				if mode == "bytes" {
					d.reset([]byte(tt.in), nil, WithAliasLimit(limit))
				} else {
					d.Reset(&chunkReader{r: strings.NewReader(tt.in), n: 3}, WithAliasLimit(limit))
				}
				return readAllTokens(d)
			}
			if tt.bytes < 0 {
				if _, err := read(1 << 40); !errors.Is(err, ErrAliasLimit) {
					t.Errorf("%s %q: error = %v, want %v", mode, tt.in, err, ErrAliasLimit)
				}
				continue
			}
			want, err := read(0)
			if err != nil {
				t.Fatalf("%s %q without a limit: %v", mode, tt.in, err)
			}
			if got, err := read(tt.bytes); err != nil || got != want {
				t.Errorf("%s %q with a limit of %d:\n%s, %v\nwant %s", mode, tt.in, tt.bytes, got, err, want)
			}
			if _, err := read(tt.bytes - 1); !errors.Is(err, ErrAliasLimit) || err.Error() != tt.err {
				t.Errorf("%s %q with a limit of %d: error = %v, want %s", mode, tt.in, tt.bytes-1, err, tt.err)
			}
		}
	}
}

// TestDecoderAliasLimitPerDocument checks that the alias limit applies to
// each document of a stream.
func TestDecoderAliasLimitPerDocument(t *testing.T) {
	doc := "a: &a [x, y]\nb: [*a, *a]\n" // 2 * (1 + 2 + 2 + 1) bytes
	in := doc + "---\n" + doc + "...\n" + doc
	for name, d := range limitReaders(in, WithAliasLimit(12)) {
		if _, err := readAllTokens(d); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, d := range limitReaders(in, WithAliasLimit(11)) {
		got, err := readAllTokens(d)
		if want := `{ ":a [&a ":x ":y ] ":b [ [ ":x ":y ] [ ":x ":y`; !errors.Is(err, ErrAliasLimit) || got != want {
			t.Errorf("%s: %s, %v\nwant %s and an error matching %v in the first document", name, got, err, want, ErrAliasLimit)
		}
	}
}

// TestDecoderAliasLimitOption checks the zero and negative values of
// WithAliasLimit and that it does not affect decoding without aliases.
func TestDecoderAliasLimitOption(t *testing.T) {
	in := "a: &a [x, y]\nb: [*a, *a]\n"
	for _, n := range []int64{0, -1} {
		if _, err := readAllTokens(NewDecoder(strings.NewReader(in), WithAliasLimit(n))); err != nil {
			t.Errorf("WithAliasLimit(%d): %v", n, err)
		}
	}
	var o yamlopts.Struct
	o.Join(WithAliasLimit(5), WithAliasLimit(-3))
	if v, ok := yamlopts.GetOption(&o, WithAliasLimit); v != 0 || !ok {
		t.Errorf("GetOption(WithAliasLimit(-3)) = %d, %v; want 0, true", v, ok)
	}
	if v, ok := yamlopts.GetOption(WithDepthLimit(3), WithAliasLimit); v != 0 || ok {
		t.Errorf("GetOption without WithAliasLimit = %d, %v; want 0, false", v, ok)
	}
	if _, err := readAllTokens(NewDecoder(strings.NewReader(in), WithAliasLimit(1), ExpandAliases(false))); err != nil {
		t.Errorf("without expansion: %v", err)
	}
	if _, err := readAllTokens(NewDecoder(strings.NewReader("a: [x, y]\n"), WithAliasLimit(1))); err != nil && err != io.EOF {
		t.Errorf("without aliases: %v", err)
	}
}
