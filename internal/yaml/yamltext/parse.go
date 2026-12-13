// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"
	"unsafe"
)

// This file implements the parser. It turns the input into a sequence of
// events (document boundaries, collection boundaries, scalars and aliases)
// following the productions of the YAML 1.2.2 specification.
//
// The parser is a state machine over an explicit stack of frames, one per
// open document, collection or flow pair, so nesting is bounded only by
// memory and the depth limit of the Decoder. Each step produces at most
// one event. The Decoder takes events from a queue, which fill refills a
// batch at a time once it is empty; next produces a single event. Block
// structure is tracked through the column of the entries of each block
// collection. An implicit key is recognized by looking ahead on the
// current line for a ':' indicator.

// eventType is the type of a parser event.
type eventType uint8

const (
	evNone eventType = iota
	evStreamEnd
	evDocStart
	evDocEnd
	evScalar
	evAlias
	evMapStart
	evMapEnd
	evSeqStart
	evSeqEnd
)

// textPos is a position in the input.
type textPos struct {
	off       int64 // byte offset
	line, col int   // 1-based line and byte column
}

// event is an event produced by the parser.
type event struct {
	typ      eventType
	kind     Kind        // resolved kind (set by the Decoder)
	style    Style       // presentation style
	class    numberClass // number class of a KindNumber scalar
	explicit bool        // whether a document start or end has an explicit marker
	value    []byte
	tag      string
	anchor   string
	pos      textPos // start of the node including its properties
	end      int64   // offset after the event
}

// frameKind is the kind of construct represented by a frame.
type frameKind uint8

const (
	frameDocument frameKind = iota
	frameBlockSeq
	frameBlockMap
	frameFlowSeq
	frameFlowMap
	frameFlowPair // single pair mapping within a flow sequence
)

// parseState is the state of a frame.
type parseState uint8

const (
	psDocPrefix parseState = iota // before a document or the end of the stream
	psDocRoot                     // at the root node of a document
	psDocEnd                      // after the root node of a document
	psStreamEnd                   // at the end of the stream

	psBlockSeqFirst // at the "-" of the first entry
	psBlockSeqNext  // before a following entry

	psBlockMapFirst         // at the first key
	psBlockMapKey           // before a following key
	psBlockMapValue         // before the ':' of an implicit entry
	psBlockMapExplicitValue // before the optional value of an explicit entry

	psFlowSeqEntry // before an entry or the closing ']'
	psFlowSeqNext  // after an entry

	// Flow mappings and the single pair mappings of flow sequences share
	// these states.
	psFlowMapEntry       // before an entry or the closing '}' (mappings only)
	psFlowMapImplicitKey // at an implicit key found by probeKey (pairs only)
	psFlowMapExplicitKey // after the '?' of an explicit key
	psFlowMapColon       // after a key
	psFlowMapValue       // after the ':' value indicator
	psFlowMapNext        // after an entry
)

// nodeCtx holds flags describing the context of a node being parsed.
type nodeCtx uint8

const (
	// ctxFlow marks flow context, where flow indicators end plain scalars.
	ctxFlow nodeCtx = 1 << iota
	// ctxKey marks an implicit key, which is limited to a single line.
	ctxKey
	// ctxCompact allows a block collection to start on the line of the
	// preceding indicator ([185] s-l+block-indented).
	ctxCompact
	// ctxSeqSpace allows a block sequence to be indented at the level of
	// its parent mapping ([201] seq-space).
	ctxSeqSpace
)

func (c nodeCtx) flow() bool { return c&ctxFlow != 0 }

// frame is an entry of the parser stack.
type frame struct {
	kind  frameKind
	state parseState
	// indent is the column of the entries of a block collection,
	// the minimum indentation of continuation lines within flow
	// collections, or the line of the "---" marker of a document.
	indent int
}

// props holds the properties of a node.
type props struct {
	set    bool
	hasTag bool
	tag    string
	anchor string
	pos    textPos
	line   int
}

// noProps is the empty set of properties, which must not be modified.
var noProps props

// queueSize is the maximum number of events that fill parses in a batch.
const queueSize = 32

// maxQueuedScratch is the amount of scratch content after which fill ends a
// batch, so that queued events do not hold large scratch buffers.
const maxQueuedScratch = 16 << 10

// parser is the syntactic parser of a YAML stream.
type parser struct {
	input
	frames  []frame
	ev      *event // the event being parsed
	emitted bool
	probe   probeCache
	spans   flowSpans

	// queue[head:n] holds the parsed events not taken yet, and qerr is the
	// error that follows them. Queued events hold slices of buf, scratch
	// and fixBuf, so these are compacted or truncated only when the queue
	// is refilled; scanners append to scratch. used is the number of queue
	// entries that may hold references to the input. While fill runs, n is
	// the index of the event being parsed and lim the size of the batch.
	queue   [queueSize]event
	head, n int
	lim     int
	used    int
	qerr    error
	stop    bool // whether the batch must end after the current event

	lastLine int  // line of the most recently consumed token
	lastJSON bool // whether the last node was a quoted scalar or flow collection

	// Document state.
	directives    bool        // whether directives precede the current document
	yamlDirective bool        // whether a %YAML directive was seen
	handles       []tagHandle // %TAG directives

	scratch []byte            // scalar content changed by escaping or folding (see setScratch)
	fixBuf  []byte            // scalar content with invalid UTF-8 replaced
	tagBuf  []byte            // resolved tag being built
	strs    map[string]string // interned tags and anchors
}

// resetParser prepares the parser to read a new stream.
func (p *parser) resetParser(b []byte, r io.Reader, limit int64, allowInvalid bool) {
	p.resetInput(b, r, limit, allowInvalid)
	if cap(p.frames) > maxRetainedBufferSize/int(unsafe.Sizeof(frame{})) {
		p.frames = nil
	}
	if cap(p.handles) > maxInterned {
		p.handles = nil
	}
	p.frames = append(p.frames[:0], frame{kind: frameDocument, state: psDocPrefix})
	p.probe = probeCache{off: -1, plainStart: -1}
	p.spans.reset()
	clear(p.queue[:p.used])
	p.ev, p.head, p.n, p.used, p.qerr = nil, 0, 0, 0, nil
	p.lastLine, p.lastJSON = 0, false
	p.directives, p.yamlDirective = false, false
	p.handles = p.handles[:0]
	if cap(p.scratch) > maxRetainedBufferSize {
		p.scratch = nil
	}
	if cap(p.fixBuf) > maxRetainedBufferSize {
		p.fixBuf = nil
	}
	if cap(p.tagBuf) > maxRetainedBufferSize {
		p.tagBuf = nil
	}
	if len(p.strs) >= maxInterned {
		p.strs = nil
	}
}

