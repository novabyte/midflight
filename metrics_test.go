// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// recorder records the calls of the MetricsHooks that metrics returns: Read
// calls as readCalls, the other hooks as strings, QueueDepth values and
// Folded counts as ints. It is safe for concurrent use.
type recorder struct {
	mu       sync.Mutex
	reads    []readCall
	changed  []string // key=source
	rejected []string // key/source/reason
	failed   []string // paths
	panics   []string // key/kind
	depths   []int    // of QueueDepth
	folded   []int    // of Folded
}

// readCall holds the arguments of a call of MetricsHooks.Read.
type readCall struct {
	trigger Trigger
	d       time.Duration
	changes int
	err     error
}

// metrics returns MetricsHooks that record their calls in r. Rejected panics
// if it gets a nil error, and Panicked if its error is not a *PanicError.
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
		Panicked: func(key string, kind PanicKind, err error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			if _, ok := errors.AsType[*PanicError](err); !ok {
				panic("Panicked without a PanicError")
			}
			r.panics = append(r.panics, key+"/"+kind.String())
		},
		QueueDepth: func(n int) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.depths = append(r.depths, n)
		},
		Folded: func(n int) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.folded = append(r.folded, n)
		},
	}
}

// wantPanics checks the panics reported to Panicked, as key/kind strings.
func (r *recorder) wantPanics(t *testing.T, want ...string) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Equal(r.panics, want) {
		t.Errorf("panics reported %q, want %q", r.panics, want)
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

// TestMetricsPanics checks that a panic in a MetricsHooks function is
// recovered. Init fails with it; after Init it is logged and reported to
// Panicked. A panic in Panicked itself is only logged.
func TestMetricsPanics(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	var r recorder
	var armed atomic.Bool // the hooks panic
	panicked := 0
	m := r.metrics()
	read, changed, rejected, report := m.Read, m.Changed, m.Rejected, m.Panicked
	m.Read = func(trigger Trigger, d time.Duration, changes int, err error) {
		read(trigger, d, changes, err)
		if trigger == TriggerInit {
			panic("read hook")
		}
	}
	m.Changed = func(key string, src Source) {
		changed(key, src)
		if armed.Load() {
			panic("changed hook")
		}
	}
	m.Rejected = func(key string, src Source, reason RejectReason, err error) {
		rejected(key, src, reason, err)
		panic("rejected hook")
	}
	m.Panicked = func(key string, kind PanicKind, err error) {
		report(key, kind, err)
		if panicked++; key == "a" {
			panic("panicked hook")
		}
	}
	path := writeFile(t, "a: 1\n")
	s := New(WithFiles(path), WithLogger(textLogger(&logs, false)), WithMetricsHooks(m))
	a := s.Define("a", 0, "", Dynamic(), Check(checkBug))
	err := s.Init(t.Context())
	wantPanic(t, err, "read hook", "", "MetricsHooks.Read")
	wantValue(t, a, 1, SourceFile)

	armed.Store(true)
	if err := a.Override(t.Context(), 2, "admin"); err != nil {
		t.Fatalf("Override: %v", err)
	}
	syncSet(t, s)
	wantValue(t, a, 2, SourceOverride)
	wantPanic(t, a.Override(t.Context(), 13, "admin"), "check bug", "a", "admin") // and the Rejected hook panics
	r.wantPanics(t, "/metrics", "/metrics", "a/check", "/metrics")
	if panicked != 4 {
		t.Errorf("Panicked called %d times, want 4", panicked)
	}
	for _, want := range []string{
		`level=ERROR msg="midflight: metrics hook panicked" origin=MetricsHooks.Changed err="midflight: MetricsHooks.Changed: panic: changed hook" stack="goroutine `,
		`level=ERROR msg="midflight: metrics hook panicked" origin=MetricsHooks.Panicked err="midflight: MetricsHooks.Panicked: panic: panicked hook" stack="goroutine `,
		`level=ERROR msg="midflight: metrics hook panicked" origin=MetricsHooks.Rejected err="midflight: MetricsHooks.Rejected: panic: rejected hook" stack="goroutine `,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("no record %s in\n%s", want, logs.String())
		}
	}
	if strings.Contains(logs.String(), "read hook") {
		t.Errorf("the panic of Init, which returns it, is logged:\n%s", logs.String())
	}
}

// TestPanicsPastErrorCap checks that every panic of a read is reported to
// Panicked and logged by the updaters with its stack. This includes the
// panics past maxErrors, which Init and Reload only count in their error.
func TestPanicsPastErrorCap(t *testing.T) {
	t.Parallel()
	const n = maxErrors + 2
	var logs syncBuffer
	var r recorder
	path := writeFile(t, strings.ReplaceAll(manyUnknownKeys(n), ": 1", ": 13"))
	s := New(WithFiles(path), WithLogger(textLogger(&logs, false)), WithMetricsHooks(r.metrics()))
	for i := range n {
		s.Define(fmt.Sprintf("k%d", i), 0, "", Dynamic(), Check(checkBug))
	}
	err := s.Init(t.Context())
	wantError(t, err, "midflight: and 2 more errors")
	if got := len(r.panics); got != n {
		t.Errorf("Init: %d panics reported, want %d", got, n)
	}
	replaceFile(t, path, manyUnknownKeys(n))
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	replaceFile(t, path, strings.ReplaceAll(manyUnknownKeys(n), ": 1", ": 13"))
	_, err = s.reloadAs(t.Context(), TriggerSignal)
	s.logReloadFailure("signal", err)
	if got := len(r.panics); got != 2*n {
		t.Errorf("Init and a reload: %d panics reported, want %d", got, 2*n)
	}
	if got := strings.Count(logs.String(), `stack="goroutine `); got != n {
		t.Errorf("reload: %d panics logged with their stack, want %d", got, n)
	}
}

