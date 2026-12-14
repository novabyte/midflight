// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
	// early reports that the snapshot was taken before the first
	// successful read of the sources, so all its states are early (see
	// state.early). That read settles every var and stores a new snapshot
	// with Set.mu held. The snapshots of checks are never early.
	early bool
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
// checks ran on (see Set.apply). It keeps the state of a var that does
// not change, which check skipping relies on (see setCheck).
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
	return &Snapshot{set: s.set, entries: s.entries, chunks: chunks, early: s.early}
}

// checkReads records the vars that a Set check reads: through In on its
// snapshot and, while it runs (see Set.checking), with Var.Load or
// Group.Load. The calls of Load are first kept in maybe, as only the
// goroutine of the check can tell which of them it made (see
// keepOwnLoads).
type checkReads struct {
	mu     sync.Mutex
	secret *base       // the first secret var read
	in     []int       // indexes of the vars read through In, in order, once each
	loads  []string    // the vars and groups read with Load by the check, in order, once each
	maybe  []checkLoad // the calls of Load that the check may have made (see load)
}

// A checkLoad is a call of Load on the var or group name, whose first
// secret var is secret (or nil), by the goroutine goid (see goroutineID),
// made while a Set check runs.
type checkLoad struct {
	name   string
	secret *base
	goid   uint64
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

// load records, while the check of r runs, a call of Load on the var or
// group name, whose first secret var is secret (or nil), if the calling
// goroutine runs a Set check, as inCheck finds on its stack. That check
// may be one of another Set, running at the same time on another
// goroutine, as the stack cannot tell Sets apart, so load keeps the call
// in r.maybe with the ID of the goroutine, which keepOwnLoads compares
// with its own. The reads of a goroutine that runs no check are plain
// reads. load reports whether the calling goroutine runs a check.
func (r *checkReads) load(name string, secret *base) bool {
	if !inCheck() {
		return false
	}
	l := checkLoad{name: name, secret: secret, goid: goroutineID()}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.maybe = append(r.maybe, l)
	return true
}

// keepOwnLoads records as loads of the check of r the calls of Load in
// r.maybe that the calling goroutine made, and drops the others. It is
// called by the goroutine that ran the check, once the check has
// returned, so the calls of the check itself are all in r.maybe. If the
// ID of a goroutine cannot be read (see goroutineID), every call is
// kept, as inCheck found a check on its stack. It takes the stack trace
// of the calling goroutine only if a call was kept in r.maybe, so a check
// that calls no Load, and the reads of goroutines that run no check, cost
// nothing here.
func (r *checkReads) keepOwnLoads() {
	r.mu.Lock()
	maybe := r.maybe
	r.maybe = nil
	r.mu.Unlock()
	if len(maybe) == 0 {
		return
	}
	self := goroutineID()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, l := range maybe {
		if l.goid != self {
			continue
		}
		if l.secret != nil && r.secret == nil {
			r.secret = l.secret
		}
		if !slices.Contains(r.loads, l.name) {
			r.loads = append(r.loads, l.name)
		}
	}
}

// result returns the first secret var read, the vars read through In,
// and the vars and groups read with Load.
func (r *checkReads) result() (*base, []int, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.secret, slices.Clone(r.in), slices.Clone(r.loads)
}

// goroutineID returns the ID of the calling goroutine, or 0 if it cannot
// be read. Go has no API for it, and this package uses no linkname, so
// it reads the number that starts the stack trace of the goroutine
// ("goroutine 7 [running]:", or "goroutine 7 gp=..." with
// GOTRACEBACK=system), a stable format that other code, such as
// curGoroutineID in golang.org/x/net/http2, reads too. The stack alone
// (see inCheck) cannot tell the checks of two Sets apart, and the ID
// does: a check of Set A that loads a var of Set B while B runs its own
// check on another goroutine must not fail B's update (see
// checkReads.keepOwnLoads). The stack trace costs about half a
// microsecond per frame, so it is taken only for a Load made by a
// goroutine that runs a check while a check of the Set of the var runs,
// and then once by the goroutine of that check, when it returns.
// TestGoroutineID checks the format.
func goroutineID() uint64 {
	buf := stackHeads.Get().(*[64]byte)
	defer stackHeads.Put(buf)
	b := buf[:runtime.Stack(buf[:], false)]
	b, ok := bytes.CutPrefix(b, []byte("goroutine "))
	if !ok {
		return 0
	}
	var id uint64
	for i, c := range b {
		if c < '0' || c > '9' {
			if i == 0 || c != ' ' {
				return 0
			}
			return id
		}
		if id > (math.MaxUint64-9)/10 {
			return 0
		}
		id = id*10 + uint64(c-'0')
	}
	return 0
}

// stackHeads holds the buffers that goroutineID reads the start of a stack
// trace into, as the buffer given to runtime.Stack escapes: a local one
// would be allocated on each call.
var stackHeads = sync.Pool{New: func() any { return new([64]byte) }}

// runChecksName is the runtime name of Set.runChecks, which inCheck
// matches on the stack. Inlining is harmless, as runtime.CallersFrames
// reports inlined calls under their own names. Renaming runChecks
// silently breaks the detection of checks that call Load, and makes the
// reads of checks during Init count as reads before Init. TestGuardNames
// checks the name.
var runChecksName = reflect.TypeFor[Set]().PkgPath() + ".(*Set).runChecks"

// inCheck reports whether the calling goroutine runs a check of a Set,
// that is whether runChecks is anywhere on its stack (see onStack). It
// cannot tell Sets apart (see goroutineID). It is slow, so it is called
// only while a check of the Set of the var read runs (when Set.checking
// is set).
func inCheck() bool {
	found := false
	onStack(func(f runtime.Frame) bool {
		found = f.Function == runChecksName
		return !found
	})
	return found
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
// chunk index, so that Define costs O(1) amortized. s.mu must be held.
func (s *Set) addState(e entry) {
	i := e.common().index
	chunks := s.snap.Load().chunks
	if i&chunkMask == 0 {
		chunks = append(chunks, make([]any, chunkSize))
	}
	chunks[i>>chunkBits][i&chunkMask] = e.state()
	s.snap.Store(&Snapshot{set: s, entries: s.entries, chunks: chunks, early: true}) // the states of Define are early
}

// runsCheck reports whether a check of s runs and the calling goroutine
// runs a Set check (see Set.checking, inCheck): that of s or, rarely, one
// of another Set that runs at the same time. A check that runs during the
// first successful read of the sources reads the running values on
// purpose, so its reads are not reads before Init (see Var.readEarly). It
// costs one atomic load when no check of s runs.
func (s *Set) runsCheck() bool {
	return s.checking.Load() != nil && inCheck()
}

// keepUnread returns a function that clears the records of reads before
// the first successful read of the sources (see Var.readEarly), made
// since keepUnread was called, of the vars that o watches. Set.Observe
// calls it around the first call of its observer o, because that read
// calls o again if it changes one of those vars. A read of them by
// another goroutine meanwhile is then missed. It does nothing once the
// sources are read. s.mu must not be held.
func (s *Set) keepUnread(o *setObserver) (restore func()) {
	snap := s.Snapshot()
	if !snap.early {
		return func() {}
	}
	var unread []*atomic.Bool
	for i, e := range snap.entries {
		if r := e.readBefore(); !r.Load() && o.watches([]int{i}) {
			unread = append(unread, r)
		}
	}
	return func() {
		for _, r := range unread {
			r.Store(false)
		}
	}
}

// In returns the value of the var in the snapshot s, which may differ
// from its current value (see [Var.Load]). A value holding slices, maps
// or pointers is copied (see [Var]), and a panic of a [WithClone]
// function propagates. In panics if the var is not in s: it belongs to
// another Set, or was defined after s was taken.
func (v *Var[T]) In(s *Snapshot) T {
	if v.set != s.set || v.index >= len(s.entries) || s.entries[v.index] != entry(v) {
		v.notIn()
	}
	st := s.state(v.index).(*state[T])
	if s.reads != nil {
		s.reads.add(&v.base)
	} else if st.early && !v.readEarly.Load() && v.loadState().early && !v.set.runsCheck() {
		v.readEarly.Store(true) // read before the sources (see readEarly); loaded first so readers do not write a shared line
	}
	return v.copy(st.value)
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
	fn    func(*Snapshot) error
	name  string // how its errors name what it checks, if not empty: the group of Group.Check
	given bool   // it gives fn a value rather than the Snapshot (Group.Check)

	// The record of the last run of the check on the running values of
	// an update (not on those of a restart), which lets later updates
	// skip it (see skip). passed reports that the run passed, read holds
	// the indexes of the vars it read through In, and seen their states
	// in that run, at the same positions. runChecks and Set.apply write
	// them with Set.updateMu held.
	//
	// Skipping relies on state identity: resolve returns the old state
	// of a var that does not change and Snapshot.with keeps it, so only
	// a new state runs a check again. Code that replaces states with
	// equal ones (as Var.settle does) must refresh the records (see
	// resettle), or checks run once more than needed. Code that changes
	// a value without a new state would make checks skip wrongly.
	passed bool
	read   []int
	seen   []any
}

// skip reports whether the run of c on snap can be skipped: its last run
// passed, and the vars it read through In have the same states in snap.
// c would then read the same values and, being deterministic, pass
// again. A check is never skipped if it never ran, if its last run failed
// (with an error or a panic), or if it read no var through In, since what
// it depends on is then unknown. Set.updateMu must be held.
func (c *setCheck) skip(snap *Snapshot) bool {
	if !c.passed || len(c.read) == 0 {
		return false
	}
	for k, i := range c.read {
		if snap.state(i) != c.seen[k] {
			return false
		}
	}
	return true
}

// resettle replaces the states recorded by the last run of c with those
// of the same vars in snap, the Snapshot of the first successful read of
// the sources after that read settled its states (see Var.settle). c ran
// on the states of that read, which settle replaced with states of the
// same values, so c passes on snap too. Set.updateMu must be held.
func (c *setCheck) resettle(snap *Snapshot) {
	for k, i := range c.read {
		c.seen[k] = snap.state(i)
	}
}

// record records the run of c on snap: whether it passed and, if it did,
// the vars it read through In with their states in snap. Set.updateMu
// must be held.
func (c *setCheck) record(snap *Snapshot, passed bool, read []int) {
	c.passed, c.read, c.seen = passed, nil, nil
	if !passed {
		return
	}
	c.read = read
	c.seen = make([]any, len(read))
	for k, i := range read {
		c.seen[k] = snap.state(i)
	}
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
// restart would apply. If a check returns an error or panics, the update
// fails and changes nothing. See "Checks" in the package docs.
//
// An update skips a check whose last run passed if none of the vars that
// it read with In has changed. So fn must be deterministic, and read the
// values it checks only with In: what it reads any other way, such as
// with [Var.Load], from [Set.Snapshot], a clock or a file, does not make
// it run again. A check that read no var with In, or whose last run
// failed, runs on every update. Every check runs on the first successful
// read of the sources and on the values of a restart.
//
// fn must not call Var.Load or [Group.Load] on the vars of s, which
// return the running values: such a call fails the update, at Init and at
// every later run, with an error that names what fn loaded, never its
// value. To compare with the running values, read them from Set.Snapshot
// and read the same vars with In too. The vars of another Set are not
// part of the update, so fn may read them with Load. fn runs while its
// update holds the lock of the updates, so an update that fn makes fails
// with [ErrReentrant].
//
// The update fails with the errors of all the checks that failed. The
// error of fn follows "midflight: " with no name, as fn may read any var,
// so its message must say what it checks; the errors of Group.Check start
// with the key of the group. Each error names the vars that the check
// read with In from a source other than their default, with their origins
// ("server.timeout from file "config.yaml:3:12""), and starts with "after
// a restart: " for the values of a restart. A panic gives a
// [*PanicError]. The error of a
// check that read a secret var with In, or was given the value of a
// Group with a secret field, is replaced. So is the error of a check that
// called Load on a var of s, by the error of that call. A secret read any
// other way, such as through Set.Snapshot or from another Set, does not
// change the error, which then must not show it.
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
// checks pass. Except at startup, a check is skipped if its last run
// passed on the same states (see setCheck.skip).
//
// If sources (the update reads the files, and at Init the environment
// and the flags) and the checks pass, all of them run again on the state
// that a restart would give (see Var.sourcesState), if it may differ from
// the running one (see restartDiffers). An override or a clear cannot
// change that state, so it is checked on the running state only. If
// startup, the update is the first successful read of the sources, which
// runs every check. A check that calls Var.Load or Group.Load on a var of
// s fails, in every run (see runChecks).
//
// s.updateMu must be held, so that no other update is applied before this
// one, and s.mu not.
func (s *Set) checkUpdate(next *Snapshot, all []resolvedUpdate, sources, startup bool) error {
	s.mu.Lock()
	checks := s.checks
	s.mu.Unlock()
	if len(checks) == 0 {
		return nil
	}
	errs := s.runChecks(checks, next, false, startup)
	if len(errs) > 0 || !sources || !slices.ContainsFunc(next.entries, func(e entry) bool {
		return restartDiffers(e, next.state(e.common().index))
	}) {
		return errors.Join(errs...)
	}
	// The states of a restart are always new, never those of an earlier
	// run, so no check could be skipped on them anyway.
	restart := newSnapshot(s, next.entries, func(i int) any { return next.entries[i].sourcesState(nil) })
	for _, r := range all {
		i := r.e.common().index
		restart.chunks[i>>chunkBits][i&chunkMask] = r.e.sourcesState(r.updates)
	}
	return errors.Join(s.runChecks(checks, restart, true, startup)...)
}

// runChecks runs checks on snap and returns their errors, each naming the
// vars that the check read from a source other than their default.
//   - If restart, snap holds the states that a restart would apply, and
//     no run is recorded.
//   - Otherwise each check records its run (see setCheck.record) and,
//     unless startup, is skipped when setCheck.skip allows.
//   - s.checking is set while each check runs, so that a check that calls
//     Var.Load or Group.Load on a var of s fails with an error that names
//     what it loaded, never a value. Once the check returns, its calls are
//     told from those of the checks of other Sets that ran at the same
//     time by the ID of the calling goroutine (see
//     checkReads.keepOwnLoads).
//
// inCheck finds the checks by the name of runChecks on the stack (see
// runChecksName). s.updateMu must be held.
func (s *Set) runChecks(checks []*setCheck, snap *Snapshot, restart, startup bool) []error {
	var errs []error
	skipped := 0
	for _, c := range checks {
		if !restart && !startup && c.skip(snap) {
			skipped++
			continue
		}
		reads := new(checkReads)
		view := &Snapshot{set: s, entries: snap.entries, chunks: snap.chunks, reads: reads}
		var err error
		p := catch(PanicSetCheck, func() {
			s.checking.Store(reads)
			defer s.checking.Store(nil)
			err = c.fn(view)
		})
		reads.keepOwnLoads()
		secret, in, loads := reads.result()
		passed := p == nil && len(loads) == 0 && err == nil
		if !restart {
			c.record(snap, passed, in)
		}
		switch {
		case p != nil && secret != nil:
			err = &PanicError{Value: fmt.Sprintf("(redacted, as the check read the secret %s)", secret.key), kind: p.kind}
		case p != nil:
			err = p
		case len(loads) > 0:
			// It names vars and groups, never values, so it needs no
			// redaction.
			hint := "read it with In on the Snapshot given to the check"
			if c.given {
				hint = "check the struct given to the check, or read it with In in a check made with Set.Check"
			}
			err = fmt.Errorf("check read %s with Load, which returns the running value instead of the value of the update: %s",
				strings.Join(loads, ", "), hint)
		case err == nil:
			continue
		case secret != nil:
			err = fmt.Errorf("check failed (redacted, as it read the secret %s)", secret.key)
		}
		msg := "midflight: "
		if restart {
			msg += "after a restart: "
		}
		if c.name != "" {
			msg += c.name + ": "
		}
		msg += err.Error()
		var from []string // the vars read from sources other than their default
		for _, i := range in {
			if h := snap.entries[i].head(snap.state(i)); h.source != SourceDefault {
				from = append(from, fmt.Sprintf("%s from %s %q", snap.entries[i].common().key, h.source, h.origin))
			}
		}
		if len(from) > 0 {
			msg += " (read " + strings.Join(from, ", ") + ")"
		}
		errs = append(errs, newErrorMsg("", 0, "", err, msg)) // no single source
	}
	s.trace(context.Background(), "midflight: checks of the set ran", "checks", len(checks)-skipped, "failed", len(errs), "restart", restart, "skipped", skipped)
	return errs
}
