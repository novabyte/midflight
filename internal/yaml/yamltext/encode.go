// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2020 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

package yamltext

import (
	"bytes"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"math/bits"
	"strconv"
	"strings"
	"unsafe"

	"github.com/novabyte/midflight/internal/yaml/internal/yamlflags"
	"github.com/novabyte/midflight/internal/yaml/internal/yamlopts"
)

// Encoder is a streaming encoder from raw YAML tokens and values.
// It is used to write a stream of top-level YAML values, each as a
// separate document.
//
// WriteToken and WriteValue calls may be interleaved.
// For example, the following YAML value:
//
//	a: b
//	c:
//	  - d
//	  - e
//
// can be composed with the following calls (ignoring errors for brevity):
//
//	e.WriteToken(BeginMapping)  // {
//	e.WriteToken(String("a"))   // "a"
//	e.WriteToken(String("b"))   // "b"
//	e.WriteToken(String("c"))   // "c"
//	e.WriteToken(BeginSequence) // [
//	e.WriteToken(String("d"))   // "d"
//	e.WriteToken(String("e"))   // "e"
//	e.WriteToken(EndSequence)   // ]
//	e.WriteToken(EndMapping)    // }
//
// The above is one of many possible sequence of calls and may not
// represent the most sensible method to call for any given token/value.
//
// # Presentation
//
// Collections are written in block style, indented as set by [WithIndent]
// and [IndentlessSequences]. With [FlowStyle], or for a token that
// requests [StyleFlow], the collection and everything in it is written in
// flow style. Empty collections are written as {} and [].
//
// A scalar is written in the style of [Token.Style] if that style can
// represent the content where it goes without changing the resolved kind.
// Otherwise the Encoder writes, in order of preference:
//   - a plain scalar, if possible, except for an untagged string key <<,
//     which a YAML 1.1 reader would take for a merge key;
//   - a literal block scalar for multi-line text in block context, unless
//     a line ends with white space;
//   - a single-quoted scalar for single-line text that contains a
//     backslash or a double quote and needs no escapes;
//   - a double-quoted scalar.
//
// Mapping keys that are collections, block scalars, or longer than the
// 1024 characters allowed for an implicit key are written with the
// explicit "? " indicator. Other multi-line keys are double-quoted.
//
// Every document after the first starts with a "---" marker.
//
// If a panic unwinds through a method of the Encoder (from the
// [io.Writer]), or through yaml.MarshalEncode given the Encoder (from user
// code it calls), the state of the Encoder and the output it has written
// or holds are unspecified: call [Encoder.Reset] or discard it. The
// Encoder never writes again to a buffer that it passed to a writer that
// panicked.
type Encoder struct {
	s encoderState
}

// encoderState is the internal state of an Encoder.
//
// Output is produced lazily. Indicators such as "-", "?", ":" and "---"
// are written without a trailing space, and sep records whether inline
// content written next needs a space before it. A block collection writes
// nothing for its start until its first entry or its end is known, so an
// empty collection can be written as {} or [].
type encoderState struct {
	yamlopts.Struct

	buf        []byte    // unflushed output
	wr         io.Writer // nil in buffered mode
	baseOffset int64     // offset of buf[0] within the output stream
	docStart   int64     // offset of the start of the current document
	aliased    bool      // buf aliases the unused capacity of a bytes.Buffer
	spare      []byte    // retained streaming buffer between resets

	frames  []encFrame // frames[0] is the stream; one more per open collection
	names   []byte     // current key of every open mapping, for StackPointer
	keys    keyStack   // keys of open mappings, for duplicate detection
	anchors anchorSet  // anchors defined so far in the current document

	sep   bool // a space must precede the next inline content
	empty bool // the node completed last is empty (see emptyScalar)

	// indirect counts the pointers to pointers or interfaces that package
	// yaml is marshaling (see export.EncoderIndirect).
	indirect int

	// keyUnique is set while package yaml writes a mapping key that it
	// knows to differ from the other keys of the mapping (see writeKey).
	keyUnique bool

	// Changes made once the rest of the token is written (see writeToken).
	// If setNames, names is cut to namesAt and name is appended: this
	// records the name of a new key or removes the names of a mapping that
	// ends. If checkKey, the scalar key described by keyKind, keyTag and
	// keyText is checked for duplicates.
	setNames bool
	namesAt  int
	name     string
	checkKey bool
	keyKind  Kind
	keyTag   string
	keyText  string

	textBuf []byte // formatted numbers
	fixBuf  []byte // text with invalid UTF-8 replaced
	valSave []byte // key name saved by the snapshot of WriteValue

	availBuf []byte // buffer returned by AvailableBuffer; distinct from buf
	maxValue int    // length of the largest value passed to WriteValue

	bufStats bufferStats // utilization of buf when pooled (see pools.go)
}

// encFrame is the state of the stream or of an open collection.
type encFrame struct {
	kind      Kind  // KindBeginMapping or KindBeginSequence; 0 for the stream
	flow      bool  // written in flow style
	explicit  bool  // mapping: the current key uses the "?" indicator
	first     uint8 // block collection: how the first entry is introduced
	length    int64 // number of nodes written (keys and values count separately)
	indent    int   // block collection: column of the entries
	nameStart int   // offset of the current key name within names
}

