// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// TestSync checks that Sync returns at once when nothing waits for
// delivery, otherwise waits for a slow observer, returns its context's
// error when that is done first (at once if it is done when Sync is
// called, as Sync takes the lock of the updates), and covers updates that
// other goroutines made before the call.
func TestSync(t *testing.T) {
	t.Parallel()
	t.Run("nothing queued", func(t *testing.T) {
		t.Parallel()
		s := New(WithLogger(discard))
		a := s.Define("a", 0, "", Dynamic())
		if err := s.Sync(t.Context()); err != nil {
			t.Errorf("Sync on a new Set: %v", err)
		}
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := a.Override(t.Context(), 1, "admin"); err != nil {
			t.Fatal(err)
		}
		syncSet(t, s)
		if err := s.Sync(t.Context()); err != nil {
			t.Errorf("Sync once delivered: %v", err)
		}
		done, cancel := context.WithCancel(context.Background())
		cancel()
		if err := s.Sync(done); err != context.Canceled {
			t.Errorf("Sync with a done context: %v, want %v", err, context.Canceled)
		}
		s.queueMu.Lock()
		defer s.queueMu.Unlock()
		if s.progress != nil {
			t.Error("a channel is left for Sync")
		}
	})
	t.Run("slow observer", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			s := New(WithLogger(discard))
			a := s.Define("a", 0, "", Dynamic())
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
			if err := a.Override(t.Context(), 1, "admin"); err != nil { // returns while the observer runs
				t.Fatal(err)
			}
			<-entered
			if err := a.Override(t.Context(), 2, "admin"); err != nil {
				t.Fatal(err)
			}
			synced := make(chan error, 1)
			go func() { synced <- s.Sync(context.Background()) }()
			synctest.Wait()
			select {
			case err := <-synced:
				t.Fatalf("Sync returned %v while the observer runs", err)
			default:
			}
			close(release)
			if err := <-synced; err != nil {
				t.Errorf("Sync: %v", err)
			}
			if want := []int{0, 1, 2}; !slices.Equal(got, want) {
				t.Errorf("observer got %v, want %v", got, want)
			}
		})
	})
	t.Run("context done", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			s := New(WithLogger(discard))
			a := s.Define("a", 0, "", Dynamic())
			if err := s.Init(t.Context()); err != nil {
				t.Fatal(err)
			}
			release := make(chan struct{})
			a.Observe(context.Background(), func(c Change[int]) {
				if c.Value == 1 {
					<-release
				}
			})
			if err := a.Override(t.Context(), 1, "admin"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			start := time.Now()
			if err := s.Sync(ctx); err != context.DeadlineExceeded || time.Since(start) != time.Second {
				t.Errorf("Sync returned %v after %v, want %v after 1s", err, time.Since(start), context.DeadlineExceeded)
			}
			close(release)
			if err := s.Sync(context.Background()); err != nil {
				t.Errorf("Sync: %v", err)
			}
		})
	})
	t.Run("concurrent writers", func(t *testing.T) {
		t.Parallel()
		s := New(WithLogger(discard))
		a := s.Define("a", 0, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		type delivered struct {
			origin string
			op     OverrideOp
		}
		ops := map[delivered]bool{}
		s.OnOverride(context.Background(), func(origin string, list []OverrideOp) {
			mu.Lock()
			defer mu.Unlock()
			ops[delivered{origin, list[0]}] = true
		})
		var wg sync.WaitGroup
		for w := range 8 {
			wg.Go(func() {
				for i := range 50 {
					op := delivered{strconv.Itoa(w), OverrideOp{Key: "a", Text: strconv.Itoa(w*1000 + i)}}
					if err := a.Override(context.Background(), w*1000+i, op.origin); err != nil {
						t.Error(err)
						return
					}
					if err := s.Sync(context.Background()); err != nil {
						t.Error(err)
						return
					}
					mu.Lock()
					seen := ops[op]
					mu.Unlock()
					if !seen {
						t.Errorf("Sync returned before %+v was delivered", op)
						return
					}
				}
			})
		}
		wg.Wait()
	})
	t.Run("nil context", func(t *testing.T) {
		t.Parallel()
		var ctx context.Context
		wantPanicMsg(t, "midflight: Sync called with a nil Context", func() { New().Sync(ctx) })
	})
}

