// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// TestPrecedence checks that each source overrides the ones below it, and
// that clearing an override or removing a file value reveals the next
// source down.
func TestPrecedence(t *testing.T) {
	// Not parallel: t.Setenv.
	path := writeFile(t, "a: 2\nb: 2\nc: 2\nd: 2\n")
	t.Setenv("TEST_B", "3")
	t.Setenv("TEST_C", "3")
	t.Setenv("TEST_D", "3")
	flags := newFlags()
	s := New(WithFiles(path), WithEnvPrefix("TEST"), WithFlags(flags), WithLogger(discard))
	z := s.Define("z", 1, "", Dynamic())
	a := s.Define("a", 1, "", Dynamic())
	b := s.Define("b", 1, "", Dynamic())
	c := s.Define("c", 1, "", Dynamic())
	d := s.Define("d", 1, "", Dynamic())
	if err := flags.Parse([]string{"-c=4", "-d=4"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := d.Override(t.Context(), 5, ""); err != nil {
		t.Fatal(err)
	}
	wantValue(t, z, 1, SourceDefault)
	wantValue(t, a, 2, SourceFile)
	wantValue(t, b, 3, SourceEnv)
	wantValue(t, c, 4, SourceFlag)
	wantValue(t, d, 5, SourceOverride)

	// Reload reads only the files; Init alone reads the environment.
	replaceFile(t, path, "a: 20\nb: 20\nc: 20\nd: 20\nz: 20\n")
	t.Setenv("TEST_B", "")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, z, 20, SourceFile)
	wantValue(t, a, 20, SourceFile)
	wantValue(t, b, 3, SourceEnv)
	wantValue(t, c, 4, SourceFlag)
	wantValue(t, d, 5, SourceOverride)

	d.ClearOverride(t.Context(), "admin")
	wantValue(t, d, 4, SourceFlag)
	if err := patch(s, "z", "6", ""); err != nil {
		t.Fatal(err)
	}
	wantValue(t, z, 6, SourceOverride)
	if err := clearKey(s, "z", "admin"); err != nil {
		t.Fatal(err)
	}
	wantValue(t, z, 20, SourceFile)

	// Removing a value from the file reveals the default.
	replaceFile(t, path, "")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, z, 1, SourceDefault)
}