// How the first entry of a block collection is introduced.
const (
	firstNone    uint8 = iota // nothing (at the very start of the stream)
	firstInline               // a space, after "-", "?" or ":" (compact form)
	firstNewline              // a line break and indentation
)

// flushThreshold is the buffer length that triggers a flush within a
// top-level value in streaming mode.
const flushThreshold = 32 << 10

// NewEncoder constructs a new streaming encoder writing to w configured
// with the provided options. It flushes the internal buffer when the
// buffer is sufficiently full or when a top-level value has been written.
//
// If w is a [bytes.Buffer], then the encoder appends directly into the
// buffer without copying the contents from an intermediate buffer.
// Pending output is held in the unused capacity of the buffer, so other
// code may use the buffer only between top-level values, when no output is
// pending. Bytes it writes stay in place and do not count towards
// [Encoder.OutputOffset].
func NewEncoder(w io.Writer, opts ...Options) *Encoder {
	e := new(Encoder)
	e.Reset(w, opts...)
	return e
}

// Reset resets an encoder such that it is writing afresh to w and
// configured with the provided options. Reset must not be called on an
// Encoder passed to the yaml.MarshalerTo.MarshalYAMLTo method or the
// yaml.MarshalToFunc function.
func (e *Encoder) Reset(w io.Writer, opts ...Options) {
	switch {
	case e == nil:
		panic("yaml: invalid nil Encoder")
	case w == nil:
		panic("yaml: invalid nil io.Writer")
	case e.s.Flags.Get(yamlflags.WithinMarshalCall):
		panic("yaml: cannot reset Encoder passed to yaml.MarshalerTo")
	}
	e.reset(nil, w, opts...)
}

// reset resets the encoder and its options (yamlopts.DefaultOptions joined
// with opts).
//
// If w is nil, the encoder is in buffered mode: it appends all output to b
// (nil, or a used buffer truncated to zero length), and bytes returns it.
// If w is non-nil, b is ignored and output is written to w. reset(nil,
// nil) must drop references to any prior writer.
func (e *Encoder) reset(b []byte, w io.Writer, opts ...Options) {
	s := &e.s
	if s.wr != nil && !s.aliased && cap(s.buf) <= maxRetainedBufferSize {
		s.spare = s.buf[:0]
	}
	s.aliased = false
	switch bb, ok := w.(*bytes.Buffer); {
	case w == nil:
		s.buf = b
	case ok && bb != nil:
		s.buf = bb.AvailableBuffer()
		s.aliased = true
	default:
		s.buf, s.spare = s.spare, nil
	}
	s.wr = w
	s.baseOffset = 0
	if cap(s.availBuf) > maxRetainedBufferSize {
		s.availBuf = nil
	}
	s.maxValue = 0

	// Avoid mutating s.Struct while joining in case it is part of opts.
	o := yamlopts.DefaultOptions
	o.Join(opts...)
	s.Struct = o

	s.releaseBuffers()
	s.resetState()
}

// abandon is called by package yaml when a panic unwinds through a call
// that wrote to e. The panic value may hold the buffer that AvailableBuffer
// lent out, which e must never write again, so e drops it.
func (e *Encoder) abandon() {
	e.s.availBuf = nil
}

// releaseBuffers releases the scratch buffers that are too large to keep
// for reuse, such as in a pool.
func (s *encoderState) releaseBuffers() {
	for _, b := range []*[]byte{&s.names, &s.valSave, &s.textBuf, &s.fixBuf} {
		if cap(*b) > maxRetainedBufferSize {
			*b = nil
		}
	}
	if cap(s.frames) > maxRetainedBufferSize/int(unsafe.Sizeof(encFrame{})) {
		s.frames = nil
	}
	s.keys.release()
}

// resetState resets the grammar state while retaining allocated memory.
func (s *encoderState) resetState() {
	s.frames = append(s.frames[:0], encFrame{})
	s.names = s.names[:0]
	s.keys.reset()
	s.anchors.reset()
	s.sep = false
	s.empty = false
	s.indirect = 0
	s.keyUnique = false
	s.setNames, s.checkKey = false, false
	s.name, s.keyTag, s.keyText = "", "", ""
}

// bytes returns the output of a buffered-mode encoder (see reset).
// It returns nil for a zero Encoder or one in streaming mode.
func (e *Encoder) bytes() []byte {
	if e.s.wr != nil {
		return nil
	}
	return e.s.buf
}

// Options returns the options used to construct the encoder and may
// additionally contain semantic options passed to a yaml.MarshalEncode
// call.
func (e *Encoder) Options() Options {
	return &e.s.Struct
}

