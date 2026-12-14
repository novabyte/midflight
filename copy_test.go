// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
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

// TestStructStartsFromDefault checks that a source giving part of a struct
// keeps the other fields from the sources below or the default, and leaves
// the default unchanged, and that a null for the whole struct in a file
// gives no value, so the default applies again (before, it gave the zero
// value).
func TestStructStartsFromDefault(t *testing.T) {
	// Not parallel: t.Setenv.
	def := poolCfg{Host: "localhost", Port: 5432, Tags: map[string]int{"a": 1}}
	t.Setenv("SD_DB", "{port: 1}")
	path := writeFile(t, "db: {host: prod, tags: {b: 2}}\nptr: {port: 7}\n")
	s := New(WithFiles(path), WithEnvPrefix("SD"), WithLogger(discard))
	db := s.Define("db", def, "", Dynamic())
	s.Define("ptr", &poolCfg{Host: "h", Port: 1}, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The environment merges onto the file, which merges onto the default.
	if got, want := db.Load(), (poolCfg{Host: "prod", Port: 1, Tags: map[string]int{"a": 1, "b": 2}}); !reflect.DeepEqual(got, want) {
		t.Errorf("db from the environment = %+v, want %+v", got, want)
	}
	t.Setenv("SD_DB", "")
	s = New(WithFiles(path), WithEnvPrefix("SD"), WithLogger(discard))
	db = s.Define("db", def, "", Dynamic())
	ptr := s.Define("ptr", &poolCfg{Host: "h", Port: 1}, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, want := db.Load(), (poolCfg{Host: "prod", Port: 5432, Tags: map[string]int{"a": 1, "b": 2}}); !reflect.DeepEqual(got, want) {
		t.Errorf("db from the file = %+v, want %+v", got, want)
	}
	if got := *ptr.Load(); got.Host != "h" || got.Port != 7 {
		t.Errorf("ptr = %+v", got)
	}
	if !reflect.DeepEqual(def.Tags, map[string]int{"a": 1}) {
		t.Errorf("the default changed: %v", def.Tags)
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

// bag holds its items in unexported fields that only its Clone method
// copies.
type bag struct {
	items []string
	index map[string]int
}

func newBag(items ...string) bag {
	b := bag{items: items, index: make(map[string]int)}
	for i, item := range items {
		b.index[item] = i
	}
	return b
}

func (b bag) Clone() bag {
	return bag{items: slices.Clone(b.items), index: maps.Clone(b.index)}
}

// change changes b in place, as a reader sharing state with the var would.
func (b bag) change() {
	b.items[0] = "changed"
	b.index["changed"] = 0
}

func (b bag) String() string { return fmt.Sprint(b.items, len(b.index)) }

// ptrBag has a Clone method with a pointer receiver. It copies only a
// *ptrBag, as the method set of ptrBag does not include it.
type ptrBag struct{ items []string }

func (b *ptrBag) Clone() *ptrBag { return &ptrBag{items: slices.Clone(b.items)} }

// tree holds itself.
type tree struct {
	Name string
	Kids []tree
	Next map[string]*tree
}

// TestWithClone checks that a type given to WithClone is copied with its
// function at any depth (var, field, element, map value, pointer,
// interface), so its unexported state is shared neither with readers nor
// with callers of Define and Override. Nil values skip the function.
func TestWithClone(t *testing.T) {
	t.Parallel()
	type holder struct {
		Bag  bag
		Bags map[string]bag
		List []bag
		Ptr  *ptrBag
		Any  any
		Hdr  http.Header
	}
	s := New(WithLogger(discard), WithClone(bag.Clone), WithClone((*ptrBag).Clone),
		WithClone((*tls.Config).Clone), WithClone((*x509.CertPool).Clone))
	def := newBag("a")
	b := s.Define("bag", def, "", Dynamic())
	h := s.Define("holder", holder{Bag: newBag("a"), Bags: map[string]bag{"k": newBag("a")}, List: []bag{newBag("a")},
		Ptr: &ptrBag{items: []string{"a"}}, Any: newBag("a"), Hdr: http.Header{"A": {"1"}}}, "")
	conf := s.Define("tls", &tls.Config{ServerName: "a"}, "", Dynamic())
	pool := s.Define("pool", x509.NewCertPool(), "")
	noPool := s.Define("nopool", (*x509.CertPool)(nil), "") // Clone panics on nil
	hdr := s.Define("header", http.Header{"A": {"1"}}, "")  // a map: copied without its Clone method
	tr := s.Define("tree", tree{Name: "root", Kids: []tree{{Name: "kid"}}, Next: map[string]*tree{"n": {Name: "next"}}}, "")
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	def.change()
	b.Load().change()
	b.In(s.Snapshot()).change()
	b.Info().Value.(bag).change()
	if got := b.Load().String(); got != "[a] 1" {
		t.Errorf("bag = %s, want [a] 1", got)
	}

	hv := h.Load()
	hv.Bag.change()
	hv.Bags["k"].change()
	hv.List[0].change()
	hv.Ptr.items[0] = "changed"
	hv.Any.(bag).change()
	hv.Hdr["A"][0] = "changed"
	hv = h.Load()
	if got := fmt.Sprint(hv.Bag, hv.Bags["k"], hv.List[0], hv.Ptr.items, hv.Any, hv.Hdr["A"]); got != "[a] 1 [a] 1 [a] 1 [a] [a] 1 [1]" {
		t.Errorf("holder = %s", got)
	}

	// The Clone method of tls.Config is shallow, so its slices are shared:
	// the method decides.
	c := conf.Load()
	c.ServerName = "b"
	if c := conf.Load(); c.ServerName != "a" {
		t.Errorf("tls = %q", c.ServerName)
	}
	given := &tls.Config{ServerName: "o"}
	if err := conf.Override(t.Context(), given, "admin"); err != nil {
		t.Fatal(err)
	}
	given.ServerName = "changed"
	if c := conf.Load(); c == given || c.ServerName != "o" {
		t.Errorf("tls after changing the value given to Override = %q", c.ServerName)
	}

	p := pool.Load()
	p.AddCert(&x509.Certificate{Raw: []byte("cert")})
	if pool.Load().Equal(p) || !pool.Load().Equal(x509.NewCertPool()) {
		t.Error("the pool read shares its certificates with the var")
	}
	if noPool.Load() != nil {
		t.Error("a nil pool is not copied as nil")
	}

	hdr.Load()["A"][0] = "changed"
	hdr.Load().Set("B", "2")
	if got := hdr.Load(); !reflect.DeepEqual(got, http.Header{"A": {"1"}}) {
		t.Errorf("header = %v", got)
	}

	tv := tr.Load()
	tv.Kids[0].Name, tv.Next["n"].Name = "changed", "changed"
	if tv := tr.Load(); tv.Kids[0].Name != "kid" || tv.Next["n"].Name != "next" {
		t.Errorf("tree = %+v", tv)
	}

	for _, tt := range []struct {
		t    reflect.Type
		want bool
	}{
		{reflect.TypeFor[bag](), true},
		{reflect.TypeFor[struct{ B bag }](), true},
		{reflect.TypeFor[struct{ b bag }](), false}, // unexported fields are copied as they are
		{reflect.TypeFor[[2]bag](), true},
		{reflect.TypeFor[ptrBag](), false},
		{reflect.TypeFor[*ptrBag](), true},
		{reflect.TypeFor[struct{ n int }](), false},
		{reflect.TypeFor[time.Time](), false},
		{reflect.TypeFor[tree](), true},
	} {
		if got := s.funcs.needsCopy(tt.t); got != tt.want {
			t.Errorf("needsCopy(%v) = %v, want %v", tt.t, got, tt.want)
		}
	}
	if cloneHazard(reflect.TypeFor[ptrBag]()) || !cloneHazard(reflect.TypeFor[*ptrBag]()) {
		t.Error("the Clone method of *ptrBag is used for ptrBag")
	}
}

// counted has Clone and Equal methods that count their calls. It has no
// unexported fields, so a var may hold it without WithClone.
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
// value, at the top or nested, unless given with WithClone or WithEqual.
// Before these options it called the methods it found. Values are copied
// by their exported structure and compared as reflect.DeepEqual does.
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
	if s.funcs != nil {
		t.Error("a Set without WithClone or WithEqual has functions")
	}
}

// caseless is a string that a WithEqual function compares ignoring case.
type caseless string

// TestWithEqual checks that a WithEqual function decides whether an update
// changes a value, wherever its type appears (var, field, element, map
// value, pointer, interface). Nil values skip it, and the last function
// given for a type wins.
func TestWithEqual(t *testing.T) {
	t.Parallel()
	type holder struct {
		Name caseless
		List []caseless
		Tags map[string]caseless
		Ptr  *caseless
		Any  any
		Opt  *caseless
	}
	var calls atomic.Int64
	fold := func(a, b caseless) bool {
		calls.Add(1)
		return strings.EqualFold(string(a), string(b))
	}
	never := func(a, b caseless) bool { panic("not the last function") }
	s := New(WithLogger(discard), WithEqual(never), WithEqual(fold),
		WithEqual(func(a, b *caseless) bool { return fold(*a, *b) }))
	top := s.Define("top", caseless("a"), "", Dynamic())
	ptr := s.Define("ptr", (*caseless)(nil), "", Dynamic())
	x := caseless("x")
	h := s.Define("h", holder{Name: "a", List: []caseless{"a"}, Tags: map[string]caseless{"k": "a"}, Ptr: &x, Any: caseless("a")}, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	version := func(e entry) uint64 { return reflect.ValueOf(e.state()).Elem().FieldByName("version").Uint() }
	vt, vp, vh := version(top), version(ptr), version(h)
	if err := top.Override(t.Context(), "A", "admin"); err != nil {
		t.Fatal(err)
	}
	X := caseless("X")
	if err := h.Override(t.Context(), holder{Name: "A", List: []caseless{"A"}, Tags: map[string]caseless{"k": "A"}, Ptr: &X, Any: caseless("A")}, "admin"); err != nil {
		t.Fatal(err)
	}
	if version(top) != vt || version(h) != vh {
		t.Errorf("versions %d %d, want %d %d: a value equal for the function of WithEqual changed", version(top), version(h), vt, vh)
	}
	if err := h.Override(t.Context(), holder{Name: "b", List: []caseless{"A"}, Tags: map[string]caseless{"k": "A"}, Ptr: &X, Any: caseless("A")}, "admin"); err != nil {
		t.Fatal(err)
	}
	if version(h) == vh {
		t.Error("a field that differs is not a change")
	}
	// Nil pointers are compared without the function, which would
	// dereference them.
	n := calls.Load()
	if err := ptr.Override(t.Context(), nil, "admin"); err != nil {
		t.Fatal(err)
	}
	if version(ptr) != vp || calls.Load() != n {
		t.Errorf("nil pointer: version %d, want %d; %d calls", version(ptr), vp, calls.Load()-n)
	}
	if err := ptr.Override(t.Context(), &X, "admin"); err != nil {
		t.Fatal(err)
	}
	if version(ptr) == vp {
		t.Error("a pointer that is no longer nil is not a change")
	}

	// The comparison of nested values follows reflect.DeepEqual otherwise.
	for _, tt := range []struct {
		a, b holder
		want bool
	}{
		{holder{List: []caseless{}}, holder{List: nil}, false},
		{holder{Tags: map[string]caseless{"k": "a"}}, holder{Tags: map[string]caseless{"j": "a"}}, false},
		{holder{Any: 1}, holder{Any: int64(1)}, false},
		{holder{Any: caseless("a")}, holder{Any: "a"}, false},
		{holder{Opt: &x}, holder{Opt: &x}, true},
	} {
		if got := equalWith(s.funcs, tt.a, tt.b); got != tt.want {
			t.Errorf("equalWith(%+v, %+v) = %v, want %v", tt.a, tt.b, got, tt.want)
		}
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

// panicky is a value whose Equal function, given to WithEqual, panics
// when compared with 99.
type panicky struct{ V int }

func (p panicky) Equal(q panicky) bool {
	if q.V == 99 {
		panic("Equal")
	}
	return p.V == q.V
}

// TestEqualPanicStoresNothing checks that an update whose WithEqual
// function panics fails with the panic and stores nothing, so the values,
// the cached Snapshot and the observers stay consistent.
func TestEqualPanicStoresNothing(t *testing.T) {
	t.Parallel()
	var r recorder
	path := writeFile(t, "b: 1\na: {v: 1}\n")
	s := New(WithFiles(path), WithLogger(discard), WithMetricsHooks(r.metrics()), WithEqual(panicky.Equal))
	b := s.Define("b", 0, "", Dynamic())
	a := s.Define("a", panicky{}, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var seen []int
	b.Observe(context.Background(), func(c Change[int]) { seen = append(seen, c.Value) })
	_ = s.Snapshot() // caches the Snapshot, which the failed Reload must keep
	replaceFile(t, path, "b: 2\na: {v: 99}\n")
	wantPanic(t, s.Reload(t.Context()), "Equal", "a", path+":2:4")
	if b.Load() != 1 || b.In(s.Snapshot()) != 1 || a.Load() != (panicky{1}) || !slices.Equal(seen, []int{1}) {
		t.Errorf("after the panic: b = %d, in the Snapshot %d, a = %v, observer saw %v", b.Load(), b.In(s.Snapshot()), a.Load(), seen)
	}
	if st := s.Status(); st.Err == nil {
		t.Errorf("status %+v, want the panic", st)
	}
	wantPanic(t, a.Override(t.Context(), panicky{99}, "admin"), "Equal", "a", "admin")
	wantPanic(t, patch(s, "a", "{v: 99}", "admin"), "Equal", "a", "admin")
	if a.Load() != (panicky{1}) {
		t.Errorf("a = %v after the overrides", a.Load())
	}
	replaceFile(t, path, "b: 2\na: {v: 2}\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	if b.In(s.Snapshot()) != 2 || !slices.Equal(seen, []int{1, 2}) {
		t.Errorf("after a good reload: b = %d, observer saw %v", b.In(s.Snapshot()), seen)
	}
	r.wantPanics(t, "a/equal", "a/equal", "a/equal")
	r.mu.Lock()
	defer r.mu.Unlock()
	if want := []string{"a/override/panic", "a/override/panic"}; !slices.Equal(r.rejected, want) {
		t.Errorf("rejected %q, want %q", r.rejected, want)
	}
}

// TestCloneHazard checks that Define and Bind panic, before changing
// anything and naming the code to write, if a copy of the var reaches a
// type with a Clone method and unexported fields not given to WithClone.
// Copying such a value held by an interface panics too.
func TestCloneHazard(t *testing.T) {
	t.Parallel()
	type (
		withBag struct {
			Name string
			Bag  bag
		}
		withTLS struct {
			Addr string           `usage:"address"`
			TLS  *tls.Config      `usage:"TLS settings"`
			Pool []*x509.CertPool `yaml:"-"`
		}
		hidden struct {
			Name string
			bag  bag // unexported: copied as it is
		}
	)
	const (
		bagAdvice = "midflight.bag has a Clone method and unexported fields; register it with " +
			"midflight.WithClone(func(c midflight.bag) midflight.bag { return c.Clone() }) in New"
		tlsAdvice = "*tls.Config has a Clone method and unexported fields; register it with " +
			"midflight.WithClone(func(c *tls.Config) *tls.Config { return c.Clone() }) in New"
		poolAdvice = "*x509.CertPool has a Clone method and unexported fields; register it with " +
			"midflight.WithClone(func(c *x509.CertPool) *x509.CertPool { return c.Clone() }) in New"
	)
	s := New(WithLogger(discard))
	for _, tt := range []struct {
		name, want string
		define     func()
	}{
		{"field", `midflight: Define("field"): ` + bagAdvice, func() { s.Define("field", withBag{}, "") }},
		{"tls", `midflight: Define("tls"): ` + tlsAdvice, func() { s.Define("tls", &tls.Config{}, "") }},
		{"nested", `midflight: Define("nested"): ` + poolAdvice, func() { s.Define("nested", map[string][]*x509.CertPool{}, "") }},
		{"redacted", `midflight: Define("redacted"): ` + bagAdvice, func() { s.Define("redacted", Redact(newBag("a")), "") }},
		{"bind", `midflight: Bind("srv"): ` + tlsAdvice, func() {
			def := withTLS{}
			s.Bind("srv", &def)
		}},
		{"interface", "midflight: " + bagAdvice, func() { s.Define("interface", any(newBag("a")), "") }},
	} {
		wantPanicMsg(t, tt.want, tt.define)
	}
	if len(s.entries) != 0 || len(s.keys) != 0 {
		t.Errorf("vars defined: %v", s.keys)
	}

	// A nil interface value is copied as nil, without looking at
	// unexported fields.
	s.Define("nil", any((*tls.Config)(nil)), "")
	s.Define("hidden", hidden{bag: newBag("a")}, "")

	// Given to WithClone, the types are copied with their functions.
	ok := New(WithLogger(discard), WithClone(bag.Clone), WithClone((*tls.Config).Clone),
		WithClone((*x509.CertPool).Clone))
	ok.Define("field", withBag{}, "")
	ok.Define("tls", &tls.Config{}, "")
	ok.Define("nested", map[string][]*x509.CertPool{}, "")
	ok.Define("interface", any(newBag("a")), "")
	def := withTLS{TLS: &tls.Config{ServerName: "a"}}
	g := ok.Bind("srv", &def)
	if err := ok.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if v := g.Load(); v.TLS == def.TLS || v.TLS.ServerName != "a" {
		t.Errorf("group read %p (default %p)", v.TLS, def.TLS)
	}

	wantPanicMsg(t, "midflight: WithClone called with a nil function", func() { WithClone[bag](nil) })
	wantPanicMsg(t, "midflight: WithEqual called with a nil function", func() { WithEqual[bag](nil) })
}

// TestClonePanics checks that a WithClone function's panic is recovered on
// update paths as a PanicClone, redacted for a secret. On reads, which
// return no error, the panic reaches the caller.
func TestClonePanics(t *testing.T) {
	t.Parallel()
	wantReadPanic := func(t *testing.T, read func()) {
		t.Helper()
		defer func() {
			t.Helper()
			if r := recover(); r != "clone bug" {
				t.Errorf("read panicked with %v, want clone bug", r)
			}
		}()
		read()
	}
	t.Run("Override", func(t *testing.T) {
		t.Parallel()
		var r recorder
		s := New(WithLogger(discard), WithMetricsHooks(r.metrics()), WithClone(fragile.Clone))
		f := s.Define("f", fragile{}, "", Dynamic())
		token := s.Define("token", fragile{}, "", Secret(), Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		p := wantPanic(t, f.Override(t.Context(), fragile{N: 13}, "admin"), "clone bug", "f", "admin")
		if errors.Unwrap(p) != nil || p.kind != PanicClone {
			t.Errorf("kind %v", p.kind)
		}
		wantError(t, token.Override(t.Context(), fragile{N: 13}, "admin"), "midflight: token: panic: (redacted, as token is secret)")
		if f.Load().N != 0 {
			t.Error("the value changed")
		}
		r.wantPanics(t, "f/clone", "token/clone")
		r.mu.Lock()
		defer r.mu.Unlock()
		if want := []string{"f/override/panic", "token/override/panic"}; !slices.Equal(r.rejected, want) {
			t.Errorf("rejected %q, want %q", r.rejected, want)
		}
	})
	t.Run("Init", func(t *testing.T) {
		t.Parallel()
		// The flag of a merging var is read onto a Clone of the files'
		// value.
		var r recorder
		flags := newFlags()
		path := writeFile(t, "f: {n: 13}\n")
		s := New(WithFiles(path), WithFlags(flags), WithLogger(discard), WithMetricsHooks(r.metrics()), WithClone(fragile.Clone))
		f := s.Define("f", fragile{}, "")
		if err := flags.Parse([]string{"-f={n: 1}"}); err != nil {
			t.Fatal(err)
		}
		wantPanic(t, s.Init(t.Context()), "clone bug", "f", "-f")
		if f.Load().N != 0 {
			t.Error("the value changed")
		}
		r.wantPanics(t, "f/clone")
	})
	t.Run("after the values are applied", func(t *testing.T) {
		t.Parallel()
		var logs syncBuffer
		var r recorder
		s := New(WithLogger(textLogger(&logs, false)), WithMetricsHooks(r.metrics()), WithClone(fragile.Clone))
		f := s.Define("f", fragile{}, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		var values []int
		f.Observe(context.Background(), func(c Change[fragile]) { values = append(values, c.Value.N) })
		s.OnOverride(context.Background(), func(_ string, ops []OverrideOp) { values = append(values, -len(ops)) })
		// The value parsed from text is fresh, so it is stored without
		// Clone. The copy for the observer panics, but the OnOverride
		// function gets the value as text, which needs no copy.
		if err := patch(s, "f", "{n: 13}", "admin"); err != nil {
			t.Fatal(err)
		}
		syncSet(t, s)
		if got := f.String(); got != "{n: 13}" {
			t.Errorf("f = %s, want the value applied", got)
		}
		if !slices.Equal(values, []int{0, -1}) {
			t.Errorf("calls %v, want the first call of the observer and the call of the function", values)
		}
		r.mu.Lock()
		if want := []string{"f/clone"}; !slices.Equal(r.panics, want) {
			t.Errorf("panics reported %q, want %q", r.panics, want)
		}
		r.mu.Unlock()
		const want = `level=ERROR msg="midflight: Clone function panicked, values applied" key=f origin=admin err="midflight: admin: f: panic: clone bug" stack="goroutine `
		if strings.Count(logs.String(), want) != 1 {
			t.Errorf("not one record %s in\n%s", want, logs.String())
		}

		wantReadPanic(t, func() { f.Load() })
		wantReadPanic(t, func() { f.In(s.Snapshot()) })
		wantReadPanic(t, func() { f.Info() })
		wantReadPanic(t, func() { f.Observe(context.Background(), func(Change[fragile]) {}) })
		if got := s.Status(); !got.OK() {
			t.Errorf("status %+v", got)
		}
		if got, want := PanicClone.String(), "clone"; got != want {
			t.Errorf("PanicClone = %q, want %q", got, want)
		}
	})
	t.Run("Define", func(t *testing.T) {
		t.Parallel()
		s := New(WithLogger(discard), WithClone(fragile.Clone))
		wantReadPanic(t, func() { s.Define("f", fragile{N: 13}, "") })
	})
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
