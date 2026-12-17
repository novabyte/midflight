// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// TestNonStringKeys checks that file keys must be strings, since 404 and
// "404" would name the same var.
func TestNonStringKeys(t *testing.T) {
	t.Parallel()
	s := New(WithFiles(writeFile(t, "codes:\n  404: a\n  true: b\n  ~: c\n  ok: d\n")), WithLogger(discard))
	s.Define("codes.404", "", "")
	s.Define("codes.ok", "", "")
	err := s.Init(t.Context())
	wantError(t, err,
		":2:3: the mapping key 404 is a number, not a string; quote it if it is a name",
		":3:3: the mapping key true is a boolean, not a string",
		":4:3: a null mapping key is not a string")
	s = New(WithFiles(writeFile(t, "codes:\n  \"404\": a\n")), WithLogger(discard))
	s.Define("codes.404", "", "")
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// TestFiles checks WithFiles and WithOptionalFiles: files are read in
// option order, later ones taking precedence, and a missing optional file
// provides no values.
func TestFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a, b, c := filepath.Join(dir, "a.yaml"), filepath.Join(dir, "b.yaml"), filepath.Join(dir, "c.yaml")
	missing := filepath.Join(dir, "missing.yaml")
	os.WriteFile(a, []byte("x: 1\ny: 1\nz: 1\n"), 0o644)
	os.WriteFile(b, []byte("y: 2\nz: 2\n"), 0o644)
	os.WriteFile(c, []byte("z: 3\n"), 0o644)
	s := New(WithFiles(a), WithOptionalFiles(missing, b), WithFiles(c), WithLogger(discard))
	x := s.Define("x", 0, "")
	y := s.Define("y", 0, "")
	z := s.Define("z", 0, "")
	want := []File{{Path: a}, {Path: missing, Optional: true}, {Path: b, Optional: true}, {Path: c}}
	if got := s.Files(); !slices.Equal(got, want) {
		t.Errorf("Files() = %+v, want %+v", got, want)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, x, 1, SourceFile)
	wantValue(t, y, 2, SourceFile)
	wantValue(t, z, 3, SourceFile)
	if got := z.Info().Origin; got != c+":1:4" {
		t.Errorf("origin %q", got)
	}
	if got := s.Files(); !slices.Equal(got, want) {
		t.Errorf("Files() after Init = %+v, want %+v", got, want)
	}

	s = New(WithFiles(a, missing), WithLogger(discard))
	s.Define("x", 0, "")
	s.Define("y", 0, "")
	s.Define("z", 0, "")
	wantError(t, s.Init(t.Context()), "midflight: "+statError(t, missing))

	if got := New().Files(); got != nil {
		t.Errorf("files without options %+v", got)
	}
	for name, opt := range map[string]func(...string) Option{"WithFiles": WithFiles, "WithOptionalFiles": WithOptionalFiles} {
		wantPanicMsg(t, "midflight: "+name+" called with an empty path", func() { opt(a, "") })
	}
}

