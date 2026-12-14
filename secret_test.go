// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
)

// TestSetCheckSecretRead checks which reads of a secret redact the error of
// a Set check: reads through In on its Snapshot, and reads with Load at
// startup. The Load error replaces the check's own and names keys only.
// Reads by other goroutines while the check runs do not redact it, and
// neither does a check that read the secret and passed.
func TestSetCheckSecretRead(t *testing.T) {
	t.Parallel()
	newSet := func(read func(s *Set, token *Var[string], snap *Snapshot) string) (*Set, *Var[int]) {
		s := New(WithLogger(discard))
		token := s.Define("token", "s3cret-current", "", Secret(), Dynamic())
		n := s.Define("n", 1, "", Dynamic())
		s.Check(func(snap *Snapshot) error {
			if n.In(snap) > 1 {
				return fmt.Errorf("n too big for %s", read(s, token, snap))
			}
			return nil
		})
		return s, n
	}

	t.Run("own snapshot", func(t *testing.T) {
		t.Parallel()
		s, _ := newSet(func(_ *Set, token *Var[string], snap *Snapshot) string { return token.In(snap) })
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantError(t, patch(s, "n", "5", "admin"),
			`midflight: check failed (redacted, as it read the secret token) (read n from override "admin")`)
	})

	t.Run("Load at startup", func(t *testing.T) {
		t.Parallel()
		s, n := newSet(func(_ *Set, token *Var[string], _ *Snapshot) string { return token.Load() })
		if err := n.Override(t.Context(), 5, "admin"); err != nil { // staged, checked by Init
			t.Fatal(err)
		}
		err := s.Init(t.Context())
		wantError(t, err, "midflight: check read token with Load")
		if strings.Contains(err.Error(), "s3cret") {
			t.Errorf("error %v", err)
		}
	})

	t.Run("other goroutine", func(t *testing.T) {
		t.Parallel()
		s, _ := newSet(func(s *Set, token *Var[string], _ *Snapshot) string {
			var wg sync.WaitGroup
			wg.Go(func() { _, _ = token.Load(), token.In(s.Snapshot()) })
			wg.Wait()
			return "the service"
		})
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		err := patch(s, "n", "5", "admin")
		if err == nil || err.Error() != `midflight: n too big for the service (read n from override "admin")` {
			t.Errorf("error %v", err)
		}
	})

	t.Run("other check", func(t *testing.T) {
		t.Parallel()
		s := New(WithLogger(discard))
		user := s.Define("db.user", "app", "", Dynamic())
		pass := s.Define("db.password", "", "", Secret(), Dynamic())
		s.Check(func(snap *Snapshot) error {
			if strings.Contains(pass.In(snap), user.In(snap)) {
				return fmt.Errorf("password %q contains the user name", pass.In(snap))
			}
			return nil
		})
		s.Check(func(snap *Snapshot) error {
			if user.In(snap) == "root" {
				return fmt.Errorf("user %q not allowed", user.In(snap))
			}
			return nil
		})
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		err := pass.Override(t.Context(), "s3cret-app", "")
		if err == nil || err.Error() != `midflight: check failed (redacted, as it read the secret db.password) (read db.password from override "")` {
			t.Errorf("Override password: %v", err)
		}
		// The first check reads the secret but passes, so the error of the
		// second one is shown.
		err = user.Override(t.Context(), "root", "")
		if err == nil || err.Error() != `midflight: user "root" not allowed (read db.user from override "")` {
			t.Errorf("Override user: %v", err)
		}
	})
}

