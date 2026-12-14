// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"errors"
	"reflect"
	"runtime"
)

// ErrReentrant is wrapped by the error of a call that would deadlock
// because it would wait for the code that made it. Such a call returns at
// once and changes nothing. Test for it with [errors.Is]. Three kinds of
// call fail this way:
//   - An update ([Var.Override], [Var.ClearOverride], [Set.Update], or
//     setting the flag of a var while Init runs) made by code that an
//     update runs while it holds the lock that serializes the updates of
//     its Set. That code is a Set check ([Set.Check], [Group.Check]), a
//     [WithEqual] function, the handler of the logger for a trace record
//     (see [WithLogger]), or a var check, an unmarshaling method of a value
//     or a [WithClone] function that runs on a value that the update
//     reads under the lock: the changes of Set.Update, and the sources of
//     a struct or map var that a reload reads again onto its new files
//     (see "Sources and precedence" in the package docs). The update
//     would wait for that lock. The code that runs on the values of the
//     files and the environment, and the checks of the value given to
//     Var.Override, run before the lock is taken, so they may make
//     updates.
//   - [Set.Init] or [Set.Reload] called by any code that an update runs,
//     as above, or that a reload runs while it reads the files. A reload
//     holds a lock of its own from the start of its read until its values
//     are applied, so that reads apply in order.
//   - [Set.Sync], while updates wait to be delivered, called by code that
//     the delivery goroutine runs (an observer, a [Set.OnOverride] or
//     [MetricsHooks] function, or the handler of the logger), which Sync
//     would wait for. Or called by code that an update or a reload runs,
//     as above, since the observers that Sync waits for may make an update.
//
// Such code is recognized from the stack of the calling goroutine, which
// does not tell Sets apart. So an update of another Set made by such code
// also fails if that Set is busy (its lock is held), rather than wait for
// it, which could deadlock too, and Init and Reload of another Set always
// fail. A call made by another goroutine that such code waits for is not
// recognized and still deadlocks (Init, Reload and the updates wait until
// their context is done).
var ErrReentrant = errors.New("called by code that it would wait for")

// updatingName, readingName and drainName are the runtime names of
// Set.updating, Set.reading and Set.drain, which stackFrames matches on
// the stack. Inlining is harmless, as inlined calls keep frames under
// their own names, but renaming any of them silently breaks the detection
// of calls that would deadlock (see ErrReentrant). TestGuardNames checks
// the names.
var (
	updatingName = reflect.TypeFor[Set]().PkgPath() + ".(*Set).updating"
	readingName  = reflect.TypeFor[Set]().PkgPath() + ".(*Set).reading"
	drainName    = reflect.TypeFor[Set]().PkgPath() + ".(*Set).drain"
)

// updating calls fn with s.updateMu held and returns nil. Every lock of
// s.updateMu goes through it, so that user code run under the lock
// (checks, WithEqual and WithClone functions, unmarshaling methods, the
// logger) has updating on its stack.
//
// A free lock is taken at once, at no extra cost. On contention updating
// walks the stack (see stackFrames): if updating is already there, the
// goroutine runs code that an update runs, holding the lock of s or of
// another Set, so updating returns ErrReentrant itself without calling
// fn, and the caller wraps it (see reentrantError). Otherwise it waits for
// the lock until ctx is done, then returns ctx.Err() without calling fn;
// it does so at once if ctx is already done. A frame of reading does not
// count: the goroutine that holds updateMu never waits for readMu (see
// reading), so code that a reload runs while it reads the files, before
// it takes updateMu, may wait for it. s.mu must not be held.
func (s *Set) updating(ctx context.Context, fn func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !s.updateMu.TryLock() {
		if n, _, _ := stackFrames(); n > 1 { // this call is one
			return ErrReentrant
		}
		if err := s.updateMu.lock(ctx); err != nil {
			return err
		}
	}
	defer s.updateMu.Unlock()
	fn()
	return nil
}

// reading calls fn with s.readMu held and returns nil. Init and Reload
// take readMu through it, and hold it while they read the files and the
// environment and until they have applied their values (see Set.reload),
// taking updateMu inside, never the other way round.
//
// reading always walks the stack (see stackFrames), as a reload is rare
// and slow anyway: if updating or another reading is on it, the
// goroutine runs code that an update or a reload runs, which may hold
// updateMu or readMu (of s or of another Set), so reading returns
// ErrReentrant without calling fn. So the goroutine that holds updateMu
// never waits for readMu, and Init refuses such a call before it counts
// as called. Otherwise reading waits for the lock until ctx is done, then
// returns ctx.Err() without calling fn; it does so at once if ctx is
// already done. No lock of s may be held.
func (s *Set) reading(ctx context.Context, fn func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if updating, reading, _ := stackFrames(); updating > 0 || reading > 1 { // this call is one
		return ErrReentrant
	}
	if !s.readMu.TryLock() {
		if err := s.readMu.lock(ctx); err != nil {
			return err
		}
	}
	defer s.readMu.Unlock()
	fn()
	return nil
}

