// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"time"
)

// An Updater changes the values of a Set at runtime in response to outside
// events, by calling [Set.Reload], [Var.Override], [Var.ClearOverride] or
// [Set.Update] (see "Updaters" in the package docs). [Set.Run] runs it.
//
// An updater runs until ctx is done, then returns nil. It returns an error
// only if it cannot go on. The errors of its changes, such as a failed
// Reload, are logged, reported to [MetricsHooks] or to the requester, and
// do not stop it. A panic of the program's code that its changes call,
// such as a check, reaches the updater and ends the program, as on any
// goroutine; [Watch] and [Signal] recover theirs (see "Errors and panics"
// in the package docs).
type Updater func(ctx context.Context, s *Set) error

// Run runs the updaters, each in its own goroutine, and returns once all
// have returned: when ctx is done, or when one fails, which cancels the
// context of the others. It returns the errors of the updaters that
// failed, joined, or nil. If Init has not been called, Run returns an
// error and runs no updater. It panics if an updater is nil.
func (s *Set) Run(ctx context.Context, updaters ...Updater) error {
	if slices.ContainsFunc(updaters, func(u Updater) bool { return u == nil }) {
		panic("midflight: Run called with a nil Updater")
	}
	s.mu.Lock()
	loaded := s.loaded
	s.mu.Unlock()
	if !loaded {
		return errors.New("midflight: Run called before Init")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.trace(ctx, "midflight: running updaters", "updaters", len(updaters))
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for _, u := range updaters {
		wg.Go(func() {
			if err := u(ctx, s); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
				cancel()
			}
		})
	}
	wg.Wait()
	err := errors.Join(errs...)
	s.trace(context.Background(), "midflight: updaters stopped", "err", err)
	return err
}

// Watch returns an Updater that polls the files of the Set (see
// [Set.Files]) every interval, 2s if interval is not positive, and reloads
// them with [Set.Reload] when one has changed (see "Updaters" in the
// package docs).
//
// A file has changed when its identity (inode), size or modification time
// differs from when it was last read:
//   - A replaced file, whose identity changed, cannot be half written. It
//     is read at the poll that sees it. This covers a file renamed over
//     the old one, the swap of a Kubernetes ConfigMap volume (symbolic
//     links are resolved on each poll), and a file that appears or
//     disappears, an optional one included.
//   - A file changed in place is read once it has stayed the same for one
//     interval, unless its writer pauses for longer. No file is read while
//     another is still changing in place.
//   - A file that changes while being read is read again.
//
// Replace files atomically (write another file, then rename it): a file
// removed, then written in several steps, may be read half written. A
// pipe or a device that Init read once (see "Files" in the package docs)
// is not polled: its values change only with a restart.
// Kubernetes never updates a ConfigMap mounted with subPath. With
// [WithFS], a file without an identity (see WithFS) has changed when its
// size, modification time or mode differs, and is read as a file changed
// in place, unless it appears or disappears.
//
// Each poll costs one stat per file and keeps no file open. A replaced
// file is read about half an interval after the change on average (at
// most one interval), and a file changed in place one interval later.
//
// If a file is missing or a reload fails, the vars keep their values and
// the problem is logged once until it changes: at Warn for a file that
// cannot be found or read, and at Error for a failed reload, one record
// per problem (see [Error]). [Set.Status] reports it until the file is
// back or a reload succeeds. The first reload that succeeds after a failed
// one is logged at Info. A failed reload is tried again:
//   - at each poll, if it could not read a file or panicked;
//   - when a file changes, if a file has an invalid value;
//   - when a file changes or an override is made or cleared, if a check of
//     the Set refused it.
//
// After a failed Init, the first reload that succeeds also applies the
// environment and the flags. With the default [RejectUnknownKeysOnReload],
// a reload fails on a new unknown key; with [WarnUnknownKeys], each
// unknown key is logged once while it stays in its file.
//
// Watch recovers the panics of the program's code that it calls, such as
// a check or an unmarshaler, and logs each at Error with its value and
// stack. A reload that panics fails and applies nothing; a panic once the
// values of a reload are applied, such as in [MetricsHooks].Read, leaves
// them applied. A panic in an observer is logged as for Reload (see
// "Errors and panics" in the package docs). Watch does not wait for the
// observers of a reload, so a slow observer does not delay its polls. A
// reload in progress stops when ctx is done. While it reads the files,
// even in a read that hangs, overrides do not wait for it (see "Updaters"
// in the package docs).
func Watch(interval time.Duration) Updater {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	return func(ctx context.Context, s *Set) error {
		w := watcher{seen: make(map[string]os.FileInfo), failed: make(map[string]string)}
		var lastErr string // of the last failed reload, logged once
		// poll reloads the files if they must be read again.
		poll := func() {
			if !w.changed(ctx, s) {
				return
			}
			s.trace(ctx, "midflight: reloading", "updater", "watch")
			n, err := s.reloadAs(ctx, TriggerWatch)
			switch {
			case err == nil:
				if lastErr != "" { // the failure was logged, so its end is too
					s.logger().Info("midflight: reloaded", "updater", "watch", "changes", n)
				}
				lastErr = ""
				s.trace(ctx, "midflight: reloaded", "updater", "watch", "changes", n)
			case err.Error() != lastErr:
				lastErr = err.Error()
				s.logReloadFailure("watch", err)
			}
		}
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-t.C:
			}
			if p := catch(panicUpdater, poll); p != nil {
				s.logUpdaterPanic("watch", p)
			}
		}
	}
}

