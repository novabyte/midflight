// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// A Snapshot holds the values of all the vars of a Set at one point in
// time. It holds all the values of an update or none of them, while two
// calls of [Var.Load] may see one new value and one old. Read values with
// [Var.In]:
//
//	snap := cfg.Snapshot()
//	connect(host.In(snap), port.In(snap))
//
// A Snapshot never changes and is safe for concurrent use. See "Reading
// values" in the package docs.
type Snapshot struct {
	set     *Set
	entries []entry
	// chunks holds the states of the vars by entry index: the state of
	// var i is chunks[i>>chunkBits][i&chunkMask] (see state). Snapshots
	// share the chunks that their updates leave unchanged (see with). The
	// slots of a chunk past the vars of a snapshot, which it never reads,
	// are filled in place as vars are defined (see Set.addState).
	chunks [][]any
	// reads records the vars that a Set check reads through In (see
	// Set.Check); nil in other snapshots.
	reads *checkReads
}

// A Snapshot holds its states in chunks of at most chunkSize, so that an
// update copies the chunk index and the chunks of the vars it changes,
// O(N/chunkSize) for N vars, rather than every state. A chunk that a
// snapshot reads is never changed: an update changes a copy.
const (
	chunkBits = 6
	chunkSize = 1 << chunkBits
	chunkMask = chunkSize - 1
)

// state returns the state of the var of index i in s, a *state[T].
func (s *Snapshot) state(i int) any { return s.chunks[i>>chunkBits][i&chunkMask] }

// sameChunk reports whether the chunks a and b of two snapshots are one
// shared chunk (see Snapshot.chunks), which holds the same states for the
// vars of both.
func sameChunk(a, b []any) bool { return len(a) > 0 && len(b) > 0 && &a[0] == &b[0] }

// newSnapshot returns a Snapshot of the given vars of s, with the states
// that state returns for their indexes, in chunks of its own.
func newSnapshot(s *Set, entries []entry, state func(i int) any) *Snapshot {
	chunks := make([][]any, (len(entries)+chunkMask)>>chunkBits)
	for c := range chunks {
		chunks[c] = make([]any, min(chunkSize, len(entries)-c<<chunkBits))
		for j := range chunks[c] {
			chunks[c][j] = state(c<<chunkBits + j)
		}
	}
	return &Snapshot{set: s, entries: entries, chunks: chunks}
}

// with returns s with the states in all, resolved by an update, in place
// of those of their vars, or s itself if it holds them all already. It
// copies the chunk index and each chunk that holds a differing state, and
// shares the other chunks with s: O(N/chunkSize) for N vars, plus a chunk
// per var changed. The states in all must be those that the update stores
// (see Var.commit), so that the Snapshot of the update is the one its
// checks ran on (see Set.apply).
func (s *Snapshot) with(all []resolvedUpdate) *Snapshot {
	chunks, cloned := s.chunks, false
	for _, r := range all {
		i := r.e.common().index
		c := i >> chunkBits
		if chunks[c][i&chunkMask] == r.st {
			continue
		}
		if !cloned {
			chunks, cloned = slices.Clone(chunks), true
		}
		if sameChunk(chunks[c], s.chunks[c]) {
			chunks[c] = slices.Clone(chunks[c][:min(chunkSize, len(s.entries)-c<<chunkBits)])
		}
		chunks[c][i&chunkMask] = r.st
	}
	if !cloned {
		return s
	}
	return &Snapshot{set: s.set, entries: s.entries, chunks: chunks}
}

// checkReads records the vars that a Set check reads through In on its
// snapshot, for its error and its redaction (see Set.runChecks).
type checkReads struct {
	mu     sync.Mutex
	secret *base // the first secret var read
	in     []int // indexes of the vars read through In, in order, once each
}

// add records that the check read the var b through In.
func (r *checkReads) add(b *base) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if b.secret && r.secret == nil {
		r.secret = b
	}
	if !slices.Contains(r.in, b.index) {
		r.in = append(r.in, b.index)
	}
}

// result returns the first secret var read and the vars read through In.
func (r *checkReads) result() (*base, []int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.secret, slices.Clone(r.in)
}

