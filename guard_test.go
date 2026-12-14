// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

// reentryHandler is a slog.Handler that enables every level and calls on
// with each record. Tests use it to make a call from the logger's handler.
type reentryHandler struct{ on func(slog.Record) }

func (h reentryHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h reentryHandler) Handle(_ context.Context, r slog.Record) error {
	h.on(r)
	return nil
}

func (h reentryHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h reentryHandler) WithGroup(string) slog.Handler      { return h }

// TestReentrantUpdate checks that an update made by code that an update runs
// while holding updateMu (a Set check, a Group check, a WithEqual function,
// the logger's handler), during Init or a later update, returns at once an
// error that wraps ErrReentrant and changes nothing, and so do Init and
// Reload called by a var check that Init or Reload runs on the values of
// the files, before it takes updateMu (TestReentrantRead checks the
// updates made there, which succeed). The update that runs the code
// succeeds. Before, the call waited forever for the lock that its own
// goroutine held.
func TestReentrantUpdate(t *testing.T) {
	t.Parallel()
	type group struct {
		N int `usage:"n"`
	}
	ops := []struct {
		name, msg string
		key       bool // the error is an *Error of the key other
		fn        func(s *Set, other *Var[int]) error
	}{
		{"Var.Override", "Override of other called", true, func(_ *Set, v *Var[int]) error { return v.Override(context.Background(), 1, "inner") }},
		{"Var.ClearOverride", "ClearOverride of other called", true, func(_ *Set, v *Var[int]) error { return v.ClearOverride(context.Background(), "inner") }},
		{"Tx.Patch", "Update called", false, func(s *Set, _ *Var[int]) error { return patch(s, "other", "1", "inner") }},
		{"Tx.ClearOverride", "Update called", false, func(s *Set, _ *Var[int]) error { return clearKey(s, "other", "inner") }},
		{"Reload", "Reload called", false, func(s *Set, _ *Var[int]) error { return s.Reload(t.Context()) }},
		{"Init", "Init called", false, func(s *Set, _ *Var[int]) error { return s.Init(t.Context()) }},
		{"Set.Update", "Update called", false, func(s *Set, v *Var[int]) error {
			return s.Update(context.Background(), "inner", func(tx *Tx) error { tx.Override(v, 1); return nil })
		}},
	}
	wheres := []string{"check of a var", "check of the Set", "Group.Check", "WithEqual function", "logger"}
	for _, where := range wheres {
		whens := []string{"Init", "Reload", "Override", "Update"}
		if where == "check of a var" {
			// An Override checks its value before it takes the lock (see
			// TestReentrantUnlocked), and TestUpdateReentrant checks Update.
			whens = whens[:2]
		}
		for _, when := range whens {
			for _, op := range ops {
				if where == "check of a var" && op.name != "Reload" && op.name != "Init" {
					continue // runs before updateMu: see TestReentrantRead
				}
				t.Run(where+"/"+when+"/"+op.name, func(t *testing.T) {
					t.Parallel()
					var (
						armed, fired atomic.Bool
						got          error
						s            *Set
						other        *Var[int]
					)
					call := func() {
						if armed.Load() && fired.CompareAndSwap(false, true) {
							got = op.fn(s, other)
						}
					}
					fsys := fstest.MapFS{"c.yaml": {Data: []byte("checked: 1\n")}}
					log := discard
					if where == "logger" {
						log = slog.New(reentryHandler{on: func(r slog.Record) {
							if r.Message == "midflight: update applied" {
								call()
							}
						}})
					}
					rec := new(recorder)
					s = New(WithFS(fsys), WithFiles("c.yaml"), WithLogger(log), WithMetricsHooks(rec.metrics()), WithEqual(reentryEqual.Equal))
					other = s.Define("other", 0, "", Dynamic())
					target := other // the var that the outer update changes
					var checkOpts []VarOption
					if where == "check of a var" {
						checkOpts = append(checkOpts, Check(func(int) error { call(); return nil }))
					}
					s.Define("checked", 0, "", checkOpts...)
					eq := s.Define("eq", reentryEqual{}, "", Dynamic())
					switch where {
					case "check of the Set":
						s.Check(func(*Snapshot) error { call(); return nil })
					case "Group.Check":
						// The check reads only the vars of its group, and an
						// update that changes none of them skips it (see
						// Set.Check), so the outer update changes one.
						var def group
						g := s.Bind("g", &def, Field(&def.N, "n", Dynamic()))
						g.Check(func(group) error { call(); return nil })
						target = g.Var(&def.N)
						fsys["c.yaml"].Data = []byte("checked: 1\ng:\n  n: 1\n")
					case "WithEqual function":
						eq = s.Define("eq2", reentryEqual{hook: call}, "", Dynamic())
					}
					update := func() error { return s.Init(t.Context()) }
					switch when {
					case "Reload":
						update = func() error {
							if where == "Group.Check" {
								fsys["c.yaml"].Data = []byte("checked: 1\ng:\n  n: 2\n")
							}
							return s.Reload(t.Context())
						}
					case "Override":
						update = func() error { return target.Override(context.Background(), 5, "outer") }
						if where == "WithEqual function" {
							update = func() error { return eq.Override(context.Background(), reentryEqual{N: 2, hook: call}, "outer") }
						}
					case "Update":
						update = func() error {
							return s.Update(context.Background(), "outer", func(tx *Tx) error {
								tx.Override(target, 5)
								if where == "WithEqual function" {
									tx.Override(eq, reentryEqual{N: 2, hook: call})
								}
								return nil
							})
						}
					}
					if when != "Init" {
						if err := s.Init(t.Context()); err != nil {
							t.Fatal(err)
						}
					}
					armed.Store(true)
					var err error
					reentryWithin(t, when, func() { err = update() })
					if err != nil {
						t.Fatalf("%s: %v", when, err)
					}
					if !fired.Load() {
						t.Fatalf("the %s was not called during %s", where, when)
					}
					if !errors.Is(got, ErrReentrant) {
						t.Fatalf("%s returned %v, want an error that wraps ErrReentrant", op.name, got)
					}
					wantError(t, got, "midflight: "+op.msg+" during an update, by a check or other code that the update runs: it would deadlock")
					if op.key {
						for e := range Errors(got) {
							if e.Key != "other" || e.Source != SourceOverride || e.Origin != "inner" || e.Err != ErrReentrant {
								t.Errorf("Errors: %+v, want key other, source override, origin inner, Err ErrReentrant", e)
							}
						}
					}
					if info := other.Info(); info.Value == 1 || info.Origin == "inner" {
						t.Errorf("other changed by the refused call: %+v", info)
					}
					rec.mu.Lock()
					defer rec.mu.Unlock()
					if len(rec.rejected) > 0 || len(rec.panics) > 0 { // an error of the program, not a rejected value
						t.Errorf("reported as rejected %v, panics %v", rec.rejected, rec.panics)
					}
				})
			}
		}
	}
	t.Run("deep stack", func(t *testing.T) {
		t.Parallel()
		s := New(WithLogger(discard))
		a := s.Define("a", 0, "", Dynamic())
		var armed atomic.Bool
		var got error
		var deep func(n int) error
		deep = func(n int) error {
			if n == 0 {
				return a.Override(context.Background(), 1, "inner")
			}
			return deep(n - 1)
		}
		s.Check(func(*Snapshot) error {
			if armed.Load() {
				got = deep(1000)
			}
			return nil
		})
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		armed.Store(true)
		var err error
		reentryWithin(t, "Reload", func() { err = s.Reload(t.Context()) })
		if err != nil {
			t.Fatal(err)
		}
		if !errors.Is(got, ErrReentrant) {
			t.Errorf("Override 1000 frames deep in a check returned %v, want ErrReentrant", got)
		}
	})
	t.Run("flag", func(t *testing.T) {
		t.Parallel()
		flags := newFlags()
		s := New(WithFlags(flags), WithLogger(discard))
		s.Define("a", 0, "")
		var got error
		s.Check(func(*Snapshot) error {
			got = flags.Set("a", "1")
			return nil
		})
		if err := flags.Parse(nil); err != nil {
			t.Fatal(err)
		}
		var err error
		reentryWithin(t, "Init", func() { err = s.Init(t.Context()) })
		if err != nil {
			t.Fatal(err)
		}
		if !errors.Is(got, ErrReentrant) {
			t.Fatalf("flag set by a check during Init returned %v, want ErrReentrant", got)
		}
		wantError(t, got, "midflight: flag -a set during an update")
	})
}

