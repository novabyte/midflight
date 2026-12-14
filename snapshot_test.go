// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestSnapshot checks that a Snapshot keeps its values after updates, that
// Snapshot returns the same one until an update, and that In panics for a
// var of another Set or one defined after the Snapshot was taken.
func TestSnapshot(t *testing.T) {
	t.Parallel()
	path := writeFile(t, "a: 1\nb: x\n")
	s := New(WithFiles(path), WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	b := s.Define("b", "", "", Dynamic())
	early := s.Snapshot()
	late := s.Define("late", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}

	snap := s.Snapshot()
	if a.In(snap) != 1 || b.In(snap) != "x" || late.In(snap) != 0 {
		t.Errorf("snapshot: a=%d b=%q late=%d", a.In(snap), b.In(snap), late.In(snap))
	}
	if again := s.Snapshot(); again != snap {
		t.Error("Snapshot changed without an update")
	}
	a.Override(t.Context(), 2, "")
	if a.In(snap) != 1 {
		t.Errorf("a snapshot changed: a=%d", a.In(snap))
	}
	if now := s.Snapshot(); now == snap || a.In(now) != 2 || b.In(now) != "x" {
		t.Errorf("new snapshot: a=%d b=%q", a.In(now), b.In(now))
	}
	if a.In(early) != 0 {
		t.Errorf("snapshot before Init: a=%d", a.In(early))
	}

	other := New(WithLogger(discard)).Define("a", 0, "", Dynamic())
	for name, fn := range map[string]func(){
		"other Set":     func() { other.In(snap) },
		"defined later": func() { late.In(early) },
	} {
		func() {
			defer func() {
				if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), "is not in the Snapshot") {
					t.Errorf("%s: recovered %v", name, r)
				}
			}()
			fn()
		}()
	}
}

// TestSnapshotAllocs checks that Snapshot and In allocate nothing.
func TestSnapshotAllocs(t *testing.T) {
	// Not parallel: AllocsPerRun counts the allocations of the whole process.
	s := New(WithLogger(discard))
	a := s.Define("a", 1, "", Dynamic())
	b := s.Define("b", "x", "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := testing.AllocsPerRun(100, func() {
		snap := s.Snapshot()
		_, _ = a.In(snap), b.In(snap)
	}); n != 0 {
		t.Errorf("Snapshot and In allocate %v times", n)
	}
}

