// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// TestStatus checks how Status follows Init and Reload. Misuse changes
// nothing. A failure sets FailingSince and Err and keeps the values and
// LastRead. A successful read sets LastRead and clears the failure.
// Overrides do not change the status of the sources.
func TestStatus(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		path := writeFile(t, "a: 9\n")
		s := New(WithFiles(path), WithLogger(discard))
		a := s.Define("a", 0, "", Between(0, 5), Dynamic())
		if st := s.Status(); !reflect.DeepEqual(st, Status{}) || st.OK() {
			t.Errorf("before Init: %+v", st)
		}
		wantError(t, s.Reload(t.Context()), "Reload called before Init")
		if st := s.Status(); !reflect.DeepEqual(st, Status{}) {
			t.Errorf("a misuse is not a failure: %+v", st)
		}

		t0 := time.Now()
		wantError(t, s.Init(t.Context()), "9 is not between 0 and 5")
		if st := s.Status(); st.Loaded || st.OK() || !st.LastRead.IsZero() || !st.FailingSince.Equal(t0) || st.Err == nil {
			t.Errorf("failed Init: %+v", st)
		}
		time.Sleep(time.Second)
		t1 := time.Now()
		replaceFile(t, path, "a: 1\n")
		if err := s.Reload(t.Context()); err != nil {
			t.Fatal(err)
		}
		if st := s.Status(); !st.OK() || !st.LastRead.Equal(t1) || !st.FailingSince.IsZero() {
			t.Errorf("Reload after a failed Init: %+v", st)
		}
		wantError(t, s.Init(t.Context()), "midflight: Init called twice")
		if st := s.Status(); !st.OK() || !st.LastRead.Equal(t1) {
			t.Errorf("a second Init is a misuse, not a read: %+v", st)
		}

		// A failed Reload keeps the values; the status says since when.
		time.Sleep(time.Second)
		t2 := time.Now()
		replaceFile(t, path, "a: 7\n")
		wantError(t, s.Reload(t.Context()), "7 is not between 0 and 5")
		time.Sleep(time.Second)
		wantError(t, s.Reload(t.Context()), "7 is not between 0 and 5")
		st := s.Status()
		if !st.Loaded || st.OK() || !st.LastRead.Equal(t1) || !st.FailingSince.Equal(t2) {
			t.Errorf("failed Reloads: %+v", st)
		}
		if st.Err == nil || !strings.Contains(st.Err.Error(), "7 is not between 0 and 5") {
			t.Errorf("Err = %v", st.Err)
		}
		wantValue(t, a, 1, SourceFile)

		// Overrides do not change the status, not even LastRead.
		if err := a.Override(t.Context(), 9, ""); err == nil {
			t.Error("override accepted")
		}
		if got := s.Status(); !reflect.DeepEqual(got, st) {
			t.Errorf("after a refused override: %+v, want %+v", got, st)
		}
		time.Sleep(time.Second)
		if err := a.Override(t.Context(), 3, "admin"); err != nil {
			t.Fatal(err)
		}
		if err := a.ClearOverride(t.Context(), "admin"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait() // delivered, so Pending is 0 again
		if got := s.Status(); !reflect.DeepEqual(got, st) {
			t.Errorf("after an override and its clearing: %+v, want %+v", got, st)
		}

		time.Sleep(time.Second)
		t3 := time.Now()
		replaceFile(t, path, "a: 2\n")
		if err := s.Reload(t.Context()); err != nil {
			t.Fatal(err)
		}
		if st := s.Status(); !st.OK() || !st.LastRead.Equal(t3) || !st.FailingSince.IsZero() || st.Err != nil {
			t.Errorf("Reload: %+v", st)
		}
	})
}

// TestStatusWatch checks that Watch reports the files it cannot find or read
// until they are back, even when they come back unchanged.
func TestStatusWatch(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		path := writeFile(t, "a: 1\n")
		s := New(WithFiles(path), WithLogger(discard))
		a := s.Define("a", 0, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		runSet(t, s, Watch(time.Second))

		if err := os.Rename(path, path+".bak"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(1500 * time.Millisecond)
		synctest.Wait()
		st := s.Status()
		if st.OK() || !st.Loaded || st.Err == nil || !strings.Contains(st.Err.Error(), "midflight: cannot watch file") {
			t.Errorf("missing file: %+v", st)
		}
		if want := time.Now().Add(-500 * time.Millisecond); !st.FailingSince.Equal(want) {
			t.Errorf("FailingSince = %v, want %v", st.FailingSince, want)
		}

		// Back unchanged: nothing to reload, and the status recovers.
		if err := os.Rename(path+".bak", path); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if st := s.Status(); !st.OK() {
			t.Errorf("file back: %+v", st)
		}

		// Invalid content fails until it is fixed.
		replaceFile(t, path, "a: x\n")
		time.Sleep(2500 * time.Millisecond)
		synctest.Wait()
		if st := s.Status(); st.OK() || st.Err == nil || !strings.Contains(st.Err.Error(), "cannot unmarshal") {
			t.Errorf("invalid file: %+v", st)
		}
		replaceFile(t, path, "a: 2\n")
		time.Sleep(2500 * time.Millisecond)
		synctest.Wait()
		if st := s.Status(); !st.OK() {
			t.Errorf("fixed file: %+v", st)
		}
		wantValue(t, a, 2, SourceFile)
	})
}

