// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"encoding/binary"
	"errors"
	"math/bits"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"
)

// This file scans scalars (plain, quoted and block), node properties
// (anchors and tags), aliases and directives. Scalar content that the input
// holds verbatim is returned as a sub-slice of the input buffer. Other
// content is appended to the parser's scratch buffer, which is truncated
// only before the parser fills its queue of events, so the content of every
// queued event stays valid.
//
// The functions that take the buffer as an argument look at nothing else,
// so the lookahead for implicit keys can run them on a window of it.

// plainEnd returns the index after the content of a plain scalar on the
// current line, where i is the start of the content (an ns-plain-first or
// ns-plain-char character). Trailing white space is excluded.
// See [130] ns-plain-char and [132] nb-ns-plain-in-line.
func plainEnd(b []byte, i int, flow bool) int {
	for {
		if i = plainRun(b, i, flow); i >= len(b) {
			return i
		}
		end := i
		switch c := b[i]; {
		case spaceOrTab(c):
			// White space is part of the scalar only if followed by an
			// ns-plain-char on the same line ([132] nb-ns-plain-in-line).
			i++
			for i < len(b) && spaceOrTab(b[i]) {
				i++
			}
			if i >= len(b) || !plainChar(b, i, flow) || lineBreak(b[i]) {
				return end
			}
		case c == ':':
			if !plainSafe(b, i+1, flow) {
				return end
			}
			i++
		default: // a line break, or a flow indicator in flow context
			return end
		}
	}
}

// plainRun returns the index of the first byte at or after index i of b
// that may end a plain scalar, or len(b). Such a byte is white space, a
// line break, ':' or, in flow context, a flow indicator. A '#' inside a
// plain scalar follows a non-space character, so it does not start a
// comment ([130] ns-plain-char).
func plainRun(b []byte, i int, flow bool) int {
	if flow {
		return flowPlainRun(b, i)
	}
	s := b[i:]
	below, colons := plainConsts[0], plainConsts[1]
	for len(s) >= 8 {
		x := binary.LittleEndian.Uint64(s)
		m := (x - below) &^ x // white space, line breaks and control characters
		c := x ^ colons
		m |= (c - lsbs) &^ c
		if m &= msbs; m == 0 {
			s = s[8:]
			continue
		}
		j := bits.TrailingZeros64(m) >> 3
		if scanClass[s[j]]&(chWhite|chBreak|chColon) != 0 {
			return len(b) - len(s) + j
		}
		s = s[j+1:] // a control character
	}
	for j, c := range s {
		if scanClass[c]&(chWhite|chBreak|chColon) != 0 {
			return len(b) - len(s) + j
		}
	}
	return len(b)
}

// flowPlainRun is plainRun in flow context.
func flowPlainRun(b []byte, i int) int {
	s := b[i:]
	below, colons, commas := plainConsts[0], plainConsts[1], plainConsts[2]
	for len(s) >= 8 {
		x := binary.LittleEndian.Uint64(s)
		m := (x - below) &^ x
		c := x ^ colons
		m |= (c - lsbs) &^ c
		c = x ^ commas
		m |= (c - lsbs) &^ c
		y := x | 0x20*lsbs // '[' and ']' become '{' and '}'
		c = y ^ ('{' * lsbs)
		m |= (c - lsbs) &^ c
		c = y ^ ('}' * lsbs)
		m |= (c - lsbs) &^ c
		if m &= msbs; m == 0 {
			s = s[8:]
			continue
		}
		j := bits.TrailingZeros64(m) >> 3
		if scanClass[s[j]]&(chWhite|chBreak|chColon|chFlow) != 0 {
			return len(b) - len(s) + j
		}
		s = s[j+1:]
	}
	for j, c := range s {
		if scanClass[c]&(chWhite|chBreak|chColon|chFlow) != 0 {
			return len(b) - len(s) + j
		}
	}
	return len(b)
}

var plainConsts = [...]uint64{0x21 * lsbs, ':' * lsbs, ',' * lsbs}

