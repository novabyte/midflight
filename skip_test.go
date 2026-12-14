// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// TestSetCheckSkip checks that an update skips a Set check whose last run
// passed when none of the vars it read with In in that run changes. The
// check runs when one of them changes, when its last run failed, when it
// read no var, and when a value it read makes it read more vars. Before,
// every update ran every check.
func TestSetCheckSkip(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	b := s.Define("b", 0, "", Dynamic())
	c := s.Define("c", 0, "", Dynamic())
	type group struct {
		N int `usage:"n"`
	}
	var def group
	g := s.Bind("g", &def, Field(&def.N, "n", Dynamic()))
	n := g.Var(&def.N)
	calls := map[string]int{}
	s.Check(func(snap *Snapshot) error {
		calls["a"]++
		if a.In(snap) < 0 {
			return errors.New("a is negative")
		}
		if a.In(snap) > 10 && c.In(snap) > 10 { // reads c only for a above 10
			return errors.New("a and c above 10")
		}
		return nil
	})
	s.Check(func(*Snapshot) error {
		calls["none"]++
		return nil
	})
	g.Check(func(v group) error {
		calls["group"]++
		if v.N < 0 {
			return errors.New("n is negative")
		}
		return nil
	})
	want := map[string]int{}
	step := func(what string, err error, ran ...string) {
		t.Helper()
		if err != nil && !strings.HasPrefix(what, "refused: ") {
			t.Fatalf("%s: %v", what, err)
		}
		if err == nil && strings.HasPrefix(what, "refused: ") {
			t.Fatalf("%s: no error", what)
		}
		for _, name := range ran {
			want[name]++
		}
		if !maps.Equal(calls, want) {
			t.Fatalf("%s: calls %v, want %v", what, calls, want)
		}
	}
	step("Init", s.Init(t.Context()), "a", "none", "group")
	step("override of b", b.Override(t.Context(), 1, "admin"), "none")
	step("override of a", a.Override(t.Context(), 1, "admin"), "a", "none")
	step("same override of a", a.Override(t.Context(), 1, "admin"), "none") // the same value, a new state
	step("override of c", c.Override(t.Context(), 5, "admin"), "none")
	step("override of n", n.Override(t.Context(), 1, "admin"), "none", "group")
	step("refused: override of a", a.Override(t.Context(), -1, "admin"), "a", "none")
	// The last run failed, so the check runs, though a is unchanged.
	step("override of b after a failure", b.Override(t.Context(), 2, "admin"), "a", "none")
	step("override of b once passed", b.Override(t.Context(), 3, "admin"), "none")
	step("override of a above 10", a.Override(t.Context(), 11, "admin"), "a", "none") // reads c, 5
	step("override of c", c.Override(t.Context(), 7, "admin"), "a", "none")
	step("refused: override of c above 10", c.Override(t.Context(), 30, "admin"), "a", "none")
	step("clear of b", b.ClearOverride(t.Context(), "admin"), "a", "none")
	step("clear of b again", b.ClearOverride(t.Context(), "admin"), "none")
	step("update of b and n", s.Update(t.Context(), "admin", func(tx *Tx) error {
		tx.Override(b, 4)
		tx.Override(n, 2)
		return nil
	}), "none", "group")
	step("refused: update of n", s.Update(t.Context(), "admin", func(tx *Tx) error {
		tx.Override(n, -2)
		return nil
	}), "none", "group")
	step("override of b after a failed group", b.Override(t.Context(), 5, "admin"), "none", "group")
}

