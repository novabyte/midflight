// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestBind checks Set.Bind and Group: keys, defaults, reads from one
// snapshot, copies, observers and panics.
func TestBind(t *testing.T) {
	t.Parallel()
	path := writeFile(t, "db:\n  url: postgres://x\n  max_conns: 7\n  hosts: [a, b]\n")
	s := New(WithFiles(path), WithLogger(discard))
	def := bindCfg{URL: "postgres://localhost", MaxConns: 5, Timeout: time.Second, Note: "kept", internal: 3}
	g := s.Bind("db", &def,
		Field(&def.URL, "database URL", NotEmpty()),
		Field(&def.MaxConns, "most connections", Positive()),
		Field(&def.Timeout, "query timeout", Positive(), Dynamic()),
		Field(&def.Hosts, "hosts", Dynamic()),
		Skip(&def.Note),
	)
	def.MaxConns = 99 // Bind took the defaults already
	var keys []string
	for info := range s.All() {
		keys = append(keys, info.Key)
	}
	if want := []string{"db.hosts", "db.max_conns", "db.timeout", "db.url"}; !slices.Equal(keys, want) {
		t.Errorf("keys %q", keys)
	}
	if got := infoOf(s, "db.max_conns"); got.Usage != "most connections" || got.Value != 5 {
		t.Errorf("info %+v", got)
	}
	var calls []bindCfg
	g.Observe(context.Background(), func(c bindCfg) { calls = append(calls, c) })
	other := s.Define("other", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := bindCfg{URL: "postgres://x", MaxConns: 7, Timeout: time.Second, Hosts: []string{"a", "b"}, Note: "kept", internal: 3}
	got := g.Load()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Load() = %+v, want %+v", got, want)
	}
	got.Hosts[0] = "changed"
	if g.In(s.Snapshot()).Hosts[0] != "a" {
		t.Error("the value is shared")
	}
	if err := other.Override(t.Context(), 1, ""); err != nil {
		t.Fatal(err)
	}
	if err := patch(s, "db.timeout", "2s", "admin"); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	// other is not a field, so its override calls no observer of g.
	if len(calls) != 3 || calls[1].MaxConns != 7 || calls[2].Timeout != 2*time.Second {
		t.Errorf("calls %+v", calls)
	}

	type tagged struct {
		A int `yaml:"-"`
		B int `yaml:"'b_b'"`
	}
	for _, f := range []func(){
		func() { s.Bind("x", new(int)) },
		func() { s.Bind("x", (*bindCfg)(nil)) },
		func() { var other bindCfg; d := bindCfg{}; New().Bind("x", &d, Field(&other.URL, "")) },
		func() { d := bindCfg{}; New().Bind("x", &d, Field(&d.URL, ""), Field(&d.URL, "")) },
		func() { d := bindCfg{}; New().Bind("x", &d, Field(&d.internal, "")) },
		func() { d := tagged{}; New().Bind("x", &d, Field(&d.A, "")) },
		func() { d := bindCfg{}; New().Bind("-x", &d) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Error("no panic")
				}
			}()
			f()
		}()
	}
	d := tagged{}
	s2 := New(WithKeyNaming(KebabCase))
	s2.Bind("", &d, Skip(&d.A), Field(&d.B, ""))
	if infoOf(s2, "b_b").Key != "b_b" {
		t.Error("quoted tag name not used")
	}
	d2 := bindCfg{}
	s2.Bind("k", &d2, Field(&d2.MaxConns, ""), Skip(&d2.URL), Skip(&d2.Timeout), Skip(&d2.Hosts), Skip(&d2.Note))
	if infoOf(s2, "k.max-conns").Key != "k.max-conns" {
		t.Error("key naming not used")
	}
}

// TestBindFields checks Group.Var and Skip. Bind requires Field or Skip
// for every exported field, embedded structs included.
func TestBindFields(t *testing.T) {
	t.Parallel()
	type secretCfg struct {
		User     string
		Password string
		Timeout  time.Duration
	}
	s := New(WithLogger(discard))
	def := bindCfg{URL: "u", MaxConns: 5, Note: "kept"}
	g := s.Bind("db", &def,
		Field(&def.URL, ""),
		Field(&def.MaxConns, "", Dynamic()),
		Field(&def.Timeout, ""),
		Field(&def.Hosts, ""),
		Skip(&def.Note),
	)
	maxConns := g.Var(&def.MaxConns)
	if maxConns.Key() != "db.max_conns" || g.Var(&def.URL).Key() != "db.url" {
		t.Errorf("keys %q %q", maxConns.Key(), g.Var(&def.URL).Key())
	}
	if infoOf(s, "db.note").Key != "" {
		t.Error("a skipped field is a var")
	}
	sec := secretCfg{User: "app", Timeout: time.Second}
	sg := s.Bind("auth", &sec,
		Field(&sec.User, ""),
		Field(&sec.Password, "", Secret()),
		Field(&sec.Timeout, "", Dynamic()),
	)
	timeout := sg.Var(&sec.Timeout)
	s.Check(func(snap *Snapshot) error {
		if maxConns.In(snap) > 10 || timeout.In(snap) > time.Minute {
			return fmt.Errorf("db.max_conns %d or auth.timeout %s too big", maxConns.In(snap), timeout.In(snap))
		}
		return nil
	})
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := g.Load(); got.Note != "kept" || got.MaxConns != 5 {
		t.Errorf("Load() = %+v", got)
	}
	if err := maxConns.Override(t.Context(), 7, "admin"); err != nil {
		t.Fatal(err)
	}
	if g.Load().MaxConns != 7 {
		t.Error("an override through Var does not reach the group")
	}
	// The check read only the vars given by Var, so its error names only
	// them and is not redacted for the secret of the group.
	err := timeout.Override(t.Context(), time.Hour, "admin")
	wantError(t, err, "auth.timeout 1h0m0s too big", `(read db.max_conns from override "admin", auth.timeout from override "admin")`)
	if strings.Contains(err.Error(), "redacted") || strings.Contains(err.Error(), "auth.user") {
		t.Errorf("error %q", err)
	}

	type more struct {
		A, B, C int
	}
	var other bindCfg
	for name, f := range map[string]func(){
		"Var of a skipped field": func() { g.Var(&def.Note) },
		"Var of another struct":  func() { g.Var(&other.URL) },
		"Var of nil":             func() { g.Var((*string)(nil)) },
		"Skip and Field":         func() { d := more{}; New().Bind("x", &d, Field(&d.A, ""), Skip(&d.A)) },
		"Skip of nil":            func() { Skip((*int)(nil)) },
		"zero GroupField": func() {
			d := more{}
			New().Bind("x", &d, Field(&d.A, ""), Skip(&d.B), Skip(&d.C), GroupField{})
		},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: no panic", name)
				}
			}()
			f()
		}()
	}
	// The unexported field of bindCfg needed no Skip in the Bind above.
}