// TestReentrantUnlocked checks that var checks that run before an update
// takes updateMu, on the value given to Var.Override or a flag, may still
// make updates, as before.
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
// while a Set check runs still waits for the update in progress and then
// succeeds. Only the goroutine that runs the check is refused.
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

// TestReentrantSync checks that Sync, called by code that the delivery
// goroutine runs, returns at once an error that wraps ErrReentrant. That
// code is an observer of a var, a group or the Set, the first call of an
// observer added by an observer, an OnOverride or MetricsHooks function, or
// the logger's handler. Init called there returns its error too instead of
// waiting. Before, Sync waited for itself, and nothing was delivered again.
func TestReentrantSync(t *testing.T) {
	t.Parallel()
	type group struct {
		N int
	}
	for _, where := range []string{"Var.Observe", "Group.Observe", "Set.Observe", "nested Observe", "OnOverride", "MetricsHooks.Changed", "logger"} {
		t.Run(where, func(t *testing.T) {
			t.Parallel()
			var (
				armed, fired     atomic.Bool
				syncErr, loadErr error
				s                *Set
				ctx, cancel      = context.WithCancel(context.Background())
			)
			defer cancel()
			call := func() {
				if armed.Load() && fired.CompareAndSwap(false, true) {
					wait, cancel := context.WithTimeout(context.Background(), reentryTimeout)
					defer cancel()
					syncErr = s.Sync(wait)
					loadErr = s.Init(t.Context())
				}
			}
			opts := []Option{WithLogger(discard)}
			switch where {
			case "MetricsHooks.Changed":
				opts = append(opts, WithMetricsHooks(MetricsHooks{Changed: func(string, Source) { call() }}))
			case "logger":
				opts = []Option{WithLogger(slog.New(reentryHandler{on: func(r slog.Record) {
					if r.Message == "midflight: value changed" {
						call()
					}
				}}))}
			}
			s = New(opts...)
			def := group{}
			g := s.Bind("g", &def, Field(&def.N, "n", Dynamic()))
			a := g.Var(&def.N)
			b := s.Define("b", 0, "")
			switch where {
			case "Var.Observe":
				a.Observe(ctx, func(Change[int]) { call() })
			case "Group.Observe":
				g.Observe(ctx, func(group) { call() })
			case "Set.Observe":
				s.Observe(ctx, func(*Snapshot) { call() }, a)
			case "nested Observe":
				a.Observe(ctx, func(c Change[int]) {
					if !c.Initial {
						b.Observe(ctx, func(Change[int]) { call() })
					}
				})
			case "OnOverride":
				s.OnOverride(ctx, func(string, []OverrideOp) { call() })
			}
			if err := s.Init(t.Context()); err != nil {
				t.Fatal(err)
			}
			armed.Store(true)
			if err := a.Override(t.Context(), 1, "admin"); err != nil {
				t.Fatal(err)
			}
			reentryWithin(t, "the delivery", func() {
				for !fired.Load() {
					runtime.Gosched()
				}
				if err := s.Sync(context.Background()); err != nil {
					t.Errorf("Sync: %v", err)
				}
			})
			if !errors.Is(syncErr, ErrReentrant) {
				t.Fatalf("Sync returned %v, want an error that wraps ErrReentrant", syncErr)
			}
			wantError(t, syncErr, "midflight: Sync called by an observer or other code that delivers the updates: it would wait for itself")
			wantError(t, loadErr, "midflight: Init called twice")
			// Later updates are still delivered.
			var got []int
			a.Observe(ctx, func(c Change[int]) { got = append(got, c.Value) })
			if err := a.Override(t.Context(), 2, "admin"); err != nil {
				t.Fatal(err)
			}
			syncSet(t, s)
			if len(got) != 2 || got[1] != 2 {
				t.Errorf("observer added after got %v, want [1 2]", got)
			}
		})
	}
	t.Run("during an update", func(t *testing.T) {
		t.Parallel()
		s := New(WithLogger(discard))
		a := s.Define("a", 0, "", Dynamic())
		entered, release := make(chan struct{}), make(chan struct{})
		a.Observe(context.Background(), func(c Change[int]) {
			if c.Value == 1 {
				close(entered)
				<-release
			}
		})
		var armed atomic.Bool
		var got error
		s.Check(func(*Snapshot) error {
			if armed.Load() {
				got = s.Sync(context.Background())
			}
			return nil
		})
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := a.Override(t.Context(), 1, "admin"); err != nil {
			t.Fatal(err)
		}
		<-entered // the update waits to be delivered
		armed.Store(true)
		var err error
		reentryWithin(t, "Reload", func() { err = s.Reload(t.Context()) })
		close(release)
		if err != nil {
			t.Fatal(err)
		}
		if !errors.Is(got, ErrReentrant) {
			t.Fatalf("Sync in a check returned %v, want ErrReentrant", got)
		}
		wantError(t, got, "midflight: Sync called during an update, by a check or other code that the update runs: it could deadlock")
		syncSet(t, s)
	})
	t.Run("nothing to wait for", func(t *testing.T) {
		t.Parallel()
		s := New(WithLogger(discard))
		a := s.Define("a", 0, "", Dynamic())
		var got []error
		s.Check(func(*Snapshot) error {
			got = append(got, s.Sync(context.Background()))
			return nil
		})
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		syncSet(t, s)
		reentryWithin(t, "Override", func() {
			if err := a.Override(context.Background(), 1, "admin"); err != nil {
				t.Error(err)
			}
		})
		for _, err := range got {
			if err != nil {
				t.Errorf("Sync with nothing to deliver, in a check: %v", err)
			}
		}
	})
}