// plainSafe reports whether index i of b holds an [127] ns-plain-safe(c)
// character.
func plainSafe(b []byte, i int, flow bool) bool {
	if i >= len(b) {
		return false
	}
	c := b[i]
	return !blankOrBreak(c) && !(flow && scanClass[c]&chFlow != 0)
}

// plainFirst reports whether index i of b holds an [126] ns-plain-first(c)
// character, which may start a plain scalar.
func plainFirst(b []byte, i int, flow bool) bool {
	c := b[i]
	switch {
	case blankOrBreak(c):
		return false
	case scanClass[c]&chIndicator == 0:
		return true
	case c == '-' || c == '?' || c == ':':
		return plainSafe(b, i+1, flow)
	}
	return false
}

// plainChar reports whether index i of b, which is preceded by white space,
// holds an [130] ns-plain-char(c) that continues a plain scalar.
func plainChar(b []byte, i int, flow bool) bool {
	c := b[i]
	switch {
	case c == '#':
		return false // a comment
	case c == ':':
		return plainSafe(b, i+1, flow)
	case flow && scanClass[c]&chFlow != 0:
		return false
	}
	return true
}

// scanPlain scans a plain scalar starting at pos and returns its content
// and the index after it. It sets lastLine to the line where the scalar
// ends.
//   - In flow context (ctxFlow), flow indicators end the scalar.
//   - Unless it is an implicit key (ctxKey), the scalar may continue on
//     lines indented by at least minIndent spaces ([135]
//     ns-plain-multi-line), which are folded ([74] s-flow-folded).
//   - In block context, the scan stops at the first content of the line
//     after the scalar, so the white space is not skipped twice. In flow
//     context it stops right after the scalar.
func (p *parser) scanPlain(minIndent int, ctx nodeCtx) ([]byte, int) {
	flow := ctx.flow()
	start := p.pos
	var end int
	if off := p.offset(start); off == p.probe.plainStart && flow == p.probe.plainFlow {
		end = int(p.probe.plainEnd - p.base) // scanned by probeKey
	} else {
		end = plainEnd(p.buf, start, flow)
	}
	p.consumeTo(end)
	if ctx&ctxKey != 0 {
		return p.buf[start:end], end
	}
	var out []byte
	mark := len(p.scratch)
	copied := false
	for {
		i := end
		for i < len(p.buf) && spaceOrTab(p.buf[i]) {
			i++
		}
		if i >= len(p.buf) || !lineBreak(p.buf[i]) {
			break
		}
		m := p.mark()
		next, stop, breaks := -1, 0, 0
		for {
			i = p.nextLine(i)
			breaks++
			j := skipSpaces(p.buf, i)
			indent := j - i
			p.indentLine, p.indent = p.line, indent
			for j < len(p.buf) && spaceOrTab(p.buf[j]) {
				j++
			}
			if j < len(p.buf) && lineBreak(p.buf[j]) {
				i = j
				continue // an empty line
			}
			stop = j
			if j < len(p.buf) && indent >= minIndent && !p.atDocMarker(i) && plainChar(p.buf, j, flow) {
				next = j
			}
			break
		}
		if next < 0 {
			if flow {
				p.restore(m)
			} else {
				p.pos = stop
			}
			break
		}
		if !copied {
			out = append(p.scratch, p.buf[start:end]...)
			copied = true
		}
		out = appendFold(out, breaks)
		end = plainEnd(p.buf, next, flow)
		out = append(out, p.buf[next:end]...)
		p.consumeTo(end)
	}
	if !copied {
		return p.buf[start:end], end
	}
	p.setScratch(out)
	return out[mark:len(out):len(out)], end
}

// appendFold appends the result of folding breaks line breaks: one break
// becomes a space, otherwise each break after the first becomes a line
// feed ([73] b-l-folded).
func appendFold(out []byte, breaks int) []byte {
	if breaks == 1 {
		return append(out, ' ')
	}
	for range breaks - 1 {
		out = append(out, '\n')
	}
	return out
}

