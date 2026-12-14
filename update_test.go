// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
)

// A tiedSet is a Set whose Dynamic vars db.primary and db.replica must be
// equal (a Set check). It records what its observers, OnOverride
// function, metrics and logs received.
type tiedSet struct {
	s                *Set
	primary, replica *Var[string]
	other            *Var[int]    // Dynamic, between 0 and 100
	port             *Var[int]    // restart-only
	req              *Var[string] // Required and Dynamic, set by an override made before Init
	frag             *Var[fragile]
	eq               *Var[reentryEqual] // its WithEqual function panics once eqBomb is set
	eqBomb           atomic.Bool
	rec              *recorder
	logs             *syncBuffer

	mu       sync.Mutex
	setCalls [][2]string // Set observer of primary and replica, after its initial call: their values
	varCalls []string    // observers of primary, replica and other, after their initial call: key=value
	ops      []string    // one per OnOverride call: its ops ("key=text", "key=text (patch)", "key cleared") joined by ", ", then the origin
}

// newTiedSet returns a tiedSet, initialized if initialize is true. Its
// observers are added once it is initialized.
func newTiedSet(t *testing.T, initialize bool) *tiedSet {
	t.Helper()
	ts := &tiedSet{rec: new(recorder), logs: new(syncBuffer)}
	s := New(WithLogger(textLogger(ts.logs, false)), WithMetricsHooks(ts.rec.metrics()), WithEqual(reentryEqual.Equal),
		WithClone(fragile.Clone))
	ts.s = s
	ts.primary = s.Define("db.primary", "db-1", "", Dynamic())
	ts.replica = s.Define("db.replica", "db-1", "", Dynamic())
	ts.other = s.Define("other", 1, "", Dynamic(), Between(0, 100))
	ts.port = s.Define("port", 80, "")
	ts.req = s.Define("req", "", "", Required(), Dynamic())
	ts.frag = s.Define("frag", fragile{}, "", Dynamic())
	ts.eq = s.Define("eq", reentryEqual{hook: ts.eqHook}, "", Dynamic())
	s.Check(func(snap *Snapshot) error {
		if p, r := ts.primary.In(snap), ts.replica.In(snap); p != r {
			return fmt.Errorf("db.primary %s differs from db.replica %s", p, r)
		}
		return nil
	})
	for _, err := range []error{ts.req.Override(t.Context(), "set", "deploy"), ts.port.Override(t.Context(), 81, "deploy")} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if initialize {
		ts.load(t)
	}
	return ts
}

// eqHook is called by the values of ts.eq. It panics once ts.eqBomb is
// set.
func (ts *tiedSet) eqHook() {
	if ts.eqBomb.Load() {
		panic("equal bug")
	}
}

// load initializes the Set of ts and adds its observers.
func (ts *tiedSet) load(t *testing.T) {
	t.Helper()
	if err := ts.s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	first := true
	ts.s.Observe(ctx, func(snap *Snapshot) {
		if !first {
			ts.mu.Lock()
			ts.setCalls = append(ts.setCalls, [2]string{ts.primary.In(snap), ts.replica.In(snap)})
			ts.mu.Unlock()
		}
		first = false
	}, ts.primary, ts.replica)
	for _, v := range []*Var[string]{ts.primary, ts.replica} {
		observeTied(ctx, ts, v)
	}
	observeTied(ctx, ts, ts.other)
	ts.s.OnOverride(ctx, ts.onOverride)
}

// observeTied adds an observer of v that records every call but the
// initial one in ts.varCalls.
func observeTied[T any](ctx context.Context, ts *tiedSet, v *Var[T]) {
	v.Observe(ctx, func(c Change[T]) {
		if !c.Initial {
			ts.mu.Lock()
			ts.varCalls = append(ts.varCalls, fmt.Sprintf("%s=%v", v.Key(), c.Value))
			ts.mu.Unlock()
		}
	})
}

// onOverride is the OnOverride function of ts. It records each call in
// ts.ops, keeping only the ops of primary, replica, other and req.
func (ts *tiedSet) onOverride(origin string, ops []OverrideOp) {
	var list []string
	for _, op := range ops {
		if !slices.Contains([]string{"db.primary", "db.replica", "other", "req"}, op.Key) {
			continue
		}
		s := op.Key + "=" + op.Text
		switch {
		case op.Clear:
			s = op.Key + " cleared"
		case op.Patch:
			s += " (patch)"
		}
		list = append(list, s)
	}
	if len(list) > 0 {
		ts.mu.Lock()
		ts.ops = append(ts.ops, strings.Join(list, ", ")+" "+origin)
		ts.mu.Unlock()
	}
}

// enqueued returns how many notifications the Set of ts has enqueued.
func (ts *tiedSet) enqueued() uint64 {
	ts.s.queueMu.Lock()
	defer ts.s.queueMu.Unlock()
	return ts.s.enqueued
}

// delivered waits for the updates of ts, then returns and forgets what
// the observers, the OnOverride function and Rejected received.
func (ts *tiedSet) delivered(t *testing.T) (setCalls [][2]string, varCalls, ops, rejected []string) {
	t.Helper()
	syncSet(t, ts.s)
	ts.mu.Lock()
	setCalls, varCalls, ops = ts.setCalls, ts.varCalls, ts.ops
	ts.setCalls, ts.varCalls, ts.ops = nil, nil, nil
	ts.mu.Unlock()
	ts.rec.mu.Lock()
	rejected = ts.rec.rejected
	ts.rec.rejected = nil
	ts.rec.mu.Unlock()
	return setCalls, varCalls, ops, rejected
}

