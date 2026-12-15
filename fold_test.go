// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
)

// foldSet is a Set whose observer of a blocks delivery while it holds the
// value it is told to wait on. It records what its logs, MetricsHooks,
// OnOverride functions and observers receive.
type foldSet struct {
	s       *Set
	a, b, c *Var[int]
	token   *Var[string]
	logs    syncBuffer
	r       recorder
	calls   []string // of OnOverride: origin [key=text ...]
	got     map[string][]int
	snaps   int // calls of the Set observer, the first one included
	entered chan struct{}
	release chan struct{}
	wait    int // the value of a whose observer call blocks
}

// newFoldSet returns an initialized foldSet whose queue folds past limit
// notifications.
func newFoldSet(t *testing.T, limit int) *foldSet {
	t.Helper()
	fx := &foldSet{got: make(map[string][]int), entered: make(chan struct{}), release: make(chan struct{}), wait: -1}
	fx.s = New(WithLogger(textLogger(&fx.logs, false)), WithMetricsHooks(fx.r.metrics()), withMaxQueue(limit))
	fx.a = fx.s.Define("a", 0, "", Dynamic())
	fx.b = fx.s.Define("b", 0, "", Dynamic())
	fx.c = fx.s.Define("c", 0, "", Dynamic())
	fx.token = fx.s.Define("token", "", "", Dynamic(), Secret())
	if err := fx.s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Every function runs on the delivery goroutine, one at a time, so the
	// test reads what they record after a sync without a lock.
	fx.s.OnOverride(context.Background(), func(origin string, ops []OverrideOp) {
		var list []string
		for _, op := range ops {
			text := op.Text
			if op.Clear {
				text = "clear"
			}
			list = append(list, op.Key+"="+text)
		}
		fx.calls = append(fx.calls, origin+" "+strings.Join(list, " "))
	})
	for _, v := range []*Var[int]{fx.a, fx.b, fx.c} {
		v.Observe(context.Background(), func(c Change[int]) {
			fx.got[v.Key()] = append(fx.got[v.Key()], c.Value)
			if v == fx.a && c.Value == fx.wait {
				fx.entered <- struct{}{}
				<-fx.release
			}
		})
	}
	fx.s.Observe(context.Background(), func(*Snapshot) { fx.snaps++ })
	return fx
}

// block overrides a to v, whose observer then blocks delivery until
// unblock.
func (fx *foldSet) block(t *testing.T, v int) {
	t.Helper()
	fx.wait = v
	if err := fx.a.Override(t.Context(), v, "admin"); err != nil {
		t.Fatal(err)
	}
	<-fx.entered
}

// unblock lets the observer of a return and waits until every update is
// delivered.
func (fx *foldSet) unblock(t *testing.T) {
	t.Helper()
	fx.release <- struct{}{}
	syncSet(t, fx.s)
}

// queued returns the number of notifications in the queue, and the number
// of updates and vars of its fold, if any.
func (fx *foldSet) queued() (notifications, updates, vars int) {
	fx.s.queueMu.Lock()
	defer fx.s.queueMu.Unlock()
	notifications = len(fx.s.queue) - fx.s.head
	if f := fx.s.fold; f != nil {
		updates, vars = f.updates, len(f.vars)
	}
	return notifications, updates, vars
}

// changeRecords returns the key and value of each logged change record,
// in order.
func (fx *foldSet) changeRecords() []string {
	var out []string
	for _, m := range regexp.MustCompile(`msg="midflight: value changed" key=(\w+) value=(\S*)`).FindAllStringSubmatch(fx.logs.String(), -1) {
		out = append(out, m[1]+"="+m[2])
	}
	return out
}

// warnings returns the number of fold warnings logged.
func (fx *foldSet) warnings() int {
	return strings.Count(fx.logs.String(), `level=WARN msg="midflight: updates folded, delivery is behind"`)
}

