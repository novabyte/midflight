// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestAliasDefine checks that old keys (see Alias) join the key tree, the
// flags and the environment variables as keys do. A conflict with a key,
// an old key, a prefix, or another var's flag or variable panics in Define
// before anything changes, so those keys can still be defined afterwards.
func TestAliasDefine(t *testing.T) {
	t.Parallel()
	wantPanicMsg(t, `midflight: Alias called with the invalid key "a..b"`, func() { Alias("a..b") })
	// Conflicts in the key tree. With a prefix, the environment variables
	// of the same keys would collide first, so s has none.
	s := New(WithLogger(discard))
	s.Define("a.b", 0, "", Alias("old.b"))
	env := New(WithEnvPrefix("APP"), WithLogger(discard))
	env.Define("x_file", 0, "")
	for _, tt := range []struct {
		s    *Set
		key  string
		opts []VarOption
		msg  string
	}{
		{s, "c", []VarOption{Alias("a.b")}, `midflight: old key "a.b" of key "c" conflicts with key "a.b"`},
		{s, "old.b", nil, `midflight: key "old.b" conflicts with old key "old.b" of key "a.b"`},
		{s, "c", []VarOption{Alias("old.b")}, `midflight: old key "old.b" of key "c" conflicts with old key "old.b" of key "a.b"`},
		{s, "c", []VarOption{Alias("old")}, `midflight: old key "old" of key "c" is a prefix of other keys`},
		{s, "c", []VarOption{Alias("old.b.c")}, `midflight: old key "old.b.c" of key "c" is inside the value of old key "old.b" of key "a.b"`},
		{s, "old.b.c", nil, `midflight: key "old.b.c" is inside the value of old key "old.b" of key "a.b"`},
		{s, "c", []VarOption{Alias("c")}, `midflight: old key "c" of key "c" conflicts with key "c"`},
		{s, "c", []VarOption{Alias("d.e"), Alias("d.e")}, `midflight: old key "d.e" of key "c" conflicts with old key "d.e" of key "c"`},
		{s, "c", []VarOption{Alias("d.e"), Alias("d")}, `midflight: old key "d" of key "c" is a prefix of other keys`},
		{env, "c", []VarOption{Alias("x-file")}, `midflight: key "x_file" and the old key "x-file" of key "c" have the same environment variable APP_X_FILE`},
		{env, "x", []VarOption{EnvFile()}, `midflight: key "x_file" and the file variable (EnvFile) of key "x" have the same environment variable APP_X_FILE`},
		{env, "y", []VarOption{EnvFile(), Alias("y.file")}, `midflight: the file variable (EnvFile) of key "y" and the old key "y.file" of key "y" have the same environment variable APP_Y_FILE`},
	} {
		wantPanicMsg(t, tt.msg, func() { tt.s.Define(tt.key, 0, "", tt.opts...) })
	}
	// Nothing changed: the keys and old keys of the failed Defines are free.
	s.Define("c", 0, "", Alias("d.e"), Alias("x"))
	s.Define("d.f", 0, "")
	s.Define("old.c", 0, "")
	env.Define("c", 0, "", Alias("x"))
	env.Define("y", 0, "", EnvFile())
	wantPanicMsg(t, `midflight: the file variable (EnvFile) of key "y" and key "y_file" have the same environment variable APP_Y_FILE`, func() {
		env.Define("y_file", 0, "")
	})
	// An old key whose variable is the var's own adds no variable to read.
	env.Define("z-a", 0, "", Alias("z_a"))
	if got := env.keys["z-a"].common().aliases; !slices.Equal(got, []aliasKey{{key: "z_a"}}) {
		t.Errorf("aliases %+v", got)
	}
	wantPanicMsg(t, `midflight: Define("n"): EnvFile given to a var without an environment variable (see WithEnvPrefix and EnvVar)`, func() {
		New().Define("n", 0, "", EnvFile())
	})
	flags := newFlags()
	flags.Int("taken", 0, "")
	wantPanicMsg(t, "midflight: flag redefined: taken", func() { New(WithFlags(flags)).Define("n", 0, "", Alias("taken")) })
	wantPanicMsg(t, `midflight: OrZero called with Alias("x"), which is not a check`, func() { OrZero(Alias("x")) })
	wantPanicMsg(t, "midflight: OrZero called with EnvFile(), which is not a check", func() { OrZero(EnvFile()) })
}

