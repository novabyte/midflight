// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"unicode/utf16"
	"unicode/utf8"
)

// This file is the input layer of the Decoder. It buffers the input (a
// byte slice, or a sliding window over an io.Reader), detects the character
// encoding, validates characters, tracks positions and skips white space,
// comments and line breaks.
//
// Invariants of input that the scanner and parser rely on:
//
//   - The line containing buf[pos] is buffered in full with its line break
//     (both bytes of a CRLF pair), or up to the end of input. Code that
//     moves past a line break must call nextLine, which restores this
//     invariant for the next line.
//   - Indexes into buf stay valid for a whole parser step. The buffer only
//     grows (by appending) during a step. It is compacted only before the
//     parser fills its queue of events, because events hold slices of it.

// errInputLimit is reported when the input exceeds the byte limit.
var errInputLimit error = &wrappedError{msg: "input exceeds the configured byte limit", err: ErrByteLimit}

// minReadSize is the minimum amount of free space used for a read.
const minReadSize = 4 << 10

// maxConsecutiveEmptyReads is the number of consecutive reads returning no
// data and no error after which reading fails with [io.ErrNoProgress],
// as in package bufio.
const maxConsecutiveEmptyReads = 100

// input is the buffered view of the input stream.
type input struct {
	buf  []byte    // buffered input; the input itself for byte slice input
	pos  int       // index in buf of the next unread byte
	base int64     // stream offset of buf[0]
	rd   io.Reader // nil once all input is buffered
	own  []byte    // buffer owned by the parser for reader input, retained across resets

	owned bool // whether buf is own (and may be compacted)

	rdErr error // sticky error from rd other than io.EOF

	// Byte limit. Input beyond limitEnd is held back: buf ends at limitEnd,
	// and the hidden bytes stay after it in the backing array of buf until
	// the limit restarts with the next document.
	limit     int64     // byte limit per document or zero
	limitEnd  int64     // stream offset at which the current document reaches the limit
	hidden    int       // number of input bytes held back in buf[len(buf):len(buf)+hidden]
	held      io.Reader // reader set aside while input is held back
	heldErr   error     // error returned by the last read from held
	cut       bool      // whether the input was truncated to the limit for good
	overLimit bool      // whether input exists beyond the end of buf (hidden > 0 or cut)
	limitHit  bool      // whether the parser needed input beyond the byte limit
	searched  int       // index up to which buf has no line break (reader input only)

	line      int // 1-based line number of the line containing pos
	lineStart int // index in buf of the start of the line containing pos

	indentLine int // line whose indentation is cached in indent
	indent     int // number of leading spaces of line indentLine

	checked      int    // index up to which characters are known to be valid
	quoteStart   int    // start of a quoted scalar read in the current step
	quoteEnd     int    // end of a quoted scalar read in the current step
	allowInvalid bool   // whether invalid UTF-8 is accepted (and replaced)
	sawInvalid   bool   // whether invalid UTF-8 has been seen
	encoding     string // "UTF-16" or "UTF-32" if the input was transcoded
}

// resetInput prepares the input to read from b (if r is nil) or from r.
func (in *input) resetInput(b []byte, r io.Reader, limit int64, allowInvalid bool) {
	own := in.own
	if cap(own) > maxRetainedBufferSize {
		own = nil
	}
	*in = input{own: own[:0], limit: limit, limitEnd: limit, allowInvalid: allowInvalid, line: 1}
	if bb, ok := r.(*bytes.Buffer); ok {
		b, r = bb.Next(bb.Len()), nil
	}
	if r == nil {
		in.buf = b
		in.detectEncoding()
		in.applyLimit()
		in.ensureLine(0)
		return
	}
	in.rd = r
	in.buf = in.own
	in.owned = true
	for len(in.buf) < 4 && in.rd != nil {
		in.fill()
	}
	in.detectEncoding()
	in.ensureLine(0)
}

// applyLimit holds back the part of fully buffered input (including any
// input already held back) beyond the byte limit of the current document.
func (in *input) applyLimit() {
	whole := in.buf[:len(in.buf)+in.hidden]
	keep := len(whole)
	if in.limit > 0 && in.base+int64(keep) > in.limitEnd {
		keep = int(in.limitEnd - in.base)
	}
	in.buf, in.hidden = whole[:keep], len(whole)-keep
	in.overLimit = in.hidden > 0 || in.cut
}