// WriteToken writes the next token and advances the internal write offset.
//
// The provided token kind must be consistent with the YAML grammar. For
// example, it is an error to provide an end of mapping token without a
// matching begin of mapping token. Also:
//   - an alias must refer to an anchor written earlier in the same
//     document;
//   - aliases and end tokens may have no tag or anchor;
//   - a collection tag of the core schema must match the kind of the node.
//
// If the provided token is invalid, then it reports a [SyntacticError] and
// the internal state remains unchanged.
func (e *Encoder) WriteToken(t Token) error {
	s := &e.s
	if len(s.frames) == 0 {
		s.resetState() // a zero Encoder writes to an internal buffer
	}
	if len(s.frames) == 1 {
		s.syncBuffer()
	}
	if err := s.writeToken(&t); err != nil {
		return err
	}
	return s.maybeFlush()
}

// WriteValue writes the next raw value and advances the internal write
// offset. The value is re-encoded for the encoder's options and the
// current indentation and context:
//   - scalars keep their style where possible;
//   - collections take the style the Encoder chooses;
//   - double-quoted text with a line break, which [Decoder.ReadValue]
//     produces for block scalars, is restyled too, so block context may
//     use a literal block scalar;
//   - aliases are expanded and anchors dropped.
//
// The value may be built in the buffer of [Encoder.AvailableBuffer]. It
// may also occupy memory that the Encoder writes its output to, such as
// the result of [bytes.Buffer.AvailableBuffer] for the bytes.Buffer the
// Encoder writes to; WriteValue then copies it before re-encoding it. The
// Encoder holds pending output in the unused capacity of such a
// bytes.Buffer, so this is only safe between top-level values, when no
// output is pending.
//
// If the provided value is invalid, then it reports a [SyntacticError] and
// the internal state remains unchanged.
func (e *Encoder) WriteValue(v Value) error {
	s := &e.s
	if len(s.frames) == 0 {
		s.resetState()
	}
	if len(s.frames) == 1 {
		s.syncBuffer()
	}
	if s.maxValue < len(v) {
		s.maxValue = len(v)
	}
	if overlaps(v, s.buf[:cap(s.buf)]) {
		// v was built in the AvailableBuffer of the bytes.Buffer written
		// to. Writing the output would overwrite v before it is decoded,
		// so decode a copy.
		s.availBuf = append(s.availBuf[:0], v...)
		v = s.availBuf
	}
	d := getBufferedDecoder(v,
		AllowDuplicateKeys(s.Flags.Get(yamlflags.AllowDuplicateKeys)),
		AllowInvalidUTF8(s.Flags.Get(yamlflags.AllowInvalidUTF8)))
	defer putBufferedDecoder(d)

	var snap encSnapshot
	s.snapshot(&snap)
	top := &s.frames[len(s.frames)-1]
	s.valSave = append(s.valSave[:0], s.names[top.nameStart:]...)
	if err := s.copyTokens(d, copyDocument); err != nil {
		s.restore(&snap)
		s.names = append(s.names[:snap.top.nameStart], s.valSave...)
		return err
	}
	return s.maybeFlush()
}

// AvailableBuffer returns a zero-length buffer with a possible non-zero
// capacity. This buffer is intended to be used to populate a [Value]
// being passed to an immediately succeeding [Encoder.WriteValue] call.
// The token constructors take Go values, not raw bytes ([String] keeps
// the string it is given, so passing it this buffer would need a copy), so
// WriteValue is the way to write raw YAML formatted in place.
//
// Example usage:
//
//	b := e.AvailableBuffer()
//	b = append(b, '[')
//	b = strconv.AppendInt(b, n, 10)
//	b = append(b, ", "...)
//	b, _ = yamltext.AppendQuote(b, s)
//	b = append(b, ']')
//	... := e.WriteValue(b)
//
// The buffer remains owned by the Encoder: its contents are only valid
// until the next call to a method of the Encoder, and it must not be
// retained. It does not share memory with the output of the Encoder, so
// WriteValue cannot overwrite it while re-encoding it.
//
// Note that WriteValue expects a valid YAML value, which is re-encoded
// according to the current context. Constructing a value in a raw []byte
// requires more care than using constructor functions like [String],
// which always return valid [Token]s.
func (e *Encoder) AvailableBuffer() []byte {
	// The capacity approximates the largest value written so far, so that
	// a caller appending similar values does not need to grow the buffer.
	n := 1 << bits.Len(uint(e.s.maxValue|63))
	if cap(e.s.availBuf) < n {
		e.s.availBuf = make([]byte, 0, n)
	}
	return e.s.availBuf[:0]
}

// overlaps reports whether the memory of a and b overlaps.
func overlaps(a, b []byte) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	a0 := uintptr(unsafe.Pointer(unsafe.SliceData(a)))
	b0 := uintptr(unsafe.Pointer(unsafe.SliceData(b)))
	return a0 < b0+uintptr(len(b)) && b0 < a0+uintptr(len(a))
}

// copyMode selects which tokens copyTokens copies and how it restyles them.
type copyMode uint8

const (
	// copyDocument copies a single document, which must be the only one
	// left, clearing styles with clearStyle (WriteValue, Value.Format and
	// Value.Compact).
	copyDocument copyMode = iota

	// copyStream copies every document, clearing styles with clearStyle
	// (AppendFormat).
	copyStream

	// copyNode copies the next node in flow style, keeping scalar styles
	// and rejecting aliases (Decoder.ReadValue). Errors are reported at
	// positions in the input of d.
	copyNode
)

