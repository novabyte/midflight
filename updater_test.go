// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"
)

// runSet runs s with the updaters on another goroutine until the test ends.
// At cleanup it cancels Run, waits for it and fails the test if Run returned
// an error.
func runSet(t *testing.T, s *Set, updaters ...Updater) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, updaters...) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	})
}

// TestWatch checks when Watch reloads a file: changed in place once it has
// stayed the same for one poll, replaced at the poll that sees it, and
// touched without a change to any observer.
func TestWatch(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		path := writeFile(t, "a: 1\n")
		s := New(WithFiles(path), WithLogger(discard))
		a := s.Define("a", 0, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		var got []int
		a.Observe(context.Background(), func(c Change[int]) {
			mu.Lock()
			got = append(got, c.Value)
			mu.Unlock()
		})
		runSet(t, s, Watch(time.Second))

		// A file changed in place is read once it has been the same for one
		// poll.
		writeInPlace(t, path, "a: 2\n")
		time.Sleep(1500 * time.Millisecond)
		synctest.Wait()
		wantValue(t, a, 1, SourceFile)
		time.Sleep(time.Second)
		synctest.Wait()
		wantValue(t, a, 2, SourceFile)

		// A file that keeps changing in place is not read.
		for i := range 3 {
			writeInPlace(t, path, "a: 3"+strings.Repeat(" ", i)+"\n")
			time.Sleep(time.Second)
			synctest.Wait()
			wantValue(t, a, 2, SourceFile)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		wantValue(t, a, 3, SourceFile)

		// A file replaced is read at the poll that sees it.
		replaceFile(t, path, "a: 4\n")
		time.Sleep(time.Second)
		synctest.Wait()
		wantValue(t, a, 4, SourceFile)

		// Touching a file reloads it but changes nothing.
		now := time.Now().Add(time.Hour)
		if err := os.Chtimes(path, now, now); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * time.Second)
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		if want := []int{1, 2, 3, 4}; !equal(got, want) {
			t.Errorf("observed %v, want %v", got, want)
		}
	})
}

// writeInPlace writes content to the file at path in place, keeping its
// identity, and gives it a new modification time, so a poll sees the change
// whatever the resolution of the file system's clock.
func writeInPlace(t *testing.T, path, content string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	mtime := info.ModTime().Add(time.Minute)
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

// TestWatchConfigMap checks that Watch reads a file updated as Kubernetes
// updates a ConfigMap volume at the poll that sees the new version. The file
// is a symbolic link through the ..data link to a directory of the current
// version, and ..data is replaced atomically.
func TestWatchConfigMap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows cannot replace the ..data link by rename, as the kubelet does on Linux")
	}
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		version := func(name, content string) {
			if err := os.Mkdir(filepath.Join(dir, name), 0o755); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(dir, name, "config.yaml")
			if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			// Only the identity of the file tells the versions apart.
			mtime := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
			if err := os.Chtimes(file, mtime, mtime); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(name, filepath.Join(dir, "..data_tmp")); err != nil {
				t.Skipf("symbolic links: %v", err)
			}
			if err := os.Rename(filepath.Join(dir, "..data_tmp"), filepath.Join(dir, "..data")); err != nil {
				t.Fatal(err)
			}
		}
		version("..2026_12_12_10_00_00.1", "a: 1\n")
		path := filepath.Join(dir, "config.yaml")
		if err := os.Symlink(filepath.Join("..data", "config.yaml"), path); err != nil {
			t.Skipf("symbolic links: %v", err)
		}

		s := New(WithFiles(path), WithLogger(discard))
		a := s.Define("a", 0, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		runSet(t, s, Watch(time.Second))
		wantValue(t, a, 1, SourceFile)

		// A new version with the same size and modification time is read at
		// the poll that sees it.
		version("..2026_12_12_10_01_00.2", "a: 2\n")
		if err := os.RemoveAll(filepath.Join(dir, "..2026_12_12_10_00_00.1")); err != nil {
			t.Fatal(err)
		}
		time.Sleep(1500 * time.Millisecond)
		synctest.Wait()
		wantValue(t, a, 2, SourceFile)
	})
}

