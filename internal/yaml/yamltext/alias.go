// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"errors"
	"math"
	"slices"
	"unsafe"
)

// This file implements alias expansion. The tokens of anchored nodes are
// recorded in an arena, from which an alias replays them.
//
// An anchored scalar is recorded when it is read. An anchored collection is
// recorded as it is read only for io.Reader input, whose buffer is
// compacted, or within a collection recorded that way. Otherwise the
// Decoder keeps a checkpoint of the parser after the start of the
// collection, and records the collection only when an alias needs it, by
// parsing its input again (recordLazy). An anchor that no alias refers to
// then costs nothing beyond the checkpoint.

// anchorRange describes an anchored node of the current document.
type anchorRange struct {
	start, end int  // arena tokens of the node, once recorded
	parent     int  // index of the innermost enclosing anchored collection or -1
	lazy       int  // index in lazy while the node is not recorded, or -1
	open       bool // the end of the node has not been read yet
}

// lazyAnchor holds what is needed to record an anchored collection later.
type lazyAnchor struct {
	typ     eventType
	style   Style
	tag     string
	events  int64 // value of decoderState.eventCount after the start of the node
	aliases int   // index in aliasRefs of the first alias within the node
	cp      parserCheckpoint

	// The number of events and input bytes the node spans, once it has
	// ended. recordLazy estimates the size of its recording from them.
	length, size int
}

// arenaToken is a recorded token of an anchored node. Its content in
// arenaBuf ends at end and starts where that of the previous token ends.
type arenaToken struct {
	typ   eventType
	kind  Kind
	style Style
	class numberClass
	tag   uint32 // index in arenaTags
	end   uint32
}

// Alias expansion budget. A replayed token costs one unit plus one unit
// per replayText bytes of its content, and as much again for its content
// if an enclosing anchored node records it. The total cost of the replayed
// tokens may not exceed replayBase plus replayFactor units per byte of
// input read so far. This bounds both the number of tokens and the text
// that alias expansion produces (and copies) relative to the input.
//
// WithAliasLimit also caps the bytes that alias expansion produces in each
// document: a replayed token counts the length of its content plus one,
// twice if an anchored collection is open around it. Both counts are
// charged when a token is replayed, whether the enclosing node is recorded
// as it is read or later by recordLazy, so they do not depend on how
// anchored nodes are recorded.
const (
	replayBase   = 4096
	replayFactor = 32
	replayText   = 8
)

// maxReplayTokens caps the number of tokens that alias expansion replays
// in each document, whatever their size and whatever WithAliasLimit (see
// ExpandAliases and ErrAliasLimit, whose docs state it). Short tokens cost
// little text but much memory once unmarshaled (an interface value, a
// slice or a map each), and the budget relative to the input lets a large
// input of comments replay tens of millions of them.
const maxReplayTokens = 1 << 20

var errLazyAnchor = errors.New("yaml: internal error recording an anchored node")

// resetDocument discards the anchors of the current document.
func (d *decoderState) resetDocument() {
	if len(d.anchors) > maxInterned {
		d.anchors = nil
	}
	clear(d.anchors)
	d.ranges = d.ranges[:0]
	d.arena = d.arena[:0]
	d.arenaBuf = d.arenaBuf[:0]
	clear(d.arenaTags)
	d.arenaTags = append(d.arenaTags[:0], "")
	clear(d.lazy)
	d.lazy = d.lazy[:0]
	d.aliasRefs = d.aliasRefs[:0]
	d.inner = -1
	d.recording, d.eager, d.lazyOpen = 0, 0, 0
	d.replayPos, d.replayEnd = 0, 0
	d.expanded, d.replays = 0, 0
}

