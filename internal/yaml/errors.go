// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2020 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

package yaml

import (
	"errors"
	"io"
	"reflect"
	"strconv"
	"unicode/utf8"

	"github.com/novabyte/midflight/internal/yaml/internal/yamlopts"
	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// ErrUnknownKey indicates that a YAML mapping key matched no Go struct
// field while unmarshaling with [RejectUnknownKeys]. The YAML pointer of
// the [SemanticError] refers to the unknown key.
//
// For example:
//
//	var v struct{ Name string }
//	err := yaml.Unmarshal([]byte("Name: x\nAge: 3\n"), &v, yaml.RejectUnknownKeys(true))
//	errors.Is(err, yaml.ErrUnknownKey) // true
var ErrUnknownKey = errors.New("unknown mapping key")

// errAmbiguousKey reports that a mapping key matched more than one field
// with case-insensitive matching.
var errAmbiguousKey = errors.New("ambiguous mapping key")

// errorPrefix starts the message of every error of this package.
const errorPrefix = "yaml: "

// nonComparable prevents a struct from being comparable with ==.
type nonComparable [0]func()

// requireKeyedLiterals prevents a struct from being built with an unkeyed
// composite literal.
type requireKeyedLiterals struct{}

// SemanticError describes an error determining the meaning of YAML data as
// Go data or vice-versa.
//
// Its message has the same layout as that of a [yamltext.SyntacticError]:
// the position if known, the description, then the YAML pointer if not
// empty:
//
//	yaml: line 2, column 9: cannot unmarshal YAML string "eighty" into Go int (at "/server/port")
//
// If Err is a [yamltext.SyntacticError], the message shows a single
// position (that of the syntactic error if it has a line) and the deeper
// of the two pointers.
//
// The contents of this error as produced by this package may change over
// time.
type SemanticError struct {
	//lint:ignore U1000 marker field: literals of the struct must be keyed
	requireKeyedLiterals
	//lint:ignore U1000 marker field: the struct is not comparable with ==
	nonComparable

	action string // either "marshal" or "unmarshal"

	// ByteOffset indicates that an error occurred after this byte offset
	// in the input (when unmarshaling) or the output (when marshaling).
	ByteOffset int64
	// Line and Column are the 1-based position of the start of the YAML
	// node that caused the error when unmarshaling. Column counts bytes.
	// They are zero when unknown, which is always the case when
	// marshaling.
	Line, Column int
	// YAMLPointer indicates that an error occurred within this YAML value,
	// in JSON Pointer notation (see RFC 6901).
	YAMLPointer yamltext.Pointer

	// YAMLKind is the YAML kind that could not be handled.
	YAMLKind yamltext.Kind // may be zero if unknown
	// YAMLValue is the YAML string or number that could not be
	// unmarshaled, as a single-line flow scalar: a string is double-quoted
	// (e.g. "eighty") and a number is written as in the input (e.g. 1.5),
	// after its tag if it has one other than !!str. It is not set when
	// marshaling.
	YAMLValue yamltext.Value // may be nil if irrelevant or unknown
	// GoType is the Go type that could not be handled.
	GoType reflect.Type // may be nil if unknown

	// Err is the underlying error.
	Err error // may be nil
}

// Error returns a message describing the error and where it occurred.
func (e *SemanticError) Error() string {
	pos, ptr := e.position()
	b := export.AppendErrorPosition([]byte(errorPrefix), pos)
	b = append(b, "cannot"...)

	var preposition string
	switch e.action {
	case "marshal":
		b = append(b, " marshal"...)
		preposition = " from"
	case "unmarshal":
		b = append(b, " unmarshal"...)
		preposition = " into"
	default:
		b = append(b, " handle"...)
		preposition = " with"
	}

	switch e.YAMLKind {
	case yamltext.KindNull:
		b = append(b, " YAML null"...)
	case yamltext.KindFalse, yamltext.KindTrue:
		b = append(b, " YAML boolean"...)
	case yamltext.KindString:
		b = append(b, " YAML string"...)
	case yamltext.KindNumber:
		b = append(b, " YAML number"...)
	case yamltext.KindBeginMapping, yamltext.KindEndMapping:
		b = append(b, " YAML mapping"...)
	case yamltext.KindBeginSequence, yamltext.KindEndSequence:
		b = append(b, " YAML sequence"...)
	case yamltext.KindAlias:
		b = append(b, " YAML alias"...)
	default:
		if e.action == "" {
			preposition = ""
		}
	}
	if len(e.YAMLValue) > 0 && len(e.YAMLValue) < 100 {
		b = append(b, ' ')
		b = append(b, e.YAMLValue...)
	}

	if e.GoType != nil {
		typeString := e.GoType.String()
		if len(typeString) > 100 {
			typeString = e.GoType.Kind().String()
		}
		b = append(b, preposition...)
		b = append(b, " Go "...)
		b = append(b, typeString...)
	}

	switch serr, _ := e.Err.(*yamltext.SyntacticError); {
	case e.Err == ErrUnknownKey || e.Err == errAmbiguousKey:
		b = append(b, ": "...)
		b = append(b, e.Err.Error()...)
		b = append(b, ' ')
		b = export.AppendQuoteText(b, e.YAMLPointer.LastToken())
	case serr != nil:
		b = append(b, ": "...)
		b = append(b, export.SyntacticErrorMessage(serr)...)
	case e.Err != nil:
		b = append(b, ": "...)
		b = append(b, e.Err.Error()...)
	}
	b = export.AppendErrorPointer(b, ptr)
	return string(b)
}

// position returns the position and pointer that the message of e shows.
// For a wrapped SyntacticError, the position is the syntactic one if it has
// a line or if e has no position at all, and the pointer is the deeper one.
func (e *SemanticError) position() (yamltext.Position, yamltext.Pointer) {
	pos := yamltext.Position{ByteOffset: e.ByteOffset, Line: e.Line, Column: e.Column}
	ptr := e.YAMLPointer
	if serr, ok := e.Err.(*yamltext.SyntacticError); ok {
		if serr.Line > 0 || pos.Line <= 0 && serr.ByteOffset > 0 {
			pos = yamltext.Position{ByteOffset: serr.ByteOffset, Line: serr.Line, Column: serr.Column}
		}
		if ptr.Contains(serr.YAMLPointer) {
			ptr = serr.YAMLPointer
		}
	}
	return pos, ptr
}

// Unwrap returns the underlying error, which may be nil.
func (e *SemanticError) Unwrap() error {
	return e.Err
}

// Position reports where err occurred, if err is or wraps a
// [*SemanticError] or a [*yamltext.SyntacticError] (see [errors.As]). It
// returns the 1-based line and column (in bytes) in the input and the
// pointer to the YAML value, as shown in the error message. The line and
// column are zero if unknown, which is always the case for errors reported
// while marshaling. ok is false, with zero values, if err is not such an
// error.
//
// A SemanticError is preferred to a SyntacticError further down the chain.
// The line of a SyntacticError wrapped directly by the SemanticError is
// reported if it has one, as in the message. Otherwise, if the
// SemanticError has no line, that of any SyntacticError it wraps is
// reported.
func Position(err error) (line, column int, ptr yamltext.Pointer, ok bool) {
	if serr, ok := errors.AsType[*SemanticError](err); ok {
		pos, ptr := serr.position()
		if pos.Line <= 0 {
			if syn, ok := errors.AsType[*yamltext.SyntacticError](serr.Err); ok && syn.Line > 0 {
				pos.Line, pos.Column = syn.Line, syn.Column
			}
		}
		return pos.Line, pos.Column, ptr, true
	}
	if serr, ok := errors.AsType[*yamltext.SyntacticError](err); ok {
		return serr.Line, serr.Column, serr.YAMLPointer, true
	}
	return 0, 0, "", false
}

func isSemanticError(err error) bool {
	_, ok := err.(*SemanticError)
	return ok
}

func isSyntacticError(err error) bool {
	_, ok := err.(*yamltext.SyntacticError)
	return ok
}

// newInvalidFormatError returns an error for an unsupported `format` tag
// option. c is the Encoder or Decoder.
func newInvalidFormatError(c any, t reflect.Type, o *yamlopts.Struct) error {
	err := errors.New("invalid format flag " + strconv.Quote(o.Format))
	switch c := c.(type) {
	case *yamltext.Encoder:
		return newMarshalErrorBefore(c, t, err)
	case *yamltext.Decoder:
		return newUnmarshalErrorBefore(c, t, err)
	}
	return err
}

// newMarshalErrorBefore returns an error located before the next value
// written to enc.
func newMarshalErrorBefore(enc *yamltext.Encoder, t reflect.Type, err error) error {
	return &SemanticError{action: "marshal", GoType: t, Err: err,
		ByteOffset:  enc.OutputOffset(),
		YAMLPointer: nextEncoderPointer(enc)}
}

// nextEncoderPointer returns a pointer to the next value to be written.
func nextEncoderPointer(enc *yamltext.Encoder) yamltext.Pointer {
	depth := enc.StackDepth()
	if depth == 0 {
		return ""
	}
	k, n := enc.StackIndex(depth)
	switch k {
	case yamltext.KindBeginSequence:
		p := enc.StackPointer()
		if n > 0 {
			p = p.Parent()
		}
		return p.AppendToken(strconv.FormatInt(n, 10))
	case yamltext.KindBeginMapping:
		if n%2 == 1 {
			return enc.StackPointer() // after the key; points to the entry
		}
		if n > 0 {
			return enc.StackPointer().Parent()
		}
		return enc.StackPointer()
	}
	return enc.StackPointer()
}

// newUnmarshalErrorAfter returns an error about the most recently read
// token, of kind k.
func newUnmarshalErrorAfter(dec *yamltext.Decoder, t reflect.Type, k yamltext.Kind, err error) error {
	pos := dec.TokenPosition()
	return &SemanticError{action: "unmarshal", GoType: t, Err: toUnexpectedEOF(err),
		ByteOffset: pos.ByteOffset, Line: pos.Line, Column: pos.Column,
		YAMLPointer: dec.StackPointer(),
		YAMLKind:    k}
}

// newUnmarshalErrorAfterWithValue is like newUnmarshalErrorAfter for the
// scalar tok, the most recently read token, and also records a string or
// number in YAMLValue.
func newUnmarshalErrorAfterWithValue(dec *yamltext.Decoder, t reflect.Type, tok yamltext.Token, err error) error {
	serr := newUnmarshalErrorAfter(dec, t, tok.Kind(), err).(*SemanticError)
	if k := tok.Kind(); k == yamltext.KindString || k == yamltext.KindNumber {
		serr.YAMLValue = scalarValue(tok)
	}
	return serr
}

// scalarValue returns the scalar tok as a single-line flow value for
// SemanticError.YAMLValue: double-quoted if it is a string, and without its
// anchor or a tag implied by the style (!!str or the non-specific "!" on a
// string). It returns nil if tok cannot be written.
func scalarValue(tok yamltext.Token) yamltext.Value {
	tok = tok.WithAnchor("")
	if tok.Kind() == yamltext.KindString {
		tok = tok.WithStyle(yamltext.StyleDoubleQuoted)
		if tag := tok.Tag(); tag == yamltext.TagStr || tag == "!" {
			tok = tok.WithTag("")
		}
	}
	enc := export.GetBufferedEncoder(yamltext.FlowStyle(true), yamltext.AllowInvalidUTF8(true))
	defer export.PutBufferedEncoder(enc)
	if err := enc.WriteToken(tok); err != nil {
		return nil
	}
	b := export.EncoderBytes(enc)
	if n := len(b); n > 0 && b[n-1] == '\n' {
		b = b[:n-1]
	}
	return yamltext.Value(b).Clone()
}

// newUnmarshalErrorBefore returns an error about the next value, not yet
// read. It reads the first token of the value to get its position. Since
// semantic errors are fatal, the rest of the value is not consumed.
func newUnmarshalErrorBefore(dec *yamltext.Decoder, t reflect.Type, err error) error {
	if _, rerr := dec.ReadToken(); rerr != nil {
		return rerr
	}
	return newUnmarshalErrorAfter(dec, t, 0, err)
}

// newSemanticErrorWithPosition wraps an error returned by a user marshal
// method or function with the current position, unless the error already
// has one.
func newSemanticErrorWithPosition(c *yamltext.Encoder, t reflect.Type, err error) error {
	serr, _ := err.(*SemanticError)
	if serr == nil {
		serr = &SemanticError{Err: err}
	}
	serr.Err = toUnexpectedEOF(serr.Err)
	if serr.action == "" {
		serr.action = "marshal"
	}
	if serr.ByteOffset == 0 {
		serr.ByteOffset = c.OutputOffset()
	}
	if serr.YAMLPointer == "" {
		serr.YAMLPointer = c.StackPointer()
	}
	if serr.GoType == nil {
		serr.GoType = t
	}
	return serr
}

// valueStart records the state of a Decoder before a user method or
// function unmarshals the next value, so that errors can be reported at
// the start of that value.
type valueStart struct {
	depth  int
	length int64
	pos    yamltext.Position
}

// captureValueStart records the position of the next value of dec. A
// syntax error is ignored here and reported when the value is read.
func captureValueStart(dec *yamltext.Decoder) (vs valueStart) {
	vs.depth, vs.length = decoderPosition(dec)
	vs.pos, _ = export.NextTokenPosition(dec)
	return vs
}

// pointer returns a pointer to the value that started at vs.
func (vs *valueStart) pointer(dec *yamltext.Decoder) yamltext.Pointer {
	if vs.depth == 0 {
		return ""
	}
	depth, length := decoderPosition(dec)
	if depth == vs.depth && length == vs.length {
		// Nothing was read, so the value is the next one.
		p := dec.StackPointer()
		if k, n := dec.StackIndex(depth); k == yamltext.KindBeginSequence {
			if n > 0 {
				p = p.Parent()
			}
			p = p.AppendToken(strconv.FormatInt(n, 10))
		}
		return p
	}
	// The pointer refers to the value, or to a node in it, with one
	// reference token per level, so keep the tokens up to the level of the
	// collection holding the value.
	p := dec.StackPointer()
	i, n := 0, 0
	for i < len(p) {
		if p[i] == '/' {
			if n == vs.depth {
				return p[:i]
			}
			n++
		}
		i++
	}
	return p
}

// newUnmarshalErrorAtStart wraps an error returned by a user unmarshal
// method or function, located at the start of the value, unless the error
// is a SemanticError that already has a position.
func newUnmarshalErrorAtStart(dec *yamltext.Decoder, t reflect.Type, vs *valueStart, err error) error {
	serr, _ := err.(*SemanticError)
	if serr == nil {
		serr = &SemanticError{Err: err}
	}
	serr.Err = toUnexpectedEOF(serr.Err)
	if serr.action == "" {
		serr.action = "unmarshal"
	}
	if serr.Line == 0 {
		serr.ByteOffset, serr.Line, serr.Column = vs.pos.ByteOffset, vs.pos.Line, vs.pos.Column
	}
	if serr.YAMLPointer == "" {
		serr.YAMLPointer = vs.pointer(dec)
	}
	if serr.GoType == nil {
		serr.GoType = t
	}
	return serr
}

// newUnmarshalErrorInCopy returns err, returned while decoding a
// standalone copy (from ReadValue) of the value that started at vs, as an
// error at the start of that value in dec. Positions in the copy mean
// nothing to the caller, so they are replaced, and a pointer within the
// copy is appended to the pointer of the value.
func newUnmarshalErrorInCopy(dec *yamltext.Decoder, t reflect.Type, vs *valueStart, err error) error {
	switch e := err.(type) {
	case *SemanticError:
		e.ByteOffset, e.Line, e.Column = 0, 0, 0
		e.YAMLPointer = vs.pointer(dec) + e.YAMLPointer
	case *yamltext.SyntacticError:
		err = &SemanticError{Err: relocateSyntacticError(e, vs.pointer(dec))}
	}
	return newUnmarshalErrorAtStart(dec, t, vs, err)
}

// relocateSyntacticError returns a copy of e, an error about a standalone
// copy of the value at ptr, with its pointer appended to ptr and without
// its position, which means nothing to the caller.
func relocateSyntacticError(e *yamltext.SyntacticError, ptr yamltext.Pointer) *yamltext.SyntacticError {
	return &yamltext.SyntacticError{YAMLPointer: ptr + e.YAMLPointer, Err: e.Err}
}

// collapseSemanticErrors flattens a SemanticError that directly wraps
// another one (e.g. from a method that calls Unmarshal), joining the YAML
// pointers.
func collapseSemanticErrors(err error) error {
	if serr1, ok := err.(*SemanticError); ok {
		if serr2, ok := serr1.Err.(*SemanticError); ok {
			serr2.YAMLPointer = serr1.YAMLPointer + serr2.YAMLPointer
			serr2.ByteOffset = serr1.ByteOffset
			serr2.Line, serr2.Column = serr1.Line, serr1.Column
			*serr1 = *serr2
		}
	}
	return err
}

// wrapErrUnsupported replaces an error matching errors.ErrUnsupported,
// returned by a user function or method (described by what) that cannot
// fall through, with an error saying so.
func wrapErrUnsupported(err error, what string) error {
	if errors.Is(err, errors.ErrUnsupported) {
		return errors.New(what + " may not return errors.ErrUnsupported")
	}
	return err
}

// maxErrorTextLen is the length beyond which shortenError shortens the
// message of an error from another package that quotes input text in
// full, such as one from time.ParseDuration.
const maxErrorTextLen = 150

// shortError is an error whose message is that of err with its middle
// elided.
type shortError struct {
	msg string
	err error
}

func (e *shortError) Error() string { return e.msg }
func (e *shortError) Unwrap() error { return e.err }

// shortenError returns err if its message is at most maxErrorTextLen
// bytes long. Otherwise it returns an error wrapping err whose message
// keeps about the first 90 and the last 60 bytes, with "…" in between,
// cut between characters. It bounds the messages of errors from other
// packages that quote input text, which may be long.
func shortenError(err error) error {
	msg := err.Error()
	if len(msg) <= maxErrorTextLen {
		return err
	}
	i, j := 90, len(msg)-60
	for i > 0 && !utf8.RuneStart(msg[i]) {
		i--
	}
	for j < len(msg) && !utf8.RuneStart(msg[j]) {
		j++
	}
	return &shortError{msg: msg[:i] + "…" + msg[j:], err: err}
}

// toUnexpectedEOF returns io.ErrUnexpectedEOF for io.EOF, which within a
// value means truncated input, and err otherwise.
func toUnexpectedEOF(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}
