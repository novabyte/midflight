// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"strings"
	"unicode/utf8"
)

// This file holds the character-level rules that decide how a scalar can
// be presented, and the helpers that quote and escape scalars, tags and
// anchors. References are to productions of YAML 1.2.2.

// scalarFlags summarizes the content of a scalar for style selection.
type scalarFlags uint8

const (
	// sfMultiline reports that the text contains a line feed.
	sfMultiline scalarFlags = 1 << iota
	// sfEscape reports that the text contains characters that only a
	// double-quoted scalar can represent: non-printable characters (5.1
	// c-printable), carriage returns, the byte order mark, and the
	// characters YAML 1.1 treated as line breaks (U+0085, U+2028 and
	// U+2029), escaped to stay unambiguous.
	sfEscape
	// sfInvalidUTF8 reports that the text is not valid UTF-8.
	sfInvalidUTF8
	// sfFlowIndicator reports that the text contains a flow indicator
	// (5.3 c-flow-indicator), which a plain scalar may not contain within a
	// flow collection (7.3.3 ns-plain-safe(c)).
	sfFlowIndicator
	// sfNotPlain reports that the text cannot be a plain scalar in any
	// context: it is empty, starts with an indicator or white space, ends
	// with white space, contains ": " or " #", ends with ":", or starts
	// with a document marker.
	sfNotPlain
	// sfKeyOnly reports that the text can only be a plain scalar as an
	// implicit key, where the ":" indicator follows: it ends with ":"
	// (7.3.3 ns-plain-char(c)) or is a single "-", "?" or ":"
	// (7.3.3 ns-plain-first(c)).
	sfKeyOnly
	// sfLoneIndicator reports that the text is a single "-", "?" or ":",
	// which is only written as a plain implicit key in block context,
	// since in flow context it is easily mistaken for an indicator.
	sfLoneIndicator
	// sfBackslashOrQuote reports that the text contains a backslash or a
	// double quote, which a double-quoted scalar must escape, so a
	// single-quoted scalar is preferred where possible.
	sfBackslashOrQuote
)

// asciiClass classifies ASCII bytes for analyzeScalar. Zero means the byte
// needs no further attention.
var asciiClass = func() (t [256]uint8) {
	for c := 0; c < 0x20; c++ {
		t[c] = classControl
	}
	t['\t'] = classTab
	t['\n'] = classNewline
	t[0x7f] = classControl
	t[':'] = classColon
	t['#'] = classHash
	t['\\'] = classEscaped
	t['"'] = classEscaped
	for _, c := range ",[]{}" {
		t[c] = classFlow
	}
	for c := 0x80; c < 0x100; c++ {
		t[c] = classMultiByte
	}
	return t
}()

const (
	classNone uint8 = iota
	classControl
	classTab
	classNewline
	classColon
	classHash
	classFlow
	classEscaped
	classMultiByte
)