// TestDeliveryOrder checks that concurrent writers' updates reach the
// change logs, MetricsHooks.Changed and OnOverride functions in one order,
// that of the updates. Observers never see a value older than one they
// saw, and each Set observer call holds values consistent with that order.
func TestDeliveryOrder(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	var r recorder
	s := New(WithLogger(textLogger(&logs, false)), WithMetricsHooks(r.metrics()))
	a := s.Define("a", 0, "", Dynamic())
	b := s.Define("b", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Every function runs on the delivery goroutine, one at a time, so
	// events needs no lock; it is read after Sync.
	var events []string // key=value, in the order the functions are called
	var ops, obsA, obsB []string
	var pairs [][2]int
	s.OnOverride(context.Background(), func(_ string, list []OverrideOp) {
		for _, op := range list {
			ops = append(ops, fmt.Sprintf("%s=%s", op.Key, op.Text))
			events = append(events, "op "+ops[len(ops)-1])
		}
	})
	a.Observe(context.Background(), func(c Change[int]) {
		obsA = append(obsA, fmt.Sprintf("a=%d", c.Value))
		events = append(events, "observe "+obsA[len(obsA)-1])
	})
	b.Observe(context.Background(), func(c Change[int]) {
		obsB = append(obsB, fmt.Sprintf("b=%d", c.Value))
		events = append(events, "observe "+obsB[len(obsB)-1])
	})
	s.Observe(context.Background(), func(snap *Snapshot) { pairs = append(pairs, [2]int{a.In(snap), b.In(snap)}) }, a, b)
	obsA, obsB, pairs, events = nil, nil, nil, nil // the first calls

	var wg sync.WaitGroup
	for w := 1; w <= 4; w++ {
		wg.Go(func() {
			for i := range 50 {
				v := a
				if i%2 == 1 {
					v = b
				}
				if err := v.Override(context.Background(), w*1000+i, "w"+strconv.Itoa(w)); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	syncSet(t, s)

	// The order of the updates, from the change logs.
	var order []string
	for _, m := range regexp.MustCompile(`msg="midflight: value changed" key=(\w+) value=(\d+)`).FindAllStringSubmatch(logs.String(), -1) {
		order = append(order, m[1]+"="+m[2])
	}
	if len(order) != 200 {
		t.Fatalf("%d change records, want 200:\n%s", len(order), logs.String())
	}
	if !slices.Equal(ops, order) {
		t.Errorf("OnOverride got %q\nin another order than the logs %q", ops, order)
	}
	r.mu.Lock()
	changed := r.changed
	r.mu.Unlock()
	var keys []string
	for _, c := range order {
		keys = append(keys, c[:1]+"=override")
	}
	if !slices.Equal(changed, keys) {
		t.Errorf("MetricsHooks.Changed got %q, want %q", changed, keys)
	}
	at := make(map[string]int, len(order)) // the index of each value in order
	for i, c := range order {
		at[c] = i
	}
	for _, seen := range [][]string{obsA, obsB} {
		for i := 1; i < len(seen); i++ {
			if at[seen[i]] <= at[seen[i-1]] {
				t.Errorf("observer got %s after %s", seen[i], seen[i-1])
			}
		}
	}
	if obsA[len(obsA)-1] != fmt.Sprintf("a=%d", a.Load()) || obsB[len(obsB)-1] != fmt.Sprintf("b=%d", b.Load()) {
		t.Errorf("last calls %s and %s, want the final values", obsA[len(obsA)-1], obsB[len(obsB)-1])
	}
	for i := 1; i < len(pairs); i++ {
		p, q := pairs[i-1], pairs[i]
		if at[fmt.Sprintf("a=%d", q[0])] < at[fmt.Sprintf("a=%d", p[0])] || at[fmt.Sprintf("b=%d", q[1])] < at[fmt.Sprintf("b=%d", p[1])] {
			t.Errorf("Set observer got %v after %v", q, p)
		}
	}
	// The OnOverride functions of an update run before its observers.
	events = nil
	if err := a.Override(t.Context(), -1, "admin"); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	if want := []string{"op a=-1", "observe a=-1"}; !slices.Equal(events, want) {
		t.Errorf("events %q, want %q", events, want)
	}
}

// TestObserverMakesUpdate checks that an observer that changes a var does
// not deadlock. Its update is delivered after the one in progress, and its
// operation is reported after the call that made it.
func TestObserverMakesUpdate(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := New(WithLogger(discard))
		a := s.Define("a", 0, "", Dynamic())
		b := s.Define("b", 0, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		var events []string
		a.Observe(context.Background(), func(c Change[int]) {
			if c.Initial {
				return
			}
			events = append(events, fmt.Sprintf("a=%d begins", c.Value))
			if err := b.Override(context.Background(), c.Value*10, "observer"); err != nil {
				t.Error(err)
			}
			events = append(events, fmt.Sprintf("a=%d ends", c.Value))
		})
		s.OnOverride(context.Background(), func(_ string, ops []OverrideOp) {
			if ops[0].Key == "b" {
				events = append(events, fmt.Sprintf("b=%s reported", ops[0].Text))
			}
		})
		if err := a.Override(t.Context(), 1, "admin"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if want := []string{"a=1 begins", "a=1 ends", "b=10 reported"}; !slices.Equal(events, want) {
			t.Errorf("events %q, want %q", events, want)
		}
		wantValue(t, b, 10, SourceOverride)
	})
}

// TestDeliveryGoroutine checks that the delivery goroutine exits once it
// has delivered the updates, so none is left while the Set is idle
// (synctest.Test fails if one is). An update with nothing to deliver
// starts none and enqueues nothing: changes staged before Init, an Init or
// Reload that changes nothing, and a clear without an override.
func TestDeliveryGoroutine(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		path := writeFile(t, "")
		s := New(WithFiles(path), WithLogger(discard))
		a := s.Define("a", 0, "", Dynamic())
		idle := func(when string, enqueued uint64) {
			t.Helper()
			s.queueMu.Lock()
			defer s.queueMu.Unlock()
			if s.draining || s.enqueued != enqueued || s.delivered != enqueued || len(s.queue) != 0 {
				t.Errorf("%s: draining %v, %d enqueued, %d delivered, %d queued; want idle after %d",
					when, s.draining, s.enqueued, s.delivered, len(s.queue), enqueued)
			}
		}
		if err := a.Override(t.Context(), 1, "deploy"); err != nil {
			t.Fatal(err)
		}
		if err := a.ClearOverride(t.Context(), "deploy"); err != nil {
			t.Fatal(err)
		}
		idle("staged", 0)
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		idle("Init", 0)
		if err := s.Reload(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := a.ClearOverride(t.Context(), "admin"); err != nil {
			t.Fatal(err)
		}
		idle("no change", 0)
		for i := range 3 {
			if err := a.Override(t.Context(), i+1, "admin"); err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait() // the goroutine exited
		idle("overrides", 3)
	})
}

// TestDeliveryMerges checks that updates waiting while an observer runs
// are delivered together. Each Var or Set observer watching a changed var
// gets one call with the latest values, Previous being its previous
// call's value, while change logs, MetricsHooks.Changed and OnOverride get
// every update in order, before the observers. Each waiting update used
// to be delivered alone, so a slow observer ran for each and the queue
// kept growing.
func TestDeliveryMerges(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var logs syncBuffer
		var r recorder
		s := New(WithLogger(textLogger(&logs, false)), WithMetricsHooks(r.metrics()))
		a := s.Define("a", 0, "", Dynamic())
		b := s.Define("b", 0, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		const rounds, perRound = 4, 5
		final := rounds*10 + perRound
		// Every function runs on the delivery goroutine, one at a time, and
		// the test reads what they record once they are done.
		var events []string                    // in the order the functions are called
		var changesA, changesB, pairs [][2]int // Previous and Value, or a and b
		s.OnOverride(context.Background(), func(_ string, ops []OverrideOp) {
			for _, op := range ops {
				events = append(events, fmt.Sprintf("op %s=%s", op.Key, op.Text))
			}
		})
		a.Observe(context.Background(), func(c Change[int]) {
			changesA = append(changesA, [2]int{c.Previous, c.Value})
			events = append(events, fmt.Sprintf("observe a=%d", c.Value))
		})
		b.Observe(context.Background(), func(c Change[int]) {
			changesB = append(changesB, [2]int{c.Previous, c.Value})
			events = append(events, fmt.Sprintf("observe b=%d", c.Value))
		})
		entered, release := make(chan struct{}), make(chan struct{})
		s.Observe(context.Background(), func(snap *Snapshot) { // slow, called after those of the vars
			pairs = append(pairs, [2]int{a.In(snap), b.In(snap)})
			if v := a.In(snap); v != 0 && v != final {
				entered <- struct{}{}
				<-release
			}
		}, a, b)
		events = nil // the first calls

		if err := a.Override(t.Context(), 1, "admin"); err != nil {
			t.Fatal(err)
		}
		<-entered
		wantEvents := []string{"op a=1", "observe a=1"}
		wantChanges := []string{"a=1"}
		for round := 1; round <= rounds; round++ {
			for i := 1; i <= perRound; i++ {
				v := round*10 + i
				for _, f := range []*Var[int]{a, b} {
					if err := f.Override(t.Context(), v, "admin"); err != nil {
						t.Fatal(err)
					}
					wantChanges = append(wantChanges, fmt.Sprintf("%s=%d", f.Key(), v))
					wantEvents = append(wantEvents, fmt.Sprintf("op %s=%d", f.Key(), v))
				}
			}
			v := round*10 + perRound
			wantEvents = append(wantEvents, fmt.Sprintf("observe a=%d", v), fmt.Sprintf("observe b=%d", v))
			release <- struct{}{} // the round's updates waited, so they are delivered together
			if round < rounds {
				<-entered
			}
		}
		if err := s.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}

		if want := [][2]int{{0, 0}, {0, 1}, {1, 15}, {15, 25}, {25, 35}, {35, 45}}; !slices.Equal(changesA, want) {
			t.Errorf("observer of a got %v, want %v", changesA, want)
		}
		if want := [][2]int{{0, 0}, {0, 15}, {15, 25}, {25, 35}, {35, 45}}; !slices.Equal(changesB, want) {
			t.Errorf("observer of b got %v, want %v", changesB, want)
		}
		if want := [][2]int{{0, 0}, {1, 0}, {15, 15}, {25, 25}, {35, 35}, {45, 45}}; !slices.Equal(pairs, want) {
			t.Errorf("Set observer got %v, want %v", pairs, want)
		}
		if !slices.Equal(events, wantEvents) {
			t.Errorf("events\n%q, want\n%q", events, wantEvents)
		}
		var changes []string
		for _, m := range regexp.MustCompile(`msg="midflight: value changed" key=(\w+) value=(\d+)`).FindAllStringSubmatch(logs.String(), -1) {
			changes = append(changes, m[1]+"="+m[2])
		}
		if !slices.Equal(changes, wantChanges) {
			t.Errorf("change records\n%q, want\n%q", changes, wantChanges)
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if len(r.changed) != len(wantChanges) {
			t.Errorf("MetricsHooks.Changed called %d times, want %d", len(r.changed), len(wantChanges))
		}
	})
}

// TestInitDeliveredAlone checks that Init returns only the panics of the
// observers called with its values while updates made meanwhile wait
// behind them. Init's notification is delivered alone, then the waiting
// updates together, with their observers' panics logged.
func TestInitDeliveredAlone(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var logs syncBuffer
		path := writeFile(t, "a: 1\n")
		s := New(WithFiles(path), WithLogger(textLogger(&logs, false)))
		a := s.Define("a", 0, "", Dynamic())
		entered, release := make(chan struct{}), make(chan struct{})
		var got []int
		a.Observe(context.Background(), func(c Change[int]) {
			got = append(got, c.Value)
			switch c.Value {
			case 1:
				close(entered)
				<-release
				panic("startup bug")
			case 3:
				panic("later bug")
			}
		})
		done := make(chan error, 1)
		go func() { done <- s.Init(t.Context()) }()
		<-entered
		for v := 2; v <= 3; v++ { // applied, as Init has already read the sources
			if err := a.Override(t.Context(), v, "admin"); err != nil {
				t.Fatal(err)
			}
		}
		close(release)
		err := <-done
		wantPanic(t, err, "startup bug", "a", path+":1:4")
		if strings.Contains(err.Error(), "later bug") {
			t.Errorf("Init returned the panic of a later update: %v", err)
		}
		if err := s.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
		if want := []int{0, 1, 3}; !slices.Equal(got, want) {
			t.Errorf("observer got %v, want %v", got, want)
		}
		out := logs.String()
		if strings.Contains(out, "startup bug") {
			t.Errorf("the panic returned by Init is logged:\n%s", out)
		}
		if n := strings.Count(out, `level=ERROR msg="midflight: observer panicked, values applied" key=a origin=admin err="midflight: admin: a: panic: later bug"`); n != 1 {
			t.Errorf("%d records of the later panic, want 1:\n%s", n, out)
		}
	})
}

// TestSyncMerged checks that Sync waits for updates applied before the
// call even when they are delivered together with later ones. It returns
// once all are delivered, every operation reported and the observer called
// with the latest value.
func TestSyncMerged(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := New(WithLogger(discard))
		a := s.Define("a", 0, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		entered, release := make(chan struct{}), make(chan struct{})
		var got []int
		var ops []string
		s.OnOverride(context.Background(), func(_ string, list []OverrideOp) { ops = append(ops, list[0].Text) })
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
		for v := 2; v <= 3; v++ {
			if err := a.Override(t.Context(), v, "admin"); err != nil {
				t.Fatal(err)
			}
		}
		synced := make(chan error, 1)
		go func() { synced <- s.Sync(context.Background()) }()
		synctest.Wait()
		if err := a.Override(t.Context(), 4, "admin"); err != nil { // after Sync is called, delivered with 2 and 3
			t.Fatal(err)
		}
		synctest.Wait()
		select {
		case err := <-synced:
			t.Fatalf("Sync returned %v while the observer runs", err)
		default:
		}
		close(release)
		if err := <-synced; err != nil {
			t.Errorf("Sync: %v", err)
		}
		if want := []string{"1", "2", "3", "4"}; !slices.Equal(ops, want) {
			t.Errorf("OnOverride got %v, want %v", ops, want)
		}
		if want := []int{0, 1, 4}; !slices.Equal(got, want) {
			t.Errorf("observer got %v, want %v", got, want)
		}
	})
}

// TestSyncVisibleUpdate checks that Sync waits for an update whose values
// Load already shows but that is not yet enqueued, and returns once its
// observer has run. Before, Sync read the count of the updates enqueued
// without the lock of the updates, and returned at once.
func TestSyncVisibleUpdate(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		committed, proceed := make(chan struct{}), make(chan struct{})
		armed := false // set before the update starts, read by the hook on its goroutine
		s := New(WithLogger(discard), withAfterCommit(func() {
			if armed {
				close(committed)
				<-proceed
			}
		}))
		a := s.Define("a", 0, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		var got []int // of the observer, read once Sync returns
		a.Observe(context.Background(), func(c Change[int]) { got = append(got, c.Value) })
		armed = true
		updated := make(chan error, 1)
		go func() { updated <- a.Override(context.Background(), 1, "admin") }()
		<-committed // applied, not yet enqueued
		if v := a.Load(); v != 1 {
			t.Fatalf("Load = %d once the update is applied, want 1", v)
		}
		synced := make(chan error, 1)
		go func() { synced <- s.Sync(context.Background()) }()
		synctest.Wait() // Sync waits, or has returned
		early := false
		select {
		case err := <-synced:
			early = true
			t.Errorf("Sync returned %v before the update that Load shows was delivered", err)
		default:
		}
		close(proceed)
		if err := <-updated; err != nil {
			t.Errorf("Override: %v", err)
		}
		if early {
			return
		}
		if err := <-synced; err != nil {
			t.Errorf("Sync: %v", err)
		}
		if want := []int{0, 1}; !slices.Equal(got, want) {
			t.Errorf("observer got %v once Sync returned, want %v", got, want)
		}
	})
}