// TestFold checks that updates applied while an observer is stuck fold
// into one queued notification once more than the limit wait. Logs,
// MetricsHooks.Changed and OnOverride then get each var's latest change or
// operation (calls grouped by origin, in the order of their latest
// updates) and observers the final values; Folded counts the folded
// updates, one warning is logged per episode, Status.Pending counts every
// update, and Sync returns once they are delivered. The queue used to grow
// by one notification per update for as long as the observer was stuck.
func TestFold(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const limit = 4
		fx := newFoldSet(t, limit)
		s := fx.s
		fx.block(t, 1) // update 1, delivered first
		update := func(origin string, fn func(*Tx)) {
			t.Helper()
			if err := s.Update(context.Background(), origin, func(tx *Tx) error { fn(tx); return nil }); err != nil {
				t.Fatal(err)
			}
		}
		update("admin", func(tx *Tx) { tx.Override(fx.b, 2) })                                  // 2
		update("ops", func(tx *Tx) { tx.Override(fx.c, 3) })                                    // 3
		update("ops", func(tx *Tx) { tx.Override(fx.a, 4); tx.Override(fx.token, "s3cr3t-1") }) // 4
		update("admin", func(tx *Tx) { tx.Override(fx.b, 5); tx.Override(fx.c, 5) })            // 5
		if n, _, _ := fx.queued(); n != limit {
			t.Fatalf("%d notifications queued, want %d", n, limit)
		}
		if fx.warnings() != 0 {
			t.Fatal("updates folded below the limit")
		}
		update("admin", func(tx *Tx) { tx.ClearOverride("a") }) // 6: folds 2 to 6
		update("ops", func(tx *Tx) { tx.Override(fx.c, 7) })    // 7
		for i := range 50 {                                     // 8 to 57
			update("admin", func(tx *Tx) {
				tx.Override(fx.b, 8+i)
				tx.Override(fx.token, "s3cr3t-"+strconv.Itoa(8+i))
			})
		}
		if n, updates, vars := fx.queued(); n != 1 || updates != 56 || vars != 4 {
			t.Errorf("queued %d notifications, the fold of %d updates of %d vars, want 1, 56 and 4", n, updates, vars)
		}
		fx.r.mu.Lock()
		folded := slices.Clone(fx.r.folded)
		fx.r.mu.Unlock()
		if want := append([]int{5}, slices.Repeat([]int{1}, 51)...); !slices.Equal(folded, want) {
			t.Errorf("Folded got %v, want %v", folded, want)
		}
		if n := s.Status().Pending; n != 57 {
			t.Errorf("Status().Pending = %d, want 57", n)
		}
		if n := fx.warnings(); n != 1 {
			t.Errorf("%d warnings logged, want 1:\n%s", n, fx.logs.String())
		}
		if !strings.Contains(fx.logs.String(), `level=WARN msg="midflight: updates folded, delivery is behind" updates=5 waiting=6`) {
			t.Errorf("no warning with the count of the updates:\n%s", fx.logs.String())
		}

		fx.unblock(t)
		if want := []string{"admin a=1", "ops c=7", "admin a=clear b=57 token=s3cr3t-57"}; !slices.Equal(fx.calls, want) {
			t.Errorf("OnOverride got\n%q, want\n%q", fx.calls, want)
		}
		if want := []string{"a=1", "a=0", "c=7", "b=57", "token=[redacted]"}; !slices.Equal(fx.changeRecords(), want) {
			t.Errorf("change records\n%q, want\n%q", fx.changeRecords(), want)
		}
		if strings.Contains(fx.logs.String(), "s3cr3t") {
			t.Errorf("a secret is logged:\n%s", fx.logs.String())
		}
		fx.r.mu.Lock()
		if want := []string{"a=override", "a=default", "c=override", "b=override", "token=override"}; !slices.Equal(fx.r.changed, want) {
			t.Errorf("Changed got %q, want %q", fx.r.changed, want)
		}
		fx.r.mu.Unlock()
		if n := s.Status().Pending; n != 0 {
			t.Errorf("Status().Pending = %d after delivery, want 0", n)
		}
		want := map[string][]int{"a": {0, 1, 0}, "b": {0, 57}, "c": {0, 7}}
		for key, values := range want {
			if !slices.Equal(fx.got[key], values) {
				t.Errorf("observer of %s got %v, want %v", key, fx.got[key], values)
			}
		}
		// The Set observer, called after that of a while delivering update
		// 1, got the final values then, and no call for the fold.
		if fx.snaps != 2 {
			t.Errorf("observer of the Set called %d times, want 2", fx.snaps)
		}
		s.queueMu.Lock()
		if s.folding || s.fold != nil || s.enqueued != s.delivered {
			t.Errorf("after delivery: folding %v, fold %v, %d updates enqueued and %d delivered", s.folding, s.fold, s.enqueued, s.delivered)
		}
		s.queueMu.Unlock()

		// Once delivery has caught up, a new episode warns again.
		fx.block(t, 100)
		for i := range limit + 1 {
			if err := fx.c.Override(t.Context(), 200+i, "admin"); err != nil {
				t.Fatal(err)
			}
		}
		fx.unblock(t)
		if n := fx.warnings(); n != 2 {
			t.Errorf("%d warnings logged after a second episode, want 2", n)
		}
		if got := fx.got["c"]; got[len(got)-1] != 200+limit {
			t.Errorf("observer of c got %v, want %d last", got, 200+limit)
		}
	})
}

