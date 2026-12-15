// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2020 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

package yamltext

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"unsafe"

	"github.com/novabyte/midflight/internal/yaml/internal/yamlflags"
	"github.com/novabyte/midflight/internal/yaml/internal/yamlopts"
)

// Decoder is a streaming decoder for raw YAML tokens and values.
// It is used to read a stream of top-level YAML values, one per document.
//
// ReadToken and ReadValue calls may be interleaved.
// For example, the following YAML value:
//
//	{a: b, c: [d, e]}
//
// can be parsed with the following calls (ignoring errors for brevity):
//
//	d.ReadToken() // {
//	d.ReadToken() // "a"
//	d.ReadToken() // "b"
//	d.ReadToken() // "c"
//	d.ReadToken() // [
//	d.ReadToken() // "d"
//	d.ReadToken() // "e"
//	d.ReadToken() // ]
//	d.ReadToken() // }
//
// The above is one of many possible sequence of calls and may not
// represent the most sensible method to call for any given token/value.
//
// The tokens are the same whatever the presentation style (block or flow)
// of the input.
//
// If a panic unwinds through a method of the Decoder (from the
// [io.Reader]), or through yaml.UnmarshalDecode given the Decoder (from
// user code it calls), the state of the Decoder is unspecified: call
// [Decoder.Reset] or discard it. After a panic through
// yaml.UnmarshalDecode, every read reports an error until the Decoder is
// reset. The Decoder never writes again to a buffer that it passed to a
// reader that panicked.
type Decoder struct {
	s decoderState

	// valueBuf is scratch space used by ReadValue (see value.go).
	valueBuf []byte
}

// decoderState is the internal state of a Decoder.
//
// The parser produces events, including document boundaries, which
// ReadToken and PeekKind do not show. As it commits events, the decoder
// resolves the kind of each scalar, expands aliases and checks the
// structure (duplicate keys and depth).
type decoderState struct {
	yamlopts.Struct
	p parser

	err    error  // sticky error, including io.EOF at the end of the stream
	peeked bool   // whether cur holds the next uncommitted event
	cur    *event // the next event if peeked

	tokens   []stackEntry // level 0 is the stream of documents (empty in a zero Decoder)
	names    []byte       // text of the current key of each open mapping
	keys     keyStack
	dupCheck bool
	expand   bool
	maxDepth int

	// Alias expansion (see alias.go).
	anchors   map[string]int // anchor name to index in ranges (-1 if not recorded)
	ranges    []anchorRange
	arena     []arenaToken // recorded tokens of anchored nodes in the current document
	arenaBuf  []byte       // scalar content of arena tokens
	arenaTags []string     // tags of arena tokens; arenaTags[0] is ""
	lazy      []lazyAnchor // anchored collections recorded only once an alias needs them
	aliasRefs []int        // anchors referred to by the aliases read within lazy anchored nodes
	lazyStack []int        // anchors of the collections open while a lazy node is recorded
	rp        *parser      // parses lazy anchored nodes again
	events    int64        // number of events taken from p before its current batch
	inner     int          // innermost open anchored collection or -1
	recording int          // number of open anchored collections
	eager     int          // number of open anchored collections recorded as they are read
	lazyOpen  int          // number of open anchored collections not recorded yet
	replayPos int          // next arena token to replay
	replayEnd int          // end of the arena tokens to replay
	replayAt  textPos      // position of the alias being replayed
	replayOff int64        // end offset of the alias being replayed
	replayed  int64        // cost of the tokens replayed in the stream
	expanded  int64        // bytes of the tokens replayed in the document (see WithAliasLimit)
	maxExpand int64        // limit of expanded, or 0 for none
	replays   int64        // number of tokens replayed in the document (see maxReplayTokens)
	replayEv  event

	last    textPos // position of the last token read
	lastEnd int64   // offset after the last token read

	cache any // held for package yaml (see export.SetDecoderCache)
}