// releaseArena releases the memory of alias expansion if it is too large
// to keep for reuse.
func (d *decoderState) releaseArena() {
	if cap(d.arenaBuf) > maxRetainedBufferSize {
		d.arenaBuf = nil
	}
	if cap(d.arena) > maxRetainedBufferSize/int(unsafe.Sizeof(arenaToken{})) {
		d.arena = nil
	}
	if cap(d.arenaTags) > maxInterned {
		d.arenaTags = nil
	}
	if cap(d.ranges) > maxRetainedBufferSize/int(unsafe.Sizeof(anchorRange{})) {
		d.ranges = nil
	}
	if cap(d.lazy) > maxRetainedBufferSize/int(unsafe.Sizeof(lazyAnchor{})) {
		d.lazy = nil
	}
	if cap(d.aliasRefs) > maxRetainedBufferSize/8 {
		d.aliasRefs = nil
	}
	if cap(d.lazyStack) > maxRetainedBufferSize/8 {
		d.lazyStack = nil
	}
	if d.rp != nil {
		d.rp.release()
	}
}

// openAnchor registers the anchored node starting with ev, read from the
// parser, and returns its index in ranges.
func (d *decoderState) openAnchor(ev *event) int {
	i := len(d.ranges)
	r := anchorRange{start: len(d.arena), parent: d.inner, lazy: -1, open: true}
	if ev.typ == evMapStart || ev.typ == evSeqStart {
		d.recording++
		d.inner = i
		if d.eager == 0 && !d.p.owned {
			r.lazy = len(d.lazy)
			d.lazy = append(d.lazy, lazyAnchor{
				typ:     ev.typ,
				style:   ev.style,
				tag:     ev.tag,
				events:  d.eventCount(),
				aliases: len(d.aliasRefs),
				cp:      d.p.checkpoint(),
			})
			d.lazyOpen++
		} else {
			d.eager++
		}
	}
	d.ranges = append(d.ranges, r)
	return i
}

// closeAnchor registers the end of the anchored collection i, which the
// event ending at offset end closes.
func (d *decoderState) closeAnchor(i int, end int64) {
	r := &d.ranges[i]
	r.open = false
	d.recording--
	d.inner = r.parent
	if r.lazy >= 0 {
		la := &d.lazy[r.lazy]
		la.length = int(d.eventCount() - la.events)
		la.size = int(end) - la.cp.pos
		d.lazyOpen--
	} else {
		r.end = len(d.arena)
		d.eager--
	}
}

// startReplay starts replaying the anchored node i for the alias ev,
// recording the node first if needed.
func (d *decoderState) startReplay(i int, ev *event) error {
	if d.ranges[i].lazy >= 0 {
		if err := d.recordLazy(i); err != nil {
			return err
		}
	}
	if d.lazyOpen > 0 {
		d.aliasRefs = append(d.aliasRefs, i)
	}
	r := &d.ranges[i]
	d.replayPos, d.replayEnd = r.start, r.end
	d.replayAt, d.replayOff = ev.pos, ev.end
	return nil
}

// replayNext produces the next replayed token of an alias.
func (d *decoderState) replayNext() (*event, error) {
	t := d.arena[d.replayPos]
	start := d.arenaStart(d.replayPos)
	n := int64(int(t.end) - start)
	text, size := n/replayText, n+1
	if d.recording > 0 {
		// Copied into the arena again, by record or recordLazy.
		text, size = 2*text, 2*size
	}
	d.replayed += 1 + text
	d.expanded += size
	d.replays++
	// The budget grows with the input read up to the alias (replayOff).
	if d.replayed > replayBase+replayFactor*d.replayOff || d.replays > maxReplayTokens ||
		d.maxExpand > 0 && d.expanded > d.maxExpand {
		return nil, newDecodeError(d.replayAt, ErrAliasLimit)
	}
	d.replayPos++
	d.replayEv = event{
		typ:   t.typ,
		kind:  t.kind,
		style: t.style,
		class: t.class,
		tag:   d.arenaTags[t.tag],
		value: d.arenaBuf[start:t.end:t.end],
		pos:   d.replayAt,
		end:   d.replayOff,
	}
	return &d.replayEv, nil
}

// arenaStart returns the start in arenaBuf of the content of arena token i.
func (d *decoderState) arenaStart(i int) int {
	if i == 0 {
		return 0
	}
	return int(d.arena[i-1].end)
}