// analyzeScalar reports the properties of s relevant to choosing a
// presentation style.
func analyzeScalar(s string) scalarFlags {
	n := len(s)
	if n == 0 {
		return sfNotPlain
	}
	var f scalarFlags

	// 7.3.3 ns-plain-first(c): a plain scalar must not start with an
	// indicator, except that "-", "?" and ":" may be followed by a
	// "safe" non-space character.
	switch s[0] {
	case '-', '?', ':':
		if n == 1 {
			f |= sfKeyOnly | sfLoneIndicator
		} else if isWhiteOrBreak(s[1]) {
			f |= sfNotPlain
		}
	case ',', '[', ']', '{', '}', '#', '&', '*', '!', '|', '>', '\'', '"', '%', '@', '`', ' ', '\t':
		f |= sfNotPlain
	}
	if c := s[n-1]; c == ' ' || c == '\t' {
		f |= sfNotPlain
	}
	// 9.1.4 c-forbidden: a line starting with a document marker followed by
	// white space or the end of the line ends the document.
	if n >= 3 && (s[:3] == "---" || s[:3] == "...") && (n == 3 || isWhiteOrBreak(s[3])) {
		f |= sfNotPlain
	}

	for i := 0; ; i++ {
		// Skip bytes that need no attention, eight at a time.
		for ; i+8 <= n; i += 8 {
			b := s[i : i+8]
			if asciiClass[b[0]]|asciiClass[b[1]]|asciiClass[b[2]]|asciiClass[b[3]]|
				asciiClass[b[4]]|asciiClass[b[5]]|asciiClass[b[6]]|asciiClass[b[7]] != classNone {
				break
			}
		}
		for i < n && asciiClass[s[i]] == classNone {
			i++
		}
		if i >= n {
			break
		}
		c := s[i]
		switch asciiClass[c] {
		case classControl:
			f |= sfEscape
		case classTab:
		case classNewline:
			f |= sfMultiline
		case classColon:
			// 7.3.3 ns-plain-char(c): ":" must be followed by a safe character.
			if i+1 == n {
				f |= sfKeyOnly
			} else if isWhiteOrBreak(s[i+1]) {
				f |= sfNotPlain
			}
		case classHash:
			// 7.3.3 ns-plain-char(c): "#" must not follow white space,
			// since that starts a comment.
			if i > 0 && (s[i-1] == ' ' || s[i-1] == '\t') {
				f |= sfNotPlain
			}
		case classFlow:
			f |= sfFlowIndicator
		case classEscaped:
			f |= sfBackslashOrQuote
		case classMultiByte:
			r, size := utf8.DecodeRuneInString(s[i:])
			switch {
			case r == utf8.RuneError && size == 1:
				f |= sfInvalidUTF8 | sfEscape
			case needsEscape(r):
				f |= sfEscape
			}
			i += size - 1
		}
	}
	return f
}

func isWhiteOrBreak(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// needsEscape reports whether a non-ASCII rune must be escaped in a
// double-quoted scalar and therefore cannot appear in other styles.
// See 5.1 c-printable and 5.2 c-byte-order-mark.
func needsEscape(r rune) bool {
	switch {
	case r < 0xa0:
		return true // C1 control characters, including U+0085
	case r == 0x2028, r == 0x2029, r == 0xfeff:
		return true
	case r <= 0xd7ff:
		return false
	case r < 0xe000:
		return true // surrogates
	case r <= 0xfffd:
		return false
	case r <= 0xffff:
		return true // U+FFFE and U+FFFF
	default:
		return r > utf8.MaxRune
	}
}

// appendValidUTF8 appends s to dst replacing each invalid byte sequence
// with the Unicode replacement character.
func appendValidUTF8(dst []byte, s string) []byte {
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			dst = append(dst, "\uFFFD"...)
		} else {
			dst = append(dst, s[i:i+size]...)
		}
		i += size
	}
	return dst
}

// plainOK reports whether text with flags f can be written as a plain
// scalar on a single line, within a flow collection if flow is set.
func plainOK(f scalarFlags, flow bool) bool {
	return plainKeyOK(f, flow) && f&sfKeyOnly == 0
}

// plainKeyOK is like plainOK for an implicit key, which is followed by
// the ":" indicator.
func plainKeyOK(f scalarFlags, flow bool) bool {
	if f&(sfNotPlain|sfMultiline|sfEscape) != 0 {
		return false
	}
	return !flow || f&(sfFlowIndicator|sfLoneIndicator) == 0
}

// singleQuotedOK reports whether text with flags f can be written as a
// single-quoted scalar on a single line.
func singleQuotedOK(f scalarFlags) bool {
	return f&(sfMultiline|sfEscape) == 0
}

// appendSingleQuoted appends s as a single-quoted scalar, which must be
// representable according to singleQuotedOK. See 7.3.2.
func appendSingleQuoted(dst []byte, s string) []byte {
	dst = append(dst, '\'')
	for {
		i := strings.IndexByte(s, '\'')
		if i < 0 {
			break
		}
		dst = append(dst, s[:i+1]...)
		dst = append(dst, '\'')
		s = s[i+1:]
	}
	dst = append(dst, s...)
	return append(dst, '\'')
}

const hexDigits = "0123456789ABCDEF"