// TestSlowObserver checks that an observer slower than the updates gets
// one call with the latest value for all updates that waited, so it ends
// on the last value with far fewer calls than updates and the queue stays
// short (Status.Pending). Each update used to be delivered alone: 100
// calls and a growing queue.
func TestSlowObserver(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := New(WithLogger(discard))
		a := s.Define("a", 0, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		var got [][2]int // Previous, Value
		a.Observe(context.Background(), func(c Change[int]) {
			got = append(got, [2]int{c.Previous, c.Value})
			if !c.Initial {
				time.Sleep(10*time.Millisecond + 300*time.Microsecond) // ends between two updates
			}
		})
		const updates = 100
		// pending is the most updates waiting after an update.
		var pending int
		for v := 1; v <= updates; v++ { // one per millisecond
			if err := a.Override(t.Context(), v, "admin"); err != nil {
				t.Fatal(err)
			}
			pending = max(pending, s.Status().Pending)
			time.Sleep(time.Millisecond)
		}
		if err := s.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if len(got) > 15 || got[len(got)-1][1] != updates {
			t.Errorf("observer got %v, want at most 15 calls, the last with %d", got, updates)
		}
		for i := 1; i < len(got); i++ {
			if got[i][0] != got[i-1][1] || got[i][1] <= got[i-1][1] {
				t.Errorf("call %v after %v", got[i], got[i-1])
			}
		}
		if last := s.Status().Pending; pending > 25 || last != 0 {
			t.Errorf("Status().Pending got up to %d, and %d last; want at most 25, and 0", pending, last)
		}
	})
}

