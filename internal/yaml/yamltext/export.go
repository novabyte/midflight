// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2023 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

package yamltext

import (
	"io"

	"github.com/novabyte/midflight/internal/yaml/internal"
	"github.com/novabyte/midflight/internal/yaml/internal/yamlopts"
)

// Internal is for internal use only. This is exempt from the compatibility
// promises of this package.
var Internal exporter

type exporter struct{}

// Export exposes internal functionality to the yaml package.
// It panics unless called with [internal.AllowInternalUse].
func (exporter) Export(p *internal.NotForPublicUse) export {
	if p != &internal.AllowInternalUse {
		panic("yaml: unauthorized call to Export")
	}
	return export{}
}

// export exposes internal functionality from yamltext to yaml.
type export struct{}

// GetBufferedEncoder returns a pooled Encoder that appends to an internal
// buffer, retrievable with EncoderBytes.
func (export) GetBufferedEncoder(o ...Options) *Encoder { return getBufferedEncoder(o...) }

// PutBufferedEncoder returns an Encoder obtained by GetBufferedEncoder.
func (export) PutBufferedEncoder(e *Encoder) { putBufferedEncoder(e) }

// GetStreamingEncoder returns a pooled Encoder that writes to w.
func (export) GetStreamingEncoder(w io.Writer, o ...Options) *Encoder {
	return getStreamingEncoder(w, o...)
}

// PutStreamingEncoder returns an Encoder obtained by GetStreamingEncoder.
func (export) PutStreamingEncoder(e *Encoder) { putStreamingEncoder(e) }

// GetBufferedDecoder returns a pooled Decoder that reads from b without
// copying it.
func (export) GetBufferedDecoder(b []byte, o ...Options) *Decoder {
	return getBufferedDecoder(b, o...)
}

// PutBufferedDecoder returns a Decoder obtained by GetBufferedDecoder.
func (export) PutBufferedDecoder(d *Decoder) { putBufferedDecoder(d) }

// GetStreamingDecoder returns a pooled Decoder that reads from r.
func (export) GetStreamingDecoder(r io.Reader, o ...Options) *Decoder {
	return getStreamingDecoder(r, o...)
}

// PutStreamingDecoder returns a Decoder obtained by GetStreamingDecoder.
func (export) PutStreamingDecoder(d *Decoder) { putStreamingDecoder(d) }

// EncoderBytes returns the output of a buffered Encoder. The result is only
// valid until the Encoder is reused.
func (export) EncoderBytes(e *Encoder) []byte { return e.bytes() }

// EncoderOptions returns a pointer to the live options of e, which the yaml
// package may temporarily modify while marshaling.
func (export) EncoderOptions(e *Encoder) *yamlopts.Struct { return &e.s.Struct }

// DecoderOptions returns a pointer to the live options of d, which the yaml
// package may temporarily modify while unmarshaling.
func (export) DecoderOptions(d *Decoder) *yamlopts.Struct { return &d.s.Struct }

// TokenText returns the textual content of a scalar or alias token without
// allocating. The result must not be retained or mutated. It reports false
// for a number constructed with Int, Uint, Float or Float32, and for a
// token without textual content (such as a delimiter).
func (export) TokenText(t Token) (string, bool) { return t.text() }

// NextTokenPosition reports the position of the start of the next token,
// including its properties, without consuming it. On error, including
// io.EOF, it reports the position of the error or the current position.
func (export) NextTokenPosition(d *Decoder) (Position, error) {
	off, line, col, err := d.nextTokenPosition()
	return Position{ByteOffset: off, Line: line, Column: col}, err
}

// AppendErrorPosition appends the position that starts an error message
// after the "yaml: " prefix: "line L, column C: ", "offset N: " or nothing.
func (export) AppendErrorPosition(b []byte, p Position) []byte { return appendErrorPosition(b, p) }

// AppendErrorPointer appends the pointer that ends an error message,
// ` (at "<pointer>")`, shortened if long, or nothing if p is empty.
func (export) AppendErrorPointer(b []byte, p Pointer) []byte { return appendErrorPointer(b, p) }

// AppendQuoteText appends s quoted for an error message, as the Decoder
// quotes keys, values and alias names: escaped as by strconv.Quote, with
// the middle elided past about 100 bytes.
func (export) AppendQuoteText(b []byte, s string) []byte { return appendQuoteText(b, s) }

// SyntacticErrorMessage returns the description of a SyntacticError
// without its position or pointer.
func (export) SyntacticErrorMessage(e *SyntacticError) string { return e.message() }

// CheckEOF returns nil if the stream has no further documents, or an error
// if another document follows or the rest of the stream is invalid.
func (export) CheckEOF(d *Decoder) error { return d.checkEOF() }

// WriteKey writes name as a string key of the innermost mapping of e,
// reporting errors as WriteToken does. A key that can be a plain key of a
// block mapping is written directly, without the analysis of WriteToken.
//   - unique means the caller guarantees that name differs from every
//     other key of the mapping (such as a struct field name or a key of a
//     Go map). The duplicate key check is then skipped, unless invalid
//     UTF-8 is replaced.
//   - plain means PlainKey has accepted name.
func (export) WriteKey(e *Encoder, name string, unique, plain bool) error {
	return e.writeKey(name, unique, plain)
}

// PlainKey reports whether name can be written as a plain implicit key in
// block context, as WriteKey expects for its plain argument.
func (export) PlainKey(name string) bool { return plainKey(name) }

// TrustKeys stops d from checking for duplicates the keys of the mapping
// whose start d read last, and reports true. The consumer must then detect
// duplicates itself: it reports a key that d would see as a duplicate with
// DuplicateKeyError, and passes every other key it cannot compare as d
// would to CheckKey. TrustKeys reports false and changes nothing if d does
// not check keys or the last token read was not the start of a mapping.
func (export) TrustKeys(d *Decoder) bool { return d.s.trustKeys() }

// CheckKey checks t, the key just read from a mapping marked by TrustKeys,
// against the keys of that mapping previously passed to CheckKey. It
// reports the error that d would have reported for a duplicate key.
func (export) CheckKey(d *Decoder, t Token) error { return d.s.checkKey(t) }

// DuplicateKeyError returns the error that d reports for t, the scalar key
// it read last, as a duplicate key. The error is sticky.
func (export) DuplicateKeyError(d *Decoder, t Token) error {
	text, _ := t.text()
	return d.s.duplicateKeyError(text)
}

// SetDecoderCache stores c in d for package yaml, which keeps scratch
// memory in it. The Decoder does nothing with c and keeps it when it is
// reset or pooled.
func (export) SetDecoderCache(d *Decoder, c any) { d.s.cache = c }

// DecoderCache returns the value stored by SetDecoderCache, or nil.
func (export) DecoderCache(d *Decoder) any { return d.s.cache }

// AbandonDecoder is called when a panic unwinds through d. The panic value
// may hold memory that d lent out, so d drops that memory, and every later
// read reports an error until d is reset (see Decoder.abandon).
func (export) AbandonDecoder(d *Decoder) { d.abandon() }

// AbandonEncoder is called when a panic unwinds through e. The panic value
// may hold the buffer that e lent out, so e drops it (see
// Encoder.abandon).
func (export) AbandonEncoder(e *Encoder) { e.abandon() }

// EncoderIndirect returns a counter that package yaml uses to detect
// cycles made only of pointers and interfaces, which never deepen e. It is
// zero after e is reset.
func (export) EncoderIndirect(e *Encoder) *int { return &e.s.indirect }