// TestStatusDeprecatedKeys checks Status.DeprecatedKeys. It lists the old
// keys (see Alias) used in the files of the last successful read and in the
// environment and flags of the first one, sorted, without duplicates, as a
// copy. A failed read keeps the list, and the list does not affect OK.
func TestStatusDeprecatedKeys(t *testing.T) {
	t.Parallel()
	path := writeFile(t, "b:\n  old: 1\na:\n  old: 2\n")
	flags := newFlags()
	s := New(WithFiles(path), WithFlags(flags), WithEnvPrefix("APP"), WithLogger(discard),
		WithLookupEnv(func(name string) (string, bool) { return "3", name == "APP_C_OLD" }))
	s.Define("a.new", 0, "", Alias("a.old"), Dynamic())
	s.Define("b.new", 0, "", Alias("b.old"), Dynamic())
	s.Define("c.new", 0, "", Alias("c.old"))
	if err := flags.Parse([]string{"-b.old", "4"}); err != nil {
		t.Fatal(err)
	}
	if st := s.Status(); st.DeprecatedKeys != nil {
		t.Errorf("DeprecatedKeys %q before Init", st.DeprecatedKeys)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := []string{"$APP_C_OLD (use $APP_C_NEW)", "-b.old (use -b.new)",
		path + `: "a.old" (use "a.new")`, path + `: "b.old" (use "b.new")`}
	st := s.Status()
	if !reflect.DeepEqual(st.DeprecatedKeys, want) || !st.OK() {
		t.Errorf("DeprecatedKeys %q, want %q; OK %v", st.DeprecatedKeys, want, st.OK())
	}
	st.DeprecatedKeys[0] = "changed"
	if s.Status().DeprecatedKeys[0] != want[0] {
		t.Error("DeprecatedKeys is not a copy")
	}
	replaceFile(t, path, "a: {old: 2}\nb: {old: x}\n")
	if err := s.Reload(t.Context()); err == nil {
		t.Fatal("Reload of an invalid file succeeded")
	}
	if got := s.Status().DeprecatedKeys; !reflect.DeepEqual(got, want) {
		t.Errorf("after a failed Reload: DeprecatedKeys %q, want %q", got, want)
	}
	replaceFile(t, path, "a: {new: 2}\nb: {new: 1}\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := s.Status().DeprecatedKeys; !reflect.DeepEqual(got, want[:2]) {
		t.Errorf("without old keys in the files: DeprecatedKeys %q, want %q", got, want[:2])
	}
}

// TestStatusPending checks Status.Pending: the number of updates applied
// and not yet delivered, the one being delivered included. It grows by
// one per update while an observer holds the delivery goroutine, folded
// updates included, and is 0 once Sync returns.
func TestStatusPending(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard), withMaxQueue(2))
	a := s.Define("a", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := s.Status().Pending; n != 0 {
		t.Fatalf("Pending = %d after Init, want 0", n)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	a.Observe(context.Background(), func(c Change[int]) {
		if c.Value == 1 {
			close(entered)
			<-release
		}
	})
	var got []int
	for v := 1; v <= 5; v++ { // 4 folds 2 to 4, and 5 merges into the fold
		if err := a.Override(t.Context(), v, "admin"); err != nil {
			t.Fatal(err)
		}
		if v == 1 {
			<-entered // the observer holds the delivery goroutine
		}
		got = append(got, s.Status().Pending)
	}
	if want := []int{1, 2, 3, 4, 5}; !slices.Equal(got, want) {
		t.Errorf("Pending got %v, want %v", got, want)
	}
	close(release)
	if err := s.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := s.Status().Pending; n != 0 {
		t.Errorf("Pending = %d after Sync, want 0", n)
	}
}