// TestReentrantRead checks the calls made by code that a reload runs while
// it reads the files, before it takes updateMu: an unmarshaler, a var
// check or a WithClone function of a value of the files. An override made
// there succeeds, as it does not wait for the reload, and the reload
// applies its files with it. Reload, Init and Sync called
// there return an error that wraps ErrReentrant, as they would wait for
// the lock of reads that the reload holds, and change nothing.
func TestReentrantRead(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"Override", "Reload", "Init", "Sync"} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			fsys := &lockedFS{files: fstest.MapFS{"c.yaml": {Data: []byte("checked: 1\n")}}}
			s := New(WithFS(fsys), WithFiles("c.yaml"), WithLogger(discard))
			other := s.Define("other", 0, "", Dynamic())
			var armed, fired atomic.Bool
			var got error
			s.Define("checked", 0, "", Dynamic(), Check(func(v int) error {
				if v != 2 || !armed.Load() || !fired.CompareAndSwap(false, true) {
					return nil
				}
				switch op {
				case "Override":
					got = other.Override(t.Context(), 7, "inner")
				case "Reload":
					got = s.Reload(t.Context())
				case "Init":
					got = s.Init(t.Context())
				case "Sync":
					// An override waits to be delivered, held by its observer.
					got = s.Sync(t.Context())
				}
				return nil
			}))
			release := make(chan struct{})
			var once sync.Once
			other.Observe(t.Context(), func(c Change[int]) {
				if c.Value == 3 {
					<-release
				}
			})
			defer once.Do(func() { close(release) })
			if err := s.Init(t.Context()); err != nil {
				t.Fatal(err)
			}
			if op == "Sync" {
				if err := other.Override(t.Context(), 3, "admin"); err != nil {
					t.Fatal(err)
				}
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
			once.Do(func() { close(release) })
			wantValue(t, s.keys["checked"].(*Var[int]), 2, SourceFile)
			if op == "Override" {
				if got != nil {
					t.Fatalf("Override during the read: %v", got)
				}
				wantValue(t, other, 7, SourceOverride)
				return
			}
			if !errors.Is(got, ErrReentrant) {
				t.Fatalf("%s during the read returned %v, want an error that wraps ErrReentrant", op, got)
			}
			if op == "Sync" {
				wantError(t, got, "midflight: Sync called during an update, by a check or other code that the update runs")
				return
			}
			wantError(t, got, "midflight: "+op+" called during an update, by a check or other code that the update runs: it would deadlock")
		})
	}
}

