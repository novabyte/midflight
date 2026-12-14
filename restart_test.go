// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"errors"
	"flag"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestPendingRestartChecked checks that a reload fails and changes nothing
// when the values that a restart would apply fail a Set check, and that
// Status lists the vars waiting for a restart.
func TestPendingRestartChecked(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	path := writeFile(t, "lifetime: 8h\nidle: 1h\nlevel: 1\n")
	s := New(WithFiles(path), WithLogger(textLogger(&logs, true)))
	lifetime := s.Define("lifetime", time.Hour, "")
	idle := s.Define("idle", time.Minute, "")
	level := s.Define("level", 0, "", Dynamic())
	s.Check(func(snap *Snapshot) error {
		if idle.In(snap) > lifetime.In(snap) {
			return errors.New("idle exceeds lifetime")
		}
		return nil
	})
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	replaceFile(t, path, "lifetime: 8h\nidle: 9h\nlevel: 2\n")
	err := s.Reload(t.Context())
	wantError(t, err, `midflight: after a restart: idle exceeds lifetime (read idle from file `+strconv.Quote(path+":2:7")+`, lifetime from file `+strconv.Quote(path+":1:11")+`)`)
	wantValue(t, level, 1, SourceFile) // all or nothing
	if st := s.Status(); st.OK() || len(st.RestartRequired) != 0 {
		t.Errorf("status %+v", st)
	}

	replaceFile(t, path, "lifetime: 10h\nidle: 9h\nlevel: 3\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, level, 3, SourceFile)
	wantValue(t, idle, time.Hour, SourceFile)
	if st := s.Status(); !st.OK() || !slices.Equal(st.RestartRequired, []string{"idle", "lifetime"}) {
		t.Errorf("status %+v", st)
	}

	// Back to the running values: the pending restart is cleared.
	replaceFile(t, path, "lifetime: 8h\nidle: 1h\nlevel: 3\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	if st := s.Status(); len(st.RestartRequired) != 0 {
		t.Errorf("status %+v", st)
	}
	for _, want := range []string{
		`level=WARN msg="midflight: value changed, restart required" key=idle value=9h0m0s`,
		`level=DEBUG-4 msg="midflight: restart no longer required" key=idle source=file`,
		`level=DEBUG-4 msg="midflight: sources read again after a failure" trigger=reload`,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("no record %s in:\n%s", want, logs.String())
		}
	}
}