// reentrantMsg returns the error message for what, such as "Override of
// db.port called", when code that an update runs calls it (see
// ErrReentrant).
func reentrantMsg(what string) string {
	return "midflight: " + what + " during an update, by a check or other code that the update runs: it would deadlock"
}

// reentrantError returns the error, wrapping ErrReentrant, of what, such
// as "Reload called", when code that an update runs calls it.
func reentrantError(what string) error {
	return &messageError{msg: reentrantMsg(what), err: ErrReentrant}
}

// waitError returns the error of what, a call that waits for the delivery
// of updates, such as "Sync called". It is not nil if the calling
// goroutine delivers the updates of a Set (the call would wait for
// itself) or runs code that an update or a reload runs (whose observers
// may wait for that update, or for the lock of reads that the reload
// holds). It walks the stack, so call it only when there are updates to
// wait for.
func waitError(what string) error {
	updating, reading, draining := stackFrames()
	switch {
	case draining > 0:
		return &messageError{msg: "midflight: " + what + " by an observer or other code that delivers the updates: it would wait for itself",
			err: ErrReentrant}
	case updating > 0 || reading > 0:
		return &messageError{msg: "midflight: " + what + " during an update, by a check or other code that the update runs: it could deadlock",
			err: ErrReentrant}
	}
	return nil
}

// stackFrames counts the frames of Set.updating, Set.reading and
// Set.drain on the whole stack of the calling goroutine (see onStack). A
// frame of updating means the goroutine holds the update lock of a Set
// and runs code that the update runs, and one of reading that it holds
// the read lock of a Set (see Set.readMu), unless it is the call that
// asks. A frame of drain means it delivers the updates of a Set. It is
// slow and allocates, so call it only when a lock is busy, a call would
// wait, or for a reload.
func stackFrames() (updating, reading, draining int) {
	onStack(func(f runtime.Frame) bool {
		switch f.Function {
		case updatingName:
			updating++
		case readingName:
			reading++
		case drainName:
			draining++
		}
		return true
	})
	return updating, reading, draining
}

// stackBuffer is how many program counters onStack reads first, before it
// retries with larger buffers for a deeper stack.
const stackBuffer = 64

// onStack calls fn with each frame of the calling goroutine's stack, from
// the caller of onStack to the bottom, until fn returns false. It has no
// depth limit, so that inCheck and stackFrames never miss a frame
// silently. Inlined calls have frames of their own, named after the
// inlined function (see runtime.CallersFrames). It reads stackBuffer
// program counters first, then doubles the buffer until the stack fits.
// A stack that fits the first buffer costs two allocations: the buffer,
// which the runtime's frames keep, and the frames.
func onStack(fn func(f runtime.Frame) bool) {
	var buf [stackBuffer]uintptr
	pcs := buf[:]
	n := runtime.Callers(2, pcs) // from the caller of onStack
	for n == len(pcs) {          // the stack may hold more
		pcs = make([]uintptr, 2*len(pcs))
		n = runtime.Callers(2, pcs)
	}
	frames := runtime.CallersFrames(pcs[:n])
	for more := n > 0; more; {
		var f runtime.Frame
		f, more = frames.Next()
		if !fn(f) {
			return
		}
	}
}

// updateLock is the lock that serializes the updates of a Set (see
// Set.updateMu), or its reads (see Set.readMu). Unlike a sync.Mutex, a
// wait for it can stop when a context is done. It is a 1-slot channel that
// holds a value while the lock is held. New makes it.
type updateLock chan struct{}

// newUpdateLock returns an unlocked updateLock.
func newUpdateLock() updateLock { return make(updateLock, 1) }

// TryLock takes l if it is free, and reports whether it did.
func (l updateLock) TryLock() bool {
	select {
	case l <- struct{}{}:
		return true
	default:
		return false
	}
}

// lock waits for l and takes it. If ctx is done first, it returns
// ctx.Err() without l.
func (l updateLock) lock(ctx context.Context) error {
	select {
	case l <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Unlock releases l, which must be held.
func (l updateLock) Unlock() { <-l }