// copyTokens writes the tokens read from d as selected by mode. Anchors are
// dropped if d expands aliases, since no alias can refer to them.
// Otherwise they are kept for the alias tokens of d, except that copyNode
// always drops them. On error, the caller must restore the state.
func (s *encoderState) copyTokens(d *Decoder, mode copyMode) error {
	keepAnchors := mode != copyNode && !d.s.Flags.Get(yamlflags.ExpandAliases)
	depth := d.StackDepth()
	for first := true; ; first = false {
		tok, err := d.ReadToken()
		if err != nil {
			switch {
			case err != io.EOF:
			case mode == copyStream && !first:
				return nil
			case mode != copyNode && first:
				err = errEmptyValue
			default:
				err = io.ErrUnexpectedEOF
			}
			if mode == copyNode {
				return d.valueError(err)
			}
			return s.newError(err)
		}
		last := mode != copyStream && d.StackDepth() == depth
		if last && mode == copyDocument {
			// Report trailing content before writing the final token.
			if err := d.checkEOF(); err != nil {
				return err
			}
		}
		if mode == copyNode {
			if tok.kind == KindAlias {
				return d.valueError(errAliasInValue)
			}
			tok.anchor = ""
			if tok.kind == KindBeginMapping || tok.kind == KindBeginSequence {
				tok.style = StyleFlow
			}
		} else {
			if !keepAnchors {
				tok.anchor = ""
			}
			clearStyle(&tok)
		}
		if err := s.writeToken(&tok); err != nil {
			if se, ok := err.(*SyntacticError); ok && mode == copyNode {
				// Report the error of the encoder at the token read.
				return d.valueError(se.Err)
			}
			return err
		}
		if last {
			return nil
		}
	}
}

// clearStyle clears the style of a decoded token where the Encoder should
// choose it:
//   - collection styles, so the options of the Encoder apply;
//   - the double quotes of multi-line text, which compact flow style
//     imposes (see ReadValue), so block context may use a literal block
//     scalar. Text that a block scalar cannot hold stays double-quoted.
func clearStyle(tok *Token) {
	switch tok.kind {
	case KindBeginMapping, KindBeginSequence:
		tok.style = StyleAny
	case KindString:
		if tok.style == StyleDoubleQuoted {
			if text, _ := tok.text(); strings.IndexByte(text, '\n') >= 0 {
				tok.style = StyleAny
			}
		}
	}
}

// OutputOffset returns the current output byte offset: the location of the
// byte right after the most recently written token or value.
func (e *Encoder) OutputOffset() int64 {
	return e.s.offset()
}

func (s *encoderState) offset() int64 {
	return s.baseOffset + int64(len(s.buf))
}

// StackDepth returns the depth of the state machine for written YAML data.
// Each level on the stack represents a nested YAML mapping or sequence.
// It is incremented whenever a [KindBeginMapping] or [KindBeginSequence]
// token is encountered and decremented whenever a [KindEndMapping] or
// [KindEndSequence] token is encountered. The depth is zero-indexed, where
// zero represents the top-level stream of documents.
func (e *Encoder) StackDepth() int {
	return max(len(e.s.frames)-1, 0)
}

// StackIndex returns information about the specified stack level.
// It must be a number between 0 and [Encoder.StackDepth], inclusive.
// See [Decoder.StackIndex] for the meaning of the results.
func (e *Encoder) StackIndex(i int) (Kind, int64) {
	if len(e.s.frames) == 0 && i == 0 {
		return 0, 0
	}
	f := &e.s.frames[i]
	return f.kind, f.length
}

// StackPointer returns a JSON Pointer (RFC 6901) to the most recently
// written value.
func (e *Encoder) StackPointer() Pointer {
	return Pointer(e.s.appendPointer(nil))
}

// appendPointer appends a JSON Pointer to the most recently written value.
// An outer level refers to the child that is currently being written.
func (s *encoderState) appendPointer(dst []byte) []byte {
	for i := 1; i < len(s.frames); i++ {
		f := &s.frames[i]
		n := f.length
		if i == len(s.frames)-1 {
			if n == 0 {
				break
			}
			n--
		}
		dst = append(dst, '/')
		if f.kind == KindBeginSequence {
			dst = strconv.AppendInt(dst, n, 10)
			continue
		}
		end := len(s.names)
		if i+1 < len(s.frames) {
			end = s.frames[i+1].nameStart
		}
		dst = appendEscapePointerToken(dst, unsafeString(s.names[f.nameStart:end]))
	}
	return dst
}

// newError wraps err as a SyntacticError at the current output offset.
func (s *encoderState) newError(err error) error {
	return newSyntacticError(s.offset(), 0, 0, Pointer(s.appendPointer(nil)), err)
}

// maybeFlush flushes the buffer in streaming mode after a complete
// top-level value or once the buffer is large.
func (s *encoderState) maybeFlush() error {
	if s.wr == nil || (len(s.frames) > 1 && len(s.buf) < flushThreshold) {
		return nil
	}
	return s.flush()
}

