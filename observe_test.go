// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// TestObserve checks Var.Observe: a first call with the current value, one
// call per changed value, none for a change of source alone, none once
// stopped (stop may be called twice), and that observers see every value
// changed by the same update.
func TestObserve(t *testing.T) {
	t.Parallel()
	path := writeFile(t, "a: 1\nb: x\n")
	s := New(WithFiles(path), WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	b := s.Define("b", "", "", Dynamic())

	var got []int
	stop := a.Observe(context.Background(), func(c Change[int]) { got = append(got, c.Value) })
	if !slices.Equal(got, []int{0}) {
		t.Fatalf("initial call: got %v", got)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	a.Override(t.Context(), 1, "") // same value, other source: no call
	a.Override(t.Context(), 2, "")
	syncSet(t, s) // else the call with 2 may fold into the next one
	a.ClearOverride(t.Context(), "admin")
	if err := s.Reload(t.Context()); err != nil { // nothing changed
		t.Fatal(err)
	}
	syncSet(t, s)
	stop()
	stop()
	a.Override(t.Context(), 3, "")
	syncSet(t, s)
	if want := []int{0, 1, 2, 1}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	// Observers see every value changed by the same update.
	var seen []string
	b.Observe(context.Background(), func(c Change[string]) { seen = append(seen, c.Value+":"+a.String()) })
	replaceFile(t, path, "a: 5\nb: y\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	if want := []string{"x:3", "y:3"}; !slices.Equal(seen, want) {
		t.Errorf("seen %v, want %v", seen, want)
	}
	a.ClearOverride(t.Context(), "admin")
	syncSet(t, s)
	if want := []string{"x:3", "y:3"}; !slices.Equal(seen, want) {
		t.Errorf("seen %v, want %v", seen, want)
	}
}

// TestObserveSources checks the Change passed to an observer: each value
// with its source, origin and previous value, and Initial for the first
// call.
func TestObserveSources(t *testing.T) {
	t.Parallel()
	path := writeFile(t, "a: 1\n")
	s := New(WithFiles(path), WithLogger(discard))
	a := s.Define("a", 0, "", Between(0, 10), Dynamic())
	var got []Change[int]
	stop := a.Observe(context.Background(), func(c Change[int]) { got = append(got, c) })
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := a.Override(t.Context(), 2, "peer:b"); err != nil {
		t.Fatal(err)
	}
	// Each change gets its own call, not folded.
	syncSet(t, s)
	a.Override(t.Context(), 2, "peer:c") // same value: only the origin changes, no call
	if got := infoOf(s, "a").Origin; got != "peer:c" {
		t.Errorf("origin = %q, want peer:c", got)
	}
	wantError(t, a.Override(t.Context(), 11, "peer:b"), "midflight: a: 11 is not between 0 and 10")
	a.Override(t.Context(), 3, "admin")
	syncSet(t, s)
	if got, want := a.Info(), (Info{Key: "a", Value: 3, Text: "3", Source: SourceOverride, Origin: "admin", Dynamic: true}); got != want {
		t.Errorf("Info() = %+v, want %+v", got, want)
	}
	if err := patch(s, "a", "4", "peer:d"); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	wantError(t, patch(s, "a", "x", "peer:d"), "midflight: a: ")
	wantError(t, patch(s, "a", "11", "peer:d"), "midflight: a: 11 is not between 0 and 10")
	wantError(t, patch(s, "nope", "1", "peer:d"), `midflight: unknown key "nope"`)
	a.ClearOverride(t.Context(), "admin")
	syncSet(t, s)
	stop()
	a.Override(t.Context(), 5, "peer:e")
	syncSet(t, s)
	file := path + ":1:4"
	want := []Change[int]{
		{Value: 0, Source: SourceDefault, Initial: true},
		{Value: 1, Source: SourceFile, Origin: file, Previous: 0},
		{Value: 2, Source: SourceOverride, Origin: "peer:b", Previous: 1},
		{Value: 3, Source: SourceOverride, Origin: "admin", Previous: 2},
		{Value: 4, Source: SourceOverride, Origin: "peer:d", Previous: 3},
		{Value: 1, Source: SourceFile, Origin: file, Previous: 4},
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %v\nwant %v", got, want)
	}
}

// TestObserveProvenance checks that a change of source or origin alone
// (overriding with the current value, or clearing an override that hid the
// same value) calls no Var or Set observer, while Info follows it and
// OnOverride reports both operations.
func TestObserveProvenance(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	a := s.Define("a", 10, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var changes []Change[int]
	var ops opCalls
	values, batches := 0, 0
	a.Observe(context.Background(), func(c Change[int]) { changes = append(changes, c) })
	a.Observe(context.Background(), func(Change[int]) { values++ })
	s.Observe(context.Background(), func(*Snapshot) { batches++ })
	s.OnOverride(context.Background(), ops.record)
	if err := a.Override(t.Context(), 10, "admin"); err != nil {
		t.Fatal(err)
	}
	wantValue(t, a, 10, SourceOverride)
	if got := a.Info().Origin; got != "admin" {
		t.Errorf("origin %q, want admin", got)
	}
	if err := a.ClearOverride(t.Context(), "ops"); err != nil {
		t.Fatal(err)
	}
	wantValue(t, a, 10, SourceDefault)
	syncSet(t, s)
	if want := []Change[int]{{Value: 10, Source: SourceDefault, Initial: true}}; !slices.Equal(changes, want) {
		t.Errorf("Observe got %v\nwant %v", changes, want)
	}
	if values != 1 || batches != 1 {
		t.Errorf("the second observer called %d times and Set.Observe %d times, want only their first calls", values, batches)
	}
	ops.want(t, opCall{"admin", []OverrideOp{replace("a", "10")}}, opCall{"ops", []OverrideOp{clearOp("a")}})
}

// TestChangeFields pins the fields of Change: the value with its source
// and origin, the previous value and Initial. OnOverride reports override
// operations; they are not inferred from changes.
func TestChangeFields(t *testing.T) {
	t.Parallel()
	var got []string
	for f := range reflect.TypeFor[Change[int]]().Fields() {
		got = append(got, f.Name)
	}
	if want := []string{"Value", "Source", "Origin", "Previous", "Initial"}; !slices.Equal(got, want) {
		t.Errorf("fields %q, want %q", got, want)
	}
}

// TestObservePrevious checks that, when calls are folded, Previous is the
// value of the previous call, not the value replaced.
func TestObservePrevious(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var got [][2]int
	a.Observe(context.Background(), func(c Change[int]) {
		got = append(got, [2]int{c.Previous, c.Value})
		if c.Value == 1 {
			a.Override(context.Background(), 2, "") // folded into the next call
			a.Override(context.Background(), 3, "")
		}
	})
	a.Override(t.Context(), 1, "")
	syncSet(t, s)
	if want := [][2]int{{0, 0}, {0, 1}, {1, 3}}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// TestObserveConsistent checks that the origin passed with a value is an
// origin of that value while concurrent writers change both, including
// the origin alone, which calls no observer.
func TestObserveConsistent(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	a.Observe(context.Background(), func(c Change[int]) {
		calls.Add(1)
		v := strconv.Itoa(c.Value)
		if c.Value != 0 && c.Origin != v && c.Origin != "again:"+v {
			t.Errorf("value %d with origin %q", c.Value, c.Origin)
		}
	})
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Go(func() {
			for i := range 200 {
				v := w*1000 + i + 1
				a.Override(context.Background(), v, strconv.Itoa(v))
				a.Override(context.Background(), v, "again:"+strconv.Itoa(v))
			}
		})
	}
	wg.Wait()
	syncSet(t, s)
	if calls.Load() < 2 {
		t.Errorf("only %d calls", calls.Load())
	}
}

// TestObserveReentrant checks that an observer may update its own var or
// another and call Observe. Nested updates are delivered in order after
// the call returns, never within it.
func TestObserveReentrant(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	b := s.Define("b", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var got []int
	// An observer that changes its own var.
	depth := 0
	a.Observe(context.Background(), func(c Change[int]) {
		depth++
		defer func() { depth-- }()
		if depth > 1 {
			t.Errorf("nested call with %d", c.Value)
		}
		got = append(got, c.Value)
		if c.Value > 0 && c.Value < 3 {
			a.Override(context.Background(), c.Value+1, "")
		}
		b.Override(context.Background(), c.Value*10, "") // and another var
	})
	var bs []int
	b.Observe(context.Background(), func(c Change[int]) {
		bs = append(bs, c.Value)
		b.Observe(context.Background(), func(Change[int]) {}) // Observe within an observer
	})
	a.Override(t.Context(), 1, "")
	syncSet(t, s)
	if want := []int{0, 1, 2, 3}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	// b is already 20 when the update that set it to 10 is delivered, so
	// its observer gets 20, then nothing for the update to 20.
	if want := []int{0, 20, 30}; !slices.Equal(bs, want) {
		t.Errorf("b got %v, want %v", bs, want)
	}
}

// TestObserveConcurrent checks that an observer is never called
// concurrently, never sees a value older than one it saw, and sees the
// last value.
func TestObserveConcurrent(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var (
		running atomic.Int32
		last    int
		maxSeen = map[int]int{} // by writer
		calls   int
	)
	a.Observe(context.Background(), func(c Change[int]) {
		if running.Add(1) != 1 {
			t.Error("concurrent call")
		}
		defer running.Add(-1)
		// Each writer overrides increasing values, so they must be seen in
		// order.
		w := c.Value / 1000
		if c.Value < maxSeen[w] {
			t.Errorf("value %d after %d", c.Value, maxSeen[w])
		}
		maxSeen[w] = c.Value
		last = c.Value
		calls++
	})
	const writers, n = 8, 200
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for i := range n {
				a.Override(context.Background(), w*1000+i+1, "")
			}
		})
	}
	wg.Wait()
	syncSet(t, s)
	if final := a.Load(); last != final {
		t.Errorf("last value seen %d, want the final value %d", last, final)
	}
	if calls < 2 {
		t.Errorf("only %d calls", calls)
	}
}

// TestObserveStopWithin checks that an observer that stops itself gets no
// call for the update it makes afterwards.
func TestObserveStopWithin(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var got []int
	var stop func()
	stop = a.Observe(context.Background(), func(c Change[int]) {
		got = append(got, c.Value)
		if c.Value == 1 {
			stop()
			a.Override(context.Background(), 2, "") // stopped: not delivered
		}
	})
	a.Override(t.Context(), 1, "")
	syncSet(t, s)
	if want := []int{0, 1}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// TestConcurrentLoadReload runs reads, reloads, overrides, clears and
// Observe and stop calls concurrently, for the race detector.
func TestConcurrentLoadReload(t *testing.T) {
	t.Parallel()
	path := writeFile(t, "a: 1\n")
	s := New(WithFiles(path), WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var readers, wg sync.WaitGroup
	done := make(chan struct{})
	for range 4 {
		readers.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				if v := a.Load(); v < 0 {
					t.Error(v)
				}
				for range s.All() {
				}
			}
		})
	}
	for i := range 50 {
		wg.Go(func() {
			if err := s.Reload(t.Context()); err != nil {
				t.Error(err)
			}
			a.Override(context.Background(), i, "")
			clearKey(s, "a", "admin")
		})
	}
	for i := range 50 {
		wg.Go(func() {
			stop := a.Observe(context.Background(), func(Change[int]) {})
			if i%2 == 0 {
				stop()
			}
		})
	}
	wg.Wait()
	close(done)
	readers.Wait()
}