// errAt returns a syntax error with the given message at index i of the
// buffer.
func (p *parser) errAt(i int, msg string) error {
	return newDecodeError(p.errPos(i), errors.New(msg))
}

// errorAt returns a syntax error for err at index i of the buffer.
func (p *parser) errorAt(i int, err error) error {
	return newDecodeError(p.errPos(i), err)
}

// errPos returns the position of index i of the buffer. An index beyond
// the buffer gets the line and column of its end.
func (p *parser) errPos(i int) textPos {
	line, col := p.position(min(i, len(p.buf)))
	return textPos{off: p.offset(i), line: line, col: col}
}

// posAt returns the position of index i, which must be on the current line.
func (p *parser) posAt(i int) textPos {
	return textPos{off: p.offset(i), line: p.line, col: i - p.lineStart + 1}
}

// next parses the next event into *p.ev, the first entry of the queue.
// It is used instead of the queue by the parser that records anchored
// nodes again (see resume).
func (p *parser) next() error {
	if p.fill(1); p.n == 0 {
		return p.qerr
	}
	return nil
}

// fill parses up to limit events into the queue, which must be empty, and
// sets qerr if parsing fails after them.
//
// A batch ends (stop) after the events of document boundaries and the
// first and last events of the root node of a document, so that the events
// of a batch belong to the document whose state (tag handles, byte limit)
// the parser holds, and so that by the end of a document the parser has
// read no more of an io.Reader than it would one event at a time (within a
// document it may read ahead). It also ends after the start of an anchored
// collection of in-memory input, so that the Decoder can take a checkpoint
// of the parser right after it (see openAnchor), and once the scratch
// buffers grow large (see setScratch).
func (p *parser) fill(limit int) {
	if p.owned {
		p.compact()
	}
	p.scratch, p.fixBuf = p.scratch[:0], p.fixBuf[:0]
	p.head, p.n, p.lim, p.stop = 0, 0, limit, false
batch:
	for p.n < limit {
		ev := &p.queue[p.n]
		*ev = event{}
		p.ev = ev
		p.emitted = false
		p.quoteStart, p.quoteEnd = 0, 0
		for !p.emitted {
			if err := p.step(); err != nil {
				p.qerr = p.stepError(err)
				break batch
			}
		}
		// A step that parses two events (see sameLineValue) leaves p.ev
		// at the second, the first needing no finishing.
		ev = p.ev
		if p.checked < p.pos || p.rdErr != nil || p.limitHit || p.sawInvalid || ev.typ == evStreamEnd {
			if err := p.finishStep(); err != nil {
				p.qerr = err
				break
			}
		}
		p.n++
		if p.stop {
			break
		}
	}
	p.used = max(p.used, p.n)
}

// setScratch records out, the scratch buffer with content appended to it,
// and ends the batch of events once it holds much content.
func (p *parser) setScratch(out []byte) {
	p.scratch = out
	if len(out) > maxQueuedScratch {
		p.stop = true
	}
}

// stepError returns the error to report for an error of a step. If a read
// error or the byte limit cut the input short, the parser fails where the
// input stops, so stepError reports that cause instead.
func (p *parser) stepError(err error) error {
	switch {
	case p.rdErr != nil:
		return p.rdErr
	case p.limitHit:
		return p.errorAt(len(p.buf), errInputLimit)
	}
	return err
}

// finishStep handles the uncommon conditions at the end of a step: read
// errors, the byte limit, characters that need validation and invalid
// UTF-8 to be replaced.
func (p *parser) finishStep() error {
	if p.rdErr != nil || p.limitHit {
		return p.stepError(nil)
	}
	end := p.pos
	if p.ev.typ == evStreamEnd {
		end = len(p.buf)
	}
	if p.checked < end {
		if i, err := p.validate(end); err != nil {
			return p.errorAt(i, err)
		}
	}
	if p.sawInvalid && (p.ev.typ == evScalar || p.ev.typ == evAlias) && !utf8.Valid(p.ev.value) {
		n := len(p.fixBuf)
		p.fixBuf = appendValidUTF8Bytes(p.fixBuf, p.ev.value)
		p.ev.value = p.fixBuf[n:len(p.fixBuf):len(p.fixBuf)]
		if len(p.fixBuf) > maxQueuedScratch {
			p.stop = true
		}
	}
	return nil
}

// step advances the state machine of the innermost frame.
// It may or may not emit an event.
func (p *parser) step() error {
	n := len(p.frames)
	if n == 0 {
		// The parser of a zero Decoder reads an empty stream.
		p.stop = true
		p.emitAt(evStreamEnd, StyleAny, p.posAt(p.pos))
		return nil
	}
	f := &p.frames[n-1]
	// A batch of events ends in the states of a document frame (see fill).
	switch f.state {
	case psDocPrefix:
		p.stop = true
		return p.docPrefix(f)
	case psDocRoot:
		p.stop = true
		f.state = psDocEnd
		return p.blockNode(-1, f.indent, 0)
	case psDocEnd:
		p.stop = true
		return p.docEnd(f)
	case psStreamEnd:
		p.stop = true
		p.emitAt(evStreamEnd, StyleAny, p.posAt(p.pos))
		return nil
	case psBlockSeqFirst, psBlockSeqNext:
		return p.blockSeq(f)
	case psBlockMapFirst, psBlockMapKey:
		return p.blockMapKey(f)
	case psBlockMapValue:
		return p.blockMapValue(f)
	case psBlockMapExplicitValue:
		return p.blockMapExplicitValue(f)
	case psFlowSeqEntry, psFlowSeqNext:
		return p.flowSeq(f)
	case psFlowMapEntry, psFlowMapImplicitKey, psFlowMapExplicitKey, psFlowMapColon, psFlowMapValue, psFlowMapNext:
		return p.flowMap(f)
	}
	panic("yaml: invalid parser state")
}

// consume moves past n bytes of a token on the current line.
func (p *parser) consume(n int) {
	p.consumeTo(p.pos + n)
}

