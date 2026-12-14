// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// earlyReadRecords returns the Warn records about vars read before Init, one
// per key, source and origin triple, as the text handler of textLogger
// writes them.
func earlyReadRecords(records ...[3]string) string {
	var logs syncBuffer
	l := textLogger(&logs, false)
	for _, r := range records {
		l.Warn("midflight: read before Init, got the default", "key", r[0], "source", r[1], "origin", r[2])
	}
	return logs.String()
}

// earlyRecord returns the key, source and origin of the current value of v,
// for earlyReadRecords.
func earlyRecord(v entry) [3]string {
	info := entryInfo(v)
	return [3]string{v.common().key, info.Source.String(), info.Origin}
}

// TestReadBeforeInit checks that Init warns once about each var read with
// Load before Init whose value Init changes. The warning has the key and the
// source and origin of the new value, but never the value, also for a
// secret. Init does not warn about a var whose sources give its default
// again, a var that no source sets, a var only described (Info, String)
// before Init, or reads after Init.
func TestReadBeforeInit(t *testing.T) {
	t.Parallel()
	path := writeFile(t, "name: x\nmode: fast\nhost: example.com\n")
	var logs syncBuffer
	s := New(WithFiles(path), WithEnvPrefix("APP"), WithLogger(textLogger(&logs, false)))
	s.lookupEnv = func(name string) (string, bool) {
		switch name {
		case "APP_PORT":
			return "9999", true
		case "APP_TOKEN":
			return "hunter2", true
		}
		return "", false
	}
	port := s.Define("port", 8080, "")
	token := s.Define("token", "", "", Secret())
	name := s.Define("name", "x", "")
	mode := s.Define("mode", "slow", "")
	host := s.Define("host", "localhost", "", Dynamic())
	hosts := s.Define("hosts", []string{"a"}, "", Dynamic()) // copied by Load
	limit := s.Define("limit", 10, "")
	for range 3 {
		if p := port.Load(); p != 8080 {
			t.Fatalf("port before Init = %d, want the default", p)
		}
		_, _, _ = token.Load(), name.Load(), limit.Load()
	}
	_, _ = mode.Info(), mode.String()
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := earlyReadRecords([3]string{"port", "env", "$APP_PORT"}, [3]string{"token", "env", "$APP_TOKEN"})
	if got := warnLines(logs.String()); got != want {
		t.Errorf("warnings:\n%s\nwant:\n%s", got, want)
	}
	if out := withoutPath(logs.String(), path); strings.Contains(out, "9999") || strings.Contains(out, "hunter2") {
		t.Errorf("the logs show a value:\n%s", out)
	}

	// Once the sources are read, nothing is recorded or reported.
	logs = syncBuffer{}
	_, _, _ = host.Load(), host.In(s.Snapshot()), hosts.Load()
	if host.readEarly.Load() || hosts.readEarly.Load() {
		t.Error("a read after Init is recorded")
	}
	replaceFile(t, path, "name: x\nmode: fast\nhost: example.org\nhosts: [b]\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	if got := warnLines(logs.String()); got != "" {
		t.Errorf("warnings after Init:\n%s", got)
	}
}

