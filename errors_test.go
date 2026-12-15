// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/novabyte/midflight/internal/yaml"
)

// TestScalarErrorsKeepReading checks that a scalar of the wrong kind does
// not stop the reading of its file, so a file's problems come at once,
// also for a secret var; and that a syntax error, or a mapping or list of
// the wrong kind, still stops it. Before, any YAML error stopped the
// file, so five unquoted ids took five restarts to find.
func TestScalarErrorsKeepReading(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, file string
		want       []string
	}{
		{"scalars", "a: x\nb: y\nzz: 1\npin: z\nc: 3\n", []string{
			`:1:4: a: yaml: cannot unmarshal YAML string "x" into Go int`,
			`:2:4: b: yaml: cannot unmarshal YAML string "y" into Go int`,
			`:3:1: unknown key "zz"`,
			`:4:6: pin: invalid value (redacted)`,
		}},
		{"syntax error", "a: x\nb: \"1\nc: y\n", []string{
			`:1:4: a: yaml: cannot unmarshal YAML string "x" into Go int`,
			`:3:1: b: yaml: invalid indentation of double-quoted scalar`,
		}},
		{"mapping", "a: {x: 1}\nb: y\n", []string{
			`:1:4: a: yaml: cannot unmarshal YAML mapping into Go int`,
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := writeFile(t, tt.file)
			s := New(WithFiles(path), WithUnknownKeys(RejectUnknownKeys), WithLogger(discard))
			for _, key := range []string{"a", "b", "c"} {
				s.Define(key, 0, "")
			}
			s.Define("pin", 0, "", Secret())
			var got []string
			for e := range Errors(s.Init(t.Context())) {
				got = append(got, e.Error())
			}
			if len(got) != len(tt.want) {
				t.Fatalf("errors %q, want %d", got, len(tt.want))
			}
			for i, w := range tt.want {
				if !strings.Contains(got[i], w) {
					t.Errorf("error %d is %q, want it to contain %q", i, got[i], w)
				}
			}
		})
	}
}

// TestErrorHints checks the hints of errors for a dotted key written flat and
// for a scalar given to a list, mapping or struct.
func TestErrorHints(t *testing.T) {
	t.Parallel()
	type pool struct{ Size int }
	for _, tt := range []struct{ name, file, want string }{
		{"flat key", "server.addr: x\n", `unknown key "server.addr" (keys nest in files: server: {addr: ...})`},
		{"flat inner key", "server:\n  tls.cert: x\n", `unknown key "server.tls.cert" (keys nest in files: tls: {cert: ...})`},
		{"flat unknown key", "server.nope: x\n", `unknown key "server.nope"`},
		{"list", "hosts: a\n", `hosts: yaml: cannot unmarshal YAML string into Go []string (YAML list, e.g. [a, b])`},
		{"map", "tags: a\n", `(YAML mapping, e.g. {a: 1, b: 2})`},
		{"struct", "pool: [1]\n", `(YAML mapping of fields, e.g. {name: value})`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := New(WithFiles(writeFile(t, tt.file)), WithUnknownKeys(RejectUnknownKeys), WithLogger(discard))
			s.Define("server.addr", "", "")
			s.Define("server.tls.cert", "", "")
			s.Define("hosts", []string{}, "")
			s.Define("tags", map[string]int{}, "")
			s.Define("pool", pool{}, "")
			err := s.Init(t.Context())
			wantError(t, err, tt.want)
			if tt.name == "flat unknown key" && strings.Contains(err.Error(), "nest") {
				t.Errorf("error %q has a hint for an unknown key", err)
			}
		})
	}
}

// TestErrorTextBounded checks that errors show at most about 100 bytes of
// the text of a file or a caller, quoted and escaped.
func TestErrorTextBounded(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("k", 1<<20)
	s := New(WithFiles(writeFile(t, "? "+long+"\n: 1\n")), WithUnknownKeys(RejectUnknownKeys), WithLogger(discard))
	s.Define("a", 0, "")
	err := s.Init(t.Context())
	if err == nil || len(err.Error()) > 300 || !errors.Is(err, ErrUnknownKey) {
		t.Errorf("error of %d bytes: %.300v", len(err.Error()), err)
	}
	if e, ok := errors.AsType[*Error](err); !ok || len(e.Key) > 110 {
		t.Errorf("error %#v", e)
	}
	err = patch(s, long, "1", "admin")
	if err == nil || len(err.Error()) > 300 || !errors.Is(err, ErrUnknownKey) {
		t.Errorf("error of %d bytes", len(err.Error()))
	}
	s = New(WithFiles(writeFile(t, "\"a\u202eb\u2028\": 1\n")), WithUnknownKeys(RejectUnknownKeys), WithLogger(discard))
	s.Define("a", 0, "")
	wantError(t, s.Init(t.Context()), `unknown key "a\u202eb\u2028"`)
}