// restartLimit restarts the count of the byte limit at stream offset off,
// where a new document begins. It reports whether the end of the limit
// moved. Input held back by the previous limit becomes available up to the
// new one. Once the parser has needed input beyond the limit (an error),
// the limit no longer moves.
func (in *input) restartLimit(off int64) bool {
	end := off + in.limit
	if in.limit <= 0 || end <= in.limitEnd || in.limitHit {
		return false
	}
	in.limitEnd = end
	if in.held == nil {
		in.applyLimit()
		return true
	}
	in.buf = in.buf[:len(in.buf)+in.hidden]
	in.hidden = 0
	in.rd, in.held = in.held, nil
	err := in.heldErr
	in.heldErr = nil
	in.afterRead(err)
	return true
}

// markerAt returns the index of a document marker ("---" or "...") at the
// start of the line at index i, after an optional byte order mark, or -1.
// It also examines the bytes held back, because the byte limit may cut the
// line short. A marker line ends any document before it, so the count of
// the limit may restart there.
func (in *input) markerAt(i int) int {
	b := in.buf[i : len(in.buf)+in.hidden]
	if len(b) >= 3 && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF {
		b, i = b[3:], i+3
	}
	switch {
	case len(b) < 3 || (b[0] != '-' && b[0] != '.') || b[1] != b[0] || b[2] != b[0]:
	case len(b) > 3 && blankOrBreak(b[3]):
		return i
	case len(b) == 3 && !in.cut && (in.held == nil || in.heldErr != nil):
		return i // at the end of input
	}
	return -1
}

// Bytes that detectEncoding writes in place of input it cannot transcode.
// Neither occurs in UTF-8, so validate reports them, or replaces them like
// invalid UTF-8 if that is allowed.
const (
	invalidUnit   = 0xFF // an invalid code point or unpaired surrogate
	truncatedUnit = 0xFE // a truncated code unit at the end of the input
)

// detectEncoding detects UTF-16 and UTF-32 input by the byte order mark or
// the pattern of null bytes (spec section 5.2) and transcodes it to UTF-8.
// Transcoding reads the complete input.
func (in *input) detectEncoding() {
	b := in.buf
	var unit int
	var big bool
	switch {
	case len(b) >= 4 && b[0] == 0 && b[1] == 0 && b[2] == 0xFE && b[3] == 0xFF,
		len(b) >= 4 && b[0] == 0 && b[1] == 0 && b[2] == 0 && b[3] != 0:
		unit, big = 4, true
	case len(b) >= 4 && b[0] == 0xFF && b[1] == 0xFE && b[2] == 0 && b[3] == 0,
		len(b) >= 4 && b[0] != 0 && b[1] == 0 && b[2] == 0 && b[3] == 0:
		unit, big = 4, false
	case len(b) >= 2 && b[0] == 0xFE && b[1] == 0xFF,
		len(b) >= 2 && b[0] == 0 && b[1] != 0:
		unit, big = 2, true
	case len(b) >= 2 && b[0] == 0xFF && b[1] == 0xFE,
		len(b) >= 2 && b[0] != 0 && b[1] == 0:
		unit, big = 2, false
	default:
		return
	}
	if in.owned {
		for in.rd != nil {
			in.fill()
		}
		if in.rdErr != nil {
			return
		}
		// Transcoding needs the complete input, so the byte limit of the
		// first document applies to all of it.
		b = in.buf
		in.cut = in.overLimit
		in.hidden, in.held, in.heldErr = 0, nil, nil
	}
	var order binary.ByteOrder = binary.LittleEndian
	if big {
		order = binary.BigEndian
	}
	out := make([]byte, 0, len(b)+len(b)/2)
	switch unit {
	case 2:
		in.encoding = "UTF-16"
		for i := 0; i+1 < len(b); i += 2 {
			r := rune(order.Uint16(b[i:]))
			if utf16.IsSurrogate(r) {
				dec := utf8.RuneError
				if i+3 < len(b) {
					dec = utf16.DecodeRune(r, rune(order.Uint16(b[i+2:])))
				}
				if dec == utf8.RuneError {
					out = append(out, invalidUnit)
					continue
				}
				r = dec
				i += 2
			}
			out = utf8.AppendRune(out, r)
		}
	case 4:
		in.encoding = "UTF-32"
		for i := 0; i+3 < len(b); i += 4 {
			if r := rune(order.Uint32(b[i:])); utf8.ValidRune(r) {
				out = utf8.AppendRune(out, r)
			} else {
				out = append(out, invalidUnit)
			}
		}
	}
	if len(b)%unit != 0 {
		out = append(out, truncatedUnit)
	}
	in.buf = out
	in.rd = nil
	in.owned = false
	in.applyLimit()
}