// TestRestartCheckOverrides checks which overrides the check of the values
// that a restart would apply includes: those made before Init, which a
// restart makes again, and not those made after Init, which a restart
// loses. A change of the files is checked on both the running values and
// those of a restart; an override or its clearing only on the running
// values.
func TestRestartCheckOverrides(t *testing.T) {
	t.Parallel()
	// setup returns a Set with the Dynamic var min, the var max (Dynamic
	// unless restartOnly) and a check that min does not exceed max.
	setup := func(t *testing.T, path string, restartOnly bool) (*Set, *Var[int], *Var[int]) {
		t.Helper()
		flags := newFlags()
		s := New(WithFiles(path), WithFlags(flags), WithLogger(discard))
		lo := s.Define("min", 1, "", Dynamic())
		var hi *Var[int]
		if restartOnly {
			hi = s.Define("max", 100, "")
		} else {
			hi = s.Define("max", 100, "", Dynamic())
		}
		s.Check(func(snap *Snapshot) error {
			if lo.In(snap) > hi.In(snap) {
				return errors.New("min exceeds max")
			}
			return nil
		})
		if err := flags.Parse(nil); err != nil {
			t.Fatal(err)
		}
		return s, lo, hi
	}

	t.Run("runtime override", func(t *testing.T) {
		t.Parallel()
		path := writeFile(t, "min: 10\nmax: 50\n")
		s, lo, hi := setup(t, path, false)
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := lo.Override(t.Context(), 20, "admin"); err != nil {
			t.Fatal(err)
		}
		// The running values (min 20, max 50) pass. Those of a restart,
		// which loses the override, do not.
		replaceFile(t, path, "min: 80\nmax: 50\n")
		wantError(t, s.Reload(t.Context()), `midflight: after a restart: min exceeds max (read min from file `+strconv.Quote(path+":1:6")+`, max from file `+strconv.Quote(path+":2:6")+`)`)
		wantValue(t, lo, 20, SourceOverride)
		wantValue(t, hi, 50, SourceFile)

		if err := lo.ClearOverride(t.Context(), "admin"); err != nil {
			t.Fatal(err)
		}
		wantValue(t, lo, 10, SourceFile)
		wantError(t, s.Reload(t.Context()), `midflight: min exceeds max (read min from file `+strconv.Quote(path+":1:6"))
		wantValue(t, lo, 10, SourceFile)

		replaceFile(t, path, "min: 30\nmax: 50\n")
		if err := s.Reload(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantValue(t, lo, 30, SourceFile)
	})

	t.Run("override checked on running values", func(t *testing.T) {
		t.Parallel()
		path := writeFile(t, "min: 10\nmax: 50\n")
		s, lo, hi := setup(t, path, true)
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		replaceFile(t, path, "min: 10\nmax: 30\n")
		if err := s.Reload(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantValue(t, hi, 50, SourceFile) // 30 is pending
		// A restart loses the override, so its values (min 10, max 30) do
		// not depend on it. Only the running ones (min 40, max 50) are
		// checked.
		if err := lo.Override(t.Context(), 40, "admin"); err != nil {
			t.Fatal(err)
		}
		wantValue(t, lo, 40, SourceOverride)
		wantError(t, lo.Override(t.Context(), 60, "admin"), `midflight: min exceeds max (read min from override "admin"`)
		wantValue(t, lo, 40, SourceOverride)
		if err := s.Reload(t.Context()); err != nil {
			t.Fatal(err)
		}
		if st := s.Status(); !st.OK() || !slices.Equal(st.RestartRequired, []string{"max"}) {
			t.Errorf("status %+v", st)
		}
	})

	t.Run("startup override", func(t *testing.T) {
		t.Parallel()
		path := writeFile(t, "min: 10\nmax: 50\n")
		s, lo, _ := setup(t, path, false)
		if err := lo.Override(t.Context(), 20, "deploy"); err != nil {
			t.Fatal(err)
		}
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		// The program makes the override again before the next Init, so a
		// restart keeps it even after it is cleared.
		if err := lo.ClearOverride(t.Context(), "admin"); err != nil {
			t.Fatal(err)
		}
		wantValue(t, lo, 10, SourceFile)
		replaceFile(t, path, "min: 10\nmax: 15\n")
		wantError(t, s.Reload(t.Context()), `midflight: after a restart: min exceeds max (read min from override "deploy", max from file `+strconv.Quote(path+":2:6")+`)`)
		wantValue(t, lo, 10, SourceFile)

		replaceFile(t, path, "min: 10\nmax: 25\n")
		if err := s.Reload(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := lo.Override(t.Context(), 20, "deploy"); err != nil {
			t.Fatal(err)
		}
		wantValue(t, lo, 20, SourceOverride)
	})
}

// TestRestartOnly checks that a restart-only var keeps the value of the
// first successful read: reloads keep it and report a required restart, and
// overrides are refused.
func TestRestartOnly(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	var r recorder
	flags := newFlags()
	path := writeFile(t, "port: 8080\nlimit: 1\n")
	s := New(WithFiles(path), WithFlags(flags), WithLogger(textLogger(&logs, false)), WithMetricsHooks(r.metrics()))
	port := s.Define("port", 80, "")
	limit := s.Define("limit", 0, "", Dynamic())
	if err := flags.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	calls := 0
	port.Observe(context.Background(), func(Change[int]) { calls++ })
	replaceFile(t, path, "port: 9090\nlimit: 2\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, port, 8080, SourceFile)
	wantValue(t, limit, 2, SourceFile)
	if info := port.Info(); info.Dynamic || !info.RestartRequired {
		t.Errorf("info %+v", info)
	}
	if err := s.Reload(t.Context()); err != nil { // same pending value: logged once
		t.Fatal(err)
	}
	syncSet(t, s)
	want := `level=WARN msg="midflight: value changed, restart required" key=port value=9090 source=file origin=` + path + ":1:7\n"
	if got := strings.Count(logs.String(), "restart required"); got != 1 || !strings.Contains(logs.String(), want) {
		t.Errorf("logs:\n%s", logs.String())
	}
	wantError(t, port.Override(t.Context(), 1, "admin"), "midflight: port: restart-only: its value changes only on restart (see midflight.Dynamic)")
	if err := clearKey(s, "port", "admin"); err != nil { // no override: nothing to refuse
		t.Errorf("ClearOverride without an override: %v", err)
	}
	wantError(t, flags.Set("port", "1"), "midflight: -port: flags are read once, by Init")
	replaceFile(t, path, "port: 8080\nlimit: 2\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	if info := port.Info(); info.RestartRequired || calls != 1 {
		t.Errorf("after reverting: info %+v, %d calls", info, calls)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if want := []string{"port/override/restart_only"}; !slices.Equal(r.rejected, want) {
		t.Errorf("rejected %q, want %q", r.rejected, want)
	}
}

// TestRestartOnlyBeforeRead checks that after a failed Init a restart-only
// var keeps its default, and its flags and overrides are still staged. The
// first successful read of the sources fixes the value they give.
func TestRestartOnlyBeforeRead(t *testing.T) {
	t.Parallel()
	flags := newFlags()
	path := writeFile(t, "port: x\n")
	s := New(WithFiles(path), WithFlags(flags), WithLogger(discard))
	port := s.Define("port", 80, "")
	host := s.Define("host", "a", "")
	if err := flags.Parse([]string{"-port=81"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err == nil {
		t.Fatal("bad file loaded")
	}
	wantValue(t, port, 80, SourceDefault)
	if err := flags.Set("port", "82"); err != nil {
		t.Fatalf("flag after a failed Init: %v", err)
	}
	if err := host.Override(t.Context(), "b", "deploy"); err != nil {
		t.Fatalf("override after a failed Init: %v", err)
	}
	wantValue(t, port, 80, SourceDefault)
	wantValue(t, host, "a", SourceDefault)
	replaceFile(t, path, "port: 8080\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, port, 82, SourceFlag) // the flag wins, and is now fixed
	wantValue(t, host, "b", SourceOverride)
	wantError(t, flags.Set("port", "83"), "midflight: -port: flags are read once, by Init")
	wantError(t, host.Override(t.Context(), "c", "admin"), "restart-only")
}

// TestRestartOnlyRefusedFirst checks that a change to a restart-only var is
// refused as restart-only whatever its value, before it is parsed or
// checked, with an error that wraps ErrRestartOnly and the reason
// restart_only.
func TestRestartOnlyRefusedFirst(t *testing.T) {
	t.Parallel()
	var r recorder
	flags := newFlags()
	s := New(WithFlags(flags), WithLogger(discard), WithMetricsHooks(r.metrics()))
	port := s.Define("port", 80, "", Between(1, 1000))
	if err := flags.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name   string
		err    error
		src    Source
		origin string
	}{
		{"Var.Override, invalid value", port.Override(t.Context(), 5000, "admin"), SourceOverride, "admin"},
		{"Tx.Patch, invalid text", patch(s, "port", "x", "http"), SourceOverride, "http"},
		{"Tx.Patch, invalid value", patch(s, "port", "5000", "http"), SourceOverride, "http"},
	} {
		e, ok := errors.AsType[*Error](tt.err)
		if !ok || !errors.Is(tt.err, ErrRestartOnly) || e.Key != "port" || e.Source != tt.src || e.Origin != tt.origin {
			t.Errorf("%s: %#v", tt.name, tt.err)
		}
		if ok && !strings.HasPrefix(e.Error(), "midflight: port: restart-only: ") {
			t.Errorf("%s: %q", tt.name, e)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	want := []string{"port/override/restart_only", "port/override/restart_only", "port/override/restart_only"}
	if !slices.Equal(r.rejected, want) {
		t.Errorf("rejected %q, want %q", r.rejected, want)
	}
	wantValue(t, port, 80, SourceDefault)
}

// TestRestartOnlyNoOpClear checks that clearing the override of a
// restart-only var that has none succeeds without a change or a rejection.
// Clearing one set before the sources were read is refused.
func TestRestartOnlyNoOpClear(t *testing.T) {
	t.Parallel()
	var r recorder
	s := New(WithLogger(discard), WithMetricsHooks(r.metrics()))
	port := s.Define("port", 80, "")
	host := s.Define("host", "a", "")
	if err := host.Override(t.Context(), "b", "deploy"); err != nil {
		t.Fatal(err)
	}
	if err := host.ClearOverride(t.Context(), "deploy"); err != nil { // before Init: allowed
		t.Fatal(err)
	}
	if err := host.Override(t.Context(), "c", "deploy"); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	calls := 0
	port.Observe(context.Background(), func(Change[int]) { calls++ })
	if err := port.ClearOverride(t.Context(), "admin"); err != nil {
		t.Errorf("Var.ClearOverride: %v", err)
	}
	if err := clearKey(s, "port", "admin"); err != nil {
		t.Errorf("Tx.ClearOverride: %v", err)
	}
	wantError(t, clearKey(s, "host", "admin"), "midflight: host: restart-only: ")
	wantValue(t, host, "c", SourceOverride)
	syncSet(t, s)
	r.mu.Lock()
	defer r.mu.Unlock()
	if want := []string{"host/override/restart_only"}; !slices.Equal(r.rejected, want) || calls != 1 {
		t.Errorf("rejected %q, want %q; %d calls", r.rejected, want, calls)
	}
}

// TestRestartOnlyInitRace checks a change that passes the early refusal
// (Set.refused, before parsing) while an Init runs. The state it is applied
// to decides its fate:
//   - for a restart-only var, once the Init read the sources, the change is
//     refused, changes nothing and is reported as restart_only (a flag is
//     refused as set after Init, without a metric);
//   - for a Dynamic var, it is applied and logged as a change after Init,
//     not held for Init.
func TestRestartOnlyInitRace(t *testing.T) {
	t.Parallel()
	// initOnUpdate returns the hook Option for New, and loadFirst. After
	// loadFirst, the next update of *s runs Init once its change has passed
	// the early refusal, as a concurrent Init would (see withBeforeUpdate). The test goroutine
	// makes the updates of the Set.
	initOnUpdate := func(t *testing.T, s **Set) (hook Option, loadFirst func()) {
		armed := false
		hook = withBeforeUpdate(func() {
			if !armed {
				return
			}
			armed = false
			if err := (*s).Init(t.Context()); err != nil {
				t.Error(err)
			}
		})
		return hook, func() { armed = true }
	}
	for _, tt := range []struct {
		name   string
		early  bool // an override set before Init
		change func(s *Set, flags *flag.FlagSet, port *Var[int]) error
		value  int
		src    Source
		reject string // the metric, empty if the change is not refused as restart-only
	}{
		{"Var.Override", false, func(s *Set, flags *flag.FlagSet, port *Var[int]) error {
			return port.Override(context.Background(), 81, "admin")
		},
			80, SourceDefault, "port/override/restart_only"},
		{"flag", false, func(s *Set, flags *flag.FlagSet, port *Var[int]) error { return flags.Set("port", "81") },
			80, SourceDefault, ""},
		{"Var.ClearOverride", true, func(s *Set, flags *flag.FlagSet, port *Var[int]) error {
			return port.ClearOverride(context.Background(), "admin")
		},
			79, SourceOverride, "port/override/restart_only"},
		{"no-op clear", false, func(s *Set, flags *flag.FlagSet, port *Var[int]) error {
			return port.ClearOverride(context.Background(), "admin")
		},
			80, SourceDefault, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var r recorder
			flags := newFlags()
			var s *Set
			hook, loadFirst := initOnUpdate(t, &s)
			s = New(WithFlags(flags), WithLogger(discard), WithMetricsHooks(r.metrics()), hook)
			port := s.Define("port", 80, "")
			if err := flags.Parse(nil); err != nil {
				t.Fatal(err)
			}
			if tt.early {
				if err := port.Override(t.Context(), 79, "deploy"); err != nil {
					t.Fatal(err)
				}
			}
			loadFirst()
			err := tt.change(s, flags, port)
			e, ok := errors.AsType[*Error](err)
			switch {
			case tt.name == "flag":
				wantError(t, err, "midflight: -port: flags are read once, by Init")
			case tt.reject == "":
				if err != nil {
					t.Errorf("change: %v", err)
				}
			case !ok || !errors.Is(err, ErrRestartOnly) || e.Key != "port" ||
				!strings.HasPrefix(e.Error(), "midflight: port: restart-only: "):
				t.Errorf("change: got %#v, want ErrRestartOnly", err)
			}
			wantValue(t, port, tt.value, tt.src)
			if st := s.Status(); !st.Loaded || len(st.RestartRequired) != 0 {
				t.Errorf("status %+v", st)
			}
			if !tt.early { // no override left behind to clear
				if err := port.ClearOverride(t.Context(), "admin"); err != nil {
					t.Errorf("ClearOverride: %v", err)
				}
			}
			var want []string
			if tt.reject != "" {
				want = []string{tt.reject}
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			if !slices.Equal(r.rejected, want) {
				t.Errorf("rejected %q, want %q", r.rejected, want)
			}
		})
	}

	t.Run("dynamic", func(t *testing.T) {
		t.Parallel()
		var logs syncBuffer
		var s *Set
		hook, loadFirst := initOnUpdate(t, &s)
		s = New(WithLogger(textLogger(&logs, false)), hook)
		limit := s.Define("limit", 1, "", Dynamic())
		loadFirst()
		if err := limit.Override(t.Context(), 2, "admin"); err != nil {
			t.Fatal(err)
		}
		syncSet(t, s)
		wantValue(t, limit, 2, SourceOverride)
		want := `level=INFO msg="midflight: value changed" key=limit value=2 source=override origin=admin`
		if !strings.Contains(logs.String(), want) {
			t.Errorf("no record %s in:\n%s", want, logs.String())
		}
	})
}

// TestRestartOnlyMerged checks that the pending value of a restart-only
// struct var is the one its sources build together (a flag on the files),
// and that the check of the values a restart would apply sees it.
func TestRestartOnlyMerged(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	path := writeFile(t, "db: {host: a, port: 1}\n")
	flags := newFlags()
	s := New(WithFiles(path), WithFlags(flags), WithLogger(textLogger(&logs, false)))
	db := s.Define("db", mergeCfg{}, "")
	s.Check(func(snap *Snapshot) error {
		if c := db.In(snap); c.Host == "bad" && c.Port == 3 {
			return errors.New("bad host on port 3")
		}
		return nil
	})
	if err := flags.Parse([]string{"-db={port: 3}"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	running := mergeCfg{Host: "a", Port: 3}
	replaceFile(t, path, "db: {host: b, port: 2}\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	if got, info := db.Load(), db.Info(); !reflect.DeepEqual(got, running) || !info.RestartRequired || info.Source != SourceFlag {
		t.Errorf("db = %+v, %+v; want the running value, with a restart required", got, info)
	}
	if want := `msg="midflight: value changed, restart required" key=db value="{host: b, port: 3,`; !strings.Contains(logs.String(), want) {
		t.Errorf("no record %s in:\n%s", want, logs.String())
	}
	if st := s.Status(); !slices.Equal(st.RestartRequired, []string{"db"}) {
		t.Errorf("status %+v", st)
	}
	// The flag gives the port that the check refuses with this host.
	replaceFile(t, path, "db: {host: bad, port: 2}\n")
	wantError(t, s.Reload(t.Context()), "midflight: after a restart: bad host on port 3")
	// The files give the running value again, with the flag.
	replaceFile(t, path, "db: {host: a, port: 2}\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if info := db.Info(); info.RestartRequired {
		t.Errorf("db %+v, want no restart required", info)
	}
}
