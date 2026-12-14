// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"
)

// TestWithFS checks that the files of WithFiles, WithOptionalFiles,
// WithFilesFlag (its flag and its variable) and EnvFile are read from the
// file system of WithFS. Size limits, missing files, errors and positions
// work as for the files of the operating system. A name that fs.ValidPath
// rejects is an error that names it, even for an optional file. A nil file
// system is that of the operating system.
func TestWithFS(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{
		"etc/base.yaml":  {Data: []byte("a: 1\nb: 1\n")},
		"etc/local.yaml": {Data: []byte("b: 2\n")},
		"bad.yaml":       {Data: []byte("a: 1\nb: x\n")},
		"big.yaml":       {Data: []byte("a: 1234567890\n")},
		"secrets/token":  {Data: []byte("t0ken\n")},
	}
	newSet := func(opts ...Option) (*Set, *Var[int], *Var[int]) {
		s := New(append([]Option{WithFS(fsys), WithLogger(discard)}, opts...)...)
		return s, s.Define("a", 0, "", Dynamic()), s.Define("b", 0, "", Dynamic())
	}

	t.Run("files", func(t *testing.T) {
		t.Parallel()
		s, a, b := newSet(WithFiles("etc/base.yaml"), WithOptionalFiles("etc/missing.yaml", "etc/local.yaml"))
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantValue(t, a, 1, SourceFile)
		wantValue(t, b, 2, SourceFile)
		if got := b.Info().Origin; got != "etc/local.yaml:1:4" {
			t.Errorf("origin %q", got)
		}
		want := []File{{Path: "etc/base.yaml"}, {Path: "etc/missing.yaml", Optional: true}, {Path: "etc/local.yaml", Optional: true}}
		if got := s.Files(); !slices.Equal(got, want) {
			t.Errorf("Files() = %+v, want %+v", got, want)
		}
		if err := s.Reload(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("missing", func(t *testing.T) {
		t.Parallel()
		s, _, _ := newSet(WithFiles("etc/base.yaml", "etc/missing.yaml"))
		err := s.Init(t.Context())
		wantError(t, err, "midflight: open etc/missing.yaml: file does not exist")
		if !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("error %v is not fs.ErrNotExist", err)
		}
	})
	t.Run("flag", func(t *testing.T) {
		t.Parallel()
		flags := newFlags()
		s, a, b := newSet(WithFlags(flags), WithFilesFlag("config"), WithOptionalFiles("etc/base.yaml"))
		if err := flags.Parse([]string{"-config", "etc/local.yaml"}); err != nil {
			t.Fatal(err)
		}
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantValue(t, a, 0, SourceDefault)
		wantValue(t, b, 2, SourceFile)

		flags = newFlags()
		s, _, _ = newSet(WithFlags(flags), WithFilesFlag("config"))
		if err := flags.Parse([]string{"-config", "etc/missing.yaml"}); err != nil {
			t.Fatal(err)
		}
		wantError(t, s.Init(t.Context()), "midflight: open etc/missing.yaml: file does not exist")
	})
	t.Run("flag variable", func(t *testing.T) {
		t.Parallel()
		list := "etc/base.yaml" + string(os.PathListSeparator) + "etc/local.yaml"
		s, a, b := newSet(WithEnvPrefix("APP"), WithFilesFlag("config"), WithLookupEnv(mapEnv(map[string]string{"APP_CONFIG": list})))
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantValue(t, a, 1, SourceFile)
		wantValue(t, b, 2, SourceFile)
		if got, want := s.Files(), []File{{Path: "etc/base.yaml"}, {Path: "etc/local.yaml"}}; !slices.Equal(got, want) {
			t.Errorf("Files() = %+v, want %+v", got, want)
		}
	})
	t.Run("env file", func(t *testing.T) {
		t.Parallel()
		for _, tt := range []struct{ path, value, err string }{
			{path: "secrets/token", value: "t0ken"},
			{path: "secrets/missing", err: "midflight: $APP_TOKEN_FILE: token: open secrets/missing: file does not exist"},
			{path: "secrets", err: "midflight: $APP_TOKEN_FILE: token: secrets: not a regular file"},
			{path: "big.yaml", err: "midflight: $APP_TOKEN_FILE: token: big.yaml: file larger than 10 bytes"},
			{path: "/secrets/token", err: "midflight: $APP_TOKEN_FILE: token: stat /secrets/token: not a valid name in the file system of WithFS"},
		} {
			s := New(WithFS(fsys), WithEnvPrefix("APP"), WithMaxFileSize(10), WithLogger(discard),
				WithLookupEnv(mapEnv(map[string]string{"APP_TOKEN_FILE": tt.path})))
			token := s.Define("token", "", "", Secret(), EnvFile())
			err := s.Init(t.Context())
			if tt.err != "" {
				wantError(t, err, tt.err)
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			wantValue(t, token, tt.value, SourceEnv)
			if got := token.Info().Origin; got != "$APP_TOKEN_FILE" {
				t.Errorf("origin %q", got)
			}
		}
	})
	t.Run("limits", func(t *testing.T) {
		t.Parallel()
		s, _, _ := newSet(WithFiles("big.yaml"), WithMaxFileSize(10))
		wantError(t, s.Init(t.Context()), "midflight: big.yaml: file larger than 10 bytes")
		s, a, _ := newSet(WithFiles("big.yaml"), WithMaxFileSize(-1))
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantValue(t, a, 1234567890, SourceFile)
		s, _, _ = newSet(WithFiles("etc"))
		wantError(t, s.Init(t.Context()), "midflight: etc: not a regular file")
	})
	t.Run("invalid name", func(t *testing.T) {
		t.Parallel()
		for _, path := range []string{"/etc/base.yaml", "./etc/base.yaml", "etc/../etc/base.yaml", "etc//base.yaml", "etc/"} {
			for _, opt := range []Option{WithFiles(path), WithOptionalFiles(path)} {
				s, _, _ := newSet(opt)
				err := s.Init(t.Context())
				wantError(t, err, "midflight: stat "+path+": not a valid name in the file system of WithFS: "+
					"names are unrooted and slash-separated (see fs.ValidPath)")
				if !errors.Is(err, fs.ErrInvalid) {
					t.Errorf("error %v is not fs.ErrInvalid", err)
				}
				if e, ok := errors.AsType[*Error](err); !ok || e.Origin != path || e.Source != SourceFile || e.Key != "" {
					t.Errorf("error %#v", e)
				}
			}
		}
	})
	t.Run("yaml error", func(t *testing.T) {
		t.Parallel()
		s, a, _ := newSet(WithFiles("etc/base.yaml", "bad.yaml"))
		err := s.Init(t.Context())
		wantError(t, err, "midflight: bad.yaml:2:4: b: yaml: cannot unmarshal")
		if e, ok := errors.AsType[*Error](err); !ok || e.Origin != "bad.yaml:2:4" || e.Key != "b" {
			t.Errorf("error %#v", e)
		}
		wantValue(t, a, 0, SourceDefault)
	})
	t.Run("nil", func(t *testing.T) {
		t.Parallel()
		path := writeFile(t, "a: 1\n")
		s := New(WithFS(fsys), WithFS(nil), WithFiles(path), WithLogger(discard))
		a := s.Define("a", 0, "")
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantValue(t, a, 1, SourceFile)
	})
}

// TestWithFSWatch checks that Watch polls the files of WithFS:
//   - a file without an identity is read once its new version (another
//     size, modification time or mode) has stayed the same for one poll;
//   - an optional file is read at the poll that sees it appear or disappear;
//   - a file of os.DirFS, which has the identity of the operating system,
//     is read at the poll that sees it replaced by a rename.
func TestWithFSWatch(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		mtime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		fsys := &lockedFS{files: fstest.MapFS{"config.yaml": {Data: []byte("a: 1\n"), ModTime: mtime}}}
		s := New(WithFS(fsys), WithFiles("config.yaml"), WithOptionalFiles("local.yaml"), WithLogger(discard))
		a := s.Define("a", 0, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		runSet(t, s, Watch(time.Second))
		time.Sleep(500 * time.Millisecond)
		for i, f := range []*fstest.MapFile{
			{Data: []byte("a: 2\n"), ModTime: mtime.Add(time.Minute)},               // modification time
			{Data: []byte("a: 33\n"), ModTime: mtime.Add(time.Minute)},              // size
			{Data: []byte("a: 44\n"), ModTime: mtime.Add(time.Minute), Mode: 0o600}, // mode
		} {
			fsys.set("config.yaml", f)
			time.Sleep(time.Second) // the poll that sees the change waits
			synctest.Wait()
			if got := a.Load(); got == []int{2, 33, 44}[i] {
				t.Errorf("version %d read before it stayed the same for one poll", i)
			}
			time.Sleep(time.Second)
			synctest.Wait()
			wantValue(t, a, []int{2, 33, 44}[i], SourceFile)
		}
		fsys.set("local.yaml", &fstest.MapFile{Data: []byte("a: 5\n"), ModTime: mtime})
		time.Sleep(time.Second)
		synctest.Wait()
		wantValue(t, a, 5, SourceFile)
		fsys.set("local.yaml", nil)
		time.Sleep(time.Second)
		synctest.Wait()
		wantValue(t, a, 44, SourceFile)
		if st := s.Status(); !st.OK() {
			t.Errorf("status %+v", st)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		path := writeFile(t, "a: 1\n")
		s := New(WithFS(os.DirFS(filepath.Dir(path))), WithFiles(filepath.Base(path)), WithLogger(discard))
		a := s.Define("a", 0, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		runSet(t, s, Watch(time.Second))
		time.Sleep(500 * time.Millisecond)
		replaceFile(t, path, "a: 2\n")
		time.Sleep(time.Second)
		synctest.Wait()
		wantValue(t, a, 2, SourceFile)
	})
}

// TestWatchInvalidName checks that Watch reports a file whose name is not
// valid in the file system of WithFS, and so cannot be polled, instead of
// taking it for a missing optional file.
func TestWatchInvalidName(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var logs syncBuffer
		fsys := fstest.MapFS{"config.yaml": {Data: []byte("a: 1\n")}}
		s := New(WithFS(fsys), WithFiles("config.yaml"), WithOptionalFiles("/local.yaml"), WithLogger(textLogger(&logs, false)))
		s.Define("a", 0, "", Dynamic())
		wantError(t, s.Init(t.Context()), "stat /local.yaml: not a valid name")
		runSet(t, s, Watch(time.Second))
		time.Sleep(1500 * time.Millisecond)
		synctest.Wait()
		if !strings.Contains(logs.String(), `msg="midflight: cannot watch file, values unchanged" err="stat /local.yaml: not a valid name`) {
			t.Errorf("logs:\n%s", logs.String())
		}
	})
}

// TestWithLookupEnv checks that WithLookupEnv supplies:
//   - the variables of the vars, including EnvVar and the old keys of Alias;
//   - the NAME_FILE variables of EnvFile;
//   - the variable of WithFilesFlag, also for Set.Files before Init.
//
// It also checks that Init reads the environment once, and that the Set
// then neither lists nor warns about unknown variables with its prefix.
func TestWithLookupEnv(t *testing.T) {
	t.Parallel()
	env := map[string]string{
		"APP_SERVER_PORT": "9090",
		"APP_OLD_NAME":    "n",
		"HOST":            "h",
		"APP_HOST":        "ignored", // EnvVar replaces it
		"APP_TOKEN_FILE":  "secrets/token",
		"APP_CONFIG":      "config.yaml",
		"APP_TYPO":        "1",
	}
	var (
		mu    sync.Mutex
		asked []string
	)
	lookup := func(key string) (string, bool) {
		mu.Lock()
		asked = append(asked, key)
		mu.Unlock()
		v, ok := env[key]
		return v, ok
	}
	fsys := fstest.MapFS{"config.yaml": {Data: []byte("timeout: 3s\n")}, "secrets/token": {Data: []byte("t0ken\n")}}
	var logs syncBuffer
	s := New(WithEnvPrefix("APP"), WithFilesFlag("config"), WithFS(fsys), WithLookupEnv(lookup), WithLogger(textLogger(&logs, false)))
	port := s.Define("server.port", 0, "")
	name := s.Define("name", "", "", Alias("old.name"))
	host := s.Define("host", "", "", EnvVar("HOST"))
	token := s.Define("token", "", "", Secret(), EnvFile())
	timeout := s.Define("timeout", time.Duration(0), "", Dynamic())
	if got, want := s.Files(), []File{{Path: "config.yaml"}}; !slices.Equal(got, want) {
		t.Errorf("Files() = %+v before Init, want %+v", got, want)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, port, 9090, SourceEnv)
	wantValue(t, name, "n", SourceEnv)
	wantValue(t, host, "h", SourceEnv)
	wantValue(t, token, "t0ken", SourceEnv)
	wantValue(t, timeout, 3*time.Second, SourceFile)
	for v, want := range map[interface{ Info() Info }]string{name: "$APP_OLD_NAME", host: "$HOST", token: "$APP_TOKEN_FILE"} {
		if got := v.Info().Origin; got != want {
			t.Errorf("origin %q, want %q", got, want)
		}
	}
	mu.Lock()
	for _, key := range []string{"APP_CONFIG", "APP_SERVER_PORT", "APP_NAME", "APP_OLD_NAME", "HOST", "APP_TOKEN", "APP_TOKEN_FILE", "APP_TIMEOUT"} {
		if !slices.Contains(asked, key) {
			t.Errorf("%s not looked up; looked up: %q", key, asked)
		}
	}
	n := len(asked)
	mu.Unlock()
	if st := s.Status(); !st.OK() || st.UnknownEnv != nil {
		t.Errorf("status %+v", st)
	}
	if strings.Contains(logs.String(), "unknown environment variable") {
		t.Errorf("logs:\n%s", logs.String())
	}
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.Files()
	mu.Lock()
	defer mu.Unlock()
	if len(asked) != n {
		t.Errorf("looked up after Init: %q", asked[n:])
	}
}

// TestWithLookupEnvProcess checks that a Set with WithLookupEnv ignores the
// environment of the process and lists none of its variables as unknown.
// WithLookupEnv(nil) reads the process environment, as without the option,
// even after another WithLookupEnv.
func TestWithLookupEnvProcess(t *testing.T) {
	// Not parallel: t.Setenv.
	t.Setenv("LE_PORT", "1")
	t.Setenv("LE_TYPO", "x")
	for _, tt := range []struct {
		name    string
		opts    []Option
		port    int
		unknown []string
	}{
		{"lookup", []Option{WithLookupEnv(mapEnv(map[string]string{"LE_PORT": "2", "LE_OTHER": "y"}))}, 2, nil},
		{"nil", []Option{WithLookupEnv(nil)}, 1, []string{"LE_TYPO"}},
		{"lookup then nil", []Option{WithLookupEnv(mapEnv(nil)), WithLookupEnv(nil)}, 1, []string{"LE_TYPO"}},
	} {
		var logs syncBuffer
		s := New(append([]Option{WithEnvPrefix("LE"), WithLogger(textLogger(&logs, false))}, tt.opts...)...)
		port := s.Define("port", 0, "")
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := port.Load(); got != tt.port {
			t.Errorf("%s: port %d, want %d", tt.name, got, tt.port)
		}
		if got := s.Status().UnknownEnv; !slices.Equal(got, tt.unknown) {
			t.Errorf("%s: UnknownEnv %q, want %q", tt.name, got, tt.unknown)
		}
		if got := strings.Contains(logs.String(), `msg="midflight: unknown environment variable, ignored" var=LE_TYPO`); got != (tt.unknown != nil) {
			t.Errorf("%s: logs:\n%s", tt.name, logs.String())
		}
	}
}