// TestSnapshotConsistent checks that readers never see a Snapshot, or a
// listing of Set.All, with only some values of a Reload.
func TestSnapshotConsistent(t *testing.T) {
	t.Parallel()
	path := writeFile(t, "a: 0\nb: 0\nc: 0\n")
	s := New(WithFiles(path), WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	b := s.Define("b", 0, "", Dynamic())
	c := s.Define("c", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var readers sync.WaitGroup
	done := make(chan struct{})
	for range 4 {
		readers.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				snap := s.Snapshot()
				if va, vb, vc := a.In(snap), b.In(snap), c.In(snap); va != vb || vb != vc {
					t.Errorf("inconsistent snapshot: a=%d b=%d c=%d", va, vb, vc)
					return
				}
				var listed []any
				for info := range s.All() {
					listed = append(listed, info.Value)
				}
				if listed[0] != listed[1] || listed[1] != listed[2] {
					t.Errorf("inconsistent listing: %v", listed)
					return
				}
			}
		})
	}
	for i := 1; i <= 200; i++ {
		replaceFile(t, path, fmt.Sprintf("a: %d\nb: %d\nc: %d\n", i, i, i))
		if err := s.Reload(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	close(done)
	readers.Wait()
}

// newPoolSet returns an initialized Set with the vars pool.min and pool.max
// and a check that min does not exceed max. It reads them from a file with
// min 1 and max 10.
func newPoolSet(t *testing.T) (s *Set, lo, hi *Var[int], path string) {
	t.Helper()
	path = writeFile(t, "pool: {min: 1, max: 10}\n")
	s = New(WithFiles(path), WithLogger(discard))
	lo = s.Define("pool.min", 0, "", Dynamic())
	hi = s.Define("pool.max", 0, "", Dynamic())
	s.Check(func(snap *Snapshot) error {
		if lo.In(snap) > hi.In(snap) {
			return fmt.Errorf("pool.min %d exceeds pool.max %d", lo.In(snap), hi.In(snap))
		}
		return nil
	})
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	return s, lo, hi, path
}

// TestSetCheck checks that a Set check refuses overrides, clears, reloads,
// flags and Init values that fail it, reads the proposed values through In,
// turns a panic into the error of the update, and panics if added after
// Init.
func TestSetCheck(t *testing.T) {
	t.Parallel()
	t.Run("override", func(t *testing.T) {
		t.Parallel()
		s, lo, hi, _ := newPoolSet(t)
		wantError(t, hi.Override(t.Context(), 0, "admin"), "midflight: pool.min 1 exceeds pool.max 0")
		wantError(t, patch(s, "pool.min", "11", "admin"), "midflight: pool.min 11 exceeds pool.max 10")
		wantValue(t, lo, 1, SourceFile)
		wantValue(t, hi, 10, SourceFile)
		if err := hi.Override(t.Context(), 50, "admin"); err != nil {
			t.Fatal(err)
		}
		if err := lo.Override(t.Context(), 40, "admin"); err != nil {
			t.Fatal(err)
		}
		// Clearing the override of max would reveal 10, below min.
		wantError(t, hi.ClearOverride(t.Context(), "admin"), "midflight: pool.min 40 exceeds pool.max 10")
		wantError(t, clearKey(s, "pool.max", "admin"), "midflight: pool.min 40 exceeds pool.max 10")
		wantValue(t, hi, 50, SourceOverride)
		if err := lo.ClearOverride(t.Context(), "admin"); err != nil {
			t.Fatal(err)
		}
		if err := hi.ClearOverride(t.Context(), "admin"); err != nil {
			t.Fatal(err)
		}
		wantValue(t, hi, 10, SourceFile)
	})

	t.Run("reload", func(t *testing.T) {
		t.Parallel()
		s, lo, hi, path := newPoolSet(t)
		replaceFile(t, path, "pool: {min: 20, max: 10}\n")
		wantError(t, s.Reload(t.Context()), "midflight: pool.min 20 exceeds pool.max 10")
		wantValue(t, lo, 1, SourceFile)
		// The refused file version is kept with the override count. Watch
		// reads that version again only after an override is made or
		// cleared, since the override may be why the check failed (see
		// TestWatchRetriesSetCheck).
		refusal := func() (size int64, refused bool, at, overrides uint64) {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.files[0].info.Size(), s.checkRefused, s.refusedAt, s.overrides
		}
		if size, refused, at, n := refusal(); size != int64(len("pool: {min: 20, max: 10}\n")) || !refused || at != n {
			t.Errorf("after a refusal: size %d, refused %v at %d of %d overrides", size, refused, at, n)
		}
		replaceFile(t, path, "pool: {min: 20, max: 30}\n")
		if err := s.Reload(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantValue(t, lo, 20, SourceFile)
		wantValue(t, hi, 30, SourceFile)
		if _, refused, _, _ := refusal(); refused {
			t.Error("refusal kept after a successful reload")
		}
	})

	t.Run("flags", func(t *testing.T) {
		t.Parallel()
		flags := newFlags()
		path := writeFile(t, "pool: {min: 1, max: 10}\n")
		s := New(WithFiles(path), WithFlags(flags), WithLogger(discard))
		lo := s.Define("pool.min", 0, "", Dynamic())
		hi := s.Define("pool.max", 0, "", Dynamic())
		s.Check(func(snap *Snapshot) error {
			if lo.In(snap) > hi.In(snap) {
				return fmt.Errorf("pool.min %d exceeds pool.max %d", lo.In(snap), hi.In(snap))
			}
			return nil
		})
		// Flags are checked by Init, with the other sources.
		if err := flags.Parse([]string{"-pool.min=11"}); err != nil {
			t.Fatal(err)
		}
		if err := s.Init(t.Context()); err == nil || err.Error() != `midflight: pool.min 11 exceeds pool.max 10 (read pool.min from flag "-pool.min", pool.max from file `+strconv.Quote(path+":1:21")+`)` {
			t.Errorf("Init: %v", err)
		}
		wantValue(t, lo, 0, SourceDefault)
		if err := flags.Set("pool.min", "5"); err != nil { // until the sources are read
			t.Fatal(err)
		}
		if err := s.Reload(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantValue(t, lo, 5, SourceFlag)
		wantError(t, flags.Set("pool.min", "6"), "flags are read once")
		wantValue(t, lo, 5, SourceFlag)
	})

	t.Run("init", func(t *testing.T) {
		t.Parallel()
		path := writeFile(t, "pool: {min: 20, max: 10}\n")
		s := New(WithFiles(path), WithLogger(discard))
		lo := s.Define("pool.min", 0, "", Dynamic())
		hi := s.Define("pool.max", 0, "", Dynamic())
		s.Check(func(snap *Snapshot) error {
			if lo.In(snap) > hi.In(snap) {
				return errors.New("min exceeds max")
			}
			return nil
		})
		s.Check(func(snap *Snapshot) error {
			if hi.In(snap) < 15 {
				return errors.New("max below 15")
			}
			return nil
		})
		err := s.Init(t.Context())
		wantError(t, err, "midflight: min exceeds max", "midflight: max below 15")
		wantValue(t, lo, 0, SourceDefault)
		wantValue(t, hi, 0, SourceDefault)
	})

	t.Run("proposed values", func(t *testing.T) {
		t.Parallel()
		s := New(WithLogger(discard))
		a := s.Define("a", 1, "", Dynamic())
		var seen []string
		s.Check(func(snap *Snapshot) error {
			// In reads the proposed value, Snapshot the current one.
			seen = append(seen, fmt.Sprintf("%d %d %s", a.In(snap), a.In(s.Snapshot()), a))
			for range s.All() {
			}
			return nil
		})
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		a.Override(t.Context(), 2, "")
		if want := []string{"1 1 1", "2 1 1"}; !equal(seen, want) {
			t.Errorf("seen %q, want %q", seen, want)
		}
	})

	t.Run("panic", func(t *testing.T) {
		t.Parallel()
		var r recorder
		path := writeFile(t, "a: 1\n")
		s := New(WithFiles(path), WithLogger(discard), WithMetricsHooks(r.metrics()))
		a := s.Define("a", 0, "", Dynamic())
		other, boomAt := 0, 13
		s.Check(func(*Snapshot) error { other++; return nil })
		s.Check(func(snap *Snapshot) error {
			if a.In(snap) == boomAt {
				panic("boom")
			}
			return nil
		})
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		err := a.Override(t.Context(), 13, "admin")
		wantPanic(t, err, "boom", "", "")
		wantError(t, err, `midflight: panic: boom (read a from override "admin")`)
		wantValue(t, a, 1, SourceFile)
		if other != 2 {
			t.Errorf("the other check ran %d times, want 2", other)
		}

		replaceFile(t, path, "a: 13\n")
		wantPanic(t, s.Reload(t.Context()), "boom", "", "")
		wantValue(t, a, 1, SourceFile)
		if err := a.Override(t.Context(), 2, "admin"); err != nil { // nothing left locked
			t.Fatal(err)
		}
		boomAt = 1
		wantPanic(t, a.ClearOverride(t.Context(), "admin"), "boom", "", "") // would reveal 1
		wantValue(t, a, 2, SourceOverride)
		r.wantPanics(t, "/set_check", "/set_check", "/set_check")
		r.mu.Lock()
		defer r.mu.Unlock()
		if want := []string{"a/override/panic", "a/override/panic"}; !slices.Equal(r.rejected, want) {
			t.Errorf("rejected %q, want %q", r.rejected, want)
		}
	})

	t.Run("after Init", func(t *testing.T) {
		t.Parallel()
		s := New(WithLogger(discard))
		s.Init(t.Context())
		defer func() {
			if r := recover(); r != "midflight: Check called after Init" {
				t.Errorf("recovered %v", r)
			}
		}()
		s.Check(func(*Snapshot) error { return nil })
	})

}

// TestSetCheckLoad checks that a Set check that reads with Var.Load or
// Group.Load, which return the running values instead of those of the
// update, fails the first successful read of the sources (Init, or a Reload
// after a failed Init), whatever the form of the check, and every later
// update whose run calls Load, with an error that shows neither the check's
// own error nor a value. Load called by other goroutines during a check
// does not fail it. Before, a call after the first read went unnoticed, and
// the check's error could show the running value of a secret.
func TestSetCheckLoad(t *testing.T) {
	t.Parallel()
	type vars struct {
		a, b *Var[int]
		g    *Group[bindCfg]
		s    *Set
	}
	newSet := func(add func(v vars)) vars {
		s := New(WithLogger(discard))
		def := bindCfg{URL: "x"}
		v := vars{s: s, a: s.Define("a", 1, "", Dynamic()), b: s.Define("b", 2, "", Dynamic()), g: s.Bind("db", &def, Field(&def.URL, ""), Skip(&def.MaxConns), Skip(&def.Timeout), Skip(&def.Hosts), Skip(&def.Note))}
		add(v)
		return v
	}
	const hint = "with Load, which returns the running value instead of the value of the update: "
	for _, tt := range []struct {
		name string
		add  func(v vars)
		want string
	}{
		{"Var.Load", func(v vars) {
			v.s.Check(func(*Snapshot) error {
				if v.a.Load() > v.b.Load()+v.a.Load() {
					return errors.New("never")
				}
				return nil
			})
		}, "midflight: check read a, b " + hint + "read it with In on the Snapshot given to the check"},
		{"Group.Load", func(v vars) {
			v.s.Check(func(*Snapshot) error {
				_ = v.g.Load()
				return errors.New("its own error")
			})
		}, "midflight: check read the group db with Load,"},
		{"Group.Check", func(v vars) {
			v.g.Check(func(bindCfg) error {
				_ = v.a.Load()
				return errors.New("its own error")
			})
		}, "midflight: db: check read a " + hint + "check the struct given to the check, or read it with In in a check made with Set.Check"},
		{"allowed", func(v vars) {
			v.s.Check(func(*Snapshot) error {
				_, _, _ = v.a.In(v.s.Snapshot()), v.a.String(), v.g.In(v.s.Snapshot())
				var wg sync.WaitGroup
				wg.Go(func() { _, _ = v.a.Load(), v.g.Load() }) // not the goroutine of the check
				wg.Wait()
				return nil
			})
		}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			v := newSet(tt.add)
			err := v.s.Init(t.Context())
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				if err := v.a.Override(t.Context(), 5, "admin"); err != nil {
					t.Fatal(err)
				}
				return
			}
			wantError(t, err, tt.want)
			if e, ok := errors.AsType[*Error](err); !ok || e.Key != "" || e.Source != 0 {
				t.Errorf("error %#v", e)
			}
			if strings.Contains(err.Error(), "its own error") {
				t.Errorf("error %q shows the check's own error", err)
			}
			if st := v.s.Status(); st.Loaded {
				t.Errorf("status %+v after a failed Init", st)
			}
		})
	}

	t.Run("retry", func(t *testing.T) {
		t.Parallel()
		path := writeFile(t, "a: [\n")
		s := New(WithFiles(path), WithLogger(discard))
		a := s.Define("a", 1, "", Dynamic())
		b := s.Define("b", 2, "", Dynamic())
		s.Check(func(*Snapshot) error { _ = b.Load(); return nil })
		if err := s.Init(t.Context()); err == nil || strings.Contains(err.Error(), "with Init") {
			t.Fatalf("Init: %v", err)
		}
		replaceFile(t, path, "a: 3\n")
		wantError(t, s.Reload(t.Context()), "midflight: check read b with Load")
		wantValue(t, a, 1, SourceDefault)
	})

	t.Run("runtime", func(t *testing.T) {
		t.Parallel()
		s := New(WithLogger(discard))
		a := s.Define("a", 1, "", Dynamic())
		b := s.Define("b", "s3cret-b", "", Dynamic(), Secret())
		s.Check(func(snap *Snapshot) error {
			// A branch not taken at startup.
			if a.In(snap) > 1 {
				return fmt.Errorf("a above 1 with b %s", b.Load())
			}
			return nil
		})
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		const want = `midflight: check read b with Load, which returns the running value instead of the value of the update: ` +
			`read it with In on the Snapshot given to the check (read a from override "admin")`
		for i := range 2 { // every run
			err := a.Override(t.Context(), 5+i, "admin")
			if err == nil || err.Error() != want {
				t.Errorf("Override %d: %v, want %q", i, err, want)
			}
			wantValue(t, a, 1, SourceDefault)
		}
		// The check read a through In, so an update of b alone does not run
		// it.
		if err := b.Override(t.Context(), "s3cret-2", "admin"); err != nil {
			t.Fatal(err)
		}
		if err := a.Override(t.Context(), 0, "admin"); err != nil { // the branch is not taken
			t.Fatal(err)
		}
	})
}

// BenchmarkSnapshot measures a Snapshot and reads of two vars through In.
func BenchmarkSnapshot(b *testing.B) {
	s := New(WithLogger(discard))
	host := s.Define("db.host", "localhost", "", Dynamic())
	port := s.Define("db.port", 5432, "", Dynamic())
	if err := s.Init(b.Context()); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		snap := s.Snapshot()
		_, _ = host.In(snap), port.In(snap)
	}
}