// TestNestedKeys checks that dotted keys read nested YAML mappings, a
// struct var reads a whole mapping, and origins give line and column.
func TestNestedKeys(t *testing.T) {
	t.Parallel()
	path := writeFile(t, `
server:
  port: 9090
  tls:
    cert_file: /etc/cert.pem
    max_conns: 3
log:
  level: debug
`)
	type TLS struct {
		CertFile string
		MaxConns int
	}
	s := New(WithFiles(path), WithLogger(discard))
	port := s.Define("server.port", 8080, "", Dynamic())
	tls := s.Define("server.tls", TLS{}, "", Dynamic())
	level := s.Define("log.level", slog.LevelInfo, "", Dynamic())
	host := s.Define("server.host", "localhost", "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, port, 9090, SourceFile)
	wantValue(t, tls, TLS{CertFile: "/etc/cert.pem", MaxConns: 3}, SourceFile)
	wantValue(t, level, slog.LevelDebug, SourceFile)
	wantValue(t, host, "localhost", SourceDefault)
	if got, want := infoOf(s, "server.port").Origin, path+":3:9"; got != want {
		t.Errorf("origin = %q, want %q", got, want)
	}
}

// TestEmptyValues checks that an empty file value or environment variable
// provides no value, and so do null and ~ (before, they gave the zero
// value), while an empty quoted string provides the empty string.
func TestEmptyValues(t *testing.T) {
	// Not parallel: t.Setenv.
	path := writeFile(t, "a:\nb: null\nc: ~\nd: ''\ninner:\n")
	t.Setenv("TEST_E", "")
	s := New(WithFiles(path), WithEnvPrefix("TEST"), WithLogger(discard))
	a := s.Define("a", 1, "", Dynamic())
	b := s.Define("b", 1, "", Dynamic())
	c := s.Define("c", "x", "", Dynamic())
	d := s.Define("d", "x", "", Dynamic())
	e := s.Define("e", "x", "", Dynamic())
	in := s.Define("inner.x", 1, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, a, 1, SourceDefault) // empty: no value
	wantValue(t, b, 1, SourceDefault) // explicit null: no value
	wantValue(t, c, "x", SourceDefault)
	wantValue(t, d, "", SourceFile)
	wantValue(t, e, "x", SourceDefault) // empty variable: no value
	wantValue(t, in, 1, SourceDefault)
}

// TestInitErrors checks the errors of a failed Init, with their positions,
// and that it applies nothing. A failed Reload keeps the last good values.
func TestInitErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, yaml string
		want       []string
	}{{
		name: "unknown keys",
		yaml: "port: 1\nprot: 2\nserver:\n  hots: x\n",
		want: []string{`:2:1: unknown key "prot"`, `:4:3: unknown key "server.hots"`},
	}, {
		name: "kind",
		yaml: "port: eighty\n",
		want: []string{`config.yaml:1:7: port: yaml: cannot unmarshal YAML string "eighty" into Go int`},
	}, {
		name: "checks",
		yaml: "port: 0\nserver: {host: \"\"}\n",
		want: []string{":1:7: port: 0 is not between 1 and 65535", ":2:16: server.host: empty host"},
	}, {
		name: "check and unknown key",
		yaml: "port: 70000\nother: 1\n",
		want: []string{"port: 70000 is not between", `unknown key "other"`},
	}, {
		name: "not a mapping",
		yaml: "- port\n",
		want: []string{":1:1: the top-level value must be a mapping"},
	}, {
		name: "inner not a mapping",
		yaml: "server: 1\n",
		want: []string{":1:9: server must be a mapping"},
	}, {
		name: "documents",
		yaml: "port: 1\n---\nport: 2\n",
		want: []string{"a file must hold a single YAML document"},
	}, {
		name: "syntax",
		yaml: "port: 1\nserver: {host: x\n",
		want: []string{"config.yaml:3:1: yaml: unexpected end of input in flow collection"},
	}, {
		name: "sequence",
		yaml: "port: [1\n",
		want: []string{"config.yaml:1:7: port: yaml: cannot unmarshal YAML sequence into Go int"},
	}, {
		name: "key injection",
		yaml: "\"x\\nvars: loaded\\e[2K\": 1\n",
		want: []string{`:1:1: unknown key "x\nvars: loaded\x1b[2K"`},
	}, {
		name: "too many errors",
		yaml: manyUnknownKeys(150),
		want: []string{`:100:1: unknown key "k99"`, "midflight: and 50 more errors"},
	}, {
		name: "duplicate",
		yaml: "port: 1\nport: 2\n",
		want: []string{"duplicate mapping key"},
	}, {
		name: "collection key",
		yaml: "? [a]\n: 1\n",
		want: []string{":1:3: a mapping key must be a scalar"},
	}, {
		name: "struct field",
		yaml: "server: {tls: {cert: x}}\n",
		want: []string{`:1:16: server.tls: yaml: cannot unmarshal YAML string into Go struct { CertFile string }: unknown mapping key "cert" (at "/cert")`},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := New(WithFiles(writeFile(t, tt.yaml)), WithUnknownKeys(RejectUnknownKeys), WithLogger(discard))
			port := s.Define("port", 80, "", Between(1, 65535), Dynamic())
			s.Define("server.host", "localhost", "", Check(func(h string) error {
				if h == "" {
					return errors.New("empty host")
				}
				return nil
			}), Dynamic())
			s.Define("server.tls", struct{ CertFile string }{}, "", Dynamic())
			err := s.Init(t.Context())
			wantError(t, err, tt.want...)
			wantValue(t, port, 80, SourceDefault) // nothing applied
		})
	}

	t.Run("env", func(t *testing.T) {
		t.Parallel()
		env := mapEnv(map[string]string{"TEST_PORT": "abc", "TEST_N": "0"})
		s := New(WithEnvPrefix("TEST"), WithLookupEnv(env), WithLogger(discard))
		s.Define("port", 80, "", Dynamic())
		s.Define("n", 1, "", Between(1, 10), Dynamic())
		wantError(t, s.Init(t.Context()), `midflight: $TEST_PORT: port: yaml: cannot unmarshal YAML string "abc" into Go int`, "midflight: $TEST_N: n: 0 is not between 1 and 10")
	})
	t.Run("flags not parsed", func(t *testing.T) {
		t.Parallel()
		s := New(WithFlags(newFlags()), WithLogger(discard))
		wantError(t, s.Init(t.Context()), "Init called before the flags were parsed")
	})
	// A failed Reload keeps the last good values, even those of the same
	// update that were valid.
	t.Run("reload", func(t *testing.T) {
		t.Parallel()
		path := writeFile(t, "a: 1\nb: 1\n")
		s := New(WithFiles(path), WithLogger(discard))
		a := s.Define("a", 0, "", Dynamic())
		b := s.Define("b", 0, "", Between(0, 5), Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		replaceFile(t, path, "a: 2\nb: 9\n")
		wantError(t, s.Reload(t.Context()), "b: 9 is not between 0 and 5")
		wantValue(t, a, 1, SourceFile)
		wantValue(t, b, 1, SourceFile)
	})
}