// Embedded is an exported struct type embedded in TestBindAllFields.
type Embedded struct{ N int }

// embedded is an unexported struct type embedded in TestBindAllFields.
type embedded struct{ M int }

// TestBindAllFields checks that Bind panics, naming the missing fields by
// their Go path and before it defines any var, unless every exported
// field has Field or Skip. The fields of an embedded struct are inlined,
// those of an unexported type too, as package yaml reads them; an
// embedded struct given with Field is one var. Unexported fields are
// never vars.
func TestBindAllFields(t *testing.T) {
	t.Parallel()
	type more struct {
		A, B, C int
		Embedded
		embedded
		d int
	}
	s := New(WithLogger(discard))
	d := more{d: 7}
	wantPanicMsg(t, `midflight: Bind("x"): the fields B, C, Embedded.N, embedded.M have no usage tag: give them with Field, or with Skip if they are not settings`, func() {
		s.Bind("x", &d, Field(&d.A, ""))
	})
	wantPanicMsg(t, `midflight: Bind("x"): the field embedded.M has no usage tag: give it with Field, or with Skip if it is not a setting`, func() {
		s.Bind("x", &d, Field(&d.A, ""), Skip(&d.B), Skip(&d.C), Skip(&d.Embedded))
	})
	wantPanicMsg(t, `midflight: Bind(""): the fields A, B, C, Embedded.N, embedded.M have no usage tag: give them with Field, or with Skip if they are not settings`, func() {
		s.Bind("", &d)
	})
	if n := len(slices.Collect(s.All())); n != 0 {
		t.Errorf("%d vars defined by the Binds that panicked", n)
	}
	g := s.Bind("x", &d, Field(&d.A, ""), Skip(&d.B), Skip(&d.C), Field(&d.Embedded, ""), Field(&d.M, ""))
	if g.Var(&d.Embedded).Key() != "x.embedded" || g.Var(&d.M).Key() != "x.m" || g.In(s.Snapshot()).d != 7 {
		t.Errorf("keys %q %q, value %+v", g.Var(&d.Embedded).Key(), g.Var(&d.M).Key(), g.In(s.Snapshot()))
	}
	// A struct with no exported field needs no GroupField.
	type none struct{ a int }
	if ng := s.Bind("y", &none{a: 1}); ng.In(s.Snapshot()).a != 1 {
		t.Error("the unexported field lost its value")
	}
}

// TestBindMatchesDefine checks that a struct var and the vars of Bind read
// the same files to the same values. In both, a file merges onto the files
// before it, down to the nested structs and maps of a field.
func TestBindMatchesDefine(t *testing.T) {
	t.Parallel()
	paths := mergeFiles(t,
		[2]string{"base.yaml", "db: {host: a, port: 1, tags: {x: 1}, hosts: [h1], tls: {cert: c}, inner: {min: 1, max: 2}}\n"},
		[2]string{"local.yaml", "db: {port: 2, tags: {y: 2}, hosts: [h2], tls: {key: k}, inner: {max: 3}}\n"})
	def := mergeCfg{Host: "def", Tags: map[string]int{"d": 0}}
	s := New(WithFiles(paths...), WithLogger(discard))
	db := s.Define("db", def, "")
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	bound := def
	s = New(WithFiles(paths...), WithLogger(discard))
	g := s.Bind("db", &bound, Field(&bound.Host, ""), Field(&bound.Port, ""), Field(&bound.Tags, ""),
		Field(&bound.Hosts, ""), Field(&bound.TLS, ""), Field(&bound.Pools, ""), Field(&bound.Inner, ""))
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := mergeCfg{Host: "a", Port: 2, Tags: map[string]int{"d": 0, "x": 1, "y": 2}, Hosts: []string{"h2"},
		TLS: &mergeTLS{Cert: "c", Key: "k"}, Inner: mergePool{1, 3}}
	if got := db.Load(); !reflect.DeepEqual(got, want) {
		t.Errorf("Define: %+v, want %+v", got, want)
	}
	if got := g.Load(); !reflect.DeepEqual(got, want) {
		t.Errorf("Bind: %+v, want %+v", got, want)
	}

	// So do the vars bound from usage tags, and the defaults stay as they
	// were.
	type taggedMerge struct {
		Host  string               `usage:"host"`
		Port  int                  `usage:"port"`
		Tags  map[string]int       `usage:"tags"`
		Hosts []string             `usage:"hosts"`
		TLS   *mergeTLS            `usage:"TLS files"`
		Pools map[string]mergePool `usage:"pools"`
		Inner mergePool            `usage:"inner"`
	}
	tagged := taggedMerge(def)
	s = New(WithFiles(paths...), WithLogger(discard))
	tg := s.Bind("db", &tagged, Field(&tagged.TLS, ""), Field(&tagged.Inner, "")) // sections, but one var each
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := mergeCfg(tg.Load()); !reflect.DeepEqual(got, want) {
		t.Errorf("Bind from tags: %+v, want %+v", got, want)
	}
	if got := s.keys["db.tags"].(*Var[any]).def; !reflect.DeepEqual(got, map[string]int{"d": 0}) {
		t.Errorf("default of db.tags = %#v", got)
	}
	if tls, inner := s.keys["db.tls"].(*Var[*mergeTLS]).def, s.keys["db.inner"].(*Var[mergePool]).def; tls != nil || inner != (mergePool{}) {
		t.Errorf("defaults of db.tls and db.inner = %#v, %#v", tls, inner)
	}
	info := infoOf(s, "db.hosts")
	info.Value.([]string)[0] = "changed"
	if got := tg.Load().Hosts; got[0] != "h2" {
		t.Errorf("Info.Value shares the value: %q", got)
	}
}