// consumeTo moves past a token on the current line that ends at index i
// and records the line for the checks of content following a node.
func (p *parser) consumeTo(i int) {
	p.pos = i
	p.lastLine = p.line
}

// emitAt emits an event without content at the given position.
func (p *parser) emitAt(typ eventType, style Style, at textPos) {
	ev := p.ev
	ev.typ = typ
	ev.kind = eventKinds[typ]
	ev.style = style
	ev.pos = at
	ev.end = p.offset(p.pos)
	p.emitted = true
	p.lastJSON = typ == evMapEnd || typ == evSeqEnd
}

// emitNode emits the start of a node with the given properties.
func (p *parser) emitNode(typ eventType, style Style, value []byte, pr *props, at textPos) {
	ev := p.ev
	if pr.set {
		at = pr.pos
		ev.tag = pr.tag
		ev.anchor = pr.anchor
		if pr.anchor != "" && typ != evScalar && !p.owned {
			p.stop = true
		}
	}
	ev.typ = typ
	ev.kind = eventKinds[typ]
	ev.style = style
	ev.value = value
	ev.pos = at
	ev.end = p.offset(p.pos)
	p.emitted = true
	p.lastJSON = style == StyleSingleQuoted || style == StyleDoubleQuoted
	if typ == evScalar && !pr.hasTag {
		// The kind of an untagged scalar follows from its style and
		// content under the core schema; tagged scalars are resolved
		// and validated by the Decoder.
		ev.kind, ev.class = resolveUntagged(style, unsafeString(value))
	}
}

// emitPlain emits a plain scalar without properties ending at index end,
// as emitNode would.
func (p *parser) emitPlain(value []byte, at textPos, end int) {
	ev := p.ev
	ev.typ = evScalar
	ev.style = StylePlain
	ev.value = value
	ev.pos = at
	ev.end = p.offset(end)
	ev.kind, ev.class = resolvePlainClass(unsafeString(value))
	p.emitted = true
	p.lastJSON = false
}

// eventKinds are the token kinds of events whose kind is implied by the
// event type.
var eventKinds = [...]Kind{
	evMapStart: KindBeginMapping,
	evMapEnd:   KindEndMapping,
	evSeqStart: KindBeginSequence,
	evSeqEnd:   KindEndSequence,
	evAlias:    KindAlias,
}

// emitEmpty emits an empty plain scalar ([106] e-node).
func (p *parser) emitEmpty(pr *props, at textPos) error {
	p.emitNode(evScalar, StylePlain, nil, pr, at)
	p.ev.end = p.ev.pos.off
	if pr.set {
		p.ev.end = p.offset(p.pos)
	}
	return nil
}

// push pushes a new frame. Callers must not use pointers to frames
// obtained before the call.
func (p *parser) push(kind frameKind, state parseState, indent int) {
	p.frames = append(p.frames, frame{kind: kind, state: state, indent: indent})
}

// pop pops the innermost frame and emits its end event. The end of a
// flow collection is consumed first.
func (p *parser) pop() error {
	f := p.frames[len(p.frames)-1]
	p.frames = p.frames[:len(p.frames)-1]
	if len(p.frames) == 1 {
		p.stop = true // the end of the root node
	}
	typ := evMapEnd
	if f.kind == frameBlockSeq || f.kind == frameFlowSeq {
		typ = evSeqEnd
	}
	at := p.posAt(p.pos)
	if f.kind == frameFlowSeq || f.kind == frameFlowMap {
		p.consume(1)
	}
	p.emitAt(typ, StyleAny, at)
	if f.kind == frameBlockSeq || f.kind == frameBlockMap {
		p.lastJSON = false
	}
	return nil
}

// resetDocument resets the directives in effect at the end of a document,
// at pos, and restarts the count of the byte limit for the next document.
func (p *parser) resetDocument() {
	p.directives, p.yamlDirective = false, false
	p.handles = p.handles[:0]
	if p.limit > 0 {
		p.restartLimit(p.offset(p.pos))
	}
}

// docPrefix parses the stream between documents: byte order marks,
// comments, directives and document markers, up to the start of the next
// document ([202] l-document-prefix, [209] l-directive-document).
func (p *parser) docPrefix(f *frame) error {
	for {
		p.skipSpace()
		i := p.pos
		if i >= len(p.buf) {
			if p.directives {
				return p.errAt(i, "directives must be followed by a document start marker '---'")
			}
			f.state = psStreamEnd
			return nil
		}
		if p.bomAt(i) {
			// [202] l-document-prefix starts with at most one byte order
			// mark, and a byte order mark must not appear elsewhere (5.2).
			if i != p.lineStart || p.bomAt(i-3) {
				return p.errAt(i, "byte order mark not at the start of a document")
			}
			if err := p.skipBOM(); err != nil {
				return err
			}
			continue
		}
		if i == p.lineStart && p.buf[i] == '%' {
			if err := p.directive(); err != nil {
				return err
			}
			continue
		}
		if p.atDocMarker(i) {
			p.consume(3)
			if p.buf[i] == '-' {
				if p.limit > 0 {
					// The count of the byte limit restarts at the start
					// marker of a document.
					p.restartLimit(p.offset(i))
				}
				f.state, f.indent = psDocRoot, p.line
				p.emitAt(evDocStart, StyleAny, p.posAt(i))
				p.ev.explicit = true
				return nil
			}
			if p.directives {
				return p.errAt(i, "directives must be followed by a document start marker '---'")
			}
			if p.skipInline() {
				return p.errAt(p.pos, "unexpected content after document end marker")
			}
			continue
		}
		if p.directives {
			return p.errAt(i, "directives must be followed by a document start marker '---'")
		}
		f.state, f.indent = psDocRoot, 0
		p.emitAt(evDocStart, StyleAny, p.posAt(i))
		p.ev.end = p.ev.pos.off
		return nil
	}
}

// skipBOM moves past a byte order mark at pos, at the start of a line,
// which may precede a document. validate rejects byte order marks, so
// skipBOM validates the characters before it and marks it as valid.
func (p *parser) skipBOM() error {
	i := p.pos
	if p.checked < i {
		if j, err := p.validate(i); err != nil {
			return p.errorAt(j, err)
		}
	}
	p.pos = i + 3
	p.checked = max(p.checked, p.pos)
	p.lineStart = p.pos // columns are counted after the byte order mark
	p.indentLine = 0
	return nil
}