// quotedBreak consumes the line break at index i inside a quoted scalar,
// the empty lines after it and the indentation of the next content line
// ([74] s-flow-folded). It returns the index of the next content character
// and the number of line breaks.
func (p *parser) quotedBreak(i, minIndent int, what string) (int, int, error) {
	breaks := 0
	for {
		i = p.nextLine(i)
		breaks++
		// A byte order mark is content in a quoted scalar, so it does not
		// start a document marker there.
		if p.atDocMarker(i) && p.buf[i] != 0xEF {
			return 0, 0, p.errAt(i, "document marker inside "+what)
		}
		j := i
		for j < len(p.buf) && p.buf[j] == ' ' {
			j++
		}
		indent := j - i
		for j < len(p.buf) && spaceOrTab(p.buf[j]) {
			j++
		}
		switch {
		case j >= len(p.buf):
			return 0, 0, p.errorAt(j, errInputEnd(what))
		case lineBreak(p.buf[j]):
			i = j
			continue
		case indent < minIndent:
			return 0, 0, p.errAt(j, "invalid indentation of "+what)
		}
		return j, breaks, nil
	}
}

// trimWhite returns end moved back over white space, but not before start.
func (p *parser) trimWhite(start, end int) int {
	for end > start && spaceOrTab(p.buf[end-1]) {
		end--
	}
	return end
}

// scanSingleQuoted scans a [120] c-single-quoted scalar starting at pos.
// Continuation lines must be indented by at least minIndent spaces.
func (p *parser) scanSingleQuoted(minIndent int) ([]byte, error) {
	const what = "single-quoted scalar"
	i := p.pos + 1
	seg := i
	mark := len(p.scratch)
	out := p.scratch
	copied := false
	for {
		i = quotedRun(p.buf, i, '\'', '\'')
		switch {
		case i >= len(p.buf):
			return nil, p.errorAt(i, errInputEnd(what))
		case p.buf[i] == '\'':
			if i+1 < len(p.buf) && p.buf[i+1] == '\'' {
				out = append(out, p.buf[seg:i+1]...) // [117] c-quoted-quote
				copied = true
				i += 2
				seg = i
				continue
			}
			p.consumeTo(i + 1)
			if !copied {
				return p.buf[seg:i], nil
			}
			out = append(out, p.buf[seg:i]...)
			p.setScratch(out)
			return out[mark:len(out):len(out)], nil
		}
		out = append(out, p.buf[seg:p.trimWhite(seg, i)]...)
		copied = true
		next, breaks, err := p.quotedBreak(i, minIndent, what)
		if err != nil {
			return nil, err
		}
		out = appendFold(out, breaks)
		i, seg = next, next
	}
}

// scanDoubleQuoted scans a [109] c-double-quoted scalar starting at pos.
// Continuation lines must be indented by at least minIndent spaces.
func (p *parser) scanDoubleQuoted(minIndent int) ([]byte, error) {
	const what = "double-quoted scalar"
	i := p.pos + 1
	seg := i
	mark := len(p.scratch)
	out := p.scratch
	copied := false
	for {
		if i = quotedRun(p.buf, i, '"', '\\'); i >= len(p.buf) {
			return nil, p.errorAt(i, errInputEnd(what))
		}
		switch p.buf[i] {
		case '"':
			p.consumeTo(i + 1)
			if !copied {
				return p.buf[seg:i], nil
			}
			out = append(out, p.buf[seg:i]...)
			p.setScratch(out)
			return out[mark:len(out):len(out)], nil
		case '\\':
			out = append(out, p.buf[seg:i]...)
			copied = true
			if i+1 >= len(p.buf) {
				return nil, p.errorAt(i, errInputEnd(what))
			}
			if lineBreak(p.buf[i+1]) {
				// [112] s-double-escaped: an escaped line break is excluded
				// from the content together with the indentation of the next
				// line, while empty lines in between become line feeds.
				next, breaks, err := p.quotedBreak(i+1, minIndent, what)
				if err != nil {
					return nil, err
				}
				for range breaks - 1 {
					out = append(out, '\n')
				}
				i, seg = next, next
				continue
			}
			var err error
			if out, i, err = p.appendEscape(out, i); err != nil {
				return nil, err
			}
			seg = i
		default:
			out = append(out, p.buf[seg:p.trimWhite(seg, i)]...)
			copied = true
			next, breaks, err := p.quotedBreak(i, minIndent, what)
			if err != nil {
				return nil, err
			}
			out = appendFold(out, breaks)
			i, seg = next, next
		}
	}
}