// TestFilesMerge checks that each file merges onto the files before it,
// or onto the default. Structs and maps merge at every depth, lists and
// scalars replace, null deletes a map entry and sets nothing elsewhere
// (before, it gave the zero value), as an empty value does. Source and
// origin are those of the last file that sets the var.
func TestFilesMerge(t *testing.T) {
	t.Parallel()
	const base = "db:\n  host: a\n  port: 1\n  tags: {x: 1}\n  hosts: [h1, h2]\n  tls: {cert: c1, key: k1}\n" +
		"  pools: {read: {min: 1, max: 2}}\n  inner: {min: 1, max: 2}\nm: {y: 2}\nmp: {a: {min: 1, max: 2}}\n"
	def := mergeCfg{Host: "def", Tags: map[string]int{"d": 0}, TLS: &mergeTLS{Cert: "dc"}}
	newSet := func(t *testing.T, files ...[2]string) (*Var[mergeCfg], *Var[map[string]int], *Var[map[string]*mergePool], []string) {
		t.Helper()
		paths := mergeFiles(t, files...)
		s := New(WithFiles(paths...), WithLogger(discard))
		db := s.Define("db", def, "", Dynamic())
		m := s.Define("m", map[string]int{"x": 1}, "", Dynamic())
		mp := s.Define("mp", map[string]*mergePool(nil), "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		return db, m, mp, paths
	}

	t.Run("merge", func(t *testing.T) {
		t.Parallel()
		db, m, mp, paths := newSet(t, [2]string{"base.yaml", base}, [2]string{"local.yaml",
			"db:\n  port: 2\n  tags: {y: 2}\n  hosts: [h3]\n  tls: {key: k2}\n  pools: {read: {max: 3}, write: {min: 4}}\n" +
				"  inner: {max: 3}\nmp: {a: {max: 5}, b: {min: 6}}\n"})
		want := mergeCfg{Host: "a", Port: 2, Tags: map[string]int{"d": 0, "x": 1, "y": 2}, Hosts: []string{"h3"},
			TLS: &mergeTLS{Cert: "c1", Key: "k2"}, Pools: map[string]mergePool{"read": {1, 3}, "write": {4, 0}}, Inner: mergePool{1, 3}}
		if got := db.Load(); !reflect.DeepEqual(got, want) {
			t.Errorf("db = %+v, want %+v", got, want)
		}
		if info := db.Info(); info.Source != SourceFile || info.Origin != paths[1]+":2:3" {
			t.Errorf("db from %v %q, want the file %s:2:3", info.Source, info.Origin, paths[1])
		}
		if got, want := m.Load(), map[string]int{"x": 1, "y": 2}; !reflect.DeepEqual(got, want) {
			t.Errorf("m = %v, want %v (merged with the default)", got, want)
		}
		if got := m.Info().Origin; got != paths[0]+":9:4" {
			t.Errorf("m from %q, want the base file", got)
		}
		if got, want := mp.Load(), map[string]*mergePool{"a": {1, 5}, "b": {6, 0}}; !reflect.DeepEqual(got, want) {
			t.Errorf("mp = %v, want %v", got, want)
		}
		if !reflect.DeepEqual(def, mergeCfg{Host: "def", Tags: map[string]int{"d": 0}, TLS: &mergeTLS{Cert: "dc"}}) {
			t.Errorf("the default changed: %+v", def)
		}
	})
	t.Run("null", func(t *testing.T) {
		t.Parallel()
		db, m, mp, paths := newSet(t, [2]string{"base.yaml", base},
			[2]string{"local.yaml", "db:\n  host: null\n  tls: null\n  inner: {min: null}\n  tags: {x: null, d: ~, z: null}\n" +
				"  pools: {read: {max: null}}\nm: null\nmp: {a: null, b: {min: 3}}\n"})
		want := mergeCfg{Host: "a", Port: 1, Tags: map[string]int{}, Hosts: []string{"h1", "h2"}, TLS: &mergeTLS{Cert: "c1", Key: "k1"},
			Pools: map[string]mergePool{"read": {1, 2}}, Inner: mergePool{1, 2}}
		if got := db.Load(); !reflect.DeepEqual(got, want) {
			t.Errorf("db = %+v, want %+v", got, want)
		}
		if got, want := m.Load(), map[string]int{"x": 1, "y": 2}; !reflect.DeepEqual(got, want) || m.Info().Origin != paths[0]+":9:4" {
			t.Errorf("m = %v from %q, want %v from the base file", got, m.Info().Origin, want)
		}
		if got, want := mp.Load(), map[string]*mergePool{"b": {3, 0}}; !reflect.DeepEqual(got, want) {
			t.Errorf("mp = %v, want %v (the entry a deleted, not a nil pointer)", got, want)
		}
		// null sets nothing, so the next file merges onto the files before.
		db, _, _, _ = newSet(t, [2]string{"base.yaml", base}, [2]string{"null.yaml", "db: null\n"},
			[2]string{"local.yaml", "db: {port: 9}\n"})
		want = mergeCfg{Host: "a", Port: 9, Tags: map[string]int{"d": 0, "x": 1}, Hosts: []string{"h1", "h2"}, TLS: &mergeTLS{Cert: "c1", Key: "k1"},
			Pools: map[string]mergePool{"read": {1, 2}}, Inner: mergePool{1, 2}}
		if got := db.Load(); !reflect.DeepEqual(got, want) {
			t.Errorf("db after null = %+v, want %+v", got, want)
		}
	})
	t.Run("empty", func(t *testing.T) {
		t.Parallel()
		db, m, _, paths := newSet(t, [2]string{"base.yaml", base}, [2]string{"local.yaml", "db:\nm:\n"})
		if got := db.Load(); got.Host != "a" || got.Port != 1 || db.Info().Origin != paths[0]+":2:3" {
			t.Errorf("db = %+v from %q, want the base file", got, db.Info().Origin)
		}
		if got := m.Load(); !reflect.DeepEqual(got, map[string]int{"x": 1, "y": 2}) {
			t.Errorf("m = %v", got)
		}
		db, _, _, paths = newSet(t, [2]string{"base.yaml", base}, [2]string{"local.yaml", "db: {host: , port: 3}\n"})
		if got := db.Load(); got.Host != "a" || got.Port != 3 || db.Info().Origin != paths[1]+":1:5" {
			t.Errorf("db = %+v from %q, want the host of the base file", got, db.Info().Origin)
		}
	})
	t.Run("checks", func(t *testing.T) {
		t.Parallel()
		// The checks run once, on the merged value of all the files.
		paths := mergeFiles(t, [2]string{"base.yaml", "db: {host: a}\n"}, [2]string{"local.yaml", "db: {tls: {key: k}}\n"})
		portSet := Check(func(c mergeCfg) error {
			if c.Host != "" && c.Port == 0 {
				return errors.New("a host needs a port")
			}
			return nil
		})
		s := New(WithFiles(paths...), WithLogger(discard))
		s.Define("db", mergeCfg{}, "", portSet)
		err := s.Init(t.Context())
		wantError(t, err, "midflight: "+paths[1]+":1:5: db: a host needs a port")
		if n := len(slices.Collect(Errors(err))); n != 1 {
			t.Errorf("%d errors, want 1: %v", n, err)
		}
		if err := os.WriteFile(paths[1], []byte("db: {port: 1}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		s = New(WithFiles(paths...), WithLogger(discard))
		db := s.Define("db", mergeCfg{}, "", portSet)
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := db.Load(); got.Host != "a" || got.Port != 1 {
			t.Errorf("db = %+v", got)
		}
	})
}

// TestFilesFlag checks WithFilesFlag. The flag, repeatable, takes
// precedence over the environment variable, a PATH-style list. Either
// replaces the files of WithFiles and WithOptionalFiles, as a flag
// replaces its default, and the files they name are required.
func TestFilesFlag(t *testing.T) {
	// Not parallel: t.Setenv.
	dir := t.TempDir()
	a, b, def := filepath.Join(dir, "a.yaml"), filepath.Join(dir, "b.yaml"), filepath.Join(dir, "default.yaml")
	os.WriteFile(a, []byte("x: 1\ny: 1\n"), 0o644)
	os.WriteFile(b, []byte("y: 2\n"), 0o644)
	os.WriteFile(def, []byte("x: 9\ny: 9\n"), 0o644)
	newSet := func(args ...string) (*Set, *Var[int], *Var[int]) {
		t.Helper()
		flags := newFlags()
		s := New(WithEnvPrefix("FF"), WithFlags(flags), WithFilesFlag("config"), WithOptionalFiles(def), WithLogger(discard))
		x := s.Define("x", 0, "")
		y := s.Define("y", 0, "")
		if err := flags.Parse(args); err != nil {
			t.Fatal(err)
		}
		return s, x, y
	}

	t.Run("default", func(t *testing.T) {
		t.Parallel()
		s, x, _ := newSet()
		if got, want := s.Files(), []File{{Path: def, Optional: true}}; !slices.Equal(got, want) {
			t.Errorf("Files() = %+v, want %+v", got, want)
		}
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantValue(t, x, 9, SourceFile)
	})
	t.Run("flag", func(t *testing.T) {
		t.Parallel()
		// The flag replaces the WithOptionalFiles files; Init used to read
		// those too.
		s, x, y := newSet("-config", b, "-config="+a)
		if got, want := s.Files(), []File{{Path: b}, {Path: a}}; !slices.Equal(got, want) {
			t.Errorf("Files() = %+v, want %+v", got, want)
		}
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantValue(t, x, 1, SourceFile)
		wantValue(t, y, 1, SourceFile)
		err := s.flags.Set("config", def)
		wantError(t, err, "midflight: -config: flags are read once, by Init")
		if e, ok := errors.AsType[*Error](err); !ok || e.Source != SourceFlag || e.Origin != "-config" || e.Key != "" {
			t.Errorf("error %#v", e)
		}
		if got, want := s.Files(), []File{{Path: b}, {Path: a}}; !slices.Equal(got, want) {
			t.Errorf("Files() after Init = %+v, want %+v", got, want)
		}
	})
	t.Run("env", func(t *testing.T) {
		// Not parallel: t.Setenv.
		t.Setenv("FF_CONFIG", a+string(os.PathListSeparator)+string(os.PathListSeparator)+b)
		s, x, y := newSet()
		if got, want := s.Files(), []File{{Path: a}, {Path: b}}; !slices.Equal(got, want) {
			t.Errorf("Files() = %+v, want %+v", got, want)
		}
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantValue(t, x, 1, SourceFile)
		wantValue(t, y, 2, SourceFile)

		s, _, y = newSet("-config", a)
		if got, want := s.Files(), []File{{Path: a}}; !slices.Equal(got, want) {
			t.Errorf("Files() with the flag and the variable = %+v, want %+v", got, want)
		}
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantValue(t, y, 1, SourceFile)
	})
	t.Run("required", func(t *testing.T) {
		t.Parallel()
		missing := filepath.Join(dir, "missing.yaml")
		s, _, _ := newSet("-config", missing)
		wantError(t, s.Init(t.Context()), "midflight: "+statError(t, missing))
	})
	t.Run("required default", func(t *testing.T) {
		t.Parallel()
		// The flag replaces a missing required default, as when the
		// program runs outside its usual environment.
		flags := newFlags()
		s := New(WithFlags(flags), WithFilesFlag("config"), WithFiles(filepath.Join(dir, "missing.yaml")), WithLogger(discard))
		x := s.Define("x", 0, "")
		s.Define("y", 0, "")
		if err := flags.Parse([]string{"-config", a}); err != nil {
			t.Fatal(err)
		}
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantValue(t, x, 1, SourceFile)
	})
}

// TestYAMLAliasLimit checks that the text YAML aliases expand to is limited
// to four times the file size limit, even under an unknown key that is only
// skipped.
func TestYAMLAliasLimit(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	b.WriteString("a0: &a0 [" + strings.Repeat("x,", 9) + "x]\n")
	for i := 1; i < 10; i++ {
		b.WriteString("a" + string(rune('0'+i)) + ": &a" + string(rune('0'+i)) + " [")
		for j := range 10 {
			if j > 0 {
				b.WriteString(",")
			}
			b.WriteString("*a" + string(rune('0'+i-1)))
		}
		b.WriteString("]\n")
	}
	s := New(WithFiles(writeFile(t, b.String())), WithMaxFileSize(64<<10), WithUnknownKeys(IgnoreUnknownKeys), WithLogger(discard))
	s.Define("x", 0, "")
	start := time.Now()
	err := s.Init(t.Context())
	if !errors.Is(err, yamltext.ErrAliasLimit) {
		t.Fatalf("Init: %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("Init took %v", d)
	}
}

// TestMergeKeys checks that a merge key of YAML 1.1 (a plain <<) fails
// every read, whatever the policy for unknown keys and wherever it is in
// a file, with its position and a hint, and fails the text of the other
// sources too. A quoted '<<' is an ordinary key, which the text of a value
// quotes so that it reads back. Before, the default policy only warned
// about an unknown key "<<" and the keys it merged were left out.
func TestMergeKeys(t *testing.T) {
	t.Parallel()
	const hint = "merge keys (<<) are not YAML 1.2; repeat the keys, or split the config into several files"
	anchored := "defaults: &defaults\n  host: db\n  port: 5432\ndb:\n  <<: *defaults\n  port: 6432\n"
	for _, policy := range []UnknownKeys{RejectUnknownKeysOnReload, RejectUnknownKeys, WarnUnknownKeys, IgnoreUnknownKeys} {
		path := writeFile(t, anchored)
		s := New(WithFiles(path), WithUnknownKeys(policy), WithLogger(discard))
		host := s.Define("db.host", "localhost", "")
		s.Define("db.port", 0, "")
		err := s.Init(t.Context())
		wantError(t, err, "midflight: "+path+":5:3: "+hint)
		errs := slices.Collect(Errors(err))
		if len(errs) != 1 || errs[0].Source != SourceFile || errs[0].Origin != path+":5:3" || errs[0].Key != "" {
			t.Errorf("policy %v: errors %+v", policy, errs)
		}
		if host.Load() != "localhost" {
			t.Errorf("policy %v: db.host = %q", policy, host.Load())
		}
	}

	// In the value of a var, in flow style, tagged !!merge, and in an
	// unknown key: each is an error. Quoted or tagged !!str, << is a key.
	type db struct {
		Host string `yaml:"host"`
		Port int    `yaml:"port"`
	}
	path := writeFile(t, "base: &b {host: h, port: 1}\ndb: {<<: *b, port: 2}\nlimits:\n  '<<': 1\n  nested: {x: [{\"<<\": 2}]}\n"+
		"  more: {x: [{!!merge <<: {y: 1}}]}\nother:\n  !!str <<: 3\n  <<: {z: 1}\n  <<: {z: 2}\n")
	s := New(WithFiles(path), WithUnknownKeys(IgnoreUnknownKeys), WithLogger(discard))
	s.Define("db", db{}, "")
	s.Define("limits", map[string]any(nil), "")
	err := s.Init(t.Context())
	wantError(t, err, path+":2:6: "+hint, path+":6:15: "+hint, path+":9:3: "+hint, path+":10:3: "+hint)
	if n := len(slices.Collect(Errors(err))); n != 4 {
		t.Errorf("%d errors: %v", n, err)
	}
	path = writeFile(t, "limits:\n  a: 1\n  !!str <<: 3\n")
	s = New(WithFiles(path), WithLogger(discard))
	limits := s.Define("limits", map[string]int(nil), "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := limits.Load(); !reflect.DeepEqual(got, map[string]int{"<<": 3, "a": 1}) {
		t.Errorf("limits = %v", got)
	}
	if text := limits.Info().Text; text != `{"<<": 3, a: 1}` {
		t.Errorf("text %q", text)
	}

	// A reload fails on a merge key, and keeps the values.
	replaceFile(t, path, "base: &b {x: 1}\nlimits:\n  <<: *b\n")
	wantError(t, s.Reload(t.Context()), path+":3:3: "+hint)
	if got := limits.Load(); !reflect.DeepEqual(got, map[string]int{"<<": 3, "a": 1}) {
		t.Errorf("limits after a failed reload = %v", got)
	}

	// The text of a var: the environment, a flag and Tx.Patch.
	wantSourcesError(t, map[string]int(nil), "{<<: {a: 1}, b: 2}", "merge keys (<<) are not YAML 1.2; repeat the keys")
	wantSourcesError(t, point{}, "{<<: {x: 1}}", "merge keys (<<) are not YAML 1.2; repeat the keys")
	wantSourcesError(t, []map[string]int(nil), "[{a: 1}, {<<: {a: 1}}]", "merge keys (<<) are not YAML 1.2")
	wantSources(t, map[string]int(nil), "{'<<': 1}", map[string]int{"<<": 1})
	wantSources(t, []string(nil), "[<<]", []string{"<<"})
	wantSources(t, "", "<<: x", "<<: x")
	roundTrip(t, map[string]int{"<<": 1, "a": 2})
}

// TestJSONFiles checks that a JSON file reads as YAML, whatever its name,
// as "Files" in the package docs promises: the output of encoding/json,
// compact or indented with tabs, CRLF line ends, a BOM, and every escape
// of JSON, \/ and surrogate pairs included. It also checks the documented
// differences from encoding/json: keys do not come from json tags, a null
// sets nothing, a duration in nanoseconds and a duplicate key are errors,
// and a // comment is not a comment.
func TestJSONFiles(t *testing.T) {
	t.Parallel()
	type poolConfig struct {
		MaxConns int               `json:"max" usage:"most connections"`
		Timeout  time.Duration     `usage:"timeout"`
		Hosts    []string          `usage:"hosts"`
		Labels   map[string]string `usage:"labels"`
	}
	type vars struct {
		name    *Var[string]
		ratio   *Var[float64]
		debug   *Var[bool]
		workers *Var[int]
		pool    *Group[poolConfig]
	}
	read := func(data string) (vars, error) {
		s := New(WithFS(fstest.MapFS{"config.json": {Data: []byte(data)}}), WithFiles("config.json"),
			WithUnknownKeys(RejectUnknownKeys), WithLogger(discard))
		def := poolConfig{MaxConns: 10}
		v := vars{s.Define("name", "", ""), s.Define("ratio", 0.0, ""), s.Define("debug", false, ""),
			s.Define("workers", 4, ""), s.Bind("pool", &def)}
		return v, s.Init(t.Context())
	}

	const name = `a<b> & "c" \ é 😀 /`
	src := map[string]any{"name": name, "ratio": 0.25, "debug": true, "workers": nil,
		"pool": map[string]any{"max_conns": 20, "timeout": "2s", "hosts": []string{"h1", "h2"}, "labels": map[string]string{"env": "prod"}}}
	compact, err := json.Marshal(src)
	if err != nil {
		t.Fatal(err)
	}
	tabs, _ := json.MarshalIndent(src, "", "\t")
	spaces, _ := json.MarshalIndent(src, "", "  ")
	want := poolConfig{MaxConns: 20, Timeout: 2 * time.Second, Hosts: []string{"h1", "h2"}, Labels: map[string]string{"env": "prod"}}
	for _, c := range []struct{ desc, data string }{
		{"compact", string(compact)},
		{"tabs", string(tabs)},
		{"CRLF and BOM", "\ufeff" + strings.ReplaceAll(string(spaces), "\n", "\r\n")},
		{"escapes", `{"name": "a\u003Cb\u003e \u0026 \"c\" \\ \u00e9 \uD83D\uDE00 \/", "ratio": 2.5e-1, "debug": true, "workers": null,` +
			` "pool": {"max_conns": 20, "timeout": "2s", "hosts": ["h1", "h2"], "labels": {"env": "prod"}}}`},
	} {
		v, err := read(c.data)
		if err != nil {
			t.Errorf("%s: %v", c.desc, err)
			continue
		}
		if got := v.name.Load(); got != name {
			t.Errorf("%s: name = %q, want %q", c.desc, got, name)
		}
		if v.ratio.Load() != 0.25 || !v.debug.Load() {
			t.Errorf("%s: ratio = %v, debug = %v", c.desc, v.ratio.Load(), v.debug.Load())
		}
		if v.workers.Load() != 4 || v.workers.Info().Source != SourceDefault {
			t.Errorf("%s: workers = %d from %v, want the default (null sets nothing)", c.desc, v.workers.Load(), v.workers.Info().Source)
		}
		if got := v.pool.Load(); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: pool = %+v, want %+v", c.desc, got, want)
		}
	}

	_, err = read(`{"pool": {"max": 20}}`)
	wantError(t, err, `config.json:1:11: unknown key "pool.max"`)
	_, err = read(`{"pool": {"timeout": 2000000000}}`)
	wantError(t, err, "config.json:1:22: pool.timeout: ", "use a unit, e.g. 5s")
	_, err = read(`{"workers": 1, "workers": 2}`)
	wantError(t, err, `config.json:1:16: yaml: duplicate mapping key "workers"`)
	_, err = read("{\n  // the number of workers\n  \"workers\": 2\n}\n")
	wantError(t, err, "config.json:2:3: unknown key")
}

// TestFailedFirstInit checks that after a failed first Init, Reload and
// Watch read its files rather than none, and Status reports the failure
// until one succeeds.
func TestFailedFirstInit(t *testing.T) {
	t.Parallel()
	t.Run("reload", func(t *testing.T) {
		t.Parallel()
		path := writeFile(t, "limit: oops\n")
		s := New(WithFiles(path), WithLogger(discard))
		limit := s.Define("limit", 10, "", Dynamic())
		if err := s.Init(t.Context()); err == nil {
			t.Fatal("bad file loaded")
		}
		wantError(t, s.Reload(t.Context()), "limit: yaml: cannot unmarshal")
		if st := s.Status(); st.Loaded || st.Err == nil {
			t.Errorf("status after failures %+v", st)
		}
		replaceFile(t, path, "limit: 50\n")
		if err := s.Reload(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantValue(t, limit, 50, SourceFile)
		if st := s.Status(); !st.OK() {
			t.Errorf("status %+v", st)
		}
	})
	t.Run("watch", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml") // missing at first
			s := New(WithFiles(path), WithLogger(discard))
			limit := s.Define("limit", 10, "", Dynamic())
			if err := s.Init(t.Context()); err == nil {
				t.Fatal("missing file loaded")
			}
			runSet(t, s, Watch(time.Second))
			if err := os.WriteFile(path, []byte("limit: 50\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			time.Sleep(1500 * time.Millisecond) // past the first poll that sees the file
			synctest.Wait()
			wantValue(t, limit, 50, SourceFile)
			if st := s.Status(); !st.OK() {
				t.Errorf("status %+v", st)
			}
		})
	})
}

// TestFailedFirstInitRetry checks that until a read succeeds, Reload reads
// and logs everything Init does, including the environment and flags and
// overrides given after the failed Init; afterwards it reads only the
// files. Only the first successful read warns about unknown environment
// variables.
func TestFailedFirstInitRetry(t *testing.T) {
	// Not parallel: t.Setenv.
	t.Setenv("FFL_A", "x")
	t.Setenv("FFL_NOPE", "1")
	var logs syncBuffer
	var r recorder
	flags := newFlags()
	path := writeFile(t, "b: 1\n")
	s := New(WithFiles(path), WithEnvPrefix("FFL"), WithFlags(flags), WithLogger(textLogger(&logs, false)), WithMetricsHooks(r.metrics()))
	a := s.Define("a", 0, "", Dynamic())
	b := s.Define("b", 0, "", Dynamic())
	c := s.Define("c", 0, "", Dynamic())
	d := s.Define("d", 0, "", Dynamic())
	if err := flags.Parse(nil); err != nil {
		t.Fatal(err)
	}
	wantError(t, s.Init(t.Context()), "midflight: $FFL_A: a: ")
	t.Setenv("FFL_A", "2")
	if err := flags.Set("c", "3"); err != nil {
		t.Fatal(err)
	}
	if err := d.Override(t.Context(), 4, "deploy"); err != nil {
		t.Fatal(err)
	}
	for _, f := range []*Var[int]{a, b, c, d} {
		wantValue(t, f, 0, SourceDefault)
	}
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, a, 2, SourceEnv)
	wantValue(t, b, 1, SourceFile)
	wantValue(t, c, 3, SourceFlag)
	wantValue(t, d, 4, SourceOverride)
	want := `level=INFO msg="midflight: config loaded" files=1 vars=4 changes=4 default=0 file=1 env=1 flag=1 override=1`
	if out := logs.String(); strings.Count(out, want) != 1 || strings.Contains(out, "value changed") ||
		strings.Count(out, "unknown environment variable") != 1 {
		t.Errorf("logs:\n%s", out)
	}
	if st := s.Status(); !st.OK() {
		t.Errorf("status %+v", st)
	}

	t.Setenv("FFL_A", "5")
	replaceFile(t, path, "b: 2\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	wantValue(t, a, 2, SourceEnv)
	wantValue(t, b, 2, SourceFile)
	wantError(t, flags.Set("c", "6"), "flags are read once")
	if out := logs.String(); strings.Count(out, "config loaded") != 1 || !strings.Contains(out, `msg="midflight: value changed" key=b value=2`) {
		t.Errorf("logs:\n%s", out)
	}
	if got := r.triggers(); !slices.Equal(got, []string{"init failed", "reload", "reload"}) {
		t.Errorf("reads %q", got)
	}
}

// TestFileLimits checks that a directory is not read, and that a file is
// read up to the size limit.
func TestFileLimits(t *testing.T) {
	t.Parallel()
	t.Run("directory", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		s := New(WithFiles(dir))
		wantError(t, s.Init(t.Context()), "midflight: "+dir+": not a regular file")
	})
	t.Run("size", func(t *testing.T) {
		t.Parallel()
		path := writeFile(t, "a: 1234567890\n")
		s := New(WithFiles(path), WithMaxFileSize(10))
		s.Define("a", 0, "", Dynamic())
		wantError(t, s.Init(t.Context()), "midflight: "+path+": file larger than 10 bytes")
		s = New(WithFiles(path), WithMaxFileSize(-1))
		a := s.Define("a", 0, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantValue(t, a, 1234567890, SourceFile)
	})
	t.Run("default size", func(t *testing.T) {
		t.Parallel()
		path := writeFile(t, "a: 1\n#"+strings.Repeat("x", defaultMaxFileSize)+"\n")
		s := New(WithFiles(path))
		s.Define("a", 0, "", Dynamic())
		wantError(t, s.Init(t.Context()), fmt.Sprintf("file larger than %d bytes", defaultMaxFileSize))
	})
}

// TestOptionalFile checks that a missing optional file provides no values
// without error, and that Watch reads it when it appears and disappears.
func TestOptionalFile(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		base := writeFile(t, "a: 1\nb: 1\n")
		local := filepath.Join(t.TempDir(), "local.yaml")
		s := New(WithFiles(base), WithOptionalFiles(local), WithLogger(discard))
		a := s.Define("a", 0, "", Dynamic())
		b := s.Define("b", 0, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantValue(t, b, 1, SourceFile)
		runSet(t, s, Watch(time.Second))
		// A file that appears or disappears is read at the next poll.
		if err := os.WriteFile(local, []byte("b: 2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		time.Sleep(1500 * time.Millisecond)
		synctest.Wait()
		wantValue(t, b, 2, SourceFile)
		if got := b.Info().Origin; got != local+":1:4" {
			t.Errorf("origin %q", got)
		}
		if err := os.Remove(local); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		wantValue(t, b, 1, SourceFile)
		wantValue(t, a, 1, SourceFile)
		if st := s.Status(); !st.OK() {
			t.Errorf("status %+v", st)
		}
	})
	t.Run("invalid", func(t *testing.T) {
		t.Parallel()
		s := New(WithOptionalFiles(writeFile(t, "a: x\n")), WithLogger(discard))
		s.Define("a", 0, "", Dynamic())
		wantError(t, s.Init(t.Context()), "a: yaml: cannot unmarshal")
	})
}

// TestZeroSetFileLimit checks that a Set made without New has the default
// file size limit.
func TestZeroSetFileLimit(t *testing.T) {
	t.Parallel()
	var zero Set
	if got := zero.fileLimit(); got != defaultMaxFileSize {
		t.Errorf("limit of a zero Set = %d", got)
	}
	if got := New(WithMaxFileSize(-1)).fileLimit(); got != 0 {
		t.Errorf("limit with WithMaxFileSize(-1) = %d, want none", got)
	}
}

// unknownKeyRecords returns the Warn records that WarnUnknownKeys logs for
// the given {key, origin, message} triples, as textLogger writes them
// (with paths quoted the same way).
func unknownKeyRecords(records ...[3]string) string {
	var logs syncBuffer
	l := textLogger(&logs, false)
	for _, r := range records {
		l.Warn("midflight: unknown key, ignored", "key", r[0], "origin", r[1], "err", r[2])
	}
	return logs.String()
}

// TestWarnUnknownKeys checks that WarnUnknownKeys turns unknown file keys
// and unknown struct fields into warnings: listed in Status.UnknownKeys by
// file and key, and logged once each at Warn with position and the error
// message they would have, hints included. Other key problems are still
// errors, struct var text still rejects unknown fields, a key inside a
// secret value is redacted, and the list is bounded per file and changes
// only on a successful read.
func TestWarnUnknownKeys(t *testing.T) {
	t.Parallel()
	type creds struct{ User, Password string }
	paths := mergeFiles(t,
		[2]string{"a.yaml", "server.port: 9\nserver:\n  port: 80\n  prot: 81\ndb:\n  creds: {user: u, hunter2: }\n"},
		[2]string{"b.yaml", "old: 1\nserver: {prot: 2, tls: {cert: c, chain: x}}\n"})
	a, b := paths[0], paths[1]
	define := func(s *Set) {
		s.Define("server.port", 0, "", Dynamic())
		s.Define("server.tls", mergeTLS{}, "", Dynamic())
		s.Define("db.creds", creds{}, "", Secret())
	}
	var logs syncBuffer
	s := New(WithFiles(paths...), WithUnknownKeys(WarnUnknownKeys), WithLogger(textLogger(&logs, false)))
	define(s)
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantMsgs := [][3]string{
		{"db.creds", a + ":6:20", "invalid value (redacted)"},
		{"server.port", a + ":1:1", `unknown key "server.port" (keys nest in files: server: {port: ...})`},
		{"server.prot", a + ":4:3", `unknown key "server.prot"`},
		{"old", b + ":1:1", `unknown key "old"`},
		{"server.prot", b + ":2:10", `unknown key "server.prot"`},
		{"server.tls", b + ":2:34", `yaml: cannot unmarshal YAML string into Go midflight.mergeTLS: unknown mapping key "chain" (at "/chain")`},
	}
	if got, want := warnLines(logs.String()), unknownKeyRecords(wantMsgs...); got != want {
		t.Errorf("warnings:\n%s\nwant:\n%s", got, want)
	}
	wantList := []string{a + `: "db.creds" (redacted)`, a + `: "server.port"`, a + `: "server.prot"`,
		b + `: "old"`, b + `: "server.prot"`, b + `: "server.tls.chain"`}
	st := s.Status()
	if !slices.Equal(st.UnknownKeys, wantList) || !st.OK() {
		t.Errorf("UnknownKeys %q, want %q; OK %v", st.UnknownKeys, wantList, st.OK())
	}
	st.UnknownKeys[0] = "changed"
	if s.Status().UnknownKeys[0] != wantList[0] {
		t.Error("UnknownKeys is not a copy")
	}
	if strings.Contains(logs.String(), "hunter2") || strings.Contains(fmt.Sprint(st.UnknownKeys), "hunter2") {
		t.Error("the key in the value of a secret is shown")
	}
	if got := infoOf(s, "server.tls").Value; got != (mergeTLS{Cert: "c"}) {
		t.Errorf("server.tls = %+v", got)
	}

	// RejectUnknownKeys reports as errors the same keys, origins and
	// messages that were logged.
	strict := New(WithFiles(paths...), WithUnknownKeys(RejectUnknownKeys), WithLogger(discard))
	define(strict)
	var errs [][3]string
	for e := range Errors(strict.Init(t.Context())) {
		errs = append(errs, [3]string{e.Key, e.Origin, e.Err.Error()})
	}
	byOrigin := func(x, y [3]string) int { return strings.Compare(x[1], y[1]) }
	if slices.SortFunc(errs, byOrigin); !slices.Equal(errs, slices.SortedFunc(slices.Values(wantMsgs), byOrigin)) {
		t.Errorf("errors with RejectUnknownKeys:\n%q\nwant (in another order):\n%q", errs, wantMsgs)
	}

	// A read that finds the same keys logs nothing, one that finds new
	// ones logs only those, and one that fails changes nothing.
	syncSet(t, s)
	logs = syncBuffer{}
	replaceFile(t, a, "server.port: 9\nserver:\n  port: 81\n  prot: 81\ndb:\n  creds: {user: u, hunter2: }\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	replaceFile(t, b, "newer: 1\nserver: {prot: 2, tls: {cert: c, chain: x}}\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, want := warnLines(logs.String()), unknownKeyRecords([3]string{"newer", b + ":1:1", `unknown key "newer"`}); got != want {
		t.Errorf("warnings:\n%s\nwant:\n%s", got, want)
	}
	wantList = append(wantList[:3], b+`: "newer"`, b+`: "server.prot"`, b+`: "server.tls.chain"`)
	for _, bad := range []string{"server: {\n", "1: x\n", "[a]: x\n", "? {a: 1}\n: x\n", "server: {port: x}\n"} {
		replaceFile(t, b, bad)
		if err := s.Reload(t.Context()); err == nil {
			t.Errorf("Reload of %q succeeded", bad)
		}
		if got := s.Status().UnknownKeys; !slices.Equal(got, wantList) {
			t.Errorf("after a failed Reload of %q: UnknownKeys %q, want %q", bad, got, wantList)
		}
	}
	syncSet(t, s)
	if !strings.Contains(logs.String(), "level=INFO") || warnLines(logs.String()) != unknownKeyRecords([3]string{"newer", b + ":1:1", `unknown key "newer"`}) {
		t.Errorf("logs:\n%s", logs.String())
	}

	// Struct var text is not a file, so its unknown fields are errors.
	wantError(t, patch(s, "server.tls", "{cert: c, nope: 1}", "admin"), `unknown mapping key "nope"`)

	// At most maxErrors keys are listed per file.
	syncSet(t, s)
	logs = syncBuffer{}
	many := writeFile(t, manyUnknownKeys(maxErrors+5))
	s = New(WithFiles(many), WithUnknownKeys(WarnUnknownKeys), WithLogger(textLogger(&logs, false)))
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	list := s.Status().UnknownKeys
	if len(list) != maxErrors+1 || !slices.Contains(list, many+": and 5 more unknown keys") || !slices.Contains(list, many+`: "k99"`) {
		t.Errorf("UnknownKeys %d: %q", len(list), list)
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != maxErrors+1 || !strings.Contains(logs.String(), `err="5 more unknown keys, not listed"`) {
		t.Errorf("%d warnings:\n%s", n, logs.String())
	}

	if got := New(WithFiles(many), WithUnknownKeys(IgnoreUnknownKeys)); got.Init(t.Context()) != nil || got.Status().UnknownKeys != nil {
		t.Errorf("with IgnoreUnknownKeys: UnknownKeys %q", got.Status().UnknownKeys)
	}
}

// TestUnknownKeysFailedInit checks that an Init that fails logs the unknown
// keys of its files, as a misspelt section may be why a Required var is not
// set, whether a var or a Set check refused the values, without listing
// them in Status.UnknownKeys; and that the first read that succeeds logs
// and lists them. Before, a failed Init never showed them, so a misspelt
// section gave only errors about the settings it was meant to set.
func TestUnknownKeysFailedInit(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	path := writeFile(t, "dashbord:\n  key: k\n")
	s := New(WithFiles(path), WithLogger(textLogger(&logs, false)))
	s.Define("dashboard.key", "", "", Required())
	wantError(t, s.Init(t.Context()), "dashboard.key: required")
	typo := unknownKeyRecords([3]string{"dashbord", path + ":1:1", `unknown key "dashbord"`})
	if got := warnLines(logs.String()); got != typo {
		t.Errorf("warnings of the failed Init:\n%s\nwant:\n%s", got, typo)
	}
	if st := s.Status(); st.UnknownKeys != nil {
		t.Errorf("after the failed Init: UnknownKeys %q", st.UnknownKeys)
	}
	logs = syncBuffer{}
	replaceFile(t, path, "dashbord:\n  key: k\ndashboard:\n  key: k\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := warnLines(logs.String()); got != typo {
		t.Errorf("warnings of the first read that succeeds:\n%s\nwant:\n%s", got, typo)
	}
	if st := s.Status(); !slices.Equal(st.UnknownKeys, []string{path + `: "dashbord"`}) {
		t.Errorf("after the first read: UnknownKeys %q", st.UnknownKeys)
	}

	// A Set check that refuses the values; RejectUnknownKeys makes the keys
	// errors, not warnings.
	logs = syncBuffer{}
	path = writeFile(t, "min: 5\nmax: 1\nextra: 1\n")
	s = New(WithFiles(path), WithLogger(textLogger(&logs, false)))
	lo, hi := s.Define("min", 0, ""), s.Define("max", 0, "")
	s.Check(func(snap *Snapshot) error {
		if lo.In(snap) > hi.In(snap) {
			return errors.New("min exceeds max")
		}
		return nil
	})
	wantError(t, s.Init(t.Context()), "min exceeds max")
	extra := unknownKeyRecords([3]string{"extra", path + ":3:1", `unknown key "extra"`})
	if got := warnLines(logs.String()); got != extra {
		t.Errorf("warnings of the Init refused by a Set check:\n%s\nwant:\n%s", got, extra)
	}
	logs = syncBuffer{}
	strict := New(WithFiles(path), WithUnknownKeys(RejectUnknownKeys), WithLogger(textLogger(&logs, false)))
	strict.Define("min", 0, "")
	wantError(t, strict.Init(t.Context()), `unknown key "max"`, `unknown key "extra"`)
	if got := warnLines(logs.String()); got != "" {
		t.Errorf("warnings with RejectUnknownKeys:\n%s", got)
	}
}

// TestRejectUnknownKeysOnReload checks the default unknown keys policy.
// Init warns about unknown keys and fields, lists them in
// Status.UnknownKeys, and succeeds. A reload accepts the unknown keys the
// last successful read had (same key, same file) without warning again,
// but fails on any other one, for that key only, keeping values and list.
//
// It also checks that a key removed from the files leaves the list and is
// new again, and that a reload after a failed Init warns as Init does.
// Before, every reload failed while a key Init warned about stayed in the
// files.
func TestRejectUnknownKeysOnReload(t *testing.T) {
	t.Parallel()
	type tls struct{ Cert string }
	var logs syncBuffer
	paths := mergeFiles(t, [2]string{"config.yaml", "port: 1\nold: 1\nserver: {tls: {cert: x, chain: y}}\n"},
		[2]string{"other.yaml", "{}\n"})
	path, other := paths[0], paths[1]
	s := New(WithFiles(paths...), WithLogger(textLogger(&logs, false)))
	port := s.Define("port", 80, "", Dynamic())
	cert := s.Define("server.tls", tls{}, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, port, 1, SourceFile)
	wantList := []string{path + `: "old"`, path + `: "server.tls.chain"`}
	if st := s.Status(); !slices.Equal(st.UnknownKeys, wantList) || !st.OK() {
		t.Errorf("after Init: UnknownKeys %q, want %q; OK %v", st.UnknownKeys, wantList, st.OK())
	}
	want := unknownKeyRecords([3]string{"old", path + ":2:1", `unknown key "old"`},
		[3]string{"server.tls", path + ":3:25", `yaml: cannot unmarshal YAML string into Go midflight.tls: unknown mapping key "chain" (at "/chain")`})
	if got := warnLines(logs.String()); got != want {
		t.Errorf("warnings of Init:\n%s\nwant:\n%s", got, want)
	}

	// Init's unknown keys stay accepted; the other values apply.
	replaceFile(t, path, "port: 2\nold: 2\nserver: {tls: {cert: z, chain: w}}\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, port, 2, SourceFile)
	wantValue(t, cert, tls{"z"}, SourceFile)
	if st := s.Status(); !slices.Equal(st.UnknownKeys, wantList) || !st.OK() {
		t.Errorf("after a Reload with the keys of Init: UnknownKeys %q, want %q; OK %v", st.UnknownKeys, wantList, st.OK())
	}

	for _, tt := range []struct{ file, other, err string }{
		{"port: 3\nold: 1\nnewer: 1\nserver: {tls: {cert: v, chain: y}}\n", "{}\n", path + `:3:1: unknown key "newer"`},
		{"port: 3\nold: 1\nserver: {tls: {cert: v, chain: y, extra: 1}}\n", "{}\n",
			path + `:3:35: server.tls: yaml: cannot unmarshal YAML string into Go midflight.tls: unknown mapping key "extra"`},
		{"port: 3\nold: 1\nserver: {tls: {cert: v, chain: y}}\n", "old: 1\n", other + `:1:1: unknown key "old"`},
	} {
		replaceFile(t, path, tt.file)
		replaceFile(t, other, tt.other)
		err := s.Reload(t.Context())
		wantError(t, err, tt.err)
		if n := strings.Count(err.Error(), "unknown"); n != 1 {
			t.Errorf("Reload of %q and %q: error %q, want the new key only", tt.file, tt.other, err)
		}
		wantValue(t, port, 2, SourceFile)
		wantValue(t, cert, tls{"z"}, SourceFile)
		if st := s.Status(); !slices.Equal(st.UnknownKeys, wantList) || st.OK() {
			t.Errorf("after a failed Reload of %q: UnknownKeys %q, want %q; OK %v", tt.file, st.UnknownKeys, wantList, st.OK())
		}
	}
	replaceFile(t, other, "{}\n")

	// A key that leaves the files leaves the list, and is new again when
	// it comes back.
	replaceFile(t, path, "port: 4\nserver: {tls: {cert: z, chain: y}}\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, port, 4, SourceFile)
	if st := s.Status(); !slices.Equal(st.UnknownKeys, wantList[1:]) || !st.OK() {
		t.Errorf("after a Reload without old: UnknownKeys %q; OK %v", st.UnknownKeys, st.OK())
	}
	replaceFile(t, path, "port: 5\nold: 1\nserver: {tls: {cert: z, chain: y}}\n")
	wantError(t, s.Reload(t.Context()), path+`:2:1: unknown key "old"`)
	wantValue(t, port, 4, SourceFile)

	replaceFile(t, path, "port: 6\nserver: {tls: {cert: u}}\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, port, 6, SourceFile)
	wantValue(t, cert, tls{"u"}, SourceFile)
	if st := s.Status(); st.UnknownKeys != nil || !st.OK() {
		t.Errorf("after Reload: UnknownKeys %q; OK %v", st.UnknownKeys, st.OK())
	}
	if got := warnLines(logs.String()); got != want {
		t.Errorf("warnings after the reloads:\n%s\nwant those of Init:\n%s", got, want)
	}

	// The first successful read after a failed Init counts as startup: it
	// warns, as the failed Init did, and later reloads accept its keys.
	var startLogs syncBuffer
	path = writeFile(t, "port: x\nold: 1\n")
	s = New(WithFiles(path), WithLogger(textLogger(&startLogs, false)))
	port = s.Define("port", 80, "", Dynamic())
	wantError(t, s.Init(t.Context()), path+`:1:7: port: yaml: cannot unmarshal YAML string "x" into Go int`)
	old := unknownKeyRecords([3]string{"old", path + ":2:1", `unknown key "old"`})
	if got := warnLines(startLogs.String()); got != old {
		t.Errorf("warnings of the failed Init:\n%s\nwant:\n%s", got, old)
	}
	startLogs = syncBuffer{}
	replaceFile(t, path, "port: 3\nold: 1\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, port, 3, SourceFile)
	if st := s.Status(); !slices.Equal(st.UnknownKeys, []string{path + `: "old"`}) || !st.OK() {
		t.Errorf("after the first read: UnknownKeys %q; OK %v", st.UnknownKeys, st.OK())
	}
	if got := warnLines(startLogs.String()); got != old {
		t.Errorf("warnings of the first read:\n%s\nwant:\n%s", got, old)
	}
	replaceFile(t, path, "port: 4\nold: 1\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, port, 4, SourceFile)
	replaceFile(t, path, "port: 5\nold: 1\nnew: 1\n")
	wantError(t, s.Reload(t.Context()), path+`:3:1: unknown key "new"`)
	wantValue(t, port, 4, SourceFile)
}

// TestRejectUnknownKeysOnReloadMany checks that, with the default policy,
// a reload accepts every unknown key of the last successful read, even
// those past the 100 per file that Status.UnknownKeys lists.
func TestRejectUnknownKeysOnReloadMany(t *testing.T) {
	t.Parallel()
	keys := manyUnknownKeys(maxErrors + 5)
	path := writeFile(t, "port: 1\n"+keys)
	s := New(WithFiles(path), WithLogger(discard))
	port := s.Define("port", 80, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	replaceFile(t, path, "port: 2\n"+keys)
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, port, 2, SourceFile)
	if list := s.Status().UnknownKeys; len(list) != maxErrors+1 {
		t.Errorf("UnknownKeys %d: %q", len(list), list)
	}
	replaceFile(t, path, "port: 3\n"+keys+"extra: 1\n")
	wantError(t, s.Reload(t.Context()), `unknown key "extra"`)
	wantValue(t, port, 2, SourceFile)
}