// TestSnapshotChunks checks the Snapshots of a Set with more vars than a
// chunk holds: those taken while the vars are defined, those of later
// updates, which share the chunks that the update did not change, and old
// Snapshots, which keep their values.
func TestSnapshotChunks(t *testing.T) {
	t.Parallel()
	const n = 3*chunkSize + 5
	s := New(WithLogger(discard))
	var vars []*Var[int]
	var snaps []*Snapshot // taken after each Define
	for i := range n {
		vars = append(vars, s.Define(fmt.Sprintf("v%d", i), i, "", Dynamic()))
		snaps = append(snaps, s.Snapshot())
	}
	for i, snap := range snaps {
		if len(snap.entries) != i+1 || !snap.early {
			t.Fatalf("snapshot %d holds %d vars, early %v", i, len(snap.entries), snap.early)
		}
		for j := range i + 1 {
			if got := vars[j].In(snap); got != j {
				t.Fatalf("v%d in snapshot %d = %d", j, i, got)
			}
		}
		if i+1 < n {
			wantPanicMsg(t, "midflight: Var.In: "+vars[i+1].Key()+" is not in the Snapshot", func() { vars[i+1].In(snap) })
		}
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	start := s.Snapshot()
	if start.early || len(start.chunks) != 4 || len(start.chunks[3]) != 5 {
		t.Fatalf("after Init: early %v, %d chunks", start.early, len(start.chunks))
	}
	if err := vars[chunkSize+1].Override(t.Context(), -1, "admin"); err != nil {
		t.Fatal(err)
	}
	next := s.Snapshot()
	for c := range next.chunks {
		if same := sameChunk(next.chunks[c], start.chunks[c]); same != (c != 1) {
			t.Errorf("chunk %d shared %v", c, same)
		}
	}
	if err := s.Update(t.Context(), "admin", func(tx *Tx) error {
		tx.Override(vars[0], -2)
		tx.Override(vars[n-1], -3)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	last := s.Snapshot()
	for i, v := range vars {
		wantStart, wantNext, wantLast := i, i, i
		switch i {
		case chunkSize + 1:
			wantNext, wantLast = -1, -1
		case 0:
			wantLast = -2
		case n - 1:
			wantLast = -3
		}
		if v.In(start) != wantStart || v.In(next) != wantNext || v.In(last) != wantLast {
			t.Errorf("v%d = %d, %d, %d, want %d, %d, %d", i, v.In(start), v.In(next), v.In(last), wantStart, wantNext, wantLast)
		}
	}
	if !sameChunk(last.chunks[2], start.chunks[2]) || len(last.chunks[3]) != 5 {
		t.Errorf("chunk 2 copied, or chunk 3 of %d states", len(last.chunks[3]))
	}
	// An update that changes no state stores no Snapshot.
	if err := vars[5].Override(t.Context(), 5, "admin"); err != nil {
		t.Fatal(err)
	}
	if s.Snapshot() == last {
		t.Error("an override that changes the source stored no Snapshot")
	}
	before := s.Snapshot()
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s.Snapshot() != before {
		t.Error("a Reload that changes nothing stored a Snapshot")
	}
	keys := slices.Collect(func(yield func(string) bool) {
		for info := range s.All() {
			if !yield(info.Key) {
				return
			}
		}
	})
	if len(keys) != n {
		t.Errorf("All lists %d vars, want %d", len(keys), n)
	}
}

// TestSnapshotNoLock checks that reading a Snapshot takes no lock of the
// Set, also after an update. Before, the first Snapshot after an update
// took the update lock to copy the states of all the vars.
func TestSnapshotNoLock(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	a := s.Define("a", 1, "", Dynamic())
	type group struct {
		N int `usage:"n"`
	}
	var def group
	g := s.Bind("g", &def, Field(&def.N, "n", Dynamic()))
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := a.Override(t.Context(), 2, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := g.Var(&def.N).Override(t.Context(), 3, "admin"); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	done := make(chan [2]int)
	go func() {
		done <- [2]int{a.In(s.Snapshot()), g.Load().N}
	}()
	select {
	case got := <-done:
		if got != [2]int{2, 3} {
			t.Errorf("read %v, want [2 3]", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Snapshot waits for the lock of the Set")
	}
}

// TestSetCheckOrigins checks that a failed Set check names the origin of
// every value it read from a source other than the default.
func TestSetCheckOrigins(t *testing.T) {
	// Not parallel: t.Setenv.
	t.Setenv("SCO_HI", "1")
	path := writeFile(t, "lo: 2\n")
	s := New(WithFiles(path), WithEnvPrefix("SCO"), WithLogger(discard))
	lo := s.Define("lo", 0, "")
	hi := s.Define("hi", 0, "")
	other := s.Define("other", 0, "")
	s.Check(func(snap *Snapshot) error {
		if other.In(snap) == 0 && lo.In(snap) > hi.In(snap) {
			return errors.New("lo exceeds hi")
		}
		return nil
	})
	err := s.Init(t.Context())
	wantError(t, err, `midflight: lo exceeds hi (read lo from file `+strconv.Quote(path+":1:5")+`, hi from env "$SCO_HI")`)
	if strings.Contains(err.Error(), "other") {
		t.Errorf("error %q names a default", err)
	}
}

// TestSetCheckVars checks Set checks that read a few vars with In on their
// Snapshot. They get the values of the update, accept and refuse updates,
// name only the vars they read, run on the values of a restart, and are
// redacted when they read a secret var.
func TestSetCheckVars(t *testing.T) {
	t.Parallel()
	newSet := func(t *testing.T) (s *Set, lo, hi, limit *Var[int], path string) {
		path = writeFile(t, "pool: {min: 1, max: 10}\n")
		s = New(WithFiles(path), WithLogger(discard))
		lo = s.Define("pool.min", 0, "", Dynamic())
		hi = s.Define("pool.max", 0, "") // restart-only
		limit = s.Define("pool.limit", 20, "", Dynamic())
		s.Check(func(snap *Snapshot) error {
			if lo, hi := lo.In(snap), hi.In(snap); lo > hi {
				return fmt.Errorf("pool.min %d exceeds pool.max %d", lo, hi)
			}
			return nil
		})
		s.Check(func(snap *Snapshot) error {
			if lo, hi, limit := lo.In(snap), hi.In(snap), limit.In(snap); lo+hi > limit {
				return fmt.Errorf("pool.min %d and pool.max %d exceed pool.limit %d", lo, hi, limit)
			}
			return nil
		})
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		return s, lo, hi, limit, path
	}

	t.Run("update", func(t *testing.T) {
		t.Parallel()
		_, lo, _, limit, path := newSet(t)
		err := lo.Override(t.Context(), 11, "admin")
		wantError(t, err, `midflight: pool.min 11 exceeds pool.max 10 (read pool.min from override "admin", pool.max from file `+strconv.Quote(path+":1:21")+`)`,
			`midflight: pool.min 11 and pool.max 10 exceed pool.limit 20 (read pool.min from override "admin", pool.max from file `+strconv.Quote(path+":1:21")+`)`)
		wantValue(t, lo, 1, SourceFile)
		wantError(t, limit.Override(t.Context(), 10, "admin"), "midflight: pool.min 1 and pool.max 10 exceed pool.limit 10 (read")
		if err := lo.Override(t.Context(), 5, "admin"); err != nil {
			t.Fatal(err)
		}
		wantValue(t, lo, 5, SourceOverride)
	})

	t.Run("restart", func(t *testing.T) {
		t.Parallel()
		s, lo, hi, _, path := newSet(t)
		replaceFile(t, path, "pool: {min: 1, max: 0}\n")
		err := s.Reload(t.Context())
		if err == nil || err.Error() != `midflight: after a restart: pool.min 1 exceeds pool.max 0 (read pool.min from file `+strconv.Quote(path+":1:13")+`, pool.max from file `+strconv.Quote(path+":1:21")+`)` {
			t.Errorf("Reload: %v", err)
		}
		wantValue(t, hi, 10, SourceFile)
		wantValue(t, lo, 1, SourceFile)
	})

	t.Run("secret", func(t *testing.T) {
		t.Parallel()
		s := New(WithLogger(discard))
		user := s.Define("db.user", "app", "", Dynamic())
		pass := s.Define("db.password", "s3cret-x", "", Secret(), Dynamic())
		s.Check(func(snap *Snapshot) error {
			if user, pass := user.In(snap), pass.In(snap); strings.Contains(pass, user) {
				return fmt.Errorf("password %q contains the user name %q", pass, user)
			}
			return nil
		})
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		// Redacted even when the user changes, as the check read the secret.
		err := user.Override(t.Context(), "cret", "")
		if err == nil || err.Error() != `midflight: check failed (redacted, as it read the secret db.password) (read db.user from override "")` {
			t.Errorf("Override: %v", err)
		}
		err = pass.Override(t.Context(), "s3cret-app", "")
		if err == nil || strings.Contains(err.Error(), "s3cret") || !strings.Contains(err.Error(), "redacted") {
			t.Errorf("Override: %v", err)
		}
	})

}

// TestSetCheckOrder checks that the Set checks, whatever their form, run in
// the order they were added, in one pass.
func TestSetCheckOrder(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	def := limitsCfg{Min: 2, Max: 1}
	g := s.Bind("pool", &def, Field(&def.Min, ""), Field(&def.Max, ""), Skip(&def.Password))
	lo, hi := g.Var(&def.Min), g.Var(&def.Max)
	var ran []string
	fail := func(name string) error { ran = append(ran, name); return errors.New(name + " failed") }
	s.Check(func(snap *Snapshot) error { _, _ = lo.In(snap), hi.In(snap); return fail("Check vars") })
	g.Check(func(limitsCfg) error { return fail("Group.Check") })
	s.Check(func(*Snapshot) error { return fail("Check") })
	s.Check(func(snap *Snapshot) error { _ = lo.In(snap); return fail("Check var") })
	err := s.Init(t.Context())
	var got []string
	for e := range Errors(err) {
		got = append(got, e.Error())
	}
	want := []string{"midflight: Check vars failed", "midflight: pool: Group.Check failed", "midflight: Check failed", "midflight: Check var failed"}
	if !slices.Equal(got, want) {
		t.Errorf("errors %q, want %q", got, want)
	}
	if want := []string{"Check vars", "Group.Check", "Check", "Check var"}; !slices.Equal(ran, want) {
		t.Errorf("ran %q, want %q", ran, want)
	}
}

// TestGoroutineID checks that goroutineID reads the ID of the calling
// goroutine from its stack trace: not 0, the same on each call, and
// different on another goroutine. If the format of the stack trace
// changed, the detection of Load in a check would fall back to inCheck,
// which cannot tell the checks of two Sets apart.
func TestGoroutineID(t *testing.T) {
	t.Parallel()
	id := goroutineID()
	if id == 0 || goroutineID() != id {
		t.Fatalf("goroutineID() = %d, then %d", id, goroutineID())
	}
	var other uint64
	var wg sync.WaitGroup
	wg.Go(func() { other = goroutineID() })
	wg.Wait()
	if other == 0 || other == id {
		t.Errorf("goroutineID() on another goroutine = %d, on this one %d", other, id)
	}
}

// TestSetCheckLoadOtherSet checks that the detection of Load in a Set check
// is specific to the Set and the goroutine that runs its checks. A check
// of Set A that loads a var of Set B while B runs its own checks on
// another goroutine does not fail B's update, nor A's: the var is not part
// of A's update. Before, the detection was one flag per Set, and any
// goroutine that ran a check of any Set counted, so B's Init failed with
// "check read x with Load".
func TestSetCheckLoadOtherSet(t *testing.T) {
	t.Parallel()
	b := New(WithLogger(discard))
	bx := b.Define("x", 1, "", Dynamic())
	in, rel := make(chan struct{}), make(chan struct{})
	b.Check(func(s *Snapshot) error {
		if bx.In(s) == 1 { // at Init
			close(in)
			<-rel
		} else {
			_ = bx.Load() // the detection holds for B's own checks
		}
		return nil
	})
	a := New(WithLogger(discard))
	ay := a.Define("y", 1, "", Dynamic())
	var loaded int
	a.Check(func(s *Snapshot) error {
		ay.In(s)
		loaded = bx.Load()
		return nil
	})
	if err := a.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	done := make(chan error)
	go func() { done <- b.Init(t.Context()) }()
	<-in // B's check runs, on the goroutine of B's Init
	if err := ay.Override(t.Context(), 2, "admin"); err != nil {
		t.Errorf("A's check, which loads a var of B: %v", err)
	}
	close(rel)
	if err := <-done; err != nil {
		t.Errorf("B's Init, while A's check loads a var of B: %v", err)
	}
	if loaded != 1 {
		t.Errorf("A's check loaded %d, want the running value 1", loaded)
	}
	wantError(t, bx.Override(t.Context(), 2, "admin"), "midflight: check read x with Load")
}