// TestGuardNames checks that the functions that stackFrames and inCheck find
// by name have the names they look for. Renaming one would silently bring
// back the deadlocks that ErrReentrant replaces, or stop the detection of
// Set checks that call Load.
func TestGuardNames(t *testing.T) {
	t.Parallel()
	for _, fn := range []struct {
		f    any
		want string
	}{{(*Set).updating, updatingName}, {(*Set).reading, readingName}, {(*Set).drain, drainName}, {(*Set).runChecks, runChecksName}} {
		if got := runtime.FuncForPC(reflect.ValueOf(fn.f).Pointer()).Name(); got != fn.want {
			t.Errorf("function named %q, want %q", got, fn.want)
		}
	}
	if !strings.HasPrefix(updatingName, "github.com/novabyte/midflight.") {
		t.Errorf("updatingName = %q", updatingName)
	}
}

// deepFrames is the stack depth at which the deep-stack tests make their
// calls. It exceeds the first buffer of onStack and the 128 frames that
// inCheck used to look at.
const deepFrames = 300

// deep calls fn from n frames deeper in the stack of the calling goroutine.
// It is recursive, so the compiler does not inline it.
func deep(n int, fn func()) {
	if n == 0 {
		fn()
		return
	}
	deep(n-1, fn)
}

// TestDeepStack checks that onStack walks every frame of the stack, also
// past its first buffer: from the caller of onStack to the function that
// started the test goroutine.
func TestDeepStack(t *testing.T) {
	t.Parallel()
	for _, depth := range []int{0, stackBuffer - 4, stackBuffer, deepFrames} {
		var frames, deeps int
		var first, last string
		deep(depth, func() {
			onStack(func(f runtime.Frame) bool {
				if frames == 0 {
					first = f.Function
				}
				frames++
				if f.Function == "github.com/novabyte/midflight.deep" {
					deeps++
				}
				last = f.Function
				return true
			})
		})
		if deeps != depth+1 || first != "github.com/novabyte/midflight.TestDeepStack.func1" || last != "runtime.goexit" {
			t.Errorf("depth %d: %d frames, %d of deep, from %s to %s", depth, frames, deeps, first, last)
		}
	}
}