// syncBuffer takes the unused capacity of a bytes.Buffer afresh before a
// top-level value is written, since the caller may have used the buffer
// since the last flush. No output is pending at the top level: it is
// flushed after each top-level value, and a flush to a bytes.Buffer
// cannot fail.
func (s *encoderState) syncBuffer() {
	if s.aliased && len(s.buf) == 0 {
		s.buf = s.wr.(*bytes.Buffer).AvailableBuffer()
	}
}

func (s *encoderState) flush() error {
	if len(s.buf) == 0 {
		return nil
	}
	if bb, ok := s.wr.(*bytes.Buffer); ok && s.aliased {
		// Since buf aliases the unused capacity of bb,
		// Write merely extends the length of bb.
		n, _ := bb.Write(s.buf)
		s.baseOffset += int64(n)
		if avail := bb.Available(); avail < bb.Len()/4 {
			bb.Grow(avail + 1)
		}
		s.buf = bb.AvailableBuffer()
		return nil
	}
	done := false
	defer func() {
		if !done {
			// The writer panicked and may keep buf: never write to it
			// again or reuse it after a reset of the Encoder.
			s.buf = bytes.Clone(s.buf)
		}
	}()
	n, err := s.wr.Write(s.buf)
	done = true
	s.baseOffset += int64(n)
	if err != nil {
		// Preserve the unflushed portion so that a later flush may retry.
		s.buf = s.buf[:copy(s.buf, s.buf[n:])]
		return err
	}
	s.buf = s.buf[:0]
	return nil
}

// Errors reported while encoding.
var (
	errInvalidToken     = errors.New("invalid token")
	errEmptyValue       = errors.New("value contains no document")
	errMismatchedEnd    = errors.New("end token does not match the open collection")
	errUnexpectedEnd    = errors.New("end token outside of any collection")
	errMissingValue     = errors.New("missing mapping value before end of mapping")
	errTopLevelAlias    = errors.New("alias cannot be the root of a document, since it refers to no anchor")
	errInvalidAnchor    = errors.New("invalid anchor name")
	errInvalidTag       = errors.New("invalid tag: a tag must be printable UTF-8, and a global tag must consist of URI characters")
	errInvalidUTF8      = errors.New("invalid UTF-8 within string")
	errOutputLimit      = &wrappedError{msg: "output exceeds the configured byte limit", err: ErrByteLimit}
	errKindNotResolving = errors.New("scalar text does not resolve to the kind of the token")
	errTagKindMismatch  = errors.New("scalar tag and text do not resolve to the kind of the token")
	errCollectionTag    = errors.New("collection tag does not match the kind of the token")
	errAliasProps       = errors.New("alias cannot have a tag or anchor")
	errEndProps         = errors.New("end token cannot have a tag or anchor")
)

// encSnapshot records the state needed to undo the tokens written since,
// either on error or for a rollback (see encode_export.go).
type encSnapshot struct {
	bufLen  int // length of buf
	depth   int // number of frames
	keys    keyMark
	anchors int
	top     encFrame
	parent  encFrame
	sep     bool
	empty   bool
}

// snapshot records the current state in snap.
func (s *encoderState) snapshot(snap *encSnapshot) {
	n := len(s.frames)
	snap.bufLen = len(s.buf)
	snap.depth = n
	snap.keys = s.keys.mark()
	snap.anchors = s.anchors.len()
	snap.top = s.frames[n-1]
	if n > 1 {
		snap.parent = s.frames[n-2]
	}
	snap.sep = s.sep
	snap.empty = s.empty
}

// canRestore reports whether restore can return to snap, provided no
// output written since was flushed: neither the frames nor the key stack
// were popped below their state at snap.
func (s *encoderState) canRestore(snap *encSnapshot) bool {
	return len(s.buf) >= snap.bufLen && len(s.frames) >= snap.depth &&
		s.keys.canTruncate(snap.keys) && s.anchors.len() >= snap.anchors
}

// restore returns to the state recorded by snap, which canRestore must
// accept. names changes only when a token is committed, so callers that
// undo committed tokens must restore the name of the current key of the
// innermost mapping themselves.
func (s *encoderState) restore(snap *encSnapshot) {
	s.buf = s.buf[:snap.bufLen]
	s.frames = s.frames[:snap.depth]
	s.frames[snap.depth-1] = snap.top
	if snap.depth > 1 {
		s.frames[snap.depth-2] = snap.parent
	}
	s.keys.truncate(snap.keys)
	s.anchors.truncate(snap.anchors)
	s.sep = snap.sep
	s.empty = snap.empty
	s.setNames, s.checkKey = false, false
}