// TestGroupCheck checks Group.Check with a method expression. It accepts
// and refuses updates, runs on the values of a restart, names the group in
// its errors, redacts them when a field is secret, and panics when misused.
func TestGroupCheck(t *testing.T) {
	t.Parallel()
	newGroup := func(t *testing.T, secret bool) (s *Set, g *Group[limitsCfg], lo *Var[int], path string) {
		path = writeFile(t, "pool: {min: 1, max: 10}\n")
		s = New(WithFiles(path), WithLogger(discard))
		def := limitsCfg{}
		fields := []GroupField{Field(&def.Min, "", Dynamic()), Field(&def.Max, "")} // max is restart-only
		if secret {
			fields = append(fields, Field(&def.Password, "", Secret(), Dynamic()))
		} else {
			fields = append(fields, Skip(&def.Password))
		}
		g = s.Bind("pool", &def, fields...)
		g.Check(limitsCfg.Validate)
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		return s, g, g.Var(&def.Min), path
	}

	t.Run("update", func(t *testing.T) {
		t.Parallel()
		_, g, lo, path := newGroup(t, false)
		err := lo.Override(t.Context(), 11, "admin")
		if err == nil || err.Error() != `midflight: pool: min 11 exceeds max 10 (read pool.min from override "admin", pool.max from file `+strconv.Quote(path+":1:21")+`)` {
			t.Errorf("Override: %v", err)
		}
		if e, ok := errors.AsType[*Error](err); !ok || e.Key != "" || e.Err.Error() != "min 11 exceeds max 10" {
			t.Errorf("error %#v", e)
		}
		wantValue(t, lo, 1, SourceFile)
		if err := lo.Override(t.Context(), 5, "admin"); err != nil {
			t.Fatal(err)
		}
		if got := g.Load(); got.Min != 5 || got.Max != 10 {
			t.Errorf("Load() = %+v", got)
		}
	})

	t.Run("restart", func(t *testing.T) {
		t.Parallel()
		s, g, lo, path := newGroup(t, false)
		// max is restart-only: the running values accept 0, but a restart
		// does not.
		replaceFile(t, path, "pool: {min: 1, max: 0}\n")
		err := s.Reload(t.Context())
		if err == nil || err.Error() != `midflight: after a restart: pool: min 1 exceeds max 0 (read pool.min from file `+strconv.Quote(path+":1:13")+`, pool.max from file `+strconv.Quote(path+":1:21")+`)` {
			t.Errorf("Reload: %v", err)
		}
		if got := g.Load(); got.Max != 10 || len(s.Status().RestartRequired) != 0 {
			t.Errorf("Load() = %+v, status %+v", got, s.Status())
		}
		wantValue(t, lo, 1, SourceFile)
	})

	t.Run("secret", func(t *testing.T) {
		t.Parallel()
		s, _, lo, _ := newGroup(t, true)
		err := patch(s, "pool.password", "s3cret-10", "admin")
		if err == nil || err.Error() != `midflight: pool: check failed (redacted, as it read the secret pool.password) (read pool.min from file `+
			strconv.Quote(s.Files()[0].Path+":1:13")+`, pool.max from file `+strconv.Quote(s.Files()[0].Path+":1:21")+`, pool.password from override "admin")` {
			t.Errorf("Override: %v", err)
		}
		// The struct holds the secret, so any error of the check is redacted.
		wantError(t, lo.Override(t.Context(), 11, "admin"), "midflight: pool: check failed (redacted, as it read the secret pool.password)")
	})

	t.Run("no prefix", func(t *testing.T) {
		t.Parallel()
		s := New(WithLogger(discard))
		def := limitsCfg{Min: 3, Max: 2}
		g := s.Bind("", &def, Field(&def.Min, ""), Field(&def.Max, ""), Skip(&def.Password))
		g.Check(limitsCfg.Validate)
		wantError(t, s.Init(t.Context()), "midflight: the group of max, min: min 3 exceeds max 2")
	})

	t.Run("panics", func(t *testing.T) {
		t.Parallel()
		s := New(WithLogger(discard))
		def := limitsCfg{}
		g := s.Bind("pool", &def, Field(&def.Min, ""), Field(&def.Max, ""), Skip(&def.Password))
		wantPanicMsg(t, "midflight: Group.Check called with a nil function", func() { g.Check(nil) })
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantPanicMsg(t, "midflight: Group.Check called after Init", func() { g.Check(limitsCfg.Validate) })
	})
}

// sectionCfg is a config section of scalars read as a group.
// listSectionCfg is the same with a list.
type (
	sectionCfg struct {
		Host    string
		Port    int
		Timeout time.Duration
		Limit   int64
		Mode    string
		Verbose bool
		Ratio   float64
		Retries int
	}
	listSectionCfg struct {
		Host    string
		Port    int
		Timeout time.Duration
		Headers []string
	}
)

// newSectionGroups returns an initialized Set with a group of sectionCfg
// and one of listSectionCfg.
func newSectionGroups(tb testing.TB) (*Set, *Group[sectionCfg], *Group[listSectionCfg]) {
	tb.Helper()
	s := New(WithLogger(discard))
	flat := sectionCfg{Host: "localhost", Port: 80, Timeout: time.Second, Limit: 1 << 20, Mode: "tcp", Ratio: 0.5, Retries: 3}
	g := s.Bind("flat", &flat, Field(&flat.Host, ""), Field(&flat.Port, ""), Field(&flat.Timeout, ""), Field(&flat.Limit, ""),
		Field(&flat.Mode, ""), Field(&flat.Verbose, ""), Field(&flat.Ratio, ""), Field(&flat.Retries, ""))
	list := listSectionCfg{Host: "localhost", Port: 80, Timeout: time.Second, Headers: []string{"a: 1", "b: 2"}}
	l := s.Bind("list", &list, Field(&list.Host, ""), Field(&list.Port, ""), Field(&list.Timeout, ""), Field(&list.Headers, ""))
	if err := s.Init(tb.Context()); err != nil {
		tb.Fatal(err)
	}
	return s, g, l
}