// TestReentrantDeep checks that an update made deep in a Set check, and
// Sync called deep in an observer, return an error that wraps ErrReentrant
// instead of deadlocking, however deep the call.
func TestReentrantDeep(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	b := s.Define("b", 0, "", Dynamic())
	var checkErr, syncErr error
	s.Check(func(snap *Snapshot) error {
		if a.In(snap) == 1 {
			deep(deepFrames, func() { checkErr = b.Override(context.Background(), 1, "inner") })
		}
		return nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	synced := false
	b.Observe(ctx, func(c Change[int]) {
		if c.Value >= 2 && !synced {
			synced = true
			deep(deepFrames, func() { syncErr = s.Sync(context.Background()) })
		}
	})
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	reentryWithin(t, "Override", func() {
		if err := a.Override(context.Background(), 1, "admin"); err != nil {
			t.Error(err)
		}
	})
	if !errors.Is(checkErr, ErrReentrant) {
		t.Errorf("Override deep in a check: %v, want an error that wraps ErrReentrant", checkErr)
	}
	reentryWithin(t, "the delivery", func() {
		if err := b.Override(context.Background(), 2, "admin"); err != nil {
			t.Error(err)
		}
		wait, cancel := context.WithTimeout(context.Background(), reentryTimeout)
		defer cancel()
		if err := s.Sync(wait); err != nil {
			t.Error(err)
		}
	})
	if !errors.Is(syncErr, ErrReentrant) {
		t.Errorf("Sync deep in an observer: %v, want an error that wraps ErrReentrant", syncErr)
	}
}

// TestSetCheckLoadDeep checks that a Set check that calls Load deep in its
// stack fails Init, like a direct call does (see TestSetCheckLoad). Before,
// inCheck looked at only 128 frames, so such a call went unnoticed.
func TestSetCheckLoadDeep(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	a := s.Define("a", 1, "", Dynamic())
	s.Check(func(*Snapshot) error {
		var v int
		deep(deepFrames, func() { v = a.Load() })
		_ = v
		return nil
	})
	wantError(t, s.Init(t.Context()), "midflight: check read a with Load")
}
