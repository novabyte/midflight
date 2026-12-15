// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestCopyOnStore checks that the Set keeps its own copy of the values
// given to it. Changing them afterwards changes neither the value, its
// checks, nor the default that sources start from.
func TestCopyOnStore(t *testing.T) {
	t.Parallel()
	noEmpty := Check(func(h []string) error {
		if slices.Contains(h, "") {
			return errors.New("empty host")
		}
		return nil
	})
	s := New(WithLogger(discard))
	def := []string{"a"}
	hosts := s.Define("hosts", def, "", noEmpty, Dynamic())
	ptrDef := &poolCfg{Host: "h"}
	ptr := s.Define("ptr", ptrDef, "", Dynamic())
	type dbCfg struct {
		Hosts []string
		Tags  map[string]int
	}
	group := dbCfg{Hosts: []string{"g"}, Tags: map[string]int{"t": 1}}
	db := s.Bind("db", &group, Field(&group.Hosts, ""), Field(&group.Tags, ""))
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	def[0] = "x"
	ptrDef.Host = "x"
	group.Hosts[0], group.Tags["t"] = "x", 2
	if got := hosts.Load(); !slices.Equal(got, []string{"a"}) {
		t.Errorf("hosts after changing the default given to Define: %q", got)
	}
	if got := ptr.Load().Host; got != "h" {
		t.Errorf("ptr after changing the default given to Define: %q", got)
	}
	if got := db.Load(); !slices.Equal(got.Hosts, []string{"g"}) || got.Tags["t"] != 1 {
		t.Errorf("group after changing the struct given to Bind: %+v", got)
	}
	if err := patch(s, "ptr", "{port: 1}", "admin"); err != nil {
		t.Fatal(err)
	}
	if got := ptr.Load(); got.Host != "h" || got.Port != 1 {
		t.Errorf("ptr starts from %+v, want the default given to Define", got)
	}

	calls := 0
	hosts.Observe(t.Context(), func(Change[[]string]) { calls++ })
	in := []string{"b"}
	if err := hosts.Override(t.Context(), in, "admin"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 100 {
			hosts.Load()
		}
	})
	for i := range 100 {
		in[0] = string(rune('c' + i%20))
	}
	in[0] = "" // fails the check if the var shared it
	wg.Wait()
	syncSet(t, s)
	if got := hosts.Load(); !slices.Equal(got, []string{"b"}) || calls != 2 {
		t.Errorf("hosts after changing the value given to Override: %q, %d calls", got, calls)
	}
}