// stackEntry describes an open level of the token stack.
type stackEntry struct {
	kind      Kind  // 0, '{' or '['
	trusted   bool  // mapping: the consumer detects duplicate keys (see trustKeys)
	length    int64 // number of nodes read at this level
	nameStart int   // offset in names of the current key of a mapping
	anchor    int   // index in ranges of an anchored collection or -1

	// pos is where the collection began or, at level 0, where the root
	// value of the most recently read document began.
	pos textPos
}

var (
	errExtraDocument  = errors.New("unexpected additional document")
	errUndefinedAlias = errors.New("undefined alias")
	errRecursiveAlias = errors.New("alias refers to an enclosing node")
	errSkipEnd        = errors.New("cannot skip the end of a mapping or sequence")
	errAbandoned      = errors.New("cannot read after a panic unwound through the Decoder; call Reset")
)

// NewDecoder constructs a new streaming decoder reading from r.
//
// If r is a [bytes.Buffer], then the decoder parses directly from the
// buffer without first copying the contents to an intermediate buffer.
// Additional writes to the buffer must not occur while the decoder is in
// use.
func NewDecoder(r io.Reader, opts ...Options) *Decoder {
	d := new(Decoder)
	d.Reset(r, opts...)
	return d
}

// abandon is called by package yaml when a panic unwinds through a call
// that read from d. The panic value may hold memory that d lent out and
// must never write again:
//   - a Value from ReadValue (valueBuf);
//   - the text of a token, in the parser's scratch buffers, in the buffer
//     of reader input (also passed to the reader) or in the arena of alias
//     expansion.
//
// So d drops those buffers. Its position is unknown, so every later read
// reports errAbandoned until d is reset. The parser keeps its view of the
// dropped input buffer for positions, but never reads into it again.
func (d *Decoder) abandon() {
	s := &d.s
	d.valueBuf = nil
	s.p.scratch, s.p.fixBuf, s.p.own = nil, nil, nil
	s.arenaBuf = nil
	s.err, s.peeked, s.cur = errAbandoned, false, nil
}

// Reset resets a decoder such that it is reading afresh from r and
// configured with the provided options. Reset must not be called on a
// Decoder passed to the yaml.UnmarshalerFrom.UnmarshalYAMLFrom method or
// the yaml.UnmarshalFromFunc function.
func (d *Decoder) Reset(r io.Reader, opts ...Options) {
	switch {
	case d == nil:
		panic("yaml: invalid nil Decoder")
	case r == nil:
		panic("yaml: invalid nil io.Reader")
	case d.s.Flags.Get(yamlflags.WithinMarshalCall):
		panic("yaml: cannot reset Decoder passed to yaml.UnmarshalerFrom")
	}
	d.reset(nil, r, opts...)
}

// reset resets the decoder and its options (yamlopts.DefaultOptions joined
// with opts).
//
// If r is nil, the decoder reads the complete input from b without copying
// it (b must not be modified while in use). Otherwise it reads from r and
// ignores b. reset(nil, nil), used before returning a Decoder to a pool,
// must drop references to any prior input or reader but keep reasonably
// sized scratch buffers for reuse.
func (d *Decoder) reset(b []byte, r io.Reader, opts ...Options) {
	o := yamlopts.DefaultOptions // avoid mutating d.s.Struct if part of opts
	o.Join(opts...)
	s := &d.s
	s.Struct = o
	if r != nil {
		b = nil
	}
	var limit int64
	if s.Flags.Has(yamlflags.ByteLimit) {
		limit = s.ByteLimit
	}
	s.p.resetParser(b, r, limit, s.Flags.Get(yamlflags.AllowInvalidUTF8))
	s.err, s.peeked, s.cur = nil, false, nil
	if cap(s.tokens) > maxRetainedBufferSize/int(unsafe.Sizeof(stackEntry{})) {
		s.tokens = nil
	}
	s.tokens = append(s.tokens[:0], stackEntry{anchor: -1})
	s.names = s.names[:0]
	s.keys.reset()
	s.dupCheck = !s.Flags.Get(yamlflags.AllowDuplicateKeys)
	s.expand = s.Flags.Get(yamlflags.ExpandAliases)
	s.maxDepth = s.DepthLimitOrDefault()
	s.maxExpand = 0
	if s.Flags.Has(yamlflags.AliasLimit) {
		s.maxExpand = max(s.AliasLimit, 0)
	}
	s.resetDocument()
	s.releaseArena()
	if cap(s.names) > maxRetainedBufferSize {
		s.names = nil
	}
	s.keys.release()
	s.events, s.replayed = 0, 0
	s.replayEv = event{}
	s.last, s.lastEnd = textPos{}, 0
}