// appendDoubleQuoted appends s as a single-line double-quoted scalar,
// escaping characters as needed (5.7 c-ns-esc-char).
// Invalid UTF-8 is replaced with the Unicode replacement character.
func appendDoubleQuoted(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if c >= 0x20 && c != '"' && c != '\\' && c != 0x7f {
				i++
				continue
			}
			dst = append(dst, s[start:i]...)
			switch c {
			case '"':
				dst = append(dst, `\"`...)
			case '\\':
				dst = append(dst, `\\`...)
			case '\n':
				dst = append(dst, `\n`...)
			case '\t':
				dst = append(dst, `\t`...)
			case '\r':
				dst = append(dst, `\r`...)
			case 0:
				dst = append(dst, `\0`...)
			case '\a':
				dst = append(dst, `\a`...)
			case '\b':
				dst = append(dst, `\b`...)
			case '\v':
				dst = append(dst, `\v`...)
			case '\f':
				dst = append(dst, `\f`...)
			case 0x1b:
				dst = append(dst, `\e`...)
			default:
				dst = append(dst, '\\', 'x', hexDigits[c>>4], hexDigits[c&0xf])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			dst = append(dst, s[start:i]...)
			dst = append(dst, "\uFFFD"...)
			i += size
			start = i
			continue
		}
		if !needsEscape(r) {
			i += size
			continue
		}
		dst = append(dst, s[start:i]...)
		switch {
		case r == 0x85:
			dst = append(dst, `\N`...)
		case r == 0x2028:
			dst = append(dst, `\L`...)
		case r == 0x2029:
			dst = append(dst, `\P`...)
		case r <= 0xff:
			dst = append(dst, '\\', 'x', hexDigits[r>>4], hexDigits[r&0xf])
		case r <= 0xffff:
			dst = append(dst, '\\', 'u',
				hexDigits[r>>12&0xf], hexDigits[r>>8&0xf], hexDigits[r>>4&0xf], hexDigits[r&0xf])
		default:
			dst = append(dst, '\\', 'U')
			for shift := 28; shift >= 0; shift -= 4 {
				dst = append(dst, hexDigits[r>>shift&0xf])
			}
		}
		i += size
		start = i
	}
	dst = append(dst, s[start:]...)
	return append(dst, '"')
}

// blockInfo describes the lines of a candidate block scalar.
type blockInfo struct {
	ok            bool // representable as a literal block scalar
	trailingWhite bool // a line ends with white space, so it cannot be folded
	indicator     bool // an indentation indicator is required
	trailingBreak int  // number of trailing line feeds
}

// analyzeBlock reports whether text, which must not need escaping, can be
// written as a block scalar (8.1). The text must have a non-empty line, and
// no line may hold only white space, which is ambiguous with empty lines
// and indentation (8.1.1.1). A folded scalar also requires that no line
// ends with white space (trailingWhite is false).
func analyzeBlock(text string) blockInfo {
	body := strings.TrimRight(text, "\n")
	info := blockInfo{trailingBreak: len(text) - len(body)}
	if body == "" {
		return info
	}
	info.ok = true
	seenText := false
	for len(body) > 0 {
		line := body
		if i := strings.IndexByte(body, '\n'); i >= 0 {
			line, body = body[:i], body[i+1:]
		} else {
			body = ""
		}
		if line == "" {
			continue
		}
		if strings.Trim(line, " \t") == "" {
			return blockInfo{trailingBreak: info.trailingBreak}
		}
		if !seenText {
			// 8.1.1.1: without an indicator, the content indentation is
			// detected from the leading spaces of the first non-empty line.
			info.indicator = line[0] == ' '
			seenText = true
		}
		if c := line[len(line)-1]; c == ' ' || c == '\t' {
			info.trailingWhite = true
		}
	}
	return info
}

