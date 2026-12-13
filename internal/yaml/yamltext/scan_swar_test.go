// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"bytes"
	"math/rand/v2"
	"testing"
	"unicode/utf8"
)

// The SWAR scans are compared with byte-at-a-time versions on inputs that
// place every byte value at every position of the first words, and on
// random inputs, for every start index and every length of the slice, so
// that matches in the last bytes that do not fill a word are covered too.

func refPlainRun(b []byte, i int, flow bool) int {
	stop := uint8(chWhite | chBreak | chColon)
	if flow {
		stop |= chFlow
	}
	for i < len(b) && scanClass[b[i]]&stop == 0 {
		i++
	}
	return i
}

func refQuotedRun(b []byte, i int, q, esc byte) int {
	for i < len(b) && b[i] != q && b[i] != esc && !lineBreak(b[i]) {
		i++
	}
	return i
}

func refSkipSpaces(b []byte, i int) int {
	for i < len(b) && b[i] == ' ' {
		i++
	}
	return i
}

func refLineEnd(b []byte, i int) int {
	for i < len(b) && !lineBreak(b[i]) {
		i++
	}
	return i
}

func refScanPrintable(b []byte, i int) int {
	for i < len(b) {
		r, n := utf8.DecodeRune(b[i:])
		switch {
		case r == utf8.RuneError && n == 1, r == 0xFEFF, r == 0xFFFE, r == 0xFFFF:
			return i
		case r < 0x20 && r != '\t' && r != '\n' && r != '\r', r >= 0x7F && r <= 0x9F && r != 0x85:
			return i
		}
		i += n
	}
	return i
}

// checkScans compares the scans with their reference versions on every
// suffix of every prefix of b.
func checkScans(t *testing.T, b []byte) {
	t.Helper()
	for n := 0; n <= len(b); n++ {
		w := b[:n:n] // a window: nothing beyond it may be read
		for i := 0; i <= n; i++ {
			for _, flow := range []bool{false, true} {
				if got, want := plainRun(w, i, flow), refPlainRun(w, i, flow); got != want {
					t.Fatalf("plainRun(%q, %d, %v) = %d, want %d", w, i, flow, got, want)
				}
			}
			for _, q := range [][2]byte{{'"', '\\'}, {'\'', '\''}} {
				if got, want := quotedRun(w, i, q[0], q[1]), refQuotedRun(w, i, q[0], q[1]); got != want {
					t.Fatalf("quotedRun(%q, %d, %q, %q) = %d, want %d", w, i, q[0], q[1], got, want)
				}
			}
			if got, want := skipSpaces(w, i), refSkipSpaces(w, i); got != want {
				t.Fatalf("skipSpaces(%q, %d) = %d, want %d", w, i, got, want)
			}
			if got, want := lineEnd(w, i), refLineEnd(w, i); got != want {
				t.Fatalf("lineEnd(%q, %d) = %d, want %d", w, i, got, want)
			}
			if got, want := scanPrintable(w, i), refScanPrintable(w, i); got != want {
				t.Fatalf("scanPrintable(%q, %d) = %d, want %d", w, i, got, want)
			}
		}
	}
}

// TestSWARScans checks the SWAR scanners against byte-at-a-time reference
// implementations on systematic and random inputs.
func TestSWARScans(t *testing.T) {
	// Every byte value at every position of two words, in runs of a byte
	// that matches nothing, of spaces, and of bytes just above and below
	// those that match.
	fills := []byte{'a', ' ', 0x22, 0x3B, 0x80, 0x01}
	rounds := 3000
	if testing.Short() || raceEnabled {
		fills, rounds = fills[:1], 300
	}
	for _, fill := range fills {
		for c := range 256 {
			for k := range 17 {
				b := bytes.Repeat([]byte{fill}, 18)
				b[k] = byte(c)
				checkScans(t, b)
			}
		}
	}
	// Random inputs mixing the bytes that matter with others.
	const alphabet = " \t\n\r:#,[]{}\"'\\\x00\x01\x1f\x7f\x80\xc2\x85\xef\xbb\xbf\xff!-.09AZaz~"
	rng := rand.New(rand.NewPCG(1, 2))
	for range rounds {
		b := make([]byte, rng.IntN(40))
		for i := range b {
			if rng.IntN(3) == 0 {
				b[i] = alphabet[rng.IntN(len(alphabet))]
			} else {
				b[i] = byte('a' + rng.IntN(26))
			}
		}
		checkScans(t, b)
	}
}
