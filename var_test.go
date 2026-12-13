// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"testing"
	"time"
)

// TestLoadAllocs checks how many allocations Load makes per type: none for
// values that need no copy, one for a list, and the copy alone for maps.
func TestLoadAllocs(t *testing.T) {
	// Not parallel: AllocsPerRun counts the allocations of the whole process.
	type names []string
	s := New(WithLogger(discard))
	port := s.Define("port", 8080, "", Dynamic())
	timeout := s.Define("timeout", time.Second, "", Dynamic())
	name := s.Define("name", "x", "", Dynamic())
	when := s.Define("when", time.Unix(1, 0), "", Dynamic())
	hosts := s.Define("hosts", []string{"a"}, "", Dynamic())
	ports := s.Define("ports", []int{1, 2}, "", Dynamic())
	named := s.Define("names", names{"a", "b"}, "", Dynamic())
	none := s.Define("none", []string(nil), "", Dynamic())
	empty := s.Define("empty", []int{}, "", Dynamic())
	tags := s.Define("tags", map[string]int{"a": 1}, "", Dynamic())
	env := s.Define("env", KeyValues{"A": "1", "B": "2"}, "", Dynamic())
	// After the first read, Load in a Set check is no longer detected (see
	// Var.loadSlow), so it allocates nothing there either.
	inCheck := -1.0
	s.Check(func(snap *Snapshot) error {
		if port.In(snap) == 1 {
			inCheck = testing.AllocsPerRun(100, func() { _ = port.Load() })
		}
		return nil
	})
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := testing.AllocsPerRun(100, func() { _, _, _, _ = port.Load(), timeout.Load(), name.Load(), when.Load() }); n != 0 {
		t.Errorf("Load allocates %v times", n)
	}
	// After Init, a value that needs no copy is read with the atomic load
	// alone, whether the read changed it or not.
	if !port.loadState().direct || !name.loadState().direct || hosts.loadState().direct {
		t.Error("Load does not return the values that need no copy as they are")
	}
	// A list costs one allocation, the copy: []string without reflect,
	// other lists through it. Nil and empty lists cost none.
	for _, tt := range []struct {
		name string
		load func()
		want float64
	}{
		{"[]string", func() { _ = hosts.Load() }, 1},
		{"[]int", func() { _ = ports.Load() }, 1},
		{"named []string", func() { _ = named.Load() }, 1},
		{"nil list", func() { _ = none.Load() }, 0},
		{"empty list", func() { _ = empty.Load() }, 0},
	} {
		if n := testing.AllocsPerRun(100, tt.load); n != tt.want {
			t.Errorf("Load of a %s allocates %v times, want %v", tt.name, n, tt.want)
		}
	}
	// A map costs the map and two temporaries for its entries.
	if n := testing.AllocsPerRun(100, func() { _ = tags.Load() }); n > 4 {
		t.Errorf("Load of a map allocates %v times", n)
	}
	// A KeyValues (a map[string]string) is copied by maps.Clone, which
	// allocates only the map and its entries.
	if n := testing.AllocsPerRun(100, func() { _ = env.Load() }); n > 2 {
		t.Errorf("Load of a KeyValues allocates %v times", n)
	}
	if err := port.Override(1, ""); err != nil {
		t.Fatal(err)
	}
	if inCheck != 0 {
		t.Errorf("Load in a check after the first read allocates %v times", inCheck)
	}
}

// BenchmarkLoad reads a var from parallel goroutines after Init, the read
// path of a running program.
func BenchmarkLoad(b *testing.B) {
	s := New(WithLogger(discard))
	port := s.Define("port", 8080, "", Dynamic())
	if err := s.Init(b.Context()); err != nil {
		b.Fatal(err)
	}
	b.RunParallel(func(pb *testing.PB) {
		n := 0
		for pb.Next() {
			n += port.Load()
		}
		_ = n
	})
}

// BenchmarkLoadBeforeInit reads a var from parallel goroutines before
// Init, where each read records an early read (see Var.readEarly). Only
// the first read writes the flag, so readers do not contend on its cache
// line.
func BenchmarkLoadBeforeInit(b *testing.B) {
	s := New(WithLogger(discard))
	port := s.Define("port", 8080, "", Dynamic())
	b.RunParallel(func(pb *testing.PB) {
		n := 0
		for pb.Next() {
			n += port.Load()
		}
		_ = n
	})
}

// BenchmarkLoadTypes reads vars of several types on one goroutine: values
// that need no copy, and a list, which is copied.
func BenchmarkLoadTypes(b *testing.B) {
	s := New(WithLogger(discard))
	port := s.Define("port", 8080, "", Dynamic())
	name := s.Define("name", "localhost", "", Dynamic())
	hosts := s.Define("hosts", []string{"a", "b", "c"}, "", Dynamic())
	if err := s.Init(b.Context()); err != nil {
		b.Fatal(err)
	}
	b.Run("int", func(b *testing.B) {
		b.ReportAllocs()
		n := 0
		for range b.N {
			n += port.Load()
		}
		_ = n
	})
	b.Run("string", func(b *testing.B) {
		b.ReportAllocs()
		n := 0
		for range b.N {
			n += len(name.Load())
		}
		_ = n
	})
	b.Run("strings", func(b *testing.B) {
		b.ReportAllocs()
		n := 0
		for range b.N {
			n += len(hosts.Load())
		}
		_ = n
	})
}

// BenchmarkOverride measures an Override of an int var that changes its
// value, plus its delivery on the Set's goroutine; the final Sync keeps
// that delivery within the measured time.
func BenchmarkOverride(b *testing.B) {
	s := New(WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	if err := s.Init(b.Context()); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		if err := a.Override(i%2, "admin"); err != nil {
			b.Fatal(err)
		}
	}
	if err := s.Sync(context.Background()); err != nil {
		b.Fatal(err)
	}
}

// TestEnvVar checks that EnvVar replaces the derived variable name, shows
// in the flag usage, and works without an env prefix.
func TestEnvVar(t *testing.T) {
	// Not parallel: t.Setenv.
	t.Setenv("PORT", "9090")
	t.Setenv("APP_SERVER_PORT", "1")
	t.Setenv("DATABASE_URL", "postgres://db")
	flags := newFlags()
	s := New(WithEnvPrefix("APP"), WithFlags(flags), WithLogger(discard))
	port := s.Define("server.port", 8080, "port", EnvVar("PORT"), Dynamic())
	s.Define("other", 0, "other", Dynamic())
	flags.Parse(nil)
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, port, 9090, SourceEnv)
	if got := infoOf(s, "server.port").Origin; got != "$PORT" {
		t.Errorf("origin = %q", got)
	}
	if got := flags.Lookup("server.port").Usage; got != "port ($PORT)" {
		t.Errorf("usage = %q", got)
	}

	// Without a prefix, only vars with EnvVar read the environment.
	s = New(WithLogger(discard))
	db := s.Define("db.url", "", "", EnvVar("DATABASE_URL"), Dynamic())
	other := s.Define("server.port", 1, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, db, "postgres://db", SourceEnv)
	wantValue(t, other, 1, SourceDefault)
}