// appendEscape decodes the [62] c-ns-esc-char at index i (a backslash)
// and returns the index after it.
func (p *parser) appendEscape(out []byte, i int) ([]byte, int, error) {
	start := i
	var r rune
	n := 0
	switch c := p.buf[i+1]; c {
	case '0':
		r = 0
	case 'a':
		r = '\a'
	case 'b':
		r = '\b'
	case 't', '\t':
		r = '\t'
	case 'n':
		r = '\n'
	case 'v':
		r = '\v'
	case 'f':
		r = '\f'
	case 'r':
		r = '\r'
	case 'e':
		r = 0x1B
	case ' ', '"', '/', '\\':
		r = rune(c)
	case 'N':
		r = 0x85
	case '_':
		r = 0xA0
	case 'L':
		r = 0x2028
	case 'P':
		r = 0x2029
	case 'x':
		n = 2
	case 'u':
		n = 4
	case 'U':
		n = 8
	default:
		return nil, 0, p.errAt(i, "invalid escape sequence in double-quoted scalar")
	}
	i += 2
	if n > 0 {
		var ok bool
		if r, ok = p.hexRune(i, n); !ok {
			return nil, 0, p.errAt(i-2, "invalid escape sequence in double-quoted scalar")
		}
		i += n
		// Combine a UTF-16 surrogate pair escaped as in JSON.
		if n == 4 && utf16.IsSurrogate(r) && i+6 <= len(p.buf) && p.buf[i] == '\\' && p.buf[i+1] == 'u' {
			if r2, ok := p.hexRune(i+2, 4); ok {
				if dec := utf16.DecodeRune(r, r2); dec != utf8.RuneError {
					r = dec
					i += 6
				}
			}
		}
		if !utf8.ValidRune(r) {
			// An unpaired surrogate or a value beyond U+10FFFF.
			if !p.allowInvalid {
				return nil, 0, p.errAt(start, "invalid code point in escape sequence")
			}
			r = utf8.RuneError
		}
	}
	return utf8.AppendRune(out, r), i, nil
}

// hexRune decodes n hexadecimal digits at index i.
func (p *parser) hexRune(i, n int) (rune, bool) {
	if i+n > len(p.buf) {
		return 0, false
	}
	var r rune
	for _, c := range p.buf[i : i+n] {
		if !isHexDigit(c) {
			return 0, false
		}
		r = r<<4 | rune(hexDigitValue(c))
	}
	return r, true
}