// TestFoldManyVars checks that updates of many vars fold once the changes
// that wait reach the limit of changes, while far fewer updates wait than
// the limit of updates, and that the changes of a fold are not counted, so
// the count stops growing. Delivery then gives each observer the latest
// value. Before, only the number of waiting updates started folding, so
// 1000 updates of 2000 vars each held 332 MB behind a stuck observer.
func TestFoldManyVars(t *testing.T) {
	t.Parallel()
	const vars, limit = 10, 15 // the second update of all vars reaches the limit
	var logs syncBuffer
	var r recorder
	s := New(WithLogger(textLogger(&logs, false)), WithMetricsHooks(r.metrics()), withMaxQueueChanges(limit))
	block := s.Define("block", 0, "", Dynamic())
	list := make([]*Var[int], vars)
	for i := range list {
		list[i] = s.Define("v"+strconv.Itoa(i), 0, "", Dynamic())
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	block.Observe(context.Background(), func(c Change[int]) {
		if c.Value == 1 {
			close(entered)
			<-release
		}
	})
	got := make([][]int, vars) // of the observers of list, read once delivered
	for i, v := range list {
		v.Observe(context.Background(), func(c Change[int]) { got[i] = append(got[i], c.Value) })
	}
	if err := block.Override(t.Context(), 1, "admin"); err != nil {
		t.Fatal(err)
	}
	<-entered // the observer of block holds the delivery goroutine
	updateAll := func(n int) {
		t.Helper()
		if err := s.Update(t.Context(), "admin", func(tx *Tx) error {
			for _, v := range list {
				tx.Override(v, n)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	queued := func() (notifications, changes int, fold *fold) {
		s.queueMu.Lock()
		defer s.queueMu.Unlock()
		return len(s.queue) - s.head, s.waitingChanges, s.fold
	}
	updateAll(1)
	updateAll(2)
	if n, changes, f := queued(); n != 2 || changes != 2*vars || f != nil {
		t.Fatalf("%d notifications of %d changes wait, fold %v; want 2 of %d, none", n, changes, f, 2*vars)
	}
	updateAll(3) // folds the two that wait and itself
	updateAll(4) // merges into the fold
	if n, changes, f := queued(); n != 1 || changes != 0 || f == nil || f.updates != 4 || len(f.vars) != vars {
		t.Errorf("%d notifications of %d changes wait, fold %v; want the fold of 4 updates of %d vars, no change counted", n, changes, f != nil, vars)
	}
	r.mu.Lock()
	if want := []int{3, 1}; !slices.Equal(r.folded, want) {
		t.Errorf("Folded got %v, want %v", r.folded, want)
	}
	r.mu.Unlock()
	if want := `level=WARN msg="midflight: updates folded, delivery is behind" updates=3 waiting=4`; !strings.Contains(logs.String(), want) {
		t.Errorf("no record %s in\n%s", want, logs.String())
	}
	close(release)
	syncSet(t, s)
	for i := range list {
		if want := []int{0, 4}; !slices.Equal(got[i], want) {
			t.Errorf("observer of v%d got %v, want %v", i, got[i], want)
		}
	}
	if n, changes, f := queued(); n != 0 || changes != 0 || f != nil {
		t.Errorf("after delivery, %d notifications of %d changes wait, fold %v; want none", n, changes, f)
	}
}

// TestFoldBelowLimit checks that updates waiting behind a stuck observer
// are delivered exactly while there are no more than the limit: one
// OnOverride call per update, one record and Changed call per change, and
// no warning.
func TestFoldBelowLimit(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const limit = 4
		fx := newFoldSet(t, limit)
		fx.block(t, 1)
		for i := range limit {
			v := []*Var[int]{fx.b, fx.c}[i%2]
			if err := v.Override(t.Context(), 10+i, []string{"admin", "ops"}[i/2]); err != nil {
				t.Fatal(err)
			}
		}
		fx.unblock(t)
		if want := []string{"admin a=1", "admin b=10", "admin c=11", "ops b=12", "ops c=13"}; !slices.Equal(fx.calls, want) {
			t.Errorf("OnOverride got %q, want %q", fx.calls, want)
		}
		if want := []string{"a=1", "b=10", "c=11", "b=12", "c=13"}; !slices.Equal(fx.changeRecords(), want) {
			t.Errorf("change records %q, want %q", fx.changeRecords(), want)
		}
		fx.r.mu.Lock()
		defer fx.r.mu.Unlock()
		if len(fx.r.changed) != 5 || len(fx.r.folded) != 0 || fx.warnings() != 0 {
			t.Errorf("Changed got %q, Folded %v, %d warnings; want 5 calls, none and none", fx.r.changed, fx.r.folded, fx.warnings())
		}
		if want := []int{0, 12}; !slices.Equal(fx.got["b"], want) {
			t.Errorf("observer of b got %v, want %v", fx.got["b"], want)
		}
	})
}

// TestFoldInitAlone checks that Init's notification never folds. With a
// limit of 1, updates applied while Init's observers run are folded, Init
// returns only its own observer's panic, and the fold is delivered after
// it, with its panics logged.
func TestFoldInitAlone(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var logs syncBuffer
		var r recorder
		path := writeFile(t, "a: 1\n")
		s := New(WithFiles(path), WithLogger(textLogger(&logs, false)), WithMetricsHooks(r.metrics()), withMaxQueue(1))
		a := s.Define("a", 0, "", Dynamic())
		b := s.Define("b", 0, "", Dynamic())
		entered, release := make(chan struct{}), make(chan struct{})
		var got []int
		a.Observe(context.Background(), func(c Change[int]) {
			got = append(got, c.Value)
			switch c.Value {
			case 1:
				close(entered)
				<-release
				panic("startup bug")
			case 4:
				panic("later bug")
			}
		})
		done := make(chan error, 1)
		go func() { done <- s.Init(t.Context()) }()
		<-entered
		for v := 2; v <= 4; v++ {
			if err := a.Override(t.Context(), v, "admin"); err != nil {
				t.Fatal(err)
			}
			if err := b.Override(t.Context(), v, "admin"); err != nil {
				t.Fatal(err)
			}
		}
		close(release)
		err := <-done
		wantPanic(t, err, "startup bug", "a", path+":1:4")
		if strings.Contains(err.Error(), "later bug") {
			t.Errorf("Init returned the panic of a later update: %v", err)
		}
		syncSet(t, s)
		if want := []int{0, 1, 4}; !slices.Equal(got, want) {
			t.Errorf("observer got %v, want %v", got, want)
		}
		r.mu.Lock()
		if want := []int{2, 1, 1, 1, 1}; !slices.Equal(r.folded, want) {
			t.Errorf("Folded got %v, want %v", r.folded, want)
		}
		r.mu.Unlock()
		if n := strings.Count(logs.String(), "later bug"); n != 1 {
			t.Errorf("%d records of the later panic, want 1:\n%s", n, logs.String())
		}
	})
}

// TestFoldStartupAtHead checks that enqueue keeps the startup notification
// out of a fold while it waits at the head of the queue, and reports what
// each enqueue folded: the updates of a new fold, with the warning of the
// episode, then 1. drain then delivers the startup notification alone and
// the fold after it, counting every folded update as delivered.
func TestFoldStartupAtHead(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard), withMaxQueue(2))
	a := s.Define("a", 0, "", Dynamic())
	b := s.Define("b", 0, "", Dynamic())
	var calls []int
	a.Observe(context.Background(), func(c Change[int]) { calls = append(calls, c.Value) })
	change := func(e entry) []stateChange {
		return []stateChange{{e: e, st: e.state(), prev: e.state(), kind: valueChange}}
	}
	s.queueMu.Lock()
	s.draining = true // enqueue starts no goroutine, so the test drains
	s.queueMu.Unlock()
	var reports []foldReport
	s.enqueue(change(a), nil, true)
	for range 3 {
		_, r := s.enqueue(change(b), nil, false)
		reports = append(reports, r)
	}
	seq, r := s.enqueue(change(a), nil, false)
	if seq != 5 {
		t.Errorf("enqueue returned %d, want 5", seq)
	}
	reports = append(reports, r)
	if want := []foldReport{{}, {}, {updates: 3, warn: true, pending: 4}, {updates: 1}}; !slices.Equal(reports, want) {
		t.Errorf("enqueue reported %+v, want %+v", reports, want)
	}
	s.queueMu.Lock()
	if len(s.queue) != 2 || !s.queue[0].startup || s.queue[1].fold == nil || s.queue[1].fold.updates != 4 || s.fold != s.queue[1].fold {
		t.Errorf("queue %+v, want startup then a fold of 4 updates", s.queue)
	}
	s.queueMu.Unlock()
	s.drain()
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.delivered != 5 || s.draining || s.folding || s.fold != nil {
		t.Errorf("delivered %d, draining %v, folding %v, fold %v; want 5, false, false, nil", s.delivered, s.draining, s.folding, s.fold)
	}
	if want := []int{0}; !slices.Equal(calls, want) { // the value did not change
		t.Errorf("observer got %v, want %v", calls, want)
	}
}