// Options returns the options used to construct the decoder and may
// additionally contain semantic options passed to a yaml.UnmarshalDecode
// call.
func (d *Decoder) Options() Options {
	return &d.s.Struct
}

// PeekKind retrieves the next token kind, but does not advance the read
// offset. It returns [KindInvalid] if an error occurs. Errors are sticky:
// the next read call and every later call report the error, so it is the
// caller's responsibility to eventually follow up a PeekKind call with a
// read call to learn the error.
func (d *Decoder) PeekKind() Kind {
	ev, err := d.s.peekToken()
	if err != nil {
		return KindInvalid
	}
	return ev.kind
}

// PeekToken retrieves the next [Token], but does not advance the read
// offset: the next [Decoder.ReadToken] call returns the same token. It
// lets a caller inspect the next token, such as its tag, before deciding
// how to read it. It returns [io.EOF] if there are no more tokens.
//
// The token is valid only until the next call to a method of the Decoder
// other than PeekKind, PeekToken or PeekPosition; use [Token.Clone] to
// keep it. Errors are sticky, as for PeekKind. Errors that depend on where
// the token is read rather than on the token itself, such as a duplicate
// mapping key or exceeding the depth limit, are reported by the read
// call.
func (d *Decoder) PeekToken() (tok Token, err error) {
	ev, err := d.s.peekToken()
	if err != nil {
		return Token{}, err
	}
	tok.kind = ev.kind
	tok.style = ev.style
	tok.tag = ev.tag
	tok.anchor = ev.anchor
	if ev.typ == evScalar || ev.typ == evAlias {
		tok.repr = reprBorrowed
		tok.str = unsafeString(ev.value)
		tok.class = ev.class
	}
	return tok, nil
}

// ReadToken reads the next [Token], advancing the read offset. The
// returned token is only valid until the next Peek, Read, or Skip call. It
// returns [io.EOF] if there are no more tokens.
func (d *Decoder) ReadToken() (tok Token, err error) {
	ev, err := d.s.readToken()
	if err != nil {
		return Token{}, err
	}
	// Assigning the fields one by one lets the compiler build the result
	// in registers instead of copying it through memory.
	tok.kind = ev.kind
	tok.style = ev.style
	tok.tag = ev.tag
	tok.anchor = ev.anchor
	if ev.typ == evScalar || ev.typ == evAlias {
		tok.repr = reprBorrowed
		tok.str = unsafeString(ev.value)
		tok.class = ev.class
	}
	return tok, nil
}

// SkipValue is semantically equivalent to calling [Decoder.ReadValue] and
// discarding the result except that memory is not wasted trying to hold the
// entire result.
func (d *Decoder) SkipValue() error {
	switch d.PeekKind() {
	case KindBeginMapping, KindBeginSequence:
		depth := d.StackDepth()
		for {
			if _, err := d.s.readToken(); err != nil {
				return err
			}
			if d.StackDepth() <= depth {
				return nil
			}
		}
	case KindEndMapping, KindEndSequence:
		return d.nextTokenError(errSkipEnd)
	default:
		_, err := d.s.readToken()
		return err
	}
}