// TestErrorFields checks the fields of the *Error for each kind of problem,
// and that errors.Is and errors.As still see the errors they wrap.
func TestErrorFields(t *testing.T) {
	// Not parallel: t.Setenv.
	t.Setenv("EF_B", "x")
	path := writeFile(t, "a: x\n")
	s := New(WithFiles(path, filepath.Join(t.TempDir(), "missing.yaml")), WithEnvPrefix("EF"), WithLogger(discard))
	s.Define("a", 0, "")
	s.Define("b", 0, "")
	s.Define("token", "", "", Secret())
	err := s.Init(t.Context())
	j, ok := err.(interface{ Unwrap() []error })
	if !ok {
		t.Fatalf("error %T", err)
	}
	var got []string
	for _, err := range j.Unwrap() {
		e, ok := errors.AsType[*Error](err)
		if !ok {
			t.Fatalf("error %T: %v", err, err)
		}
		got = append(got, e.Key+"|"+e.Source.String()+"|"+strings.TrimPrefix(e.Origin, filepath.Dir(path)))
	}
	want := []string{"a|file|" + string(filepath.Separator) + "config.yaml:1:4", "|file|" + filepath.Join(t.TempDir(), "missing.yaml"), "b|env|$EF_B"}
	if len(got) != 3 || got[0] != want[0] || got[2] != want[2] || !strings.HasSuffix(got[1], "missing.yaml") {
		t.Errorf("errors %q, want %q", got, want)
	}
	if _, ok := errors.AsType[*yaml.SemanticError](err); !ok {
		t.Error("the YAML error is not wrapped")
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Error("the error of the missing file is not wrapped")
	}
	e, _ := errors.AsType[*Error](j.Unwrap()[0])
	if msg := e.Err.Error(); strings.Contains(msg, "config.yaml") || strings.Contains(msg, "a: ") {
		t.Errorf("Err %q repeats the origin or key", msg)
	}

	s = New(WithFiles(writeFile(t, "token: [x]\n")), WithLogger(discard))
	s.Define("token", "", "", Secret())
	err = s.Init(t.Context())
	if e, ok := errors.AsType[*Error](err); !ok || e.Key != "token" || strings.Contains(e.Err.Error(), "[x]") {
		t.Errorf("secret error %#v", e)
	}
}

// TestErrors checks that Errors returns one *Error per problem, also through
// wrapping errors. The count of unreported problems, and errors that are not
// an *Error, each come back as an *Error of their own.
func TestErrors(t *testing.T) {
	t.Parallel()
	collect := func(err error) (keys, msgs []string) {
		for e := range Errors(err) {
			keys = append(keys, e.Key)
			msgs = append(msgs, e.Error())
		}
		return keys, msgs
	}
	if keys, _ := collect(nil); keys != nil {
		t.Errorf("Errors(nil) = %q", keys)
	}

	var file strings.Builder
	for i := range maxErrors + 3 {
		fmt.Fprintf(&file, "k%d: 1\n", i)
	}
	s := New(WithFiles(writeFile(t, file.String())), WithUnknownKeys(RejectUnknownKeys), WithLogger(discard))
	s.Define("a", 0, "", Dynamic())
	err := s.Init(t.Context())
	keys, msgs := collect(fmt.Errorf("loading: %w", err))
	if len(keys) != maxErrors+1 || keys[0] != "k0" || keys[maxErrors] != "" || msgs[maxErrors] != "midflight: and 3 more errors" {
		t.Errorf("Errors of an Init: %d problems, first %q, last %q: %q", len(keys), keys[0], keys[len(keys)-1], msgs[len(msgs)-1])
	}
	for e := range Errors(err) {
		if e.Key == "" {
			if _, ok := e.Err.(*moreErrors); !ok || e.Source != 0 || e.Origin != "" {
				t.Errorf("count of the problems not reported: %#v", e)
			}
		}
	}
	n := 0
	for range Errors(err) {
		n++
		break
	}
	if n != 1 {
		t.Errorf("Errors went on after break: %d", n)
	}

	if keys, msgs := collect(patch(s, "a", "x", "admin")); len(keys) != 1 || keys[0] != "a" || !strings.Contains(msgs[0], "midflight: a: ") {
		t.Errorf("Errors of an Override: %q %q", keys, msgs)
	}
	other := errors.New("something else")
	var got []*Error
	for e := range Errors(fmt.Errorf("context: %w", other)) {
		got = append(got, e)
	}
	if len(got) != 1 || got[0].Error() != "context: something else" || !errors.Is(got[0], other) || got[0].Key != "" {
		t.Errorf("Errors of another error: %#v", got)
	}
	for e := range Errors(fmt.Errorf("boom")) { // from no source, not from a default
		if e.Source != 0 || e.Source.String() != "none" || e.Error() != "boom" {
			t.Errorf("Errors of a plain error: source %d %q: %v", e.Source, e.Source, e)
		}
	}
}