// TestGroupAllocs checks that reading a group allocates only the copies of
// its lists. The struct is built once per snapshot and copied.
func TestGroupAllocs(t *testing.T) {
	// Not parallel: AllocsPerRun counts the allocations of the whole process.
	s, flat, list := newSectionGroups(t)
	for _, tt := range []struct {
		name string
		read func()
		want float64
	}{
		{"Load", func() { _ = flat.Load() }, 0},
		{"In", func() { _ = flat.In(s.Snapshot()) }, 0},
		{"Load with a list", func() { _ = list.Load() }, 1},
		{"In with a list", func() { _ = list.In(s.Snapshot()) }, 1},
	} {
		if n := testing.AllocsPerRun(100, tt.read); n != tt.want {
			t.Errorf("%s allocates %v times, want %v", tt.name, n, tt.want)
		}
	}
}

// TestGroupConsistent checks that concurrent readers of a group always see
// a whole update, matching the vars of the snapshot it is read from, while
// reloads change every field and overrides change one field or another
// var. A read after an update returns its values.
func TestGroupConsistent(t *testing.T) {
	t.Parallel()
	type cfg struct {
		A, B, C int
		D       []string
	}
	path := writeFile(t, "g: {a: 0, b: 0, c: 0}\n")
	s := New(WithFiles(path), WithLogger(discard))
	def := cfg{}
	dyn := Dynamic()
	g := s.Bind("g", &def, Field(&def.A, "", dyn), Field(&def.B, "", dyn), Field(&def.C, "", dyn), Field(&def.D, "", dyn))
	other := s.Define("other", 0, "", dyn)
	a, d := g.Var(&def.A), g.Var(&def.D)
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
				if v := g.Load(); v.A != v.B || v.B != v.C {
					t.Errorf("inconsistent group: %+v", v)
					return
				}
				snap := s.Snapshot()
				v := g.In(snap)
				if v.A != v.B || v.B != v.C || v.A != a.In(snap) || !slices.Equal(v.D, d.In(snap)) {
					t.Errorf("group %+v in a snapshot with a=%d d=%q", v, a.In(snap), d.In(snap))
					return
				}
				if len(v.D) > 0 {
					v.D[0] = "changed by a reader"
				}
			}
		})
	}
	var writers sync.WaitGroup
	writers.Go(func() {
		for i := 1; i <= 100; i++ {
			replaceFile(t, path, fmt.Sprintf("g: {a: %d, b: %d, c: %d}\n", i, i, i))
			if err := s.Reload(t.Context()); err != nil {
				t.Error(err)
				return
			}
		}
	})
	writers.Go(func() {
		for i := range 200 {
			want := []string{strconv.Itoa(i)}
			if err := d.Override(context.Background(), want, "admin"); err != nil {
				t.Error(err)
				return
			}
			if got := g.Load().D; !slices.Equal(got, want) {
				t.Errorf("Load after Override = %q, want %q", got, want)
				return
			}
			if err := other.Override(context.Background(), i, "admin"); err != nil {
				t.Error(err)
				return
			}
		}
	})
	writers.Wait()
	close(done)
	readers.Wait()
	if v := g.Load(); v.A != 100 || v.C != 100 || !slices.Equal(v.D, []string{"199"}) {
		t.Errorf("Load() = %+v after the updates", v)
	}
}

// BenchmarkGroupLoad reads a group of scalars and one with a list, with
// Load and with In.
func BenchmarkGroupLoad(b *testing.B) {
	s, flat, list := newSectionGroups(b)
	b.Run("flat", func(b *testing.B) {
		b.ReportAllocs()
		n := 0
		for range b.N {
			n += flat.Load().Port
		}
		_ = n
	})
	b.Run("list", func(b *testing.B) {
		b.ReportAllocs()
		n := 0
		for range b.N {
			n += len(list.Load().Headers)
		}
		_ = n
	})
	b.Run("in", func(b *testing.B) {
		b.ReportAllocs()
		n := 0
		for range b.N {
			n += flat.In(s.Snapshot()).Port
		}
		_ = n
	})
}

// tagCfg is a config struct whose fields declare their usage in tags. It
// has fields of every kind: scalars, a text type, a type with an Equal
// method, lists, a map, pointers, two sections given with Field (one var
// each, whatever the tags of their fields) and fields that are not
// settings.
type tagCfg struct {
	URL      string            `yaml:"url" usage:"database URL"`
	MaxConns int               `usage:"most connections"`
	Timeout  time.Duration     `usage:"query timeout"`
	Ratio    float64           `usage:"sampling ratio"`
	Debug    bool              `usage:"debug mode"`
	Hosts    []string          `usage:"allowed hosts"`
	Ports    []int             `usage:"ports"`
	Labels   map[string]string `usage:"labels"`
	Level    slog.Level        `usage:"log level"`
	Started  time.Time         `usage:"start time"`
	TLS      *mergeTLS         `usage:"TLS files"`
	Inner    tagInner          `usage:"pool sizes"`
	Name     *string           `usage:"optional name"`
	Any      any               `usage:"anything"`
	Derived  string            `yaml:"-"`
	Hidden   int               `yaml:"-" usage:"not a var: its yaml tag is -"`
	internal int
}

type tagInner struct {
	Min int `usage:"fewest"`
	Max int `usage:"most"`
}