// TestWatchErrors checks that Watch keeps the values when a file goes
// missing or becomes invalid, logs each problem once, and reads the file
// again once it is fixed.
func TestWatchErrors(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var logs syncBuffer
		path := writeFile(t, "a: 1\n")
		s := New(WithFiles(path), WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
		a := s.Define("a", 0, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		runSet(t, s, Watch(time.Second))

		// A missing file keeps its values and is logged once.
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5500 * time.Millisecond)
		synctest.Wait()
		wantValue(t, a, 1, SourceFile)
		if n := strings.Count(logs.String(), "cannot watch file"); n != 1 {
			t.Errorf("logged %d times, want 1:\n%s", n, logs.String())
		}

		// An invalid file keeps the values and is logged once.
		replaceFile(t, path, "a: x\n")
		time.Sleep(5500 * time.Millisecond)
		synctest.Wait()
		wantValue(t, a, 1, SourceFile)
		if n := strings.Count(logs.String(), "reload failed"); n != 1 {
			t.Errorf("logged %d times, want 1:\n%s", n, logs.String())
		}

		// Once fixed, the file is read again, and the end of the failure is
		// logged.
		replaceFile(t, path, "a: 3\n")
		time.Sleep(2500 * time.Millisecond)
		synctest.Wait()
		wantValue(t, a, 3, SourceFile)
		reloaded := `level=INFO msg="midflight: reloaded" updater=watch changes=`
		if n := strings.Count(logs.String(), reloaded+"1\n"); n != 1 {
			t.Errorf("reload logged %d times, want 1:\n%s", n, logs.String())
		}

		// A failure that a revert fixes changes no value, so only that
		// record shows its end. A reload with no failure before is not
		// logged.
		replaceFile(t, path, "a: y\n")
		time.Sleep(2500 * time.Millisecond)
		replaceFile(t, path, "a: 3\n")
		time.Sleep(2500 * time.Millisecond)
		replaceFile(t, path, "a: 4\n")
		time.Sleep(2500 * time.Millisecond)
		synctest.Wait()
		wantValue(t, a, 4, SourceFile)
		if n := strings.Count(logs.String(), reloaded); n != 2 || !strings.Contains(logs.String(), reloaded+"0\n") {
			t.Errorf("reload logged %d times, want 2, the second with no change:\n%s", n, logs.String())
		}
	})
}

// TestRun checks that Run fails before Init, that the error of one updater
// stops the others and is returned, and that Signal panics without signals.
func TestRun(t *testing.T) {
	t.Parallel()
	t.Run("before Init", func(t *testing.T) {
		t.Parallel()
		s := New(WithLogger(discard))
		wantError(t, s.Run(context.Background()), "Run called before Init")
	})
	t.Run("updater error", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			s := New(WithLogger(discard))
			s.Init(t.Context())
			stopped := false
			wait := func(ctx context.Context, s *Set) error {
				<-ctx.Done()
				stopped = true
				return nil
			}
			fail := func(ctx context.Context, s *Set) error {
				time.Sleep(time.Second)
				return errors.New("boom")
			}
			err := s.Run(context.Background(), wait, fail, Watch(0))
			if err == nil || err.Error() != "boom" || !stopped {
				t.Errorf("Run = %v, stopped %v", err, stopped)
			}
		})
	})
	t.Run("no signals", func(t *testing.T) {
		t.Parallel()
		defer func() {
			if recover() == nil {
				t.Error("no panic")
			}
		}()
		Signal()
	})
}

// TestWatchWaitsForAllFiles checks that a replaced file, normally read at
// the poll that sees it, is not read while another file of the Set is still
// being written in place, because the reload reads every file.
func TestWatchWaitsForAllFiles(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fa, fb := writeFile(t, "a: 1\n"), writeFile(t, "b: 1\n")
		s := New(WithFiles(fa, fb), WithLogger(discard))
		a := s.Define("a", 0, "", Dynamic())
		b := s.Define("b", 0, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		var seen []int
		b.Observe(context.Background(), func(c Change[int]) { mu.Lock(); seen = append(seen, c.Value); mu.Unlock() })
		runSet(t, s, Watch(time.Second))
		replaceFile(t, fa, "a: 2\n")
		writeInPlace(t, fb, "")             // b being written in place
		time.Sleep(1500 * time.Millisecond) // poll 1: a replaced, b changed
		synctest.Wait()
		wantValue(t, a, 1, SourceFile)
		writeInPlace(t, fb, "b: 3\n")
		time.Sleep(time.Second) // poll 2: b changed again
		synctest.Wait()
		wantValue(t, a, 1, SourceFile)
		wantValue(t, b, 1, SourceFile)
		time.Sleep(time.Second) // poll 3: b settled
		synctest.Wait()
		wantValue(t, a, 2, SourceFile)
		wantValue(t, b, 3, SourceFile)

		// Files replaced together are read together, at once.
		replaceFile(t, fa, "a: 4\n")
		replaceFile(t, fb, "b: 4\n")
		time.Sleep(time.Second)
		synctest.Wait()
		wantValue(t, a, 4, SourceFile)
		wantValue(t, b, 4, SourceFile)
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(seen, []int{1, 3, 4}) {
			t.Errorf("observer of b saw %v, want [1 3 4]", seen)
		}
	})
}