// TestErrUnknownKey checks that errors.Is detects unknown keys from Override,
// ClearOverride and files.
func TestErrUnknownKey(t *testing.T) {
	t.Parallel()
	s := New(WithFiles(writeFile(t, "a: 1\nnope: 2\n")), WithUnknownKeys(RejectUnknownKeys), WithLogger(discard))
	s.Define("a", 0, "", Dynamic())
	for _, err := range []error{
		patch(s, "nope", "1", ""),
		clearKey(s, "nope", "admin"),
		s.Init(t.Context()),
	} {
		if !errors.Is(err, ErrUnknownKey) {
			t.Errorf("error %v is not ErrUnknownKey", err)
		}
	}
	if err := patch(s, "a", "x", ""); errors.Is(err, ErrUnknownKey) {
		t.Errorf("error %v is ErrUnknownKey", err)
	}
}

// TestFileErrorWraps checks that a YAML error in a file, formatted like the
// other file errors, still wraps the error of package yaml with its
// position, except for secrets.
func TestFileErrorWraps(t *testing.T) {
	t.Parallel()
	path := writeFile(t, "a: x\nb: x\n")
	s := New(WithFiles(path), WithLogger(discard))
	s.Define("a", 0, "", Dynamic())
	err := s.Init(t.Context())
	se, ok := errors.AsType[*yaml.SemanticError](err)
	if !ok || se.Line != 1 || se.Column != 4 {
		t.Errorf("error %v wraps %+v", err, se)
	}
	s = New(WithFiles(path), WithLogger(discard))
	s.Define("a", 0, "", Secret(), Dynamic())
	if _, ok := errors.AsType[*yaml.SemanticError](s.Init(t.Context())); ok {
		t.Error("the error of a secret wraps the error of package yaml")
	}
}

// TestYAMLHints checks the hints added for common YAML 1.2 mistakes in
// files, and that secrets never get them.
func TestYAMLHints(t *testing.T) {
	t.Parallel()
	newSet := func(text string) *Set {
		s := New(WithFiles(writeFile(t, text)), WithLogger(discard))
		s.Define("password", "", "", Dynamic())
		s.Define("enabled", false, "", Dynamic())
		s.Define("pin", "", "", Secret(), Dynamic())
		return s
	}
	err := newSet("password: 12345\n").Init(t.Context())
	wantError(t, err, "password: yaml: cannot unmarshal YAML number 12345 into Go string (quote it if it is text)")
	s := newSet("enabled: yes\n")
	wantError(t, s.Init(t.Context()), `enabled: yaml: cannot unmarshal YAML string "yes" into Go bool (use true or false)`)
	if err := newSet("pin: 1234\n").Init(t.Context()); err == nil || strings.Contains(err.Error(), "quote") {
		t.Errorf("secret error %v", err)
	}
}

// TestServiceLinkHint checks that the error of a value that Kubernetes set
// for a service named like a key, such as MYAPP_SERVER_PORT=tcp://... for
// myapp-server, says so, also for a secret var, and that other errors of
// the environment get no such hint.
func TestServiceLinkHint(t *testing.T) {
	t.Parallel()
	const hint = "(a Kubernetes service link: set enableServiceLinks: false, or rename the service)"
	env := map[string]string{"SLH_SERVER_PORT": "tcp://10.0.0.11:7451", "SLH_ADMIN_PORT": "tcp://10.0.0.12:80", "SLH_DB_PORT": "x"}
	s := New(WithEnvPrefix("SLH"), WithLookupEnv(mapEnv(env)), WithLogger(discard))
	s.Define("server.port", 7450, "")
	s.Define("admin.port", 0, "", Secret())
	s.Define("db.port", 5432, "")
	var msgs []string
	for e := range Errors(s.Init(t.Context())) {
		msgs = append(msgs, e.Error())
	}
	want := []string{
		`midflight: $SLH_SERVER_PORT: server.port: yaml: cannot unmarshal YAML string "tcp://10.0.0.11:7451" into Go int ` + hint,
		"midflight: $SLH_ADMIN_PORT: admin.port: invalid value (redacted) " + hint,
		`midflight: $SLH_DB_PORT: db.port: yaml: cannot unmarshal YAML string "x" into Go int`,
	}
	if strings.Join(msgs, "\n") != strings.Join(want, "\n") {
		t.Errorf("errors\n%s\nwant\n%s", strings.Join(msgs, "\n"), strings.Join(want, "\n"))
	}
}