// tagDefaults returns the defaults of the vars of tagCfg.
func tagDefaults() tagCfg {
	return tagCfg{URL: "postgres://localhost", MaxConns: 5, Timeout: time.Second, Hosts: []string{"h"},
		Labels: map[string]string{"d": "0"}, Level: slog.LevelInfo, Inner: tagInner{Max: 2}, Derived: "kept", Hidden: 3, internal: 4}
}

// bindTagCfg binds a tagCfg under the prefix db and initializes the Set
// from the files at paths, the environment env (through WithLookupEnv)
// and the command line args. If tags, the fields are bound from their
// usage tags, but for the sections TLS and Inner, which are given with
// Field to be one var each; otherwise each setting is given with Field
// and an empty usage. It returns the error of the flags or of Init.
func bindTagCfg(t *testing.T, tags bool, paths []string, env map[string]string, args ...string) (*Set, *Group[tagCfg], *strings.Builder, error) {
	t.Helper()
	flags := newFlags()
	s := New(WithFiles(paths...), WithEnvPrefix("APP"), WithFlags(flags), WithLogger(discard), WithUnknownKeys(RejectUnknownKeys),
		WithLookupEnv(func(name string) (string, bool) { v, ok := env[name]; return v, ok }))
	def := tagDefaults()
	var g *Group[tagCfg]
	if tags {
		g = s.Bind("db", &def, Field(&def.TLS, ""), Field(&def.Inner, ""))
	} else {
		g = s.Bind("db", &def, Field(&def.URL, ""), Field(&def.MaxConns, ""), Field(&def.Timeout, ""),
			Field(&def.Ratio, ""), Field(&def.Debug, ""), Field(&def.Hosts, ""), Field(&def.Ports, ""),
			Field(&def.Labels, ""), Field(&def.Level, ""), Field(&def.Started, ""), Field(&def.TLS, ""),
			Field(&def.Inner, ""), Field(&def.Name, ""), Field(&def.Any, ""))
	}
	var help strings.Builder
	s.PrintDefaults(&help)
	if err := flags.Parse(args); err != nil {
		return s, g, &help, err
	}
	return s, g, &help, s.Init(t.Context())
}

// TestBindTags checks that Bind binds a field with a usage tag and no
// Field or Skip, with the tag as usage and no options. It skips fields
// tagged yaml:"-", and a section given with Field is one var whatever its
// fields' tags.
func TestBindTags(t *testing.T) {
	t.Parallel()
	path := writeFile(t, "db:\n  url: postgres://x\n  ratio: 0.5\n  labels: {a: x}\n  tls: {cert: c}\n  inner: {min: 1}\n"+
		"  started: 2026-01-02T03:04:05Z\n  ports: [1, 2]\n  any: {k: v}\n")
	env := map[string]string{"APP_DB_MAX_CONNS": "7", "APP_DB_HOSTS": "a,b", "APP_DB_INNER": "{max: 9}", "APP_DB_LEVEL": "WARN"}
	s, g, _, err := bindTagCfg(t, true, []string{path}, env, "-db.debug", "-db.hosts", "c", "-db.hosts", "[d, e]", "-db.timeout", "3s", "-db.name", "n")
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for info := range s.All() {
		keys = append(keys, info.Key)
	}
	want := []string{"db.any", "db.debug", "db.hosts", "db.inner", "db.labels", "db.level", "db.max_conns", "db.name",
		"db.ports", "db.ratio", "db.started", "db.timeout", "db.tls", "db.url"}
	if !slices.Equal(keys, want) {
		t.Errorf("keys %q, want %q", keys, want)
	}
	if info := infoOf(s, "db.max_conns"); info.Usage != "most connections" || info.Value != 7 || info.Source != SourceEnv || info.Dynamic {
		t.Errorf("info %+v", info)
	}
	if info := infoOf(s, "db.inner"); info.Usage != "pool sizes" || info.Value != (tagInner{Min: 1, Max: 9}) {
		t.Errorf("info %+v", info)
	}
	name := "n"
	wantCfg := tagCfg{URL: "postgres://x", MaxConns: 7, Timeout: 3 * time.Second, Ratio: 0.5, Debug: true,
		Hosts: []string{"c", "d", "e"}, Ports: []int{1, 2}, Labels: map[string]string{"d": "0", "a": "x"}, Level: slog.LevelWarn,
		Started: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), TLS: &mergeTLS{Cert: "c"}, Inner: tagInner{Min: 1, Max: 9},
		Name: &name, Any: map[string]any{"k": "v"}, Derived: "kept", Hidden: 3, internal: 4}
	got := g.Load()
	if !reflect.DeepEqual(got, wantCfg) {
		t.Errorf("Load() = %+v,\nwant %+v", got, wantCfg)
	}
	got.Hosts[0], got.TLS.Cert = "changed", "changed"
	if got := g.Load(); got.Hosts[0] != "c" || got.TLS.Cert != "c" {
		t.Error("the value is shared")
	}
	// A var bound from its tag has no options: it is restart-only.
	if err := patch(s, "db.max_conns", "8", "admin"); !errors.Is(err, ErrRestartOnly) {
		t.Errorf("Override = %v, want ErrRestartOnly", err)
	}
	def := tagDefaults()
	g2 := New(WithLogger(discard)).Bind("db", &def, Field(&def.TLS, ""), Field(&def.Inner, ""))
	wantPanicMsg(t, `midflight: Group.Var: the field MaxConns was bound from its usage tag: read it with Group.Ref(&def.MaxConns), or give it with Field(&def.MaxConns, "") to get its var`, func() {
		g2.Var(&def.MaxConns)
	})
	if v := g2.Var(&def.Any); v.Key() != "db.any" { // a field of type any is a Var[any] anyway
		t.Errorf("Var(&def.Any).Key() = %q", v.Key())
	}
}