// validAnchor reports whether name is a valid anchor name (6.9.2
// ns-anchor-name): a non-empty sequence of [34] ns-char characters other
// than flow indicators. It accepts exactly what the Decoder accepts,
// including U+0085, U+2028 and U+2029, which are not line breaks in YAML
// 1.2.
func validAnchor(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); {
		c := name[i]
		if c < utf8.RuneSelf {
			if c <= ' ' || c == 0x7f || asciiClass[c] == classFlow {
				return false
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(name[i:])
		if (r == utf8.RuneError && size == 1) || !isPrintable(r) {
			return false
		}
		i += size
	}
	return true
}

// validTag reports whether appendTag can write tag so that the Decoder
// reads it back unchanged.
//   - A local tag or a tag under tag:yaml.org,2002: is written as a
//     shorthand, which represents any suffix with %-escapes. The Decoder
//     decodes them and requires printable UTF-8 (spaces allowed).
//   - Any other tag is written verbatim and delivered as is (6.8.2.1), so
//     it must be a URI: it starts with a scheme, as the Decoder requires
//     (Example 6.25), and consists of URI characters.
func validTag(tag string) bool {
	if tag[0] == '!' || (len(tag) > len(tagPrefix) && tag[:len(tagPrefix)] == tagPrefix) {
		return printableTag(tag)
	}
	if !validVerbatimTag(asBytes(tag)) {
		return false
	}
	for i := 0; i < len(tag); i++ {
		switch c := tag[i]; {
		case c == '%':
			if i+2 >= len(tag) || !isHexDigit(tag[i+1]) || !isHexDigit(tag[i+2]) {
				return false
			}
			i += 2
		case !isURIChar(c):
			return false
		}
	}
	return true
}

// printableTag reports whether tag consists of valid UTF-8 encoding [1]
// c-printable characters other than line breaks, tabs and the byte order
// mark, or of spaces.
func printableTag(tag string) bool {
	for i := 0; i < len(tag); {
		r, n := rune(tag[i]), 1
		if r >= utf8.RuneSelf {
			r, n = utf8.DecodeRuneInString(tag[i:])
			if r == utf8.RuneError && n == 1 {
				return false
			}
		}
		if r != ' ' && !isPrintable(r) {
			return false
		}
		i += n
	}
	return true
}

// appendTag appends tag in the shortest form that resolves to it with the
// default tag handles (6.8.2.2): "!" for the non-specific tag, "!!suffix"
// for tags under tag:yaml.org,2002:, "!suffix" for local tags, and the
// verbatim form "!<uri>" otherwise. Characters not allowed in a shorthand
// suffix are written as %-escaped UTF-8 bytes. A verbatim tag is written
// as is and must have been checked with validTag.
func appendTag(dst []byte, tag string) []byte {
	switch {
	case tag == "!":
		return append(dst, '!')
	case len(tag) > len(tagPrefix) && tag[:len(tagPrefix)] == tagPrefix:
		dst = append(dst, "!!"...)
		return appendEscapedTag(dst, tag[len(tagPrefix):])
	case tag[0] == '!':
		dst = append(dst, '!')
		return appendEscapedTag(dst, tag[1:])
	default:
		dst = append(dst, "!<"...)
		dst = append(dst, tag...)
		return append(dst, '>')
	}
}

func appendEscapedTag(dst []byte, s string) []byte {
	for i := 0; i < len(s); i++ {
		if c := s[i]; isTagChar(c) {
			dst = append(dst, c)
		} else {
			dst = append(dst, '%', hexDigits[c>>4], hexDigits[c&0xf])
		}
	}
	return dst
}

// isURIChar reports whether c is a 5.6 ns-uri-char other than "%",
// which only introduces an escape.
func isURIChar(c byte) bool {
	switch {
	case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		return true
	}
	return strings.IndexByte("-#;/?:@&=+$,_.!~*'()[]", c) >= 0
}

// isTagChar reports whether c is a 5.6 ns-tag-char, which excludes "!"
// and the flow indicators from ns-uri-char.
func isTagChar(c byte) bool {
	switch c {
	case '!', ',', '[', ']', '{', '}':
		return false
	}
	return isURIChar(c)
}

// spaces is used to write indentation.
const spaces = "                                                                "

func appendSpaces(dst []byte, n int) []byte {
	for n > len(spaces) {
		dst = append(dst, spaces...)
		n -= len(spaces)
	}
	return append(dst, spaces[:max(n, 0)]...)
}