// TestWatchRetriesSetCheck checks that a file version refused by a Set
// check, which may fail because of an override, is not read again at every
// poll. It is read again once an override is made or cleared, or a file
// changes. The error names the override and is logged once.
func TestWatchRetriesSetCheck(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T, content string, logs *syncBuffer, r *recorder) (s *Set, lo, hi *Var[int]) {
		path := writeFile(t, content)
		s = New(WithFiles(path), WithLogger(textLogger(logs, false)), WithMetricsHooks(r.metrics()))
		lo = s.Define("min", 0, "", Dynamic())
		hi = s.Define("max", 0, "", Dynamic())
		s.Check(func(snap *Snapshot) error {
			if lo.In(snap) > hi.In(snap) {
				return errors.New("min exceeds max")
			}
			return nil
		})
		return s, lo, hi
	}
	// polls lets n polls of Watch run.
	polls := func(n int) {
		time.Sleep(time.Duration(n) * time.Second)
		synctest.Wait()
	}
	wantTriggers := func(t *testing.T, r *recorder, want ...string) {
		t.Helper()
		if got := r.triggers(); !slices.Equal(got, want) {
			t.Errorf("reads %q, want %q", got, want)
		}
	}
	t.Run("running", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var logs syncBuffer
			var r recorder
			s, lo, hi := setup(t, "min: 1\nmax: 10\n", &logs, &r)
			path := s.Files()[0].Path
			if err := s.Init(t.Context()); err != nil {
				t.Fatal(err)
			}
			runSet(t, s, Watch(time.Second))
			time.Sleep(500 * time.Millisecond) // between polls
			if err := hi.Override(t.Context(), 3, "peer:node-7"); err != nil {
				t.Fatal(err)
			}

			// Refused once, not at every poll.
			replaceFile(t, path, "min: 5\nmax: 10\n") // valid, but not with the override
			polls(4)
			wantValue(t, lo, 1, SourceFile)
			wantError(t, s.Status().Err, `midflight: min exceeds max (read min from file `+strconv.Quote(path+":1:6")+`, max from override "peer:node-7")`)
			wantTriggers(t, &r, "init", "watch failed")
			if n := strings.Count(logs.String(), "reload failed"); n != 1 {
				t.Errorf("logged %d times, want 1:\n%s", n, logs.String())
			}

			// An override that does not fix it causes one more read.
			if err := hi.Override(t.Context(), 4, "peer:node-7"); err != nil {
				t.Fatal(err)
			}
			polls(4)
			wantValue(t, lo, 1, SourceFile)
			wantTriggers(t, &r, "init", "watch failed", "watch failed")

			// An override that fixes it lets the file apply.
			if err := hi.Override(t.Context(), 6, "peer:node-7"); err != nil {
				t.Fatal(err)
			}
			polls(1)
			wantValue(t, lo, 5, SourceFile)
			wantValue(t, hi, 6, SourceOverride)
			if st := s.Status(); !st.OK() {
				t.Errorf("status %+v", st)
			}
			wantTriggers(t, &r, "init", "watch failed", "watch failed", "watch")

			// A new version of the file is read.
			replaceFile(t, path, "min: 7\nmax: 10\n")
			polls(3)
			wantValue(t, lo, 5, SourceFile)
			replaceFile(t, path, "min: 6\nmax: 10\n")
			polls(1)
			wantValue(t, lo, 6, SourceFile)
			wantTriggers(t, &r, "init", "watch failed", "watch failed", "watch", "watch failed", "watch")

			// Clearing the override fixes it.
			replaceFile(t, path, "min: 8\nmax: 10\n")
			polls(3)
			wantValue(t, lo, 6, SourceFile)
			if err := hi.ClearOverride(t.Context(), "admin"); err != nil {
				t.Fatal(err)
			}
			polls(1)
			wantValue(t, lo, 8, SourceFile)
			wantValue(t, hi, 10, SourceFile)
			wantTriggers(t, &r, "init", "watch failed", "watch failed", "watch", "watch failed", "watch", "watch failed", "watch")
		})
	})
	t.Run("init", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var logs syncBuffer
			var r recorder
			s, lo, hi := setup(t, "min: 5\nmax: 10\n", &logs, &r)
			if err := hi.Override(t.Context(), 3, "deploy"); err != nil {
				t.Fatal(err)
			}
			wantError(t, s.Init(t.Context()), "midflight: min exceeds max")
			runSet(t, s, Watch(time.Second))
			time.Sleep(500 * time.Millisecond) // between polls
			polls(3)
			wantTriggers(t, &r, "init failed")

			// Clearing the override staged before the first read retries it.
			if err := hi.ClearOverride(t.Context(), "admin"); err != nil {
				t.Fatal(err)
			}
			polls(1)
			wantValue(t, lo, 5, SourceFile)
			wantValue(t, hi, 10, SourceFile)
			if st := s.Status(); !st.OK() || !st.Loaded {
				t.Errorf("status %+v", st)
			}
			wantTriggers(t, &r, "init failed", "watch")
		})
	})
}