// TestSecretAnchor checks that the value of a secret cannot have an anchor,
// since aliases would copy it into vars that are not secret.
func TestSecretAnchor(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	path := writeFile(t, "db: {password: &pw s3cret-pw, user: *pw, port: *pw}\n")
	s := New(WithFiles(path), WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	s.Define("db.password", "", "", Secret(), Dynamic())
	user := s.Define("db.user", "app", "", Dynamic())
	s.Define("db.port", 0, "", Dynamic()) // its error would quote the value
	err := s.Init(t.Context())
	wantError(t, err, "midflight: "+path+`:1:37: the alias "*pw" copies the secret db.password; secrets must not be copied`)
	wantError(t, err, "midflight: "+path+`:1:48: the alias "*pw" copies the secret db.password`)
	if e, ok := errors.AsType[*Error](err); !ok || e.Key != "" || e.Source != SourceFile || e.Origin != path+":1:37" {
		t.Errorf("error %#v", e)
	}
	if strings.Contains(err.Error()+logs.String(), "s3cret") || user.Load() != "app" {
		t.Errorf("secret shown or copied: %v\n%s", err, logs.String())
	}
}

// TestSecretYAMLAliases checks that an alias cannot copy a secret through
// an anchor on its value, inside it or around it. Anchors themselves, and
// aliases to other anchors, are allowed.
func TestSecretYAMLAliases(t *testing.T) {
	t.Parallel()
	type db struct {
		Password string
		Host     string
	}
	for _, tt := range []struct {
		name, file, want string
	}{
		{"inside a secret list", "api:\n  keys: [&k s3cret]\nname: *k\n", `:3:7: the alias "*k" copies the secret api.keys`},
		{"inside a secret struct", "db: {password: &p s3cret, host: h}\nname: *p\n", `:2:7: the alias "*p" copies the secret db`},
		{"around a secret", "api: &a\n  token: s3cret\n  keys: [x]\nlimits: *a\n", `:4:9: the alias "*a" copies the secret api.keys`},
		{"around, as a key", "api:\n  &t token: s3cret\nother: {*t : 1}\n", ""},
		{"secret key anchor", "api: {keys: [&k s3cret]}\nlimits: {x: *k}\n", `:2:13: the alias "*k" copies the secret api.keys`},
		{"anchor only", "api: {token: &t s3cret, keys: [a]}\nname: n\n", ""},
		{"other anchor", "name: &n app\napi: {token: *n}\n", ""},
		{"later anchor of the same name", "api: {token: &x s3cret}\nname: &x app\nother: {y: *x}\n", ""},
		{"long alias name", "api: {token: &" + strings.Repeat("n", 300) + " s3cret}\nname: *" + strings.Repeat("n", 300) + "\n", `copies the secret api.token`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := writeFile(t, tt.file)
			s := New(WithFiles(path), WithUnknownKeys(IgnoreUnknownKeys), WithLogger(discard))
			s.Define("api.token", "", "", Secret())
			s.Define("api.keys", []string{}, "", Secret())
			s.Define("db", db{}, "", Secret())
			s.Define("name", "", "")
			s.Define("limits", map[string]string{}, "")
			err := s.Init(t.Context())
			if tt.want == "" {
				if err != nil && strings.Contains(err.Error(), "alias") {
					t.Fatalf("Init: %v", err)
				}
				return
			}
			wantError(t, err, tt.want)
			if strings.Contains(err.Error(), "s3cret") || len(err.Error()) > 300 {
				t.Errorf("error %q", err)
			}
		})
	}
}

