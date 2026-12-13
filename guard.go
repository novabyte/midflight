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
// once and changes nothing. Test for it with [errors.Is]. Two kinds of
// call fail this way:
//   - An update ([Var.Override], [Var.ClearOverride], [Set.Update],
//     [Set.Reload], [Set.Init], or setting the flag of a var while Init
//     runs) made by code that an update runs while it holds the lock that
//     serializes the updates of its Set. That code is a var check that
//     Init, Reload or Set.Update runs (see [Check]), a Set check
//     ([Set.Check], [Group.Check]), a [WithEqual] or [WithClone]
//     function, an unmarshaling method of a value, or the handler of the
//     logger for a trace record (see [WithLogger]). The update would wait
//     for that lock.
//   - [Set.Sync], while updates wait to be delivered, called by code that
//     the delivery goroutine runs (an observer, a [Set.OnOverride] or
//     [MetricsHooks] function, or the handler of the logger), which Sync
//     would wait for. Or called by code that an update runs, as above,
//     since the observers that Sync waits for may make an update.
//
// Such code is recognized from the stack of the calling goroutine, which
// does not tell Sets apart. So the same call made to another Set also
// fails if that Set is busy (its lock is held or updates wait to be
// delivered), rather than wait for it, which could deadlock too. A call
// made by another goroutine that such code waits for is not recognized
// and still deadlocks (Init and Reload wait until their context is done).
var ErrReentrant = errors.New("called by code that it would wait for")

// updatingName and drainName are the runtime names of Set.updating and
// Set.drain, which stackFrames matches on the stack. Inlining is harmless,
// as inlined calls keep frames under their own names, but renaming either
// function silently breaks the detection of calls that would deadlock
// (see ErrReentrant). TestGuardNames checks the names.
var (
	updatingName = reflect.TypeFor[Set]().PkgPath() + ".(*Set).updating"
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
// it does so at once if ctx is already done. s.mu must not be held.
func (s *Set) updating(ctx context.Context, fn func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !s.updateMu.TryLock() {
		if n, _ := stackFrames(); n > 1 { // this call is one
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
// itself) or runs code that an update runs (whose observers may wait for
// that update). It walks the stack, so call it only when there are
// updates to wait for.
func waitError(what string) error {
	updating, draining := stackFrames()
	switch {
	case draining > 0:
		return &messageError{msg: "midflight: " + what + " by an observer or other code that delivers the updates: it would wait for itself",
			err: ErrReentrant}
	case updating > 0:
		return &messageError{msg: "midflight: " + what + " during an update, by a check or other code that the update runs: it could deadlock",
			err: ErrReentrant}
	}
	return nil
}

// stackFrames counts the frames of Set.updating and Set.drain on the
// whole stack of the calling goroutine (see onStack). A frame of updating
// means the goroutine holds the update lock of a Set and runs code that
// the update runs, unless it is the call of updating that asks. A frame
// of drain means it delivers the updates of a Set. It is slow and
// allocates, so call it only when a lock is busy or a call would wait.
func stackFrames() (updating, draining int) {
	onStack(func(f runtime.Frame) bool {
		switch f.Function {
		case updatingName:
			updating++
		case drainName:
			draining++
		}
		return true
	})
	return updating, draining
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
// Set.updateMu). Unlike a sync.Mutex, a wait for it can stop when a
// context is done. It is a 1-slot channel that holds a value while the
// lock is held. New makes it.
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
