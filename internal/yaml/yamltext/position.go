// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import "strconv"

// Position is a location in the input of a [Decoder].
//
// The zero Position, whose Line is zero, denotes an unknown location or,
// for [Decoder.TokenPosition], that no token has been read yet.
type Position struct {
	// ByteOffset is the 0-based byte offset in the input. For UTF-16 and
	// UTF-32 input it is an offset in the input converted to UTF-8.
	ByteOffset int64
	// Line is the 1-based line number, or 0 if unknown.
	Line int
	// Column is the 1-based column, counting bytes from the start of the
	// line, or 0 if unknown. A byte order mark at the start of a line is
	// not counted.
	Column int
}

// String formats p as "line:column", or as "offset N" if the line is
// unknown.
func (p Position) String() string {
	var b []byte
	if p.Line > 0 {
		b = strconv.AppendInt(b, int64(p.Line), 10)
		b = append(b, ':')
		b = strconv.AppendInt(b, int64(p.Column), 10)
	} else {
		b = append(b, "offset "...)
		b = strconv.AppendInt(b, p.ByteOffset, 10)
	}
	return string(b)
}

// position converts a textPos to a Position.
func (p textPos) position() Position {
	return Position{ByteOffset: p.off, Line: p.line, Column: p.col}
}

// TokenPosition returns the position of the start of the most recently
// read token, including the properties (tag and anchor) that precede it.
// For example, after reading the value of "a: !!int &n 1", it reports the
// position of "!!int". After [Decoder.ReadValue] or [Decoder.SkipValue] it
// reports the position of the last token of the value. Before the first
// token is read, it returns the zero Position.
//
// A token produced by the expansion of an alias (see [ExpandAliases])
// reports the position of the alias.
func (d *Decoder) TokenPosition() Position {
	return d.s.last.position()
}

// PeekPosition returns the position of the start of the next token,
// including the properties (tag and anchor) that precede it, without
// consuming the token. Tokens produced by the expansion of an alias report
// the position of the alias.
//
// It returns the zero Position if the next token cannot be read, at the
// end of the input or on an error. As with [Decoder.PeekKind], the error is
// sticky.
func (d *Decoder) PeekPosition() Position {
	ev, err := d.s.peekToken()
	if err != nil {
		return Position{}
	}
	return ev.pos.position()
}

// StackPosition returns the position where the collection at the specified
// stack level began: the position of its [KindBeginMapping] or
// [KindBeginSequence] token, including the properties that precede it. The
// level must be a number between 0 and [Decoder.StackDepth], inclusive.
//
// Level 0, the stream of documents, has no collection of its own. For it,
// StackPosition returns the position of the root value (first token) of
// the most recently read document, or the zero Position if no document has
// been read yet.
//
// A collection produced by the expansion of an alias reports the position
// of the alias.
func (d *Decoder) StackPosition(i int) Position {
	if i == 0 && len(d.s.tokens) == 0 {
		return Position{} // a zero Decoder
	}
	return d.s.tokens[i].pos.position()
}

// lastTokenPosition reports the input byte offset and 1-based line and
// column (in bytes) of the start of the most recently read token,
// including any properties (tag and anchor) preceding it.
func (d *Decoder) lastTokenPosition() (offset int64, line, column int) {
	return d.s.last.off, d.s.last.line, d.s.last.col
}

// nextTokenPosition is the position of the next token, as for
// lastTokenPosition, without consuming the token. As with PeekKind, an
// error is sticky. A token replayed by alias expansion reports the
// position of the alias. At the end of the stream it reports the current
// position and io.EOF.
func (d *Decoder) nextTokenPosition() (offset int64, line, column int, err error) {
	ev, err := d.s.peekToken()
	if err == nil {
		return ev.pos.off, ev.pos.line, ev.pos.col, nil
	}
	if se, ok := err.(*SyntacticError); ok {
		return se.ByteOffset, se.Line, se.Column, err
	}
	p := &d.s.p
	pos := p.posAt(min(p.pos, len(p.buf)))
	return pos.off, pos.line, pos.col, err
}