// scanBlockScalar scans a [170] c-l+literal or [174] c-l+folded block scalar
// starting at pos, where parent is the indentation of the parent node.
// It leaves pos at the start of the first line after the scalar.
func (p *parser) scanBlockScalar(parent int) ([]byte, Style, error) {
	i := p.pos
	style := StyleFolded
	if p.buf[i] == '|' {
		style = StyleLiteral
	}
	i++

	// [162] c-b-block-header: indentation and chomping indicators in
	// either order followed by an optional comment.
	var chomp byte
	indicator := 0
	for range 2 {
		switch c := p.at(i); {
		case (c == '-' || c == '+') && chomp == 0:
			chomp = c
			i++
		case '1' <= c && c <= '9' && indicator == 0:
			indicator = int(c - '0')
			i++
		case c == '0':
			return nil, 0, p.errAt(i, "invalid indentation indicator in block scalar header")
		}
	}
	j := i
	for j < len(p.buf) && spaceOrTab(p.buf[j]) {
		j++
	}
	if j < len(p.buf) && p.buf[j] == '#' {
		if j == i {
			return nil, 0, p.errAt(j, "comment must be separated from the block scalar header by white space")
		}
		j = lineEnd(p.buf, j)
	} else if j < len(p.buf) && !lineBreak(p.buf[j]) {
		return nil, 0, p.errAt(j, "invalid block scalar header")
	}
	if j >= len(p.buf) {
		p.pos = j
		return nil, style, nil
	}
	i = p.nextLine(j)

	indent := -1 // content indentation, auto-detected unless indicated
	if indicator > 0 {
		indent = parent + indicator
	}
	mark := len(p.scratch)
	out := p.scratch
	pending := 0  // line breaks not yet written
	maxEmpty := 0 // indentation of the most indented leading empty line
	hasText, prevMore := false, false
	for i < len(p.buf) && !p.atDocMarker(i) {
		j := skipSpaces(p.buf, i)
		spaces := j - i
		empty := j >= len(p.buf) || lineBreak(p.buf[j])
		if indent < 0 && !empty {
			// [8.1.1.1] The content indentation is that of the first
			// non-empty line, which must exceed the parent indentation.
			if spaces <= parent {
				if p.buf[j] == '\t' && !p.commentsToDocEnd(i) {
					return nil, 0, p.errAt(j, "tab character used for indentation")
				}
				break
			}
			indent = spaces
			if maxEmpty > indent {
				return nil, 0, p.errAt(i, "leading empty line of block scalar has more spaces than the first content line")
			}
		}
		if indent < 0 || spaces < indent || spaces == indent && empty {
			if !empty {
				if p.buf[j] == '\t' && !p.commentsToDocEnd(i) {
					return nil, 0, p.errAt(j, "tab character used for indentation")
				}
				break // a less indented line ends the scalar
			}
			// [70] l-empty
			maxEmpty = max(maxEmpty, spaces)
			if j >= len(p.buf) {
				if j > i {
					pending++
				}
				i = j
				break
			}
			pending++
			i = p.nextLine(j)
			continue
		}

		// A text line, possibly holding only white space beyond the indentation.
		k := i + indent
		e := lineEnd(p.buf, k)
		more := spaceOrTab(p.buf[k])
		switch {
		case !hasText || style == StyleLiteral || more || prevMore:
			for range pending {
				out = append(out, '\n')
			}
		default:
			out = appendFold(out, pending)
		}
		out = append(out, p.buf[k:e]...)
		// The end of the input terminates the last line like a line break,
		// as by the reference parser.
		hasText, prevMore, pending = true, more, 1
		if e >= len(p.buf) {
			i = e
			break
		}
		i = p.nextLine(e)
	}

	// [164] c-chomping-indicator
	switch {
	case chomp == '+':
		for range pending {
			out = append(out, '\n')
		}
	case chomp == 0 && hasText && pending > 0:
		out = append(out, '\n')
	}
	p.pos = i
	p.setScratch(out)
	return out[mark:len(out):len(out)], style, nil
}

// commentsToDocEnd reports whether the lines from index i (the start of a
// line) to the end of the document hold only white space and comments.
// Only then does a less indented line starting with a tab end a block
// scalar: the document ends with the scalar, and the lines are [78]
// l-comment lines of the stream ([211]), whose [66] s-separate-in-line may
// include tabs. Otherwise they could only be [169] l-trail-comments of the
// scalar, whose first line must not start with a tab.
func (p *parser) commentsToDocEnd(i int) bool {
	m := p.mark()
	defer p.restore(m)
	for i < len(p.buf) && !p.atDocMarker(i) {
		j := skipWhite(p.buf, i)
		if j < len(p.buf) && p.buf[j] == '#' {
			for j < len(p.buf) && !lineBreak(p.buf[j]) {
				j++
			}
		}
		switch {
		case j >= len(p.buf):
			return true
		case !lineBreak(p.buf[j]):
			return false
		}
		i = p.nextLine(j)
	}
	return true
}

// anchorEnd returns the end of an [103] ns-anchor-name starting at index
// i of b.
func anchorEnd(b []byte, i int) int {
	for i < len(b) {
		if c := b[i]; blankOrBreak(c) || scanClass[c]&chFlow != 0 {
			break
		}
		i++
	}
	return i
}