// TestReadBeforeInitSnapshot checks that a read with In on a Snapshot taken
// before Init counts as a read before Init. Reading such a Snapshot after
// Init, for a var or a group, records nothing.
func TestReadBeforeInitSnapshot(t *testing.T) {
	t.Parallel()
	type pair struct{ A, B int }
	path := writeFile(t, "a: 1\nb: 2\ng: {a: 1}\n")
	var logs syncBuffer
	s := New(WithFiles(path), WithLogger(textLogger(&logs, false)))
	a := s.Define("a", 0, "")
	b := s.Define("b", 0, "")
	var def pair
	g := s.Bind("g", &def, Field(&def.A, ""), Field(&def.B, ""))
	early := s.Snapshot()
	if got := a.In(early); got != 0 {
		t.Fatalf("a before Init = %d, want the default", got)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, want := warnLines(logs.String()), earlyReadRecords(earlyRecord(a)); got != want {
		t.Errorf("warnings:\n%s\nwant:\n%s", got, want)
	}
	if got := b.In(early); got != 0 || b.readEarly.Load() {
		t.Errorf("b in a Snapshot taken before Init = %d, recorded: %v", got, b.readEarly.Load())
	}
	if got := g.In(early); got != (pair{}) || g.Var(&def.A).readEarly.Load() {
		t.Errorf("g in a Snapshot taken before Init = %+v, recorded: %v", got, g.Var(&def.A).readEarly.Load())
	}
}

// TestReadBeforeInitGroup checks that reads of a Group before Init count as
// reads of the vars of its fields. Init warns, by key, about each field
// whose value it changes, and not about the others.
func TestReadBeforeInitGroup(t *testing.T) {
	t.Parallel()
	type dbCfg struct {
		Host string
		Port int
		Name string
	}
	path := writeFile(t, "db: {port: 5433, name: app}\ncache: {host: c}\n")
	var logs syncBuffer
	s := New(WithFiles(path), WithLogger(textLogger(&logs, false)))
	def := dbCfg{Host: "localhost", Port: 5432, Name: "app"}
	db := s.Bind("db", &def, Field(&def.Host, ""), Field(&def.Port, ""), Field(&def.Name, ""))
	cdef := dbCfg{Host: "localhost"}
	cache := s.Bind("cache", &cdef, Field(&cdef.Host, ""), Field(&cdef.Port, ""), Field(&cdef.Name, ""))
	if got := db.Load(); got != def {
		t.Fatalf("db before Init = %+v, want the defaults", got)
	}
	_ = cache.In(s.Snapshot())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := earlyReadRecords(earlyRecord(db.Var(&def.Port)), earlyRecord(cache.Var(&cdef.Host)))
	if got := warnLines(logs.String()); got != want {
		t.Errorf("warnings:\n%s\nwant:\n%s", got, want)
	}
}

// TestReadBeforeInitObserve checks that the first call of an observer added
// before Init is not a read before Init of the vars it watches, since Init
// calls it again if their values change. It is one for the vars it reads
// without watching them. A group read by its observer, then by the program,
// counts once Init changes it.
func TestReadBeforeInitObserve(t *testing.T) {
	t.Parallel()
	type pair struct{ A, B int }
	path := writeFile(t, "host: h\nport: 1\ng: {a: 1}\nh: {a: 1}\n")
	var logs syncBuffer
	s := New(WithFiles(path), WithLogger(textLogger(&logs, false)))
	host := s.Define("host", "", "")
	port := s.Define("port", 0, "")
	var gdef, hdef pair
	g := s.Bind("g", &gdef, Field(&gdef.A, ""), Field(&gdef.B, ""))
	h := s.Bind("h", &hdef, Field(&hdef.A, ""), Field(&hdef.B, ""))
	ctx := context.Background()
	var calls []string
	s.Observe(ctx, func(snap *Snapshot) {
		calls = append(calls, fmt.Sprintf("%s:%d", host.In(snap), port.Load()))
	}, host)
	var gs, hs []pair
	g.Observe(ctx, func(v pair) { gs = append(gs, v) })
	h.Observe(ctx, func(v pair) { hs = append(hs, v) })
	_ = h.Load() // from the struct that its observer's read kept
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := earlyReadRecords(earlyRecord(port), earlyRecord(h.Var(&hdef.A)))
	if got := warnLines(logs.String()); got != want {
		t.Errorf("warnings:\n%s\nwant:\n%s", got, want)
	}
	if want := []string{":0", "h:1"}; !slices.Equal(calls, want) {
		t.Errorf("calls %q, want %q", calls, want)
	}
	if want := []pair{{}, {A: 1}}; !slices.Equal(gs, want) || !slices.Equal(hs, want) {
		t.Errorf("group calls %v and %v, want %v", gs, hs, want)
	}
}

// TestReadBeforeInitChecks checks that the reads made by Set checks during
// the first successful read of the sources are not reads before Init: not
// the running values a check reads from Set.Snapshot, nor the calls to
// Var.Load that fail it. A read of the sources that succeeds after a failed
// Init warns about the reads made before it.
func TestReadBeforeInitChecks(t *testing.T) {
	t.Parallel()
	type pair struct{ A, B int }
	path := writeFile(t, "a: 1\nb: 1\ng: {a: 1, b: 1}\n")
	var logs syncBuffer
	s := New(WithFiles(path), WithLogger(textLogger(&logs, false)))
	a := s.Define("a", 0, "")
	b := s.Define("b", 0, "")
	var def pair
	g := s.Bind("g", &def, Field(&def.A, ""), Field(&def.B, ""))
	callLoad := true // the checks run in the goroutine of Init and Reload
	s.Check(func(snap *Snapshot) error {
		cur := s.Snapshot() // the running values, on purpose
		_, _, _ = a.In(cur), g.In(cur), a.In(snap)
		if callLoad {
			_, _ = b.Load(), g.Load()
		}
		return nil
	})
	vars := []entry{a, b, g.Var(&def.A), g.Var(&def.B)}
	wantError(t, s.Init(t.Context()), "midflight: check read b, the group g with Load")
	for _, v := range vars {
		if v.readBefore().Load() {
			t.Errorf("the read of %s by a check is recorded", v.common().key)
		}
	}
	callLoad = false
	_ = b.Load() // after the failed Init, the program reads b
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := earlyReadRecords(earlyRecord(b))
	if got := warnLines(logs.String()); got != want {
		t.Errorf("warnings:\n%s\nwant:\n%s", got, want)
	}
}

// TestReadBeforeInitConcurrent checks the records of reads made by
// goroutines that read vars and a group with every read API, from before
// Init until after it, while a Set check reads the running values. Each var
// read before Init whose value Init changes is reported once, including a
// var whose value needs a copy. go test -race checks the rest.
func TestReadBeforeInitConcurrent(t *testing.T) {
	t.Parallel()
	type pair struct{ A, B int }
	path := writeFile(t, "a: 1\nb: [x]\ng: {a: 1, b: 2}\n")
	var logs syncBuffer
	s := New(WithFiles(path), WithLogger(textLogger(&logs, false)))
	a := s.Define("a", 0, "")
	b := s.Define("b", []string(nil), "")
	var def pair
	g := s.Bind("g", &def, Field(&def.A, ""), Field(&def.B, ""))
	s.Check(func(snap *Snapshot) error {
		_, _ = a.In(snap), g.In(s.Snapshot())
		return nil
	})
	var started, readers sync.WaitGroup
	done := make(chan struct{})
	for range 4 {
		started.Add(1)
		readers.Go(func() {
			for i := 0; ; i++ {
				snap := s.Snapshot()
				_, _, _ = a.Load(), b.Load(), g.Load()
				_, _, _ = a.In(snap), b.In(snap), g.In(snap)
				if i == 0 {
					started.Done()
				}
				select {
				case <-done:
					return
				default:
				}
			}
		})
	}
	started.Wait() // every var has been read before Init
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	close(done)
	readers.Wait()
	want := earlyReadRecords(earlyRecord(a), earlyRecord(b), earlyRecord(g.Var(&def.A)), earlyRecord(g.Var(&def.B)))
	if got := warnLines(logs.String()); got != want {
		t.Errorf("warnings:\n%s\nwant:\n%s", got, want)
	}
}

// TestReadBeforeInitAllocs checks that recording reads before Init
// allocates nothing: Var.Load, In and Group reads allocate no more before
// Init than after it.
func TestReadBeforeInitAllocs(t *testing.T) {
	// Not parallel: AllocsPerRun counts the allocations of the whole process.
	type pair struct{ A, B int }
	s := New(WithLogger(discard))
	port := s.Define("port", 8080, "")
	name := s.Define("name", "x", "")
	timeout := s.Define("timeout", time.Second, "")
	var def pair
	g := s.Bind("g", &def, Field(&def.A, ""), Field(&def.B, ""))
	for _, tt := range []struct {
		name string
		read func()
	}{
		{"Var.Load", func() { _, _, _ = port.Load(), name.Load(), timeout.Load() }},
		{"Var.In", func() {
			snap := s.Snapshot()
			_, _ = port.In(snap), name.In(snap)
		}},
		{"Group.Load", func() { _ = g.Load() }},
		{"Group.In", func() { _ = g.In(s.Snapshot()) }},
	} {
		if n := testing.AllocsPerRun(100, tt.read); n != 0 {
			t.Errorf("%s before Init allocates %v times", tt.name, n)
		}
	}
	for _, v := range []entry{port, name, timeout, g.Var(&def.A), g.Var(&def.B)} {
		if !v.readBefore().Load() {
			t.Errorf("the read of %s before Init is not recorded", v.common().key)
		}
	}
}
