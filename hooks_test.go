// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import "log/slog"

// These unexported Options set the test hooks of a Set (see testHooks).
// Programs cannot use them.

// withLogDest returns an Option that sends the records of a Set without a
// logger to h instead of the handler of slog.Default. Parallel tests use it
// to check those records without slog.SetDefault.
func withLogDest(h slog.Handler) Option {
	return Option{func(o *options) { hooksOf(o).logDest = h }}
}

// withBeforeUpdate returns an Option that makes Set.set call fn before it
// takes updateMu. The caller of Set.set has already passed Set.refused and
// parsed the value, so fn lets a test run an Init in between.
func withBeforeUpdate(fn func()) Option {
	return Option{func(o *options) { hooksOf(o).beforeUpdate = fn }}
}

// withAfterRead returns an Option that makes Set.reload call fn once it has
// read the sources, before it takes updateMu to apply them, while it holds
// readMu. It lets a test start a newer read in between.
func withAfterRead(fn func()) Option {
	return Option{func(o *options) { hooksOf(o).afterRead = fn }}
}

// withMaxQueue returns an Option that replaces maxQueue with n: the number
// of notifications that may wait before they are folded (see Set.enqueue).
// It lets a test fold after a few updates.
func withMaxQueue(n int) Option {
	return Option{func(o *options) { hooksOf(o).maxQueue = n }}
}

// withMaxQueueChanges returns an Option that replaces maxQueueChanges with
// n: the number of changes and override operations that the waiting
// notifications may hold before they are folded (see Set.enqueue). It lets
// a test fold a few updates of a few vars.
func withMaxQueueChanges(n int) Option {
	return Option{func(o *options) { hooksOf(o).maxQueueChanges = n }}
}

// withAfterCommit returns an Option that makes Set.apply call fn once it
// has stored the states of an update, before the update is enqueued, while
// it holds updateMu. It lets a test act while Load shows values that are
// not yet enqueued.
func withAfterCommit(fn func()) Option {
	return Option{func(o *options) { hooksOf(o).afterCommit = fn }}
}

// hooksOf returns the test hooks of o, creating them if o has none.
func hooksOf(o *options) *testHooks {
	if o.hooks == nil {
		o.hooks = new(testHooks)
	}
	return o.hooks
}