// Snapshot returns the current values of the vars of s. It is a single
// atomic load and takes no lock: each update stores its Snapshot as it
// applies its values.
func (s *Set) Snapshot() *Snapshot { return s.snap.Load() }

// addState adds the state of e, the var just defined and the last of
// s.entries, to the Snapshot of s, and stores the new Snapshot. Vars are
// defined before Init, when no update stores a Snapshot, so every stored
// Snapshot holds fewer vars and never reads the slot of e. The slot is
// filled in place, in the last chunk or in a new one appended to the
// chunk index, so that Define costs O(1) amortized; an older Snapshot may
// so share a chunk that holds more vars than it does (see
// setObserver.changed). s.mu must be held.
func (s *Set) addState(e entry) {
	i := e.common().index
	chunks := s.snap.Load().chunks
	if i&chunkMask == 0 {
		chunks = append(chunks, make([]any, chunkSize))
	}
	chunks[i>>chunkBits][i&chunkMask] = e.state()
	s.snap.Store(&Snapshot{set: s, entries: s.entries, chunks: chunks})
}

// In returns the value of the var in the snapshot s, which may differ
// from its current value (see [Var.Load]). A value holding slices, maps
// or pointers is copied (see [Var]). In panics if the var is not in s: it
// belongs to another Set, or was defined after s was taken.
func (v *Var[T]) In(s *Snapshot) T {
	if v.set != s.set || v.index >= len(s.entries) || s.entries[v.index] != entry(v) {
		v.notIn()
	}
	if s.reads != nil {
		s.reads.add(&v.base)
	}
	return v.copy(s.state(v.index).(*state[T]).value)
}

// in returns the value of v in s as In does, but without copying it, for
// Group.build, whose struct In copies.
func (v *Var[T]) in(s *Snapshot) T {
	if v.set != s.set || v.index >= len(s.entries) || s.entries[v.index] != entry(v) {
		v.notIn()
	}
	if s.reads != nil {
		s.reads.add(&v.base)
	}
	return s.state(v.index).(*state[T]).value
}

// notIn panics for In given a snapshot that does not hold the var b.
func (b *base) notIn() {
	panic(fmt.Sprintf("midflight: Var.In: %s is not in the Snapshot", b.key))
}

// A setCheck is a check of a Set, made by Set.Check or Group.Check.
type setCheck struct {
	fn   func(*Snapshot) error
	name string // how its errors name what it checks, if not empty: the group of Group.Check
}

// Check adds fn to the Set checks of s, which validate several vars
// together, such as a minimum that must not exceed a maximum. fn reads
// the values of the update with [Var.In] on the Snapshot it receives:
//
//	cfg.Check(func(s *midflight.Snapshot) error {
//		if lo, hi := minConns.In(s), maxConns.In(s); lo > hi {
//			return fmt.Errorf("db.min_conns %d exceeds db.max_conns %d", lo, hi)
//		}
//		return nil
//	})
//
// For the fields of one config struct, or of one of its sections, use
// [Group.Check] instead, on the group of the section (see
// [Group.Section]). Set.Check is for rules that span sections or groups:
// read their fields with [Ref.In].
//
// The Set checks run on [Set.Init] and on every later update, after the
// var checks, in the order they were added, before the update changes
// anything. [Set.Update] runs them once on the values of all its changes.
// An update of the files also runs all of them on the values that a
// restart would apply. If a check returns an error, the update fails and
// changes nothing; if it panics, the panic reaches the caller of the
// update, which applies nothing. See "Checks" in the package docs.
//
// Var.Load and [Group.Load] in fn read the running values, not those of
// the update. fn runs while its update holds the lock of the updates, so
// it must not make updates or call Init, Reload or [Set.Sync] (see
// "Errors and panics" in the package docs).
//
// The update fails with the errors of all the checks that failed. The
// error of fn follows "midflight: " with no name, as fn may read any var,
// so its message must say what it checks; the errors of Group.Check start
// with the key of the group. Each error names the vars that the check
// read with In from a source other than their default, with their origins
// ("server.timeout from file "config.yaml:3:12""), and starts with "after
// a restart: " for the values of a restart. The error of a check that
// read a secret var with In, or was given the value of a Group with a
// secret field, is replaced. A secret read any other way, such as with
// Load, through Set.Snapshot or from another Set, does not change the
// error, which then must not show it.
//
// Check panics if Init has been called or if fn is nil.
func (s *Set) Check(fn func(*Snapshot) error) {
	if fn == nil {
		panic("midflight: Set.Check called with a nil function")
	}
	s.addCheck("Check", setCheck{fn: fn})
}

