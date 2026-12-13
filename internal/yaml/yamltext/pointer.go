// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2020 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

package yamltext

import (
	"iter"
	"strings"
	"unicode/utf8"
)

// Pointer is a location within a YAML stream using the JSON Pointer
// notation (RFC 6901), where each reference token is either a mapping key
// or a sequence index, as in "/servers/0/name".
//
// A mapping key that is not a string is represented by its scalar text, as
// in "/ports/8080". A key that is a collection cannot be represented and
// appears as the empty reference token.
type Pointer string

// IsValid reports whether p is a valid JSON Pointer according to RFC 6901.
// Note that the empty pointer is valid and refers to the whole document.
func (p Pointer) IsValid() bool {
	for i, r := range p {
		switch {
		case r == '~' && (i+1 == len(p) || (p[i+1] != '0' && p[i+1] != '1')):
			return false
		case r == '\uFFFD' && !strings.HasPrefix(string(p[i:]), "\uFFFD"):
			return false
		}
	}
	return len(p) == 0 || p[0] == '/'
}

// Contains reports whether the YAML value that p points to is equal to or
// contains the YAML value that pc points to.
func (p Pointer) Contains(pc Pointer) bool {
	suffix, ok := strings.CutPrefix(string(pc), string(p))
	return ok && (suffix == "" || suffix[0] == '/')
}

// Parent strips off the last reference token. The parent of the empty
// pointer is the empty pointer.
func (p Pointer) Parent() Pointer {
	return p[:max(strings.LastIndexByte(string(p), '/'), 0)]
}

// LastToken returns the last reference token in p, unescaped.
func (p Pointer) LastToken() string {
	last := p[max(strings.LastIndexByte(string(p), '/'), 0):]
	return unescapePointerToken(strings.TrimPrefix(string(last), "/"))
}

// AppendToken appends an escaped reference token to the end of p.
func (p Pointer) AppendToken(tok string) Pointer {
	return Pointer(appendEscapePointerToken([]byte(p+"/"), tok))
}

// Tokens returns an iterator over the unescaped reference tokens in p.
func (p Pointer) Tokens() iter.Seq[string] {
	return func(yield func(string) bool) {
		for len(p) > 0 {
			p = p[len("/"):]
			i := min(uint(strings.IndexByte(string(p), '/')), uint(len(p)))
			if !yield(unescapePointerToken(string(p[:i]))) {
				return
			}
			p = p[i:]
		}
	}
}

// appendEscapePointerToken appends tok to dst with '~' and '/' escaped.
// Invalid UTF-8 is replaced with the Unicode replacement character.
func appendEscapePointerToken(dst []byte, tok string) []byte {
	for _, r := range tok {
		switch r {
		case '~':
			dst = append(dst, "~0"...)
		case '/':
			dst = append(dst, "~1"...)
		default:
			dst = utf8.AppendRune(dst, r)
		}
	}
	return dst
}

// unescapePointerToken replaces "~1" with '/' and "~0" with '~' in tok.
func unescapePointerToken(tok string) string {
	i := strings.IndexByte(tok, '~')
	if i < 0 {
		return tok
	}
	var b strings.Builder
	b.Grow(len(tok))
	for ; i >= 0; i = strings.IndexByte(tok, '~') {
		b.WriteString(tok[:i])
		switch {
		case strings.HasPrefix(tok[i:], "~1"):
			b.WriteByte('/')
			i++
		case strings.HasPrefix(tok[i:], "~0"):
			b.WriteByte('~')
			i++
		default:
			b.WriteByte('~')
		}
		tok = tok[i+1:]
	}
	b.WriteString(tok)
	return b.String()
}