// TestWithUnknownKeys checks each policy on a file with an unknown key and
// an unknown struct field: RejectUnknownKeys fails Init, WarnUnknownKeys
// and the default RejectUnknownKeysOnReload list them in
// Status.UnknownKeys, and IgnoreUnknownKeys drops them silently. It also
// checks that the last WithUnknownKeys wins, String and MarshalText name
// the policy, and an invalid value panics.
func TestWithUnknownKeys(t *testing.T) {
	t.Parallel()
	path := writeFile(t, "port: 1\nother: 2\nserver: {tls: {cert: x, other: y}}\n")
	type tls struct{ Cert string }
	for _, tt := range []struct {
		name     string
		policies []UnknownKeys
		want     UnknownKeys // the policy that applies
	}{
		{"default", nil, RejectUnknownKeysOnReload},
		{"reject on reload", []UnknownKeys{RejectUnknownKeysOnReload}, RejectUnknownKeysOnReload},
		{"reject", []UnknownKeys{RejectUnknownKeys}, RejectUnknownKeys},
		{"warn", []UnknownKeys{WarnUnknownKeys}, WarnUnknownKeys},
		{"ignore", []UnknownKeys{IgnoreUnknownKeys}, IgnoreUnknownKeys},
		{"warn then ignore", []UnknownKeys{WarnUnknownKeys, IgnoreUnknownKeys}, IgnoreUnknownKeys},
		{"ignore then warn", []UnknownKeys{IgnoreUnknownKeys, WarnUnknownKeys}, WarnUnknownKeys},
		{"ignore then reject", []UnknownKeys{IgnoreUnknownKeys, RejectUnknownKeys}, RejectUnknownKeys},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			opts := []Option{WithFiles(path), WithLogger(discard)}
			for _, u := range tt.policies {
				opts = append(opts, WithUnknownKeys(u))
			}
			s := New(opts...)
			port := s.Define("port", 80, "", Dynamic())
			cert := s.Define("server.tls", tls{}, "", Dynamic())
			err := s.Init(t.Context())
			if tt.want == RejectUnknownKeys {
				wantError(t, err, `unknown key "other"`, `unknown mapping key "other"`)
				if !errors.Is(err, ErrUnknownKey) {
					t.Errorf("error %v is not ErrUnknownKey", err)
				}
				wantValue(t, port, 80, SourceDefault)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			wantValue(t, port, 1, SourceFile)
			wantValue(t, cert, tls{"x"}, SourceFile)
			var want []string
			if tt.want == WarnUnknownKeys || tt.want == RejectUnknownKeysOnReload {
				want = []string{path + `: "other"`, path + `: "server.tls.other"`}
			}
			if got := s.Status().UnknownKeys; !slices.Equal(got, want) {
				t.Errorf("UnknownKeys %q, want %q", got, want)
			}
		})
	}

	for u, want := range map[UnknownKeys]string{RejectUnknownKeysOnReload: "reject-on-reload", RejectUnknownKeys: "reject",
		WarnUnknownKeys: "warn", IgnoreUnknownKeys: "ignore", 0: "UnknownKeys(0)", IgnoreUnknownKeys + 1: "UnknownKeys(5)", -1: "UnknownKeys(-1)"} {
		if got := u.String(); got != want {
			t.Errorf("UnknownKeys(%d).String() = %q, want %q", int(u), got, want)
		}
		if text, err := u.MarshalText(); err != nil || string(text) != want {
			t.Errorf("UnknownKeys(%d).MarshalText() = %q, %v", int(u), text, err)
		}
	}
	wantPanicMsg(t, "midflight: invalid unknown key policy UnknownKeys(0)", func() { WithUnknownKeys(0) })
	wantPanicMsg(t, "midflight: invalid unknown key policy UnknownKeys(5)", func() { WithUnknownKeys(IgnoreUnknownKeys + 1) })
	wantPanicMsg(t, "midflight: invalid unknown key policy UnknownKeys(-1)", func() { WithUnknownKeys(-1) })
}