// TestAliasSources checks old keys (see Alias) in the environment and on
// the command line. An old key's variable gives the value when the var's
// own is unset, unless the var has an EnvVar. An old key's flag sets the
// var like its own flag. Either names itself as the origin. After Init,
// an old key's flag fails with that name, and overrides accept only the
// var's key.
func TestAliasSources(t *testing.T) {
	t.Parallel()
	env := map[string]string{"APP_OLD_A": "1", "APP_OLD_B": "2", "APP_NEW_B": "3", "APP_OLD_C": "4", "PORT": "5", "APP_OLD_LIST": "x"}
	flags := newFlags()
	s := New(WithEnvPrefix("APP"), WithFlags(flags), WithLogger(discard),
		WithLookupEnv(func(name string) (string, bool) { v, ok := env[name]; return v, ok }))
	a := s.Define("new.a", 0, "", Alias("old.a"))
	b := s.Define("new.b", 0, "", Alias("old.b"))
	c := s.Define("new.c", 0, "", Alias("old.x"), Alias("old.c"), EnvVar("PORT"))
	d := s.Define("new.d", 0, "", Alias("old.d"), Dynamic())
	list := s.Define("new.list", []string(nil), "", Alias("old.list"))
	if err := flags.Parse([]string{"-old.d", "6", "-new.list", "y", "-old.list", "z"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		v      *Var[int]
		want   int
		origin string
	}{
		{a, 1, "$APP_OLD_A"}, {b, 3, "$APP_NEW_B"}, {c, 5, "$PORT"}, {d, 6, "-old.d"},
	} {
		if info := tt.v.Info(); info.Value != tt.want || info.Origin != tt.origin {
			t.Errorf("%s = %v from %q, want %v from %q", tt.v.Key(), info.Value, info.Origin, tt.want, tt.origin)
		}
	}
	if info := list.Info(); !slices.Equal(list.Load(), []string{"y", "z"}) || info.Origin != "-old.list" {
		t.Errorf("new.list = %q from %q", list.Load(), info.Origin)
	}
	want := []string{"$APP_OLD_A (use $APP_NEW_A)", "$APP_OLD_B (use $APP_NEW_B)", "$APP_OLD_LIST (use $APP_NEW_LIST)",
		"-old.d (use -new.d)", "-old.list (use -new.list)"}
	if st := s.Status(); !slices.Equal(st.DeprecatedKeys, want) || len(st.UnknownEnv) > 0 {
		t.Errorf("DeprecatedKeys %q, want %q; UnknownEnv %q", st.DeprecatedKeys, want, st.UnknownEnv)
	}
	err := flags.Set("old.d", "7")
	if e, ok := errors.AsType[*Error](err); !ok || e.Origin != "-old.d" || e.Key != "new.d" {
		t.Errorf("flag of an old key after Init: %v", err)
	}
	wantError(t, patch(s, "old.d", "7", "admin"), `midflight: unknown key "old.d"`)
	if err := patch(s, "new.d", "7", "admin"); err != nil {
		t.Fatal(err)
	}
	var help strings.Builder
	s.PrintDefaults(&help)
	if strings.Contains(help.String(), "old.") {
		t.Errorf("help shows the flags of old keys:\n%s", help.String())
	}
	if got := flags.Lookup("old.d").Usage; got != "deprecated: use -new.d" {
		t.Errorf("usage of the flag of an old key: %q", got)
	}
}

// TestAliasFiles checks old keys in files (see Alias). Within a file, an
// old key sets its var unless the var's own key is present, whatever the
// order; across files, the later file wins whichever key it uses, also
// for a merging var.
//
// It also checks that the origin is the old key's position, errors name
// the var at that position, an empty old key gives no value, and a YAML
// alias cannot copy a secret through an old key.
func TestAliasFiles(t *testing.T) {
	t.Parallel()
	define := func(s *Set) (*Var[int], *Var[mergePool]) {
		count := s.Define("runtime.lua_min_count", 1, "", Dynamic(), Alias("runtime.min_count"), Alias("min_count"), Between(0, 100))
		pool := s.Define("pool", mergePool{Min: 1}, "", Dynamic(), Alias("old.pool"))
		return count, pool
	}
	for _, tt := range []struct {
		name   string
		files  []string
		count  int
		origin string // "file index:line:col" of count's value
		pool   mergePool
	}{
		{"old key", []string{"runtime:\n  min_count: 5\n"}, 5, "0:2:14", mergePool{Min: 1}},
		{"top-level old key", []string{"min_count: 5\n"}, 5, "0:1:12", mergePool{Min: 1}},
		{"new key first", []string{"runtime:\n  lua_min_count: 6\n  min_count: 5\n"}, 6, "0:2:18", mergePool{Min: 1}},
		{"new key last", []string{"runtime:\n  min_count: 5\n  lua_min_count: 6\nmin_count: 4\n"}, 6, "0:3:18", mergePool{Min: 1}},
		{"last old key", []string{"runtime:\n  min_count: 5\nmin_count: 4\n"}, 4, "0:3:12", mergePool{Min: 1}},
		{"empty old key", []string{"runtime:\n  lua_min_count: 6\n", "runtime:\n  min_count:\n"}, 6, "0:2:18", mergePool{Min: 1}},
		{"later old key", []string{"runtime:\n  lua_min_count: 6\n", "runtime:\n  min_count: 7\n"}, 7, "1:2:14", mergePool{Min: 1}},
		{"later new key", []string{"runtime:\n  min_count: 7\n", "runtime:\n  lua_min_count: 6\n"}, 6, "1:2:18", mergePool{Min: 1}},
		{"merges", []string{"old:\n  pool: {max: 2}\n", "pool: {min: 3}\n", "old: {pool: {max: 4}}\n"}, 1, "", mergePool{Min: 3, Max: 4}},
		{"new key wins whole", []string{"old: {pool: {max: 2}}\npool: {min: 3}\n"}, 1, "", mergePool{Min: 3}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var files [][2]string
			for i, content := range tt.files {
				files = append(files, [2]string{fmt.Sprintf("%d.yaml", i), content})
			}
			paths := mergeFiles(t, files...)
			s := New(WithFiles(paths...), WithUnknownKeys(WarnUnknownKeys), WithLogger(discard))
			count, pool := define(s)
			if err := s.Init(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := count.Load(); got != tt.count {
				t.Errorf("count = %d, want %d", got, tt.count)
			}
			if got := pool.Load(); got != tt.pool {
				t.Errorf("pool = %+v, want %+v", got, tt.pool)
			}
			if tt.origin != "" {
				i, pos, _ := strings.Cut(tt.origin, ":")
				n, _ := strconv.Atoi(i)
				if got := count.Info().Origin; got != paths[n]+":"+pos {
					t.Errorf("origin %q, want %q", got, paths[n]+":"+pos)
				}
			}
			if st := s.Status(); len(st.UnknownKeys) > 0 || len(st.DeprecatedKeys) == 0 {
				t.Errorf("UnknownKeys %q, DeprecatedKeys %q", st.UnknownKeys, st.DeprecatedKeys)
			}
		})
	}

	t.Run("errors", func(t *testing.T) {
		t.Parallel()
		for _, tt := range []struct{ file, err string }{
			{"runtime:\n  min_count: x\n", `:2:14: runtime.lua_min_count: yaml: cannot unmarshal YAML string "x" into Go int`},
			{"runtime:\n  min_count: 200\n", ":2:14: runtime.lua_min_count: 200 is not between 0 and 100"},
			{"old:\n  pool: {min: 1, nope: 2}\n", `:2:18: pool: yaml: cannot unmarshal YAML string into Go midflight.mergePool: unknown mapping key "nope" (at "/nope")`},
			{"min_count:\n  x: 1\n", ":2:3: runtime.lua_min_count: yaml: cannot unmarshal YAML mapping into Go int"},
			{"min_count: {}\nruntime: {lua_min_count: 2}\n", ":1:12: runtime.lua_min_count: yaml: cannot unmarshal YAML mapping into Go int"},
			{"runtime: {lua_min_count: 2}\nmin_count: {}\n", ":2:12: runtime.lua_min_count: yaml: cannot unmarshal YAML mapping into Go int"},
		} {
			path := writeFile(t, tt.file)
			s := New(WithFiles(path), WithUnknownKeys(RejectUnknownKeys), WithLogger(discard))
			define(s)
			wantError(t, s.Init(t.Context()), path+tt.err)
			if st := s.Status(); st.DeprecatedKeys != nil {
				t.Errorf("DeprecatedKeys %q after a failed Init", st.DeprecatedKeys)
			}
		}
	})

	t.Run("secret", func(t *testing.T) {
		t.Parallel()
		path := writeFile(t, "old_token: &t hunter2\nname: *t\n")
		s := New(WithFiles(path), WithLogger(discard))
		s.Define("token", "", "", Secret(), Alias("old_token"))
		s.Define("name", "", "")
		err := s.Init(t.Context())
		wantError(t, err, `the alias "*t" copies the secret token; secrets must not be copied`)
		if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("error %q shows the secret", err)
		}
		path = writeFile(t, "old_token: {hunter2: 1}\n")
		s = New(WithFiles(path), WithLogger(discard))
		s.Define("token", "", "", Secret(), Alias("old_token"))
		err = s.Init(t.Context())
		wantError(t, err, path+":1:12: token: invalid value for token (redacted)")
		if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("error %q shows the secret", err)
		}
	})
}

