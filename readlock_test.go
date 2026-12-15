// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

// promptly is how long an update may take while a reload hangs in a file
// read. It is far below the timeouts of the contexts the tests give, so an
// update that waited for the read until its context was done fails.
const promptly = 2 * time.Second

// hangFS is a mutex-guarded file system, which Watch may poll while a test
// changes it, whose reads hang between hang and release, as on a stalled
// network file system. It counts the files closed.
type hangFS struct {
	mu      sync.Mutex
	files   fstest.MapFS
	gate    chan struct{} // closed by release; nil while reads do not hang
	entered chan struct{} // receives once per read that hangs
	closed  int
}

// set replaces the file name with one that holds data, modified now.
func (h *hangFS) set(name, data string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.files[name] = &fstest.MapFile{Data: []byte(data), ModTime: time.Now()}
}

// hang makes the reads that follow hang until release, and returns the
// channel that receives once per read that hangs.
func (h *hangFS) hang() <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.gate, h.entered = make(chan struct{}), make(chan struct{}, 16)
	return h.entered
}

// release ends the hanging reads and lets the next ones read at once.
func (h *hangFS) release() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.gate != nil {
		close(h.gate)
		h.gate = nil
	}
}

// closedFiles returns the number of files closed.
func (h *hangFS) closedFiles() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closed
}

func (h *hangFS) Stat(name string) (fs.FileInfo, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.files.Stat(name)
}

func (h *hangFS) Open(name string) (fs.File, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f, err := h.files.Open(name)
	if err != nil {
		return nil, err
	}
	return &hangFile{File: f, fsys: h, gate: h.gate, entered: h.entered}, nil
}

// A hangFile is a file of a hangFS. If gate is not nil, its reads hang
// until gate is closed.
type hangFile struct {
	fs.File
	fsys    *hangFS
	gate    chan struct{}
	entered chan struct{}
}

func (f *hangFile) Read(p []byte) (int, error) {
	if f.gate != nil {
		select {
		case f.entered <- struct{}{}:
		default:
		}
		<-f.gate
	}
	return f.File.Read(p)
}

func (f *hangFile) Close() error {
	f.fsys.mu.Lock()
	f.fsys.closed++
	f.fsys.mu.Unlock()
	return f.File.Close()
}

// waitFor fails t unless ch receives within hangTimeout.
func waitFor(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(hangTimeout):
		t.Fatalf("%s did not happen", what)
	}
}

// TestHungReadOverride checks that a reload of Watch that hangs in a file
// read, as on a stalled NFS mount, delays no override: Override,
// ClearOverride and Update succeed promptly while the read hangs, as the
// files are read before updateMu is taken. A Reload made meanwhile waits
// for the hung one and returns the error of its context once it is done,
// without reading or reporting anything. Once the read ends, the reload
// applies the new file with the overrides made meanwhile. Before, every
// override waited for the read, so the admin endpoints of a program hung
// until Run was cancelled.
func TestHungReadOverride(t *testing.T) {
	t.Parallel()
	h := &hangFS{files: fstest.MapFS{}}
	h.set("c.yaml", "a: 1\n")
	var rec recorder
	s := New(WithFS(h), WithFiles("c.yaml"), WithLogger(discard), WithMetricsHooks(rec.metrics()))
	a := s.Define("a", 0, "", Dynamic())
	b := s.Define("b", 0, "", Dynamic())
	c := s.Define("c", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := c.Override(t.Context(), 3, "admin"); err != nil {
		t.Fatal(err)
	}
	entered := h.hang()
	defer h.release()
	h.set("c.yaml", "a: 2\nb: 20\n")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ran := make(chan error, 1)
	go func() { ran <- s.Run(ctx, Watch(5*time.Millisecond)) }()
	waitFor(t, "the reload of Watch", entered)

	// The overrides succeed while the read hangs, long before their
	// contexts are done.
	update := func(what string, fn func(ctx context.Context) error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		start := time.Now()
		if err := mustReturn(t, what, func() error { return fn(ctx) }); err != nil {
			t.Fatalf("%s while a reload hangs: %v", what, err)
		}
		if d := time.Since(start); d > promptly {
			t.Errorf("%s took %v while a reload hangs", what, d)
		}
	}
	update("Override", func(ctx context.Context) error { return b.Override(ctx, 5, "admin") })
	update("ClearOverride", func(ctx context.Context) error { return c.ClearOverride(ctx, "admin") })
	update("Update", func(ctx context.Context) error {
		return s.Update(ctx, "admin", func(tx *Tx) error { tx.Patch("c", "7"); return nil })
	})
	wantValue(t, b, 5, SourceOverride)
	wantValue(t, c, 7, SourceOverride)
	wantValue(t, a, 1, SourceFile)

	// A Reload waits for the hung one until its context is done.
	wait, cancelWait := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancelWait()
	start := time.Now()
	err := mustReturn(t, "Reload", func() error { return s.Reload(wait) })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Reload while another hangs: %v, want the error of its context", err)
	}
	wantError(t, err, "midflight: Reload stopped before reading the sources")
	if d := time.Since(start); d < 50*time.Millisecond {
		t.Errorf("Reload returned after %v, before its context was done", d)
	}
	if got := rec.triggers(); !slices.Equal(got, []string{"init"}) {
		t.Errorf("reads %q, want only Init's", got)
	}

	h.release()
	deadline := time.Now().Add(hangTimeout)
	for a.Load() != 2 {
		if time.Now().After(deadline) {
			t.Fatal("the hung reload did not apply the new file")
		}
		time.Sleep(time.Millisecond)
	}
	wantValue(t, a, 2, SourceFile)
	wantValue(t, b, 5, SourceOverride) // the override made during the read wins
	wantValue(t, c, 7, SourceOverride)
	if st := s.Status(); !st.OK() {
		t.Errorf("Status: %+v", st)
	}
	cancel()
	if err := <-ran; err != nil {
		t.Fatal(err)
	}
	if got := rec.triggers(); !slices.Equal(got, []string{"init", "watch"}) {
		t.Errorf("reads %q, want init and watch", got)
	}
}