// scanAnchor scans an anchor property or alias at pos and returns the name.
func (p *parser) scanAnchor() ([]byte, error) {
	start := p.pos + 1
	end := anchorEnd(p.buf, start)
	if end == start {
		return nil, p.errAt(p.pos, "anchor name must not be empty")
	}
	// [102] ns-anchor-char excludes non-printable characters.
	for i := start; i < end; {
		r, n := rune(p.buf[i]), 1
		if r >= utf8.RuneSelf {
			r, n = utf8.DecodeRune(p.buf[i:end])
		}
		if n == 1 && r == utf8.RuneError || !isPrintable(r) {
			return nil, p.errAt(i, "invalid character "+describeChar(p.buf[i:end])+" in anchor name")
		}
		i += n
	}
	p.consumeTo(end)
	return p.buf[start:end], nil
}

// isPrintable reports whether r is a [1] c-printable character other than
// white space, a line break and the byte order mark, i.e. an [34] ns-char.
func isPrintable(r rune) bool {
	switch {
	case r < utf8.RuneSelf:
		return ' ' < r && r < 0x7F
	case r == 0x85:
		return true
	case r < 0xA0:
		return false
	case r <= 0xD7FF:
		return true
	case r < 0xE000:
		return false
	case r <= 0xFFFD:
		return r != 0xFEFF
	}
	return 0x10000 <= r && r <= utf8.MaxRune
}

// tagEnd returns the end of a tag property starting at index i of b,
// without validating it.
func tagEnd(b []byte, i int) int {
	if i+1 < len(b) && b[i+1] == '<' {
		for i < len(b) && b[i] != '>' && !blankOrBreak(b[i]) {
			i++
		}
		if i < len(b) && b[i] == '>' {
			i++
		}
		return i
	}
	return anchorEnd(b, i)
}

// uriEnd returns the end of a sequence of [39] ns-uri-char (excluding '!'
// and flow indicators if tagChars is set) starting at i.
func (p *parser) uriEnd(i int, tagChars bool) (int, error) {
	for i < len(p.buf) {
		c := p.buf[i]
		switch {
		case c == '%':
			if i+2 >= len(p.buf) || !isHexDigit(p.buf[i+1]) || !isHexDigit(p.buf[i+2]) {
				return 0, p.errAt(i, "invalid percent escape in tag")
			}
			i += 3
			continue
		case scanClass[c]&chURI == 0, tagChars && (c == '!' || scanClass[c]&chFlow != 0):
			return i, nil
		}
		i++
	}
	return i, nil
}

// scanTag scans a [97] c-ns-tag-property at pos and returns the resolved tag.
func (p *parser) scanTag() (string, error) {
	start := p.pos
	i := start + 1
	if p.at(i) == '<' {
		// [98] c-verbatim-tag
		end, err := p.uriEnd(i+1, false)
		if err != nil {
			return "", err
		}
		if end == i+1 || p.at(end) != '>' || !validVerbatimTag(p.buf[i+1:end]) {
			return "", p.errAt(start, "invalid verbatim tag")
		}
		p.consumeTo(end + 1)
		return p.intern(p.buf[i+1 : end]), nil
	}

	// [89] c-tag-handle
	j := i
	for j < len(p.buf) && scanClass[p.buf[j]]&chWord != 0 {
		j++
	}
	handle := p.buf[start : start+1]
	if p.at(j) == '!' {
		handle = p.buf[start : j+1]
		i = j + 1
	}
	end, err := p.uriEnd(i, true)
	if err != nil {
		return "", err
	}
	p.consumeTo(end)
	if end == i {
		if len(handle) == 1 {
			return "!", nil // [100] c-non-specific-tag
		}
		return "", p.errAt(start, "tag suffix must not be empty")
	}
	if len(handle) == 2 && len(p.handles) == 0 {
		// Fast path for the tags of the core schema.
		if tag := coreTag(p.buf[i:end]); tag != "" {
			return tag, nil
		}
	}
	prefix, ok := p.tagPrefix(handle)
	if !ok {
		return "", p.errAt(start, "undefined tag handle "+quoteText(string(handle)))
	}
	b := append(p.tagBuf[:0], prefix...)
	b = appendPercentDecoded(b, p.buf[i:end])
	p.tagBuf = b
	if !validDecodedTag(b) {
		return "", p.errAt(start, "invalid tag: escapes must decode to printable UTF-8, and a global tag must be a valid URI")
	}
	return p.intern(b), nil
}