// TestEnvFile checks EnvFile. NAME_FILE names a file whose content, less one
// trailing newline, is the environment value of the var. Init reads it
// once, when it reads the files of the Set. An empty file is ignored. These
// are environment errors at $NAME_FILE:
//   - NAME and NAME_FILE both set;
//   - a file that cannot be read (the error names the path);
//   - an invalid value. It gives the error that NAME would give, which
//     shows the content only for a var that is not secret, also when a
//     reload builds the value again on the files.
func TestEnvFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	type creds struct{ User, Password string }
	env := map[string]string{
		"APP_PASSWORD_FILE": write("password", "hunter2\n"),
		"APP_CRLF_FILE":     write("crlf", " a b \r\n"),
		"APP_TWO_FILE":      write("two", "x\n\n"),
		"APP_EMPTY_FILE":    write("empty", ""),
		"PORT_FILE":         write("port", "8080\n"),
		"APP_CREDS_FILE":    write("creds", "{password: hunter2}\n"),
		"APP_UNUSED_FILE":   write("unused", "x"),
		"APP_PLAIN_FILE":    write("plain", "{password: hunter2}\n"),
	}
	path := writeFile(t, "creds: {user: u}\nplain: {user: u}\n")
	s := New(WithFiles(path), WithEnvPrefix("APP"), WithMaxFileSize(64), WithLogger(discard),
		WithLookupEnv(func(name string) (string, bool) { v, ok := env[name]; return v, ok }))
	password := s.Define("password", "", "", Secret(), EnvFile())
	crlf := s.Define("crlf", "", "", EnvFile())
	two := s.Define("two", "", "", EnvFile())
	empty := s.Define("empty", "default", "", EnvFile())
	port := s.Define("port", 0, "", EnvVar("PORT"), EnvFile())
	badUser := Check(func(c creds) error {
		if c.User == "bad" && c.Password != "" {
			return fmt.Errorf("bad user for %s", c.Password)
		}
		return nil
	})
	credsVar := s.Define("creds", creds{}, "", Secret(), EnvFile(), Dynamic(), badUser)
	unused := s.Define("unused", "", "") // without EnvFile, NAME_FILE is another variable
	s.Define("plain", creds{}, "", EnvFile(), Dynamic(), badUser)
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		v      *Var[string]
		want   string
		origin string
	}{
		{password, "hunter2", "$APP_PASSWORD_FILE"},
		{crlf, " a b ", "$APP_CRLF_FILE"},
		{two, "x\n", "$APP_TWO_FILE"},
		{empty, "default", ""},
		{unused, "", ""},
	} {
		if got, info := tt.v.Load(), tt.v.Info(); got != tt.want || info.Origin != tt.origin {
			t.Errorf("%s = %q from %q, want %q from %q", tt.v.Key(), got, info.Origin, tt.want, tt.origin)
		}
	}
	if info := port.Info(); info.Value != 8080 || info.Source != SourceEnv || info.Origin != "$PORT_FILE" {
		t.Errorf("port: %+v", info)
	}
	if got := credsVar.Load(); got != (creds{User: "u", Password: "hunter2"}) {
		t.Errorf("creds = %+v", got)
	}
	// Read once: a reload does not read the new content of the file, it
	// builds the old one again on the new files.
	write("creds", "{password: changed}\n")
	replaceFile(t, path, "creds: {user: v}\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := credsVar.Load(); got != (creds{User: "v", Password: "hunter2"}) {
		t.Errorf("creds after Reload = %+v", got)
	}
	// The value of the file, built again on the files, is checked again.
	// The error of the check is redacted for a secret only.
	replaceFile(t, path, "creds: {user: bad}\nplain: {user: bad}\n")
	err := s.Reload(t.Context())
	var msgs []string
	for e := range Errors(err) {
		msgs = append(msgs, e.Error())
	}
	want := []string{"midflight: $APP_CREDS_FILE: creds: invalid value for creds (redacted)",
		"midflight: $APP_PLAIN_FILE: plain: bad user for hunter2"}
	if !slices.Equal(msgs, want) {
		t.Errorf("errors %q, want %q", msgs, want)
	}

	for _, tt := range []struct {
		name    string
		content string // of the file, if not empty
		path    string // else the path given
		value   string // of NAME
		err     string
		secret  bool
	}{
		{"both", "x", "", "y", "midflight: $APP_V_FILE: v: $APP_V is set too; set only one of them", false},
		{"missing", "", filepath.Join(dir, "missing"), "", "midflight: $APP_V_FILE: v: " + statError(t, filepath.Join(dir, "missing")), false},
		{"directory", "", dir, "", "midflight: $APP_V_FILE: v: " + dir + ": not a regular file", false},
		{"too large", strings.Repeat("x", 65), "", "", "midflight: $APP_V_FILE: v: " + filepath.Join(dir, "v") + ": file larger than 64 bytes", false},
		{"invalid", "hunter2", "", "", "", false}, // the error of $APP_V
		{"check", "1000", "", "", "", false},
		{"secret", "hunter2", "", "", "midflight: $APP_V_FILE: v: invalid value for v (redacted)", true},
		{"secret check", "1000", "", "", "midflight: $APP_V_FILE: v: invalid value for v (redacted)", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := map[string]string{"APP_V_FILE": tt.path, "APP_V": tt.value}
			if tt.path == "" {
				env["APP_V_FILE"] = filepath.Join(t.TempDir(), "v")
				if err := os.WriteFile(env["APP_V_FILE"], []byte(tt.content), 0o600); err != nil {
					t.Fatal(err)
				}
				tt.err = strings.ReplaceAll(tt.err, filepath.Join(dir, "v"), env["APP_V_FILE"])
			}
			s := New(WithEnvPrefix("APP"), WithMaxFileSize(64), WithLogger(discard),
				WithLookupEnv(func(name string) (string, bool) { v, ok := env[name]; return v, ok && v != "" }))
			opts := []VarOption{EnvFile(), Between(0, 100)}
			if tt.secret {
				opts = append(opts, Secret())
			}
			v := s.Define("v", 0, "", opts...)
			if tt.err == "" { // the error that NAME gives, at NAME_FILE
				s := New(WithEnvPrefix("APP"), WithLogger(discard),
					WithLookupEnv(func(name string) (string, bool) { return tt.content, name == "APP_V" }))
				s.Define("v", 0, "", opts...)
				msg, ok := strings.CutPrefix(fmt.Sprint(s.Init(t.Context())), "midflight: $APP_V: ")
				if !ok || !strings.Contains(msg, tt.content) {
					t.Fatalf("error of $APP_V: %q", msg)
				}
				tt.err = "midflight: $APP_V_FILE: " + msg
			}
			err := s.Init(t.Context())
			if err == nil || err.Error() != tt.err {
				t.Fatalf("Load() = %v, want %s", err, tt.err)
			}
			if e, ok := errors.AsType[*Error](err); !ok || e.Source != SourceEnv || e.Origin != "$APP_V_FILE" || e.Key != "v" {
				t.Errorf("error %#v", e)
			}
			if tt.secret && strings.Contains(err.Error(), tt.content) {
				t.Errorf("error %q shows the secret", err)
			}
			if v.Info().Source != SourceDefault {
				t.Error("a failed Init applied a value")
			}
		})
	}
}