// writeToken writes t without flushing. On error, the state is unchanged.
//
// A token is written in two phases:
//   - The write phase may fail and is undone by restore. It writes output,
//     updates frames, pushes onto the key stack and arranges the changes
//     of the commit phase.
//   - The commit phase fails only on a duplicate key, which it detects
//     before changing anything. It pops the key stack at the end of a
//     mapping (which cannot be undone), records the key in the key stack,
//     updates names and records the anchor of t.
func (s *encoderState) writeToken(t *Token) error {
	if len(s.frames) == 1 {
		// A new document: aliases can no longer refer to the anchors of
		// the previous one, and the byte limit starts afresh.
		s.anchors.reset()
		s.docStart = s.offset()
	}
	var snap encSnapshot
	s.snapshot(&snap)

	var err error
	switch t.kind {
	case KindBeginMapping, KindBeginSequence:
		err = s.writeBegin(t)
	case KindEndMapping, KindEndSequence:
		err = s.writeEnd(t)
	case KindNull, KindFalse, KindTrue, KindString, KindNumber:
		err = s.writeScalar(t)
	case KindAlias:
		err = s.writeAlias(t)
	default:
		err = errInvalidToken
	}
	if err == nil && s.Flags.Has(yamlflags.ByteLimit) && s.ByteLimit > 0 && s.offset()-s.docStart > s.ByteLimit {
		err = errOutputLimit
	}
	if err != nil {
		s.restore(&snap)
		return s.newError(err)
	}

	switch {
	case t.kind == KindEndMapping:
		s.keys.pop()
	case s.checkKey:
		s.checkKey = false
		if !s.keys.insert(s.keyKind, s.keyTag, s.keyText) {
			s.restore(&snap)
			return s.duplicateKeyError(s.keyText)
		}
	}
	if s.setNames {
		s.setNames = false
		s.names = append(s.names[:s.namesAt], s.name...)
	}
	if t.anchor != "" {
		s.anchors.add(t.anchor)
	}
	return nil
}

// duplicateKeyError returns the error for a duplicate key text about to be
// written to the innermost mapping.
func (s *encoderState) duplicateKeyError(text string) error {
	ptr := Pointer(s.appendPointer(nil))
	if s.frames[len(s.frames)-1].length > 0 {
		ptr = ptr.Parent()
	}
	return newSyntacticError(s.offset(), 0, 0, ptr.AppendToken(text), ErrDuplicateKey)
}

// nodeContext describes the position at which a node is written.
type nodeContext struct {
	flow         bool // within a flow collection
	key          bool // an implicit mapping key, which must fit on one line
	compact      bool // a block collection may start on the current line
	emptyOK      bool // an empty node without properties is permitted
	emptyPropsOK bool // properties without content are permitted
	n            int  // indentation of the node (-1 for a document root)
}

// context returns the context of the next node within the innermost frame
// p, which is written as an explicit "? " key if explicit is set.
func (s *encoderState) context(p *encFrame, explicit bool) nodeContext {
	switch {
	case p.kind == 0:
		// The first document cannot be empty, since an empty stream has no
		// documents; later documents are introduced by "---".
		return nodeContext{n: -1, emptyOK: p.length > 0, emptyPropsOK: true}
	case p.flow:
		// 7.4: a flow sequence entry cannot be empty, but implicit flow
		// mapping keys and values can (c-ns-flow-map-empty-key-entry and
		// c-ns-flow-map-separate-value). Flow context avoids properties
		// without content, since an indicator would follow them.
		if p.kind == KindBeginSequence || explicit {
			return nodeContext{flow: true}
		}
		return nodeContext{flow: true, key: p.length%2 == 0, emptyOK: true}
	case p.kind == KindBeginSequence:
		return nodeContext{compact: true, emptyOK: true, emptyPropsOK: true, n: p.indent}
	case p.length%2 == 0 && explicit:
		return nodeContext{compact: true, emptyOK: true, emptyPropsOK: true, n: p.indent}
	case p.length%2 == 0:
		return nodeContext{key: true, emptyOK: true, emptyPropsOK: true, n: p.indent}
	default:
		return nodeContext{compact: p.explicit, emptyOK: true, emptyPropsOK: true, n: p.indent}
	}
}

// writePrefix writes the indicators that introduce the next node within
// the innermost frame p.
func (s *encoderState) writePrefix(p *encFrame, explicit bool) {
	switch {
	case p.kind == 0:
		s.sep = false
		if p.length > 0 {
			s.buf = append(s.buf, "---"...)
			s.sep = true
		}
	case p.flow:
		if p.kind == KindBeginMapping && p.length%2 == 1 {
			return // the ":" indicator was written after the key
		}
		s.sep = false
		if p.length > 0 {
			s.buf = append(s.buf, ',')
			s.sep = true
		}
		if explicit {
			s.writeSep()
			s.buf = append(s.buf, '?')
			s.sep = true
			p.explicit = true
		}
	case p.kind == KindBeginSequence:
		s.startLine(p)
		s.buf = append(s.buf, '-')
		s.sep = true
	case p.length%2 == 0:
		s.startLine(p)
		s.sep = false
		if explicit {
			s.buf = append(s.buf, '?')
			s.sep = true
			p.explicit = true
		}
	default:
		if p.explicit {
			s.buf = append(s.buf, '\n')
			s.buf = appendSpaces(s.buf, p.indent)
			s.buf = append(s.buf, ':')
			s.sep = true
		}
		// Otherwise the ":" indicator was written after the key.
	}
}

// startLine starts a new entry of the block collection p.
func (s *encoderState) startLine(p *encFrame) {
	if p.length == 0 {
		switch p.first {
		case firstNone:
			return
		case firstInline:
			s.buf = append(s.buf, ' ')
			return
		}
	}
	s.buf = append(s.buf, '\n')
	s.buf = appendSpaces(s.buf, p.indent)
}