// TestSetObserve checks Set.Observe without vars. It makes a first call
// with the current Snapshot before it returns, then one call per update
// that changes a value, with that update's Snapshot. Updates that change
// nothing or the origin alone make no call, nor any update once stopped.
func TestSetObserve(t *testing.T) {
	t.Parallel()
	path := writeFile(t, "db: {host: a, port: 1}\nx: 1\n")
	s := New(WithFiles(path), WithLogger(discard))
	host := s.Define("db.host", "", "", Dynamic())
	port := s.Define("db.port", 0, "", Dynamic())
	x := s.Define("x", 0, "", Dynamic())
	var got []string
	var first *Snapshot
	stop := s.Observe(context.Background(), func(snap *Snapshot) {
		if first == nil {
			first = snap
		}
		got = append(got, fmt.Sprintf("%s:%d x=%d", host.In(snap), port.In(snap), x.In(snap)))
	})
	if first == nil || first != s.Snapshot() {
		t.Fatalf("first call with %p, want the current Snapshot %p, before Observe returns", first, s.Snapshot())
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	replaceFile(t, path, "db: {host: b, port: 2}\nx: 1\n")
	if err := s.Reload(t.Context()); err != nil { // host and port together: one call
		t.Fatal(err)
	}
	syncSet(t, s)
	if err := s.Reload(t.Context()); err != nil { // no change: no call
		t.Fatal(err)
	}
	x.Override(t.Context(), 5, "")
	x.Override(t.Context(), 5, "admin") // the origin alone: no call
	syncSet(t, s)
	stop()
	x.Override(t.Context(), 6, "")
	syncSet(t, s)
	want := []string{":0 x=0", "a:1 x=1", "b:2 x=1", "b:2 x=5"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestSetObserveLaterVars checks that Set.Observe without vars also
// watches the vars defined after the call, whether their slots are in the
// chunk of the Snapshot that its previous call held in part (one var
// before) or in a new chunk (a full chunk before). Before, the changes of
// such a var made no call until a var defined before Observe changed.
func TestSetObserveLaterVars(t *testing.T) {
	t.Parallel()
	for _, before := range []int{1, chunkSize} {
		t.Run(fmt.Sprint(before), func(t *testing.T) {
			t.Parallel()
			s := New(WithEnvPrefix("T"), WithLookupEnv(mapEnv(map[string]string{"T_B": "3"})), WithLogger(discard))
			for i := range before {
				s.Define(fmt.Sprintf("a%d", i), 1, "")
			}
			var b *Var[int]
			var got []int
			s.Observe(t.Context(), func(snap *Snapshot) {
				if b == nil { // the first call, before b is defined
					got = append(got, 0)
					return
				}
				got = append(got, b.In(snap))
			})
			b = s.Define("b", 2, "", Dynamic())
			s.Define("c", 4, "", Dynamic()) // keeps its default
			if err := s.Init(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := b.Override(t.Context(), 5, "admin"); err != nil {
				t.Fatal(err)
			}
			syncSet(t, s)
			if want := []int{0, 3, 5}; !slices.Equal(got, want) {
				t.Errorf("got %v, want %v", got, want)
			}
		})
	}
}

// TestSetObserveVars checks Set.Observe given vars and groups: fn is called
// once per update that changes one of the vars or a field of the groups,
// with that update's Snapshot, and not for other vars.
func TestSetObserveVars(t *testing.T) {
	t.Parallel()
	path := writeFile(t, "db: {host: a, port: 1}\npool: {min: 1, max: 2}\nx: 1\n")
	s := New(WithFiles(path), WithLogger(discard))
	host := s.Define("db.host", "", "", Dynamic())
	port := s.Define("db.port", 0, "", Dynamic())
	x := s.Define("x", 0, "", Dynamic())
	def := limitsCfg{}
	pool := s.Bind("pool", &def, Field(&def.Min, "", Dynamic()), Field(&def.Max, "", Dynamic()), Skip(&def.Password))
	text := func(snap *Snapshot) string {
		p := pool.In(snap)
		return fmt.Sprintf("%s:%d %d-%d x=%d", host.In(snap), port.In(snap), p.Min, p.Max, x.In(snap))
	}
	var db, groups, both []string
	s.Observe(context.Background(), func(snap *Snapshot) { db = append(db, text(snap)) }, host, port)
	s.Observe(context.Background(), func(snap *Snapshot) { groups = append(groups, text(snap)) }, pool)
	s.Observe(context.Background(), func(snap *Snapshot) { both = append(both, text(snap)) }, x, pool, x)
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	x.Override(t.Context(), 5, "")
	syncSet(t, s) // each update gets its own calls
	host.Override(t.Context(), "b", "")
	syncSet(t, s)
	pool.Var(&def.Min).Override(t.Context(), 0, "")
	syncSet(t, s)
	// The port and the group together: one call each.
	replaceFile(t, path, "db: {host: a, port: 2}\npool: {min: 1, max: 3}\nx: 1\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	for _, tt := range []struct {
		name      string
		got, want []string
	}{
		{"host and port", db, []string{":0 0-0 x=0", "a:1 1-2 x=1", "b:1 1-2 x=5", "b:2 0-3 x=5"}},
		{"group", groups, []string{":0 0-0 x=0", "a:1 1-2 x=1", "b:1 0-2 x=5", "b:2 0-3 x=5"}},
		{"x and group", both, []string{":0 0-0 x=0", "a:1 1-2 x=1", "a:1 1-2 x=5", "b:1 0-2 x=5", "b:2 0-3 x=5"}},
	} {
		if !slices.Equal(tt.got, tt.want) {
			t.Errorf("%s: got %q, want %q", tt.name, tt.got, tt.want)
		}
	}
}

// TestSetObserveFolds checks that the updates made while fn runs, by fn or
// by other goroutines, give one more call with the latest Snapshot.
func TestSetObserveFolds(t *testing.T) {
	t.Parallel()
	newSet := func(t *testing.T) (*Set, *Var[int], *Var[int]) {
		s := New(WithLogger(discard))
		a := s.Define("a", 0, "", Dynamic())
		b := s.Define("b", 0, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		return s, a, b
	}

	t.Run("re-entry", func(t *testing.T) {
		t.Parallel()
		s, a, b := newSet(t)
		var got [][2]int
		s.Observe(context.Background(), func(snap *Snapshot) {
			got = append(got, [2]int{a.In(snap), b.In(snap)})
			if a.In(snap) == 1 {
				a.Override(context.Background(), 2, "")
				b.Override(context.Background(), 2, "")
			}
		}, a, b)
		a.Override(t.Context(), 1, "")
		syncSet(t, s)
		if want := [][2]int{{0, 0}, {1, 0}, {2, 2}}; !slices.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})

	t.Run("busy", func(t *testing.T) {
		t.Parallel()
		s, a, b := newSet(t)
		entered, release := make(chan struct{}), make(chan struct{})
		var got [][2]int // read once the writers are done
		s.Observe(context.Background(), func(snap *Snapshot) {
			got = append(got, [2]int{a.In(snap), b.In(snap)})
			if a.In(snap) == 1 {
				close(entered)
				<-release
			}
		})
		done := make(chan struct{})
		go func() {
			defer close(done)
			a.Override(context.Background(), 1, "")
		}()
		<-entered
		a.Override(t.Context(), 2, "") // fn is busy: these return at once
		b.Override(t.Context(), 3, "")
		a.Override(t.Context(), 4, "")
		close(release)
		<-done
		syncSet(t, s)
		if want := [][2]int{{0, 0}, {1, 0}, {4, 3}}; !slices.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})
}

// TestSetObserveConsistent checks, under concurrent updates, that each
// call of a Set observer gets all the values of an update or none, never
// older than those of its previous call.
func TestSetObserveConsistent(t *testing.T) {
	t.Parallel()
	path := writeFile(t, "a: 0\nb: 0\n")
	s := New(WithFiles(path), WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	b := s.Define("b", 0, "", Dynamic())
	c := s.Define("c", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	const n = 50
	var lastA, lastC int // guarded by the observer, which makes one call at a time
	s.Observe(context.Background(), func(snap *Snapshot) {
		va, vb, vc := a.In(snap), b.In(snap), c.In(snap)
		if va != vb || va < lastA || vc < lastC {
			t.Errorf("call with a=%d b=%d c=%d after a=%d c=%d", va, vb, vc, lastA, lastC)
		}
		lastA, lastC = va, vc
	}, a, b, c)
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 1; i <= n; i++ {
			replaceFile(t, path, fmt.Sprintf("a: %d\nb: %d\n", i, i))
			if err := s.Reload(t.Context()); err != nil {
				t.Error(err)
			}
		}
	})
	wg.Go(func() {
		for i := 1; i <= n; i++ {
			if err := c.Override(context.Background(), i, ""); err != nil {
				t.Error(err)
			}
		}
	})
	wg.Wait()
	syncSet(t, s)
	if lastA != n || lastC != n {
		t.Errorf("last call with a=%d c=%d, want %d", lastA, lastC, n)
	}
}

// TestSetObserveMisuse checks that Set.Observe panics on misuse before it
// looks at the context, and that a done context makes no call and
// registers nothing.
func TestSetObserveMisuse(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	other := New()
	b := other.Define("b", 0, "")
	type oneCfg struct{ N int }
	def := oneCfg{}
	g := other.Bind("g", &def, Field(&def.N, ""))
	fn := func(*Snapshot) {}
	ctx := context.Background()
	const nilVar = "midflight: Set.Observe called with a nil var or group"
	const otherSet = "midflight: Set.Observe called with a var or group of another Set"
	wantPanicMsg(t, "midflight: Set.Observe called with a nil function", func() { s.Observe(ctx, nil, a) })
	var nilCtx context.Context
	wantPanicMsg(t, "midflight: Set.Observe called with a nil Context", func() { s.Observe(nilCtx, fn) })
	wantPanicMsg(t, nilVar, func() { s.Observe(ctx, fn, a, nil) })
	wantPanicMsg(t, nilVar, func() { s.Observe(ctx, fn, (*Var[int])(nil)) })
	wantPanicMsg(t, nilVar, func() { s.Observe(ctx, fn, (*Group[oneCfg])(nil)) })
	wantPanicMsg(t, otherSet, func() { s.Observe(ctx, fn, a, b) })
	wantPanicMsg(t, otherSet, func() { s.Observe(ctx, fn, g) })
	done, cancel := context.WithCancel(ctx)
	cancel()
	wantPanicMsg(t, otherSet, func() { s.Observe(done, fn, b) })
	called := false
	s.Observe(done, func(*Snapshot) { called = true }, a)()
	s.mu.Lock()
	defer s.mu.Unlock()
	if called || len(s.observers) != 0 {
		t.Errorf("with a done context: called %v, %d observers", called, len(s.observers))
	}
}

// TestObserveFirstCallPanic checks that an observer whose first call
// panics is removed, as its stop function is never returned.
func TestObserveFirstCallPanic(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	calls, batches := 0, 0
	func() {
		defer func() { recover() }()
		a.Observe(context.Background(), func(Change[int]) { calls++; panic("first call") })
	}()
	func() {
		defer func() { recover() }()
		s.Observe(context.Background(), func(*Snapshot) { batches++; panic("first call") })
	}()
	a.Override(t.Context(), 1, "")
	a.Override(t.Context(), 2, "")
	syncSet(t, s)
	s.mu.Lock()
	defer s.mu.Unlock()
	if calls != 1 || batches != 1 || len(a.obs) != 0 || len(s.observers) != 0 {
		t.Errorf("%d calls, %d batches, %d var observers and %d Set observers left", calls, batches, len(a.obs), len(s.observers))
	}
}

// TestObservePendingCallPanic checks that an observer is removed, and the
// panic goes on to the caller of Observe, when the call that Observe makes
// after the first one panics: the call with a value delivered while the
// first call ran. Before, only a panic of the first call removed it; one
// of the later call left it registered and marked as starting, so that it
// was never called again.
func TestObservePendingCallPanic(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	// update makes an update that is delivered while the first call runs,
	// so that Observe calls the observer again before it returns.
	update := func(v int) {
		if err := a.Override(t.Context(), v, ""); err != nil {
			t.Error(err)
		}
		if err := s.Sync(t.Context()); err != nil {
			t.Error(err)
		}
	}
	var calls, batches []int
	wantPanicMsg(t, "pending call", func() {
		a.Observe(context.Background(), func(c Change[int]) {
			calls = append(calls, c.Value)
			if c.Initial {
				update(1)
				return
			}
			panic("pending call")
		})
	})
	wantPanicMsg(t, "pending call", func() {
		s.Observe(context.Background(), func(snap *Snapshot) {
			if batches = append(batches, a.In(snap)); len(batches) == 1 {
				update(2)
				return
			}
			panic("pending call")
		})
	})
	if err := a.Override(t.Context(), 3, ""); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	s.mu.Lock()
	left := len(a.obs) + len(s.observers)
	s.mu.Unlock()
	if !slices.Equal(calls, []int{0, 1}) || !slices.Equal(batches, []int{1, 2}) || left != 0 {
		t.Errorf("calls %v and batches %v, want [0 1] and [1 2]; %d observers left", calls, batches, left)
	}
}

// TestSetObserveNoVars checks that Set.Observe makes its first call on a
// Set without vars too.
func TestSetObserveNoVars(t *testing.T) {
	t.Parallel()
	var calls []*Snapshot
	New().Observe(context.Background(), func(snap *Snapshot) { calls = append(calls, snap) })
	if len(calls) != 1 || calls[0] == nil {
		t.Errorf("calls %v, want one with a Snapshot", calls)
	}
}

// TestObserveIgnoresMoves checks that a value moving within its file calls
// no observer, like any change of origin alone, while its origin follows.
func TestObserveIgnoresMoves(t *testing.T) {
	t.Parallel()
	path := writeFile(t, "a: 1\n")
	s := New(WithFiles(path), WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	calls := 0
	a.Observe(context.Background(), func(Change[int]) { calls++ })
	replaceFile(t, path, "# moved\n\na: 1\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	if calls != 1 || a.Info().Origin != path+":3:4" {
		t.Errorf("%d calls, origin %s", calls, a.Info().Origin)
	}
}

// TestObserveContext checks that an observer stops when its context is
// done, and that a done context makes no call.
func TestObserveContext(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := New(WithLogger(discard))
		a := s.Define("a", 0, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		var got []int
		batches := 0
		a.Observe(ctx, func(c Change[int]) { got = append(got, c.Value) })
		s.Observe(ctx, func(*Snapshot) { batches++ })
		a.Override(t.Context(), 1, "")
		synctest.Wait() // delivered
		cancel()
		synctest.Wait() // the observers stop on the context.AfterFunc goroutine
		a.Override(t.Context(), 2, "")
		synctest.Wait()
		if !slices.Equal(got, []int{0, 1}) || batches != 2 {
			t.Errorf("got %v and %d batches, want [0 1] and 2", got, batches)
		}
		called := false
		stop := a.Observe(ctx, func(Change[int]) { called = true })
		stop()
		if called {
			t.Error("observer called with a done context")
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if len(a.obs) != 0 || len(s.observers) != 0 {
			t.Errorf("%d var observers and %d Set observers left", len(a.obs), len(s.observers))
		}
	})
}

// TestObserverPanic checks that any observer panic after Init is logged
// once, with the stack of the delivery goroutine. It keeps the values
// applied and the update successful, and does not keep the change from
// other observers. The observer stays registered and Status stays OK.
func TestObserverPanic(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	path := writeFile(t, "a: 1\nb: 1\ng: {x: 1}\n")
	s := New(WithFiles(path), WithLogger(textLogger(&logs, false)))
	a := s.Define("a", 0, "", Dynamic())
	b := s.Define("b", 0, "", Dynamic())
	type xCfg struct{ X int }
	def := xCfg{}
	g := s.Bind("g", &def, Field(&def.X, "", Dynamic()))
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var as, bs, gs []int
	var changes, batches int
	a.Observe(context.Background(), func(c Change[int]) {
		as = append(as, c.Value)
		if c.Value == 2 {
			panic("observer")
		}
	})
	a.Observe(context.Background(), func(c Change[int]) { as = append(as, -c.Value) })
	a.Observe(context.Background(), func(c Change[int]) {
		switch changes++; c.Value {
		case 2:
			panic("change observer")
		case 3:
			panic("admin observer")
		}
	})
	b.Observe(context.Background(), func(c Change[int]) { bs = append(bs, c.Value) })
	s.Observe(context.Background(), func(*Snapshot) {
		if batches++; batches == 2 {
			panic("set observer")
		}
	})
	g.Observe(context.Background(), func(c xCfg) {
		if gs = append(gs, c.X); c.X == 2 {
			panic("group observer")
		}
	})
	replaceFile(t, path, "a: 2\nb: 2\ng: {x: 2}\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	syncSet(t, s)
	wantValue(t, a, 2, SourceFile)
	wantValue(t, b, 2, SourceFile)
	if st := s.Status(); !st.OK() {
		t.Errorf("status %+v", st)
	}
	if err := a.Override(t.Context(), 3, "admin"); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	if err := g.Var(&def.X).Override(t.Context(), 3, "admin"); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	if want := []int{1, -1, 2, -2, 3, -3}; !slices.Equal(as, want) {
		t.Errorf("a observers got %v, want %v", as, want)
	}
	if want := []int{1, 2}; !slices.Equal(bs, want) {
		t.Errorf("b observer got %v, want %v", bs, want)
	}
	if want := []int{1, 2, 3}; !slices.Equal(gs, want) || changes != 3 || batches != 4 {
		t.Errorf("group observer got %v, want %v; %d changes, %d batches", gs, want, changes, batches)
	}
	out := logs.String()
	if n := strings.Count(out, `level=ERROR msg="midflight: observer panicked, values applied"`); n != 5 {
		t.Errorf("%d records of panics, want 5:\n%s", n, out)
	}
	var admin []string
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, `level=ERROR msg="midflight: observer panicked, values applied" key=a origin=admin `) {
			admin = append(admin, line)
		}
	}
	if len(admin) != 1 {
		t.Fatalf("%d records of the panic of the override, want 1:\n%s", len(admin), out)
	}
	if !strings.Contains(admin[0], `panic: admin observer`) || !strings.Contains(admin[0], `midflight.(*Set).drain`) {
		t.Errorf("the record of the panic does not have its stack on the goroutine of the Set:\n%s", admin[0])
	}
}

// TestObserverPanicFailsInit checks that an observer panic during Init
// makes Init fail with the values applied, and that an override staged
// before Init calls no observer.
func TestObserverPanicFailsInit(t *testing.T) {
	t.Parallel()
	var r recorder
	path := writeFile(t, "a: 1\nb: 1\n")
	s := New(WithFiles(path), WithLogger(discard), WithMetricsHooks(r.metrics()))
	a := s.Define("a", 0, "", Dynamic())
	b := s.Define("b", 0, "", Dynamic())
	var bs []int
	a.Observe(context.Background(), func(c Change[int]) {
		if c.Value != 0 {
			panic("observer bug")
		}
	})
	b.Observe(context.Background(), func(c Change[int]) { bs = append(bs, c.Value) })
	if err := a.Override(t.Context(), 5, "early"); err != nil {
		t.Fatal(err)
	}
	wantValue(t, a, 0, SourceDefault)
	if err := a.ClearOverride(t.Context(), "early"); err != nil {
		t.Fatal(err)
	}
	err := s.Init(t.Context())
	wantPanic(t, err, "observer bug", "a", path+":1:4")
	wantValue(t, a, 1, SourceFile)
	if want := []int{0, 1}; !slices.Equal(bs, want) {
		t.Errorf("b observer got %v, want %v", bs, want)
	}
	if st := s.Status(); !st.Loaded {
		t.Errorf("status %+v", st)
	}
	if got := r.triggers(); !slices.Equal(got, []string{"init"}) {
		t.Errorf("reads %q", got)
	}
}

// TestInitWaitsForObservers checks that the first successful Init waits
// for the delivery of its changes and returns their observers' panics, but
// does not wait for later updates. An Observe whose first call is running
// makes the call with Init's values on its own goroutine afterwards, which
// Init does not wait for, even if the first call runs Init. An observer
// stopped while Init waits is not called.
func TestInitWaitsForObservers(t *testing.T) {
	t.Parallel()
	// load runs Init on another goroutine and returns its error after
	// unblock returns. It fails the test if Init returned before.
	load := func(t *testing.T, s *Set, unblock func()) error {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- s.Init(t.Context()) }()
		synctest.Wait()
		select {
		case err := <-done:
			t.Errorf("Init returned %v without waiting for the observer", err)
			unblock()
			return err
		default:
		}
		unblock()
		return <-done
	}
	t.Run("delivery", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var logs syncBuffer
			s := New(WithLogger(textLogger(&logs, false)))
			a := s.Define("a", 0, "")
			if err := a.Override(t.Context(), 1, "early"); err != nil {
				t.Fatal(err)
			}
			release := make(chan struct{})
			a.Observe(context.Background(), func(c Change[int]) {
				if c.Value == 1 {
					<-release
					panic("observer bug")
				}
			})
			err := load(t, s, func() { close(release) })
			wantPanic(t, err, "observer bug", "a", "early")
			wantValue(t, a, 1, SourceOverride)
			if strings.Contains(logs.String(), "panicked") {
				t.Errorf("the panic returned by Init is logged:\n%s", logs.String())
			}
		})
	})
	t.Run("Observe in progress", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			s := New(WithLogger(discard))
			a := s.Define("a", 0, "")
			if err := a.Override(t.Context(), 1, "early"); err != nil {
				t.Fatal(err)
			}
			release := make(chan struct{})
			var got []int
			go a.Observe(context.Background(), func(c Change[int]) {
				if got = append(got, c.Value); c.Value == 0 {
					<-release
				}
			})
			var batches []int
			go s.Observe(context.Background(), func(snap *Snapshot) {
				if batches = append(batches, a.In(snap)); a.In(snap) == 0 {
					<-release
				}
			}, a)
			synctest.Wait()
			if err := s.Init(t.Context()); err != nil { // the first calls still wait
				t.Errorf("Init: %v", err)
			}
			close(release)
			synctest.Wait()
			if !slices.Equal(got, []int{0, 1}) || !slices.Equal(batches, []int{0, 1}) {
				t.Errorf("observers got %v and %v, want [0 1] each", got, batches)
			}
		})
	})
	t.Run("Init in the first call", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			s := New(WithLogger(discard))
			a := s.Define("a", 0, "")
			if err := a.Override(t.Context(), 1, "early"); err != nil {
				t.Fatal(err)
			}
			var got []int
			var loadErr error
			a.Observe(context.Background(), func(c Change[int]) {
				if got = append(got, c.Value); c.Value == 0 {
					loadErr = s.Init(t.Context())
				}
			})
			if loadErr != nil {
				t.Errorf("Init: %v", loadErr)
			}
			if want := []int{0, 1}; !slices.Equal(got, want) {
				t.Errorf("observer got %v, want %v", got, want)
			}
		})
	})
	t.Run("stopped", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			s := New(WithLogger(discard))
			a := s.Define("a", 0, "")
			if err := a.Override(t.Context(), 1, "early"); err != nil {
				t.Fatal(err)
			}
			release := make(chan struct{})
			a.Observe(context.Background(), func(c Change[int]) {
				if c.Value == 1 {
					<-release
				}
			})
			var got []int
			stop := a.Observe(context.Background(), func(c Change[int]) { got = append(got, c.Value) })
			if err := load(t, s, func() { stop(); close(release) }); err != nil {
				t.Errorf("Init: %v", err)
			}
			if want := []int{0}; !slices.Equal(got, want) {
				t.Errorf("observer stopped while Init waits got %v, want %v", got, want)
			}
		})
	})
	t.Run("later updates", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			s := New(WithLogger(discard))
			a := s.Define("a", 0, "", Dynamic())
			if err := a.Override(t.Context(), 1, "early"); err != nil {
				t.Fatal(err)
			}
			release := make(chan struct{})
			var got []int
			a.Observe(context.Background(), func(c Change[int]) {
				got = append(got, c.Value)
				switch c.Value {
				case 1:
					a.Override(context.Background(), 2, "admin") // delivered after Init's
				case 2:
					<-release
				}
			})
			if err := s.Init(t.Context()); err != nil { // does not wait for the update to 2
				t.Errorf("Init: %v", err)
			}
			close(release)
			syncSet(t, s)
			if want := []int{0, 1, 2}; !slices.Equal(got, want) {
				t.Errorf("observer got %v, want %v", got, want)
			}
		})
	})
}