// TestCopyOnRead checks that every read returns its own copy of slices,
// maps and pointers.
func TestCopyOnRead(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	hosts := s.Define("hosts", []string{"a"}, "", Dynamic())
	tags := s.Define("tags", map[string]int{"a": 1}, "", Dynamic())
	ptr := s.Define("ptr", &poolCfg{Host: "h"}, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var observed []string
	hosts.Observe(context.Background(), func(c Change[[]string]) {
		observed = c.Value
		c.Value[0] = "observer"
	})
	hosts.Load()[0] = "load"
	hosts.In(s.Snapshot())[0] = "in"
	hosts.Info().Value.([]string)[0] = "info"
	tags.Load()["a"] = 2
	ptr.Load().Host = "x"
	for info := range s.All() {
		if v, ok := info.Value.(map[string]int); ok {
			v["a"] = 3
		}
	}
	if got := hosts.Load(); got[0] != "a" || observed[0] != "observer" {
		t.Errorf("hosts %q", got)
	}
	if tags.Load()["a"] != 1 || ptr.Load().Host != "h" {
		t.Errorf("tags %v, ptr %+v", tags.Load(), ptr.Load())
	}

	// Each OnOverride function gets its own operations.
	var hooked []string
	for range 2 {
		s.OnOverride(context.Background(), func(_ string, ops []OverrideOp) {
			hooked = append(hooked, ops[0].Text)
			ops[0].Text = "hook"
		})
	}
	if err := hosts.Override(t.Context(), []string{"b"}, "admin"); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	if got := hosts.Load(); got[0] != "b" || !slices.Equal(hooked, []string{"[b]", "[b]"}) {
		t.Errorf("hosts %q, hooks got %q", got, hooked)
	}
}

// TestStructStartsFromDefault checks that a file giving part of a pointer
// to a struct keeps the other fields of the default, and that a null for
// the whole struct in a file gives no value, so the default applies again
// (before, it gave the zero value).
func TestStructStartsFromDefault(t *testing.T) {
	t.Parallel()
	def := poolCfg{Host: "localhost", Port: 5432, Tags: map[string]int{"a": 1}}
	path := writeFile(t, "db: {host: prod, tags: {b: 2}}\nptr: {port: 7}\n")
	s := New(WithFiles(path), WithLogger(discard))
	db := s.Define("db", def, "", Dynamic())
	ptr := s.Define("ptr", &poolCfg{Host: "h", Port: 1}, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := *ptr.Load(); got.Host != "h" || got.Port != 7 {
		t.Errorf("ptr = %+v", got)
	}
	replaceFile(t, path, "db: null\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, info := db.Load(), db.Info(); !reflect.DeepEqual(got, def) || info.Source != SourceDefault {
		t.Errorf("db from null = %+v from %v, want the default", got, info.Source)
	}
}

// TestLayersUnchanged checks that a source of a struct var is read onto a
// copy of the value below it. The lower sources, earlier snapshots and the
// default stay unchanged.
func TestLayersUnchanged(t *testing.T) {
	// Not parallel: t.Setenv.
	t.Setenv("LU_DB", "{port: 3, tags: {e: 1}}")
	path := writeFile(t, "db: {host: a, tags: {f: 1}}\n")
	var buf syncBuffer
	s := New(WithFiles(path), WithEnvPrefix("LU"), WithLogger(textLogger(&buf, false)))
	def := poolCfg{Host: "localhost", Port: 5432, Tags: map[string]int{"a": 1}}
	db := s.Define("db", def, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	snap := s.Snapshot()
	loaded := poolCfg{Host: "a", Port: 3, Tags: map[string]int{"a": 1, "f": 1, "e": 1}}
	if got := db.In(snap); !reflect.DeepEqual(got, loaded) {
		t.Fatalf("db = %+v, want %+v", got, loaded)
	}
	// The override hides the files, so the reload logs their new value.
	// Reading the environment onto it must not have changed it.
	if err := db.Override(t.Context(), poolCfg{Host: "o"}, "admin"); err != nil {
		t.Fatal(err)
	}
	replaceFile(t, path, "db: {host: b, tags: {g: 1}}\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	logs := buf.String()
	_, hidden, _ := strings.Cut(logs, `msg="midflight: hidden value changed" key=db value="{host: b, port: 5432, tags: {`)
	hidden, _, _ = strings.Cut(hidden, "\n")
	if !strings.Contains(hidden, "a: 1") || !strings.Contains(hidden, "g: 1") || strings.Contains(hidden, "e: 1") ||
		!strings.Contains(hidden, "source=file") {
		t.Errorf("the hidden value of the files is not logged as it is:\n%s", logs)
	}
	if strings.Contains(logs, "source=env") {
		t.Errorf("the value the environment builds on the files is logged as hidden:\n%s", logs)
	}
	if err := db.ClearOverride(t.Context(), "admin"); err != nil {
		t.Fatal(err)
	}
	if got, want := db.Load(), (poolCfg{Host: "b", Port: 3, Tags: map[string]int{"a": 1, "g": 1, "e": 1}}); !reflect.DeepEqual(got, want) {
		t.Errorf("db = %+v, want %+v", got, want)
	}
	if got := db.In(snap); !reflect.DeepEqual(got, loaded) {
		t.Errorf("db in the first snapshot = %+v, want %+v", got, loaded)
	}
	if !reflect.DeepEqual(def.Tags, map[string]int{"a": 1}) || !reflect.DeepEqual(db.def.Tags, map[string]int{"a": 1}) {
		t.Errorf("the default changed: %v, %v", def.Tags, db.def.Tags)
	}
}

// listCfg holds the parts for which struct copies take quick paths: lists
// and maps of values that need no copy, and others copied only when not
// nil.
type (
	portList []int
	listCfg  struct {
		Name  string
		Hosts []string
		Ports portList
		Tags  map[string]int
		Peer  *listCfg
		Any   any
	}
	sharedCfg struct{ A, B *poolCfg }
)

// TestCopyQuickPaths checks the quick paths of cloneFunc for lists and
// maps of values that need no copy, alone or in a struct or a pointer to
// one. Copies keep nil and empty apart and share nothing with the var.
// Other fields are still copied, and a pointer met twice is copied once.
func TestCopyQuickPaths(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	ints := s.Define("ints", []int{1, 2}, "")
	ports := s.Define("ports", portList{1}, "")
	nilInts := s.Define("nil_ints", []int(nil), "")
	emptyInts := s.Define("empty_ints", []int{}, "")
	nilStrings := s.Define("nil_strings", []string(nil), "")
	emptyStrings := s.Define("empty_strings", []string{}, "")
	tags := s.Define("tags", map[string]int{"a": 1}, "")
	labels := s.Define("labels", map[string]string{"a": "1"}, "")
	nilTags := s.Define("nil_tags", map[string]int(nil), "")
	emptyTags := s.Define("empty_tags", map[string]int{}, "")
	flat := s.Define("flat", listCfg{Name: "f", Hosts: []string{}, Tags: map[string]int{"a": 1}}, "")
	deep := s.Define("deep", listCfg{Hosts: []string{"a"}, Peer: &listCfg{Ports: portList{1}}, Any: []string{"x"}}, "")
	loop := &listCfg{Name: "loop", Ports: portList{1}}
	loop.Peer = loop
	ptr := s.Define("ptr", loop, "")
	nilPtr := s.Define("nil_ptr", (*listCfg)(nil), "")
	one := &poolCfg{Host: "h"}
	shared := s.Define("shared", sharedCfg{A: one, B: one}, "")
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}

	ints.Load()[0] = 9
	ports.Load()[0] = 9
	tags.Load()["a"] = 9
	labels.Load()["a"] = "9"
	if !slices.Equal(ints.Load(), []int{1, 2}) || !slices.Equal(ports.Load(), portList{1}) || tags.Load()["a"] != 1 || labels.Load()["a"] != "1" {
		t.Errorf("lists and maps shared: %v %v %v %v", ints.Load(), ports.Load(), tags.Load(), labels.Load())
	}
	if nilInts.Load() != nil || nilStrings.Load() != nil || nilTags.Load() != nil || nilPtr.Load() != nil {
		t.Error("a nil value is not read as nil")
	}
	if v := emptyInts.Load(); v == nil || len(v) != 0 {
		t.Errorf("empty []int read as %#v", v)
	}
	if v := emptyStrings.Load(); v == nil || len(v) != 0 {
		t.Errorf("empty []string read as %#v", v)
	}
	if v := emptyTags.Load(); v == nil || len(v) != 0 {
		t.Errorf("empty map read as %#v", v)
	}

	f := flat.Load()
	if f.Hosts == nil || f.Ports != nil || f.Peer != nil || f.Any != nil {
		t.Errorf("flat = %#v", f)
	}
	f.Tags["a"] = 9
	if got := flat.Load(); got.Name != "f" || got.Tags["a"] != 1 {
		t.Errorf("flat after changing a copy = %#v", got)
	}

	d := deep.Load()
	d.Hosts[0], d.Peer.Ports[0], d.Any.([]string)[0] = "changed", 9, "changed"
	if got := deep.Load(); got.Hosts[0] != "a" || got.Peer.Ports[0] != 1 || got.Any.([]string)[0] != "x" {
		t.Errorf("deep after changing a copy = %+v, peer %+v", got, got.Peer)
	}

	p := ptr.Load()
	if p == loop || p.Peer != p || p.Name != "loop" {
		t.Errorf("ptr = %p (var's default %p), peer %p", p, loop, p.Peer)
	}
	p.Ports[0] = 9
	if got := ptr.Load(); got.Ports[0] != 1 {
		t.Errorf("ptr after changing a copy: %v", got.Ports)
	}

	if v := shared.Load(); v.A != v.B || v.A == one || v.A.Host != "h" {
		t.Errorf("shared = %+v, %+v (var's default %p)", v.A, v.B, one)
	}
}

// counted has Clone and Equal methods that count their calls.
type counted struct{ Items []string }

var countedCalls atomic.Int64

func (c counted) Clone() counted {
	countedCalls.Add(1)
	return counted{Items: slices.Clone(c.Items)}
}

func (c counted) Equal(d counted) bool {
	countedCalls.Add(1)
	return true
}

// TestNoMethodCalls checks that the Set calls no Clone or Equal method of a
// value, at the top or nested: values are copied by their exported
// structure and compared as reflect.DeepEqual does. Before, it called the
// methods it found.
func TestNoMethodCalls(t *testing.T) {
	t.Parallel()
	type holder struct {
		C    counted
		Many map[string]counted
	}
	s := New(WithLogger(discard))
	top := s.Define("top", counted{Items: []string{"a"}}, "", Dynamic())
	nested := s.Define("nested", holder{C: counted{Items: []string{"a"}}, Many: map[string]counted{"k": {Items: []string{"a"}}}}, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	before := countedCalls.Load()
	top.Load().Items[0] = "changed"
	nested.Load().C.Items[0] = "changed"
	nested.Load().Many["k"].Items[0] = "changed"
	if top.Load().Items[0] != "a" || nested.Load().C.Items[0] != "a" || nested.Load().Many["k"].Items[0] != "a" {
		t.Error("a value read shares its list with the var")
	}
	if err := top.Override(t.Context(), counted{Items: []string{"b"}}, "admin"); err != nil {
		t.Fatal(err)
	}
	if got := top.Load().Items; !slices.Equal(got, []string{"b"}) {
		t.Errorf("top = %q: the Equal method found the override equal", got)
	}
	// counted has Clone and Equal methods that reflection could find, so
	// a call of either by the Set would count here.
	if n := countedCalls.Load() - before; n != 0 {
		t.Errorf("%d calls of the methods of counted", n)
	}
}

// tlsCfg holds a *tls.Config that the program sets, tagged yaml:"-", and
// a pool in an unexported field, next to settings.
type tlsCfg struct {
	Addr  string         `usage:"address"`
	Hosts []string       `usage:"hosts"`
	Tags  map[string]int `usage:"tags"`
	TLS   *tls.Config    `yaml:"-"`
	pool  *x509.CertPool
}

// TestCopySharesSkippedFields checks that the copy of a read shares the
// values of the fields tagged yaml:"-" and of unexported fields, such as
// a *tls.Config that the program sets, and copies the other slices, maps
// and pointers. Define and Bind take these types, and a *tls.Config, which
// has a Clone method and unexported fields, without a function to copy it
// (before, they panicked unless it was given to WithClone).
func TestCopySharesSkippedFields(t *testing.T) {
	t.Parallel()
	conf, pool := &tls.Config{ServerName: "a"}, x509.NewCertPool()
	def := tlsCfg{Addr: "a", Hosts: []string{"h"}, Tags: map[string]int{"t": 1}, TLS: conf, pool: pool}
	s := New(WithLogger(discard))
	v := s.Define("srv", def, "")
	bound := def
	g := s.Bind("grp", &bound)
	whole := s.Define("tls", &tls.Config{ServerName: "w"}, "")
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	reads := func() map[string]tlsCfg {
		return map[string]tlsCfg{"Load": v.Load(), "In": v.In(s.Snapshot()), "Group.Load": g.Load(), "Group.In": g.In(s.Snapshot())}
	}
	for name, got := range reads() {
		if got.TLS != conf || got.pool != pool {
			t.Errorf("%s: TLS %p, pool %p, want those of the default, %p and %p", name, got.TLS, got.pool, conf, pool)
		}
		got.Hosts[0], got.Tags["t"] = "changed", 2
	}
	for name, got := range reads() {
		if got.Addr != "a" || got.Hosts[0] != "h" || got.Tags["t"] != 1 {
			t.Errorf("%s after changing the lists of a read: %+v", name, got)
		}
	}
	c := whole.Load()
	c.ServerName = "changed"
	if c := whole.Load(); c.ServerName != "w" {
		t.Errorf("*tls.Config after changing a read: %q", c.ServerName)
	}
}

// TestTimeEqual checks the built-in comparison of time.Time with its
// Equal method: the same instant in another time zone is not a change, so
// the observer gets only its first call and the change to t0.
func TestTimeEqual(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	at := s.Define("at", time.Time{}, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	calls := 0
	at.Observe(context.Background(), func(Change[time.Time]) { calls++ })
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	at.Override(t.Context(), t0, "")
	at.Override(t.Context(), t0.In(time.FixedZone("X", 3600)), "") // same instant, so no change
	syncSet(t, s)
	if calls != 2 {
		t.Errorf("observer called %d times, want 2", calls)
	}
}

// TestNoChange checks values that must not count as a change when set
// again: a nil slice or map through its text form, and NaN.
func TestNoChange(t *testing.T) {
	t.Parallel()
	path := writeFile(t, "x: .nan\n")
	s := New(WithFiles(path))
	hosts := s.Define("hosts", []string(nil), "", Dynamic())
	limits := s.Define("limits", map[string]int(nil), "", Dynamic())
	x := s.Define("x", 0.0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	calls := 0
	s.Observe(context.Background(), func(*Snapshot) { calls++ })
	if got := hosts.String(); got != "null" {
		t.Errorf("String() of a nil slice = %q, want null", got)
	}
	if err := patch(s, "hosts", hosts.String(), "admin"); err != nil {
		t.Fatal(err)
	}
	if err := patch(s, "limits", limits.String(), "admin"); err != nil {
		t.Fatal(err)
	}
	if err := x.Override(t.Context(), math.NaN(), "admin"); err != nil {
		t.Fatal(err)
	}
	if err := x.ClearOverride(t.Context(), "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	if calls != 1 {
		t.Errorf("observer called %d times, want only the initial call", calls)
	}
	if hosts.Load() != nil || limits.Load() != nil || !math.IsNaN(x.Load()) {
		t.Errorf("values %#v %#v %v", hosts.Load(), limits.Load(), x.Load())
	}
}

// TestEqualAllocs checks that comparing the common types of settings
// allocates nothing, so that an update that resolves many such vars does
// not box two values per var. Before, each comparison converted both
// values to interfaces.
func TestEqualAllocs(t *testing.T) {
	// Not parallel: AllocsPerRun counts the allocations of the whole process.
	if raceEnabled {
		t.Skip("-race allocates")
	}
	a, b := strings.Repeat("a", 40), strings.Repeat("a", 40)
	for _, tt := range []struct {
		name string
		eq   func() bool
	}{
		{"string", func() bool { return equal(a, b) }},
		{"bool", func() bool { return equal(true, true) }},
		{"int", func() bool { return equal(8080, 8080) }},
		{"int64", func() bool { return equal(int64(1)<<40, int64(1)<<40) }},
		{"time.Duration", func() bool { return equal(5*time.Second, 5*time.Second) }},
	} {
		if !tt.eq() {
			t.Errorf("%s: equal values compare unequal", tt.name)
		}
		if n := testing.AllocsPerRun(100, func() { tt.eq() }); n != 0 {
			t.Errorf("%s: %v allocations per comparison, want 0", tt.name, n)
		}
	}
	if equal("a", "b") || equal(1, 2) || equal(false, true) {
		t.Error("different values compare equal")
	}
}

// BenchmarkLoadCopies reads vars copied on each read: flat maps and lists,
// alone, of a named type, and in a struct.
func BenchmarkLoadCopies(b *testing.B) {
	type (
		tags   map[string]int
		mixCfg struct {
			Hosts []string
			Tags  map[string]int
		}
	)
	s := New(WithLogger(discard))
	vars := []struct {
		name string
		load func() int
	}{}
	add := func(name string, load func() int) {
		vars = append(vars, struct {
			name string
			load func() int
		}{name, load})
	}
	ints := s.Define("ints", map[string]int{"a": 1, "b": 2, "c": 3, "d": 4}, "")
	add("map[string]int", func() int { return len(ints.Load()) })
	bools := s.Define("bools", map[string]bool{"a": true, "b": false, "c": true, "d": true}, "")
	add("map[string]bool", func() int { return len(bools.Load()) })
	floats := s.Define("floats", map[string]float64{"a": 1, "b": 2, "c": 3, "d": 4}, "")
	add("map[string]float64", func() int { return len(floats.Load()) })
	durations := s.Define("durations", map[string]time.Duration{"a": 1, "b": 2, "c": 3, "d": 4}, "")
	add("map[string]time.Duration", func() int { return len(durations.Load()) })
	named := s.Define("named", tags{"a": 1, "b": 2, "c": 3, "d": 4}, "")
	add("named map[string]int", func() int { return len(named.Load()) })
	list := s.Define("list", []int{1, 2, 3, 4, 5, 6, 7, 8}, "")
	add("[]int", func() int { return len(list.Load()) })
	floatList := s.Define("float_list", []float64{1, 2, 3, 4, 5, 6, 7, 8}, "")
	add("[]float64", func() int { return len(floatList.Load()) })
	mix := s.Define("mix", mixCfg{Hosts: []string{"a", "b"}, Tags: map[string]int{"a": 1, "b": 2, "c": 3, "d": 4}}, "")
	add("struct", func() int { return len(mix.Load().Tags) })
	// The same copies without the Set, for comparison.
	m := map[string]int{"a": 1, "b": 2, "c": 3, "d": 4}
	add("maps.Clone", func() int { return len(maps.Clone(m)) })
	l := []int{1, 2, 3, 4, 5, 6, 7, 8}
	add("slices.Clone", func() int { return len(slices.Clone(l)) })
	if err := s.Init(b.Context()); err != nil {
		b.Fatal(err)
	}
	for _, v := range vars {
		b.Run(v.name, func(b *testing.B) {
			b.ReportAllocs()
			n := 0
			for b.Loop() {
				n += v.load()
			}
			_ = n
		})
	}
}

// TestFlatCopyAllocs checks that reading a flat map or list (see isFlat),
// alone, named or in a struct, allocates only as maps.Clone or slices.Clone
// does. A map type missing from flatMapClones goes through reflect, with
// two more temporaries.
func TestFlatCopyAllocs(t *testing.T) {
	// Not parallel: AllocsPerRun counts the allocations of the whole process.
	if raceEnabled {
		t.Skip("-race allocates")
	}
	type (
		tags   map[string]int
		level  int
		mixCfg struct {
			Hosts []string
			Tags  tags
		}
	)
	s := New(WithLogger(discard))
	entries := map[string]int{"a": 1, "b": 2, "c": 3, "d": 4}
	mapAllocs := testing.AllocsPerRun(100, func() { _ = maps.Clone(entries) })
	ints := s.Define("ints", entries, "")
	bools := s.Define("bools", map[string]bool{"a": true, "b": false, "c": true, "d": true}, "")
	floats := s.Define("floats", map[string]float64{"a": 1, "b": 2, "c": 3, "d": 4}, "")
	int64s := s.Define("int64s", map[string]int64{"a": 1, "b": 2, "c": 3, "d": 4}, "")
	durations := s.Define("durations", map[string]time.Duration{"a": 1, "b": 2, "c": 3, "d": 4}, "")
	named := s.Define("named", tags{"a": 1, "b": 2, "c": 3, "d": 4}, "")
	levels := s.Define("levels", map[string]level{"a": 1, "b": 2, "c": 3, "d": 4}, "")
	list := s.Define("list", []float64{1, 2, 3}, "")
	mix := s.Define("mix", mixCfg{Hosts: []string{"a"}, Tags: tags{"a": 1, "b": 2, "c": 3, "d": 4}}, "")
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		load func()
		want float64
	}{
		{"map[string]int", func() { _ = ints.Load() }, mapAllocs},
		{"map[string]bool", func() { _ = bools.Load() }, mapAllocs},
		{"map[string]float64", func() { _ = floats.Load() }, mapAllocs},
		{"map[string]int64", func() { _ = int64s.Load() }, mapAllocs},
		{"map[string]time.Duration", func() { _ = durations.Load() }, mapAllocs},
		{"named map[string]int", func() { _ = named.Load() }, mapAllocs},
		{"map[string]level", func() { _ = levels.Load() }, mapAllocs + 2},
		{"[]float64", func() { _ = list.Load() }, 1},
		{"struct", func() { _ = mix.Load() }, 2 + mapAllocs}, // its list, and the struct moved to the heap (see copyOtherFields)
	} {
		if n := testing.AllocsPerRun(100, tt.load); n != tt.want {
			t.Errorf("Load of a %s allocates %v times, want %v", tt.name, n, tt.want)
		}
	}
	// The copies share nothing with the var.
	ints.Load()["a"] = 9
	named.Load()["a"] = 9
	mix.Load().Tags["a"] = 9
	if ints.Load()["a"] != 1 || named.Load()["a"] != 1 || mix.Load().Tags["a"] != 1 {
		t.Error("a map read is shared with the var")
	}
}