// TestMetricsQueueDepth checks MetricsHooks.QueueDepth:
//   - it follows the number of updates waiting to be delivered, including
//     the run being delivered: it rises while updates wait for a slow
//     observer, falls as they are delivered (those that waited, together)
//     and ends at 0;
//   - it is called with no lock of the Set held, so it may read the Set and
//     make an update, whose depth it then reports;
//   - its panic is logged and reported to Panicked, also during Init, which
//     does not return it.
func TestMetricsQueueDepth(t *testing.T) {
	t.Parallel()
	t.Run("depths", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var r recorder
			m := r.metrics()
			record := m.QueueDepth
			var s *Set
			var b *Var[int]
			updated := false // the hook made its update; its calls never overlap
			m.QueueDepth = func(n int) {
				for name, mu := range map[string]interface {
					TryLock() bool
					Unlock()
				}{"updateMu": s.updateMu, "mu": &s.mu, "queueMu": &s.queueMu} {
					// Another goroutine of the Set may hold the lock for a
					// moment, so count it as held by the caller only if it
					// stays held while this goroutine yields.
					held := true
					for range 1000 {
						if mu.TryLock() {
							mu.Unlock()
							held = false
							break
						}
						runtime.Gosched()
					}
					if held {
						t.Errorf("QueueDepth(%d) called with %s held", n, name)
					}
				}
				_ = s.Status()
				record(n)
				if n == 3 && !updated { // while the observer holds the goroutine of the Set
					updated = true
					if err := b.Override(context.Background(), 7, "hook"); err != nil {
						t.Error(err)
					}
				}
			}
			s = New(WithLogger(discard), WithMetricsHooks(m))
			a := s.Define("a", 0, "", Dynamic())
			b = s.Define("b", 0, "", Dynamic())
			if err := s.Init(t.Context()); err != nil {
				t.Fatal(err)
			}
			entered, release := make(chan struct{}), make(chan struct{})
			var got []int
			a.Observe(context.Background(), func(c Change[int]) {
				got = append(got, c.Value)
				if c.Value == 1 {
					close(entered)
					<-release
				}
			})
			for v := 1; v <= 5; v++ {
				if err := a.Override(t.Context(), v, "admin"); err != nil {
					t.Fatal(err)
				}
				if v == 1 {
					<-entered // the observer holds the goroutine of the Set
				}
			}
			close(release)
			synctest.Wait() // delivered, and the goroutine exited
			// 1 to 3 for a=1 to 3, 4 for the update of the hook, 5 and 6
			// for a=4 and 5, then 5 once a=1 is delivered, and 0 once the 5
			// updates that waited are delivered together.
			r.mu.Lock()
			defer r.mu.Unlock()
			if want := []int{1, 2, 3, 4, 5, 6, 5, 0}; !slices.Equal(r.depths, want) {
				t.Errorf("QueueDepth got %v, want %v", r.depths, want)
			}
			if want := []int{0, 1, 5}; !slices.Equal(got, want) {
				t.Errorf("observer got %v, want %v", got, want)
			}
			wantValue(t, b, 7, SourceOverride)
		})
	})
	t.Run("panic", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var logs syncBuffer
			var r recorder
			m := r.metrics()
			m.QueueDepth = func(n int) {
				if n > 0 {
					panic("depth hook")
				}
			}
			path := writeFile(t, "a: 1\n")
			s := New(WithFiles(path), WithLogger(textLogger(&logs, false)), WithMetricsHooks(m))
			a := s.Define("a", 0, "", Dynamic())
			entered, release := make(chan struct{}), make(chan struct{})
			a.Observe(context.Background(), func(c Change[int]) {
				if c.Value == 1 {
					close(entered)
					<-release
				}
			})
			done := make(chan error, 1)
			go func() { done <- s.Init(t.Context()) }()
			<-entered
			synctest.Wait() // Init reported its notification, and waits for it
			close(release)
			if err := <-done; err != nil {
				t.Errorf("Init: %v", err)
			}
			synctest.Wait()
			wantValue(t, a, 1, SourceFile)
			r.wantPanics(t, "/metrics")
			want := `level=ERROR msg="midflight: metrics hook panicked" origin=MetricsHooks.QueueDepth err="midflight: MetricsHooks.QueueDepth: panic: depth hook" stack="goroutine `
			if n := strings.Count(logs.String(), want); n != 1 {
				t.Errorf("%d records %s, want 1, in\n%s", n, want, logs.String())
			}
		})
	})
}