// writeSep writes a pending separating space.
func (s *encoderState) writeSep() {
	if s.sep {
		s.buf = append(s.buf, ' ')
		s.sep = false
	}
}

// checkProps reports whether the anchor and tag of t can be written.
func checkProps(t *Token) error {
	if t.anchor != "" && !validAnchor(t.anchor) {
		return errInvalidAnchor
	}
	if t.tag != "" && !validTag(t.tag) {
		return errInvalidTag
	}
	return nil
}

// writeProps writes the anchor and tag of t.
func (s *encoderState) writeProps(t *Token) {
	if t.anchor != "" {
		s.writeSep()
		s.buf = append(s.buf, '&')
		s.buf = append(s.buf, t.anchor...)
		s.sep = true
	}
	if t.tag != "" {
		s.writeSep()
		s.buf = appendTag(s.buf, t.tag)
		s.sep = true
	}
}

// nodeDone records the completion of a node within the innermost frame.
// After an implicit mapping key (or any key in flow style), it writes the
// ":" indicator. A space precedes it if the key ends with an alias or
// properties, since anchor names and tags may contain ":". After a
// document root, it ends the line.
func (s *encoderState) nodeDone(spaceBeforeColon bool) {
	p := &s.frames[len(s.frames)-1]
	switch {
	case p.kind == 0:
		s.buf = append(s.buf, '\n')
		s.sep = false
	case p.kind == KindBeginMapping && p.length%2 == 0:
		if p.flow || !p.explicit {
			if spaceBeforeColon {
				s.buf = append(s.buf, ' ')
			}
			s.buf = append(s.buf, ':')
			s.sep = true
		}
	case p.kind == KindBeginMapping:
		p.explicit = false
	}
	p.length++
}

// setName arranges for name to become the name of the current key of the
// mapping p once the token has been written (see writeToken).
func (s *encoderState) setName(p *encFrame, name string) {
	s.setNames, s.namesAt, s.name = true, p.nameStart, name
}

// writeBegin writes the start of a mapping or sequence.
func (s *encoderState) writeBegin(t *Token) error {
	p := &s.frames[len(s.frames)-1]
	if len(s.frames) > s.DepthLimitOrDefault() {
		return ErrDepthLimit
	}
	if err := checkProps(t); err != nil {
		return err
	}
	if !collectionTagMatches(t.tag, t.kind) {
		return errCollectionTag
	}
	isKey := p.kind == KindBeginMapping && p.length%2 == 0
	flow := p.flow || t.style == StyleFlow ||
		(s.Flags.Get(yamlflags.FlowStyle) && t.style != StyleBlock)

	// Collection keys always use the explicit "? " indicator.
	ctx := s.context(p, isKey)
	s.writePrefix(p, isKey)
	s.writeProps(t)
	hasProps := t.tag != "" || t.anchor != ""
	f := encFrame{kind: t.kind, flow: flow, nameStart: len(s.names)}
	if isKey {
		s.setName(p, "")
		f.nameStart = p.nameStart // where names will end once the key is set
	}

	switch {
	case flow:
		s.writeSep()
		s.buf = append(s.buf, byte(t.kind))
	case ctx.compact && !hasProps:
		// 8.2.1 ns-l-compact-sequence and 8.2.2 ns-l-compact-mapping: a
		// collection without properties that is a sequence entry or an
		// explicit key or value starts on the line of the indicator, its
		// entries aligned after the indicator.
		f.first, f.indent = firstInline, ctx.n+2
	case p.kind == 0:
		// 9.1.3 l-bare-document: the root collection is not indented.
		f.first, f.indent = firstNewline, 0
		if !s.sep {
			f.first = firstNone // the first document, without properties
		}
	case t.kind == KindBeginSequence && p.kind == KindBeginMapping && p.length%2 == 1 &&
		s.Flags.Get(yamlflags.IndentlessSequences):
		// [201] seq-space(n,block-out) is n-1: a block sequence that is a
		// mapping value may be written at the indentation of its key.
		f.first, f.indent = firstNewline, ctx.n
	default:
		f.first, f.indent = firstNewline, ctx.n+s.IndentOrDefault()
	}
	s.frames = append(s.frames, f)
	if t.kind == KindBeginMapping {
		// Levels are tracked even if duplicate keys are allowed, since
		// the options may change while the Encoder is in use.
		s.keys.push()
	}
	return nil
}

// writeEnd writes the end of a mapping or sequence.
func (s *encoderState) writeEnd(t *Token) error {
	n := len(s.frames)
	p := &s.frames[n-1]
	switch {
	case t.tag != "" || t.anchor != "":
		return errEndProps
	case p.kind == 0:
		return errUnexpectedEnd
	case t.kind != p.kind+2: // '{'+2 == '}' and '['+2 == ']'
		return errMismatchedEnd
	case p.kind == KindBeginMapping && p.length%2 == 1:
		return errMissingValue
	}
	switch {
	case p.flow:
		s.buf = append(s.buf, byte(t.kind))
	case p.length == 0:
		s.writeSep()
		s.buf = append(s.buf, byte(p.kind), byte(t.kind))
	}
	s.empty = p.length == 0
	s.setNames, s.namesAt, s.name = true, p.nameStart, "" // drop the names of p
	s.frames = s.frames[:n-1]
	s.nodeDone(false)
	return nil
}

