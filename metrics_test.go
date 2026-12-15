// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"
)

// recorder records the calls of the MetricsHooks that metrics returns: Read
// calls as readCalls, Folded counts as ints and the other hooks as
// strings. It is safe for concurrent use.
type recorder struct {
	mu       sync.Mutex
	reads    []readCall
	changed  []string // key=source
	rejected []string // key/source/reason
	failed   []string // paths
	folded   []int    // of Folded, in the order of the calls
}

// readCall holds the arguments of a call of MetricsHooks.Read.
type readCall struct {
	trigger Trigger
	d       time.Duration
	changes int
	err     error
}

// metrics returns MetricsHooks that record their calls in r. Rejected panics
// if it gets a nil error.
func (r *recorder) metrics() MetricsHooks {
	return MetricsHooks{
		Read: func(trigger Trigger, d time.Duration, changes int, err error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.reads = append(r.reads, readCall{trigger, d, changes, err})
		},
		Changed: func(key string, src Source) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.changed = append(r.changed, key+"="+src.String())
		},
		Rejected: func(key string, src Source, reason RejectReason, err error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			if err == nil {
				panic("Rejected without an error")
			}
			r.rejected = append(r.rejected, key+"/"+src.String()+"/"+reason.String())
		},
		WatchFailed: func(path string, err error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.failed = append(r.failed, path)
		},
		Folded: func(n int) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.folded = append(r.folded, n)
		},
	}
}

// triggers returns the trigger of each read, in order, with " failed"
// appended for a failed read.
func (r *recorder) triggers() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, c := range r.reads {
		s := c.trigger.String()
		if c.err != nil {
			s += " failed"
		}
		out = append(out, s)
	}
	return out
}

// TestMetrics checks the calls of MetricsHooks for reads, changes and
// rejected values from flags, overrides and files. Unknown keys and flags
// set after Init are not rejected values, so they are not reported.
func TestMetrics(t *testing.T) {
	t.Parallel()
	var r recorder
	flags := newFlags()
	path := writeFile(t, "a: 1\nb: 5\n")
	s := New(WithFiles(path), WithFlags(flags), WithLogger(discard), WithMetricsHooks(r.metrics()))
	a := s.Define("a", 0, "", Between(0, 10), Dynamic())
	b := s.Define("b", 0, "", Dynamic())
	s.Check(func(snap *Snapshot) error {
		if a.In(snap) > b.In(snap) {
			return errors.New("a exceeds b")
		}
		return nil
	})
	if err := flags.Parse([]string{"-a=x"}); err == nil {
		t.Fatal("bad flag accepted")
	}
	flags.Set("a", "20")                        // fails Between
	if err := flags.Set("a", "2"); err != nil { // applied by Init
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}

	a.Override(t.Context(), 11, "admin") // fails Between
	a.Override(t.Context(), 6, "admin")  // fails the check of the Set
	patch(s, "a", "x", "")               // does not parse
	patch(s, "nope", "1", "")            // unknown key: not reported
	if err := b.Override(t.Context(), 8, ""); err != nil {
		t.Fatal(err)
	}
	if err := a.Override(t.Context(), 6, "admin"); err != nil {
		t.Fatal(err)
	}
	b.ClearOverride(t.Context(), "admin")                    // would reveal 5, below a
	wantError(t, flags.Set("a", "2"), "flags are read once") // not a rejected value: not reported
	replaceFile(t, path, "a: 1\nb: x\n")
	s.Reload(t.Context())
	syncSet(t, s) // the changes are reported in the order they are applied

	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.reads) != 2 {
		t.Fatalf("reads %+v", r.reads)
	}
	if c := r.reads[0]; c.trigger != TriggerInit || c.changes != 2 || c.err != nil || c.d < 0 {
		t.Errorf("Init: %+v", c)
	}
	if c := r.reads[1]; c.trigger != TriggerReload || c.changes != 0 || c.err == nil {
		t.Errorf("Reload: %+v", c)
	}
	if want := []string{"a=flag", "b=file", "b=override", "a=override"}; !slices.Equal(r.changed, want) {
		t.Errorf("changed %q, want %q", r.changed, want)
	}
	want := []string{"a/flag/parse", "a/flag/check", "a/override/check", "a/override/set_check", "a/override/parse", "b/override/set_check"}
	if !slices.Equal(r.rejected, want) {
		t.Errorf("rejected %q, want %q", r.rejected, want)
	}
}

