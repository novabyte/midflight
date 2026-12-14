// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
)

// newRequiredSet returns a Set with the env prefix MYAPP, the file
// config.yaml of fsys and the environment env, and the flags of the Set for
// parseFlags.
func newRequiredSet(fsys fstest.MapFS, env map[string]string, opts ...Option) (*Set, *flag.FlagSet) {
	flags := newFlags()
	opts = append([]Option{WithEnvPrefix("MYAPP"), WithFlags(flags), WithFiles("config.yaml"), WithFS(fsys),
		WithLookupEnv(mapEnv(env)), WithLogger(discard)}, opts...)
	return New(opts...), flags
}

// parseFlags parses args with flags, the flags of a Set, as Init requires.
func parseFlags(t *testing.T, flags *flag.FlagSet, args ...string) {
	t.Helper()
	if err := flags.Parse(args); err != nil {
		t.Fatal(err)
	}
}

// wantRequired checks that err holds only errors of Required vars that no
// source sets, with the given messages in order.
func wantRequired(t *testing.T, err error, msgs ...string) {
	t.Helper()
	var got []string
	for e := range Errors(err) {
		got = append(got, e.Error())
		if !errors.Is(e, ErrRequired) || e.Source != SourceDefault || e.Origin != "" || e.Key == "" ||
			!strings.HasPrefix(e.Error(), "midflight: ") || !strings.Contains(e.Error(), e.Key+": required: ") {
			t.Errorf("error %q: Key %q, Source %v, Origin %q, Is(ErrRequired) %v", e, e.Key, e.Source, e.Origin, errors.Is(e, ErrRequired))
		}
	}
	if strings.Join(got, "\n") != strings.Join(msgs, "\n") {
		t.Errorf("errors\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(msgs, "\n"))
	}
}

// TestRequiredMissing checks that Init fails with one error per Required var
// that no source sets, and applies nothing. Each error names every existing
// way to set the var (its environment variables, its flag, its key in a
// file, or else an override) and shows no value, for a secret, a Redacted
// or any other var. Neither the checks of such a var (at Define or Init)
// nor the Set checks run on its default, and reads before Init return the
// default.
func TestRequiredMissing(t *testing.T) {
	t.Parallel()
	s, flags := newRequiredSet(fstest.MapFS{"config.yaml": {Data: []byte("port: 9090\n")}}, nil)
	calls := 0
	url := s.Define("db.url", "", "database URL", Required(), NotEmpty(), Check(func(string) error {
		calls++
		panic("never called with the default")
	}))
	password := s.Define("db.password", "hunter2", "", Required(), Secret(), EnvFile(), OneOf("x"))
	key := s.Define("api.key", Redact("s3cr3t"), "", Required())
	port := s.Define("port", 8080, "", Required(), Between(1, 65535))
	workers := s.Define("workers", 0, "", Required(), Positive())
	setChecks := 0
	s.Check(func(*Snapshot) error {
		setChecks++
		return errors.New("fails")
	})
	if calls != 0 {
		t.Errorf("the check of db.url ran %d times on the default", calls)
	}
	if got, info := url.Load(), url.Info(); got != "" || info.Source != SourceDefault || !info.Required || info.Dynamic {
		t.Errorf("db.url before Init = %q, %+v", got, info)
	}
	if got := password.Load(); got != "hunter2" {
		t.Errorf("db.password before Init = %q", got)
	}

	parseFlags(t, flags)
	err := s.Init(t.Context())
	wantRequired(t, err,
		"midflight: db.url: required: set $MYAPP_DB_URL, -db.url, or db.url in a file",
		"midflight: db.password: required: set $MYAPP_DB_PASSWORD, $MYAPP_DB_PASSWORD_FILE, -db.password, or db.password in a file",
		"midflight: api.key: required: set $MYAPP_API_KEY, -api.key, or api.key in a file",
		"midflight: workers: required: set $MYAPP_WORKERS, -workers, or workers in a file",
	)
	for _, secret := range []string{"hunter2", "s3cr3t"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error %q shows the default %q", err, secret)
		}
	}
	if calls != 0 || setChecks != 0 {
		t.Errorf("the check of db.url ran %d times, those of the Set %d times, want none", calls, setChecks)
	}
	wantValue(t, url, "", SourceDefault)
	wantValue(t, port, 8080, SourceDefault) // nothing applied, the file included
	if got, info := key.Load(), key.Info(); got.Reveal() != "s3cr3t" || info.Source != SourceDefault || !info.Secret {
		t.Errorf("api.key = %v, %+v", got, info)
	}
	wantValue(t, workers, 0, SourceDefault)
	if st := s.Status(); st.Loaded || st.Err == nil {
		t.Errorf("Status after a failed Init: %+v", st)
	}
}