// countedText is a value whose marshaler records the values it formats
// in marshaled.
type countedText struct{ n int }

var marshaled sync.Map // the int values formatted

func (c countedText) MarshalText() ([]byte, error) {
	marshaled.Store(c.n, true)
	return []byte(strconv.Itoa(c.n)), nil
}

func (c *countedText) UnmarshalText(b []byte) error {
	n, err := strconv.Atoi(string(b))
	c.n = n
	return err
}

// TestDeliveryFormatsNothing checks that delivery formats no value for a
// logger that drops Info records, such as the default of a Set without a
// logger, and does for one that keeps them. Each change used to be
// formatted as YAML, calling its marshaler, whether written or not.
func TestDeliveryFormatsNothing(t *testing.T) {
	t.Parallel()
	for i, tt := range []struct {
		name   string
		logger *slog.Logger
		want   bool
	}{
		{"no logger", nil, false},
		{"discarding logger", discard, false},
		{"Warn logger", slog.New(slog.NewTextHandler(new(strings.Builder), &slog.HandlerOptions{Level: slog.LevelWarn})), false},
		{"Info logger", slog.New(slog.NewTextHandler(new(strings.Builder), nil)), true},
	} {
		s := New(WithLogger(tt.logger), withLogDest(slog.DiscardHandler))
		v := s.Define("v", countedText{}, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		values := []int{1000*i + 1, 1000*i + 2} // unique to this case
		for _, n := range values {
			if err := v.Override(t.Context(), countedText{n}, "admin"); err != nil {
				t.Fatal(err)
			}
		}
		syncSet(t, s)
		_, got := marshaled.Load(values[1])
		if got != tt.want {
			t.Errorf("with %s: values formatted %v, want %v", tt.name, got, tt.want)
		}
	}
}

// TestDeliveryAllocs checks that delivering changes costs no allocation
// per change when the logger drops Info records, as a Set's default does:
// 100 changes allocate at most 12 times more than 10 (the slices of the
// changed vars). Each change used to be formatted as YAML for a dropped
// record, 7 allocations per change.
func TestDeliveryAllocs(t *testing.T) {
	// Not parallel: AllocsPerRun counts the allocations of the whole process.
	if raceEnabled {
		t.Skip("race instrumentation allocates")
	}
	for name, l := range map[string]*slog.Logger{"discarding logger": discard, "no logger": nil} {
		s := New(WithLogger(l), withLogDest(slog.DiscardHandler))
		for i := range 100 {
			s.Define(fmt.Sprintf("v%d", i), 0, "", Dynamic())
		}
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		allocs := func(n int) float64 {
			changes := make([]stateChange, n)
			for i := range changes {
				e := s.entries[i]
				changes[i] = stateChange{e: e, st: e.state(), prev: e.state(), kind: valueChange}
			}
			run := []notification{{changes: changes}}
			return testing.AllocsPerRun(50, func() { s.notify(run) })
		}
		if small, large := allocs(10), allocs(100); large-small > 12 {
			t.Errorf("with %s: delivering 10 changes allocates %v times, 100 changes %v times", name, small, large)
		}
	}
}

// BenchmarkDeliver measures delivering a reload that changed 1,000 vars,
// by a Set without a logger.
func BenchmarkDeliver(b *testing.B) {
	s := New()
	for i := range 1000 {
		s.Define(fmt.Sprintf("v%d", i), 0, "", Dynamic())
	}
	if err := s.Init(b.Context()); err != nil {
		b.Fatal(err)
	}
	changes := make([]stateChange, len(s.entries))
	for i, e := range s.entries {
		changes[i] = stateChange{e: e, st: e.state(), prev: e.state(), kind: valueChange}
	}
	run := []notification{{changes: changes}}
	b.ReportAllocs()
	for b.Loop() {
		s.notify(run)
	}
}
