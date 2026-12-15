// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package midflight

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestNamedPipe checks that a named pipe that replaces a config file after
// Init is rejected without blocking, as only the first read reads pipes.
// Before, a named pipe blocked Init, Reload and the shutdown of Run,
// because reading it waits for a writer.
func TestNamedPipe(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("n: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := New(WithFiles(path), WithLogger(discard))
	s.Define("n", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip(err)
	}
	if err := os.Rename(fifo, path); err != nil {
		t.Fatal(err)
	}
	wantError(t, within(t, "Reload", func() error { return s.Reload(t.Context()) }), "midflight: "+path+": not a regular file")
	ctx, cancel := context.WithCancel(context.Background())
	run := make(chan error, 1)
	go func() { run <- s.Run(ctx, Watch(10*time.Millisecond)) }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	if err := within(t, "Run", func() error { return <-run }); err != nil {
		t.Errorf("Run: %v", err)
	}
	if st := s.Status(); st.OK() {
		t.Errorf("status %+v", st)
	}
}

// within returns the result of fn, and fails the test if fn takes more
// than 10s, as when it blocks.
func within(t *testing.T, what string, fn func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatalf("%s blocked", what)
		return nil
	}
}

// pipePath returns the path of the read end of a new pipe, as the shell
// gives for <(...), and both ends, which are closed when the test ends.
func pipePath(t *testing.T) (path string, r, w *os.File) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close(); w.Close() })
	path = fmt.Sprintf("/dev/fd/%d", r.Fd())
	if _, err := os.Stat(path); err != nil {
		t.Skip(err)
	}
	return path, r, w
}

// TestPipeReadOnce checks that Init reads a config file that is a pipe,
// as -config <(...) gives, once: a reload keeps its content without
// reading it again, also once the pipe is gone, and Watch does not poll
// it. A character device such as /dev/null is read once too. Before, Init
// failed with "not a regular file".
func TestPipeReadOnce(t *testing.T) {
	t.Parallel()
	path, r, w := pipePath(t)
	if _, err := w.WriteString("n: 1\nm: {a: 1}\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	var rec recorder
	other := writeFile(t, "n: 0\nm: {b: 2}\n")
	s := New(WithFiles(other, path), WithLogger(discard), WithMetricsHooks(rec.metrics()))
	n := s.Define("n", 0, "", Dynamic())
	m := s.Define("m", map[string]int(nil), "", Dynamic())
	if err := within(t, "Init", func() error { return s.Init(t.Context()) }); err != nil {
		t.Fatal(err)
	}
	wantM := map[string]int{"a": 1, "b": 2}
	if n.Load() != 1 || !reflect.DeepEqual(m.Load(), wantM) {
		t.Fatalf("n = %d, m = %v", n.Load(), m.Load())
	}
	if origin := n.Info().Origin; origin != path+":1:4" {
		t.Errorf("origin %q", origin)
	}
	r.Close() // gone, or another file once its descriptor is reused
	for i := range 2 {
		if err := within(t, "Reload", func() error { return s.Reload(t.Context()) }); err != nil {
			t.Fatalf("Reload %d: %v", i, err)
		}
		if n.Load() != 1 || !reflect.DeepEqual(m.Load(), wantM) {
			t.Errorf("after Reload %d: n = %d, m = %v", i, n.Load(), m.Load())
		}
	}
	// The other file still changes the values; the pipe keeps its own.
	replaceFile(t, other, "n: 0\nm: {b: 3}\n")
	runSet(t, s, Watch(10*time.Millisecond))
	deadline := time.Now().Add(10 * time.Second)
	for m.Load()["b"] != 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n.Load() != 1 || !reflect.DeepEqual(m.Load(), map[string]int{"a": 1, "b": 3}) {
		t.Errorf("after the other file changed: n = %d, m = %v", n.Load(), m.Load())
	}
	time.Sleep(50 * time.Millisecond) // a few more polls
	if st := s.Status(); !st.OK() {
		t.Errorf("status %+v", st)
	}
	if got := rec.triggers(); !slices.Equal(got, []string{"init", "reload", "reload", "watch"}) {
		t.Errorf("reads %q", got)
	}
	rec.mu.Lock()
	if len(rec.failed) != 0 {
		t.Errorf("watch failed for %q", rec.failed)
	}
	rec.mu.Unlock()

	s = New(WithFiles("/dev/null"), WithLogger(discard))
	n = s.Define("n", 7, "")
	if err := within(t, "Init", func() error { return s.Init(t.Context()) }); err != nil {
		t.Fatal(err)
	}
	if err := s.Reload(t.Context()); err != nil || n.Load() != 7 {
		t.Errorf("Reload of /dev/null: %v, n = %d", err, n.Load())
	}
}

// TestPipeLimits checks the reads of a pipe that do not succeed: a pipe
// whose writer never writes stops Init at its context, a pipe over the
// size limit is an error, and an anonymous pipe whose writer closed it
// with no data is empty, at once (a named pipe waits for a writer: see
// TestNamedPipeWriter).
func TestPipeLimits(t *testing.T) {
	t.Parallel()
	path, _, w := pipePath(t)
	s := New(WithFiles(path), WithLogger(discard))
	s.Define("n", 0, "")
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	err := within(t, "Init", func() error { return s.Init(ctx) })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Init: %v, want the error of its context", err)
	}
	w.Close() // ends the abandoned read

	path, _, w = pipePath(t)
	if _, err := w.WriteString("n: 1\n# " + strings.Repeat("x", 100) + "\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	s = New(WithFiles(path), WithMaxFileSize(64), WithLogger(discard))
	s.Define("n", 0, "")
	wantError(t, within(t, "Init", func() error { return s.Init(t.Context()) }), "midflight: "+path+": file larger than 64 bytes")

	path, _, w = pipePath(t)
	w.Close()
	s = New(WithFiles(path), WithLogger(discard))
	n := s.Define("n", 7, "")
	if err := within(t, "Init", func() error { return s.Init(t.Context()) }); err != nil || n.Load() != 7 {
		t.Errorf("Init with an empty pipe and no writer: %v, n = %d", err, n.Load())
	}
}

// mkfifo returns the path of a new named pipe.
func mkfifo(t *testing.T) string {
	t.Helper()
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip(err)
	}
	return fifo
}