// TestEnvFileUnknownEnv checks that NAME_FILE is an unknown environment
// variable without EnvFile, and not with it.
func TestEnvFileUnknownEnv(t *testing.T) {
	// Not parallel: t.Setenv.
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("t0ken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ENVFILETEST_TOKEN_FILE", path)
	t.Setenv("ENVFILETEST_NAME_FILE", path)
	s := New(WithEnvPrefix("ENVFILETEST"), WithLogger(discard))
	token := s.Define("token", "", "", Secret(), EnvFile())
	s.Define("name", "", "")
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := token.Load(); got != "t0ken" {
		t.Errorf("token = %q", got)
	}
	if got := s.Status().UnknownEnv; !slices.Equal(got, []string{"ENVFILETEST_NAME_FILE"}) {
		t.Errorf("UnknownEnv %q", got)
	}
}

// TestEnvFilePanics checks that the panic of a check given a value read with
// EnvFile keeps its value and stack for a var that is not secret, as for its
// environment variable, and loses them for a secret var.
func TestEnvFilePanics(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "v")
	if err := os.WriteFile(path, []byte("hunter2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, secret := range []bool{false, true} {
		s := New(WithEnvPrefix("APP"), WithLogger(discard),
			WithLookupEnv(func(name string) (string, bool) { return path, name == "APP_V_FILE" }))
		opts := []VarOption{EnvFile(), Check(func(v string) error {
			if v != "" { // the default passes
				panic("bad " + v)
			}
			return nil
		})}
		if secret {
			opts = append(opts, Secret())
		}
		s.Define("v", "", "", opts...)
		err := s.Init(t.Context())
		if !secret {
			wantPanic(t, err, "bad hunter2", "v", "$APP_V_FILE")
			continue
		}
		p, ok := errors.AsType[*PanicError](err)
		if !ok || p.Stack != nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("secret: error %v, panic %#v", err, p)
		}
	}
}

