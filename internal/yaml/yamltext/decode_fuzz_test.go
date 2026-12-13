// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"bytes"
	"testing"
	"testing/iotest"
	"time"

	"github.com/novabyte/midflight/internal/yaml/internal/yamltest"
)

// FuzzDecoder checks that decoding never panics, takes time proportional to the
// input, and gives the same tokens, positions, errors and alias costs from a
// byte slice as from a one-byte reader.
func FuzzDecoder(f *testing.F) {
	for _, c := range yamltest.Cases(f) {
		f.Add(c.In, false)
		f.Add(c.In, true)
	}
	for _, in := range []string{
		"\uFEFFa\n\uFEFF--- b\n\uFEFF...\n",
		"a: \"\uFEFF\"\n- b\uFEFF",
		"{!!float 1: a, 1: b, 0x10000000000000000: c, 18446744073709551616: d}",
		"[!!map a, !!str [b], !<!> c, !<x:y> d]",
		"\"\\ud800 \\ud83d\\ude00 \\UFFFFFFFF\"",
		"a: |\n  x\n\t# c\n--- |\n\t\nb: 1\n",
		"a: &a xxxxxxxxxxxxxxxx\nb: &b [*a, *a, *a]\nc: [*b, *b]\n",
	} {
		f.Add([]byte(in), true)
	}
	for _, in := range lazyAnchorInputs[:len(lazyAnchorInputs)-2] {
		f.Add([]byte(in), true)
	}
	f.Fuzz(func(t *testing.T, in []byte, expand bool) {
		// The alias limit depends on the input, so that it stops some
		// expansions while most inputs never reach it.
		opts := []Options{ExpandAliases(expand), WithDepthLimit(100), WithAliasLimit(8 * int64(len(in)))}
		read := func(d *Decoder) (out []string, err error) {
			for range 100000 {
				tok, err := d.ReadToken()
				if err != nil {
					return out, err
				}
				off, line, col := d.lastTokenPosition()
				out = append(out, tokenString(tok), string(d.StackPointer()))
				if off < 0 || line < 1 || col < 1 || d.InputOffset() < off {
					t.Fatalf("invalid position %d:%d:%d (input offset %d) for %s", off, line, col, d.InputOffset(), tokenString(tok))
				}
			}
			return out, nil
		}
		d1 := new(Decoder)
		d1.reset(in, nil, opts...)
		got1, err1 := read(d1)

		// Detect super-linear decoding time with a generous bound. A slow
		// run is measured again, since a busy machine may stall any run.
		slow := func() bool {
			start := time.Now()
			d1.reset(in, nil, opts...)
			read(d1)
			elapsed := time.Since(start)
			return elapsed > 200*time.Millisecond && elapsed > time.Duration(len(in))*50*time.Microsecond
		}
		//lint:ignore SA4000 slow measures a new run at each call
		if slow() && slow() && slow() {
			t.Fatalf("decoding %d bytes is too slow", len(in))
		}
		d2 := NewDecoder(iotest.OneByteReader(bytes.NewReader(in)), opts...)
		got2, err2 := read(d2)
		if len(got1) != len(got2) {
			t.Fatalf("token count mismatch: %d vs %d\nbytes:  %q (%v)\nreader: %q (%v)", len(got1), len(got2), got1, err1, got2, err2)
		}
		for i := range got1 {
			if got1[i] != got2[i] {
				t.Fatalf("token %d mismatch: %q vs %q", i, got1[i], got2[i])
			}
		}
		if (err1 == nil) != (err2 == nil) || err1 != nil && err1.Error() != err2.Error() {
			t.Fatalf("error mismatch: %v vs %v", err1, err2)
		}
		// Anchored collections are recorded lazily from a byte slice and as
		// they are read from a reader, at the same cost to the alias budget.
		if d1.s.replayed != d2.s.replayed || d1.s.expanded != d2.s.expanded {
			t.Fatalf("alias budget mismatch: %d, %d bytes vs %d, %d bytes", d1.s.replayed, d1.s.expanded, d2.s.replayed, d2.s.expanded)
		}
	})
}
