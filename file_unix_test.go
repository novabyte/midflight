// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package midflight

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestNamedPipe checks that a named pipe or a device given as a config file
// is rejected without blocking. Before, a named pipe blocked Init, Reload
// and the shutdown of Run, because reading it waits for a writer.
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
	within := func(what string, fn func() error) error {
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
	wantError(t, within("Reload", func() error { return s.Reload(t.Context()) }), "midflight: "+path+": not a regular file")
	ctx, cancel := context.WithCancel(context.Background())
	run := make(chan error, 1)
	go func() { run <- s.Run(ctx, Watch(10*time.Millisecond)) }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	if err := within("Run", func() error { return <-run }); err != nil {
		t.Errorf("Run: %v", err)
	}
	if st := s.Status(); st.OK() {
		t.Errorf("status %+v", st)
	}
	wantError(t, New(WithFiles("/dev/null")).Init(t.Context()), "midflight: /dev/null: not a regular file")
}