// deprecatedRecords returns the Warn records, as textLogger writes them,
// for uses of old keys (see Alias). Each record is the key, the old name,
// the name to use and the origin.
func deprecatedRecords(records ...[4]string) string {
	var logs syncBuffer
	l := textLogger(&logs, false)
	for _, r := range records {
		l.Warn("midflight: deprecated key", "key", r[0], "old", r[1], "use", r[2], "origin", r[3])
	}
	return logs.String()
}

// TestDeprecatedKeyLogs checks the Warn records for uses of old keys (see
// Alias). Init logs each use in files, environment and flags after its
// summary. Each later read of the files logs only uses the previous
// successful read did not find, so an old key that stays is logged once
// and one that goes and comes back is logged again.
func TestDeprecatedKeyLogs(t *testing.T) {
	t.Parallel()
	path := writeFile(t, "runtime:\n  min_count: 5\n")
	flags := newFlags()
	var logs syncBuffer
	s := New(WithFiles(path), WithFlags(flags), WithEnvPrefix("APP"), WithLogger(textLogger(&logs, false)),
		WithLookupEnv(func(name string) (string, bool) { return "x", name == "APP_OLD_NAME" }))
	s.Define("runtime.lua_min_count", 0, "", Alias("runtime.min_count"), Dynamic())
	s.Define("runtime.lua_max_count", 0, "", Alias("runtime.max_count"), Dynamic())
	s.Define("name", "", "", Alias("old_name"))
	s.Define("port", 0, "", Alias("old_port"))
	if err := flags.Parse([]string{"-old_port", "1", "-old_port", "2"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	minCount := [4]string{"runtime.lua_min_count", "runtime.min_count", "runtime.lua_min_count", path + ":2:3"}
	want := deprecatedRecords(
		[4]string{"name", "$APP_OLD_NAME", "$APP_NAME", "$APP_OLD_NAME"},
		[4]string{"port", "-old_port", "-port", "-old_port"},
		minCount)
	if got := warnLines(logs.String()); got != want {
		t.Errorf("warnings:\n%s\nwant:\n%s", got, want)
	}
	if !strings.HasPrefix(logs.String(), `level=INFO msg="midflight: config loaded"`) {
		t.Errorf("the summary is not first:\n%s", logs.String())
	}
	for _, step := range []struct {
		file string
		want string
	}{
		{"runtime:\n  min_count: 6\n", ""},
		{"runtime:\n  max_count: 1\n  min_count: 6\n", deprecatedRecords(
			[4]string{"runtime.lua_max_count", "runtime.max_count", "runtime.lua_max_count", path + ":2:3"})},
		{"runtime:\n  lua_min_count: 6\n", ""},
		{"runtime:\n  min_count: 6\n", deprecatedRecords(minCount)},
	} {
		logs = syncBuffer{}
		replaceFile(t, path, step.file)
		if err := s.Reload(t.Context()); err != nil {
			t.Fatal(err)
		}
		syncSet(t, s) // the change records are written before the next step
		if got := warnLines(logs.String()); got != step.want {
			t.Errorf("after %q, warnings:\n%s\nwant:\n%s", step.file, got, step.want)
		}
	}
}