// TestRequiredWays checks that the error of a Required var names only the
// ways to set it that exist: with an EnvVar, without a prefix, flags or
// files, with the files flag alone, and with nothing but an override.
func TestRequiredWays(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name    string
		opts    []Option
		varOpts []VarOption
		want    string
	}{
		{"none", nil, nil, "midflight: a.b: required: set it with an override"},
		{"env", []Option{WithEnvPrefix("APP")}, nil, "midflight: a.b: required: set $APP_A_B"},
		{"envvar", nil, []VarOption{EnvVar("AB")}, "midflight: a.b: required: set $AB"},
		{"flag", []Option{WithFlags(newFlags())}, nil, "midflight: a.b: required: set -a.b"},
		{"file", []Option{WithOptionalFiles("missing.yaml")}, nil, "midflight: a.b: required: set a.b in a file"},
		{"files flag", []Option{WithFilesFlag("config"), WithEnvPrefix("APP")}, nil, "midflight: a.b: required: set $APP_A_B or a.b in a file"},
		{"files flag unset", []Option{WithFilesFlag("config")}, nil, "midflight: a.b: required: set it with an override"},
		{"env and flag", []Option{WithEnvPrefix("APP"), WithFlags(newFlags())}, nil, "midflight: a.b: required: set $APP_A_B or -a.b"},
		{"alias", []Option{WithEnvPrefix("APP")}, []VarOption{Alias("old.ab")}, "midflight: a.b: required: set $APP_A_B"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := New(append(tt.opts, WithFS(fstest.MapFS{}), WithLookupEnv(mapEnv(nil)), WithLogger(discard))...)
			s.Define("a.b", 0, "", append(tt.varOpts, Required())...)
			if s.flags != nil {
				if err := s.flags.Parse(nil); err != nil {
					t.Fatal(err)
				}
			}
			wantRequired(t, s.Init(t.Context()), tt.want)
		})
	}
}

// TestRequiredSources checks that each source other than the default sets a
// Required var: a file (even with an empty string), an environment
// variable (even null, which a string var takes as it is), the file of
// EnvFile, a flag, and an override made before Init by Var.Override or
// Tx.Patch. An empty environment variable, a key without a value and a
// null in a file do not set it (before, a null in a file did). The checks
// of the var run on the values of the sources.
func TestRequiredSources(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		file   string
		env    map[string]string
		args   []string
		set    func(v *Var[string], s *Set) error
		want   string
		src    Source
		errMsg string // the error of Init, if any
	}{
		{name: "file", file: "db: {url: pg://file}\n", want: "pg://file", src: SourceFile},
		{name: "file empty", file: "db: {url: '', name: x}\n", want: "", src: SourceFile},
		{name: "file null", file: "db: {url: null, name: x}\n",
			errMsg: "midflight: db.url: required: set $MYAPP_DB_URL, $MYAPP_DB_URL_FILE, -db.url, or db.url in a file"},
		{name: "env null", env: map[string]string{"MYAPP_DB_URL": "null"}, want: "null", src: SourceEnv},
		{name: "env", env: map[string]string{"MYAPP_DB_URL": "pg://env"}, want: "pg://env", src: SourceEnv},
		{name: "env file", env: map[string]string{"MYAPP_DB_URL_FILE": "secrets/url"}, want: "pg://secret", src: SourceEnv},
		{name: "flag", args: []string{"-db.url=pg://flag"}, want: "pg://flag", src: SourceFlag},
		{name: "override", set: func(v *Var[string], _ *Set) error { return v.Override(context.Background(), "pg://override", "deploy") },
			want: "pg://override", src: SourceOverride},
		{name: "Tx.Patch", set: func(_ *Var[string], s *Set) error { return patch(s, "db.url", "pg://set", "deploy") },
			want: "pg://set", src: SourceOverride},
		{name: "empty env", env: map[string]string{"MYAPP_DB_URL": ""},
			errMsg: "midflight: db.url: required: set $MYAPP_DB_URL, $MYAPP_DB_URL_FILE, -db.url, or db.url in a file"},
		{name: "no value", file: "db:\n  url:\n  name: x\n",
			errMsg: "midflight: db.url: required: set $MYAPP_DB_URL, $MYAPP_DB_URL_FILE, -db.url, or db.url in a file"},
		{name: "cleared", set: func(v *Var[string], _ *Set) error {
			if err := v.Override(context.Background(), "pg://override", "deploy"); err != nil {
				return err
			}
			return v.ClearOverride(context.Background(), "deploy") // before Init: removes what Init would apply
		}, errMsg: "midflight: db.url: required: set $MYAPP_DB_URL, $MYAPP_DB_URL_FILE, -db.url, or db.url in a file"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fsys := fstest.MapFS{"config.yaml": {Data: []byte(tt.file)}, "secrets/url": {Data: []byte("pg://secret\n")}}
			s, flags := newRequiredSet(fsys, tt.env)
			url := s.Define("db.url", "", "", Required(), EnvFile())
			s.Define("db.name", "", "")
			parseFlags(t, flags, tt.args...)
			if tt.set != nil {
				if err := tt.set(url, s); err != nil {
					t.Fatal(err)
				}
			}
			wantValue(t, url, "", SourceDefault) // until Init
			err := s.Init(t.Context())
			if tt.errMsg != "" {
				wantRequired(t, err, tt.errMsg)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			wantValue(t, url, tt.want, tt.src)
		})
	}
}