// fill reads more data from the reader, growing the buffer if it is full.
// Existing indexes into buf remain valid.
func (in *input) fill() {
	if in.rd == nil {
		return
	}
	in.afterRead(in.read())
}

// read reads more data from the reader into buf, growing it if it is full.
// Nothing may be held back.
func (in *input) read() error {
	if cap(in.buf)-len(in.buf) < minReadSize/2 {
		nb := make([]byte, len(in.buf), max(2*cap(in.buf), len(in.buf)+minReadSize))
		copy(nb, in.buf)
		in.buf = nb
		in.own = nb
	}
	done := false
	defer func() {
		if !done {
			// The reader panicked and may keep the free space of buf it
			// was given: never read into buf again or reuse it after a
			// reset of the Decoder.
			in.buf = bytes.Clone(in.buf)
			in.own = in.buf
		}
	}()
	var n int
	var err error
	for empty := 0; n == 0 && err == nil; empty++ {
		if empty == maxConsecutiveEmptyReads {
			err = io.ErrNoProgress
			break
		}
		n, err = in.rd.Read(in.buf[len(in.buf):cap(in.buf)])
	}
	done = true
	in.buf = in.buf[:len(in.buf)+n]
	return err
}

// afterRead handles the result err of a read. Input beyond the byte limit
// is held back, together with the reader and err.
func (in *input) afterRead(err error) {
	if in.limit > 0 && in.base+int64(len(in.buf)) > in.limitEnd {
		keep := int(in.limitEnd - in.base)
		// Hold back enough for markerAt to recognize a document marker
		// after a byte order mark at the limit.
		for err == nil && len(in.buf)-keep < 7 {
			err = in.read()
		}
		in.buf, in.hidden = in.buf[:keep], len(in.buf)-keep
		in.held, in.heldErr, in.rd = in.rd, err, nil
		in.overLimit = true
		return
	}
	in.overLimit = false
	switch {
	case err == io.EOF:
		in.rd = nil
	case err != nil:
		in.rdErr = err
		in.rd = nil
	}
}

// ensureLine ensures that the line starting at index i is fully buffered.
func (in *input) ensureLine(i int) {
	if in.rd == nil {
		if in.overLimit && indexBreak(in.buf[i:]) < 0 {
			in.cutLine(i)
		}
		return
	}
	for {
		j := max(i, in.searched)
		if k := indexBreak(in.buf[j:]); k >= 0 {
			// A CR at the end of the buffer may be followed by a LF.
			if in.buf[j+k] == '\n' || j+k+1 < len(in.buf) {
				return
			}
		}
		in.searched = len(in.buf)
		if in.rd == nil {
			if in.overLimit {
				in.cutLine(i)
			}
			return
		}
		in.fill()
	}
}

// cutLine handles a line starting at index i that the byte limit cuts
// short. It records that the parser needs input beyond the limit, unless
// the line starts the next document, where the count of the limit
// restarts.
func (in *input) cutLine(i int) {
	if m := in.markerAt(i); m >= 0 && in.restartLimit(in.offset(m)) {
		in.ensureLine(i)
		return
	}
	in.limitHit = true
}

// indexBreak returns the index of the first line break in b, or -1.
func indexBreak(b []byte) int {
	n := bytes.IndexByte(b, '\n')
	if n < 0 {
		n = len(b)
	}
	if r := bytes.IndexByte(b[:n], '\r'); r >= 0 {
		return r
	}
	if n == len(b) {
		return -1
	}
	return n
}

// compact discards the input before the current line if that frees at
// least half of the buffer. The buffer must be owned (reader input) and the
// parser's queue of events empty.
func (in *input) compact() {
	if n := in.lineStart; n >= len(in.buf)/2 && n >= minReadSize {
		in.discard(n)
	}
}