// TestBindTagsMatchField checks that a field bound from its usage tag
// behaves as the same field given with Field: keys, usage, help, values
// from every source, text of values, errors, pending restart-only values,
// and the built-in comparison of time.Time and NaN in reloads.
func TestBindTagsMatchField(t *testing.T) {
	t.Parallel()
	files := []string{"db:\n  url: postgres://x\n  ratio: .nan\n  labels: {a: x}\n  tls: {cert: c}\n  inner: {min: 1}\n" +
		"  started: 2026-01-02T03:04:05Z\n  ports: [1, 2]\n  any: [1, x]\n"}
	env := map[string]string{"APP_DB_MAX_CONNS": "7", "APP_DB_HOSTS": "a,b", "APP_DB_INNER": "{max: 9}", "APP_DB_LEVEL": "WARN", "APP_DB_NAME": ""}
	args := []string{"-db.debug", "-db.ports", "3", "-db.ports", "[4, 5]", "-db.timeout", "3s", "-db.labels", "{b: y}"}
	type result struct {
		Value   tagCfg
		Infos   []Info
		Help    string
		Err     string
		Status  []string
		Strings []string
	}
	run := func(t *testing.T, tags bool, path string, env map[string]string, args []string, reload string) result {
		t.Helper()
		s, g, help, err := bindTagCfg(t, tags, []string{path}, env, args...)
		r := result{Help: help.String()}
		if err != nil {
			r.Err = err.Error()
			return r
		}
		if reload != "" {
			replaceFile(t, path, reload)
			if err := s.Reload(t.Context()); err != nil {
				r.Err = err.Error()
			}
		}
		r.Value, r.Infos, r.Status = g.Load(), slices.Collect(s.All()), s.Status().RestartRequired
		if math.IsNaN(r.Value.Ratio) { // NaN != NaN for reflect.DeepEqual
			r.Value.Ratio = -1
		}
		for i, info := range r.Infos {
			if f, ok := info.Value.(float64); ok && math.IsNaN(f) {
				r.Infos[i].Value = "NaN"
			}
		}
		for _, e := range s.entries {
			r.Strings = append(r.Strings, fmt.Sprintf("%#v", e), s.flags.Lookup(e.common().key).Value.String())
		}
		return r
	}
	for _, tt := range []struct {
		name   string
		file   string
		env    map[string]string
		args   []string
		reload string
	}{
		{name: "values", file: files[0], env: env, args: args},
		{name: "same values again", file: files[0], env: env, args: args, // the same instant, NaN again: nothing pending
			reload: strings.Replace(files[0], "03:04:05Z", "04:04:05+01:00", 1)},
		{name: "pending", file: files[0], reload: "db: {max_conns: 9, hosts: [z], inner: {min: 2}, started: 2027-01-01T00:00:00Z, ratio: 1}\n"},
		{name: "file error", file: "db: {max_conns: x, inner: {min: [1]}}\n"},
		{name: "unknown field error", file: "db: {inner: {mid: 1}}\n"},
		{name: "env error", env: map[string]string{"APP_DB_RATIO": "abc"}},
		{name: "list error", env: map[string]string{"APP_DB_PORTS": "1,,2"}},
		{name: "flag error", args: []string{"-db.timeout", "5"}},
		{name: "bool flag error", args: []string{"-db.debug=maybe"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var results [2]result
			for i, tags := range []bool{false, true} {
				results[i] = run(t, tags, writeFile(t, tt.file), tt.env, tt.args, tt.reload)
			}
			field, tagged := results[0], results[1]
			// The two runs use files at different paths.
			re := regexp.MustCompile(`[^ "]*config\.yaml`)
			field.Err, tagged.Err = re.ReplaceAllString(field.Err, "config.yaml"), re.ReplaceAllString(tagged.Err, "config.yaml")
			for _, infos := range [][]Info{field.Infos, tagged.Infos} {
				for i := range infos {
					infos[i].Origin = re.ReplaceAllString(infos[i].Origin, "config.yaml")
				}
			}
			if !reflect.DeepEqual(field, tagged) {
				t.Errorf("Field:\n%+v\ntag:\n%+v", field, tagged)
			}
			switch {
			case field.Help == "":
				t.Error("no help")
			case tt.reload != "" && field.Err != "":
				t.Errorf("error %q", field.Err)
			case tt.name == "same values again" && field.Status != nil:
				t.Errorf("restart required for %q", field.Status)
			case tt.name == "pending" && !slices.Equal(field.Status, []string{"db.any", "db.hosts", "db.inner", "db.labels", "db.max_conns", "db.ports", "db.ratio", "db.started", "db.tls", "db.url"}):
				t.Errorf("restart required for %q", field.Status)
			case strings.HasSuffix(tt.name, "error") != (field.Err != ""):
				t.Errorf("error %q", field.Err)
			}
		})
	}
}