// docEnd parses the end of a document after its root node.
func (p *parser) docEnd(f *frame) error {
	p.skipSpace()
	i := p.pos
	if p.atDocMarker(i) && p.buf[i] == 0xEF && p.buf[i+3] == '.' {
		// A byte order mark before a document end marker ([211]). One
		// before "---" is left to docPrefix.
		if err := p.skipBOM(); err != nil {
			return err
		}
		i = p.pos
	}
	switch {
	case i >= len(p.buf):
	case p.atDocMarker(i) && p.buf[i] == '.':
		p.consume(3)
		if p.skipInline() {
			return p.errAt(p.pos, "unexpected content after document end marker")
		}
		f.state = psDocPrefix
		p.resetDocument()
		p.emitAt(evDocEnd, StyleAny, p.posAt(i))
		p.ev.explicit = true
		return nil
	case p.atDocMarker(i):
	default:
		return p.unexpected(i)
	}
	f.state = psDocPrefix
	p.resetDocument()
	p.emitAt(evDocEnd, StyleAny, p.posAt(i))
	p.ev.end = p.ev.pos.off
	return nil
}

// unexpected returns an error for unexpected content at index i.
func (p *parser) unexpected(i int) error {
	switch {
	case p.line == p.lastLine && p.buf[i] == ':':
		return p.errAt(i, "mapping values are not allowed in this context")
	case p.line == p.lastLine:
		return p.errAt(i, "unexpected content after node")
	}
	return p.errAt(i, "invalid indentation or unexpected content")
}

// blockNode parses a node in block context ([196] s-l+block-node) and emits
// its first event. parent is the indentation of the parent collection (-1
// for a document root). indLine is the line of the preceding indicator
// ("-", "?", ":" or "---"), or 0 if there is none. The ctxCompact and
// ctxSeqSpace flags of ctx apply.
func (p *parser) blockNode(parent, indLine int, ctx nodeCtx) error {
	start := p.pos
	at := p.posAt(start)
	var pr props
	p.skipSpace()
	for {
		i := p.pos
		if i >= len(p.buf) || p.atDocMarker(i) {
			return p.emitEmpty(&pr, at)
		}
		c := p.buf[i]
		col := i - p.lineStart
		sameLine := p.line == indLine
		if !sameLine {
			ind := p.lineIndent()
			if ind < parent || ind == parent && !(ctx&ctxSeqSpace != 0 && c == '-' && col == ind && p.blankOrEnd(i+1)) {
				return p.emitEmpty(&pr, at)
			}
		}

		// A block collection, unless properties precede it on the same line
		// (in which case they belong to the first key, or are invalid).
		if !pr.set || pr.line != p.line {
			inline := sameLine && ctx&ctxCompact == 0 // a collection is invalid here
			if kind, ok := p.blockCollection(i, inline); ok {
				switch {
				case inline && kind == frameBlockSeq:
					return p.errAt(i, "block sequence entries are not allowed in this context")
				case inline:
					return p.errAt(i, "block mapping is not allowed in this context")
				case sameLine && bytes.IndexByte(p.buf[start:i], '\t') >= 0, !sameLine && col != p.lineIndent():
					return p.errAt(i, "tab character used for indentation")
				}
				if kind == frameBlockSeq {
					p.push(kind, psBlockSeqFirst, col)
					p.emitNode(evSeqStart, StyleBlock, nil, &pr, p.posAt(i))
				} else {
					p.push(kind, psBlockMapFirst, col)
					p.emitNode(evMapStart, StyleBlock, nil, &pr, p.posAt(i))
				}
				return nil
			}
		}
		if c != '&' && c != '!' {
			break
		}
		if err := p.properties(&pr, false); err != nil {
			return err
		}
		p.skipSpace()
	}

	// [197] s-l+flow-in-block or [199] s-l+block-scalar
	i := p.pos
	switch c := p.buf[i]; c {
	case '|', '>':
		at := p.posAt(i)
		val, style, err := p.scanBlockScalar(parent)
		if err != nil {
			return err
		}
		p.emitNode(evScalar, style, val, &pr, at)
		p.ev.end = p.offset(p.pos)
		p.lastLine = 0 // pos is at the start of the line after the scalar
		return nil
	case '*':
		if pr.set {
			return p.errAt(i, "an alias must not have properties")
		}
		return p.alias()
	}
	return p.flowContent(&pr, parent+1, 0)
}

// blockCollection reports whether a block sequence or mapping starts at
// index i. Unless implicit keys are excluded (where a collection is invalid
// anyway), this looks ahead for an implicit key.
func (p *parser) blockCollection(i int, noKey bool) (frameKind, bool) {
	switch c := p.buf[i]; {
	case c == '-' && p.blankOrEnd(i+1):
		return frameBlockSeq, true
	case c == '?' && p.blankOrEnd(i+1):
		return frameBlockMap, true
	case !noKey && p.probeKey(i, false):
		return frameBlockMap, true
	}
	return 0, false
}

// flowContent parses [156] ns-flow-content at pos with the given properties.
// Continuation lines must be indented by minIndent spaces. In flow context
// (ctxFlow) flow indicators end plain scalars, and an implicit key (ctxKey)
// is limited to a single line.
func (p *parser) flowContent(pr *props, minIndent int, ctx nodeCtx) error {
	i := p.pos
	at := p.posAt(i)
	c := p.buf[i]
	if scanClass[c]&(chIndicator|chWhite|chBreak) == 0 {
		// A plain scalar starting with a character that is not an
		// indicator ([126] ns-plain-first), the most common node.
		val, end := p.scanPlain(minIndent, ctx)
		if !pr.set {
			p.emitPlain(val, at, end)
			return nil
		}
		p.emitNode(evScalar, StylePlain, val, pr, at)
		p.ev.end = p.offset(end)
		return nil
	}
	var val []byte
	var err error
	switch c {
	case '[':
		p.consume(1)
		p.push(frameFlowSeq, psFlowSeqEntry, minIndent)
		p.emitNode(evSeqStart, StyleFlow, nil, pr, at)
		return nil
	case '{':
		p.consume(1)
		p.push(frameFlowMap, psFlowMapEntry, minIndent)
		p.emitNode(evMapStart, StyleFlow, nil, pr, at)
		return nil
	case '"':
		if val, err = p.scanDoubleQuoted(minIndent); err != nil {
			return err
		}
		p.quoteStart, p.quoteEnd = i, p.pos
		p.emitNode(evScalar, StyleDoubleQuoted, val, pr, at)
		return nil
	case '\'':
		if val, err = p.scanSingleQuoted(minIndent); err != nil {
			return err
		}
		p.quoteStart, p.quoteEnd = i, p.pos
		p.emitNode(evScalar, StyleSingleQuoted, val, pr, at)
		return nil
	case '|', '>':
		if ctx.flow() {
			return p.errAt(i, "block scalars are not allowed in flow context")
		}
	}
	if !plainFirst(p.buf, i, ctx.flow()) {
		return p.errAt(i, "unexpected character "+describeChar(p.buf[i:]))
	}
	val, end := p.scanPlain(minIndent, ctx)
	p.emitNode(evScalar, StylePlain, val, pr, at)
	p.ev.end = p.offset(end)
	return nil
}