// discard discards the first n bytes of the buffer and moves the input
// held back after it. It is kept out of line so that compact, called for
// every batch of events, is inlined.
//
//go:noinline
func (in *input) discard(n int) {
	whole := in.buf[:len(in.buf)+in.hidden]
	copy(whole, whole[n:])
	in.buf = whole[:len(in.buf)-n]
	in.own = in.buf
	in.base += int64(n)
	in.pos -= n
	in.lineStart -= n
	in.checked -= n
	in.searched = max(in.searched-n, 0)
}

// offset returns the stream offset of index i.
func (in *input) offset(i int) int64 { return in.base + int64(i) }

// position returns the 1-based line and column of index i, which must not
// precede the start of the buffer.
func (in *input) position(i int) (line, col int) {
	if i >= in.lineStart {
		return in.line, i - in.lineStart + 1
	}
	line = in.line - countBreaks(in.buf[i:in.lineStart])
	start := 0
	if k := bytes.LastIndexAny(in.buf[:i], "\r\n"); k >= 0 {
		start = k + 1
	}
	return line, i - start + 1
}

// countBreaks counts the line breaks in b, treating CRLF as one break.
func countBreaks(b []byte) int {
	return bytes.Count(b, []byte{'\n'}) + bytes.Count(b, []byte{'\r'}) - bytes.Count(b, []byte("\r\n"))
}

// nextLine moves past the line break at index i, records the start of the
// new line and returns its index.
func (in *input) nextLine(i int) int {
	if in.buf[i] == '\r' && i+1 < len(in.buf) && in.buf[i+1] == '\n' {
		i++
	}
	i++
	in.line++
	in.lineStart = i
	in.ensureLine(i)
	return i
}

// mark is a saved scanner position.
type mark struct{ pos, line, lineStart int }

func (in *input) mark() mark { return mark{in.pos, in.line, in.lineStart} }

func (in *input) restore(m mark) { in.pos, in.line, in.lineStart = m.pos, m.line, m.lineStart }

// at returns the byte at index i, or 0 at the end of the input. validate
// rejects NUL bytes; callers that must tell one apart check i < len(buf).
func (in *input) at(i int) byte {
	if i < len(in.buf) {
		return in.buf[i]
	}
	return 0
}

// blankOrEnd reports whether index i holds white space, a line break or
// the end of input.
func (in *input) blankOrEnd(i int) bool {
	return i >= len(in.buf) || blankOrBreak(in.buf[i])
}

// atDocMarker reports whether index i is at the start of a line holding a
// document marker ("---" or "...") followed by white space or a line break,
// as defined by [206] c-forbidden. The marker may be preceded by a byte
// order mark, which may start any document (5.2, [211] l-yaml-stream).
func (in *input) atDocMarker(i int) bool {
	if i != in.lineStart || i+3 > len(in.buf) {
		return false
	}
	c := in.buf[i]
	if c == 0xEF && in.bomAt(i) {
		if i += 3; i+3 > len(in.buf) {
			return false
		}
		c = in.buf[i]
	}
	return (c == '-' || c == '.') && in.buf[i+1] == c && in.buf[i+2] == c && in.blankOrEnd(i+3)
}

// bomAt reports whether index i holds a [3] c-byte-order-mark.
func (in *input) bomAt(i int) bool {
	return i >= 0 && i+3 <= len(in.buf) && in.buf[i] == 0xEF && in.buf[i+1] == 0xBB && in.buf[i+2] == 0xBF
}

// lineIndent returns the number of leading spaces of the current line.
func (in *input) lineIndent() int {
	if in.indentLine == in.line {
		return in.indent
	}
	return in.countIndent()
}

// countIndent caches and returns the number of leading spaces of the
// current line.
func (in *input) countIndent() int {
	in.indentLine, in.indent = in.line, skipSpaces(in.buf, in.lineStart)-in.lineStart
	return in.indent
}

// skipInline skips white space and a comment on the current line.
// It reports whether content follows on the line (at pos).
func (in *input) skipInline() bool {
	i := in.pos
	for i < len(in.buf) && spaceOrTab(in.buf[i]) {
		i++
	}
	if i < len(in.buf) && in.buf[i] == '#' && (i == in.lineStart || spaceOrTab(in.buf[i-1])) {
		i = lineEnd(in.buf, i)
	}
	in.pos = i
	return i < len(in.buf) && !lineBreak(in.buf[i])
}