// TestDefinePanics checks the panic messages of Define, New and the
// option and registration functions for invalid keys, conflicting keys,
// environment variables or flags, nil functions and unreadable types.
func TestDefinePanics(t *testing.T) {
	t.Parallel()
	flagsWithA := func() *flag.FlagSet {
		flags := newFlags()
		flags.Int("a", 0, "")
		return flags
	}
	parsedFlags := func() *flag.FlagSet {
		flags := newFlags()
		flags.Parse(nil)
		return flags
	}
	tests := []struct {
		name   string
		opts   []Option
		define func(s *Set)
		want   string
	}{
		{"empty key", nil, func(s *Set) { s.Define("", 0, "", Dynamic()) }, `invalid key ""`},
		{"empty name", nil, func(s *Set) { s.Define("a..b", 0, "", Dynamic()) }, `invalid key "a..b"`},
		{"dash", nil, func(s *Set) { s.Define("a.-b", 0, "", Dynamic()) }, `invalid key "a.-b"`},
		{"char", nil, func(s *Set) { s.Define("a b", 0, "", Dynamic()) }, `invalid key "a b"`},
		{"twice", nil, func(s *Set) { s.Define("a.b", 0, "", Dynamic()); s.Define("a.b", "", "", Dynamic()) }, `key "a.b" defined twice`},
		{"inside", nil, func(s *Set) { s.Define("a", 0, "", Dynamic()); s.Define("a.b", 0, "", Dynamic()) }, `key "a.b" is inside the value of key "a"`},
		{"prefix", nil, func(s *Set) { s.Define("a.b", 0, "", Dynamic()); s.Define("a", 0, "", Dynamic()) }, `key "a" is a prefix of other keys`},
		{"env", []Option{WithEnvPrefix("X")}, func(s *Set) { s.Define("a.b", 0, "", Dynamic()); s.Define("a_b", 0, "", Dynamic()) }, `keys "a.b" and "a_b" have the same environment variable X_A_B`},
		{"env var", []Option{WithEnvPrefix("X")}, func(s *Set) { s.Define("a", 0, "", EnvVar("X_B"), Dynamic()); s.Define("b", 0, "", Dynamic()) }, `keys "a" and "b" have the same environment variable X_B`},
		{"env var twice", nil, func(s *Set) {
			s.Define("a", 0, "", EnvVar("PORT"), Dynamic())
			s.Define("b", 0, "", EnvVar("PORT"), Dynamic())
		}, `keys "a" and "b" have the same environment variable PORT`},
		{"env var given twice", nil, func(s *Set) { s.Define("a", 0, "", EnvVar("A"), EnvVar("B")) },
			`midflight: Define("a"): EnvVar given twice ("A" and "B"): give one EnvVar`},
		{"env var name", nil, func(s *Set) { s.Define("a", 0, "", EnvVar("A=B"), Dynamic()) }, `invalid environment variable name "A=B"`},
		{"env var space", nil, func(s *Set) { s.Define("a", 0, "", EnvVar("MY VAR"), Dynamic()) }, `invalid environment variable name "MY VAR"`},
		{"env var digit", nil, func(s *Set) { s.Define("a", 0, "", EnvVar("1A"), Dynamic()) }, `invalid environment variable name "1A"`},
		{"empty env var", nil, func(s *Set) { s.Define("a", 0, "", EnvVar(""), Dynamic()) }, `invalid environment variable name ""`},
		{"env prefix", nil, func(*Set) { WithEnvPrefix("MY APP=") }, `invalid environment variable prefix "MY APP="`},
		{"zero option", nil, func(*Set) { New(Option{}) }, "New called with the zero Option"},
		{"nil check", nil, func(*Set) { Check[int](nil) }, "Check called with a nil function"},
		{"nil set check", nil, func(s *Set) { s.Check(nil) }, "Set.Check called with a nil function"},
		{"nil observer", nil, func(s *Set) { s.Define("a", 0, "", Dynamic()).Observe(context.Background(), nil) }, "Observe called with a nil function"},
		{"nil updater", nil, func(s *Set) { s.Init(t.Context()); s.Run(context.Background(), nil) }, "Run called with a nil Updater"},
		{"channel", nil, func(s *Set) { s.Define("a", make(chan int), "", Dynamic()) }, `Define("a"): values of type chan int cannot be read`},
		{"function", nil, func(s *Set) { s.Define("a", func() {}, "", Dynamic()) }, `Define("a"): values of type func() cannot be read`},
		{"default", nil, func(s *Set) { s.Define("a", 0, "", Between(1, 2), Dynamic()) }, "invalid default value for a: 0 is not between 1 and 2"},
		{"flag", []Option{WithFlags(flagsWithA())}, func(s *Set) { s.Define("a", 0, "", Dynamic()) }, "flag redefined: a"},
		{"after parse", []Option{WithFlags(parsedFlags())}, func(s *Set) { s.Define("a", 0, "", Dynamic()) }, `Define("a") called after the flags were parsed`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			defer func() {
				r := recover()
				if r == nil || !strings.Contains(fmt.Sprint(r), tt.want) {
					t.Errorf("panic %v, want %q", r, tt.want)
				}
			}()
			tt.define(New(append(tt.opts, WithLogger(discard))...))
		})
	}
}

// TestEnvNames checks how envName derives a variable name from a prefix
// and a key.
func TestEnvNames(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ prefix, key, want string }{
		{"APP", "server.port", "APP_SERVER_PORT"},
		{"APP_", "server.port", "APP_SERVER_PORT"},
		{"app", "read-timeout", "APP_READ_TIMEOUT"},
		{"APP", "tls.CertFile", "APP_TLS_CERTFILE"},
	} {
		if got := envName(tt.prefix, tt.key); got != tt.want {
			t.Errorf("envName(%q, %q) = %q, want %q", tt.prefix, tt.key, got, tt.want)
		}
	}
}