// TestRequiredChecks checks that the checks of a Required var, which skip
// its default, run on the value of every source: a flag when it is parsed,
// a file, the environment and an override.
func TestRequiredChecks(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{"config.yaml": {Data: []byte("port: 0\n")}}
	s, flags := newRequiredSet(fsys, map[string]string{"MYAPP_NAME": "x"})
	port := s.Define("port", 0, "", Required(), Between(1, 65535), Dynamic())
	s.Define("name", "", "", Required(), NotEmpty(), OneOf("app"))
	wantError(t, flags.Parse([]string{"-port=0"}), "0 is not between 1 and 65535")
	parseFlags(t, flags)
	wantError(t, port.Override(t.Context(), 0, "deploy"), "midflight: port: 0 is not between 1 and 65535")
	err := s.Init(t.Context())
	wantError(t, err, "config.yaml:1:7: port: 0 is not between 1 and 65535", "$MYAPP_NAME: name: ")
	if errors.Is(err, ErrRequired) {
		t.Errorf("Init: %v, want no required error once values from the sources fail", err)
	}

	fsys["config.yaml"] = &fstest.MapFile{Data: []byte("port: 8080\n")}
	s, flags = newRequiredSet(fsys, map[string]string{"MYAPP_NAME": "app"})
	port = s.Define("port", 0, "", Required(), Between(1, 65535), Dynamic())
	parseFlags(t, flags)
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, port, 8080, SourceFile)
	wantError(t, port.Override(t.Context(), 70000, "admin"), "midflight: port: 70000 is not between 1 and 65535")
}

// TestRequiredReload checks Reloads of Required vars, restart-only and
// Dynamic:
//   - if no source sets the var, the Reload fails with the error of Init and
//     changes nothing, until the files set it again;
//   - if only an override made after Init sets it, the Reload fails too,
//     since a restart would find no source;
//   - if another source still sets it, the Reload succeeds.
func TestRequiredReload(t *testing.T) {
	t.Parallel()
	for _, dynamic := range []bool{false, true} {
		t.Run(fmt.Sprint("dynamic=", dynamic), func(t *testing.T) {
			t.Parallel()
			fsys := fstest.MapFS{"config.yaml": {Data: []byte("db: {url: pg://a}\nport: 1\n")}}
			s, flags := newRequiredSet(fsys, map[string]string{"MYAPP_NAME": "env"})
			var opts []VarOption
			if dynamic {
				opts = append(opts, Dynamic())
			}
			url := s.Define("db.url", "", "", append(opts, Required(), NotEmpty())...)
			name := s.Define("name", "", "", append(opts, Required())...)
			port := s.Define("port", 0, "", Dynamic())
			parseFlags(t, flags)
			if err := s.Init(t.Context()); err != nil {
				t.Fatal(err)
			}
			wantValue(t, url, "pg://a", SourceFile)

			fsys["config.yaml"] = &fstest.MapFile{Data: []byte("port: 2\n")} // name: still from the environment
			wantRequired(t, s.Reload(t.Context()), "midflight: db.url: required: set $MYAPP_DB_URL, -db.url, or db.url in a file")
			wantValue(t, url, "pg://a", SourceFile)
			wantValue(t, port, 1, SourceFile)
			if st := s.Status(); st.Err == nil || !errors.Is(st.Err, ErrRequired) || len(st.RestartRequired) > 0 {
				t.Errorf("Status after a failed Reload: %+v", st)
			}
			wantValue(t, name, "env", SourceEnv)

			fsys["config.yaml"] = &fstest.MapFile{Data: []byte("db: {url: pg://b}\nport: 3\n")}
			if err := s.Reload(t.Context()); err != nil {
				t.Fatal(err)
			}
			wantValue(t, port, 3, SourceFile)
			if !dynamic {
				wantValue(t, url, "pg://a", SourceFile) // a restart applies pg://b
				return
			}
			wantValue(t, url, "pg://b", SourceFile)

			// Only an override made after Init sets it, so a restart would
			// fail.
			if err := url.Override(t.Context(), "pg://admin", "admin"); err != nil {
				t.Fatal(err)
			}
			fsys["config.yaml"] = &fstest.MapFile{Data: []byte("port: 4\n")}
			wantRequired(t, s.Reload(t.Context()), "midflight: after a restart: db.url: required: set $MYAPP_DB_URL, -db.url, or db.url in a file")
			wantValue(t, url, "pg://admin", SourceOverride)
			wantValue(t, port, 3, SourceFile)
			if err := url.ClearOverride(t.Context(), "admin"); err != nil { // reveals the file value, which the failed Reload kept
				t.Fatal(err)
			}
			wantValue(t, url, "pg://b", SourceFile)
		})
	}
}