// InputOffset returns the current input byte offset: the location of the
// byte right after the most recently returned token or value.
func (d *Decoder) InputOffset() int64 {
	return d.s.lastEnd
}

// StackDepth returns the depth of the state machine for read YAML data.
// Each level on the stack represents a nested YAML mapping or sequence.
// It is incremented whenever a [KindBeginMapping] or [KindBeginSequence]
// token is encountered and decremented whenever a [KindEndMapping] or
// [KindEndSequence] token is encountered. The depth is zero-indexed, where
// zero represents the top-level stream of documents.
func (d *Decoder) StackDepth() int {
	return max(len(d.s.tokens)-1, 0)
}

// StackIndex returns information about the specified stack level. It must
// be a number between 0 and [Decoder.StackDepth], inclusive. For each
// level, it reports the kind:
//
//   - 0 for a level of zero,
//   - '{' for a level representing a YAML mapping, and
//   - '[' for a level representing a YAML sequence.
//
// It also reports the length of that mapping or sequence. Each key and
// value in a mapping is counted separately, so the effective number of
// entries is half the length. The length at level zero is the number of
// documents read so far.
func (d *Decoder) StackIndex(i int) (Kind, int64) {
	if i == 0 && len(d.s.tokens) == 0 {
		return 0, 0 // a zero Decoder
	}
	e := d.s.tokens[i]
	return e.kind, e.length
}

// StackPointer returns a JSON Pointer (RFC 6901) to the most recently read
// value.
func (d *Decoder) StackPointer() Pointer {
	return d.s.pointer(false)
}

// checkEOF returns nil if the stream has no further documents, a
// [SyntacticError] if another document follows, or any syntax error found
// while looking for one.
func (d *Decoder) checkEOF() error {
	for {
		ev, err := d.s.peekEvent()
		switch {
		case err == io.EOF:
			return nil
		case err != nil:
			return err
		case ev.typ == evDocEnd:
			d.s.peeked = false
			d.s.commit(ev)
			continue
		}
		// A syntax error at the start of the next document takes
		// precedence over the presence of the document.
		err = newDecodeError(ev.pos, errExtraDocument)
		if ev.typ == evDocStart {
			d.s.peeked = false
			d.s.commit(ev)
			if _, err2 := d.s.peekEvent(); err2 != nil && err2 != io.EOF {
				return err2
			}
		}
		return err
	}
}

// lastTokenError returns a SyntacticError for err located at the start of
// the most recently read token, with a pointer to the most recently read
// value (see [Decoder.StackPointer]).
func (d *Decoder) lastTokenError(err error) error {
	return d.s.wrapError(newDecodeError(d.s.last, err), false)
}

// nextTokenError returns a SyntacticError for err located at the start of
// the next token, with a pointer to the most recently read value (see
// [Decoder.StackPointer]). It peeks the next event if needed; if that
// fails, the error is located at the current position of the parser.
func (d *Decoder) nextTokenError(err error) error {
	var at textPos
	if ev, perr := d.s.peekEvent(); perr == nil {
		at = ev.pos
	} else {
		at = d.s.p.posAt(min(d.s.p.pos, len(d.s.p.buf)))
	}
	return d.s.wrapError(newDecodeError(at, err), false)
}

// pointer returns a JSON Pointer to the most recently read value or, if
// next is set, to the value to be read next, like the pointers of jsontext
// for errors with where=+1. While a mapping awaits a key, the next value
// is the mapping itself, since the key is not known yet.
func (d *decoderState) pointer(next bool) Pointer {
	if len(d.tokens) <= 1 {
		return ""
	}
	var b []byte
	for i := 1; i < len(d.tokens); i++ {
		e := d.tokens[i]
		n := e.length
		if next && i == len(d.tokens)-1 {
			switch {
			case e.kind == KindBeginMapping && n&1 == 0:
				return Pointer(b)
			case e.kind == KindBeginSequence:
				n++
			}
		}
		if n == 0 {
			break
		}
		b = append(b, '/')
		switch e.kind {
		case KindBeginMapping:
			end := len(d.names)
			if i+1 < len(d.tokens) {
				end = d.tokens[i+1].nameStart
			}
			b = appendEscapePointerToken(b, unsafeString(d.names[e.nameStart:end]))
		default:
			b = strconv.AppendInt(b, n-1, 10)
		}
	}
	return Pointer(b)
}