// TestFoldMerge checks how a fold merges the changes of a var: from the
// state before the first to that of the latest, changing the value if any
// of them did, keeping the latest hidden value of each source.
func TestFoldMerge(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	st := func(v int) *state[int] { return &state[int]{value: v} }
	first, mid, last := st(1), st(2), st(3)
	hidden := func(src Source, v int) hiddenValue { return hiddenValue{src: src, value: v} }
	f := newFold()
	f.add(notification{changes: []stateChange{{e: a, prev: first, st: mid, kind: valueChange, hidden: []hiddenValue{hidden(SourceFile, 1)}}}})
	f.add(notification{changes: []stateChange{{e: a, prev: mid, st: last, kind: provenanceChange, hidden: []hiddenValue{hidden(SourceFile, 2), hidden(SourceEnv, 3)}}}})
	changes, calls := f.unfold()
	if len(changes) != 1 || len(calls) != 0 {
		t.Fatalf("unfold gave %d changes and %d calls, want 1 and 0", len(changes), len(calls))
	}
	c := changes[0]
	if c.prev != first || c.st != last || c.kind != valueChange {
		t.Errorf("change from %v to %v of kind %d, want from %v to %v of kind %d", c.prev, c.st, c.kind, first, last, valueChange)
	}
	if want := []hiddenValue{hidden(SourceFile, 2), hidden(SourceEnv, 3)}; !slices.Equal(c.hidden, want) {
		t.Errorf("hidden %v, want %v", c.hidden, want)
	}
	g := newFold()
	g.add(notification{changes: []stateChange{{e: a, prev: first, st: mid, kind: restartChange}}})
	g.add(notification{changes: []stateChange{{e: a, prev: mid, st: last, kind: restartCleared}}})
	g.add(notification{changes: []stateChange{{e: a, prev: last, st: last, kind: noChange, hidden: []hiddenValue{hidden(SourceFile, 4)}}}})
	if changes, _ := g.unfold(); changes[0].kind != restartCleared || g.updates != 3 {
		t.Errorf("kind %d of %d updates, want %d of 3", changes[0].kind, g.updates, restartCleared)
	}
}