// TestWatchPanics checks that an observer panic during a Watch reload is
// logged with its stack, while the values apply, the status stays OK and
// the observer keeps receiving changes.
func TestWatchPanics(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var logs syncBuffer
		var r recorder
		path := writeFile(t, "a: 1\n")
		s := New(WithFiles(path), WithLogger(textLogger(&logs, false)), WithMetricsHooks(r.metrics()))
		a := s.Define("a", 0, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		var got []int
		a.Observe(context.Background(), func(c Change[int]) {
			if got = append(got, c.Value); c.Value == 2 {
				panic("observer bug")
			}
		})
		runSet(t, s, Watch(time.Second))
		replaceFile(t, path, "a: 2\n")
		time.Sleep(2500 * time.Millisecond)
		synctest.Wait()
		wantValue(t, a, 2, SourceFile)
		if st := s.Status(); !st.OK() {
			t.Errorf("status %+v", st)
		}
		if !strings.Contains(logs.String(), `msg="midflight: observer panicked, values applied" key=a origin=`+path+`:1:4 err=`+strconv.Quote("midflight: "+path+":1:4: a: panic: observer bug")+` stack="goroutine `) ||
			strings.Contains(logs.String(), "values unchanged") {
			t.Errorf("logs:\n%s", logs.String())
		}

		replaceFile(t, path, "a: 3\n")
		time.Sleep(2500 * time.Millisecond)
		synctest.Wait()
		wantValue(t, a, 3, SourceFile)
		if want := []int{1, 2, 3}; !slices.Equal(got, want) {
			t.Errorf("observer got %v, want %v", got, want)
		}
		if got := r.triggers(); !slices.Equal(got, []string{"init", "watch", "watch"}) {
			t.Errorf("reads %q", got)
		}
	})
}