// writeFIFO opens the named pipe fifo for writing after delay, as a
// writer that starts after the program does, writes content and closes
// it. It returns the error of the writer, which the test must receive.
// A writer still waiting for a reader when the test ends is released.
func writeFIFO(t *testing.T, fifo, content string, delay time.Duration) <-chan error {
	t.Helper()
	done, finished := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(finished)
		time.Sleep(delay)
		w, err := os.OpenFile(fifo, os.O_WRONLY, 0) // waits for a reader
		if err != nil {
			done <- err
			return
		}
		_, err = w.WriteString(content)
		done <- errors.Join(err, w.Close())
	}()
	t.Cleanup(func() {
		if r, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil {
			defer r.Close()
			select {
			case <-finished:
			case <-time.After(10 * time.Second):
			}
		}
	})
	return done
}

// wantWritten waits for the writer of writeFIFO, and fails the test if it
// fails or does not find a reader within 10s.
func wantWritten(t *testing.T, wrote <-chan error) {
	t.Helper()
	select {
	case err := <-wrote:
		if err != nil {
			t.Fatalf("writer: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the writer found no reader")
	}
}

// TestNamedPipeWriter checks that Init waits for the writer of a named
// pipe: one that opens it after a delay, as in mkfifo f; (sleep 1; echo
// 'n: 1' > f) & app -config f, with or without a size limit and whether
// the context of Init can be done or not; one that waited for a reader
// before Init; and one that writes nothing, which gives an empty file. A
// reload keeps the content without waiting for another writer. Before, a
// named pipe with no writer read as empty at once, and Init started on the
// defaults with no warning.
func TestNamedPipeWriter(t *testing.T) {
	t.Parallel()
	content := "n: 1\n# " + strings.Repeat("x", 2048) + "\nm: 2\n" // more than one read
	for _, tt := range []struct {
		name    string
		delay   time.Duration
		limit   int64
		ctx     func(t *testing.T) context.Context
		content string
	}{
		{"late writer", 200 * time.Millisecond, 0, (*testing.T).Context, content},
		{"late writer, no limit", 200 * time.Millisecond, -1, (*testing.T).Context, content},
		{"late writer, context never done", 200 * time.Millisecond, 0, func(*testing.T) context.Context { return context.Background() }, content},
		{"writer first", 0, 0, (*testing.T).Context, content},
		{"writer first, no limit", 0, -1, (*testing.T).Context, content},
		{"empty writer", 100 * time.Millisecond, 0, (*testing.T).Context, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fifo := mkfifo(t)
			s := New(WithFiles(fifo), WithMaxFileSize(tt.limit), WithLogger(discard))
			n, m := s.Define("n", 7, ""), s.Define("m", 8, "")
			start := time.Now() // before the writer starts its delay
			wrote := writeFIFO(t, fifo, tt.content, tt.delay)
			if tt.delay == 0 {
				time.Sleep(20 * time.Millisecond) // most likely in its open, waiting for a reader
			}
			if err := within(t, "Init", func() error { return s.Init(tt.ctx(t)) }); err != nil {
				t.Fatal(err)
			}
			if took := time.Since(start); took < tt.delay {
				t.Errorf("Init took %v, before the writer opened the pipe", took)
			}
			wantWritten(t, wrote)
			if tt.content == "" {
				wantValue(t, n, 7, SourceDefault)
				return
			}
			wantValue(t, n, 1, SourceFile)
			wantValue(t, m, 2, SourceFile)
			if err := within(t, "Reload", func() error { return s.Reload(t.Context()) }); err != nil {
				t.Fatal(err)
			}
			wantValue(t, m, 2, SourceFile) // read once
		})
	}
}

