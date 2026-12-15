// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import "context"

// updating calls fn with s.updateMu held and returns nil. Every lock of
// s.updateMu goes through it. A free lock is taken at once; otherwise
// updating waits for it until ctx is done, then returns ctx.Err() without
// calling fn. It does so at once if ctx is already done. Code that an
// update runs holds the lock, so an update that it makes waits until its
// ctx is done (see "Errors and panics" in the package docs). s.mu must
// not be held.
func (s *Set) updating(ctx context.Context, fn func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !s.updateMu.TryLock() {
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
// taking updateMu inside, never the other way round, so code that an
// update or a reload runs must not call them. A free lock is taken at
// once; otherwise reading waits for it until ctx is done, then returns
// ctx.Err() without calling fn. It does so at once if ctx is already
// done. No lock of s may be held.
func (s *Set) reading(ctx context.Context, fn func()) error {
	if err := ctx.Err(); err != nil {
		return err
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