// TestWatchRecoversReloadPanics checks that Watch recovers the panic of a
// var check, a Set check or an unmarshaler that its reload calls: the
// reload fails and applies nothing, Status and MetricsHooks.Read get the
// *PanicError without its value and stack, one Error record shows both,
// no lock is left held, Watch reads the files again at each poll, and a
// later good edit applies. Before, the panic ended the program.
func TestWatchRecoversReloadPanics(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, content, want string }{
		{"var check", "a: 13\nb: y\n", "check bug"},
		{"Set check", "a: 12\nb: y\n", "set check bug"},
		{"unmarshaler", "a: 2\nb: boom\n", "unmarshal bug"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				mtime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
				fsys := &lockedFS{files: fstest.MapFS{"c.yaml": {Data: []byte("a: 1\nb: x\n"), ModTime: mtime}}}
				var logs syncBuffer
				var r recorder
				s := New(WithFS(fsys), WithFiles("c.yaml"), WithLogger(textLogger(&logs, false)), WithMetricsHooks(r.metrics()))
				a := s.Define("a", 0, "", Dynamic(), Check(checkBug))
				b := s.Define("b", panicText("d"), "", Dynamic())
				s.Check(func(snap *Snapshot) error {
					if a.In(snap) == 12 {
						panic("set check bug")
					}
					return nil
				})
				if err := s.Init(t.Context()); err != nil {
					t.Fatal(err)
				}
				snap := s.Snapshot()
				runSet(t, s, Watch(time.Second))
				fsys.set("c.yaml", &fstest.MapFile{Data: []byte(tt.content), ModTime: mtime.Add(time.Minute)})
				time.Sleep(2500 * time.Millisecond) // changed in place: read at the second poll
				synctest.Wait()

				if s.Snapshot() != snap {
					t.Error("the Snapshot changed")
				}
				wantValue(t, a, 1, SourceFile)
				wantValue(t, b, "x", SourceFile)
				for name, mu := range map[string]updateLock{"readMu": s.readMu, "updateMu": s.updateMu} {
					if !mu.TryLock() {
						t.Errorf("%s left locked", name)
						continue
					}
					mu.Unlock()
				}
				st := s.Status()
				wantHiddenPanic(t, st.Err, tt.want)
				if st.FailingSince.IsZero() {
					t.Errorf("status %+v", st)
				}
				r.mu.Lock()
				last := r.reads[len(r.reads)-1]
				r.mu.Unlock()
				if last.trigger != TriggerWatch {
					t.Errorf("last read %+v", last)
				}
				wantHiddenPanic(t, last.err, tt.want)

				// The versions of the files are not recorded, so the next poll
				// reads them again, and logs nothing new.
				time.Sleep(time.Second)
				synctest.Wait()
				if got := r.triggers(); !slices.Equal(got, []string{"init", "watch failed", "watch failed"}) {
					t.Errorf("reads %q", got)
				}
				record := `level=ERROR msg="midflight: reload failed, values unchanged" updater=watch err="midflight: panic: ` + tt.want + `" stack="goroutine `
				if strings.Count(logs.String(), record) != 1 || strings.Count(logs.String(), "level=ERROR") != 1 {
					t.Errorf("logs:\n%s", logs.String())
				}

				fsys.set("c.yaml", &fstest.MapFile{Data: []byte("a: 3\nb: z\n"), ModTime: mtime.Add(2 * time.Minute)})
				time.Sleep(2 * time.Second)
				synctest.Wait()
				wantValue(t, a, 3, SourceFile)
				wantValue(t, b, "z", SourceFile)
				if st := s.Status(); !st.OK() {
					t.Errorf("status after a good edit %+v", st)
				}
			})
		})
	}
}

// TestWatchRecoversHookPanics checks that Watch recovers the panic of a
// MetricsHooks function that it calls once the values of a reload are
// applied, here Read: the values stay applied, the status stays OK, each
// panic is logged at Error with its stack, and Watch keeps polling.
func TestWatchRecoversHookPanics(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var logs syncBuffer
		path := writeFile(t, "a: 1\n")
		s := New(WithFiles(path), WithLogger(textLogger(&logs, false)), WithMetricsHooks(MetricsHooks{
			Read: func(trigger Trigger, _ time.Duration, _ int, _ error) {
				if trigger == TriggerWatch {
					panic("read hook bug")
				}
			},
		}))
		a := s.Define("a", 0, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		runSet(t, s, Watch(time.Second))
		for i, v := range []int{2, 3} {
			replaceFile(t, path, "a: "+strconv.Itoa(v)+"\n")
			time.Sleep(2500 * time.Millisecond)
			synctest.Wait()
			wantValue(t, a, v, SourceFile)
			if st := s.Status(); !st.OK() {
				t.Errorf("status %+v", st)
			}
			record := `level=ERROR msg="midflight: updater panicked" updater=watch err="panic: read hook bug" stack="goroutine `
			if strings.Count(logs.String(), record) != i+1 || strings.Contains(logs.String(), "values unchanged") {
				t.Errorf("logs:\n%s", logs.String())
			}
		}
	})
}

// TestWatchOtherFileUnreadable checks that a change is applied once another
// file that could not be read is back.
func TestWatchOtherFileUnreadable(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"chmod", "rename"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			if mode == "chmod" && (runtime.GOOS == "windows" || os.Getuid() == 0) {
				t.Skip("permissions")
			}
			synctest.Test(t, func(t *testing.T) {
				fa := writeFile(t, "a: 1\n")
				fb := writeFile(t, "b: 1\n")
				var logs syncBuffer
				s := New(WithFiles(fa, fb), WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
				a := s.Define("a", 0, "", Dynamic())
				s.Define("b", 0, "", Dynamic())
				if err := s.Init(t.Context()); err != nil {
					t.Fatal(err)
				}
				runSet(t, s, Watch(time.Second))
				hide, show := func() error { return os.Chmod(fb, 0) }, func() error { return os.Chmod(fb, 0o644) }
				if mode == "rename" {
					hide, show = func() error { return os.Rename(fb, fb+".bak") }, func() error { return os.Rename(fb+".bak", fb) }
				}
				if err := hide(); err != nil {
					t.Fatal(err)
				}
				replaceFile(t, fa, "a: 2\n")
				time.Sleep(5500 * time.Millisecond)
				synctest.Wait()
				wantValue(t, a, 1, SourceFile)
				if n := strings.Count(logs.String(), "reload failed"); n != 1 {
					t.Errorf("logged %d times, want 1:\n%s", n, logs.String())
				}
				if err := show(); err != nil {
					t.Fatal(err)
				}
				time.Sleep(3 * time.Second)
				synctest.Wait()
				wantValue(t, a, 2, SourceFile)
			})
		})
	}
}