// describeChar returns a quoted description of the character at b[0].
func describeChar(b []byte) string {
	r, _ := utf8.DecodeRune(b)
	if !isPrintable(r) || r == utf8.RuneError {
		if r < utf8.RuneSelf || r == utf8.RuneError {
			return hexByte(b[0])
		}
		return fmt.Sprintf("%U", r)
	}
	return "'" + string(r) + "'"
}

// alias parses a [104] c-ns-alias-node at pos.
func (p *parser) alias() error {
	at := p.posAt(p.pos)
	name, err := p.scanAnchor()
	if err != nil {
		return err
	}
	p.ev.value = name
	p.emitAt(evAlias, StyleAny, at)
	return nil
}

// properties parses [96] c-ns-properties at pos into pr. Properties on the
// same line separated by white space are parsed together; callers may call
// it again for properties on a following line.
func (p *parser) properties(pr *props, flow bool) error {
	if !pr.set {
		pr.set = true
		pr.pos = p.posAt(p.pos)
	}
	pr.line = p.line
	for {
		start := p.pos
		switch p.at(start) {
		case '&':
			if pr.anchor != "" {
				return p.errAt(start, "a node must not have more than one anchor")
			}
			name, err := p.scanAnchor()
			if err != nil {
				return err
			}
			pr.anchor = p.intern(name)
		case '!':
			if pr.hasTag {
				return p.errAt(start, "a node must not have more than one tag")
			}
			tag, err := p.scanTag()
			if err != nil {
				return err
			}
			pr.tag, pr.hasTag = tag, true
		default:
			return nil
		}
		if !p.blankOrEnd(p.pos) && !(flow && scanClass[p.buf[p.pos]]&chFlow != 0) {
			return p.errAt(p.pos, "node property must be followed by white space")
		}
		j := skipWhite(p.buf, p.pos)
		if c := p.at(j); c != '&' && c != '!' {
			return nil
		}
		p.pos = j
	}
}

// probeKey reports whether an implicit key starts at index i: a node on the
// current line, at most 1024 characters long, followed by the ':' value
// indicator ([154] ns-s-implicit-yaml-key, [155] c-s-implicit-json-key).
// The length limit bounds the lookahead, and so the work done for each
// node (such as for deeply nested flow collections).
func (p *parser) probeKey(i int, flow bool) bool {
	// The result for the same position is cached, since a key is probed
	// both when its mapping starts and when the key itself is read.
	off := p.offset(i)
	if off == p.probe.off && flow == p.probe.flow {
		return p.probe.ok
	}
	ok := p.probeKeyAt(i, flow)
	p.probe.off, p.probe.flow, p.probe.ok = off, flow, ok
	return ok
}

// probeCache caches the result of probeKey.
type probeCache struct {
	off  int64 // offset of the last probed position, or -1
	flow bool
	ok   bool
	// plainStart and plainEnd are the offsets of the content of a plain
	// key found by the last successful probe, reused to scan the key.
	plainStart, plainEnd int64
	plainFlow            bool
}

func (p *parser) probeKeyAt(i int, flow bool) bool {
	// Look ahead within the first 1024 bytes and, only if they hold
	// multi-byte characters, within the first 1024 characters.
	buf := p.buf
	lim := min(len(buf), i+maxImplicitKeyLen+1)
	p.spans.base = p.base
	r := p.spans.probeColon(buf[:lim], i, flow)
	// A ':' at the end of the window may be followed by a character that
	// continues a plain key, which is then longer than the window.
	if (r.hit || r.colon == lim-1) && lim < len(buf) && !isASCII(buf[i:lim]) {
		r = p.spans.probeColon(buf[:i+runeOffset(buf[i:], maxImplicitKeyLen+1)], i, flow)
	}
	// A plain scalar that ended right before a terminator within the
	// window surely ends there, so its end is reusable even if this is no
	// key.
	if e := r.plainEnd; r.plainStart >= 0 && e < lim-1 && !spaceOrTab(buf[e]) {
		p.probe.plainStart, p.probe.plainEnd = p.offset(r.plainStart), p.offset(e)
		p.probe.plainFlow = flow
	}
	colon := r.colon
	switch {
	case colon < 0:
		return false
	case colon-i > maxImplicitKeyLen && utf8.RuneCount(buf[i:colon]) > maxImplicitKeyLen:
		// [154], [155] The key, its properties and the white space before
		// ':' are at most 1024 characters altogether.
		return false
	case r.json && flow:
		return true // [149] c-ns-flow-map-adjacent-value
	case !p.blankOrEnd(colon+1) && !(flow && scanClass[buf[colon+1]]&chFlow != 0):
		return false
	}
	return true
}

// colonProbe is the result of probeColon.
type colonProbe struct {
	colon int  // index of the ':' following the node, or -1
	json  bool // whether the node is JSON-like (a quoted scalar or flow collection)
	hit   bool // on failure, whether the end of the window was reached
	// plainStart and plainEnd delimit the content of a plain scalar node,
	// or plainStart is -1.
	plainStart, plainEnd int
}

