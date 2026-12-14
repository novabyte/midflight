// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

// cancelTimeout bounds how long a cancelled Init or Reload may take to
// return. It must return at once, not when the update or read it stopped
// waiting for ends.
const cancelTimeout = 10 * time.Second

// returnsPromptly calls fn on another goroutine and returns its error,
// failing t if fn has not returned within cancelTimeout.
func returnsPromptly(t *testing.T, what string, fn func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		return err
	case <-time.After(cancelTimeout):
		t.Fatalf("%s did not return once its context was cancelled", what)
		return nil
	}
}

// wantCanceled fails t unless err wraps context.Canceled and has msg, the
// message of an Init or Reload that stopped.
func wantCanceled(t *testing.T, err error, msg string) {
	t.Helper()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want an error that wraps context.Canceled", err)
	}
	wantError(t, err, msg, "context canceled")
}

// blockingFS is a file system whose reads hang between block and release,
// as on a stalled network file system. It counts the files closed.
type blockingFS struct {
	files fstest.MapFS

	mu      sync.Mutex
	blocked chan struct{} // closed by release; nil while reads do not block
	entered chan struct{} // receives once per read that blocks
	closed  int
}

// block makes the reads that follow hang until release.
func (b *blockingFS) block() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.blocked, b.entered = make(chan struct{}), make(chan struct{}, 16)
}

// release ends the hanging reads and lets the next ones read at once.
func (b *blockingFS) release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.blocked != nil {
		close(b.blocked)
		b.blocked = nil
	}
}

func (b *blockingFS) Stat(name string) (fs.FileInfo, error) { return b.files.Stat(name) }

func (b *blockingFS) Open(name string) (fs.File, error) {
	f, err := b.files.Open(name)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return &blockingFile{File: f, fsys: b, blocked: b.blocked, entered: b.entered}, nil
}

// closedFiles returns the number of files closed.
func (b *blockingFS) closedFiles() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

// A blockingFile is a file of a blockingFS. If blocked is not nil, its reads
// hang until blocked is closed.
type blockingFile struct {
	fs.File
	fsys    *blockingFS
	blocked chan struct{}
	entered chan struct{}
}

func (f *blockingFile) Read(p []byte) (int, error) {
	if f.blocked != nil {
		f.entered <- struct{}{}
		<-f.blocked
	}
	return f.File.Read(p)
}

func (f *blockingFile) Close() error {
	f.fsys.mu.Lock()
	f.fsys.closed++
	f.fsys.mu.Unlock()
	return f.File.Close()
}

