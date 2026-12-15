// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
)

// TestSetCheckSecretRead checks which reads of a secret redact the error of
// a Set check: reads through In on its Snapshot. Reads by other goroutines
// while the check runs do not redact it, and neither does a check that
// read the secret and passed.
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

// TestSecretCheckReasons checks that the error of each check of the package
// on a secret var gives its reason without the value, and that the error of
// a check of the program, which may show the value, is replaced.
func TestSecretCheckReasons(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	vars := map[string]*Var[int]{
		"between":  s.Define("between", 1000, "", Secret(), Between(1000, 9999), Dynamic()),
		"min":      s.Define("min", 1000, "", Secret(), Min(1000), Dynamic()),
		"max":      s.Define("max", 1000, "", Secret(), Max(9999), Dynamic()),
		"oneof":    s.Define("oneof", 1000, "", Secret(), OneOf(1000, 2000), Dynamic()),
		"positive": s.Define("positive", 1000, "", Secret(), Positive(), Dynamic()),
		"nonneg":   s.Define("nonneg", 1000, "", Secret(), NonNegative(), Dynamic()),
		"orzero":   s.Define("orzero", 1000, "", Secret(), OrZero(Min(1000)), Dynamic()),
		"custom": s.Define("custom", 1000, "", Secret(), Dynamic(), Check(func(v int) error {
			if v < 0 {
				return fmt.Errorf("%d is not a code", v)
			}
			return nil
		})),
	}
	key := s.Define("key", "k", "", Secret(), NotEmpty(), Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	for name, reason := range map[string]string{
		"between":  "must be between 1000 and 9999",
		"min":      "must be at least 1000",
		"max":      "must be at most 9999",
		"oneof":    "must be one of 1000, 2000",
		"positive": "must be positive",
		"nonneg":   "must not be negative",
		"orzero":   "must be at least 1000",
		"custom":   "invalid value (redacted)",
	} {
		value := -123456
		if name == "max" {
			value = 123456
		}
		err := vars[name].Override(t.Context(), value, "admin")
		if got, want := fmt.Sprint(err), "midflight: "+name+": "+reason; got != want {
			t.Errorf("%s: error %q, want %q", name, got, want)
		}
	}
	err := key.Override(t.Context(), "", "admin")
	if got, want := fmt.Sprint(err), "midflight: key: must not be empty"; got != want {
		t.Errorf("key: error %q, want %q", got, want)
	}
}

// TestSecretChecks checks that the errors of a failed check of a secret var,
// from a file, the environment or an override, and its printed forms and
// logs never show the value. The var itself logs as [redacted]. Between,
// a check of the package, keeps its reason, which shows no value.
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
		if err == nil || strings.Contains(withoutPath(err.Error(), path), "123456") || !strings.Contains(err.Error(), "pin: must be between 1000 and 9999") {
			t.Errorf("error %v", err)
		}
	}
	pin.Override(t.Context(), 4242, "")
	slog.New(slog.NewTextHandler(&logs, nil)).Info("logged", "pin", pin)
	for _, got := range []string{fmt.Sprint(pin), fmt.Sprintf("%v %+v %s %#v", pin, pin, pin, pin), logs.String()} {
		if got = withoutPath(got, path); strings.Contains(got, "4242") || strings.Contains(got, "123456") {
			t.Errorf("secret shown: %s", got)
		}
	}
	if got, want := fmt.Sprintf("%#v", pin), `midflight.Var[int]{"pin": [redacted]}`; got != want {
		t.Errorf("%%#v = %s, want %s", got, want)
	}
	if got := logs.String(); !strings.Contains(got, "msg=logged pin=[redacted]\n") {
		t.Errorf("logs:\n%s\nwant the var logged as pin=[redacted]", got)
	}
}

// TestSecretPanics checks that the panic of an observer given the value
// of a secret var, which the delivery goroutine recovers, shows neither
// the value nor the stack in the logs.
func TestSecretPanics(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	s := New(WithLogger(textLogger(&logs, false)))
	token := s.Define("token", "", "", Secret(), Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	token.Observe(context.Background(), func(c Change[string]) {
		if c.Value != "" {
			panic("bad " + c.Value)
		}
	})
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
// file value, when a check fails.
func TestSecretMerged(t *testing.T) {
	// Not parallel: t.Setenv.
	t.Setenv("SM_DB", "{port: 3}")
	var logs syncBuffer
	path := writeFile(t, "db: {host: s3cret-ok}\nfl: {host: s3cret-ok}\n")
	flags := newFlags()
	s := New(WithFiles(path), WithEnvPrefix("SM"), WithFlags(flags), WithLogger(textLogger(&logs, true)))
	check := Check(func(c mergeCfg) error {
		if c.Host == "s3cret-bad" && c.Port != 0 {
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
		{"db: {host: s3cret-bad}\nfl: {host: s3cret-ok}\n", "midflight: $SM_DB: db: invalid value (redacted)"},
		{"db: {host: s3cret-ok}\nfl: {host: s3cret-bad}\n", "midflight: -fl: fl: invalid value (redacted)"},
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
