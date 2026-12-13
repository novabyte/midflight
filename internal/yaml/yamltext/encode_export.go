// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

// This file provides hooks for the yaml package to tell whether a written
// mapping value is empty and to undo the mapping entry. They implement the
// `omitempty` struct tag option without encoding values twice. They only
// read and restore Encoder state and do not change how tokens are
// written.

// encCheckpoint records the state of an Encoder before a mapping entry is
// written so that the entry can be removed again with rollback.
type encCheckpoint struct {
	valid  bool
	offset int64 // output offset
	snap   encSnapshot

	// The name of the previous key of the innermost mapping, which the
	// next key replaces.
	nameShort [32]byte
	nameLen   int
	nameLong  string // used instead of nameShort if the name is longer
}

// checkpoint records the state of the encoder before the next entry of the
// innermost mapping is written. In streaming mode, it first flushes a large
// buffer, so that a small entry does not trigger a flush, which would make
// it impossible to undo.
func (e *Encoder) checkpoint() (c encCheckpoint, err error) {
	s := &e.s
	n := len(s.frames)
	if n < 2 {
		return c, nil
	}
	top := &s.frames[n-1]
	if top.kind != KindBeginMapping || top.length%2 != 0 || len(s.keys.levels) == 0 {
		return c, nil
	}
	if s.wr != nil && len(s.buf) >= flushThreshold/2 {
		if err := s.flush(); err != nil {
			return c, err
		}
	}
	c.valid = true
	c.offset = s.offset()
	s.snapshot(&c.snap)
	name := s.names[top.nameStart:]
	if c.nameLen = len(name); c.nameLen <= len(c.nameShort) {
		copy(c.nameShort[:], name)
	} else {
		c.nameLong = string(name)
	}
	return c, nil
}

// rollback restores the state recorded by checkpoint, removing everything
// written since. It reports false and changes nothing if output has been
// flushed or the nesting has changed.
func (e *Encoder) rollback(c *encCheckpoint) bool {
	s := &e.s
	if !c.valid || c.offset < s.baseOffset || c.offset > s.offset() {
		return false
	}
	// The output may have been flushed since the checkpoint.
	c.snap.bufLen = int(c.offset - s.baseOffset)
	if len(s.frames) != c.snap.depth || len(s.keys.levels) != c.snap.keys.levels ||
		!s.canRestore(&c.snap) {
		return false
	}
	s.restore(&c.snap)
	s.names = s.names[:c.snap.top.nameStart]
	if c.nameLong != "" {
		s.names = append(s.names, c.nameLong...)
	} else {
		s.names = append(s.names, c.nameShort[:c.nameLen]...)
	}
	return true
}

// EncoderCheckpoint records the state of e before the next entry of the
// innermost mapping is written, for use with EncoderRollback. The
// checkpoint is unusable if e is not about to write a mapping key.
func (export) EncoderCheckpoint(e *Encoder) (encCheckpoint, error) { return e.checkpoint() }

// EncoderRollback removes the mapping entries written since the checkpoint
// c, which must have been recorded at the same nesting depth. It reports
// false and changes nothing if this is impossible (such as when the output
// has been flushed).
func (export) EncoderRollback(e *Encoder, c *encCheckpoint) bool { return e.rollback(c) }

// EncoderLastNodeEmpty reports whether the node that e completed last is
// an empty value for the omitempty option: an empty mapping or sequence,
// or a scalar that emptyScalar accepts. Aliases are never empty. A node is
// completed by a scalar, an alias or the end of a collection.
func (export) EncoderLastNodeEmpty(e *Encoder) bool { return e.s.empty }