// TestCancelWaitForLock checks that Init and Reload, which read the files
// before they take updateMu, stop waiting for another update in progress
// when their context is cancelled. They return at once an error that wraps
// context.Canceled, apply nothing and report the read as failed, while the
// update they waited for still applies. A cancelled Init counts as failed:
// it cannot be called again, and a Reload reads what it would have read.
func TestCancelWaitForLock(t *testing.T) {
	t.Parallel()
	// A hold makes the check of a var, once armed (see arm), block the next
	// update that checks a value of the var while it holds updateMu.
	// entered is closed when the check blocks, and it blocks until release
	// is closed.
	type hold struct {
		mu      sync.Mutex
		entered chan struct{}
		release chan struct{}
	}
	check := func(h *hold) VarOption {
		return Check(func(int) error {
			h.mu.Lock()
			entered, release := h.entered, h.release
			h.entered, h.release = nil, nil
			h.mu.Unlock()
			if entered != nil {
				close(entered)
				<-release
			}
			return nil
		})
	}
	arm := func(h *hold) (entered, release chan struct{}) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.entered, h.release = make(chan struct{}), make(chan struct{})
		return h.entered, h.release
	}
	cancelAfterRead := func(onRead *atomic.Pointer[context.CancelFunc]) Option {
		return withAfterRead(func() {
			if cancel := onRead.Load(); cancel != nil {
				(*cancel)()
			}
		})
	}

	t.Run("Init", func(t *testing.T) {
		t.Parallel()
		var h hold
		var r recorder
		var onRead atomic.Pointer[context.CancelFunc]
		s := New(WithFS(fstest.MapFS{"c.yaml": {Data: []byte("b: 2\n")}}), WithFiles("c.yaml"),
			WithLogger(discard), WithMetricsHooks(r.metrics()), cancelAfterRead(&onRead))
		a := s.Define("a", 0, "", check(&h))
		b := s.Define("b", 0, "")
		entered, release := arm(&h)
		updated := make(chan error, 1)
		go func() { // Update runs the checks of its values with the lock held
			updated <- s.Update(context.Background(), "admin", func(tx *Tx) error { tx.Override(a, 1); return nil })
		}()
		<-entered
		ctx, cancel := context.WithCancel(t.Context())
		onRead.Store(&cancel)
		err := returnsPromptly(t, "Init", func() error { return s.Init(ctx) })
		onRead.Store(nil)
		wantCanceled(t, err, "midflight: Init stopped before applying the sources")
		close(release)
		if err := <-updated; err != nil {
			t.Fatal(err)
		}
		wantValue(t, a, 0, SourceDefault)
		wantValue(t, b, 0, SourceDefault)
		if st := s.Status(); st.Loaded || !errors.Is(st.Err, context.Canceled) {
			t.Errorf("Status after a cancelled wait: %+v, want the cancelled read", st)
		}
		if got, want := r.triggers(), []string{"init failed"}; !slices.Equal(got, want) {
			t.Errorf("reads %q, want %q", got, want)
		}
		// As after a failed Init: a second call is an error, and Reload
		// reads everything that Init reads, including the staged override.
		wantError(t, s.Init(t.Context()), "midflight: Init called twice")
		if err := s.Reload(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantValue(t, a, 1, SourceOverride)
		wantValue(t, b, 2, SourceFile)
	})

	t.Run("Reload", func(t *testing.T) {
		t.Parallel()
		var h hold
		var r recorder
		var onRead atomic.Pointer[context.CancelFunc]
		fsys := &lockedFS{files: fstest.MapFS{"c.yaml": {Data: []byte("b: 2\n")}}}
		s := New(WithFS(fsys), WithFiles("c.yaml"), WithLogger(discard), WithMetricsHooks(r.metrics()),
			cancelAfterRead(&onRead))
		a := s.Define("a", 0, "", check(&h), Dynamic())
		b := s.Define("b", 0, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		fsys.set("c.yaml", &fstest.MapFile{Data: []byte("b: 3\n")})
		entered, release := arm(&h)
		updated := make(chan error, 1)
		go func() {
			updated <- s.Update(context.Background(), "admin", func(tx *Tx) error { tx.Override(a, 1); return nil })
		}()
		<-entered
		ctx, cancel := context.WithCancel(t.Context())
		onRead.Store(&cancel)
		err := returnsPromptly(t, "Reload", func() error { return s.Reload(ctx) })
		onRead.Store(nil)
		wantCanceled(t, err, "midflight: Reload stopped before applying the sources")
		close(release)
		if err := <-updated; err != nil {
			t.Fatal(err)
		}
		wantValue(t, a, 1, SourceOverride)
		wantValue(t, b, 2, SourceFile) // the new file is read, not applied
		if got, want := r.triggers(), []string{"init", "reload failed"}; !slices.Equal(got, want) {
			t.Errorf("reads %q, want %q", got, want)
		}
		if st := s.Status(); !errors.Is(st.Err, context.Canceled) {
			t.Errorf("Status after a cancelled wait: %+v, want the cancelled read", st)
		}
		// The versions read were not recorded, so the next reload applies
		// the new file.
		if err := s.Reload(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantValue(t, b, 3, SourceFile)
	})
}

// TestCancelHungRead checks that Init and Reload give up a file read that
// hangs, as on a stalled network file system, when their context is
// cancelled. They return at once an error that wraps context.Canceled,
// apply nothing, report the read as failed and release updateMu, so the
// next override succeeds. The abandoned read still closes its file once it
// returns.
func TestCancelHungRead(t *testing.T) {
	t.Parallel()
	for _, what := range []string{"Init", "Reload"} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			fsys := &blockingFS{files: fstest.MapFS{
				"a.yaml": {Data: []byte("a: 1\n")},
				"b.yaml": {Data: []byte("b: 2\n")},
			}}
			var r recorder
			s := New(WithFS(fsys), WithFiles("a.yaml", "b.yaml"), WithLogger(discard), WithMetricsHooks(r.metrics()))
			a := s.Define("a", 0, "", Dynamic())
			b := s.Define("b", 0, "", Dynamic())
			c := s.Define("c", 0, "", Dynamic())
			call := s.Init
			if what == "Reload" {
				if err := s.Init(t.Context()); err != nil {
					t.Fatal(err)
				}
				fsys.files["a.yaml"].Data = []byte("a: 10\n")
				call = s.Reload
			}
			fsys.block()
			entered := fsys.entered
			defer fsys.release()
			ctx, cancel := context.WithCancel(t.Context())
			go func() { <-entered; cancel() }()
			err := returnsPromptly(t, what, func() error { return call(ctx) })
			wantCanceled(t, err, "midflight: "+what+" stopped while reading the sources")
			if what == "Init" {
				wantValue(t, a, 0, SourceDefault)
				wantValue(t, b, 0, SourceDefault)
			} else { // the values of the last read
				wantValue(t, a, 1, SourceFile)
				wantValue(t, b, 2, SourceFile)
			}
			// updateMu is free.
			err = returnsPromptly(t, "Override", func() error { return c.Override(context.Background(), 3, "admin") })
			if err != nil {
				t.Fatal(err)
			}
			wantTrigger := "init failed"
			if what == "Reload" {
				wantTrigger = "reload failed"
				wantValue(t, c, 3, SourceOverride)
			}
			if got := r.triggers(); got[len(got)-1] != wantTrigger {
				t.Errorf("reads %q, want the last one %q", got, wantTrigger)
			}
			if st := s.Status(); !errors.Is(st.Err, context.Canceled) {
				t.Errorf("Status.Err = %v, want the cancelled read", st.Err)
			}
			closed := fsys.closedFiles()
			fsys.release()
			deadline := time.Now().Add(cancelTimeout)
			for fsys.closedFiles() == closed {
				if time.Now().After(deadline) {
					t.Fatal("the abandoned read did not close its file")
				}
				time.Sleep(time.Millisecond)
			}
			// The files are read again, as after any failed read.
			if err := s.Reload(t.Context()); err != nil {
				t.Fatal(err)
			}
			want := 1
			if what == "Reload" {
				want = 10
			}
			wantValue(t, a, want, SourceFile)
			wantValue(t, b, 2, SourceFile)
		})
	}
}

