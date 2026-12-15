// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

// TestReentrantWaits checks that a call that would wait for the code that
// made it waits until its context is done, returns an error that wraps
// the error of the context and changes nothing: an override, a clear, an
// Update and a Reload made by a Set check, and Sync called by an observer.
// The update that runs the check succeeds. Before, the Set walked the
// stack to find such calls and returned ErrReentrant at once.
func TestReentrantWaits(t *testing.T) {
	t.Parallel()
	const wait = 10 * time.Millisecond
	s := New(WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	b := s.Define("b", 0, "", Dynamic())
	var armed atomic.Bool
	var got []error
	s.Check(func(*Snapshot) error {
		if !armed.Load() {
			return nil
		}
		for _, call := range []func(ctx context.Context) error{
			func(ctx context.Context) error { return b.Override(ctx, 1, "inner") },
			func(ctx context.Context) error { return b.ClearOverride(ctx, "inner") },
			func(ctx context.Context) error {
				return s.Update(ctx, "inner", func(tx *Tx) error { tx.Override(b, 1); return nil })
			},
			s.Reload,
		} {
			ctx, cancel := context.WithTimeout(context.Background(), wait)
			got = append(got, call(ctx))
			cancel()
		}
		return nil
	})
	var syncErr error
	a.Observe(t.Context(), func(c Change[int]) {
		if c.Value == 3 {
			ctx, cancel := context.WithTimeout(context.Background(), wait)
			defer cancel()
			syncErr = s.Sync(ctx)
		}
	})
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := b.Override(t.Context(), 2, "admin"); err != nil { // for the clear
		t.Fatal(err)
	}
	armed.Store(true)
	reentryWithin(t, "Override", func() {
		if err := a.Override(t.Context(), 1, "admin"); err != nil {
			t.Errorf("the override that runs the check: %v", err)
		}
	})
	armed.Store(false)
	if len(got) != 4 {
		t.Fatalf("%d calls by the check, want 4", len(got))
	}
	for i, err := range got {
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("call %d by the check: %v, want an error that wraps context.DeadlineExceeded", i, err)
		}
	}
	wantValue(t, a, 1, SourceOverride)
	wantValue(t, b, 2, SourceOverride)
	if err := a.Override(t.Context(), 3, "admin"); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	if !errors.Is(syncErr, context.DeadlineExceeded) {
		t.Errorf("Sync by an observer: %v, want context.DeadlineExceeded", syncErr)
	}
}

// TestReentrantUnlocked checks that var checks that run before an update
// takes updateMu, on the value given to Var.Override or a flag, may make
// updates.
func TestReentrantUnlocked(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	other := s.Define("other", 0, "", Dynamic())
	var inner []error
	x := s.Define("x", 0, "", Dynamic(), Check(func(v int) error {
		if v != 0 {
			inner = append(inner, other.Override(context.Background(), v, "check"))
		}
		return nil
	}))
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var err error
	reentryWithin(t, "Override", func() {
		err = x.Override(context.Background(), 7, "admin")
	})
	if err != nil {
		t.Fatalf("Override: %v", err)
	}
	if len(inner) != 1 || inner[0] != nil {
		t.Fatalf("Override in the checks of x: %v", inner)
	}
	wantValue(t, other, 7, SourceOverride)
}

// TestReentrantConcurrent checks that an update made by another goroutine
// while a Set check runs waits for the update in progress and then
// succeeds.
func TestReentrantConcurrent(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	b := s.Define("b", 0, "", Dynamic())
	entered, release := make(chan struct{}), make(chan struct{})
	var blocked atomic.Bool
	s.Check(func(snap *Snapshot) error {
		if a.In(snap) == 1 && blocked.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
		return nil
	})
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	errA, errB := make(chan error, 1), make(chan error, 1)
	go func() { errA <- a.Override(context.Background(), 1, "first") }()
	select {
	case <-entered:
	case <-time.After(reentryTimeout):
		t.Fatal("the check did not run")
	}
	go func() { errB <- b.Override(context.Background(), 2, "second") }()
	select {
	case err := <-errB:
		t.Fatalf("Override of b returned %v while the check of the Override of a runs", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	for _, ch := range []chan error{errA, errB} {
		select {
		case err := <-ch:
			if err != nil {
				t.Errorf("Override: %v", err)
			}
		case <-time.After(reentryTimeout):
			t.Fatal("Override did not return: deadlock")
		}
	}
	wantValue(t, a, 1, SourceOverride)
	wantValue(t, b, 2, SourceOverride)
}

// TestReentrantRead checks that a var check of a value of the files, which
// a reload runs while it reads the files, before it takes updateMu, may
// make an override: the override does not wait for the reload, which
// applies its files with it.
func TestReentrantRead(t *testing.T) {
	t.Parallel()
	fsys := &lockedFS{files: fstest.MapFS{"c.yaml": {Data: []byte("checked: 1\n")}}}
	s := New(WithFS(fsys), WithFiles("c.yaml"), WithLogger(discard))
	other := s.Define("other", 0, "", Dynamic())
	var armed, fired atomic.Bool
	var got error
	s.Define("checked", 0, "", Dynamic(), Check(func(v int) error {
		if v == 2 && armed.Load() && fired.CompareAndSwap(false, true) {
			got = other.Override(t.Context(), 7, "inner")
		}
		return nil
	}))
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	fsys.set("c.yaml", &fstest.MapFile{Data: []byte("checked: 2\n")})
	armed.Store(true)
	var err error
	reentryWithin(t, "Reload", func() { err = s.Reload(t.Context()) })
	if err != nil {
		t.Fatal(err)
	}
	if !fired.Load() {
		t.Fatal("the check did not run during the read")
	}
	if got != nil {
		t.Fatalf("Override during the read: %v", got)
	}
	wantValue(t, s.keys["checked"].(*Var[int]), 2, SourceFile)
	wantValue(t, other, 7, SourceOverride)
}
