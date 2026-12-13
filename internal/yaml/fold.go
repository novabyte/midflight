// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2020 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

package yaml

import (
	"unicode"
	"unicode/utf8"
)

// appendFoldedName appends a folded form of name to out. Two names fold
// equally if they are equal under simple Unicode case folding once
// underscores and dashes are removed, so "FooBar", "foo_bar" and "foo-bar"
// fold to the same name. Case-insensitive matching thus tolerates common
// naming conventions.
func appendFoldedName(out []byte, name string) []byte {
	for i := 0; i < len(name); {
		if c := name[i]; c < utf8.RuneSelf {
			if c != '_' && c != '-' {
				if 'a' <= c && c <= 'z' {
					c -= 'a' - 'A'
				}
				out = append(out, c)
			}
			i++
			continue
		}
		r, n := utf8.DecodeRuneInString(name[i:])
		out = utf8.AppendRune(out, foldRune(r))
		i += n
	}
	return out
}

// foldRune returns the smallest rune in the case folding orbit of r, so
// that foldRune(x) == foldRune(y) if and only if
// strings.EqualFold(string(x), string(y)).
func foldRune(r rune) rune {
	smallest := r
	for r2 := unicode.SimpleFold(r); r2 != r; r2 = unicode.SimpleFold(r2) {
		smallest = min(smallest, r2)
	}
	return smallest
}