// state returns the values of the Set of ts with their sources and
// origins, its overrides and its Status: all that a failed update must not
// change.
func (ts *tiedSet) state() string {
	var b strings.Builder
	for info := range ts.s.All() {
		fmt.Fprintf(&b, "%+v\n", info)
	}
	ts.s.mu.Lock()
	overrides := ts.s.overrides
	ts.s.mu.Unlock()
	fmt.Fprintf(&b, "%+v %v\n", ts.s.Status(), overrides)
	return b.String()
}

// TestUpdateTogether checks the case Update exists for: two vars tied by
// a Set check cannot change through single overrides, but one Update
// changes or clears them together. It makes one notification: one Set
// observer call with both values, one call per var observer, one
// OnOverride call with the update's origin and one op per var in change
// order, and one log record and MetricsHooks.Changed per changed value.
func TestUpdateTogether(t *testing.T) {
	t.Parallel()
	ts := newTiedSet(t, true)
	s := ts.s
	wantError(t, ts.primary.Override(t.Context(), "db-2", "admin"), `midflight: db.primary db-2 differs from db.replica db-1 (read db.primary from override "admin")`)
	wantError(t, ts.replica.Override(t.Context(), "db-2", "admin"), "midflight: db.primary db-1 differs from db.replica db-2")
	wantError(t, patch(s, "db.primary", "db-2", "admin"), "midflight: db.primary db-2 differs")
	if _, _, _, rejected := ts.delivered(t); len(rejected) != 3 {
		t.Fatalf("rejected %q, want 3", rejected)
	}

	before := ts.enqueued()
	if err := s.Update(t.Context(), "admin", func(tx *Tx) error {
		tx.Override(ts.primary, "db-2")
		tx.Patch("db.replica", "db-2")
		tx.Override(ts.other, 7)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n := ts.enqueued() - before; n != 1 {
		t.Errorf("Update enqueued %d notifications, want 1", n)
	}
	for _, v := range []*Var[string]{ts.primary, ts.replica} {
		if got, want := v.Info(), (Info{Key: v.Key(), Value: "db-2", Text: "db-2", Source: SourceOverride, Origin: "admin", Dynamic: true}); got != want {
			t.Errorf("Info() = %+v, want %+v", got, want)
		}
	}
	wantValue(t, ts.other, 7, SourceOverride)
	setCalls, varCalls, ops, rejected := ts.delivered(t)
	if want := [][2]string{{"db-2", "db-2"}}; !slices.Equal(setCalls, want) {
		t.Errorf("Set observer called with %q, want %q", setCalls, want)
	}
	slices.Sort(varCalls)
	if want := []string{"db.primary=db-2", "db.replica=db-2", "other=7"}; !slices.Equal(varCalls, want) {
		t.Errorf("var observers called with %q, want %q", varCalls, want)
	}
	if want := []string{"db.primary=db-2, db.replica=db-2, other=7 admin"}; !slices.Equal(ops, want) {
		t.Errorf("OnOverride reported %q, want %q", ops, want)
	}
	if len(rejected) > 0 {
		t.Errorf("rejected %q", rejected)
	}
	ts.rec.mu.Lock()
	changed := ts.rec.changed[len(ts.rec.changed)-3:]
	ts.rec.mu.Unlock()
	if want := []string{"db.primary=override", "db.replica=override", "other=override"}; !slices.Equal(changed, want) {
		t.Errorf("Changed reported %q, want %q", changed, want)
	}
	for _, rec := range []string{
		`level=INFO msg="midflight: value changed" key=db.primary value=db-2 source=override origin=admin`,
		`level=INFO msg="midflight: value changed" key=db.replica value=db-2 source=override origin=admin`,
	} {
		if !strings.Contains(ts.logs.String(), rec) {
			t.Errorf("logs lack %s:\n%s", rec, ts.logs)
		}
	}

	// Clearing one override alone fails the check too; clearing both
	// together does not.
	wantError(t, ts.primary.ClearOverride(t.Context(), "admin"), "midflight: db.primary db-1 differs from db.replica db-2")
	if err := s.Update(t.Context(), "ops", func(tx *Tx) error {
		tx.ClearOverride(ts.primary.Key())
		tx.ClearOverride("db.replica")
		tx.ClearOverride(ts.other.Key())
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	wantValue(t, ts.primary, "db-1", SourceDefault)
	wantValue(t, ts.replica, "db-1", SourceDefault)
	wantValue(t, ts.other, 1, SourceDefault)
	setCalls, _, ops, rejected = ts.delivered(t)
	if want := [][2]string{{"db-1", "db-1"}}; !slices.Equal(setCalls, want) {
		t.Errorf("Set observer called with %q, want %q", setCalls, want)
	}
	if want := []string{"db.primary cleared, db.replica cleared, other cleared ops"}; !slices.Equal(ops, want) {
		t.Errorf("OnOverride reported %q, want %q", ops, want)
	}
	if want := []string{"db.primary/override/set_check"}; !slices.Equal(rejected, want) {
		t.Errorf("rejected %q, want %q", rejected, want)
	}
}

// TestUpdateRefused checks that an update refused for one change, or for
// its values together, changes nothing: no value, source, origin, Status
// or override, no observer call and no OnOverride op. It returns the same
// error as Var.Override, and MetricsHooks.Rejected reports it once with
// its reason, unless it is a program error (an unknown key).
func TestUpdateRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		change   func(ts *tiedSet, tx *Tx)
		is       error  // the error wraps it, if not nil
		key      string // key, source and origin of the first *Error
		src      Source
		origin   string
		msg      []string // substrings of the message
		rejected string   // as reported to Rejected, or ""
		panics   []string // as reported to Panicked
	}{
		{
			name:     "restart-only",
			change:   func(ts *tiedSet, tx *Tx) { tx.Override(ts.port, 8080) },
			is:       ErrRestartOnly,
			key:      "port",
			src:      SourceOverride,
			origin:   "admin",
			msg:      []string{"midflight: port: restart-only: its value changes only on restart (see midflight.Dynamic)"},
			rejected: "port/override/restart_only",
		},
		{
			name:     "restart-only clear",
			change:   func(ts *tiedSet, tx *Tx) { tx.ClearOverride("port") },
			is:       ErrRestartOnly,
			key:      "port",
			src:      SourceOverride,
			origin:   "admin",
			msg:      []string{"midflight: port: restart-only"},
			rejected: "port/override/restart_only",
		},
		{
			name:     "check of a var",
			change:   func(ts *tiedSet, tx *Tx) { tx.Override(ts.other, 101) },
			key:      "other",
			src:      SourceOverride,
			origin:   "admin",
			msg:      []string{"midflight: other: 101 is not between 0 and 100"},
			rejected: "other/override/check",
		},
		{
			name:     "text",
			change:   func(ts *tiedSet, tx *Tx) { tx.Patch("other", "[1]") },
			key:      "other",
			src:      SourceOverride,
			origin:   "admin",
			msg:      []string{"midflight: other: "},
			rejected: "other/override/parse",
		},
		{
			name:     "check of the Set",
			change:   func(ts *tiedSet, tx *Tx) { tx.Patch("db.primary", "db-3") },
			msg:      []string{`midflight: db.primary db-3 differs from db.replica db-2 (read db.primary from override "admin", db.replica from override "admin")`},
			rejected: "/override/set_check",
		},
		{
			name:     "Required",
			change:   func(ts *tiedSet, tx *Tx) { tx.ClearOverride(ts.req.Key()) },
			is:       ErrRequired,
			key:      "req",
			src:      SourceDefault,
			msg:      []string{"midflight: req: required: set it with an override"},
			rejected: "req/override/required",
		},
		{
			name:   "unknown key",
			change: func(ts *tiedSet, tx *Tx) { tx.Patch("nokey", "1") },
			is:     ErrUnknownKey,
			key:    "nokey",
			src:    SourceOverride,
			msg:    []string{`midflight: unknown key "nokey"`},
		},
		{
			name:     "WithClone function",
			change:   func(ts *tiedSet, tx *Tx) { tx.Override(ts.frag, fragile{N: 13}) },
			key:      "frag",
			src:      SourceOverride,
			origin:   "admin",
			msg:      []string{"midflight: frag: panic: clone bug"},
			rejected: "frag/override/panic",
			panics:   []string{"frag/clone"},
		},
		{
			name: "WithEqual function",
			change: func(ts *tiedSet, tx *Tx) {
				ts.eqBomb.Store(true)
				tx.Override(ts.eq, reentryEqual{N: 13, hook: ts.eqHook})
			},
			key:      "eq",
			src:      SourceOverride,
			origin:   "admin",
			msg:      []string{"midflight: admin: eq: panic: equal bug"},
			rejected: "eq/override/panic",
			panics:   []string{"eq/equal"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := newTiedSet(t, true)
			if err := ts.s.Update(t.Context(), "admin", func(tx *Tx) error {
				tx.Override(ts.primary, "db-2")
				tx.Override(ts.replica, "db-2")
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			ts.delivered(t)
			state, enqueued := ts.state(), ts.enqueued()
			ts.rec.mu.Lock()
			ts.rec.panics = nil
			ts.rec.mu.Unlock()

			err := ts.s.Update(t.Context(), "admin", func(tx *Tx) error {
				tx.Override(ts.other, 50) // valid, but must not apply either
				tx.Override(ts.replica, "db-2")
				tc.change(ts, tx)
				return nil
			})
			wantError(t, err, tc.msg...)
			if tc.is != nil && !errors.Is(err, tc.is) {
				t.Errorf("error %v does not wrap %v", err, tc.is)
			}
			for e := range Errors(err) {
				if e.Key != tc.key || e.Source != tc.src || e.Origin != tc.origin {
					t.Errorf("the *Error of %q from %v %q, want %q from %v %q", e.Key, e.Source, e.Origin, tc.key, tc.src, tc.origin)
				}
				break
			}
			if got := ts.state(); got != state {
				t.Errorf("the refused update changed the Set from\n%s\nto\n%s", state, got)
			}
			if got := ts.enqueued(); got != enqueued {
				t.Errorf("the refused update enqueued %d notifications", got-enqueued)
			}
			setCalls, varCalls, ops, rejected := ts.delivered(t)
			if len(setCalls) > 0 || len(varCalls) > 0 || len(ops) > 0 {
				t.Errorf("the refused update called observers %q %q, OnOverride %q", setCalls, varCalls, ops)
			}
			var want []string
			if tc.rejected != "" {
				want = []string{tc.rejected}
			}
			if !slices.Equal(rejected, want) {
				t.Errorf("rejected %q, want %q", rejected, want)
			}
			ts.rec.wantPanics(t, tc.panics...)
		})
	}
}

// TestUpdateFunction checks that an update whose function returns an error
// or panics applies nothing. Update returns the error unchanged, and the
// panic propagates to its caller. The Tx is unusable afterwards.
func TestUpdateFunction(t *testing.T) {
	t.Parallel()
	ts := newTiedSet(t, true)
	state, enqueued := ts.state(), ts.enqueued()
	errStop := errors.New("stop")
	var kept []*Tx
	err := ts.s.Update(t.Context(), "admin", func(tx *Tx) error {
		kept = append(kept, tx)
		tx.Override(ts.other, 5)
		tx.Override(ts.primary, "db-2")
		tx.Override(ts.replica, "db-2")
		return errStop
	})
	if err != errStop {
		t.Errorf("Update returned %v, want the error of its function as it is", err)
	}
	func() {
		defer func() {
			if r := recover(); r != "fn bug" {
				t.Errorf("Update panicked with %v, want the panic of its function", r)
			}
		}()
		ts.s.Update(context.Background(), "admin", func(tx *Tx) error {
			kept = append(kept, tx)
			tx.Override(ts.other, 6)
			panic("fn bug")
		})
		t.Error("Update returned")
	}()
	if got := ts.state(); got != state {
		t.Errorf("the update changed the Set from\n%s\nto\n%s", state, got)
	}
	if got := ts.enqueued(); got != enqueued {
		t.Errorf("the update enqueued %d notifications", got-enqueued)
	}
	if _, _, _, rejected := ts.delivered(t); len(rejected) > 0 {
		t.Errorf("rejected %q", rejected)
	}
	for _, tx := range kept {
		wantPanicMsg(t, "midflight: Tx.Override called after the function given to Set.Update returned", func() { tx.Override(ts.other, 7) })
		wantPanicMsg(t, "midflight: Tx.ClearOverride called after the function given to Set.Update returned", func() { tx.ClearOverride(ts.other.Key()) })
		wantPanicMsg(t, "midflight: Tx.Patch called after the function given to Set.Update returned", func() { tx.Patch("other", "7") })
		wantPanicMsg(t, "midflight: Tx.ClearOverride called after the function given to Set.Update returned", func() { tx.ClearOverride("nokey") })
		wantPanicMsg(t, "midflight: Tx.Apply called after the function given to Set.Update returned", func() { tx.Apply(OverrideOp{Key: "nokey", Clear: true}) })
	}
	wantValue(t, ts.other, 1, SourceDefault)
}

// TestUpdateMisuse checks that misusing Update and Tx panics with a
// message naming the call, and that a Tx used by a goroutine after the
// function returned panics rather than races (with -race).
func TestUpdateMisuse(t *testing.T) {
	t.Parallel()
	ts := newTiedSet(t, true)
	other := New(WithLogger(discard))
	foreign := other.Define("db.primary", "x", "", Dynamic())
	wantPanicMsg(t, "midflight: Set.Update called with a nil function", func() { ts.s.Update(context.Background(), "admin", nil) })
	for _, tc := range []struct {
		msg string
		fn  func(tx *Tx)
	}{
		{"midflight: Tx.Override called with db.primary, a var of another Set", func(tx *Tx) { tx.Override(foreign, "y") }},
		{"midflight: Tx.Override called with a nil Var", func(tx *Tx) { tx.Override((*Var[int])(nil), 1) }},
	} {
		err := ts.s.Update(t.Context(), "admin", func(tx *Tx) error {
			tx.Override(ts.other, 9)
			wantPanicMsg(t, tc.msg, func() { tc.fn(tx) })
			return errors.New("stop")
		})
		wantError(t, err, "stop")
	}
	wantValue(t, ts.other, 1, SourceDefault)
	wantValue(t, foreign, "x", SourceDefault)

	started := make(chan *Tx)
	done := make(chan any)
	go func() {
		tx := <-started
		defer func() { done <- recover() }()
		tx.Override(ts.other, 3)
	}()
	if err := ts.s.Update(t.Context(), "admin", func(tx *Tx) error {
		tx.Override(ts.other, 2)
		started <- tx
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Depending on timing, the goroutine either records its change before
	// the function returns, or panics.
	r := <-done
	switch got := ts.other.Load(); {
	case r == nil && got != 3, r != nil && (got != 2 || r != "midflight: Tx.Override called after the function given to Set.Update returned"):
		t.Errorf("other = %d, goroutine panicked with %v", got, r)
	}
}

// TestUpdateLastWins checks that the last change of a var wins, whatever
// the calls, and gives one op per var in a single OnOverride call, in the
// order of each var's first change.
func TestUpdateLastWins(t *testing.T) {
	t.Parallel()
	ts := newTiedSet(t, true)
	if err := ts.s.Update(t.Context(), "admin", func(tx *Tx) error {
		tx.Override(ts.other, 10)
		tx.Override(ts.primary, "db-9")
		tx.Patch("other", "200") // fails its check, but a later change replaces it
		tx.Override(ts.replica, "db-9")
		tx.ClearOverride(ts.other.Key())
		tx.Override(ts.other, 20)
		tx.ClearOverride(ts.primary.Key())
		tx.Patch("db.primary", "db-2")
		tx.Override(ts.replica, "db-2")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	wantValue(t, ts.other, 20, SourceOverride)
	wantValue(t, ts.primary, "db-2", SourceOverride)
	wantValue(t, ts.replica, "db-2", SourceOverride)
	_, _, ops, _ := ts.delivered(t)
	if want := []string{"other=20, db.primary=db-2, db.replica=db-2 admin"}; !slices.Equal(ops, want) {
		t.Errorf("OnOverride reported %q, want %q", ops, want)
	}
	if err := ts.s.Update(t.Context(), "admin", func(tx *Tx) error {
		tx.Override(ts.other, 30)
		tx.ClearOverride("other")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	wantValue(t, ts.other, 1, SourceDefault)
	if _, _, ops, _ := ts.delivered(t); !slices.Equal(ops, []string{"other cleared admin"}) {
		t.Errorf("OnOverride reported %q, want the clear", ops)
	}
}

// TestUpdateEmpty checks that an update with no change, or that only
// clears vars without an override (restart-only included), succeeds and
// notifies nothing.
func TestUpdateEmpty(t *testing.T) {
	t.Parallel()
	var rec recorder
	s := New(WithLogger(discard), WithMetricsHooks(rec.metrics()))
	a := s.Define("a", 0, "", Dynamic())
	s.Define("port", 80, "")
	var calls int
	s.Observe(t.Context(), func(*Snapshot) { calls++ })
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	calls = 0
	count := func() uint64 {
		s.queueMu.Lock()
		defer s.queueMu.Unlock()
		return s.enqueued
	}
	enqueued := count()
	for _, fn := range []func(*Tx) error{
		func(*Tx) error { return nil },
		func(tx *Tx) error {
			tx.ClearOverride(a.Key())
			tx.ClearOverride("port")
			return nil
		},
	} {
		if err := s.Update(t.Context(), "admin", fn); err != nil {
			t.Fatal(err)
		}
	}
	syncSet(t, s)
	if n := count() - enqueued; n > 0 || calls > 0 {
		t.Errorf("enqueued %d notifications, observer called %d times", n, calls)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.rejected) > 0 {
		t.Errorf("rejected %q", rec.rejected)
	}
}

// TestUpdateUnblocksReload checks overrides that together make every
// Reload fail a Set check, while clearing either alone fails the check
// too. One Update clears both, and the next Reload succeeds.
func TestUpdateUnblocksReload(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{}
	setFile(fsys, "c.yaml", "db: {primary: db-1, replica: db-1, standby: db-3}\n")
	s := New(WithFS(fsys), WithFiles("c.yaml"), WithLogger(discard))
	primary := s.Define("db.primary", "", "", Dynamic())
	replica := s.Define("db.replica", "", "", Dynamic())
	standby := s.Define("db.standby", "", "", Dynamic())
	s.Check(func(snap *Snapshot) error {
		if p, r := primary.In(snap), replica.In(snap); p != r {
			return fmt.Errorf("db.primary %s differs from db.replica %s", p, r)
		}
		if replica.In(snap) == standby.In(snap) {
			return errors.New("db.standby is db.replica")
		}
		return nil
	})
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(t.Context(), "admin", func(tx *Tx) error {
		tx.Override(primary, "db-2")
		tx.Override(replica, "db-2")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The files move the standby to db-2: valid alone and after a
	// restart, but not with the overrides.
	setFile(fsys, "c.yaml", "db: {primary: db-1, replica: db-1, standby: db-2}\n")
	for range 2 {
		wantError(t, s.Reload(t.Context()), `midflight: db.standby is db.replica (read db.primary from override "admin", db.replica from override "admin", db.standby from file "c.yaml:1:45")`)
	}
	wantError(t, primary.ClearOverride(t.Context(), "admin"), "db.primary db-1 differs from db.replica db-2")
	wantError(t, replica.ClearOverride(t.Context(), "admin"), "db.primary db-2 differs from db.replica db-1")
	if err := s.Update(t.Context(), "admin", func(tx *Tx) error {
		tx.ClearOverride(primary.Key())
		tx.ClearOverride(replica.Key())
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, primary, "db-1", SourceFile)
	wantValue(t, replica, "db-1", SourceFile)
	wantValue(t, standby, "db-2", SourceFile)
	if st := s.Status(); !st.OK() {
		t.Errorf("Status %+v", st)
	}
}

// TestUpdateBeforeInit checks that an update made before Init checks each
// change with its var's checks at once, and stages all its changes, or
// none if one fails or the function returns an error. Init applies them
// with the other sources as one update, checked by the Set checks, and
// OnOverride does not report them. Init merges struct var text onto the
// files.
func TestUpdateBeforeInit(t *testing.T) {
	t.Parallel()
	type db struct {
		Host string
		Port int
	}
	fsys := fstest.MapFS{}
	setFile(fsys, "c.yaml", "db: {host: prod.db, port: 5432}\n")
	rec := new(recorder)
	s := New(WithFS(fsys), WithFiles("c.yaml"), WithLogger(discard), WithMetricsHooks(rec.metrics()))
	primary := s.Define("primary", "db-1", "", Dynamic())
	replica := s.Define("replica", "db-1", "", Dynamic())
	port := s.Define("port", 80, "", Between(1, 1000)) // restart-only
	conf := s.Define("db", db{Host: "localhost", Port: 1}, "", Check(func(d db) error {
		if d.Port > 9999 {
			return errors.New("port too high")
		}
		return nil
	}))
	s.Check(func(snap *Snapshot) error {
		if p, r := primary.In(snap), replica.In(snap); p != r {
			return fmt.Errorf("primary %s differs from replica %s", p, r)
		}
		return nil
	})
	var ops opCalls
	s.OnOverride(t.Context(), ops.record)

	before := s.overrides
	wantError(t, s.Update(t.Context(), "deploy", func(tx *Tx) error {
		tx.Override(primary, "db-2")
		tx.Override(port, 5000)
		return nil
	}), "midflight: port: 5000 is not between 1 and 1000")
	wantError(t, s.Update(t.Context(), "deploy", func(tx *Tx) error {
		tx.Override(primary, "db-2")
		tx.Patch("db", "{port: x}")
		return nil
	}), "midflight: db: ")
	if err := s.Update(t.Context(), "deploy", func(tx *Tx) error {
		tx.Override(primary, "db-2")
		return errors.New("stop")
	}); err == nil {
		t.Fatal("no error")
	}
	if s.overrides != before {
		t.Fatal("a failed update before Init was staged")
	}
	if err := s.Update(t.Context(), "deploy", func(tx *Tx) error {
		tx.Override(primary, "db-2")
		tx.Override(replica, "db-2")
		tx.Override(port, 900)
		tx.Patch("db", "{port: 6432}")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	wantValue(t, primary, "db-1", SourceDefault) // until Init
	wantValue(t, port, 80, SourceDefault)
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, primary, "db-2", SourceOverride)
	wantValue(t, replica, "db-2", SourceOverride)
	wantValue(t, port, 900, SourceOverride)
	if got, want := conf.Load(), (db{Host: "prod.db", Port: 6432}); got != want || conf.Info().Origin != "deploy" {
		t.Errorf("db = %+v from %q, want %+v from deploy", got, conf.Info().Origin, want)
	}
	syncSet(t, s)
	ops.want(t) // nothing reported before or at Init
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if want := []string{"port/override/check", "db/override/parse"}; !slices.Equal(rec.rejected, want) {
		t.Errorf("rejected %q, want %q", rec.rejected, want)
	}
}

// TestUpdateBeforeInitChecked checks that Init runs the Set checks on the
// values of an update made before it, as on overrides made before Init.
func TestUpdateBeforeInitChecked(t *testing.T) {
	t.Parallel()
	ts := newTiedSet(t, false)
	if err := ts.s.Update(t.Context(), "deploy", func(tx *Tx) error {
		tx.Override(ts.primary, "db-2")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	wantError(t, ts.s.Init(t.Context()), `midflight: db.primary db-2 differs from db.replica db-1 (read db.primary from override "deploy")`)
	if err := ts.s.Update(t.Context(), "deploy", func(tx *Tx) error {
		tx.Override(ts.replica, "db-2")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.s.Reload(t.Context()); err != nil { // the first successful read applies the staged updates
		t.Fatal(err)
	}
	wantValue(t, ts.primary, "db-2", SourceOverride)
	wantValue(t, ts.replica, "db-2", SourceOverride)
}

// TestUpdateReentrant checks that Update called by a var check, which runs
// while the update lock is held, fails with ErrReentrant and changes
// nothing; TestReentrantUpdate covers the other code an update runs. An
// Update called by an observer succeeds without waiting for the delivery
// in progress.
func TestUpdateReentrant(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	b := s.Define("b", 0, "", Dynamic())
	var inner []error
	c := s.Define("c", 0, "", Dynamic(), Check(func(v int) error {
		if v == 2 {
			inner = append(inner, s.Update(context.Background(), "check", func(tx *Tx) error { tx.Override(a, 2); return nil }))
		}
		return nil
	}))
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	reentryWithin(t, "Update", func() {
		if err := s.Update(context.Background(), "admin", func(tx *Tx) error { tx.Override(c, 2); return nil }); err != nil {
			t.Error(err)
		}
	})
	if len(inner) != 1 {
		t.Fatalf("inner updates %v, want 1", inner)
	}
	for _, err := range inner {
		if !errors.Is(err, ErrReentrant) {
			t.Errorf("Update by a check returned %v, want ErrReentrant", err)
		}
		wantError(t, err, "midflight: Update called during an update, by a check or other code that the update runs: it would deadlock")
	}
	wantValue(t, a, 0, SourceDefault)

	// An observer may make an update; the delivery goroutine delivers it
	// once the observer returns.
	errs := make(chan error, 1)
	b.Observe(t.Context(), func(c Change[int]) {
		if c.Value == 5 {
			errs <- s.Update(context.Background(), "observer", func(tx *Tx) error { tx.Override(a, 5); return nil })
		}
	})
	var seen []int
	a.Observe(t.Context(), func(c Change[int]) { seen = append(seen, c.Value) })
	if err := s.Update(t.Context(), "admin", func(tx *Tx) error { tx.Override(b, 5); return nil }); err != nil {
		t.Fatal(err)
	}
	reentryWithin(t, "Update by an observer", func() {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	})
	syncSet(t, s)
	wantValue(t, a, 5, SourceOverride)
	if !slices.Equal(seen, []int{0, 5}) {
		t.Errorf("observer of a called with %v", seen)
	}
}

// TestUpdateGroup checks that Update changes Group fields together, as a
// group check requires: one field set through its var (Group.Var), and
// one bound from its usage tag, through its key.
func TestUpdateGroup(t *testing.T) {
	t.Parallel()
	type pool struct {
		Min int `usage:"min"`
		Max int `usage:"max"`
	}
	s := New(WithLogger(discard))
	def := pool{Min: 1, Max: 2}
	g := s.Bind("pool", &def, Field(&def.Min, "", Dynamic()))
	g.Check(func(p pool) error {
		if p.Min > p.Max {
			return errors.New("min exceeds max")
		}
		return nil
	})
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Max is restart-only, since it is bound from its tag alone.
	wantError(t, s.Update(t.Context(), "admin", func(tx *Tx) error {
		tx.Override(g.Var(&def.Min), 5)
		tx.Patch("pool.max", "10")
		return nil
	}), "midflight: pool.max: restart-only")
	wantError(t, g.Var(&def.Min).Override(t.Context(), 5, "admin"), "midflight: pool: min exceeds max")
	if err := s.Update(t.Context(), "admin", func(tx *Tx) error {
		tx.Override(g.Var(&def.Min), 2)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := g.Load(); got != (pool{Min: 2, Max: 2}) {
		t.Errorf("group = %+v", got)
	}
}

// TestUpdateSecrets checks that the values of secret and Redacted vars do
// not show in the errors, logs or panics of an update, failed or not, nor
// in the panic of an OnOverride function. The ops given to OnOverride do
// carry them, so a peer can replay them.
func TestUpdateSecrets(t *testing.T) {
	t.Parallel()
	const secret = "hunter2"
	type creds struct {
		User     string
		Password Redacted[string]
	}
	var logs syncBuffer
	var rec recorder
	s := New(WithLogger(textLogger(&logs, true)), WithMetricsHooks(rec.metrics()), WithClone(fragile.Clone))
	token := s.Define("token", "t0", "", Secret(), Dynamic(), Check(func(v string) error {
		if strings.HasPrefix(v, "bad") {
			return fmt.Errorf("bad token %q", v)
		}
		return nil
	}))
	other := s.Define("token2", "t0", "", Secret(), Dynamic())
	pass := s.Define("pass", Redact("p0"), "", Dynamic())
	pin := s.Define("pin", Redact(0), "", Dynamic())
	cr := s.Define("creds", creds{User: "u"}, "", Dynamic())
	frag := s.Define("frag", fragile{}, "", Secret(), Dynamic())
	s.Check(func(snap *Snapshot) error {
		if token.In(snap) != other.In(snap) {
			return fmt.Errorf("token %s differs from token2 %s", token.In(snap), other.In(snap))
		}
		return nil
	})
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var shown []OverrideOp // OnOverride ops, appended on the delivery goroutine
	s.OnOverride(t.Context(), func(_ string, ops []OverrideOp) { shown = append(shown, ops...) })
	s.OnOverride(t.Context(), func(_ string, ops []OverrideOp) { panic(fmt.Sprintf("hook saw %+v", ops)) })
	var errs []error
	for _, fn := range []func(tx *Tx){
		func(tx *Tx) { tx.Override(token, "bad"+secret) },
		func(tx *Tx) { tx.Patch("token", "bad"+secret) },
		func(tx *Tx) { tx.Patch("pin", "["+secret) },
		func(tx *Tx) { tx.Override(token, secret) }, // fails the Set check
		func(tx *Tx) { tx.Patch("pin", secret) },
		func(tx *Tx) { tx.Override(frag, fragile{N: 13}) },
	} {
		errs = append(errs, s.Update(t.Context(), "admin", func(tx *Tx) error { fn(tx); return nil }))
	}
	if err := s.Update(t.Context(), "admin", func(tx *Tx) error {
		tx.Override(token, secret)
		tx.Override(other, secret)
		tx.Override(pass, Redact(secret))
		tx.Override(pin, Redact(7))
		tx.Patch("creds", "{password: "+secret+"}")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	for i, err := range errs {
		if err == nil || strings.Contains(err.Error(), secret) || strings.Contains(fmt.Sprintf("%+v", err), secret) {
			t.Errorf("error %d: %v", i, err)
		}
		if p, ok := panicOf(err); ok && (strings.Contains(fmt.Sprint(p.Value), secret) || len(p.Stack) > 0) {
			t.Errorf("panic %d not redacted: %v", i, p.Value)
		}
	}
	if strings.Contains(logs.String(), secret) {
		t.Errorf("secret in the logs:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "midflight: OnOverride function panicked, override applied") {
		t.Errorf("no log of the panic of OnOverride:\n%s", logs.String())
	}
	want := []OverrideOp{replace("token", secret), replace("token2", secret), replace("pass", secret), replace("pin", "7"),
		patchOp("creds", "{password: "+secret+"}")}
	if !slices.Equal(shown, want) {
		t.Errorf("OnOverride got %+v, want %+v", shown, want)
	}
	if token.Load() != secret || pass.Load().Reveal() != secret || cr.Load().Password.Reveal() != secret {
		t.Error("the update was not applied")
	}
}

// TestUpdateConcurrent checks, with -race, that concurrent Updates and
// overrides on one Set each apply whole. A Set observer and Snapshot
// readers always see primary equal to replica (only Update changes them),
// and the final values come from one of the updates.
func TestUpdateConcurrent(t *testing.T) {
	t.Parallel()
	ts := newTiedSet(t, true)
	var bad sync.Map
	ts.s.Observe(t.Context(), func(snap *Snapshot) {
		if p, r := ts.primary.In(snap), ts.replica.In(snap); p != r {
			bad.Store(p+"/"+r, true)
		}
	})
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Go(func() {
			for i := range 50 {
				v := fmt.Sprintf("db-%d-%d", g, i)
				if err := ts.s.Update(context.Background(), fmt.Sprint("g", g), func(tx *Tx) error {
					tx.Override(ts.primary, v)
					tx.Patch("db.replica", v)
					tx.Override(ts.other, i)
					return nil
				}); err != nil {
					t.Error(err)
					return
				}
				if err := ts.other.Override(context.Background(), i%100, "single"); err != nil {
					t.Error(err)
					return
				}
				if i%10 == 0 {
					if err := ts.s.Update(context.Background(), "clear", func(tx *Tx) error {
						tx.ClearOverride(ts.primary.Key())
						tx.ClearOverride("db.replica")
						return nil
					}); err != nil {
						t.Error(err)
						return
					}
				}
			}
		})
		wg.Go(func() {
			for range 200 {
				snap := ts.s.Snapshot()
				if p, r := ts.primary.In(snap), ts.replica.In(snap); p != r {
					bad.Store(p+"/"+r, true)
				}
			}
		})
	}
	wg.Wait()
	syncSet(t, ts.s)
	bad.Range(func(k, _ any) bool {
		t.Errorf("primary and replica seen as %s", k)
		return true
	})
	if p, r := ts.primary.Info(), ts.replica.Info(); p.Value != r.Value || p.Origin != r.Origin {
		t.Errorf("primary %+v, replica %+v", p, r)
	}
}

// TestUpdateLogsNoValues checks that an update's trace record names its
// origin and var count, not values.
func TestUpdateLogsNoValues(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	s := New(WithLogger(textLogger(&logs, true)))
	a := s.Define("a", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(t.Context(), "admin", func(tx *Tx) error { tx.Override(a, 4242); return nil }); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	got := logs.String()
	if !strings.Contains(got, `level=DEBUG-4 msg="midflight: updating vars" origin=admin vars=1`) {
		t.Errorf("no trace of the update:\n%s", got)
	}
	for line := range strings.Lines(got) {
		if strings.Contains(line, "4242") && !strings.Contains(line, "midflight: value changed") {
			t.Errorf("value in a record: %s", line)
		}
	}
}

// TestUpdateManyVars checks that an update setting many vars twice
// applies each var's last change and reports them in one call in the
// order of their first change. It used to take seconds, when record
// scanned the changes; finding a var's change in constant time makes it
// about as fast as defining the vars.
func TestUpdateManyVars(t *testing.T) {
	t.Parallel()
	const n = 10000
	s := New(WithLogger(discard))
	vars := make([]*Var[int], n)
	for i := range vars {
		vars[i] = s.Define("v"+strconv.Itoa(i), 0, "", Dynamic())
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var calls opCalls
	s.OnOverride(context.Background(), calls.record)
	if err := s.Update(t.Context(), "admin", func(tx *Tx) error {
		for i := n - 1; i >= 0; i-- {
			tx.Override(vars[i], -1)
		}
		for i, v := range vars {
			tx.Override(v, i)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	for i, v := range vars {
		if got := v.Load(); got != i {
			t.Fatalf("%s = %d, want %d", v.Key(), got, i)
		}
	}
	got := calls.take()
	if len(got) != 1 || len(got[0].ops) != n {
		t.Fatalf("got %d calls, want 1 with %d ops", len(got), n)
	}
	for i, op := range got[0].ops {
		if want := replace("v"+strconv.Itoa(n-1-i), strconv.Itoa(n-1-i)); op != want {
			t.Fatalf("op %d = %+v, want %+v", i, op, want)
		}
	}
}

// BenchmarkUpdate measures an update of k vars, which costs O(k).
func BenchmarkUpdate(b *testing.B) {
	for _, k := range []int{10, 100, 1000, 10000} {
		b.Run(strconv.Itoa(k), func(b *testing.B) {
			s := New(WithLogger(discard))
			vars := make([]*Var[int], k)
			for i := range vars {
				vars[i] = s.Define("v"+strconv.Itoa(i), 0, "", Dynamic())
			}
			if err := s.Init(b.Context()); err != nil {
				b.Fatal(err)
			}
			for i := 0; b.Loop(); i++ {
				err := s.Update(b.Context(), "bench", func(tx *Tx) error {
					for _, v := range vars {
						tx.Override(v, i)
					}
					return nil
				})
				if err != nil {
					b.Fatal(err)
				}
			}
			syncSet(b, s)
		})
	}
}