// growArena makes room for n more tokens and size more bytes of content in
// the arena. The arena grows by doubling, so recording a large node copies
// and allocates less than append would.
func (d *decoderState) growArena(n, size int) {
	if n > cap(d.arena)-len(d.arena) {
		d.arena = slices.Grow(d.arena, max(n, len(d.arena)))
	}
	if size > cap(d.arenaBuf)-len(d.arenaBuf) {
		d.arenaBuf = slices.Grow(d.arenaBuf, max(size, len(d.arenaBuf)))
	}
}

// record appends an event to the arena.
func (d *decoderState) record(ev *event) error {
	if len(d.arena) == cap(d.arena) || len(ev.value) > cap(d.arenaBuf)-len(d.arenaBuf) {
		d.growArena(1, len(ev.value))
	}
	d.arenaBuf = append(d.arenaBuf, ev.value...)
	if uint64(len(d.arenaBuf)) > math.MaxUint32 {
		return newDecodeError(ev.pos, ErrAliasLimit)
	}
	var tag uint32
	if ev.tag != "" {
		tag = uint32(len(d.arenaTags) - 1)
		if d.arenaTags[tag] != ev.tag {
			tag++
			d.arenaTags = append(d.arenaTags, ev.tag)
		}
	}
	d.arena = append(d.arena, arenaToken{
		typ:   ev.typ,
		kind:  ev.kind,
		style: ev.style,
		class: ev.class,
		tag:   tag,
		end:   uint32(len(d.arenaBuf)),
	})
	return nil
}

// recordRange appends a copy of the arena tokens of anchored node i,
// which an alias read within a node being recorded refers to.
func (d *decoderState) recordRange(i int) error {
	r := d.ranges[i]
	if r.lazy >= 0 || r.open {
		return errLazyAnchor
	}
	if r.start == r.end {
		return nil
	}
	start, end := d.arenaStart(r.start), int(d.arena[r.end-1].end)
	d.growArena(r.end-r.start, end-start)
	delta := len(d.arenaBuf) - start
	d.arenaBuf = append(d.arenaBuf, d.arenaBuf[start:end]...)
	if uint64(len(d.arenaBuf)) > math.MaxUint32 {
		return newDecodeError(d.replayAt, ErrAliasLimit)
	}
	for k := r.start; k < r.end; k++ {
		t := d.arena[k]
		t.end = uint32(int(t.end) + delta)
		d.arena = append(d.arena, t)
	}
	return nil
}