// TestUpdateCanceled checks Override, ClearOverride and Update whose
// context is done while another update holds updateMu, already when they
// are called or while they wait. They return promptly an error that wraps
// the error of the context, apply nothing and report no rejected value.
// The update they waited for still applies. They panic for a nil context.
func TestUpdateCanceled(t *testing.T) {
	t.Parallel()
	for _, done := range []string{"canceled", "deadline"} {
		t.Run(done, func(t *testing.T) {
			t.Parallel()
			var rec recorder
			s := New(WithLogger(discard), WithMetricsHooks(rec.metrics()))
			held := s.Define("held", 0, "", Dynamic())
			a := s.Define("a", 0, "", Dynamic())
			b := s.Define("b", 0, "", Dynamic())
			entered, release := make(chan struct{}), make(chan struct{})
			var blocked atomic.Bool
			s.Check(func(snap *Snapshot) error {
				if held.In(snap) == 1 && blocked.CompareAndSwap(false, true) {
					close(entered)
					<-release
				}
				return nil
			})
			if err := s.Init(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := b.Override(t.Context(), 2, "admin"); err != nil {
				t.Fatal(err)
			}
			holding := make(chan error, 1)
			go func() { holding <- held.Override(context.Background(), 1, "holder") }()
			waitFor(t, "the check", entered)

			ctx := func() (context.Context, context.CancelFunc) {
				if done == "canceled" {
					ctx, cancel := context.WithCancel(t.Context())
					cancel()
					return ctx, cancel
				}
				return context.WithTimeout(t.Context(), 20*time.Millisecond)
			}
			want := context.Canceled
			if done == "deadline" {
				want = context.DeadlineExceeded
			}
			for _, op := range []struct {
				name, msg string
				fn        func(ctx context.Context) error
			}{
				{"Override", "midflight: Override of a stopped while waiting for another update, nothing applied",
					func(ctx context.Context) error { return a.Override(ctx, 1, "admin") }},
				{"ClearOverride", "midflight: ClearOverride of b stopped while waiting for another update, nothing applied",
					func(ctx context.Context) error { return b.ClearOverride(ctx, "admin") }},
				{"Update", "midflight: Update stopped while waiting for another update, nothing applied",
					func(ctx context.Context) error {
						return s.Update(ctx, "admin", func(tx *Tx) error {
							tx.Override(a, 1)
							tx.ClearOverride("b")
							return nil
						})
					}},
			} {
				ctx, cancel := ctx()
				err := mustReturn(t, op.name, func() error { return op.fn(ctx) })
				cancel()
				if !errors.Is(err, want) {
					t.Fatalf("%s: %v, want an error that wraps %v", op.name, err, want)
				}
				wantError(t, err, op.msg)
				if op.name != "Update" {
					for e := range Errors(err) {
						if e.Source != SourceOverride || e.Origin != "admin" || e.Key == "" {
							t.Errorf("%s: %+v, want the key, SourceOverride and origin admin", op.name, e)
						}
					}
				}
			}
			wantValue(t, a, 0, SourceDefault)
			wantValue(t, b, 2, SourceOverride)
			close(release)
			if err := <-holding; err != nil {
				t.Fatal(err)
			}
			wantValue(t, held, 1, SourceOverride)
			rec.mu.Lock()
			if len(rec.rejected) > 0 {
				t.Errorf("rejected %v, want none", rec.rejected)
			}
			rec.mu.Unlock()
		})
	}
	t.Run("nil context", func(t *testing.T) {
		t.Parallel()
		s := New()
		a := s.Define("a", 0, "")
		var ctx context.Context
		wantPanicMsg(t, "midflight: Override called with a nil Context", func() { a.Override(ctx, 1, "") })
		wantPanicMsg(t, "midflight: ClearOverride called with a nil Context", func() { a.ClearOverride(ctx, "") })
		wantPanicMsg(t, "midflight: Set.Update called with a nil Context", func() {
			s.Update(ctx, "", func(*Tx) error { return nil })
		})
	})
}

// TestStaleRead checks that a reload that has read the files but not yet
// applied them cannot be overtaken by a newer reload: the newer one waits
// to read until the older one has applied its values, so the newest files
// win whatever the order in which the reloads take updateMu.
func TestStaleRead(t *testing.T) {
	t.Parallel()
	fsys := &lockedFS{files: fstest.MapFS{"c.yaml": {Data: []byte("a: 1\n")}}}
	entered, release := make(chan struct{}), make(chan struct{})
	var armed atomic.Bool
	s := New(WithFS(fsys), WithFiles("c.yaml"), WithLogger(discard), withAfterRead(func() {
		if armed.CompareAndSwap(true, false) {
			close(entered)
			<-release
		}
	}))
	a := s.Define("a", 0, "", Dynamic())
	var (
		mu   sync.Mutex
		seen []int
	)
	a.Observe(t.Context(), func(c Change[int]) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, c.Value)
	})
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	fsys.set("c.yaml", &fstest.MapFile{Data: []byte("a: 2\n")})
	armed.Store(true)
	older := make(chan error, 1)
	go func() { older <- s.Reload(t.Context()) }()
	waitFor(t, "the read of the older reload", entered) // read a: 2, not applied
	fsys.set("c.yaml", &fstest.MapFile{Data: []byte("a: 3\n")})
	newer := make(chan error, 1)
	go func() { newer <- s.Reload(t.Context()) }()
	select {
	case err := <-newer:
		t.Fatalf("the newer Reload returned %v before the older one applied its files", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	for _, ch := range []chan error{older, newer} {
		if err := mustReturn(t, "Reload", func() error { return <-ch }); err != nil {
			t.Fatal(err)
		}
	}
	wantValue(t, a, 3, SourceFile)
	syncSet(t, s)
	mu.Lock()
	defer mu.Unlock()
	if !slices.IsSorted(seen) || seen[len(seen)-1] != 3 {
		t.Errorf("the observer saw %v, want increasing values ending with 3", seen)
	}
}

// TestReloadFromCode checks the Reloads made by code that a Set runs: one
// made by a Set check waits for the reload that runs it until its context
// is done, then fails and changes nothing; one made by an observer, at Init
// or after, succeeds, as Init and Reload release their locks before they
// wait for the observers.
func TestReloadFromCode(t *testing.T) {
	t.Parallel()
	t.Run("check", func(t *testing.T) {
		t.Parallel()
		fsys := &lockedFS{files: fstest.MapFS{"c.yaml": {Data: []byte("a: 1\n")}}}
		s := New(WithFS(fsys), WithFiles("c.yaml"), WithLogger(discard))
		a := s.Define("a", 0, "", Dynamic())
		var armed atomic.Bool
		var got []error
		s.Check(func(snap *Snapshot) error {
			if armed.Load() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
				defer cancel()
				got = append(got, s.Reload(ctx))
			}
			return nil
		})
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		armed.Store(true)
		fsys.set("c.yaml", &fstest.MapFile{Data: []byte("a: 2\n")})
		mustReturn(t, "Reload", func() error {
			if err := s.Reload(t.Context()); err != nil {
				t.Error(err)
			}
			return nil
		})
		if len(got) != 1 {
			t.Fatalf("the check ran %d times, want 1", len(got))
		}
		for _, err := range got {
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Reload in a check: %v, want an error that wraps context.DeadlineExceeded", err)
			}
		}
		wantValue(t, a, 2, SourceFile)
	})
	t.Run("observer", func(t *testing.T) {
		t.Parallel()
		fsys := &lockedFS{files: fstest.MapFS{"c.yaml": {Data: []byte("a: 1\n")}}}
		s := New(WithFS(fsys), WithFiles("c.yaml"), WithLogger(discard))
		a := s.Define("a", 0, "", Dynamic())
		b := s.Define("b", 0, "", Dynamic())
		var (
			mu   sync.Mutex
			errs []error
		)
		a.Observe(t.Context(), func(c Change[int]) {
			if c.Initial {
				return
			}
			// An observer called by Init, then by the Override below.
			fsys.set("c.yaml", &fstest.MapFile{Data: []byte("a: 1\nb: " + strings.Repeat("1", c.Value) + "\n")})
			err := s.Reload(context.Background())
			mu.Lock()
			errs = append(errs, err)
			mu.Unlock()
		})
		if err := mustReturn(t, "Init", func() error { return s.Init(t.Context()) }); err != nil {
			t.Fatal(err)
		}
		wantValue(t, b, 1, SourceFile)
		mustReturn(t, "Override", func() error {
			if err := a.Override(t.Context(), 3, "admin"); err != nil {
				t.Error(err)
			}
			syncSet(t, s)
			return nil
		})
		wantValue(t, b, 111, SourceFile)
		mu.Lock()
		defer mu.Unlock()
		if len(errs) != 2 || errs[0] != nil || errs[1] != nil {
			t.Errorf("Reloads by the observer: %v, want two that succeed", errs)
		}
	})
}

