// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// patchDB is the struct type of the vars in the tests of text overrides,
// which patch the value of the sources below them.
type patchDB struct {
	Host     string
	Port     int
	MaxConns int
	Tags     map[string]int
}

// wantPatched checks the value of v, with its source and origin.
func wantPatched[T any](t *testing.T, v *Var[T], want T, src Source, origin string) {
	t.Helper()
	got, info := v.Load(), v.Info()
	if !reflect.DeepEqual(got, want) || info.Source != src || info.Origin != origin {
		t.Errorf("%s = %+v from %v %q, want %+v from %v %q", v.Key(), got, info.Source, info.Origin, want, src, origin)
	}
}

// TestOverridePatch checks that the text of Tx.Patch for a struct var builds
// on the value of the sources below it. Before, {port: 6432} over the files'
// {prod.db 5432 50} gave {localhost 6432 10}, the default with the port,
// silently pointing a production database back at localhost.
//
// When the files change, the override keeps building on them: the fields it
// does not set follow the files, with the override as source and no "hidden
// value changed" record. OnOverride reports the text once, as a patch, and
// not the reads that build it again. A value given to Var.Override still
// replaces the whole value and hides the files; OnOverride reports it as a
// replace.
func TestOverridePatch(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{}
	setFile(fsys, "config.yaml", "db: {host: prod.db, port: 5432, max_conns: 50}\n")
	var logs syncBuffer
	s := New(WithFiles("config.yaml"), WithFS(fsys), WithLogger(textLogger(&logs, false)))
	db := s.Define("db", patchDB{Host: "localhost", Port: 5432, MaxConns: 10}, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var ops opCalls
	var calls []Change[patchDB] // appended by the goroutine of s, read after syncSet
	s.OnOverride(context.Background(), ops.record)
	db.Observe(context.Background(), func(c Change[patchDB]) { calls = append(calls, c) })

	if err := patch(s, "db", "{port: 6432}", "admin"); err != nil {
		t.Fatal(err)
	}
	patched := patchDB{Host: "prod.db", Port: 6432, MaxConns: 50}
	wantPatched(t, db, patched, SourceOverride, "admin")
	syncSet(t, s) // delivered alone, so the observer gets this value

	setFile(fsys, "config.yaml", "db: {host: prod2.db, port: 5433, max_conns: 60}\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantPatched(t, db, patchDB{Host: "prod2.db", Port: 6432, MaxConns: 60}, SourceOverride, "admin")
	syncSet(t, s)
	ops.want(t, opCall{"admin", []OverrideOp{patchOp("db", "{port: 6432}")}})
	var values []patchDB
	for _, c := range calls {
		values = append(values, c.Value)
	}
	if want := []patchDB{{Host: "prod.db", Port: 5432, MaxConns: 50}, patched, {Host: "prod2.db", Port: 6432, MaxConns: 60}}; !reflect.DeepEqual(values, want) {
		t.Errorf("observer called with %+v, want %+v", values, want)
	}
	if c := calls[len(calls)-1]; c.Source != SourceOverride || c.Origin != "admin" {
		t.Errorf("last change from %v %q, want the override", c.Source, c.Origin)
	}
	got := logs.String()
	if !strings.Contains(got, `msg="midflight: value changed" key=db value="{host: prod2.db, port: 6432, max_conns: 60, tags: null}" source=override origin=admin`) ||
		strings.Contains(got, "hidden value changed") {
		t.Errorf("logs of a change of the files below an override from text:\n%s", got)
	}

	// Var.Override replaces the whole value, so the files are hidden.
	if err := db.Override(t.Context(), patchDB{Port: 7}, "admin"); err != nil {
		t.Fatal(err)
	}
	setFile(fsys, "config.yaml", "db: {host: prod3.db}\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantPatched(t, db, patchDB{Port: 7}, SourceOverride, "admin")
	syncSet(t, s)
	ops.want(t, opCall{"admin", []OverrideOp{replace("db", "{host: \"\", port: 7, max_conns: 0, tags: null}")}})
	if got := logs.String(); !strings.Contains(got, `msg="midflight: hidden value changed" key=db`) {
		t.Errorf("a change of the files under Var.Override is not logged as hidden:\n%s", got)
	}
	if err := clearKey(s, "db", "admin"); err != nil {
		t.Fatal(err)
	}
	wantPatched(t, db, patchDB{Host: "prod3.db", Port: 5432, MaxConns: 10}, SourceFile, "config.yaml:1:5")
}

// TestOverridePatchSources checks that the text of an override made before
// Init builds on the environment and the flag of its var, which build on the
// files. Like the flag of such a var, Init checks the value it builds, not
// the text when given; invalid text is an error at once. A reload builds it
// again on the new files.
func TestOverridePatchSources(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{}
	setFile(fsys, "config.yaml", "db: {host: prod.db, port: 5432, max_conns: 50, tags: {a: 1, b: 2}}\n")
	env := map[string]string{"APP_DB": "{max_conns: 60, tags: {c: 3}}"}
	tooMany := Check(func(c patchDB) error {
		if c.MaxConns > 100 {
			return fmt.Errorf("max_conns %d above 100", c.MaxConns)
		}
		return nil
	})
	newSet := func() (*Set, *Var[patchDB]) {
		flags := newFlags()
		s := New(WithFiles("config.yaml"), WithFS(fsys), WithEnvPrefix("APP"), WithLookupEnv(mapEnv(env)), WithFlags(flags),
			WithLogger(discard))
		db := s.Define("db", patchDB{Host: "localhost", Tags: map[string]int{"d": 4}}, "", Dynamic(), tooMany)
		if err := flags.Parse([]string{"-db={tags: {b: null}}"}); err != nil {
			t.Fatal(err)
		}
		return s, db
	}

	s, db := newSet()
	wantError(t, patch(s, "db", "{port: x}", "deploy"), "midflight: db: ", "cannot unmarshal")
	if err := patch(s, "db", "{port: 6432, tags: {a: null}}", "deploy"); err != nil {
		t.Fatal(err)
	}
	var ops opCalls
	s.OnOverride(context.Background(), ops.record)
	wantPatched(t, db, patchDB{Host: "localhost", Tags: map[string]int{"d": 4}}, SourceDefault, "")
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantPatched(t, db, patchDB{Host: "prod.db", Port: 6432, MaxConns: 60, Tags: map[string]int{"c": 3, "d": 4}}, SourceOverride, "deploy")
	setFile(fsys, "config.yaml", "db: {host: prod2.db, tags: {a: 1, e: 5}}\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantPatched(t, db, patchDB{Host: "prod2.db", Port: 6432, MaxConns: 60, Tags: map[string]int{"c": 3, "d": 4, "e": 5}}, SourceOverride, "deploy")
	syncSet(t, s)
	ops.want(t) // none for an override of startup

	// Before Init, the check runs on the value that the text builds.
	s, db = newSet()
	if err := patch(s, "db", "{max_conns: 200}", "deploy"); err != nil {
		t.Fatalf("Override before Init checked the text alone: %v", err)
	}
	err := s.Init(t.Context())
	wantError(t, err, `midflight: override "deploy": db: max_conns 200 above 100`)
	for e := range Errors(err) {
		if e.Key != "db" || e.Source != SourceOverride || e.Origin != "deploy" {
			t.Errorf("error %+v, want the override of db from deploy", e)
		}
	}
	wantPatched(t, db, patchDB{Host: "localhost", Tags: map[string]int{"d": 4}}, SourceDefault, "")
}

// TestOverridePatchReloadError checks a read of the sources that builds the
// text of an override again on new files into a value that fails a check of
// its var. The read fails as a whole and changes nothing; its error names
// the key, the override and its origin. An override made before Init and
// since replaced is also built again on the new files, as a restart would
// build it, and fails the read after a restart.
func TestOverridePatchReloadError(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{}
	setFile(fsys, "config.yaml", "db: {host: staging.db, max_conns: 50}\nn: 1\n")
	prodLimit := Check(func(c patchDB) error {
		if c.Host == "prod.db" && c.MaxConns > 100 {
			return fmt.Errorf("max_conns %d too high for %s", c.MaxConns, c.Host)
		}
		return nil
	})
	s := New(WithFiles("config.yaml"), WithFS(fsys), WithLogger(discard))
	db := s.Define("db", patchDB{}, "", Dynamic(), prodLimit)
	n := s.Define("n", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := patch(s, "db", "{max_conns: 200}", "admin"); err != nil {
		t.Fatal(err)
	}
	staged := patchDB{Host: "staging.db", MaxConns: 200}
	wantPatched(t, db, staged, SourceOverride, "admin")

	setFile(fsys, "config.yaml", "db: {host: prod.db, max_conns: 50}\nn: 2\n")
	err := s.Reload(t.Context())
	if err == nil || err.Error() != `midflight: override "admin": db: max_conns 200 too high for prod.db` {
		t.Fatalf("Reload: %v, want the error of the override", err)
	}
	if errs := slices.Collect(Errors(err)); len(errs) != 1 || errs[0].Key != "db" || errs[0].Source != SourceOverride || errs[0].Origin != "admin" {
		t.Errorf("Errors = %+v, want one of the override of db from admin", errs)
	}
	wantPatched(t, db, staged, SourceOverride, "admin")
	wantValue(t, n, 1, SourceFile)
	if st := s.Status(); st.Err == nil {
		t.Errorf("Status %+v, want the error", st)
	}
	// A new override builds on the running values, not on the refused files.
	if err := patch(s, "db", "{max_conns: 300}", "admin"); err != nil {
		t.Fatal(err)
	}
	wantPatched(t, db, patchDB{Host: "staging.db", MaxConns: 300}, SourceOverride, "admin")
	if err := clearKey(s, "db", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantPatched(t, db, patchDB{Host: "prod.db", MaxConns: 50}, SourceFile, "config.yaml:1:5")
	wantValue(t, n, 2, SourceFile)

	// An override made before Init, then replaced.
	fsys = fstest.MapFS{}
	setFile(fsys, "config.yaml", "db: {host: staging.db, max_conns: 50}\n")
	s = New(WithFiles("config.yaml"), WithFS(fsys), WithLogger(discard))
	db = s.Define("db", patchDB{}, "", Dynamic(), prodLimit)
	if err := patch(s, "db", "{max_conns: 200}", "deploy"); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := patch(s, "db", "{max_conns: 80}", "admin"); err != nil {
		t.Fatal(err)
	}
	setFile(fsys, "config.yaml", "db: {host: prod.db, max_conns: 50}\n")
	err = s.Reload(t.Context())
	if err == nil || err.Error() != `midflight: after a restart: override "deploy": db: max_conns 200 too high for prod.db` {
		t.Fatalf("Reload: %v, want the error of the override of startup", err)
	}
	wantPatched(t, db, patchDB{Host: "staging.db", MaxConns: 80}, SourceOverride, "admin")
}

// TestOverridePatchRestartOnly checks that the text of an override of a
// restart-only var, made before Init, is built again on new files as its
// pending value, which a restart applies with the override as source. An
// override after Init is refused before its text is read.
func TestOverridePatchRestartOnly(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{}
	setFile(fsys, "config.yaml", "db: {host: prod.db, max_conns: 50}\n")
	var logs syncBuffer
	s := New(WithFiles("config.yaml"), WithFS(fsys), WithLogger(textLogger(&logs, false)))
	db := s.Define("db", patchDB{}, "")
	if err := patch(s, "db", "{port: 6432}", "deploy"); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	running := patchDB{Host: "prod.db", Port: 6432, MaxConns: 50}
	wantPatched(t, db, running, SourceOverride, "deploy")
	setFile(fsys, "config.yaml", "db: {host: prod2.db, max_conns: 50}\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantPatched(t, db, running, SourceOverride, "deploy")
	if !db.Info().RestartRequired || !slices.Equal(s.Status().RestartRequired, []string{"db"}) {
		t.Errorf("Info %+v, Status %+v: want a restart required", db.Info(), s.Status())
	}
	syncSet(t, s)
	if got := logs.String(); !strings.Contains(got, `msg="midflight: value changed, restart required" key=db value="{host: prod2.db, port: 6432, max_conns: 50, tags: null}" source=override origin=deploy`) {
		t.Errorf("logs:\n%s", got)
	}
	for _, text := range []string{"{port: 1}", "{port: x}"} {
		if err := patch(s, "db", text, "admin"); !errors.Is(err, ErrRestartOnly) {
			t.Errorf("Override(%q) after Init: %v, want ErrRestartOnly", text, err)
		}
	}
}

// TestNullDeletes checks that an explicit null deletes a map entry from
// every source that builds on the one below, as in a JSON merge patch: a
// file onto the default, the environment, a flag and an override. This
// holds at any depth and whatever the type of the map values. A null for a
// struct field or a whole value sets nothing, so the value below stays, an
// empty value adds no entry, and a list replaces the list below whole.
// Before, a null left the zero value in the map ("a": ""), and gave the
// zero value to a field or a whole value.
func TestNullDeletes(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{}
	setFile(fsys, "config.yaml", "m: {a: null, f: 6, h:}\nst: {host: null, tags: {x: null}}\nptrs: {a: null}\n"+
		"anys: {a: null, n: {x: null, y: 1}}\nlist: [{a: null, b: 2}]\nwhole: null\n")
	env := map[string]string{"APP_M": "{b: null}", "APP_WHOLE": "{b: 2}"}
	flags := newFlags()
	s := New(WithFiles("config.yaml"), WithFS(fsys), WithEnvPrefix("APP"), WithLookupEnv(mapEnv(env)), WithFlags(flags),
		WithLogger(discard))
	m := s.Define("m", map[string]int{"a": 1, "b": 2, "c": 3, "d": 4, "e": 5}, "", Dynamic())
	st := s.Define("st", patchDB{Host: "h", Port: 1, Tags: map[string]int{"x": 1, "y": 2}}, "")
	ptrs := s.Define("ptrs", map[string]*int{"a": new(1), "b": new(2)}, "")
	anys := s.Define("anys", map[string]any{"a": 1, "n": map[string]any{"x": 1}}, "")
	list := s.Define("list", []map[string]int{{"x": 1}}, "")
	whole := s.Define("whole", map[string]int{"a": 1}, "")
	if err := flags.Parse([]string{"-m={c: null}"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantPatched(t, m, map[string]int{"d": 4, "e": 5, "f": 6}, SourceFlag, "-m")
	wantPatched(t, st, patchDB{Host: "h", Port: 1, Tags: map[string]int{"y": 2}}, SourceFile, "config.yaml:2:5")
	wantPatched(t, ptrs, map[string]*int{"b": new(2)}, SourceFile, "config.yaml:3:7")
	wantPatched(t, anys, map[string]any{"n": map[string]any{"y": int64(1)}}, SourceFile, "config.yaml:4:7")
	wantPatched(t, list, []map[string]int{{"b": 2}}, SourceFile, "config.yaml:5:7")
	wantPatched(t, whole, map[string]int{"a": 1, "b": 2}, SourceEnv, "$APP_WHOLE")
	if err := patch(s, "m", "{d: null, g: 7}", "admin"); err != nil {
		t.Fatal(err)
	}
	wantPatched(t, m, map[string]int{"e": 5, "f": 6, "g": 7}, SourceOverride, "admin")
	// When the files change, the override is built again on the files, the
	// environment and the flag, so the default gives a again.
	setFile(fsys, "config.yaml", "m: {d: 4, e: null, i: 9}\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantPatched(t, m, map[string]int{"a": 1, "g": 7, "i": 9}, SourceOverride, "admin")
}

// TestOverridePatchSecret checks that the text override of a secret struct
// var, and of Redacted struct and map vars, builds on the sources below it
// as for any var. Its errors, when given or when a reload builds it again,
// and the logs never show the value.
func TestOverridePatchSecret(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{}
	setFile(fsys, "config.yaml", "db: {host: s3cret-a.db, max_conns: 50}\ncreds: {host: s3cret-b.db, port: 5432}\n"+
		"keys: {a: s3cret-1, b: s3cret-2}\n")
	var logs syncBuffer
	prodLimit := func(c patchDB) error {
		if c.Host == "s3cret-prod.db" && c.MaxConns > 100 {
			return fmt.Errorf("max_conns %d too high for %s", c.MaxConns, c.Host)
		}
		return nil
	}
	s := New(WithFiles("config.yaml"), WithFS(fsys), WithLogger(textLogger(&logs, true)))
	db := s.Define("db", patchDB{}, "", Secret(), Dynamic(), Check(prodLimit))
	creds := s.Define("creds", Redact(patchDB{}), "", Dynamic(), Check(func(r Redacted[patchDB]) error { return prodLimit(r.Reveal()) }))
	keys := s.Define("keys", Redact(map[string]string{"z": "s3cret-0"}), "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, o := range []struct{ key, text string }{{"db", "{max_conns: 200}"}, {"creds", "{max_conns: 200}"}, {"keys", "{a: null, c: s3cret-3}"}} {
		if err := patch(s, o.key, o.text, "admin"); err != nil {
			t.Fatal(err)
		}
	}
	wantPatched(t, db, patchDB{Host: "s3cret-a.db", MaxConns: 200}, SourceOverride, "admin")
	if got, want := creds.Load().Reveal(), (patchDB{Host: "s3cret-b.db", Port: 5432, MaxConns: 200}); !reflect.DeepEqual(got, want) {
		t.Errorf("creds = %+v, want %+v", got, want)
	}
	if got, want := keys.Load().Reveal(), map[string]string{"z": "s3cret-0", "b": "s3cret-2", "c": "s3cret-3"}; !reflect.DeepEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}

	var errs []error
	for _, file := range []string{
		"db: {host: s3cret-prod.db}\ncreds: {host: s3cret-b.db}\nkeys: {b: s3cret-4}\n",
		"db: {host: s3cret-a.db}\ncreds: {host: s3cret-prod.db}\nkeys: {b: s3cret-4}\n",
	} {
		setFile(fsys, "config.yaml", file)
		errs = append(errs, s.Reload(t.Context()))
	}
	wantError(t, errs[0], `midflight: override "admin": db: invalid value for db (redacted)`)
	wantError(t, errs[1], `midflight: override "admin": creds: invalid value for creds (redacted)`)
	errs = append(errs, patch(s, "db", "{max_conns: s3cret-x}", "admin"), patch(s, "creds", "{host: [s3cret-y]}", "admin"),
		patch(s, "keys", "{a: [s3cret-z]}", "admin"))
	for _, err := range errs {
		if err == nil || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("error %v, want one that does not show the value", err)
		}
	}
	setFile(fsys, "config.yaml", "db: {host: s3cret-c.db}\ncreds: {host: s3cret-d.db}\nkeys: {b: s3cret-5}\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, want := keys.Load().Reveal(), map[string]string{"z": "s3cret-0", "b": "s3cret-5", "c": "s3cret-3"}; !reflect.DeepEqual(got, want) {
		t.Errorf("keys after a reload = %v, want %v", got, want)
	}
	syncSet(t, s)
	if got := logs.String(); strings.Contains(got, "s3cret") {
		t.Errorf("secret shown in the logs:\n%s", got)
	}
}

// TestNullSetsNothing checks that a null gives no value through every
// source, so the source below applies, as removing a member of a JSON
// merge patch (RFC 7386) does: a file key (also for a pointer, an any, a
// list or a map var), an environment variable, a flag (a list flag adds no
// item) and Tx.Patch (which clears the override). In a struct merged onto
// the value below, a null field keeps the value below, also for a pointer
// field, while a null map entry is deleted. A string var takes the text
// null as it is, and [] sets an empty list. Only an override with the
// value, or the replace that Set.Overrides gives for it, sets a pointer
// to nil. Before, a null gave the zero value.
func TestNullSetsNothing(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{}
	setFile(fsys, "base.yaml", "port: 1\nptr: 5\nname: base\nany: {a: 1}\nlist: [a]\nm: {a: 1, b: 2}\n"+
		"db: {host: base.db, port: 5432, tags: {x: 1}}\ncfg: {tls: {cert: c1}, inner: {min: 1}}\n")
	setFile(fsys, "local.yaml", "port: ~\nptr: null\nname: null\nany: !!null\nlist: null\nm: {a: null}\n"+
		"db: {host: null, max_conns: 9}\ncfg: {tls: null, inner: {min: null, max: 2}}\n")
	env := map[string]string{"APP_PORT": "null", "APP_PTR": " ~ ", "APP_NAME": "null", "APP_ANY": "--- null",
		"APP_LIST": "[]", "APP_DB": "{port: null, max_conns: 10}"}
	flags := newFlags()
	s := New(WithFiles("base.yaml", "local.yaml"), WithFS(fsys), WithEnvPrefix("APP"), WithLookupEnv(mapEnv(env)),
		WithFlags(flags), WithLogger(discard))
	port := s.Define("port", 0, "", Dynamic())
	ptr := s.Define("ptr", (*int)(nil), "", Dynamic())
	name := s.Define("name", "", "")
	anyVar := s.Define("any", any(nil), "")
	list := s.Define("list", []string(nil), "")
	m := s.Define("m", map[string]int(nil), "")
	db := s.Define("db", patchDB{}, "", Dynamic())
	cfg := s.Define("cfg", mergeCfg{}, "")
	parseFlags(t, flags, "-port=null", "-list", "null", "-db={max_conns: null}")
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantPatched(t, port, 1, SourceFile, "base.yaml:1:7")
	wantPatched(t, ptr, new(5), SourceFile, "base.yaml:2:6")
	wantPatched(t, name, "null", SourceEnv, "$APP_NAME")
	wantPatched(t, anyVar, any(map[string]any{"a": int64(1)}), SourceFile, "base.yaml:4:6")
	wantPatched(t, list, []string{}, SourceEnv, "$APP_LIST")
	wantPatched(t, m, map[string]int{"b": 2}, SourceFile, "local.yaml:6:4")
	wantPatched(t, db, patchDB{Host: "base.db", Port: 5432, MaxConns: 10, Tags: map[string]int{"x": 1}}, SourceFlag, "-db")
	wantPatched(t, cfg, mergeCfg{TLS: &mergeTLS{Cert: "c1"}, Inner: mergePool{1, 2}}, SourceFile, "local.yaml:8:6")

	if err := port.Override(t.Context(), 3, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := patch(s, "port", "null", "admin"); err != nil {
		t.Fatal(err)
	}
	wantPatched(t, port, 1, SourceFile, "base.yaml:1:7")
	if err := patch(s, "db", "{host: null, port: 6432}", "admin"); err != nil {
		t.Fatal(err)
	}
	wantPatched(t, db, patchDB{Host: "base.db", Port: 6432, MaxConns: 10, Tags: map[string]int{"x": 1}}, SourceOverride, "admin")
	if err := patch(s, "ptr", "~", "admin"); err != nil {
		t.Fatal(err)
	}
	wantPatched(t, ptr, new(5), SourceFile, "base.yaml:2:6")
	if err := ptr.Override(t.Context(), nil, "admin"); err != nil {
		t.Fatal(err)
	}
	wantPatched(t, ptr, nil, SourceOverride, "admin")
	ops := s.Overrides()
	if want := []OverrideOp{patchOp("db", "{host: null, port: 6432}"), replace("ptr", "null")}; !slices.Equal(ops, want) {
		t.Fatalf("Overrides() = %+v, want %+v", ops, want)
	}
	peer := New(WithLogger(discard))
	peerPtr := peer.Define("ptr", new(7), "", Dynamic())
	if err := peer.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := peer.Update(t.Context(), "peer:a", func(tx *Tx) error { tx.Apply(ops[1]); return nil }); err != nil {
		t.Fatal(err)
	}
	wantPatched(t, peerPtr, nil, SourceOverride, "peer:a")
}