// recordLazy records the anchored collection i, not recorded yet, by
// parsing its input again. It also records the outermost enclosing
// anchored collection not recorded yet and every anchored node within it.
// If that collection is still open, it is recorded up to the alias just
// read; from then on, it and the anchored collections open within it are
// recorded as they are read.
//
// Each node is recorded at most once, so the input is parsed again at most
// once. The aliases within the node were replayed when they were read and
// are copied from the arena: they refer, in order, to the anchors listed
// in aliasRefs.
func (d *decoderState) recordLazy(i int) error {
	for p := d.ranges[i].parent; p >= 0 && d.ranges[p].lazy >= 0; p = d.ranges[p].parent {
		i = p
	}
	r := &d.ranges[i]
	la := &d.lazy[r.lazy]
	n := int64(-1) // number of events to record after the start of the node
	if r.open {
		n = d.eventCount() - 1 - la.events // up to the alias just read
	}
	if d.rp == nil {
		d.rp = new(parser)
	}
	rp := d.rp
	rp.resume(&d.p, &la.cp)
	defer rp.release()

	if !r.open {
		d.growArena(la.length+1, la.size)
	}
	r.start = len(d.arena)
	r.lazy = -1
	start := event{typ: la.typ, kind: eventKinds[la.typ], style: la.style, tag: la.tag}
	if err := d.record(&start); err != nil {
		return err
	}
	stack := append(d.lazyStack[:0], i)
	defer func() { d.lazyStack = stack[:0] }()
	next, alias := i+1, la.aliases
	for ; n != 0 && len(stack) > 0; n-- {
		if err := rp.next(); err != nil {
			return err
		}
		ev := rp.ev
		switch ev.typ {
		case evScalar, evMapStart, evSeqStart:
			if ev.tag != "" {
				if err := d.resolveTag(ev); err != nil {
					return err
				}
			}
			j := -1
			if ev.anchor != "" {
				if next >= len(d.ranges) {
					return errLazyAnchor
				}
				if d.ranges[next].lazy >= 0 {
					j = next
					d.ranges[j].start = len(d.arena)
					d.ranges[j].lazy = -1
				}
				next++
			}
			if err := d.record(ev); err != nil {
				return err
			}
			if ev.typ != evScalar {
				stack = append(stack, j)
			}
		case evMapEnd, evSeqEnd:
			if err := d.record(ev); err != nil {
				return err
			}
			if j := stack[len(stack)-1]; j >= 0 && !d.ranges[j].open {
				d.ranges[j].end = len(d.arena)
			}
			stack = stack[:len(stack)-1]
		case evAlias:
			if alias >= len(d.aliasRefs) {
				return errLazyAnchor
			}
			if err := d.recordRange(d.aliasRefs[alias]); err != nil {
				return err
			}
			alias++
		default:
			return errLazyAnchor
		}
	}
	if r.open {
		// The collections open within the node, which are all the open
		// lazy ones, are recorded as they are read from now on.
		d.eager += d.lazyOpen
		d.lazyOpen = 0
	}
	return nil
}

// parserCheckpoint is the state of a parser right after it emitted the
// start of a collection, from which resume parses the collection again.
type parserCheckpoint struct {
	frame      frame
	pos        int
	line       int
	lineStart  int
	indentLine int
	indent     int
	lastLine   int
	lastJSON   bool
	probe      probeCache
}

// checkpoint returns the state of p after it emitted the start of a
// collection.
func (p *parser) checkpoint() parserCheckpoint {
	return parserCheckpoint{
		frame:      p.frames[len(p.frames)-1],
		pos:        p.pos,
		line:       p.line,
		lineStart:  p.lineStart,
		indentLine: p.indentLine,
		indent:     p.indent,
		lastLine:   p.lastLine,
		lastJSON:   p.lastJSON,
		probe:      p.probe,
	}
}

// resume prepares p to parse the collection whose start main emitted at
// checkpoint cp, and nothing beyond its end. The input of main must be
// complete in memory, so the input of the collection is still there, and
// the characters up to where main is are known to be valid.
func (p *parser) resume(main *parser, cp *parserCheckpoint) {
	p.input = main.input
	p.own = nil
	// The main parser may have parsed ahead of the alias (see fill), up to
	// a failure that it reports after the events before it.
	p.limitHit = false
	p.qerr = nil
	p.pos, p.line, p.lineStart = cp.pos, cp.line, cp.lineStart
	p.indentLine, p.indent = cp.indentLine, cp.indent
	p.frames = append(p.frames[:0], cp.frame)
	p.emitted = false
	p.probe = cp.probe
	p.spans.reset()
	p.lastLine, p.lastJSON = cp.lastLine, cp.lastJSON
	p.directives, p.yamlDirective = main.directives, main.yamlDirective
	p.handles = main.handles
	p.strs = main.strs
}

// release drops the references of a parser used by resume to the input
// and the state of the main parser.
func (p *parser) release() {
	p.input = input{}
	clear(p.queue[:p.used])
	p.ev, p.used = nil, 0
	p.handles, p.strs = nil, nil
	if cap(p.scratch) > maxRetainedBufferSize {
		p.scratch = nil
	}
	if cap(p.fixBuf) > maxRetainedBufferSize {
		p.fixBuf = nil
	}
	if cap(p.frames) > maxRetainedBufferSize/int(unsafe.Sizeof(frame{})) {
		p.frames = nil
	}
}