// TestStaged checks that flags and overrides given before Init are parsed
// and checked by their var at once, returning errors then, but are applied
// only by Init, with the other sources, as one update: one run of the Set
// checks, one call per observer and one metrics change per var.
func TestStaged(t *testing.T) {
	t.Parallel()
	var r recorder
	flags := newFlags()
	path := writeFile(t, "a: 1\nb: 1\n")
	s := New(WithFiles(path), WithFlags(flags), WithLogger(discard), WithMetricsHooks(r.metrics()))
	a := s.Define("a", 0, "", Between(0, 10), Dynamic())
	b := s.Define("b", 0, "", Between(0, 10))
	c := s.Define("c", 0, "", Dynamic())
	checks := 0
	s.Check(func(snap *Snapshot) error {
		checks++
		if a.In(snap) > b.In(snap) {
			return errors.New("a exceeds b")
		}
		return nil
	})
	var calls []int
	a.Observe(context.Background(), func(c Change[int]) { calls = append(calls, c.Value) })
	var batches []string
	s.Observe(context.Background(), func(snap *Snapshot) {
		batches = append(batches, fmt.Sprint(a.In(snap), b.In(snap), c.In(snap)))
	})

	wantError(t, flags.Parse([]string{"-a=11"}), "11 is not between 0 and 10")
	if err := flags.Parse([]string{"-a=5", "-b=6"}); err != nil {
		t.Fatal(err)
	}
	wantError(t, a.Override(t.Context(), 20, "deploy"), "midflight: a: 20 is not between 0 and 10")
	wantError(t, patch(s, "c", "x", "deploy"), "midflight: c: yaml: cannot unmarshal")
	if err := a.Override(t.Context(), 7, "deploy"); err != nil { // fails the Set check, but only at Init
		t.Fatal(err)
	}
	if err := c.Override(t.Context(), 3, "deploy"); err != nil {
		t.Fatal(err)
	}
	if err := c.ClearOverride(t.Context(), "deploy"); err != nil {
		t.Fatal(err)
	}
	snap := s.Snapshot()
	for _, f := range []*Var[int]{a, b, c} {
		wantValue(t, f, 0, SourceDefault)
		if got := f.In(snap); got != 0 {
			t.Errorf("%s in a Snapshot before Init = %d", f.Key(), got)
		}
	}
	for info := range s.All() {
		if info.Value != 0 || info.Source != SourceDefault {
			t.Errorf("All before Init: %+v", info)
		}
	}
	if checks != 0 || !slices.Equal(calls, []int{0}) || len(batches) != 1 {
		t.Errorf("before Init: %d checks, calls %v, batches %q", checks, calls, batches)
	}

	wantError(t, s.Init(t.Context()), `midflight: a exceeds b (read a from override "deploy", b from flag "-b")`)
	if checks != 1 || !slices.Equal(calls, []int{0}) || len(batches) != 1 {
		t.Errorf("failed Init: %d checks, calls %v, batches %q", checks, calls, batches)
	}
	if err := a.Override(t.Context(), 6, "deploy"); err != nil { // still staged until a read succeeds
		t.Fatal(err)
	}
	wantValue(t, a, 0, SourceDefault)
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, a, 6, SourceOverride)
	wantValue(t, b, 6, SourceFlag)
	wantValue(t, c, 0, SourceDefault)
	if checks != 2 || !slices.Equal(calls, []int{0, 6}) || !slices.Equal(batches, []string{"0 0 0", "6 6 0"}) {
		t.Errorf("after Init: %d checks, calls %v, batches %q", checks, calls, batches)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if want := []string{"a=override", "b=flag"}; !slices.Equal(r.changed, want) {
		t.Errorf("changed %q, want %q", r.changed, want)
	}
	if want := []string{"a/flag/check", "a/override/check", "c/override/parse"}; !slices.Equal(r.rejected, want) {
		t.Errorf("rejected %q, want %q", r.rejected, want)
	}
}