// skipSpace skips white space, comments and line breaks up to the next
// content or the end of input.
func (in *input) skipSpace() {
	if i := in.pos; i < len(in.buf) && scanClass[in.buf[i]]&(chWhite|chBreak) == 0 && in.buf[i] != '#' {
		return // already at content, the common case
	}
	for !in.skipInline() && in.pos < len(in.buf) {
		in.pos = in.nextLine(in.pos)
	}
}

// validate checks that buf[:end] holds valid characters and returns the
// index of an invalid one with its error. Valid characters are well-formed
// UTF-8 (unless invalid UTF-8 is allowed) and [1] c-printable other than
// the byte order mark ([27] nb-char). The exception is a quoted scalar,
// buf[quoteStart:quoteEnd], which may hold any [2] nb-json character or
// line break, the byte order mark included (5.2), for JSON compatibility.
// The parser skips the byte order marks allowed before a document and
// marks them as checked.
//
// The check scans ahead of end up to the first character that is not
// obviously valid, so a call usually costs little more than a comparison.
func (in *input) validate(end int) (int, error) {
	for in.checked < end {
		i := scanPrintable(in.buf, in.checked)
		in.checked = i
		if i >= end {
			break
		}
		c := in.buf[i]
		r, n := rune(c), 1
		if c >= utf8.RuneSelf {
			r, n = utf8.DecodeRune(in.buf[i:])
		}
		switch {
		case r == utf8.RuneError && n == 1:
			if !in.allowInvalid {
				return i, in.invalidError(c)
			}
			in.sawInvalid = true
		case r < 0x20:
			return i, errors.New("invalid control character " + hexByte(c))
		case i < in.quoteStart || i >= in.quoteEnd:
			// [1] c-printable excludes these, while [2] nb-json allows them.
			if r == 0xFEFF {
				return i, errors.New("byte order mark not at the start of a document")
			}
			if r < utf8.RuneSelf {
				return i, errors.New("invalid character " + hexByte(c))
			}
			return i, fmt.Errorf("invalid character %U", r)
		}
		in.checked = i + n
	}
	return 0, nil
}

// scanPrintable returns the index of the first character of b at or after
// i that is not a printable character other than the byte order mark, tab,
// line feed or carriage return, or len(b). Incomplete or invalid UTF-8 is
// not printable.
func scanPrintable(b []byte, i int) int {
	lfs, low7, spaces := printConsts[0], printConsts[1], printConsts[2]
	for i < len(b) {
		// Eight bytes at a time: after turning line feeds into printable
		// bytes, no byte may be below 0x20, equal to 0x7F or above it.
		s := b[i:]
		for len(s) >= 8 {
			x := binary.LittleEndian.Uint64(s)
			t := x ^ lfs
			lf := ^((t&low7 + low7) | t | low7) // 0x80 in bytes equal to '\n'
			x |= lf >> 2                        // '\n' | 0x20 is printable
			if (x|(x-spaces)|(x+lsbs))&msbs != 0 {
				break
			}
			s = s[8:]
		}
		if i = len(b) - len(s); i >= len(b) {
			break
		}
		c := b[i]
		if 0x20 <= c && c < 0x7F || c == '\n' || c == '\t' || c == '\r' {
			i++
			continue
		}
		if c < utf8.RuneSelf {
			return i
		}
		r, n := utf8.DecodeRune(b[i:])
		if r == utf8.RuneError && n == 1 || r <= 0x9F && r != 0x85 || r == 0xFFFE || r == 0xFFFF || r == 0xFEFF {
			return i
		}
		i += n
	}
	return i
}

var printConsts = [...]uint64{'\n' * lsbs, 0x7F * lsbs, 0x20 * lsbs}

// invalidError returns the error for the invalid UTF-8 byte c.
func (in *input) invalidError(c byte) error {
	switch {
	case in.encoding == "":
		return errors.New("invalid UTF-8")
	case c == truncatedUnit:
		return errors.New("truncated " + in.encoding + " input")
	case in.encoding == "UTF-16":
		return errors.New("invalid UTF-16 (unpaired surrogate)")
	}
	return errors.New("invalid " + in.encoding + " code point")
}