// writeAlias writes an alias node.
func (s *encoderState) writeAlias(t *Token) error {
	p := &s.frames[len(s.frames)-1]
	if p.kind == 0 {
		return errTopLevelAlias
	}
	name, _ := t.text()
	switch {
	case !validAnchor(name):
		return errInvalidAnchor
	case t.tag != "" || t.anchor != "":
		return errAliasProps
	case !s.anchors.has(name):
		// 7.1: an alias must use an anchor that previously occurs in
		// the document.
		return fmt.Errorf("%w %s", errUndefinedAlias, quoteText(name))
	}
	isKey := p.kind == KindBeginMapping && p.length%2 == 0
	// 8.2.2: an implicit block key, with the separation before ":", is
	// limited to 1024 characters. Flow mapping keys are not limited.
	explicit := isKey && !p.flow && keyTooLong(name, len("* "))
	s.writePrefix(p, explicit)
	if isKey {
		s.setName(p, name)
	}
	s.writeSep()
	s.buf = append(s.buf, '*')
	s.buf = append(s.buf, name...)
	s.empty = false
	s.nodeDone(true)
	return nil
}

// anchorSet records the anchor names defined so far in the current
// document, so that an alias to an undefined anchor can be rejected. Names
// are stored back to back in one buffer, and a set with many names is
// indexed by an open addressing hash table, so steady-state use does not
// allocate. Truncation undoes the latest additions.
type anchorSet struct {
	buf    []byte   // names, back to back
	ends   []int    // end offset of each name in buf
	hashes []uint32 // hash of each name
	table  []int32  // indexes+1 into ends; empty for a small set
}

// anchorSeed randomizes the hashing of anchor names.
var anchorSeed = maphash.MakeSeed()

// smallAnchorSet is the number of names below which lookups scan linearly.
const smallAnchorSet = 16

func (a *anchorSet) len() int { return len(a.ends) }

// reset removes all names, retaining allocated memory unless it is large.
func (a *anchorSet) reset() {
	if cap(a.buf) > maxRetainedBufferSize || cap(a.ends) > maxRetainedBufferSize/8 ||
		cap(a.table) > maxRetainedBufferSize/4 {
		*a = anchorSet{}
	}
	a.truncate(0)
}

func (a *anchorSet) name(i int) string {
	start := 0
	if i > 0 {
		start = a.ends[i-1]
	}
	return unsafeString(a.buf[start:a.ends[i]])
}

// truncate removes the names added after the first n.
func (a *anchorSet) truncate(n int) {
	if n >= len(a.ends) {
		return
	}
	if n == 0 {
		a.buf = a.buf[:0]
	} else {
		a.buf = a.buf[:a.ends[n-1]]
	}
	a.ends = a.ends[:n]
	a.hashes = a.hashes[:n]
	a.rehash()
}

// rehash rebuilds the hash table for the current names, with a load
// factor of at most one half.
func (a *anchorSet) rehash() {
	n := len(a.ends)
	if n < smallAnchorSet {
		a.table = a.table[:0]
		return
	}
	size := 4 * smallAnchorSet
	for size < 2*n {
		size *= 2
	}
	if cap(a.table) < size {
		a.table = make([]int32, size)
	} else {
		a.table = a.table[:size]
		clear(a.table)
	}
	mask := uint32(size - 1)
	for k, h := range a.hashes {
		i := h & mask
		for a.table[i] != 0 {
			i = (i + 1) & mask
		}
		a.table[i] = int32(k + 1)
	}
}

// find reports whether name, whose hash is h, is in the set, and returns
// the free table slot where it would be inserted when a table is in use.
func (a *anchorSet) find(name string, h uint32) (found bool, slot uint32) {
	if len(a.table) == 0 {
		for k, kh := range a.hashes {
			if kh == h && a.name(k) == name {
				return true, 0
			}
		}
		return false, 0
	}
	mask := uint32(len(a.table) - 1)
	for i := h & mask; ; i = (i + 1) & mask {
		k := int(a.table[i]) - 1
		if k < 0 {
			return false, i
		}
		if a.hashes[k] == h && a.name(k) == name {
			return true, i
		}
	}
}

// has reports whether name is in the set.
func (a *anchorSet) has(name string) bool {
	found, _ := a.find(name, uint32(maphash.String(anchorSeed, name)))
	return found
}

// add adds name to the set if it is not already present.
func (a *anchorSet) add(name string) {
	h := uint32(maphash.String(anchorSeed, name))
	found, slot := a.find(name, h)
	if found {
		return
	}
	a.buf = append(a.buf, name...)
	a.ends = append(a.ends, len(a.buf))
	a.hashes = append(a.hashes, h)
	switch n := len(a.ends); {
	case n < smallAnchorSet:
	case 2*n > len(a.table):
		a.rehash()
	default:
		a.table[slot] = int32(n)
	}
}