// TestWatchUnknownKeys checks that, with WarnUnknownKeys, Watch reloads log
// each unknown key of a file once while it stays, as each failed reload is
// logged once. A reload that finds the same key logs nothing, one that finds
// another key logs it, and a key that goes and comes back is logged again.
func TestWatchUnknownKeys(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		path := writeFile(t, "a: 1\nold: 1\n")
		var logs syncBuffer
		s := New(WithFiles(path), WithUnknownKeys(WarnUnknownKeys), WithLogger(textLogger(&logs, false)))
		a := s.Define("a", 0, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		runSet(t, s, Watch(time.Second))
		warned := func() []string {
			var keys []string
			for line := range strings.Lines(warnLines(logs.String())) {
				_, key, _ := strings.Cut(line, " key=")
				key, _, _ = strings.Cut(key, " ")
				keys = append(keys, key)
			}
			return keys
		}
		for i, step := range []struct {
			file string
			want []string // the keys warned about since Init
		}{
			{"a: 2\nold: 2\n", []string{"old"}},
			{"a: 3\nold: 3\nolder: 1\n", []string{"old", "older"}},
			{"a: 4\nolder: 1\n", []string{"old", "older"}},
			{"a: 5\nolder: 2\nold: 1\n", []string{"old", "older", "old"}},
		} {
			replaceFile(t, path, step.file)
			time.Sleep(time.Second)
			synctest.Wait()
			wantValue(t, a, i+2, SourceFile)
			if got := warned(); !slices.Equal(got, step.want) {
				t.Errorf("step %d: warned about %q, want %q", i, got, step.want)
			}
		}
		if got, want := s.Status().UnknownKeys, []string{path + `: "old"`, path + `: "older"`}; !slices.Equal(got, want) {
			t.Errorf("UnknownKeys %q, want %q", got, want)
		}
	})
}

// TestWatchRejectsUnknownKey checks Watch with the default policy for
// unknown keys. It applies a file that keeps the unknown key that Init
// warned about, without warning again. A file that gains a new unknown key
// is a failed reload, logged once, and the values are kept until the new
// key is gone.
func TestWatchRejectsUnknownKey(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var logs syncBuffer
		path := writeFile(t, "a: 1\nold: 1\n")
		s := New(WithFiles(path), WithLogger(textLogger(&logs, false)))
		a := s.Define("a", 0, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		runSet(t, s, Watch(time.Second))

		replaceFile(t, path, "a: 2\nold: 2\n")
		time.Sleep(2500 * time.Millisecond)
		synctest.Wait()
		wantValue(t, a, 2, SourceFile)

		replaceFile(t, path, "a: 3\nold: 2\nb: 1\n")
		time.Sleep(5500 * time.Millisecond)
		synctest.Wait()
		wantValue(t, a, 2, SourceFile)
		if n := strings.Count(logs.String(), `level=ERROR msg="midflight: reload failed, values unchanged" updater=watch key=b`); n != 1 {
			t.Errorf("logged %d times, want 1:\n%s", n, logs.String())
		}

		replaceFile(t, path, "a: 4\nold: 2\n")
		time.Sleep(2500 * time.Millisecond)
		synctest.Wait()
		wantValue(t, a, 4, SourceFile)
		if n := strings.Count(logs.String(), `level=WARN msg="midflight: unknown key, ignored"`); n != 1 {
			t.Errorf("warned %d times, want once, at Init:\n%s", n, logs.String())
		}
		if got, want := s.Status().UnknownKeys, []string{path + `: "old"`}; !slices.Equal(got, want) {
			t.Errorf("UnknownKeys %q, want %q", got, want)
		}
	})
}