// TestNamedPipeNoWriter checks that Init stops at its context while it
// waits for the writer of a named pipe that none opens, and that the next
// read opens the pipe again and gets what a writer then writes. The open
// that Init abandoned stays until a writer opens the pipe, then closes it
// without reading.
func TestNamedPipeNoWriter(t *testing.T) {
	t.Parallel()
	fifo := mkfifo(t)
	s := New(WithFiles(fifo), WithLogger(discard))
	n := s.Define("n", 7, "")
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := within(t, "Init", func() error { return s.Init(ctx) }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Init: %v, want the error of its context", err)
	}
	wantValue(t, n, 7, SourceDefault)
	wakeReaders(t, fifo)
	wrote := writeFIFO(t, fifo, "n: 1\n", 0) // waits for the reader of Reload
	if err := within(t, "Reload", func() error { return s.Reload(t.Context()) }); err != nil {
		t.Fatal(err)
	}
	wantWritten(t, wrote)
	wantValue(t, n, 1, SourceFile)
}

// wakeReaders opens the named pipe fifo for writing without waiting, and
// closes it at once, until no reader has it open. Like a writer that
// writes nothing, it wakes the opens that wait for a writer; the test
// expects their reads to close the pipe then, as their context is done.
func wakeReaders(t *testing.T, fifo string) {
	t.Helper()
	woke := false
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		fd, err := syscall.Open(fifo, syscall.O_WRONLY|syscall.O_NONBLOCK, 0)
		switch {
		case err == nil:
			syscall.Close(fd)
			woke = true
		case !errors.Is(err, syscall.ENXIO): // ENXIO: no reader
			t.Fatalf("open for writing: %v", err)
		case woke:
			return
		}
	}
	t.Fatalf("the pipe has no reader to wake, or keeps one (woke %v)", woke)
}

// TestNamedPipeAbandonedOpen checks that a read whose context is done
// once its open of a named pipe returns closes the pipe unread. So the
// open of a pipe that a cancelled Init abandoned, and that a writer wakes
// while the next read waits too, leaves the writer's content whole to
// that read.
func TestNamedPipeAbandonedOpen(t *testing.T) {
	t.Parallel()
	fifo := mkfifo(t)
	keep, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0) // the next read
	if err != nil {
		t.Fatal(err)
	}
	defer keep.Close()
	w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.WriteString("n: 1\n"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if r := readPath(ctx, nil, fifo, 0, true); !errors.Is(r.err, context.Canceled) || r.once || r.data != nil {
		t.Errorf("read with its context done: %+v", r)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if data, err := io.ReadAll(keep); err != nil || string(data) != "n: 1\n" {
		t.Errorf("the next read got %q, %v", data, err)
	}
}

// TestPipeFSAndEnvFile checks that the files of WithFS and of EnvFile may
// be pipes too: a named pipe in os.DirFS is read once, by Init, whose
// content a reload keeps without waiting for another writer, and NAME_FILE
// may name a pipe, as in NAME_FILE=<(...). Before, both were errors ("not
// a regular file").
func TestPipeFSAndEnvFile(t *testing.T) {
	t.Parallel()
	fifo := mkfifo(t)
	wrote := writeFIFO(t, fifo, "n: 1\n", 0)
	s := New(WithFS(os.DirFS(filepath.Dir(fifo))), WithFiles(filepath.Base(fifo)), WithLogger(discard))
	n := s.Define("n", 7, "", Dynamic())
	if err := within(t, "Init", func() error { return s.Init(t.Context()) }); err != nil {
		t.Fatal(err)
	}
	wantWritten(t, wrote)
	wantValue(t, n, 1, SourceFile)
	if err := within(t, "Reload", func() error { return s.Reload(t.Context()) }); err != nil {
		t.Fatal(err)
	}
	wantValue(t, n, 1, SourceFile)

	fifo = mkfifo(t)
	wrote = writeFIFO(t, fifo, "t0ken\n", 0)
	s = New(WithEnvPrefix("APP"), WithLookupEnv(mapEnv(map[string]string{"APP_TOKEN_FILE": fifo})), WithLogger(discard))
	token := s.Define("token", "", "", Secret(), EnvFile())
	if err := within(t, "Init", func() error { return s.Init(t.Context()) }); err != nil {
		t.Fatal(err)
	}
	wantWritten(t, wrote)
	wantValue(t, token, "t0ken", SourceEnv)
}