// TestCancelBefore checks that Init and Reload with a context that is
// already done return at once an error that wraps context.Canceled, read
// nothing and report no read. Init then counts as a failed Init.
func TestCancelBefore(t *testing.T) {
	t.Parallel()
	var r recorder
	s := New(WithFS(fstest.MapFS{"c.yaml": {Data: []byte("a: 1\n")}}), WithFiles("c.yaml"),
		WithLogger(discard), WithMetricsHooks(r.metrics()))
	a := s.Define("a", 0, "", Dynamic())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	wantCanceled(t, s.Init(ctx), "midflight: Init stopped before reading the sources")
	wantValue(t, a, 0, SourceDefault)
	wantError(t, s.Init(t.Context()), "midflight: Init called twice")
	wantCanceled(t, s.Reload(ctx), "midflight: Reload stopped before reading the sources")
	wantValue(t, a, 0, SourceDefault)
	if got := r.triggers(); len(got) > 0 {
		t.Errorf("reads %q, want none", got)
	}
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, a, 1, SourceFile)
	wantCanceled(t, s.Reload(ctx), "midflight: Reload stopped before reading the sources")
	if got, want := r.triggers(), []string{"reload"}; !slices.Equal(got, want) {
		t.Errorf("reads %q, want %q", got, want)
	}
}

// TestCancelBetweenFiles checks that a Reload whose context is cancelled
// between two files does not read the second one, and changes nothing.
func TestCancelBetweenFiles(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	opened := map[string]int{}
	var mu sync.Mutex
	fsys := openHookFS{MapFS: fstest.MapFS{"a.yaml": {Data: []byte("a: 1\n")}, "b.yaml": {Data: []byte("b: 2\n")}},
		open: func(name string) {
			mu.Lock()
			defer mu.Unlock()
			opened[name]++
			if name == "a.yaml" {
				cancel()
			}
		}}
	s := New(WithFS(fsys), WithFiles("a.yaml", "b.yaml"), WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	wantCanceled(t, s.Init(ctx), "midflight: Init stopped while reading the sources")
	wantValue(t, a, 0, SourceDefault)
	mu.Lock()
	defer mu.Unlock()
	if opened["b.yaml"] != 0 {
		t.Errorf("opened %v, want b.yaml not read", opened)
	}
}

// openHookFS is a fstest.MapFS that calls open before it opens a file.
type openHookFS struct {
	fstest.MapFS
	open func(name string)
}

func (o openHookFS) Open(name string) (fs.File, error) {
	o.open(name)
	return o.MapFS.Open(name)
}