// wrapError adds the current location to a syntax error: the most recently
// read value, or the value to be read next if next is set (for errors
// raised while producing it).
func (d *decoderState) wrapError(err error, next bool) error {
	if se, ok := err.(*SyntacticError); ok && se.YAMLPointer == "" {
		se.YAMLPointer = d.pointer(next)
	}
	return err
}

// peekEvent returns the next event without committing it.
// Errors are sticky.
func (d *decoderState) peekEvent() (*event, error) {
	if d.peeked {
		return d.cur, nil
	}
	if d.err != nil {
		return nil, d.err
	}
	ev, err := d.produce()
	if err != nil {
		d.err = d.wrapError(err, true)
		return nil, d.err
	}
	d.cur, d.peeked = ev, true
	return ev, nil
}

// peekToken returns the next event other than a document boundary
// without committing it.
func (d *decoderState) peekToken() (*event, error) {
	if d.peeked {
		if ev := d.cur; ev.typ != evDocStart && ev.typ != evDocEnd {
			return ev, nil
		}
	} else if ev := d.queued(); ev != nil {
		d.cur, d.peeked = ev, true
		return ev, nil
	}
	return d.peekTokenSlow()
}

// peekTokenSlow is peekToken for any event.
func (d *decoderState) peekTokenSlow() (*event, error) {
	for {
		ev, err := d.peekEvent()
		if err != nil {
			return nil, err
		}
		if ev.typ != evDocStart && ev.typ != evDocEnd {
			return ev, nil
		}
		d.peeked = false
		d.commit(ev)
	}
}

// readEvent reads and commits the next event, including document
// boundaries.
func (d *decoderState) readEvent() (*event, error) {
	ev, err := d.peekEvent()
	if err != nil {
		return nil, err
	}
	d.peeked = false
	if err := d.commit(ev); err != nil {
		d.err = err
		return nil, err
	}
	d.last, d.lastEnd = ev.pos, ev.end
	return ev, nil
}

// readToken reads and commits the next event other than a document
// boundary.
func (d *decoderState) readToken() (*event, error) {
	var ev *event
	if d.peeked {
		if ev = d.cur; ev.typ == evDocStart || ev.typ == evDocEnd {
			return d.readTokenSlow()
		}
		d.peeked = false
	} else if ev = d.queued(); ev == nil {
		return d.readTokenSlow()
	}
	if ev.typ == evScalar && ev.anchor == "" && d.eager == 0 {
		// The fast path of commit, inlined.
		top := &d.tokens[len(d.tokens)-1]
		if top.kind == KindBeginMapping && top.length&1 == 0 {
			if err := d.commitKey(top, ev); err != nil {
				d.err = err
				return nil, err
			}
		} else {
			top.length++
			if top.kind == 0 {
				top.pos = ev.pos // a root scalar
			}
		}
	} else if err := d.commit(ev); err != nil {
		d.err = err
		return nil, err
	}
	d.last, d.lastEnd = ev.pos, ev.end
	return ev, nil
}

// queued takes the next event from the queue of the parser if produce
// would return it unchanged, or returns nil. Such an event is an untagged
// scalar or a collection event (types from evMapStart on), read while no
// alias is replayed.
func (d *decoderState) queued() *event {
	p := &d.p
	if p.head < p.n && d.replayPos >= d.replayEnd && d.err == nil {
		ev := &p.queue[p.head]
		if ev.tag == "" && (ev.typ == evScalar || ev.typ >= evMapStart) {
			p.head++
			return ev
		}
	}
	return nil
}