// TestSecondInit checks that a second Init, after a successful or failed
// one, fails without reading or changing anything.
func TestSecondInit(t *testing.T) {
	t.Parallel()
	var r recorder
	path := writeFile(t, "a: 1\n")
	s := New(WithFiles(path), WithLogger(discard), WithMetricsHooks(r.metrics()))
	a := s.Define("a", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	replaceFile(t, path, "a: 2\n")
	const msg = "midflight: Init called twice; use Reload to read the files again"
	wantError(t, s.Init(t.Context()), msg)
	wantValue(t, a, 1, SourceFile)
	if got := r.triggers(); !slices.Equal(got, []string{"init"}) {
		t.Errorf("reads %q", got)
	}
	wantPanicMsg(t, `midflight: Define("b") called after Init`, func() { s.Define("b", 0, "") })

	s = New(WithFiles(writeFile(t, "a: x\n")), WithLogger(discard))
	a = s.Define("a", 0, "", Dynamic())
	if err := s.Init(t.Context()); err == nil {
		t.Fatal("bad file loaded")
	}
	wantError(t, s.Init(t.Context()), msg)
	wantValue(t, a, 0, SourceDefault)
}

// TestReloadKeepsEnv checks that Reload reads only the files: vars set by
// the environment keep the values Init read, even after a variable changes
// or is unset.
func TestReloadKeepsEnv(t *testing.T) {
	// Not parallel: t.Setenv.
	t.Setenv("RKE_A", "1")
	t.Setenv("RKE_B", "1")
	path := writeFile(t, "b: 5\nc: 5\n")
	s := New(WithFiles(path), WithEnvPrefix("RKE"), WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	b := s.Define("b", 0, "", Dynamic())
	c := s.Define("c", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RKE_A", "2")
	t.Setenv("RKE_B", "")
	t.Setenv("RKE_C", "x") // invalid, but Reload does not read it
	replaceFile(t, path, "b: 6\nc: 6\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, a, 1, SourceEnv)
	wantValue(t, b, 1, SourceEnv)
	wantValue(t, c, 6, SourceFile)
}

// BenchmarkReload measures a Reload of 100 groups that changes nothing.
func BenchmarkReload(b *testing.B) {
	var config strings.Builder
	path := filepath.Join(b.TempDir(), "config.yaml")
	s := New(WithFiles(path), WithLogger(discard))
	for i := range 100 {
		fmt.Fprintf(&config, "group%d:\n  value: %d\n  name: n%d\n", i, i, i)
		s.Define(fmt.Sprintf("group%d.value", i), 0, "", Dynamic())
		s.Define(fmt.Sprintf("group%d.name", i), "", "", Dynamic())
	}
	if err := os.WriteFile(path, []byte(config.String()), 0o644); err != nil {
		b.Fatal(err)
	}
	if err := s.Init(b.Context()); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if err := s.Reload(b.Context()); err != nil {
			b.Fatal(err)
		}
	}
}

// TestUpdateAllocs caps the allocations of a Reload that changes nothing
// (10 groups of an int and a string, then 10 more) and of an override of
// an int, a string and a list, including delivery (see Set.drain). The Set
// uses neither WarnUnknownKeys nor tagged fields, so it checks that what
// only those features use costs other Sets nothing. The caps are maxima:
// lower them when a change saves allocations.
//
// Known costs: Reload gets a cancelable context, so it reads its file in a
// goroutine (see readFile), which costs 3 allocations. A closure in a
// var's generic code captures its type's dictionary, costing one more
// allocation per var. A changed value stores a new Snapshot, which costs
// 3: the Snapshot, its chunk index and a copy of the var's chunk (see
// Snapshot.with).
func TestUpdateAllocs(t *testing.T) {
	// Not parallel: AllocsPerRun counts the allocations of the whole process.
	if raceEnabled {
		t.Skip("race instrumentation allocates")
	}
	if strconv.IntSize != 64 {
		t.Skip("the ceilings are measured on 64-bit platforms")
	}
	reload := func(groups int) float64 {
		var config strings.Builder
		path := filepath.Join(t.TempDir(), "config.yaml")
		s := New(WithFiles(path), WithLogger(discard))
		for i := range groups {
			fmt.Fprintf(&config, "group%d:\n  value: %d\n  name: n%d\n", i, i, i)
			s.Define(fmt.Sprintf("group%d.value", i), 0, "", Dynamic())
			s.Define(fmt.Sprintf("group%d.name", i), "", "", Dynamic())
		}
		if err := os.WriteFile(path, []byte(config.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		return testing.AllocsPerRun(50, func() {
			if err := s.Reload(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	}
	small, large := reload(10), reload(20)
	if small > 224 || large-small > 188 {
		t.Errorf("Reload of 10 groups allocates %v times (at most 224), of 10 more %v times more (at most 188)", small, large-small)
	}
	// A Set without a logger, whose default logger drops the Info and
	// trace records of an override, must allocate no more than one with a
	// discarding logger.
	for name, l := range map[string]*slog.Logger{"discarding logger": discard, "no logger": nil} {
		s := New(WithLogger(l))
		s.Define("int", 0, "", Dynamic())
		s.Define("str", "", "", Dynamic())
		s.Define("list", []int(nil), "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		// delivered waits for the goroutine of s to deliver and exit,
		// without Sync, whose channel would count. AllocsPerRun sets
		// GOMAXPROCS to 1, so that goroutine runs when this one yields.
		delivered := func() {
			for {
				s.queueMu.Lock()
				idle := !s.draining
				s.queueMu.Unlock()
				if idle {
					return
				}
				runtime.Gosched()
			}
		}
		for key, most := range map[string]float64{"int": 22, "str": 18, "list": 28} {
			i := 0
			n := testing.AllocsPerRun(50, func() {
				i++
				if err := patch(s, key, strconv.Itoa(i%2), "admin"); err != nil {
					t.Fatal(err)
				}
				delivered()
			})
			if n > most {
				t.Errorf("with %s: Patch of %s allocates %v times (at most %v)", name, key, n, most)
			}
		}
	}
}

// TestKeyNaming checks that each KeyNaming derives the keys of Group
// fields and struct value fields as documented, that snake case is the
// default, and that an invalid one panics.
func TestKeyNaming(t *testing.T) {
	t.Parallel()
	type TLS struct {
		CertFile string
		MaxConns int
	}
	path := writeFile(t, "tls: {certFile: c, maxConns: 2}\n")
	s := New(WithFiles(path), WithKeyNaming(LowerCamelCase), WithLogger(discard))
	tls := s.Define("tls", TLS{}, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, tls, TLS{"c", 2}, SourceFile)
	if got := tls.String(); got != "{certFile: c, maxConns: 2}" {
		t.Errorf("String() = %q", got)
	}
	if err := patch(s, "tls", "{cert_file: x}", ""); err == nil {
		t.Error("snake_case key accepted")
	}

	type names struct {
		MaxConns int
		HTTPPort int
		UserIDs  int
		Port8080 int
		TLS_Cert int
	}
	for _, tt := range []struct {
		opts []Option
		name string
		keys []string
	}{
		{nil, "snake_case", []string{"max_conns", "http_port", "user_ids", "port8080", "tls_cert"}},
		{[]Option{WithKeyNaming(SnakeCase)}, "snake_case", []string{"max_conns", "http_port", "user_ids", "port8080", "tls_cert"}},
		{[]Option{WithKeyNaming(KebabCase)}, "kebab_case", []string{"max-conns", "http-port", "user-ids", "port8080", "tls-cert"}},
		{[]Option{WithKeyNaming(LowerCamelCase)}, "lower_camel_case", []string{"maxConns", "httpPort", "userIds", "port8080", "tlsCert"}},
		{[]Option{WithKeyNaming(LowerCase)}, "lower_case", []string{"maxconns", "httpport", "userids", "port8080", "tlscert"}},
		{[]Option{WithKeyNaming(GoName)}, "go_name", []string{"MaxConns", "HTTPPort", "UserIDs", "Port8080", "TLS_Cert"}},
	} {
		s := New(tt.opts...)
		def := names{}
		s.Bind("", &def, Field(&def.MaxConns, ""), Field(&def.HTTPPort, ""), Field(&def.UserIDs, ""),
			Field(&def.Port8080, ""), Field(&def.TLS_Cert, ""))
		var keys []string
		for info := range s.All() {
			keys = append(keys, info.Key)
		}
		slices.Sort(keys)
		if want := slices.Sorted(slices.Values(tt.keys)); !slices.Equal(keys, want) {
			t.Errorf("%s: keys %q, want %q", tt.name, keys, want)
		}
	}

	for n, want := range map[KeyNaming]string{SnakeCase: "snake_case", KebabCase: "kebab_case",
		LowerCamelCase: "lower_camel_case", LowerCase: "lower_case", GoName: "go_name", 0: "KeyNaming(0)", GoName + 1: "KeyNaming(6)"} {
		if got := n.String(); got != want {
			t.Errorf("KeyNaming(%d).String() = %q, want %q", int(n), got, want)
		}
		if text, err := n.MarshalText(); err != nil || string(text) != want {
			t.Errorf("KeyNaming(%d).MarshalText() = %q, %v", int(n), text, err)
		}
	}
	wantPanicMsg(t, "midflight: invalid key naming KeyNaming(0)", func() { WithKeyNaming(0) })
	wantPanicMsg(t, "midflight: invalid key naming KeyNaming(6)", func() { WithKeyNaming(GoName + 1) })
}

// TestInfoJSON checks that Info and Source marshal to JSON as text (the
// zero Source as "none"), and that Tx.Patch accepts Info.Text.
func TestInfoJSON(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	timeout := s.Define("timeout", 5*time.Second, "the timeout", Dynamic())
	s.Define("token", "x", "", Secret())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := timeout.Override(t.Context(), 90*time.Second, "admin"); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(slices.Collect(s.All()))
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"Key":"timeout","Usage":"the timeout","Value":90000000000,"Text":"1m30s","Source":"override","Origin":"admin","Secret":false,"Dynamic":true,"RestartRequired":false,"Required":false},` +
		`{"Key":"token","Usage":"","Value":null,"Text":"","Source":"default","Origin":"","Secret":true,"Dynamic":false,"RestartRequired":false,"Required":false}]`
	if string(b) != want {
		t.Errorf("JSON\n%s\nwant\n%s", b, want)
	}
	if err := patch(s, "timeout", timeout.Info().Text, "admin"); err != nil {
		t.Errorf("Override with Info.Text: %v", err)
	}
	b, err = json.Marshal(struct {
		N Source
		D Source
		X Source
	}{0, SourceDefault, SourceOverride + 1})
	if want := `{"N":"none","D":"default","X":"Source(6)"}`; err != nil || string(b) != want {
		t.Errorf("JSON %s, %v, want %s", b, err, want)
	}
}

// TestPanicsReachCaller checks that the panic of a var check, a Set check
// or an unmarshaler reaches the caller of Var.Override, Set.Update,
// Reload, Init or a flag, with its own value, and leaves the Set as it
// was: the same Snapshot and values, no lock held, and a later Override
// and Reload applied. A check that panics on the default makes Define
// panic with its own value. Before, the Set recovered these panics and
// returned them as errors.
func TestPanicsReachCaller(t *testing.T) {
	t.Parallel()
	const good = "a: 1\nb: x\n"
	newSet := func(t *testing.T, content string) (s *Set, fsys fstest.MapFS, a *Var[int], b *Var[panicText]) {
		fsys = fstest.MapFS{"c.yaml": {Data: []byte(content)}}
		s = New(WithFS(fsys), WithFiles("c.yaml"), WithFlags(newFlags()), WithLogger(discard))
		a = s.Define("a", 0, "", Dynamic(), Check(checkBug))
		b = s.Define("b", panicText("d"), "", Dynamic())
		s.Check(func(snap *Snapshot) error {
			if a.In(snap) == 12 {
				panic("set check bug")
			}
			return nil
		})
		return s, fsys, a, b
	}
	// unchanged checks that s holds the values of good and its Snapshot
	// snap, and that nothing is left locked or set.
	unchanged := func(t *testing.T, s *Set, snap *Snapshot, a *Var[int], b *Var[panicText]) {
		t.Helper()
		if s.Snapshot() != snap {
			t.Error("the Snapshot changed")
		}
		wantValue(t, a, 1, SourceFile)
		wantValue(t, b, "x", SourceFile)
		for name, mu := range map[string]interface {
			TryLock() bool
			Unlock()
		}{"readMu": s.readMu, "updateMu": s.updateMu, "mu": &s.mu} {
			if !mu.TryLock() {
				t.Errorf("%s left locked", name)
				continue
			}
			mu.Unlock()
		}
	}
	for _, tt := range []struct {
		name   string
		want   string // the panic value
		update func(t *testing.T, s *Set, fsys fstest.MapFS, a *Var[int])
	}{
		{"Override var check", "check bug", func(t *testing.T, _ *Set, _ fstest.MapFS, a *Var[int]) {
			a.Override(t.Context(), 13, "admin")
		}},
		{"Override Set check", "set check bug", func(t *testing.T, _ *Set, _ fstest.MapFS, a *Var[int]) {
			a.Override(t.Context(), 12, "admin")
		}},
		{"Update var check", "check bug", func(t *testing.T, s *Set, _ fstest.MapFS, a *Var[int]) {
			s.Update(t.Context(), "admin", func(tx *Tx) error {
				tx.Override(a, 13)
				return nil
			})
		}},
		{"Update unmarshaler", "unmarshal bug", func(_ *testing.T, s *Set, _ fstest.MapFS, _ *Var[int]) {
			patch(s, "b", "boom", "admin")
		}},
		{"Reload var check", "check bug", func(t *testing.T, s *Set, fsys fstest.MapFS, _ *Var[int]) {
			setFile(fsys, "c.yaml", "a: 13\nb: y\n")
			s.Reload(t.Context())
		}},
		{"Reload Set check", "set check bug", func(t *testing.T, s *Set, fsys fstest.MapFS, _ *Var[int]) {
			setFile(fsys, "c.yaml", "a: 12\nb: y\n")
			s.Reload(t.Context())
		}},
		{"Reload unmarshaler", "unmarshal bug", func(t *testing.T, s *Set, fsys fstest.MapFS, _ *Var[int]) {
			setFile(fsys, "c.yaml", "a: 2\nb: boom\n")
			s.Reload(t.Context())
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, fsys, a, b := newSet(t, good)
			s.flags.Parse(nil)
			if err := s.Init(t.Context()); err != nil {
				t.Fatal(err)
			}
			snap := s.Snapshot()
			wantPanicMsg(t, tt.want, func() { tt.update(t, s, fsys, a) })
			unchanged(t, s, snap, a, b)
			if err := a.Override(t.Context(), 2, "admin"); err != nil {
				t.Fatalf("Override after the panic: %v", err)
			}
			setFile(fsys, "c.yaml", "a: 1\nb: z\n")
			if err := s.Reload(t.Context()); err != nil {
				t.Fatalf("Reload after the panic: %v", err)
			}
			wantValue(t, a, 2, SourceOverride)
			wantValue(t, b, "z", SourceFile)
		})
	}
	t.Run("Init and flag", func(t *testing.T) {
		t.Parallel()
		s, fsys, a, b := newSet(t, "a: 1\nb: boom\n")
		wantPanicMsg(t, "unmarshal bug", func() { s.flags.Set("b", "boom") })
		s.flags.Parse(nil)
		wantPanicMsg(t, "unmarshal bug", func() { s.Init(t.Context()) })
		if s.Status().Loaded {
			t.Error("loaded after a panic in Init")
		}
		wantValue(t, a, 0, SourceDefault)
		setFile(fsys, "c.yaml", good)
		if err := s.Reload(t.Context()); err != nil { // the first read, as after a failed Init
			t.Fatal(err)
		}
		unchanged(t, s, s.Snapshot(), a, b)
	})
	t.Run("default", func(t *testing.T) {
		t.Parallel()
		wantPanicMsg(t, "default bug", func() {
			New().Define("b", 0, "", Check(func(int) error { panic("default bug") }))
		})
	})
}

// TestDefinePanicLeavesSet checks that a recovered panic in Define changes
// nothing.
func TestDefinePanicLeavesSet(t *testing.T) {
	t.Parallel()
	flags := newFlags()
	flags.String("b", "", "")
	path := writeFile(t, "a: 1\n")
	s := New(WithFiles(path), WithEnvPrefix("X"), WithFlags(flags), WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	for _, define := range []func(){
		func() { s.Define("b", "", "", Dynamic()) },               // flag exists
		func() { s.Define("a.c", 0, "", Dynamic()) },              // inside a
		func() { s.Define("c", 0, "", Between(1, 2), Dynamic()) }, // bad default
	} {
		func() {
			defer func() { recover() }()
			define()
		}()
	}
	s.Define("c", 0, "", Dynamic()) // the failed Define left c and its variable free
	flags.Parse(nil)
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, a, 1, SourceFile)
	replaceFile(t, path, "b: hello\n")
	if err := s.Reload(t.Context()); err == nil || !strings.Contains(err.Error(), `unknown key "b"`) {
		t.Errorf("b: %v", err)
	}
}