// TestStopConcurrent checks that a stop called from another goroutine
// while the observer runs prevents all later calls.
func TestStopConcurrent(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	var got []int
	stop := a.Observe(context.Background(), func(c Change[int]) {
		mu.Lock()
		got = append(got, c.Value)
		mu.Unlock()
		if c.Value == 1 {
			close(entered)
			<-release
		}
	})
	go a.Override(t.Context(), 1, "")
	<-entered
	stop() // while fn runs, from another goroutine
	a.Override(t.Context(), 2, "")
	close(release)
	a.Override(t.Context(), 3, "")
	syncSet(t, s)
	mu.Lock()
	defer mu.Unlock()
	if want := []int{0, 1}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// TestObserverReloads checks that an observer may call Reload without a
// deadlock.
func TestObserverReloads(t *testing.T) {
	t.Parallel()
	path := writeFile(t, "a: 1\n")
	s := New(WithFiles(path), WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var reloadErr error
	a.Observe(context.Background(), func(c Change[int]) {
		if c.Value == 2 {
			reloadErr = s.Reload(t.Context())
		}
	})
	replaceFile(t, path, "a: 2\n")
	done := make(chan error)
	go func() { done <- s.Reload(t.Context()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("deadlock")
	}
	syncSet(t, s)
	if reloadErr != nil {
		t.Fatal(reloadErr)
	}
	wantValue(t, a, 2, SourceFile)
}