// validVerbatimTag reports whether the content of a verbatim tag is a local
// tag ("!" and at least one character) or a global tag, which is a URI and
// so starts with a scheme (6.8.2.1, Example 6.25). uriEnd has checked the
// characters.
func validVerbatimTag(tag []byte) bool {
	if tag[0] == '!' {
		return len(tag) > 1
	}
	// RFC 3986: scheme = ALPHA *( ALPHA / DIGIT / "+" / "-" / "." ) ":"
	for i, c := range tag {
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z':
		case i == 0:
			return false
		case isDigit(c), c == '+', c == '-', c == '.':
		case c == ':':
			return true
		default:
			return false
		}
	}
	return false
}

// validDecodedTag reports whether a tag resolved from a shorthand, with its
// %-escapes decoded, can be represented: it holds only printable characters
// or spaces, and a global tag stays a valid URI (6.8.2.2). The Encoder can
// then always write it back.
func validDecodedTag(tag []byte) bool {
	for i := 0; i < len(tag); {
		r, n := rune(tag[i]), 1
		if r >= utf8.RuneSelf {
			r, n = utf8.DecodeRune(tag[i:])
			if r == utf8.RuneError && n == 1 {
				return false
			}
		}
		if r != ' ' && !isPrintable(r) {
			return false
		}
		i += n
	}
	return validTag(unsafeString(tag))
}

// coreTag returns the full tag for a "!!" suffix of a common tag, or "".
func coreTag(suffix []byte) string {
	switch string(suffix) {
	case "str":
		return TagStr
	case "int":
		return TagInt
	case "float":
		return TagFloat
	case "bool":
		return TagBool
	case "null":
		return TagNull
	case "map":
		return TagMap
	case "seq":
		return TagSeq
	case "binary":
		return TagBinary
	}
	return ""
}

// appendPercentDecoded appends s with validated %xx escapes decoded.
func appendPercentDecoded(dst, s []byte) []byte {
	for i := 0; i < len(s); i++ {
		if s[i] == '%' {
			dst = append(dst, hexDigitValue(s[i+1])<<4|hexDigitValue(s[i+2]))
			i += 2
			continue
		}
		dst = append(dst, s[i])
	}
	return dst
}

// tagPrefix returns the prefix bound to a tag handle in the current document.
func (p *parser) tagPrefix(handle []byte) (string, bool) {
	for _, h := range p.handles {
		if h.handle == string(handle) {
			return h.prefix, true
		}
	}
	switch string(handle) {
	case "!":
		return "!", true
	case "!!":
		return tagPrefix, true
	}
	return "", false
}

// tagHandle is a tag handle declared by a %TAG directive.
type tagHandle struct{ handle, prefix string }

// maxTagDirectives bounds the %TAG directives of a document. A directive
// scans the handles declared before it, and a tag shorthand those of its
// document, which is cheap for so few; without the bound, a document of
// directives would take time quadratic in its size.
const maxTagDirectives = 64

// errTagDirectives is reported at the first %TAG directive of a document
// beyond maxTagDirectives.
var errTagDirectives = errors.New("too many %TAG directives (at most " + strconv.Itoa(maxTagDirectives) + " per document)")

// maxInterned bounds the number of distinct tags and anchors a parser
// keeps, so that hostile input cannot grow memory without bound.
const maxInterned = 256

// intern returns b as a string, avoiding allocations for common tags and
// for tags and anchors seen before.
func (p *parser) intern(b []byte) string {
	switch string(b) {
	case TagStr:
		return TagStr
	case TagInt:
		return TagInt
	case TagFloat:
		return TagFloat
	case TagBool:
		return TagBool
	case TagNull:
		return TagNull
	case TagMap:
		return TagMap
	case TagSeq:
		return TagSeq
	case TagBinary:
		return TagBinary
	}
	if s, ok := p.strs[string(b)]; ok {
		return s
	}
	s := string(b)
	if p.strs == nil {
		p.strs = make(map[string]string)
	}
	if len(p.strs) < maxInterned {
		p.strs[s] = s
	}
	return s
}