// probeColon skips a node on the current line starting at index i of the
// lookahead window b and looks for a following ':'.
func (fs *flowSpans) probeColon(b []byte, i int, flow bool) colonProbe {
	r := colonProbe{colon: -1, plainStart: -1}
	for i < len(b) && (b[i] == '&' || b[i] == '!') {
		if b[i] == '&' {
			i = anchorEnd(b, i+1)
		} else {
			i = tagEnd(b, i)
		}
		i = skipWhite(b, i)
	}
	if i >= len(b) {
		r.hit = true
		return r
	}
	switch c := b[i]; c {
	case '*':
		i = anchorEnd(b, i+1)
	case '"', '\'':
		if i = skipQuotedLine(b, i); i < 0 {
			r.hit = i == -2
			return r
		}
		r.json = true
	case '[', '{':
		// A colon must follow the collection, which may be long and
		// deeply nested, so check for one first.
		if bytes.IndexByte(b[i:], ':') < 0 {
			r.hit = true
			return r
		}
		if i = fs.skip(b, i); i < 0 {
			r.hit = i == -2
			return r
		}
		r.json = true
	default:
		if c == ':' && !plainSafe(b, i+1, flow) {
			break // an empty key
		}
		if !plainFirst(b, i, flow) {
			return r
		}
		r.plainStart = i
		i = plainEnd(b, i, flow)
		r.plainEnd = i
	}
	i = skipWhite(b, i)
	if i >= len(b) || b[i] != ':' {
		r.json, r.hit = false, i >= len(b)
		return r
	}
	r.colon = i
	return r
}

// maxImplicitKeyLen is the maximum length of an implicit key in characters.
const maxImplicitKeyLen = 1024