// A watcher remembers the files seen by the previous poll of Watch.
type watcher struct {
	seen   map[string]os.FileInfo // at the previous poll
	failed map[string]string      // the last error logged for a path
}

// changed reports whether the files of s must be read again, while no file
// is being written in place, as a reload reads every file. They must be
// read if a file changed since it was last read and is ready, or if an
// override was made or cleared since the checks of the Set refused the
// last read. A file is ready once it has stayed the same for one poll, or
// at once if its identity changed since the previous poll (or since it was
// last read, for a file not seen then): a file replaced, a symbolic link
// to another file, a file that appears or disappears. A missing optional
// file is a version of its own (a nil FileInfo). A file read once, such as
// a pipe, is not polled (see readOnce). changed records the files it
// cannot stat in the status of s. s.mu must not be held.
func (w *watcher) changed(ctx context.Context, s *Set) bool {
	s.mu.Lock()
	files := slices.Clone(s.files)
	retry := s.checkRefused && s.overrides != s.refusedAt
	s.mu.Unlock()
	ready, moving := false, false
	var errs []error
	for _, f := range files {
		if f.once { // read once, by Init (see readOnce)
			continue
		}
		info, err := stat(s.fsys, f.Path)
		if err != nil && f.Optional && errors.Is(err, fs.ErrNotExist) {
			info, err = nil, nil
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("midflight: cannot watch file: %w", err))
			if msg := err.Error(); w.failed[f.Path] != msg {
				w.failed[f.Path] = msg
				s.logger().Warn("midflight: cannot watch file, values unchanged", "err", err)
				s.metricWatchFailed(f.Path, err)
			}
			delete(w.seen, f.Path)
			continue
		}
		delete(w.failed, f.Path)
		prev, seen := w.seen[f.Path]
		w.seen[f.Path] = info
		if !seen {
			prev = f.info
		}
		switch {
		case sameVersion(s.fsys, info, f.info, f.Optional):
		case !sameIdentity(s.fsys, info, prev):
			s.trace(ctx, "midflight: file replaced", "path", f.Path, "missing", info == nil)
			ready = true
		case seen && sameVersion(s.fsys, info, prev, f.Optional):
			s.trace(ctx, "midflight: file changed and settled", "path", f.Path)
			ready = true
		default:
			s.trace(ctx, "midflight: file changed in place, waiting for it to settle", "path", f.Path)
			moving = true
		}
	}
	if s.recordWatch(errors.Join(errs...)) {
		s.trace(ctx, "midflight: files watched again after a failure")
	}
	if retry && !ready && !moving {
		s.trace(ctx, "midflight: overrides changed since the checks of the set refused the files")
	}
	return (ready || retry) && !moving
}

// sameVersion reports whether a and b describe the same version of a file:
// the same file, unchanged, or both missing for an optional file. fsys is
// the file system of the file, nil for that of the operating system (see
// identity).
func sameVersion(fsys fs.FS, a, b os.FileInfo, optional bool) bool {
	return sameFile(fsys, a, b) || optional && a == nil && b == nil
}

// sameFile reports whether a and b describe the same version of a file:
// the same file (see identity), with the same size and modification time,
// and the same mode if its identity is unknown.
func sameFile(fsys fs.FS, a, b os.FileInfo) bool {
	if a == nil || b == nil || a.Size() != b.Size() || !a.ModTime().Equal(b.ModTime()) {
		return false
	}
	same, known := identity(fsys, a, b)
	return same || !known && a.Mode() == b.Mode()
}