// TestRequiredClearOverride checks that clearing the override of a Required
// var that no other source sets fails and changes nothing, through
// Var.ClearOverride and Tx.ClearOverride. The error wraps ErrRequired and is
// reported to MetricsHooks.Rejected. The clear succeeds once another source
// sets the var. A restart-only var refuses the clear as restart-only first.
func TestRequiredClearOverride(t *testing.T) {
	t.Parallel()
	var rec recorder
	s, flags := newRequiredSet(fstest.MapFS{"config.yaml": {Data: []byte("other: pg://file\n")}}, nil, WithMetricsHooks(rec.metrics()))
	url := s.Define("db.url", "", "", Required(), Dynamic())
	other := s.Define("other", "", "", Required(), Dynamic())
	fixed := s.Define("fixed", "", "", Required())
	for _, v := range []*Var[string]{url, other, fixed} {
		if err := v.Override(t.Context(), "pg://deploy", "deploy"); err != nil {
			t.Fatal(err)
		}
	}
	parseFlags(t, flags)
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	const msg = "midflight: db.url: required: set $MYAPP_DB_URL, -db.url, or db.url in a file"
	wantRequired(t, url.ClearOverride(t.Context(), "admin"), msg)
	wantRequired(t, clearKey(s, "db.url", "admin"), msg)
	wantValue(t, url, "pg://deploy", SourceOverride)
	if err := url.Override(t.Context(), "pg://admin", "admin"); err != nil { // replacing it is fine
		t.Fatal(err)
	}
	wantRequired(t, url.ClearOverride(t.Context(), "admin"), msg)
	wantValue(t, url, "pg://admin", SourceOverride)

	if err := other.ClearOverride(t.Context(), "admin"); err != nil {
		t.Fatal(err)
	}
	wantValue(t, other, "pg://file", SourceFile)
	if err := other.ClearOverride(t.Context(), "admin"); err != nil { // no override: changes nothing
		t.Fatal(err)
	}

	err := fixed.ClearOverride(t.Context(), "admin")
	if !errors.Is(err, ErrRestartOnly) || errors.Is(err, ErrRequired) {
		t.Errorf("ClearOverride of a restart-only var: %v, want ErrRestartOnly", err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	want := []string{"db.url/override/required", "db.url/override/required", "db.url/override/required", "fixed/override/restart_only"}
	if strings.Join(rec.rejected, " ") != strings.Join(want, " ") {
		t.Errorf("rejected %q, want %q", rec.rejected, want)
	}
}

// TestRequiredBind checks that Field can make the var of a field Required.
// Its default, the field value in the struct given to Bind, is not checked
// and is what the group reads before Init. Init fails until a source sets
// the var.
func TestRequiredBind(t *testing.T) {
	t.Parallel()
	type config struct {
		URL     string `usage:"database URL"`
		Timeout int    `usage:"timeout"`
	}
	for _, env := range []map[string]string{nil, {"MYAPP_DB_URL": "pg://env"}} {
		s, flags := newRequiredSet(fstest.MapFS{"config.yaml": {}}, env)
		def := config{Timeout: 5}
		g := s.Bind("db", &def, Field(&def.URL, "", Required(), NotEmpty()))
		if got := g.Load(); got != def {
			t.Errorf("group before Init = %+v, want %+v", got, def)
		}
		if info := g.Var(&def.URL).Info(); !info.Required || info.Usage != "database URL" {
			t.Errorf("Info of the field: %+v", info)
		}
		parseFlags(t, flags)
		err := s.Init(t.Context())
		if env == nil {
			wantRequired(t, err, "midflight: db.url: required: set $MYAPP_DB_URL, -db.url, or db.url in a file")
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if got, want := g.Load(), (config{URL: "pg://env", Timeout: 5}); got != want {
			t.Errorf("group = %+v, want %+v", got, want)
		}
		for info := range s.All() {
			if info.Required != (info.Key == "db.url") {
				t.Errorf("Info of %s: Required %v", info.Key, info.Required)
			}
		}
	}
}

// TestRequiredErrorsBounded checks that Init reports at most maxErrors
// Required vars that no source sets, and counts the others.
func TestRequiredErrorsBounded(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	for i := range maxErrors + 20 {
		s.Define(fmt.Sprintf("v%03d", i), 0, "", Required())
	}
	var got []*Error
	for e := range Errors(s.Init(t.Context())) {
		got = append(got, e)
	}
	if len(got) != maxErrors+1 || got[0].Error() != "midflight: v000: required: set it with an override" ||
		got[maxErrors].Error() != "midflight: and 20 more errors" {
		t.Errorf("Init reported %d errors, first %v, last %v", len(got), got[0], got[len(got)-1])
	}
}

// TestRequiredHelp checks that PrintDefaults shows "required" in place of
// the default of a Required var.
func TestRequiredHelp(t *testing.T) {
	t.Parallel()
	s, _ := newRequiredSet(fstest.MapFS{}, nil)
	s.Define("db.url", "pg://never", "database URL", Required())
	s.Define("db.pool", 4, "pool size", Required(), Dynamic())
	var b strings.Builder
	s.PrintDefaults(&b)
	want := "db:\n" +
		"  -db.pool int\n    \tpool size ($MYAPP_DB_POOL; required; dynamic)\n" +
		"  -db.url string\n    \tdatabase URL ($MYAPP_DB_URL; required)\n"
	if b.String() != want {
		t.Errorf("PrintDefaults:\n%s\nwant:\n%s", b.String(), want)
	}
}

// TestRequiredNull checks that a null sets no Required var that is not read
// from text as it is, through every source: a file, an environment
// variable, a flag (also after an occurrence with a value) and Tx.Patch
// before Init. After Init, the patch clears the override, as
// ClearOverride does. Before, a null gave the zero value, which set the
// var.
func TestRequiredNull(t *testing.T) {
	t.Parallel()
	const msg = "midflight: port: required: set $MYAPP_PORT, -port, or port in a file"
	for _, tt := range []struct {
		name string
		file string
		env  map[string]string
		args []string
		text string // given to Tx.Patch before Init, if not empty
	}{
		{name: "file", file: "port: null\n"},
		{name: "env", env: map[string]string{"MYAPP_PORT": " ~ "}},
		{name: "flag", args: []string{"-port", "8080", "-port", "null"}},
		{name: "patch", text: "!!null"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, flags := newRequiredSet(fstest.MapFS{"config.yaml": {Data: []byte(tt.file)}}, tt.env)
			port := s.Define("port", 0, "", Required(), Dynamic())
			parseFlags(t, flags, tt.args...)
			if tt.text != "" {
				if err := patch(s, "port", tt.text, "deploy"); err != nil {
					t.Fatal(err)
				}
			}
			wantRequired(t, s.Init(t.Context()), msg)
			wantValue(t, port, 0, SourceDefault)
		})
	}
	s, flags := newRequiredSet(fstest.MapFS{"config.yaml": {Data: []byte("port: 1\n")}}, nil)
	port := s.Define("port", 0, "", Required(), Dynamic())
	parseFlags(t, flags)
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := patch(s, "port", "2", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := patch(s, "port", "null", "admin"); err != nil { // clears the override
		t.Fatal(err)
	}
	wantValue(t, port, 1, SourceFile)
}