func hexByte(c byte) string {
	const hex = "0123456789ABCDEF"
	return string([]byte{'0', 'x', hex[c>>4], hex[c&15]})
}

// The SWAR scans (eight bytes at a time) load eight bytes in little-endian
// order and compute a word with the high bit set in each byte that matches.
// (x - n*lsbs) &^ x flags the bytes of x below n, so the bytes of x^k below
// 1 are those of x equal to k. The borrow may also flag bytes after a
// match, but the lowest flagged byte is always a match. The bytes at the
// end of the slice that do not fill a word are scanned one at a time, so a
// scan never reads beyond the slice. Constants other than lsbs and msbs are
// loaded from memory once, so that they stay in registers instead of being
// rebuilt in every iteration.
const (
	lsbs = 0x0101010101010101
	msbs = 0x8080808080808080
)

// skipSpaces returns the index after the spaces starting at index i of b.
func skipSpaces(b []byte, i int) int {
	for i+8 <= len(b) {
		if x := binary.LittleEndian.Uint64(b[i:]) ^ (' ' * lsbs); x != 0 {
			return i + bits.TrailingZeros64(x)>>3
		}
		i += 8
	}
	for i < len(b) && b[i] == ' ' {
		i++
	}
	return i
}

// lineEnd returns the index of the first line break at or after index i
// of b, or len(b).
func lineEnd(b []byte, i int) int {
	s := b[i:]
	lfs, crs := breakConsts[0], breakConsts[1]
	for len(s) >= 8 {
		x := binary.LittleEndian.Uint64(s)
		c := x ^ lfs
		m := (c - lsbs) &^ c
		c = x ^ crs
		m |= (c - lsbs) &^ c
		if m &= msbs; m != 0 {
			return len(b) - len(s) + bits.TrailingZeros64(m)>>3
		}
		s = s[8:]
	}
	for j, c := range s {
		if lineBreak(c) {
			return len(b) - len(s) + j
		}
	}
	return len(b)
}

// quotedRun returns the index of the first byte at or after index i of b
// that is q, esc or a line break, or len(b).
func quotedRun(b []byte, i int, q, esc byte) int {
	s := b[i:]
	qs, escs := uint64(q)*lsbs, uint64(esc)*lsbs
	lfs, crs := breakConsts[0], breakConsts[1]
	for len(s) >= 8 {
		x := binary.LittleEndian.Uint64(s)
		c := x ^ qs
		m := (c - lsbs) &^ c
		c = x ^ escs
		m |= (c - lsbs) &^ c
		c = x ^ lfs
		m |= (c - lsbs) &^ c
		c = x ^ crs
		m |= (c - lsbs) &^ c
		if m &= msbs; m != 0 {
			return len(b) - len(s) + bits.TrailingZeros64(m)>>3
		}
		s = s[8:]
	}
	for j, c := range s {
		if c == q || c == esc || lineBreak(c) {
			return len(b) - len(s) + j
		}
	}
	return len(b)
}

var breakConsts = [...]uint64{'\n' * lsbs, '\r' * lsbs}

// Character classes of the YAML grammar for single bytes.
const (
	chWhite     = 1 << iota // [33] s-white
	chBreak                 // [26] b-char
	chFlow                  // [23] c-flow-indicator
	chIndicator             // [22] c-indicator
	chWord                  // [38] ns-word-char
	chURI                   // [39] ns-uri-char other than a percent escape
	chColon                 // ':'
)

var scanClass = func() (t [256]uint8) {
	t[' '], t['\t'] = chWhite, chWhite
	t['\n'], t['\r'] = chBreak, chBreak
	for _, c := range []byte(",[]{}") {
		t[c] |= chFlow
	}
	for _, c := range []byte("-?:,[]{}#&*!|>'\"%@`") {
		t[c] |= chIndicator
	}
	for c := range 256 {
		if '0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || c == '-' {
			t[c] |= chWord | chURI
		}
	}
	for _, c := range []byte("#;/?:@&=+$,_.!~*'()[]") {
		t[c] |= chURI
	}
	t[':'] |= chColon
	return t
}()

func spaceOrTab(c byte) bool   { return scanClass[c]&chWhite != 0 }
func lineBreak(c byte) bool    { return scanClass[c]&chBreak != 0 }
func blankOrBreak(c byte) bool { return scanClass[c]&(chWhite|chBreak) != 0 }