// isASCII reports whether b holds only ASCII characters.
func isASCII(b []byte) bool {
	for _, c := range b {
		if c >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// runeOffset returns the byte offset of the n-th character of b, or len(b).
func runeOffset(b []byte, n int) int {
	i := 0
	for ; n > 0 && i < len(b); n-- {
		_, size := utf8.DecodeRune(b[i:])
		i += size
	}
	return i
}

// skipQuotedLine returns the index after a quoted scalar starting at index
// i of b that ends on the same line, -1 if it does not, or -2 if the end
// of b is reached.
func skipQuotedLine(b []byte, i int) int {
	q := b[i]
	esc := q
	if q == '"' {
		esc = '\\'
	}
	for i++; i < len(b); i++ {
		if i = quotedRun(b, i, q, esc); i >= len(b) {
			break
		}
		switch c := b[i]; {
		case lineBreak(c):
			return -1
		case c == '\\' && q == '"':
			if i+1 < len(b) && lineBreak(b[i+1]) {
				return -1
			}
			i++
		case c == q:
			if q == '\'' && i+1 < len(b) && b[i+1] == '\'' {
				i++
				continue
			}
			return i + 1
		}
	}
	return -2
}

// flowSpans caches the ends of the flow collections that skipFlowLine found
// while looking ahead for an implicit key, so the lookahead for a
// collection nested in one already skipped does not skip it again. Each
// entry of a flow sequence is looked ahead, because it may be the key of a
// single pair mapping ([150] ns-flow-pair, [155] c-s-implicit-json-key).
// Without the cache, each byte of nested collections would be skipped once
// per enclosing sequence. A collection closed within the window it was
// skipped in ends at the same index in any window holding that end.
type flowSpans struct {
	base  int64      // offset of index 0 of the windows of the current probe
	spans []flowSpan // collections in order of their start, from head on
	head  int
	open  []int32 // indexes into spans of the collections being skipped
}

// flowSpan is the extent of a flow collection, as stream offsets; end is
// -1 if the collection did not end within the window.
type flowSpan struct{ start, end int64 }

func (fs *flowSpans) reset() {
	fs.spans, fs.open, fs.head = fs.spans[:0], fs.open[:0], 0
}

// skip is skipFlowLine for the flow collection at index i of b, using and
// recording the extents of collections. The lookahead moves forward
// through the input, so spans before i are not needed again.
func (fs *flowSpans) skip(b []byte, i int) int {
	off := fs.base + int64(i)
	for fs.head < len(fs.spans) && fs.spans[fs.head].start < off {
		fs.head++
	}
	if fs.head < len(fs.spans) {
		if sp := fs.spans[fs.head]; sp.start == off && sp.end >= 0 {
			if e := int(sp.end - fs.base); e <= len(b) {
				return e
			}
			return -2 // beyond the window, as skipFlowLine finds
		}
	}
	// The collections not skipped yet that start after i are within the
	// collection at i, which is skipped again with a larger window.
	fs.reset()
	return skipFlowLine(b, i, fs)
}

// skipFlowLine returns the index after a flow collection starting at index
// i of b that ends on the same line, -1 if it does not, or -2 if the end
// of b is reached. It recognizes the tokens of the collection, so it skips
// quotes and brackets inside plain scalars. It records the extents of the
// collections in fs.
func skipFlowLine(b []byte, i int, fs *flowSpans) int {
	depth := 0
	afterJSON := false // whether a ':' is an adjacent value indicator
	for i < len(b) {
		c := b[i]
		json := false
		switch {
		case spaceOrTab(c):
			i++
			continue
		case lineBreak(c), c == '#' && spaceOrTab(b[i-1]):
			return -1
		case c == '[' || c == '{':
			fs.open = append(fs.open, int32(len(fs.spans)))
			fs.spans = append(fs.spans, flowSpan{start: fs.base + int64(i), end: -1})
			depth++
			i++
		case c == ']' || c == '}':
			i++
			fs.spans[fs.open[len(fs.open)-1]].end = fs.base + int64(i)
			fs.open = fs.open[:len(fs.open)-1]
			if depth--; depth == 0 {
				return i
			}
			json = true
		case c == ',':
			i++
		case c == '"' || c == '\'':
			if i = skipQuotedLine(b, i); i < 0 {
				return i
			}
			json = true
		case c == '&' || c == '*':
			i = anchorEnd(b, i+1)
		case c == '!':
			i = tagEnd(b, i)
		case c == ':' && (afterJSON || !plainSafe(b, i+1, true)),
			c == '?' && (i+1 >= len(b) || blankOrBreak(b[i+1])):
			i++
		case plainFirst(b, i, true):
			i = plainEnd(b, i, true)
		default:
			i++
		}
		afterJSON = json
	}
	return -2
}

// blockEntry moves to the next entry of the block collection of f and
// reports whether one follows at the indentation of the collection. If
// indicator is not 0, the entry must start with it and white space: '-'
// for a sequence entry, or ':' for the value of an explicit mapping entry.
// Otherwise the collection (or the explicit entry) ends before pos.
func (p *parser) blockEntry(f *frame, indicator byte) (bool, error) {
	p.skipSpace()
	i := p.pos
	if i >= len(p.buf) || p.atDocMarker(i) {
		return false, nil
	}
	if p.line == p.lastLine {
		return false, p.unexpected(i)
	}
	ind := p.lineIndent()
	switch {
	case ind < f.indent:
		return false, nil
	case ind > f.indent && f.kind == frameBlockSeq:
		return false, p.errAt(i, "invalid indentation of block sequence entry")
	case ind > f.indent:
		return false, p.errAt(i, "invalid indentation of block mapping entry")
	case indicator != 0 && (p.buf[i] != indicator || !p.blankOrEnd(i+1)):
		return false, nil
	case i-p.lineStart != ind:
		return false, p.errAt(i, "tab character used for indentation")
	}
	return true, nil
}

// blockSeq parses the entries of a [183] l+block-sequence.
func (p *parser) blockSeq(f *frame) error {
	if f.state == psBlockSeqNext {
		ok, err := p.blockEntry(f, '-')
		switch {
		case err != nil:
			return err
		case !ok:
			return p.pop()
		}
	}
	f.state = psBlockSeqNext
	indent := f.indent
	p.consume(1)
	return p.blockNode(indent, p.line, ctxCompact)
}

// blockMapKey parses the key of an entry of a [187] l+block-mapping.
func (p *parser) blockMapKey(f *frame) error {
	if f.state == psBlockMapKey {
		ok, err := p.blockEntry(f, 0)
		switch {
		case err != nil:
			return err
		case !ok:
			return p.pop()
		}
	}
	i := p.pos
	indent := f.indent
	if k := p.plainKey(i); k > 0 {
		// Fast path for the common plain key followed by ": ".
		f.state = psBlockMapValue
		at := p.posAt(i)
		p.consumeTo(k)
		p.emitPlain(p.buf[i:k], at, k)
		return p.sameLineValue(f)
	}
	if p.buf[i] == '?' && p.blankOrEnd(i+1) {
		// [189] c-l-block-map-explicit-entry
		f.state = psBlockMapExplicitValue
		p.consume(1)
		return p.blockNode(indent, p.line, ctxCompact|ctxSeqSpace)
	}
	if !p.probeKey(i, false) {
		if p.buf[i] == '-' && p.blankOrEnd(i+1) {
			return p.errAt(i, "block sequence entries are not allowed in a block mapping")
		}
		return p.errAt(i, "expected a mapping key followed by ':'")
	}
	f.state = psBlockMapValue
	return p.implicitKey(indent+1, 0)
}

// plainKey returns the end of a plain implicit key without properties
// starting at index i in block context, or 0 if there is none. It handles
// the common case of probeKey and implicitKey together.
func (p *parser) plainKey(i int) int {
	if scanClass[p.buf[i]]&(chIndicator|chWhite|chBreak) != 0 {
		return 0
	}
	var end int
	if off := p.offset(i); off == p.probe.plainStart && !p.probe.plainFlow {
		end = int(p.probe.plainEnd - p.base) // scanned by probeKey
	} else {
		end = plainEnd(p.buf, i, false)
	}
	j := skipWhite(p.buf, end)
	if j >= len(p.buf) || p.buf[j] != ':' || !p.blankOrEnd(j+1) {
		return 0
	}
	// [154] The key and the white space before ':' are at most 1024
	// characters, as checked by probeKeyAt.
	if j-i > maxImplicitKeyLen && utf8.RuneCount(p.buf[i:j]) > maxImplicitKeyLen {
		return 0
	}
	return end
}

// sameLineValue parses, as the next event of the batch, the value of the
// entry of f whose plain key the current step has just emitted. It does so
// only if the value starts on the line of the key and blockMapValue would
// parse it with inlineValue. The key event must need no finishing by fill:
// the characters up to pos are valid, and no read error or byte limit is
// pending.
func (p *parser) sameLineValue(f *frame) error {
	if p.n+1 >= p.lim || p.stop || p.checked < p.pos || p.sawInvalid || p.rdErr != nil || p.limitHit {
		return nil
	}
	i := skipWhite(p.buf, skipWhite(p.buf, p.pos)+1) // after the ':' found by plainKey
	if !inlineValue(p.buf, i) {
		return nil
	}
	p.n++
	ev := &p.queue[p.n]
	*ev = event{}
	p.ev = ev
	f.state = psBlockMapKey
	p.pos = i
	return p.flowContent(&noProps, f.indent+1, 0)
}

// implicitKey parses an implicit key at pos, which probeKey has
// recognized, and emits its first event. Only the ctxFlow flag of ctx
// applies.
func (p *parser) implicitKey(minIndent int, ctx nodeCtx) error {
	var pr props
	at := p.posAt(p.pos)
	flow := ctx.flow()
	if c := p.buf[p.pos]; c == '&' || c == '!' {
		if err := p.properties(&pr, flow); err != nil {
			return err
		}
		p.pos = skipWhite(p.buf, p.pos)
	}
	i := p.pos
	switch c := p.buf[i]; {
	case c == ':' && !plainSafe(p.buf, i+1, flow):
		return p.emitEmpty(&pr, at)
	case c == '*':
		if pr.set {
			return p.errAt(i, "an alias must not have properties")
		}
		return p.alias()
	}
	return p.flowContent(&pr, minIndent, ctx|ctxKey)
}

// blockMapValue parses the value of an implicit entry of a block mapping
// ([194] c-l-block-map-implicit-value).
func (p *parser) blockMapValue(f *frame) error {
	p.pos = skipWhite(p.buf, p.pos)
	i := p.pos
	if i >= len(p.buf) || p.buf[i] != ':' {
		return p.errAt(i, "expected ':' after mapping key")
	}
	f.state = psBlockMapKey
	indent := f.indent
	p.consume(1)
	if j := skipWhite(p.buf, p.pos); inlineValue(p.buf, j) {
		p.pos = j
		return p.flowContent(&noProps, indent+1, 0)
	}
	return p.blockNode(indent, p.line, ctxSeqSpace)
}

// inlineValue reports whether index i of b, on the line of the ':' of an
// implicit block mapping entry, starts a plain or quoted scalar or a flow
// collection without properties, which blockNode would parse as
// flowContent does.
func inlineValue(b []byte, i int) bool {
	if i >= len(b) {
		return false
	}
	c := b[i]
	return scanClass[c]&(chIndicator|chWhite|chBreak) == 0 || c == '"' || c == '\'' || c == '[' || c == '{'
}

// blockMapExplicitValue parses the optional value of an explicit entry of
// a block mapping ([191] l-block-map-explicit-value).
func (p *parser) blockMapExplicitValue(f *frame) error {
	f.state = psBlockMapKey
	ok, err := p.blockEntry(f, ':')
	if err != nil {
		return err
	}
	if !ok {
		var pr props
		return p.emitEmpty(&pr, p.posAt(p.pos))
	}
	indent := f.indent
	p.consume(1)
	return p.blockNode(indent, p.line, ctxCompact|ctxSeqSpace)
}

// skipFlow skips separation space within a flow collection whose
// continuation lines must be indented by at least indent spaces.
func (p *parser) skipFlow(indent int) error {
	moved := false
	for !p.skipInline() {
		if p.pos >= len(p.buf) {
			return p.errorAt(p.pos, errInputEnd("flow collection"))
		}
		p.pos = p.nextLine(p.pos)
		moved = true
		if p.atDocMarker(p.pos) {
			return p.errAt(p.pos, "document marker inside flow collection")
		}
	}
	if moved && p.lineIndent() < indent {
		return p.errAt(p.pos, "invalid indentation in flow collection")
	}
	return nil
}

// valueIndicator reports whether index i holds a ':' value indicator in flow
// context ([147] c-ns-flow-map-separate-value): a ':' not followed by an
// ns-plain-safe character or, if adjacent values are allowed because i
// follows a key, any ':' after a JSON-like key ([149]).
func (p *parser) valueIndicator(i int, adjacent bool) bool {
	return p.at(i) == ':' && (adjacent && p.lastJSON || !plainSafe(p.buf, i+1, true))
}

// flowSeq parses the entries of a [137] c-flow-sequence.
func (p *parser) flowSeq(f *frame) error {
	if err := p.skipFlow(f.indent); err != nil {
		return err
	}
	i := p.pos
	c := p.buf[i]
	if f.state == psFlowSeqNext {
		switch c {
		case ',':
			p.consume(1)
			f.state = psFlowSeqEntry
			return nil
		case ']':
		default:
			return p.errAt(i, "expected ',' or ']' in flow sequence")
		}
	}
	switch c {
	case ']':
		return p.pop()
	case ',':
		return p.errAt(i, "unexpected ',' in flow sequence")
	}
	f.state = psFlowSeqNext
	indent := f.indent
	// [150] ns-flow-pair: a single pair mapping
	if c == '?' && p.blankOrEnd(i+1) {
		p.consume(1)
		p.push(frameFlowPair, psFlowMapExplicitKey, indent)
		p.emitAt(evMapStart, StyleFlow, p.posAt(i))
		return nil
	}
	if p.probeKey(i, true) {
		p.push(frameFlowPair, psFlowMapImplicitKey, indent)
		p.emitAt(evMapStart, StyleFlow, p.posAt(i))
		return nil
	}
	return p.flowNode(indent)
}

// flowMap parses the entries of a [140] c-flow-mapping, or the single pair
// mapping of a [150] ns-flow-pair, which ends before the ',' or ']' that
// follows its entry in the flow sequence.
func (p *parser) flowMap(f *frame) error {
	pair := f.kind == frameFlowPair
	indent := f.indent
	switch f.state {
	case psFlowMapImplicitKey:
		f.state = psFlowMapColon
		return p.implicitKey(indent, ctxFlow)
	case psFlowMapNext:
		if pair {
			return p.pop()
		}
	}
	if err := p.skipFlow(indent); err != nil {
		return err
	}
	i := p.pos
	c := p.buf[i]
	end := byte('}')
	if pair {
		end = ']'
	}
	var pr props
	switch f.state {
	case psFlowMapEntry:
		switch c {
		case '}':
			return p.pop()
		case ',':
			return p.errAt(i, "unexpected ',' in flow mapping")
		}
		if c == '?' && p.blankOrEnd(i+1) {
			p.consume(1)
			f.state = psFlowMapExplicitKey
			return nil
		}
		f.state = psFlowMapColon
		if p.valueIndicator(i, false) {
			return p.emitEmpty(&pr, p.posAt(i))
		}
		return p.flowNode(indent)
	case psFlowMapExplicitKey:
		f.state = psFlowMapColon
		if c == ',' || c == end || p.valueIndicator(i, false) {
			return p.emitEmpty(&pr, p.posAt(i))
		}
		return p.flowNode(indent)
	case psFlowMapColon:
		if p.valueIndicator(i, true) {
			p.consume(1)
			f.state = psFlowMapValue
			return nil
		}
		if c != ',' && c != end {
			if pair {
				return p.errAt(i, "expected ':' in flow sequence entry")
			}
			return p.errAt(i, "expected ':' in flow mapping")
		}
		f.state = psFlowMapNext
		return p.emitEmpty(&pr, p.posAt(i))
	case psFlowMapValue:
		f.state = psFlowMapNext
		if c == ',' || c == end {
			return p.emitEmpty(&pr, p.posAt(i))
		}
		return p.flowNode(indent)
	}
	// psFlowMapNext of a mapping
	switch c {
	case ',':
		p.consume(1)
		f.state = psFlowMapEntry
		return nil
	case '}':
		return p.pop()
	}
	return p.errAt(i, "expected ',' or '}' in flow mapping")
}

// flowNode parses a [161] ns-flow-node within a flow collection.
func (p *parser) flowNode(indent int) error {
	var pr props
	at := p.posAt(p.pos)
	for c := p.buf[p.pos]; c == '&' || c == '!'; c = p.buf[p.pos] {
		if err := p.properties(&pr, true); err != nil {
			return err
		}
		if err := p.skipFlow(indent); err != nil {
			return err
		}
	}
	i := p.pos
	switch c := p.buf[i]; {
	case c == '*':
		if pr.set {
			return p.errAt(i, "an alias must not have properties")
		}
		return p.alias()
	case c == ',' || c == ']' || c == '}' || (c == ':' && !plainSafe(p.buf, i+1, true)):
		if !pr.set {
			return p.errAt(i, "unexpected character "+describeChar(p.buf[i:]))
		}
		return p.emitEmpty(&pr, at)
	}
	return p.flowContent(&pr, indent, ctxFlow)
}