// readTokenSlow is readToken for any event.
func (d *decoderState) readTokenSlow() (*event, error) {
	for {
		ev := d.cur
		if d.peeked {
			d.peeked = false
		} else {
			if d.err != nil {
				return nil, d.err
			}
			var err error
			if ev, err = d.produce(); err != nil {
				d.err = d.wrapError(err, true)
				return nil, d.err
			}
		}
		if err := d.commit(ev); err != nil {
			d.err = err
			return nil, err
		}
		if ev.typ != evDocStart && ev.typ != evDocEnd {
			d.last, d.lastEnd = ev.pos, ev.end
			return ev, nil
		}
	}
}

// produce produces the next event from the parser or from the replay of
// an alias, and resolves its kind.
func (d *decoderState) produce() (*event, error) {
	if d.replayPos < d.replayEnd {
		return d.replayNext()
	}
	p := &d.p
	if p.head == p.n {
		if p.qerr != nil {
			return nil, p.qerr
		}
		d.events += int64(p.n)
		p.fill(len(p.queue))
		if p.n == 0 {
			return nil, p.qerr
		}
	}
	ev := &p.queue[p.head]
	p.head++
	switch ev.typ {
	case evStreamEnd:
		return nil, io.EOF
	case evScalar, evMapStart, evSeqStart:
		if ev.tag == "" {
			return ev, nil // resolved by the parser
		}
		return ev, d.resolveTag(ev)
	case evAlias:
		idx, ok := d.anchors[unsafeString(ev.value)]
		if !ok {
			return nil, newDecodeError(ev.pos, fmt.Errorf("%w %s", errUndefinedAlias, quoteText(unsafeString(ev.value))))
		}
		if !d.expand {
			return ev, nil
		}
		if d.ranges[idx].open {
			return nil, newDecodeError(ev.pos, fmt.Errorf("%w: %s", errRecursiveAlias, quoteText(unsafeString(ev.value))))
		}
		if err := d.startReplay(idx, ev); err != nil {
			return nil, err
		}
		return d.replayNext()
	}
	return ev, nil
}

// eventCount returns the number of events taken from the parser.
func (d *decoderState) eventCount() int64 {
	return d.events + int64(d.p.head)
}

// resolveTag resolves the kind of a scalar with an explicit tag and checks
// that the tag of a node does not contradict its kind (see resolve.go).
func (d *decoderState) resolveTag(ev *event) error {
	if ev.typ == evScalar {
		text := unsafeString(ev.value)
		var ok bool
		if ev.kind, ev.class, ok = resolveTagged(ev.tag, text); !ok {
			return newDecodeError(ev.pos, fmt.Errorf("invalid %s value %s", ev.tag[len(tagPrefix):], quoteText(text)))
		}
		return nil
	}
	if !collectionTagMatches(ev.tag, ev.kind) {
		what := "a mapping"
		if ev.typ == evSeqStart {
			what = "a sequence"
		}
		return newDecodeError(ev.pos, fmt.Errorf("invalid %s value: %s", ev.tag[len(tagPrefix):], what))
	}
	return nil
}