// TestRejectReasonValues checks that the RejectReasons keep their values
// and names, which metrics may store, now that RejectPanic (5) is gone:
// RejectRequired stays 6, and 5 has no name.
func TestRejectReasonValues(t *testing.T) {
	t.Parallel()
	for r, want := range map[RejectReason]string{RejectParse: "parse", RejectCheck: "check", RejectSetCheck: "set_check",
		RejectRestartOnly: "restart_only", 5: "unknown", RejectRequired: "required"} {
		if got := r.String(); got != want {
			t.Errorf("RejectReason(%d) = %q, want %q", int(r), got, want)
		}
	}
	if RejectRequired != 6 {
		t.Errorf("RejectRequired = %d, want 6", int(RejectRequired))
	}
}

// TestMetricsWatch checks the triggers of the updaters, and that a missing
// file is reported once, not at every poll.
func TestMetricsWatch(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var r recorder
		path := writeFile(t, "a: 1\n")
		s := New(WithFiles(path), WithLogger(discard), WithMetricsHooks(r.metrics()))
		a := s.Define("a", 0, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		runSet(t, s, Watch(time.Second))

		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3500 * time.Millisecond)
		synctest.Wait()
		if err := os.WriteFile(path, []byte("a: 2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2500 * time.Millisecond)
		synctest.Wait()
		wantValue(t, a, 2, SourceFile)
		replaceFile(t, path, "a: x\n")
		time.Sleep(2500 * time.Millisecond)
		synctest.Wait()

		if want := []string{"init", "watch", "watch failed"}; !slices.Equal(r.triggers(), want) {
			t.Errorf("reads %q, want %q", r.triggers(), want)
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if !slices.Equal(r.failed, []string{path}) {
			t.Errorf("watch failures %q, want one for %s", r.failed, path)
		}
	})
}

// TestMetricsPanics checks the panics of MetricsHooks functions. One of
// Changed, which the delivery goroutine calls, is recovered: Init returns
// it for the values it delivers, and after Init it is logged at Error with
// its stack. One of Rejected or Read, which the goroutine of the update
// calls, reaches the caller, and a later Override works.
func TestMetricsPanics(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	var armed atomic.Bool // Read panics
	m := MetricsHooks{
		Read: func(Trigger, time.Duration, int, error) {
			if armed.Load() {
				panic("read hook")
			}
		},
		Changed:  func(string, Source) { panic("changed hook") },
		Rejected: func(string, Source, RejectReason, error) { panic("rejected hook") },
	}
	path := writeFile(t, "a: 1\n")
	s := New(WithFiles(path), WithLogger(textLogger(&logs, false)), WithMetricsHooks(m))
	a := s.Define("a", 0, "", Dynamic(), Between(0, 10))
	wantPanic(t, s.Init(t.Context()), "changed hook", "", "MetricsHooks.Changed")
	wantValue(t, a, 1, SourceFile)
	if strings.Contains(logs.String(), "changed hook") {
		t.Errorf("the panic of Init, which returns it, is logged:\n%s", logs.String())
	}

	if err := a.Override(t.Context(), 2, "admin"); err != nil {
		t.Fatalf("Override: %v", err)
	}
	syncSet(t, s)
	wantValue(t, a, 2, SourceOverride)
	want := `level=ERROR msg="midflight: metrics hook panicked" origin=MetricsHooks.Changed err="midflight: MetricsHooks.Changed: panic: changed hook" stack="goroutine `
	if !strings.Contains(logs.String(), want) {
		t.Errorf("no record %s in\n%s", want, logs.String())
	}

	wantPanicMsg(t, "rejected hook", func() { a.Override(t.Context(), 11, "admin") })
	armed.Store(true)
	wantPanicMsg(t, "read hook", func() { s.Reload(t.Context()) })
	wantValue(t, a, 2, SourceOverride)
	if err := a.Override(t.Context(), 3, "admin"); err != nil {
		t.Fatalf("Override after the panics: %v", err)
	}
}

// TestMetricsFolded checks MetricsHooks.Folded and the Warn of an episode
// of folding. The goroutine of each update that folds calls Folded before
// the update returns, with no lock of the Set held: with the updates that
// the fold it starts merges (limit+1), then 1 for each update merged into
// that fold, whether an override, a Set.Update, the clearing of an
// override or a Reload. The counts add up to the updates of the fold, and
// only the update that starts the episode logs the Warn. Before, the
// delivery goroutine also reported folds, with the depth of the queue, one
// goroutine at a time.
func TestMetricsFolded(t *testing.T) {
	t.Parallel()
	const limit = 3
	var (
		logs syncBuffer
		s    *Set
		// updating is true while the test goroutine makes an update. Only
		// that goroutine writes it, so a call of Folded from another
		// goroutine finds it false, and -race reports it.
		updating bool
		got      []int // of Folded
	)
	fsys := fstest.MapFS{"config.yaml": {Data: []byte("g: 1\n")}}
	m := MetricsHooks{Folded: func(n int) {
		if !updating {
			t.Errorf("Folded(%d) called once its update had returned", n)
		}
		for name, mu := range map[string]interface {
			TryLock() bool
			Unlock()
		}{"readMu": s.readMu, "updateMu": s.updateMu, "mu": &s.mu, "queueMu": &s.queueMu} {
			// The delivery goroutine is stuck in an observer, and holds no
			// lock, so a held lock is held by the caller.
			if !mu.TryLock() {
				t.Errorf("Folded(%d) called with %s held", n, name)
				continue
			}
			mu.Unlock()
		}
		got = append(got, n)
	}}
	s = New(WithFiles("config.yaml"), WithFS(fsys), WithLogger(textLogger(&logs, false)), WithMetricsHooks(m), withMaxQueue(limit))
	a := s.Define("a", 0, "", Dynamic())
	b := s.Define("b", 0, "", Dynamic())
	g := s.Define("g", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	a.Observe(context.Background(), func(c Change[int]) {
		if c.Value == 1 {
			close(entered)
			<-release
		}
	})
	update := func(fn func() error) {
		t.Helper()
		updating = true
		err := fn()
		updating = false
		if err != nil {
			t.Fatal(err)
		}
	}
	update(func() error { return a.Override(t.Context(), 1, "admin") })
	<-entered // the observer holds the delivery goroutine
	for v := 2; v <= limit+1; v++ {
		update(func() error { return a.Override(t.Context(), v, "admin") })
	}
	if len(got) != 0 || strings.Contains(logs.String(), "updates folded") {
		t.Fatalf("Folded got %v with %d updates waiting:\n%s", got, limit, logs.String())
	}
	update(func() error { return a.Override(t.Context(), limit+2, "admin") }) // folds those waiting and itself
	want := `level=WARN msg="midflight: updates folded, delivery is behind" updates=4 waiting=5`
	if !strings.Contains(logs.String(), want) {
		t.Errorf("no record %s once the update returned:\n%s", want, logs.String())
	}
	update(func() error {
		return s.Update(t.Context(), "ops", func(tx *Tx) error { tx.Override(b, 7); return nil })
	})
	update(func() error { return a.ClearOverride(t.Context(), "admin") })
	fsys["config.yaml"] = &fstest.MapFile{Data: []byte("g: 2\n")}
	update(func() error { return s.Reload(t.Context()) })

	if want := []int{limit + 1, 1, 1, 1}; !slices.Equal(got, want) {
		t.Errorf("Folded got %v, want %v", got, want)
	}
	s.queueMu.Lock()
	folded := s.fold.updates
	s.queueMu.Unlock()
	sum := 0
	for _, n := range got {
		sum += n
	}
	if sum != folded || folded != limit+4 {
		t.Errorf("Folded counts add up to %d, the fold holds %d updates; want %d", sum, folded, limit+4)
	}
	close(release)
	syncSet(t, s)
	if n := strings.Count(logs.String(), "updates folded"); n != 1 || len(got) != 4 {
		t.Errorf("%d warnings and %d calls of Folded after delivery, want 1 and 4:\n%s", n, len(got), logs.String())
	}
	wantValue(t, a, 0, SourceDefault)
	wantValue(t, b, 7, SourceOverride)
	wantValue(t, g, 2, SourceFile)
}

// TestMetricsFoldedPanic checks that a panic of MetricsHooks.Folded
// reaches the caller of the update that folded, with the update applied
// and the locks of the Set released, so that delivery, Sync and later
// updates work. Before, the panic was recovered and logged.
func TestMetricsFoldedPanic(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard), withMaxQueue(1), WithMetricsHooks(MetricsHooks{Folded: func(int) { panic("folded hook") }}))
	a := s.Define("a", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var got []int // of the observer, read once delivered
	a.Observe(context.Background(), func(c Change[int]) {
		got = append(got, c.Value)
		if c.Value == 1 {
			close(entered)
			<-release
		}
	})
	if err := a.Override(t.Context(), 1, "admin"); err != nil {
		t.Fatal(err)
	}
	<-entered
	if err := a.Override(t.Context(), 2, "admin"); err != nil { // waits
		t.Fatal(err)
	}
	wantPanicMsg(t, "folded hook", func() { a.Override(t.Context(), 3, "admin") }) // folds 2 and 3
	wantValue(t, a, 3, SourceOverride)
	close(release)
	syncSet(t, s)
	if err := a.Override(t.Context(), 4, "admin"); err != nil { // nothing waits: no fold
		t.Fatalf("Override after the panic: %v", err)
	}
	syncSet(t, s)
	if want := []int{0, 1, 3, 4}; !slices.Equal(got, want) {
		t.Errorf("observer got %v, want %v", got, want)
	}
	if n := s.Status().Pending; n != 0 {
		t.Errorf("Status().Pending = %d after Sync, want 0", n)
	}
}