// TestBindTagsUsage checks that Field with an empty usage takes the usage
// tag, that Field and Skip are allowed on tagged fields (Skip also on
// yaml:"-" fields), and that the help shows the tags' text.
func TestBindTagsUsage(t *testing.T) {
	t.Parallel()
	type cfg struct {
		Addr    string        `usage:"listen address"`
		Timeout time.Duration `usage:"request timeout"`
		Workers int           `usage:"number of workers"`
		Plain   int           // given with Field: no tag, no usage
		Pool    *sync.Pool    `yaml:"-"`
		Clock   func() time.Time
		Derived string `yaml:"-"`
	}
	flags := newFlags()
	s := New(WithFlags(flags), WithLogger(discard))
	def := cfg{Addr: ":8080", Timeout: 5 * time.Second, Derived: "d"}
	g := s.Bind("server", &def,
		Field(&def.Timeout, "", Dynamic(), Positive()),
		Field(&def.Plain, ""),
		Skip(&def.Workers),
		Skip(&def.Clock),
		Skip(&def.Derived),
	)
	if got := infoOf(s, "server.timeout"); got.Usage != "request timeout" || !got.Dynamic {
		t.Errorf("info %+v", got)
	}
	if got := infoOf(s, "server.plain"); got.Key == "" || got.Usage != "" {
		t.Errorf("info %+v", got)
	}
	if got := infoOf(s, "server.workers"); got.Key != "" {
		t.Errorf("a skipped field with a usage tag is a var: %+v", got)
	}
	var b strings.Builder
	s.PrintDefaults(&b)
	want := `server:
  -server.addr string
    	listen address (default ":8080")
  -server.plain int
    	
  -server.timeout duration
    	request timeout (default 5s; dynamic)
`
	if got := b.String(); got != want {
		t.Errorf("help:\n%s\nwant:\n%s", got, want)
	}
	if err := flags.Parse([]string{"-server.addr", ":9090"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := g.Var(&def.Timeout).Override(t.Context(), time.Second, "admin"); err != nil {
		t.Fatal(err)
	}
	if got := g.Load(); got.Addr != ":9090" || got.Timeout != time.Second || got.Derived != "d" {
		t.Errorf("Load() = %+v", got)
	}
	if err := patch(s, "server.timeout", "-1s", "admin"); err == nil {
		t.Error("the option given to Field does not apply")
	}
}

// TestBindTagsPanics checks that Bind panics before it defines any var for
// exported fields with no usage tag, Field or Skip (naming them), and for
// a tagged field whose key is invalid.
func TestBindTagsPanics(t *testing.T) {
	t.Parallel()
	type partial struct {
		A int `usage:"a"`
		B int
		C string `yaml:"-"`
		D []string
	}
	s := New(WithLogger(discard))
	d := partial{}
	wantPanicMsg(t, `midflight: Bind("x"): the fields B, D have no usage tag: give them with Field, or with Skip if they are not settings`, func() {
		s.Bind("x", &d)
	})
	wantPanicMsg(t, `midflight: Bind("x"): the field D has no usage tag: give it with Field, or with Skip if it is not a setting`, func() {
		s.Bind("x", &d, Field(&d.B, "b"))
	})
	type badName struct {
		A int `usage:"a"`
		B int `yaml:"b.c" usage:"b"`
	}
	bad := badName{}
	wantPanicMsg(t, `midflight: Bind("x"): field B has the invalid key name "b.c"`, func() { s.Bind("x", &bad) })
	if n := len(slices.Collect(s.All())); n != 0 {
		t.Errorf("%d vars defined by the Binds that panicked", n)
	}
	type unreadable struct {
		C chan int `usage:"c"`
	}
	wantPanicMsg(t, `midflight: Define("x.c"): values of type chan int cannot be read`, func() { s.Bind("x", &unreadable{}) })
	if g := s.Bind("x", &d, Skip(&d.B), Skip(&d.D)); infoOf(s, "x.a").Usage != "a" || len(g.fields) != 1 {
		t.Errorf("fields %d, info %+v", len(g.fields), infoOf(s, "x.a"))
	}
}

// TestBindAllOrNothing checks that a Bind that panics (failed default
// check, duplicate or conflicting key, old key, env var or flag) defines
// none of its fields and leaves the Set usable. Bind used to define fields
// one at a time, so those before the failing one stayed, with their flags.
func TestBindAllOrNothing(t *testing.T) {
	t.Parallel()
	type pair struct {
		A int `usage:"a"`
		B int `usage:"b"`
	}
	type same struct {
		A int `yaml:"same" usage:"a"`
		B int `yaml:"same" usage:"b"`
	}
	flags := newFlags()
	flags.Int("t.b", 0, "a flag of the program")
	s := New(WithFlags(flags), WithEnvPrefix("APP"), WithLookupEnv(func(string) (string, bool) { return "", false }),
		WithLogger(discard))
	s.Define("e.b", 0, "")
	plain := New(WithLogger(discard)) // no flags or env, so key conflicts are found last
	plain.Define("e.b", 0, "")
	d := pair{A: 1, B: -1}
	for _, tt := range []struct {
		name, prefix, want string
		s                  *Set
		bind               func(s *Set, prefix string) // binds the fields A and B of d, or of a struct of its own
	}{
		{"default", "h", "midflight: invalid default value for h.b: -1 is not positive", s, func(s *Set, prefix string) {
			s.Bind(prefix, &d, Field(&d.A, ""), Field(&d.B, "", Positive()))
		}},
		{"same key", "h", `midflight: Bind("h"): fields A and B both have the key "h.same"`, s, func(s *Set, prefix string) {
			x := same{}
			s.Bind(prefix, &x)
		}},
		{"same key given first", "h", `midflight: Bind("h"): fields A and B both have the key "h.same"`, s, func(s *Set, prefix string) {
			x := same{}
			s.Bind(prefix, &x, Field(&x.B, ""))
		}},
		{"same environment variable", "h", `midflight: keys "h.a" and "h.b" have the same environment variable PORT`, s, func(s *Set, prefix string) {
			s.Bind(prefix, &d, Field(&d.A, "", EnvVar("PORT")), Field(&d.B, "", EnvVar("PORT")))
		}},
		{"environment variable of an old key", "h", `midflight: the old key "h.b" of key "h.a" and key "h.b" have the same environment variable APP_H_B`, s,
			func(s *Set, prefix string) { s.Bind(prefix, &d, Field(&d.A, "", Alias("b")), Field(&d.B, "")) }},
		{"existing flag", "e", "midflight: flag redefined: e.b", s, func(s *Set, prefix string) {
			s.Bind(prefix, &d, Field(&d.A, ""), Field(&d.B, ""))
		}},
		{"flag of the program", "t", "midflight: flag redefined: t.b", s, func(s *Set, prefix string) {
			s.Bind(prefix, &d, Field(&d.A, ""), Field(&d.B, ""))
		}},
		{"old key of another field", "h", `midflight: key "h.b" conflicts with old key "h.b" of key "h.a"`, plain, func(s *Set, prefix string) {
			s.Bind(prefix, &d, Field(&d.A, "", Alias("b")), Field(&d.B, ""))
		}},
		{"existing key", "e", `midflight: key "e.b" defined twice`, plain, func(s *Set, prefix string) {
			s.Bind(prefix, &d, Field(&d.A, ""), Field(&d.B, ""))
		}},
	} {
		wantPanicMsg(t, tt.want, func() { tt.bind(tt.s, tt.prefix) })
		var keys []string
		for info := range tt.s.All() {
			keys = append(keys, info.Key)
		}
		if !slices.Equal(keys, []string{"e.b"}) {
			t.Errorf("%s: keys %q after the panic", tt.name, keys)
		}
		if tt.s.root.find(tt.prefix+".a") != nil || tt.s.root.find(tt.prefix+".b") != nil && tt.prefix != "e" || tt.s.root.find("h.same") != nil {
			t.Errorf("%s: key left in the tree", tt.name)
		}
		if tt.s == s && (flags.Lookup(tt.prefix+".a") != nil || len(s.envs) != 1) {
			t.Errorf("%s: flag %v, environment variables %v after the panic", tt.name, flags.Lookup(tt.prefix+".a"), s.envs)
		}
	}

	// The Sets are still usable: the same keys bind again.
	d = pair{A: 1, B: 2}
	g := s.Bind("h", &d, Field(&d.A, "", Alias("old_a"), EnvVar("PORT")), Field(&d.B, "", Positive()))
	if err := flags.Parse([]string{"-h.a=3"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := g.Load(); got != (pair{3, 2}) {
		t.Errorf("Load() = %+v", got)
	}
	wantPanicMsg(t, `midflight: Bind("x") called after Init`, func() { x := pair{}; s.Bind("x", &x) })
	plain.Bind("h", &d, Field(&d.A, "", Alias("old_a")), Field(&d.B, ""))
	if got := plain.root.find("h.old_a"); got == nil || got.alias != "h.old_a" {
		t.Errorf("old key of h.a: %+v", got)
	}
}

// TestBindKeyValues checks a KeyValues field (Nakama's runtime.env), given
// with Field or a usage tag. Its pairs merge across files and repeated
// flags as with Define, and the group reads a copy.
func TestBindKeyValues(t *testing.T) {
	t.Parallel()
	type runtimeCfg struct {
		Path string    `usage:"path of the modules"`
		Env  KeyValues `usage:"environment of the modules"`
	}
	paths := mergeFiles(t,
		[2]string{"a.yaml", "runtime:\n  env:\n    - A=1\n    - B=2\n"},
		[2]string{"b.yaml", "runtime:\n  env: [B=3, C=x=y]\n"})
	for _, tags := range []bool{false, true} {
		t.Run(fmt.Sprint("tags=", tags), func(t *testing.T) {
			t.Parallel()
			flags := newFlags()
			s := New(WithFiles(paths...), WithFlags(flags), WithLogger(discard))
			def := runtimeCfg{Path: "/m"}
			var g *Group[runtimeCfg]
			if tags {
				g = s.Bind("runtime", &def)
			} else {
				g = s.Bind("runtime", &def, Field(&def.Path, ""), Field(&def.Env, "", OrZero(NotEmpty())))
			}
			var help strings.Builder
			s.PrintDefaults(&help)
			if !strings.Contains(help.String(), "-runtime.env key=value\n    \tenvironment of the modules (KEY=VALUE, or a YAML list of pairs") {
				t.Errorf("help:\n%s", help.String())
			}
			if err := flags.Parse([]string{"-runtime.env", "A=9", "-runtime.env", "D=4"}); err != nil {
				t.Fatal(err)
			}
			if err := s.Init(t.Context()); err != nil {
				t.Fatal(err)
			}
			want := runtimeCfg{Path: "/m", Env: KeyValues{"A": "9", "B": "3", "C": "x=y", "D": "4"}}
			got := g.Load()
			if !reflect.DeepEqual(got, want) {
				t.Errorf("Load() = %#v, want %#v", got, want)
			}
			got.Env["A"] = "changed"
			if g.Load().Env["A"] != "9" {
				t.Error("the value is shared with a reader")
			}
			if info := infoOf(s, "runtime.env"); info.Text != "[A=9, B=3, C=x=y, D=4]" || info.Origin != "-runtime.env" {
				t.Errorf("info %+v", info)
			}
			_, err := parseText(s.keys["runtime.env"], "nope") // as Override reads it
			wantError(t, err, `"nope" is not a KEY=VALUE pair`)
		})
	}
}

// TestBindAlias checks that the old keys of a field (see Alias) are
// relative to the prefix of Bind in files, environment and flags. With an
// empty prefix they are top-level keys.
func TestBindAlias(t *testing.T) {
	t.Parallel()
	type runtimeCfg struct {
		LuaMinCount int `usage:"fewest Lua VMs"`
		LuaMaxCount int `usage:"most Lua VMs"`
	}
	path := writeFile(t, "runtime:\n  min_count: 5\nmax_count: 9\n")
	flags := newFlags()
	s := New(WithFiles(path), WithFlags(flags), WithEnvPrefix("APP"), WithLogger(discard),
		WithLookupEnv(func(name string) (string, bool) { return "7", name == "APP_RUNTIME_MAX_COUNT" }))
	def := runtimeCfg{}
	g := s.Bind("runtime", &def, Field(&def.LuaMinCount, "", Alias("min_count")), Field(&def.LuaMaxCount, "", Alias("max_count")))
	var top struct {
		MaxCount int `usage:"most"`
	}
	s.Bind("", &top, Field(&top.MaxCount, "", Alias("old_max")))
	if flags.Lookup("runtime.min_count") == nil || flags.Lookup("old_max") == nil {
		t.Error("no flag for an old key")
	}
	if err := flags.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := g.Load(); got != (runtimeCfg{LuaMinCount: 5, LuaMaxCount: 7}) {
		t.Errorf("Load() = %+v", got)
	}
	if info := infoOf(s, "runtime.lua_max_count"); info.Origin != "$APP_RUNTIME_MAX_COUNT" {
		t.Errorf("origin %q", info.Origin)
	}
	want := []string{"$APP_RUNTIME_MAX_COUNT (use $APP_RUNTIME_LUA_MAX_COUNT)", path + `: "runtime.min_count" (use "runtime.lua_min_count")`}
	if got := s.Status().DeprecatedKeys; !slices.Equal(got, want) {
		t.Errorf("DeprecatedKeys %q, want %q", got, want)
	}
}