// commit updates the token stack, checks for duplicate keys and records
// anchored nodes for a read event.
func (d *decoderState) commit(ev *event) error {
	if ev.typ == evScalar && ev.anchor == "" && d.eager == 0 {
		// Fast path for the most common event.
		top := &d.tokens[len(d.tokens)-1]
		if top.kind == KindBeginMapping && top.length&1 == 0 {
			return d.commitKey(top, ev)
		}
		top.length++
		if top.kind == 0 {
			top.pos = ev.pos // a root scalar
		}
		return nil
	}
	switch ev.typ {
	case evDocStart:
		d.resetDocument()
		return nil
	case evDocEnd:
		return nil
	case evMapEnd, evSeqEnd:
		top := d.tokens[len(d.tokens)-1]
		if top.kind == KindBeginMapping && d.dupCheck {
			d.keys.pop()
		}
		d.names = d.names[:top.nameStart]
		d.tokens = d.tokens[:len(d.tokens)-1]
		if d.eager > 0 {
			if err := d.record(ev); err != nil {
				return err
			}
		}
		if top.anchor >= 0 {
			d.closeAnchor(top.anchor, ev.end)
		}
		return nil
	}

	top := &d.tokens[len(d.tokens)-1]
	if top.kind == KindBeginMapping && top.length&1 == 0 {
		if err := d.commitKey(top, ev); err != nil {
			return err
		}
	} else {
		top.length++
		if top.kind == 0 {
			top.pos = ev.pos // a root node
		}
	}

	anchor := -1
	if ev.anchor != "" {
		if d.anchors == nil {
			d.anchors = make(map[string]int)
		}
		if d.expand {
			anchor = d.openAnchor(ev)
		}
		d.anchors[ev.anchor] = anchor
	}
	if d.eager > 0 || anchor >= 0 && ev.typ == evScalar {
		if err := d.record(ev); err != nil {
			return err
		}
	}

	switch ev.typ {
	case evMapStart, evSeqStart:
		if len(d.tokens) > d.maxDepth {
			return d.wrapError(newDecodeError(ev.pos, ErrDepthLimit), false)
		}
		d.tokens = append(d.tokens, stackEntry{kind: ev.kind, nameStart: len(d.names), anchor: anchor, pos: ev.pos})
		if ev.kind == KindBeginMapping && d.dupCheck {
			d.keys.push()
		}
	default:
		if anchor >= 0 {
			d.ranges[anchor].end = len(d.arena)
			d.ranges[anchor].open = false
		}
	}
	return nil
}

// commitKey records the key of a mapping at the top of the stack for the
// pointer and checks that a scalar key is unique.
func (d *decoderState) commitKey(top *stackEntry, ev *event) error {
	top.length++
	if ev.typ != evScalar {
		d.names = d.names[:top.nameStart]
		return nil
	}
	d.names = append(d.names[:top.nameStart], ev.value...)
	if d.dupCheck && !top.trusted && !d.keys.insertClass(ev.kind, ev.class, ev.tag, unsafeString(ev.value)) {
		return newDuplicateKeyError(d, ev.pos, unsafeString(ev.value))
	}
	return nil
}

// newDuplicateKeyError returns the error for a duplicate key with the given
// text at pos, which must be the key just committed.
func newDuplicateKeyError(d *decoderState, pos textPos, text string) error {
	err := newDecodeError(pos, fmt.Errorf("%w %s", ErrDuplicateKey, quoteText(text)))
	return d.wrapError(err, false)
}

// trustKeys stops checking for duplicates the keys of the mapping whose
// start was read last. The consumer checks them instead, and calls
// checkKey for the keys it cannot compare itself. trustKeys reports false
// and changes nothing if keys are not checked or no such mapping is
// open.
func (d *decoderState) trustKeys() bool {
	if !d.dupCheck || len(d.tokens) == 0 {
		return false
	}
	top := &d.tokens[len(d.tokens)-1]
	if top.kind != KindBeginMapping || top.length != 0 {
		return false
	}
	top.trusted = true
	return true
}

// checkKey checks t, the scalar key of a trusted mapping read last, for
// duplicates among the keys of that mapping previously passed to checkKey.
func (d *decoderState) checkKey(t Token) error {
	top := &d.tokens[len(d.tokens)-1]
	if !top.trusted || top.length&1 == 0 {
		return nil
	}
	text, _ := t.text()
	if !d.keys.insertClass(t.kind, t.class, t.tag, text) {
		return d.duplicateKeyError(text)
	}
	return nil
}

// duplicateKeyError returns the error for the scalar key text, read last,
// as a duplicate. The error is sticky, as if commit had reported it.
func (d *decoderState) duplicateKeyError(text string) error {
	d.err = newDuplicateKeyError(d, d.last, text)
	return d.err
}