// TestSetCheckSkipRefused checks that a check that passed on the values of
// an update that another check refused runs again on the next update. The
// values it read are now the running ones, not those it passed on.
func TestSetCheckSkipRefused(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	b := s.Define("b", 0, "", Dynamic())
	c := s.Define("c", 0, "", Dynamic())
	var first int
	s.Check(func(snap *Snapshot) error {
		first++
		if a.In(snap) == 0 && b.In(snap) > 5 { // b alone may not exceed 5
			return errors.New("b above 5 while a is 0")
		}
		return nil
	})
	s.Check(func(snap *Snapshot) error {
		if a.In(snap) == 7 {
			return errors.New("a is 7")
		}
		return nil
	})
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The first check passes on a 7, the second refuses it.
	wantError(t, a.Override(t.Context(), 7, "admin"), "a is 7")
	before := first
	// The first check passed on a 7, but a is 0: it must run on b 6.
	wantError(t, b.Override(t.Context(), 6, "admin"), "b above 5 while a is 0")
	if first != before+1 {
		t.Errorf("the first check ran %d times, want 1", first-before)
	}
	if err := c.Override(t.Context(), 1, "admin"); err != nil {
		t.Fatal(err)
	}
	wantValue(t, b, 0, SourceDefault)
}

// TestSetCheckSkipRestart checks that a reload runs every check on the
// values of a restart, also a check that the running values skip. A check
// skipped by a reload runs on the next update once a value it read changes.
func TestSetCheckSkipRestart(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{"c.yaml": {Data: []byte("a: 1\nb: 1\n")}}
	s := New(WithFS(fsys), WithFiles("c.yaml"), WithLogger(discard))
	a := s.Define("a", 0, "") // restart-only
	b := s.Define("b", 0, "", Dynamic())
	other := s.Define("other", 0, "", Dynamic())
	var calls, restarts int
	s.Check(func(snap *Snapshot) error {
		calls++
		if b.In(snap) >= 5 {
			return fmt.Errorf("b %d is 5 or more", b.In(snap))
		}
		return nil
	})
	s.Check(func(snap *Snapshot) error {
		restarts++
		if a.In(snap) > b.In(snap)+1 {
			return fmt.Errorf("a %d exceeds b %d by more than 1", a.In(snap), b.In(snap))
		}
		return nil
	})
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := b.Override(t.Context(), 2, "admin"); err != nil {
		t.Fatal(err)
	}
	calls, restarts = 0, 0
	// The running b stays 2, the override, so the running values skip the
	// first check. A restart loses the override and gives b 7.
	fsys["c.yaml"].Data = []byte("a: 1\nb: 7\nother: 1\n")
	wantError(t, s.Reload(t.Context()), "midflight: after a restart: b 7 is 5 or more")
	if calls != 1 {
		t.Errorf("the first check ran %d times, want once, on the values of a restart", calls)
	}
	wantValue(t, other, 0, SourceDefault)

	// The running values keep the old value of the restart-only a, and a
	// restart applies the new one. Both run the second check, because the
	// state of a holds the pending value. The running values skip the first
	// check, which reads only b.
	fsys["c.yaml"].Data = []byte("a: 5\nb: 3\n")
	calls, restarts = 0, 0
	wantError(t, s.Reload(t.Context()), "midflight: after a restart: a 5 exceeds b 3 by more than 1")
	if calls != 1 || restarts != 2 {
		t.Errorf("the checks ran %d and %d times, want once and twice", calls, restarts)
	}
	if err := b.ClearOverride(t.Context(), "admin"); err != nil {
		t.Fatal(err)
	}
	fsys["c.yaml"].Data = []byte("a: 3\nb: 3\nother: 2\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, a, 1, SourceFile)
	wantValue(t, b, 3, SourceFile)
	wantValue(t, other, 2, SourceFile)
	if info := a.Info(); !info.RestartRequired {
		t.Errorf("a: %+v, want a restart required", info)
	}
	// The first check passed on the running b 3, so an update of other
	// skips it and one of b runs it.
	calls = 0
	if err := other.Override(t.Context(), 5, "admin"); err != nil {
		t.Fatal(err)
	}
	wantError(t, b.Override(t.Context(), 5, "admin"), "midflight: b 5 is 5 or more")
	if calls != 1 {
		t.Errorf("the first check ran %d times, want once", calls)
	}
}

// TestSetCheckSkipRandom checks that skipping checks never changes the
// outcome of an update. Two Sets get the same random updates: overrides,
// clears, Set.Update, and reloads of files that also change restart-only
// vars. One Set forgets the runs of its checks before each update, so it
// runs them all, as before. Both must give the same errors and values. The
// checks read some vars only for some values.
func TestSetCheckSkipRandom(t *testing.T) {
	t.Parallel()
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	rng := rand.New(rand.NewPCG(seed, seed))
	const nvars = 6
	type twin struct {
		s    *Set
		fsys fstest.MapFS
		vars []*Var[int]
	}
	file := func() []byte {
		var b strings.Builder
		for i := range nvars {
			if rng.IntN(3) > 0 {
				fmt.Fprintf(&b, "v%d: %d\n", i, rng.IntN(6))
			}
		}
		return []byte(b.String())
	}
	initial := file()
	newTwin := func() *twin {
		tw := &twin{fsys: fstest.MapFS{"c.yaml": {Data: initial}}}
		tw.s = New(WithFS(tw.fsys), WithFiles("c.yaml"), WithLogger(discard))
		for i := range nvars {
			var opts []VarOption
			if i%3 != 2 {
				opts = append(opts, Dynamic())
			}
			tw.vars = append(tw.vars, tw.s.Define(fmt.Sprintf("v%d", i), 0, "", opts...))
		}
		v := tw.vars
		tw.s.Check(func(snap *Snapshot) error {
			if v[0].In(snap) > 3 && v[1].In(snap) > 3 {
				return errors.New("v0 and v1 above 3")
			}
			return nil
		})
		tw.s.Check(func(snap *Snapshot) error {
			if v[2].In(snap) == 0 {
				return nil
			}
			if v[3].In(snap) > v[2].In(snap)+2 {
				return errors.New("v3 too far above v2")
			}
			return nil
		})
		tw.s.Check(func(snap *Snapshot) error {
			if v[4].In(snap)+v[5].In(snap)+v[1].In(snap) > 12 {
				return errors.New("v4+v5+v1 above 12")
			}
			return nil
		})
		return tw
	}
	skipping, full := newTwin(), newTwin()
	errText := func(err error) string {
		if err == nil {
			return ""
		}
		return err.Error()
	}
	for i, tw := range []*twin{skipping, full} {
		if err := tw.s.Init(t.Context()); err != nil {
			t.Logf("Init of set %d: %v", i, err)
		}
	}
	for step := range 400 {
		var desc string
		var op func(tw *twin) error
		switch k, value := rng.IntN(nvars), rng.IntN(8); rng.IntN(5) {
		case 0:
			desc = fmt.Sprintf("override v%d %d", k, value)
			op = func(tw *twin) error { return tw.vars[k].Override(context.Background(), value, "admin") }
		case 1:
			desc = fmt.Sprintf("clear v%d", k)
			op = func(tw *twin) error { return tw.vars[k].ClearOverride(context.Background(), "admin") }
		case 2:
			k2, value2 := rng.IntN(nvars), rng.IntN(8)
			desc = fmt.Sprintf("update v%d %d, v%d %d", k, value, k2, value2)
			op = func(tw *twin) error {
				return tw.s.Update(context.Background(), "admin", func(tx *Tx) error {
					tx.Override(tw.vars[k], value)
					if k2 != k {
						tx.Override(tw.vars[k2], value2)
					}
					return nil
				})
			}
		default:
			data := file()
			desc = fmt.Sprintf("reload %q", data)
			op = func(tw *twin) error {
				tw.fsys["c.yaml"].Data = data
				return tw.s.Reload(t.Context())
			}
		}
		for _, c := range full.s.checks {
			c.passed = false // run them all
		}
		got, want := errText(op(skipping)), errText(op(full))
		if got != want {
			t.Fatalf("step %d, %s: error %q, want %q", step, desc, got, want)
		}
		for i := range nvars {
			gs, ws := skipping.vars[i].Info(), full.vars[i].Info()
			if gs.Value != ws.Value || gs.Source != ws.Source || gs.RestartRequired != ws.RestartRequired {
				t.Fatalf("step %d, %s: v%d %+v, want %+v", step, desc, i, gs, ws)
			}
		}
	}
}
