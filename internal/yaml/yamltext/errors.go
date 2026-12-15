// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2020 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

package yamltext

import (
	"errors"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Errors of the Decoder and Encoder that callers may match with [errors.Is].
var (
	// ErrDuplicateKey indicates that a mapping contains a duplicate key.
	// Scalar keys are compared by their kind and canonical value under the
	// core schema (e.g. 1 and 0x1 are duplicates, "1" and 1 are not).
	ErrDuplicateKey = errors.New("duplicate mapping key")

	// ErrNonStringKey indicates that a mapping key is not a string where a
	// string is required. Only higher-level packages such as yaml report
	// it, not this package.
	ErrNonStringKey = errors.New("mapping key must be a string")

	// ErrDepthLimit indicates that a collection is nested more deeply than
	// the limit of [WithDepthLimit] (or its default), when decoding or
	// encoding.
	ErrDepthLimit = errors.New("exceeded max depth")

	// ErrByteLimit indicates that a document is longer than the limit set
	// by [WithByteLimit], when decoding or encoding.
	ErrByteLimit = errors.New("exceeded byte limit")

	// ErrAliasLimit indicates that expanding aliases while decoding (see
	// [ExpandAliases]) produced too many tokens or too much text, as a
	// "billion laughs" input does. The expansion exceeded a budget relative
	// to the size of the input or, in a document, the cap of 1<<20
	// (1,048,576) replayed tokens or the byte limit of [WithAliasLimit].
	ErrAliasLimit = errors.New("alias expansion exceeds the limit")
)

// errorPrefix is the prefix of all error messages produced by this package
// and by package yaml.
const errorPrefix = "yaml: "

// maxPointerLen is the length beyond which a pointer is shortened in error
// messages.
const maxPointerLen = 100

// maxQuotedLen is the length beyond which text from the input, such as a
// key, a value or an alias name, is shortened when quoted in an error
// message.
const maxQuotedLen = 100

// SyntacticError is a description of a syntactic error that occurred while
// encoding or decoding YAML according to the YAML 1.2.2 specification.
//
// The message starts with the position: "line L, column C" if Line is
// known, or else "offset N" if ByteOffset is not zero. A non-empty
// YAMLPointer follows the message:
//
//	yaml: line 3, column 1: invalid indentation or unexpected content (at "/a")
//
// The contents of this error as produced by this package may change over time.
type SyntacticError struct {
	//lint:ignore U1000 marker field: literals of the struct must be keyed
	requireKeyedLiterals
	//lint:ignore U1000 marker field: the struct is not comparable with ==
	nonComparable

	// ByteOffset indicates that an error occurred at or after this byte
	// offset in the input (when decoding) or output (when encoding).
	ByteOffset int64
	// Line and Column indicate the 1-based position of the error within the
	// input, where Column counts bytes from the start of the line.
	// They are zero if the position is unknown (e.g. when encoding).
	Line, Column int
	// YAMLPointer indicates that an error occurred within this YAML value
	// as indicated using the JSON Pointer notation (see RFC 6901).
	YAMLPointer Pointer

	// Err is the underlying error.
	Err error
}

// Error returns a message describing the error and where it occurred.
func (e *SyntacticError) Error() string {
	b := appendErrorPosition([]byte(errorPrefix), e.position())
	b = append(b, e.message()...)
	b = appendErrorPointer(b, e.YAMLPointer)
	return string(b)
}

// position returns the position of e.
func (e *SyntacticError) position() Position {
	return Position{ByteOffset: e.ByteOffset, Line: e.Line, Column: e.Column}
}

// message returns the description of e without its position or pointer.
func (e *SyntacticError) message() string {
	if e.Err == nil {
		return "syntax error"
	}
	return e.Err.Error()
}

// appendErrorPosition appends the position at the start of an error
// message: "line L, column C: " if the line is known, or else "offset N: "
// if the offset is not zero, or else nothing.
func appendErrorPosition(b []byte, p Position) []byte {
	switch {
	case p.Line > 0:
		b = append(b, "line "...)
		b = strconv.AppendInt(b, int64(p.Line), 10)
		b = append(b, ", column "...)
		b = strconv.AppendInt(b, int64(p.Column), 10)
		b = append(b, ": "...)
	case p.ByteOffset > 0:
		b = append(b, "offset "...)
		b = strconv.AppendInt(b, p.ByteOffset, 10)
		b = append(b, ": "...)
	}
	return b
}

// appendErrorPointer appends ` (at "<pointer>")` at the end of an error
// message if p is not empty, eliding the middle of a long pointer.
func appendErrorPointer(b []byte, p Pointer) []byte {
	if p == "" {
		return b
	}
	b = append(b, " (at "...)
	b = strconv.AppendQuote(b, truncatePointer(string(p), maxPointerLen))
	return append(b, ')')
}

// truncatePointer shortens a pointer longer than about n bytes by eliding
// its middle, keeping whole reference tokens where possible: the elided
// tokens are shown as a single "…" token, as in "/a/b/…/y/z".
func truncatePointer(s string, n int) string {
	if len(s) <= n {
		return s
	}
	i, j := n/2, len(s)-n/2
	if k := strings.LastIndexByte(s[:i], '/'); k > 0 {
		i = k
	}
	if k := strings.IndexByte(s[j:], '/'); k >= 0 {
		j += k
	}
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	for j < len(s) && !utf8.RuneStart(s[j]) {
		j++
	}
	if s[i] == '/' && j < len(s) && s[j] == '/' {
		return s[:i] + "/…" + s[j:]
	}
	return s[:i] + "…" + s[j:]
}

// appendQuoteText appends s to b quoted as by [strconv.Quote], for an error
// message. If the quoted text is longer than maxQuotedLen bytes, it keeps
// about maxQuotedLen/2 bytes at each end and elides the middle with "…",
// so a message stays short whatever the input. The cuts fall between
// characters, never within an escape sequence.
func appendQuoteText(b []byte, s string) []byte {
	var buf [16]byte
	width := func(c string) int { return len(strconv.AppendQuote(buf[:0], c)) - 2 }
	n := 0
	for i := 0; i < len(s); {
		_, size := utf8.DecodeRuneInString(s[i:])
		if n += width(s[i : i+size]); n > maxQuotedLen {
			break
		}
		i += size
	}
	if n <= maxQuotedLen {
		return strconv.AppendQuote(b, s)
	}
	i, j := 0, len(s)
	for n = 0; ; {
		_, size := utf8.DecodeRuneInString(s[i:])
		if n += width(s[i : i+size]); n > maxQuotedLen/2 {
			break
		}
		i += size
	}
	for n = 0; ; {
		_, size := utf8.DecodeLastRuneInString(s[:j])
		if n += width(s[j-size : j]); n > maxQuotedLen/2 {
			break
		}
		j -= size
	}
	j = max(i, j) // in case invalid UTF-8 decodes differently backwards
	b = strconv.AppendQuote(b, s[:i])
	b = append(b[:len(b)-1], "…"...)
	k := len(b)
	b = strconv.AppendQuote(b, s[j:])
	return append(b[:k], b[k+1:]...)
}

// quoteText returns s quoted for an error message (see appendQuoteText).
func quoteText(s string) string {
	return string(appendQuoteText(nil, s))
}

// wrappedError is an error with its own message that matches a sentinel
// error, such as [io.ErrUnexpectedEOF] or [ErrByteLimit], according to
// [errors.Is].
type wrappedError struct {
	msg string
	err error
}

func (e *wrappedError) Error() string { return e.msg }
func (e *wrappedError) Unwrap() error { return e.err }

// errInputEnd returns the error for input that ends inside the
// construct described by what (e.g. "flow collection").
func errInputEnd(what string) error {
	return &wrappedError{msg: "unexpected end of input in " + what, err: io.ErrUnexpectedEOF}
}

// Unwrap returns the underlying error.
func (e *SyntacticError) Unwrap() error {
	return e.Err
}

// newDecodeError returns the SyntacticError for err raised by the Decoder
// at the input position at. Every syntax error of the Decoder is built
// here, so that each has a byte offset, line and column.
// decoderState.wrapError adds the pointer.
func newDecodeError(at textPos, err error) *SyntacticError {
	return &SyntacticError{ByteOffset: at.off, Line: at.line, Column: at.col, Err: err}
}

// newSyntacticError constructs a SyntacticError.
// It returns err unchanged if it is nil, io.EOF or already a SyntacticError.
func newSyntacticError(offset int64, line, column int, ptr Pointer, err error) error {
	if err == nil || err == io.EOF {
		return err
	}
	if _, ok := err.(*SyntacticError); ok {
		return err
	}
	return &SyntacticError{ByteOffset: offset, Line: line, Column: column, YAMLPointer: ptr, Err: err}
}