// addCheck adds c, made by method, to the checks of s. It panics if Init
// has been called. s.mu must not be held.
func (s *Set) addCheck(method string, c setCheck) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loaded {
		panic("midflight: " + method + " called after Init")
	}
	s.checks = append(s.checks, &c)
}

// checkUpdate runs the checks of s on next, the Snapshot of the running
// state of an update: the states resolved in all and the current states
// of the other vars (see Snapshot.with). The update stores next if the
// checks pass.
//
// If sources (the update reads the files, and at Init the environment
// and the flags) and the checks pass, all of them run again on the state
// that a restart would give (see Var.sourcesState), if it may differ from
// the running one (see restartDiffers). An override or a clear cannot
// change that state, so it is checked on the running state only.
//
// s.updateMu must be held, so that no other update is applied before this
// one, and s.mu not.
func (s *Set) checkUpdate(next *Snapshot, all []resolvedUpdate, sources bool) error {
	s.mu.Lock()
	checks := s.checks
	s.mu.Unlock()
	if len(checks) == 0 {
		return nil
	}
	errs := s.runChecks(checks, next, false)
	if len(errs) > 0 || !sources || !slices.ContainsFunc(next.entries, func(e entry) bool {
		return restartDiffers(e, next.state(e.common().index))
	}) {
		return errors.Join(errs...)
	}
	restart := newSnapshot(s, next.entries, func(i int) any { return next.entries[i].sourcesState(nil) })
	for _, r := range all {
		i := r.e.common().index
		restart.chunks[i>>chunkBits][i&chunkMask] = r.e.sourcesState(r.updates)
	}
	return errors.Join(s.runChecks(checks, restart, true)...)
}

// runChecks runs every check of checks on snap and returns their errors,
// each naming the vars that the check read from a source other than their
// default. If restart, snap holds the states that a restart would apply.
// The error of a check that read a secret through In is replaced by one
// that names the secret, never its value. An error that wraps several, as
// errors.Join does, gives one error per error it wraps, each naming every
// var that the check read. The panic of a check goes on to the caller.
// s.updateMu must be held.
func (s *Set) runChecks(checks []*setCheck, snap *Snapshot, restart bool) []error {
	var errs []error
	for _, c := range checks {
		reads := new(checkReads)
		view := &Snapshot{set: s, entries: snap.entries, chunks: snap.chunks, reads: reads}
		err := c.fn(view)
		secret, in := reads.result()
		switch {
		case err == nil:
			continue
		case secret != nil:
			err = fmt.Errorf("check failed (redacted, as it read the secret %s)", secret.key)
		}
		prefix := "midflight: "
		if restart {
			prefix += "after a restart: "
		}
		if c.name != "" {
			prefix += c.name + ": "
		}
		var from []string // the vars read from sources other than their default
		for _, i := range in {
			if h := snap.entries[i].head(snap.state(i)); h.source != SourceDefault {
				from = append(from, fmt.Sprintf("%s from %s %q", snap.entries[i].common().key, h.source, h.origin))
			}
		}
		suffix := ""
		if len(from) > 0 {
			suffix = " (read " + strings.Join(from, ", ") + ")"
		}
		// Only the error itself is split: one that wraps a joined error
		// keeps its own message.
		parts := []error{err}
		if joined, ok := err.(interface{ Unwrap() []error }); ok && len(joined.Unwrap()) > 0 {
			parts = joined.Unwrap()
		}
		for _, part := range parts {
			errs = append(errs, newErrorMsg("", 0, "", part, prefix+part.Error()+suffix)) // no single source
		}
	}
	s.trace(context.Background(), "midflight: checks of the set ran", "checks", len(checks), "failed", len(errs), "restart", restart)
	return errs
}