// TestSecretChecks checks that the errors of a failed check of a secret var,
// from a file, the environment or an override, and its printed forms and
// logs never show the value.
func TestSecretChecks(t *testing.T) {
	// Not parallel: t.Setenv.
	var logs bytes.Buffer
	t.Setenv("P_PIN", "123456")
	path := writeFile(t, "pin: 123456\n")
	newSet := func() (*Set, *Var[int]) {
		s := New(WithFiles(path), WithEnvPrefix("P"), WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
		return s, s.Define("pin", 1000, "", Secret(), Between(1000, 9999), Dynamic())
	}
	s, _ := newSet()
	var errs []error
	errs = append(errs, s.Init(t.Context()))
	t.Setenv("P_PIN", "")
	s, pin := newSet()
	errs = append(errs, s.Init(t.Context()))
	errs = append(errs, patch(s, "pin", "123456", ""), pin.Override(t.Context(), 123456, ""))
	for _, err := range errs {
		if err == nil || strings.Contains(withoutPath(err.Error(), path), "123456") || !strings.Contains(err.Error(), "invalid value for pin (redacted)") {
			t.Errorf("error %v", err)
		}
	}
	pin.Override(t.Context(), 4242, "")
	for _, got := range []string{fmt.Sprint(pin), fmt.Sprintf("%v %+v %s %#v", pin, pin, pin, pin), logs.String()} {
		if got = withoutPath(got, path); strings.Contains(got, "4242") || strings.Contains(got, "123456") {
			t.Errorf("secret shown: %s", got)
		}
	}
	if got, want := fmt.Sprintf("%#v", pin), `midflight.Var[int]{"pin": [redacted]}`; got != want {
		t.Errorf("%%#v = %s, want %s", got, want)
	}
}

// TestSecretPanics checks that a panic in code given the value of a secret
// var, or in a Set check that read one, shows neither the value nor the
// stack in errors and logs.
func TestSecretPanics(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	s := New(WithLogger(textLogger(&logs, false)))
	leak := func(v string) error {
		if strings.HasPrefix(v, "s3cret-") {
			panic("bad " + v)
		}
		return nil
	}
	token := s.Define("token", "", "", Secret(), Dynamic(), Check(leak))
	key := s.Define("key", "", "", Secret(), Dynamic())
	s.Check(func(snap *Snapshot) error { return leak(key.In(snap)) })
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	token.Observe(context.Background(), func(c Change[string]) {
		if c.Value != "" {
			panic("bad " + c.Value)
		}
	})
	for _, tt := range []struct {
		err  error
		want string
	}{
		{token.Override(t.Context(), "s3cret-1", "admin"), "midflight: token: panic: (redacted, as token is secret)"},
		{patch(s, "token", "s3cret-2", "admin"), "midflight: token: panic: (redacted, as token is secret)"},
		{key.Override(t.Context(), "s3cret-3", "admin"), `midflight: panic: (redacted, as the check read the secret key) (read key from override "admin")`},
	} {
		if tt.err == nil || tt.err.Error() != tt.want {
			t.Errorf("error %v, want %s", tt.err, tt.want)
		}
		if p, ok := errors.AsType[*PanicError](tt.err); !ok || p.Stack != nil {
			t.Errorf("panic %+v, want one without a stack", p)
		}
	}
	if err := token.Override(t.Context(), "s3cret", "admin"); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	want := `level=ERROR msg="midflight: observer panicked, values applied" key=token origin=admin err="midflight: admin: token: panic: (redacted, as token is secret)"` + "\n"
	if got := logs.String(); !strings.HasSuffix(got, want) || strings.Contains(got, "s3cret") {
		t.Errorf("logs:\n%s\nwant:\n%s", got, want)
	}
}

// TestSecretOverrideOps checks that the operations of Set.OnOverride and
// Set.Overrides carry the values of secret vars and Redacted values, so a
// peer can replay them. Nothing else shows them: not the logs (at trace
// level too), Info, All or the flags, nor the panic of an OnOverride
// function given them. That panic is redacted even when the call also holds
// operations of vars that are not secret.
func TestSecretOverrideOps(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	flags := newFlags()
	s := New(WithLogger(textLogger(&logs, true)), WithFlags(flags))
	n := s.Define("n", 0, "", Dynamic())
	token := s.Define("token", "", "", Secret(), Dynamic())
	s.Define("pass", Redact(""), "", Dynamic())
	if err := flags.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var calls opCalls
	s.OnOverride(context.Background(), calls.record)
	s.OnOverride(context.Background(), func(_ string, ops []OverrideOp) { panic(fmt.Sprintf("bad %+v", ops)) })
	if err := s.Update(t.Context(), "admin", func(tx *Tx) error {
		tx.Override(n, 1)
		tx.Override(token, "s3cret-1")
		tx.Patch("pass", "s3cret-2")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	calls.want(t, opCall{"admin", []OverrideOp{replace("n", "1"), replace("token", "s3cret-1"), replace("pass", "s3cret-2")}})
	if got, want := s.Overrides(), []OverrideOp{replace("n", "1"), replace("pass", "s3cret-2"), replace("token", "s3cret-1")}; !slices.Equal(got, want) {
		t.Errorf("Overrides() = %+v, want %+v", got, want)
	}
	const want = `level=ERROR msg="midflight: OnOverride function panicked, override applied" origin=admin err="midflight: admin: panic: (redacted, as token is secret)"`
	if got := logs.String(); !strings.Contains(got, want) || strings.Contains(got, "s3cret") {
		t.Errorf("logs:\n%s\nwant:\n%s", got, want)
	}
	for info := range s.All() {
		if strings.Contains(fmt.Sprintf("%+v", info), "s3cret") {
			t.Errorf("Info shows the secret: %+v", info)
		}
	}
	for _, name := range []string{"token", "pass"} {
		if got := flags.Lookup(name).Value.String(); strings.Contains(got, "s3cret") {
			t.Errorf("flag -%s shows the secret: %s", name, got)
		}
	}
}

// TestSecretMerged checks that errors do not show the value of a secret
// struct var whose environment and flag values are merged again onto a new
// file value. It covers a failed check and a check that panics.
func TestSecretMerged(t *testing.T) {
	// Not parallel: t.Setenv.
	t.Setenv("SM_DB", "{port: 3}")
	var logs syncBuffer
	path := writeFile(t, "db: {host: s3cret-ok}\nfl: {host: s3cret-ok}\n")
	flags := newFlags()
	s := New(WithFiles(path), WithEnvPrefix("SM"), WithFlags(flags), WithLogger(textLogger(&logs, true)))
	check := Check(func(c mergeCfg) error {
		switch {
		case c.Host == "s3cret-panic" && c.Port != 0:
			panic("bad " + c.Host)
		case c.Host == "s3cret-bad" && c.Port != 0:
			return fmt.Errorf("bad host %s", c.Host)
		}
		return nil
	})
	s.Define("db", mergeCfg{}, "", Secret(), Dynamic(), check)
	s.Define("fl", mergeCfg{}, "", Secret(), Dynamic(), check)
	if err := flags.Parse([]string{"-fl={port: 2}"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ file, want string }{
		{"db: {host: s3cret-bad}\nfl: {host: s3cret-ok}\n", "midflight: $SM_DB: db: invalid value for db (redacted)"},
		{"db: {host: s3cret-ok}\nfl: {host: s3cret-bad}\n", "midflight: -fl: fl: invalid value for fl (redacted)"},
		{"db: {host: s3cret-panic}\nfl: {host: s3cret-ok}\n", "midflight: $SM_DB: db: panic: (redacted, as db is secret)"},
		{"db: {host: s3cret-ok}\nfl: {host: s3cret-panic}\n", "midflight: -fl: fl: panic: (redacted, as fl is secret)"},
	} {
		replaceFile(t, path, tt.file)
		err := s.Reload(t.Context())
		if err == nil || err.Error() != tt.want {
			t.Errorf("error %v, want %s", err, tt.want)
		}
	}
	if got := logs.String(); strings.Contains(got, "s3cret") {
		t.Errorf("secret shown in the logs:\n%s", got)
	}
}

// TestSecret checks that a secret var's value stays out of errors, Info,
// String and logs, while Load returns it.
func TestSecret(t *testing.T) {
	// Not parallel: t.Setenv.
	var logs bytes.Buffer
	t.Setenv("TEST_TOKEN", "s3cret-env")
	t.Setenv("TEST_PIN", "s3cret-pin")
	newSet := func(opts ...Option) (*Set, *Var[string]) {
		s := New(append(opts, WithEnvPrefix("TEST"), WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))...)
		token := s.Define("token", "", "", Secret(), Dynamic())
		s.Define("pin", 0, "", Secret(), Dynamic())
		return s, token
	}
	s, _ := newSet()
	err := s.Init(t.Context())
	wantError(t, err, "midflight: $TEST_PIN: pin: invalid value for pin (redacted)")
	path := writeFile(t, "pin: s3cret-file\n")
	s, _ = newSet(WithFiles(path))
	err = s.Init(t.Context())
	wantError(t, err, "midflight: "+path+":1:6: pin: invalid value for pin (redacted)")
	if strings.Contains(err.Error(), "s3cret") {
		t.Errorf("error shows the secret: %v", err)
	}
	t.Setenv("TEST_PIN", "")
	s, token := newSet()
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := token.Load(); got != "s3cret-env" {
		t.Errorf("token = %q", got)
	}
	if got := fmt.Sprint(token); got != "[redacted]" {
		t.Errorf("Sprint = %q", got)
	}
	if info := infoOf(s, "token"); info.Value != nil || !info.Secret || info.Source != SourceEnv {
		t.Errorf("info = %+v", info)
	}
	if info := token.Info(); info.Value != nil || !info.Secret {
		t.Errorf("Var.Info = %+v", info)
	}
	slog.New(slog.NewTextHandler(&logs, nil)).Info("logged", "token", token)
	if strings.Contains(logs.String(), "s3cret") || !strings.Contains(logs.String(), "token=[redacted]") {
		t.Errorf("logs show the secret or no change:\n%s", logs.String())
	}
}
