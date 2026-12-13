// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2020 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

package yamltext

import (
	"bytes"
	"errors"
	"math"
	"sync"

	"github.com/novabyte/midflight/internal/yaml/internal/yamlflags"
	"github.com/novabyte/midflight/internal/yaml/internal/yamlopts"
)

// Value represents a single raw YAML value, which may be one of the
// following:
//   - a scalar (null, false, true, string or number)
//   - an entire mapping
//   - an entire sequence
//
// A Value is a standalone YAML document (without document markers or
// directives) holding exactly one node, so it can be decoded independently
// of the stream it was read from. It may contain anchors and aliases if
// every alias refers to an anchor within the value ([Value.IsValid] and
// [Value.Format] accept them). [Decoder.ReadValue] produces values in
// compact flow style, without anchors or aliases.
type Value []byte

// errAliasInValue is reported by ReadValue for an alias that the Decoder
// did not expand.
var errAliasInValue = errors.New("alias cannot be represented in a standalone value when alias expansion is disabled")

// errValueAtEnd is reported by ReadValue at the end of a collection.
var errValueAtEnd = errors.New("cannot read a value at the end of a collection")

// valueEncoderPool holds the Encoders used by ReadValue, which write into
// the scratch buffer of the Decoder.
var valueEncoderPool = sync.Pool{New: func() any { return new(Encoder) }}

// ReadValue returns the next raw YAML value, advancing the read offset.
// The value is re-encoded in compact flow style, with aliases expanded and
// anchors removed, so that it is a valid standalone YAML document. Tags
// and scalar styles are kept where possible.
//
// An empty node (such as "key:" with no value) is written as "null" when
// it is the whole value or a sequence entry, so there the value does not
// tell it from an explicit null. The empty value of a mapping entry stays
// empty, as in "{a:}". [Decoder.ReadToken] reports an empty node as a
// [KindNull] token with empty text and no tag.
//
// If alias expansion is disabled (see [ExpandAliases]), an alias within
// the value is reported as a [SyntacticError], because its anchor may lie
// outside the value, which would then not be standalone. The tokens read
// up to that point are consumed.
//
// The returned value is only valid until the next Peek, Read, or Skip call
// and may not be mutated while the Decoder remains in use. Use
// [Value.Clone] to keep it, including in an error or a panic value. If the
// decoder is currently at the end token for a mapping or sequence, then it
// reports a [SyntacticError] and the internal state remains unchanged. It
// returns [io.EOF] if there are no more values.
func (d *Decoder) ReadValue() (Value, error) {
	switch d.PeekKind() {
	case KindInvalid:
		// PeekKind cached an error (or io.EOF), which ReadToken reports.
		_, err := d.ReadToken()
		if err == nil {
			err = d.valueError(errInvalidToken)
		}
		return nil, err
	case KindEndMapping, KindEndSequence:
		return nil, d.nextTokenError(errValueAtEnd)
	}

	e := valueEncoderPool.Get().(*Encoder)
	s := &e.s
	s.resetForValue(d.valueBuf[:0])
	err := s.copyTokens(d, copyNode)
	d.valueBuf = s.buf
	s.buf = nil
	valueEncoderPool.Put(e)
	if err != nil {
		return nil, err
	}
	return Value(trimValue(d.valueBuf)), nil
}

// valueError returns err as a [SyntacticError] at the position of the token
// read last, unless it is one already.
func (d *Decoder) valueError(err error) error {
	if _, ok := err.(*SyntacticError); ok {
		return err
	}
	return d.lastTokenError(err)
}

// resetForValue prepares an Encoder to write a single value in compact
// flow style into b. It allows duplicate keys and invalid UTF-8, since the
// Decoder has already checked them.
func (s *encoderState) resetForValue(b []byte) {
	s.buf, s.wr, s.aliased, s.baseOffset = b, nil, false, 0
	s.Struct = yamlopts.DefaultOptions
	s.Flags.Set(yamlflags.FlowStyle | yamlflags.AllowDuplicateKeys | yamlflags.AllowInvalidUTF8 | yamlflags.DepthLimit | 1)
	s.DepthLimit = math.MaxInt
	s.resetState()
}

// trimValue removes the line break that ends a document consisting of a
// single line. Other documents keep their final line break, which may be
// content of a block scalar.
func trimValue(b []byte) []byte {
	if n := len(b); n > 0 && b[n-1] == '\n' && bytes.IndexByte(b[:n-1], '\n') < 0 {
		return b[:n-1]
	}
	return b
}

// Clone returns a copy of v.
func (v Value) Clone() Value {
	if v == nil {
		return nil
	}
	return append(Value{}, v...)
}

// String returns the string formatting of v.
func (v Value) String() string {
	return string(v)
}

// IsValid reports whether the raw YAML value is syntactically valid and
// contains exactly one document with one node.
func (v Value) IsValid(opts ...Options) bool {
	d := getBufferedDecoder(v, opts...)
	defer putBufferedDecoder(d)
	if _, err := d.ReadToken(); err != nil {
		return false
	}
	for d.StackDepth() > 0 {
		if _, err := d.ReadToken(); err != nil {
			return false
		}
	}
	return d.checkEOF() == nil
}

// Format formats the raw YAML value in place according to the provided
// encoder options (such as [FlowStyle] and [WithIndent]):
//   - collections are written in block style unless [FlowStyle] is
//     specified;
//   - scalars keep their style where possible, but double-quoted text with
//     a line break, as [Decoder.ReadValue] produces, may become a literal
//     block scalar;
//   - aliases are expanded and anchors dropped. If [ExpandAliases] is
//     disabled, aliases and the anchors they refer to are kept, so the
//     result stays valid YAML.
//
// A value that spans multiple lines ends with a line break.
func (v *Value) Format(opts ...Options) error {
	return v.reformat(false, opts)
}

// Compact reformats the raw YAML value in place in compact flow style.
// Aliases and anchors are treated as by [Value.Format].
func (v *Value) Compact(opts ...Options) error {
	return v.reformat(true, opts)
}

func (v *Value) reformat(compact bool, opts []Options) error {
	d := getBufferedDecoder(*v, opts...)
	defer putBufferedDecoder(d)
	e := getBufferedEncoder(opts...)
	defer putBufferedEncoder(e)
	if compact {
		e.s.Flags.Set(yamlflags.FlowStyle | 1)
	}
	if err := e.s.copyTokens(d, copyDocument); err != nil {
		return err
	}
	*v = append((*v)[:0], trimValue(e.bytes())...)
	return nil
}

// Kind returns the starting token kind. For a valid value, this will never
// include [KindEndMapping], [KindEndSequence] or [KindAlias].
func (v Value) Kind() Kind {
	d := getBufferedDecoder(v)
	defer putBufferedDecoder(d)
	return d.PeekKind()
}
