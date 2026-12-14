// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package midflight

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestSignal checks that a Signal updater reloads the files on SIGHUP and
// reports the read with the signal trigger.
func TestSignal(t *testing.T) {
	// Not parallel: SIGHUP goes to the whole process.
	// Catch SIGHUP before the updater does, so that a signal sent before
	// the updater is ready does not end the test process.
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGHUP)
	defer signal.Stop(c)

	path := writeFile(t, "a: 1\n")
	var r recorder
	s := New(WithFiles(path), WithLogger(discard), WithMetricsHooks(r.metrics()))
	a := s.Define("a", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	changed := make(chan int, 10)
	a.Observe(context.Background(), func(c Change[int]) { changed <- c.Value })
	<-changed
	runSet(t, s, Signal(syscall.SIGHUP))
	replaceFile(t, path, "a: 2\n")
	deadline := time.After(10 * time.Second)
	for {
		if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		select {
		case v := <-changed:
			if v != 2 {
				t.Errorf("value %d, want 2", v)
			}
			// The observer may run before the reload reports its read.
			for got := r.triggers(); len(got) < 2 || got[len(got)-1] != "signal"; got = r.triggers() {
				select {
				case <-deadline:
					t.Fatalf("reads %q, want the last one from the signal", got)
				case <-time.After(time.Millisecond):
				}
			}
			return
		case <-time.After(10 * time.Millisecond):
		case <-deadline:
			t.Fatal("no reload")
		}
	}
}

// TestSignalCaughtAfterStop checks that the signals of a Signal updater stay
// caught once it stops, so a SIGHUP sent during shutdown cannot end the
// program. They are not ignored either: another signal.Notify still
// receives them, and a process started afterwards gets their default
// action. It also checks that each reload is logged at Info.
func TestSignalCaughtAfterStop(t *testing.T) {
	// Not parallel: SIGHUP goes to the whole process.
	defer signal.Reset(syscall.SIGHUP)
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGHUP) // in case it arrives before the updater is ready
	defer signal.Stop(c)

	var logs syncBuffer
	var r recorder
	s := New(WithLogger(textLogger(&logs, false)), WithMetricsHooks(r.metrics()))
	s.Define("a", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, Signal(syscall.SIGHUP, syscall.SIGTERM)) }()
	deadline := time.After(10 * time.Second)
	for !slices.Contains(r.triggers(), "signal") {
		if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		select {
		case <-time.After(10 * time.Millisecond):
		case <-deadline:
			t.Fatal("no reload")
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if signal.Ignored(syscall.SIGHUP) || signal.Ignored(syscall.SIGTERM) {
		t.Fatal("signals ignored after the updater stopped")
	}
	for len(c) > 0 { // the signals sent before the reload
		<-c
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c:
	case <-time.After(10 * time.Second):
		t.Fatal("another signal.Notify no longer receives SIGHUP")
	}
	signal.Stop(c)
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil { // would end the process
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)

	// A shell that sends itself SIGHUP ends, unless it inherited SIGHUP as
	// ignored, which a shell cannot undo.
	err := exec.Command("/bin/sh", "-c", "kill -HUP $$; exit 0").Run()
	if ee, ok := errors.AsType[*exec.ExitError](err); !ok || ee.Sys().(syscall.WaitStatus).Signal() != syscall.SIGHUP {
		t.Errorf("a child process sending itself SIGHUP: %v, want it ended by the signal", err)
	}
	if want := `level=INFO msg="midflight: reloaded" updater=signal signal=hangup changes=0`; !strings.Contains(logs.String(), want) {
		t.Errorf("no record %s in:\n%s", want, logs.String())
	}
}

// TestSignalTermAfterStop checks that SIGTERM, given to a Signal updater,
// gets its default action back once the updater stops.
//
// The test re-executes its binary with MIDFLIGHT_SIGNAL_CHILD=1, so that no
// other test runs in the process that gets the signal. The child stops a
// Signal updater and sends itself SIGTERM; the parent expects the child to
// end by SIGTERM.
func TestSignalTermAfterStop(t *testing.T) {
	t.Parallel()
	if os.Getenv("MIDFLIGHT_SIGNAL_CHILD") == "1" {
		s := New()
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := s.Run(ctx, Signal(syscall.SIGHUP, syscall.SIGTERM)); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Second)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestSignalTermAfterStop$", "-test.count=1")
	cmd.Env = append(os.Environ(), "MIDFLIGHT_SIGNAL_CHILD=1")
	out, err := cmd.CombinedOutput()
	if ee, ok := errors.AsType[*exec.ExitError](err); !ok || ee.Sys().(syscall.WaitStatus).Signal() != syscall.SIGTERM {
		t.Errorf("child: %v, want it ended by SIGTERM; output:\n%s", err, out)
	}
}