// TestInitObserversCanceled checks that Init stops waiting for the
// observers of its values when its context is done: it returns promptly an
// error that wraps the error of the context and says that the config was
// applied. The values stay applied, Status reports them loaded, a second
// Init is an error, and the panic of the observer, once it returns, is
// logged rather than lost. Before, Init waited
// for its observers with no context, so a slow observer held it whatever
// its context.
func TestInitObserversCanceled(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	var rec recorder
	s := New(WithFS(fstest.MapFS{"c.yaml": {Data: []byte("a: 1\n")}}), WithFiles("c.yaml"),
		WithLogger(textLogger(&logs, false)), WithMetricsHooks(rec.metrics()))
	a := s.Define("a", 0, "")
	entered, release := make(chan struct{}), make(chan struct{})
	a.Observe(t.Context(), func(c Change[int]) {
		if c.Value == 1 {
			close(entered)
			<-release
			panic("slow and broken")
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := mustReturn(t, "Init", func() error { return s.Init(ctx) })
	if d := time.Since(start); d > promptly {
		t.Errorf("Init took %v with a context of 50ms", d)
	}
	waitFor(t, "the observer", entered)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Init: %v, want an error that wraps the error of its context", err)
	}
	wantError(t, err, "midflight: Init applied the config, but its observers had not finished: context deadline exceeded")
	wantValue(t, a, 1, SourceFile)
	if st := s.Status(); !st.OK() {
		t.Errorf("Status: %+v, want the sources loaded", st)
	}
	if got := rec.triggers(); !slices.Equal(got, []string{"init"}) {
		t.Errorf("reads %q, want a successful init", got)
	}
	wantError(t, s.Init(t.Context()), "midflight: Init called twice")
	close(release)
	syncSet(t, s)
	deadline := time.Now().Add(hangTimeout)
	for !strings.Contains(logs.String(), "slow and broken") {
		if time.Now().After(deadline) {
			t.Fatalf("the panic of the observer was not logged: %s", logs.String())
		}
		time.Sleep(time.Millisecond)
	}
	wantError(t, errors.New(logs.String()), "level=ERROR", "midflight: observer panicked, values applied")
}