// directive parses a [82] l-directive at pos.
func (p *parser) directive() error {
	start := p.pos
	i := start + 1
	j := i
	for j < len(p.buf) && !blankOrBreak(p.buf[j]) {
		j++
	}
	name := p.buf[i:j]
	if len(name) == 0 {
		return p.errAt(start, "directive name must not be empty")
	}
	p.directives = true
	i = j
	switch string(name) {
	case "YAML":
		// [86] ns-yaml-directive
		if p.yamlDirective {
			return p.errAt(start, "duplicate %YAML directive")
		}
		p.yamlDirective = true
		i = skipWhite(p.buf, i)
		k := i
		major := 0
		for k < len(p.buf) && isDigit(p.buf[k]) {
			major = min(major*10+int(p.buf[k]-'0'), 1000)
			k++
		}
		digits := k - i
		if p.at(k) != '.' || digits == 0 {
			return p.errAt(i, "invalid %YAML directive version")
		}
		k++
		m := k
		for k < len(p.buf) && isDigit(p.buf[k]) {
			k++
		}
		if k == m || !p.blankOrEnd(k) {
			return p.errAt(i, "invalid %YAML directive version")
		}
		if major != 1 {
			return p.errAt(i, "unsupported YAML version "+quoteText(string(p.buf[i:k])))
		}
		i = k
	case "TAG":
		// [88] ns-tag-directive
		if len(p.handles) == maxTagDirectives {
			return p.errorAt(start, errTagDirectives)
		}
		i = skipWhite(p.buf, i)
		h := i
		if p.at(h) != '!' {
			return p.errAt(h, "invalid %TAG directive handle")
		}
		k := h + 1
		for k < len(p.buf) && scanClass[p.buf[k]]&chWord != 0 {
			k++
		}
		if p.at(k) == '!' {
			k++
		} else if k != h+1 {
			return p.errAt(h, "invalid %TAG directive handle")
		}
		handle := p.buf[h:k]
		if !p.blankOrEnd(k) {
			return p.errAt(h, "invalid %TAG directive handle")
		}
		for _, th := range p.handles {
			if th.handle == string(handle) {
				return p.errAt(h, "duplicate %TAG directive for handle "+quoteText(string(handle)))
			}
		}
		i = skipWhite(p.buf, k)
		pre := i
		// [93] ns-tag-prefix
		if p.at(pre) == '!' {
			k = pre + 1
		} else if k = pre; p.at(k) != '%' {
			if k >= len(p.buf) || scanClass[p.buf[k]]&chURI == 0 || p.buf[k] == '!' || scanClass[p.buf[k]]&chFlow != 0 {
				return p.errAt(pre, "invalid %TAG directive prefix")
			}
		}
		end, err := p.uriEnd(k, false)
		if err != nil {
			return err
		}
		if end == pre || !p.blankOrEnd(end) {
			return p.errAt(pre, "invalid %TAG directive prefix")
		}
		p.handles = append(p.handles, tagHandle{string(handle), string(p.buf[pre:end])})
		i = end
	default:
		// [83] ns-reserved-directive: ignored.
		for i < len(p.buf) && !lineBreak(p.buf[i]) {
			if p.buf[i] == '#' && spaceOrTab(p.buf[i-1]) {
				break
			}
			i++
		}
	}
	p.consumeTo(i)
	if p.skipInline() {
		return p.errAt(p.pos, "unexpected content after directive")
	}
	return nil
}

// skipWhite returns the index after white space starting at index i of b.
func skipWhite(b []byte, i int) int {
	for i < len(b) && spaceOrTab(b[i]) {
		i++
	}
	return i
}

// appendValidUTF8Bytes appends b with invalid UTF-8 replaced by U+FFFD.
func appendValidUTF8Bytes(dst, b []byte) []byte {
	for len(b) > 0 {
		r, n := utf8.DecodeRune(b)
		if r == utf8.RuneError && n == 1 {
			dst = utf8.AppendRune(dst, r)
		} else {
			dst = append(dst, b[:n]...)
		}
		b = b[n:]
	}
	return dst
}