// sameIdentity reports whether a and b describe the same file, changed or
// not, or are both nil (missing). A file whose identity is unknown (see
// identity) is the same file while it exists.
func sameIdentity(fsys fs.FS, a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	same, known := identity(fsys, a, b)
	return same || !known
}

// identity reports whether a and b, not nil, describe the same file, and
// whether that is known. The files of the operating system have an
// identity (the inode on Unix), which os.SameFile compares: those read
// without WithFS (fsys is nil), and those of a file system that returns
// the FileInfos of package os, as os.DirFS does. The files of other file
// systems, such as fstest.MapFS, have none. os.SameFile(a, a) tells the
// two apart, as it is true only for a FileInfo of package os. On Windows,
// os.SameFile may open the file by its path.
func identity(fsys fs.FS, a, b os.FileInfo) (same, known bool) {
	if os.SameFile(a, b) {
		return true, true
	}
	return false, fsys == nil || os.SameFile(a, a) || os.SameFile(b, b)
}

// Signal returns an Updater that reloads the Set when the process receives
// one of sigs, typically [syscall.SIGHUP], and logs each successful reload
// at Info with the number of changes, for the operator who sent the
// signal.
//
// The updater catches sigs with [signal.Notify]. When it stops, they stay
// caught and are dropped, so that a SIGHUP during a graceful shutdown,
// after the updaters stopped, does not end the program. They are not
// ignored (see [signal.Ignore]): the other signal.Notify channels of the
// program still get them, the processes it starts get the default action,
// and [signal.Reset] restores it. [os.Interrupt] and [syscall.SIGTERM],
// which ask the program to stop, get their default action back instead.
//
// Failures and panics are handled as for [Watch]. Signal does not wait for
// the observers of a reload, so its Info record may come before the
// records of the changes, which the delivery goroutine writes. A reload in
// progress stops when ctx is done.
//
// Signal panics if sigs is empty, as that would catch every signal.
func Signal(sigs ...os.Signal) Updater {
	if len(sigs) == 0 {
		panic("midflight: Signal called without signals")
	}
	return func(ctx context.Context, s *Set) error {
		c := make(chan os.Signal, 1)
		signal.Notify(c, sigs...)
		defer func() {
			// Caught by the sink before c stops, so that the default
			// action never applies in between.
			if kept := slices.DeleteFunc(slices.Clone(sigs), func(sig os.Signal) bool {
				return sig == os.Interrupt || sig == syscall.SIGTERM
			}); len(kept) > 0 {
				signal.Notify(signalSink, kept...)
			}
			signal.Stop(c)
		}()
		for {
			select {
			case <-ctx.Done():
				return nil
			case sig := <-c:
				if p := catch(panicUpdater, func() {
					s.trace(ctx, "midflight: reloading", "updater", "signal", "signal", sig.String())
					if n, err := s.reloadAs(ctx, TriggerSignal); err != nil {
						s.logReloadFailure("signal", err)
					} else {
						s.logger().Info("midflight: reloaded", "updater", "signal", "signal", sig.String(), "changes", n)
					}
				}); p != nil {
					s.logUpdaterPanic("signal", p)
				}
			}
		}
	}
}

// signalSink catches the signals of the Signal updaters that stopped, so
// that their default action does not apply again. It is never read: the
// signal package drops the signals that do not fit in it, and registering
// a signal again does nothing.
var signalSink = make(chan os.Signal, 1)

// logReloadFailure logs err, the error of a reload by an updater, as one
// Error record per problem (see Error) with its key and origin, and the
// stack of a panic that the updater recovered (see Set.reloadAs).
func (s *Set) logReloadFailure(updater string, err error) {
	for e := range Errors(err) {
		args := []any{"updater", updater}
		if e.Key != "" {
			args = append(args, "key", e.Key)
		}
		if e.Origin != "" {
			args = append(args, "origin", e.Origin)
		}
		args = append(args, "err", e)
		if p, ok := panicOf(e); ok {
			args = append(args, "stack", string(p.Stack))
		}
		s.logger().Error("midflight: reload failed, values unchanged", args...)
	}
}

// logUpdaterPanic logs p, a panic that the updater (Watch or Signal)
// recovered outside the read of a reload, such as in a MetricsHooks
// function, at Error with its stack. The values of the reload stay as its
// read left them. No lock of s may be held.
func (s *Set) logUpdaterPanic(updater string, p *PanicError) {
	s.logger().Error("midflight: updater panicked", "updater", updater, "err", p, "stack", string(p.Stack))
}
