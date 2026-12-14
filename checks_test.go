// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// TestChecks checks the checks that the package provides.
func TestChecks(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	pos := s.Define("pos", time.Second, "", Positive(), Dynamic())
	nonNeg := s.Define("nonneg", 0, "", NonNegative(), Dynamic())
	lo := s.Define("lo", 5.0, "", Min(1.0), Dynamic())
	hi := s.Define("hi", uint(5), "", Max(uint(10)), Dynamic())
	name := s.Define("name", "x", "", NotEmpty(), Dynamic())
	list := s.Define("list", []int{1}, "", NotEmpty(), Dynamic())
	ptr := s.Define("ptr", new("x"), "", NotEmpty(), Dynamic())
	format := s.Define("format", "json", "", OneOf("json", "text"), Dynamic())
	window := s.Define("window", time.Minute, "", OrZero(Min(time.Second)), Dynamic())
	url := s.Define("url", "", "", OrZero(Check(func(s string) error {
		if !strings.HasPrefix(s, "https://") {
			return errors.New("not https")
		}
		return nil
	})), Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		err  error
		want string
	}{
		{pos.Override(t.Context(), 0, ""), "0s is not positive"},
		{nonNeg.Override(t.Context(), -1, ""), "-1 is negative"},
		{lo.Override(t.Context(), 0.5, ""), "0.5 is less than 1"},
		{hi.Override(t.Context(), 11, ""), "11 is greater than 10"},
		{name.Override(t.Context(), "", ""), "name: must not be empty"},
		{list.Override(t.Context(), nil, ""), "list: must not be empty"},
		{ptr.Override(t.Context(), nil, ""), "ptr: must not be empty"},
		{ptr.Override(t.Context(), new(""), ""), "ptr: must not be empty"},
		{format.Override(t.Context(), "xml", ""), "xml is not one of json, text"},
		{window.Override(t.Context(), time.Millisecond, ""), "1ms is less than 1s"},
		{url.Override(t.Context(), "http://x", ""), "not https"},
	} {
		wantError(t, tt.err, tt.want)
	}
	for _, err := range []error{window.Override(t.Context(), 0, ""), url.Override(t.Context(), "", ""), nonNeg.Override(t.Context(), 0, ""), format.Override(t.Context(), "text", "")} {
		if err != nil {
			t.Error(err)
		}
	}
}

// TestOrZeroNotEmpty checks that NotEmpty in OrZero accepts a nil pointer,
// slice or map but refuses an empty one. Define refuses that combination
// for a string var.
func TestOrZeroNotEmpty(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	ptr := s.Define("ptr", (*string)(nil), "", OrZero(NotEmpty()), Dynamic())
	list := s.Define("list", []string(nil), "", OrZero(NotEmpty()), Dynamic())
	env := s.Define("env", KeyValues(nil), "", OrZero(NotEmpty()), Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantError(t, ptr.Override(t.Context(), new(""), ""), "ptr: must not be empty")
	wantError(t, list.Override(t.Context(), []string{}, ""), "list: must not be empty")
	wantError(t, env.Override(t.Context(), KeyValues{}, ""), "env: must not be empty")
	for _, err := range []error{ptr.Override(t.Context(), nil, ""), list.Override(t.Context(), nil, ""), env.Override(t.Context(), nil, ""),
		ptr.Override(t.Context(), new("x"), ""), list.Override(t.Context(), []string{"x"}, ""), env.Override(t.Context(), KeyValues{"A": "1"}, "")} {
		if err != nil {
			t.Error(err)
		}
	}
}

// TestRequiredOrZero checks that Required and OrZero combine: a source must
// set the var, and may set it to the zero value. The checks in OrZero accept
// the zero value and still refuse other invalid values.
func TestRequiredOrZero(t *testing.T) {
	t.Parallel()
	https := Check(func(s string) error {
		if !strings.HasPrefix(s, "https://") {
			return errors.New("not https")
		}
		return nil
	})
	for _, tt := range []struct {
		file, want string
	}{
		{"", `midflight: url: required: set url in a file`},
		{"url: ''\n", ""},
		{"url: https://x\n", ""},
		{"url: http://x\n", "not https"},
	} {
		s := New(WithFS(fstest.MapFS{"config.yaml": {Data: []byte(tt.file)}}), WithFiles("config.yaml"), WithLogger(discard))
		s.Define("url", "", "", Required(), OrZero(https))
		err := s.Init(t.Context())
		if tt.want == "" {
			if err != nil {
				t.Errorf("file %q: %v", tt.file, err)
			}
			continue
		}
		wantError(t, err, tt.want)
		if tt.file == "" && !errors.Is(err, ErrRequired) {
			t.Errorf("file %q: %v does not wrap ErrRequired", tt.file, err)
		}
	}
}

// TestChecksNumbers checks Positive and NonNegative on every kind of number,
// including named types, and that they reject NaN.
func TestChecksNumbers(t *testing.T) {
	t.Parallel()
	type level int8
	s := New(WithLogger(discard))
	i8 := s.Define("i8", int8(1), "", Positive(), Dynamic())
	u16 := s.Define("u16", uint16(1), "", Positive(), Dynamic())
	u := s.Define("u", uint(0), "", NonNegative(), Dynamic())
	f32 := s.Define("f32", float32(1), "", Positive(), Dynamic())
	f64 := s.Define("f64", 0.0, "", NonNegative(), Dynamic())
	lvl := s.Define("level", level(0), "", NonNegative(), Dynamic())
	d := s.Define("d", time.Second, "", Positive(), Dynamic())
	idle := s.Define("idle", time.Minute, "", OrZero(Positive()), Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		err  error
		want string
	}{
		{i8.Override(t.Context(), -1, ""), "i8: -1 is not positive"},
		{i8.Override(t.Context(), 0, ""), "i8: 0 is not positive"},
		{u16.Override(t.Context(), 0, ""), "u16: 0 is not positive"},
		{f32.Override(t.Context(), -0.5, ""), "f32: -0.5 is not positive"},
		{f32.Override(t.Context(), float32(math.NaN()), ""), "f32: NaN is not positive"},
		{f64.Override(t.Context(), -1e-9, ""), "f64: -1e-09 is negative"},
		{f64.Override(t.Context(), math.NaN(), ""), "f64: NaN is negative"},
		{lvl.Override(t.Context(), -3, ""), "level: -3 is negative"},
		{d.Override(t.Context(), -time.Second, ""), "d: -1s is not positive"},
		{idle.Override(t.Context(), -time.Second, ""), "idle: -1s is not positive"},
	} {
		wantError(t, tt.err, tt.want)
	}
	for _, err := range []error{
		i8.Override(t.Context(), 127, ""), u16.Override(t.Context(), 65535, ""), u.Override(t.Context(), 0, ""), u.Override(t.Context(), math.MaxUint, ""),
		f32.Override(t.Context(), 1e-30, ""), f64.Override(t.Context(), 0, ""), lvl.Override(t.Context(), 0, ""), d.Override(t.Context(), time.Nanosecond, ""),
		idle.Override(t.Context(), 0, ""),
	} {
		if err != nil {
			t.Error(err)
		}
	}
}

// TestCheckAllocs checks that Define resolves the type of each provided
// check once, so checking a valid value allocates nothing.
func TestCheckAllocs(t *testing.T) {
	// Not parallel: AllocsPerRun counts the allocations of the whole process.
	s := New(WithLogger(discard))
	n := s.Define("n", 6, "", Positive(), NonNegative(), Between(1, 10), Min(1), Max(10), OneOf(5, 6), OrZero(Positive()))
	d := s.Define("d", time.Second, "", Positive(), OrZero(Min(time.Millisecond)))
	f := s.Define("f", 0.5, "", NonNegative(), Between(0.0, 1.0))
	u := s.Define("u", uint8(1), "", Positive())
	allocs := testing.AllocsPerRun(100, func() {
		for _, fn := range n.checks {
			_ = fn(6)
		}
		for _, fn := range d.checks {
			_ = fn(time.Hour)
		}
		for _, fn := range f.checks {
			_ = fn(0.75)
		}
		for _, fn := range u.checks {
			_ = fn(200)
		}
	})
	if allocs != 0 {
		t.Errorf("checks allocate %v times", allocs)
	}
}

// TestOptionsShared checks that options, which have no type parameter, can
// be shared by vars of different types, in Define and in Field.
func TestOptionsShared(t *testing.T) {
	t.Parallel()
	type pool struct {
		Size    int
		Timeout time.Duration
	}
	live := []VarOption{Dynamic()}
	positive := []VarOption{Positive(), Dynamic()}
	s := New(WithLogger(discard))
	n := s.Define("n", 1, "", live...)
	name := s.Define("name", "x", "", live...)
	hosts := s.Define("hosts", []string{"a"}, "", live...)
	rate := s.Define("rate", 1.5, "", positive...)
	def := pool{Size: 4, Timeout: time.Second}
	g := s.Bind("pool", &def, Field(&def.Size, "", positive...), Field(&def.Timeout, "", positive...))
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{
		n.Override(t.Context(), 2, ""), name.Override(t.Context(), "y", ""), hosts.Override(t.Context(), []string{"b"}, ""), rate.Override(t.Context(), 2.5, ""),
		g.Var(&def.Size).Override(t.Context(), 8, ""), g.Var(&def.Timeout).Override(t.Context(), time.Minute, ""),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := g.Load(); n.Load() != 2 || name.Load() != "y" || hosts.Load()[0] != "b" || rate.Load() != 2.5 || got != (pool{8, time.Minute}) {
		t.Errorf("got %v, %q, %q, %v, %+v", n.Load(), name.Load(), hosts.Load(), rate.Load(), got)
	}
	wantError(t, rate.Override(t.Context(), 0, ""), "rate: 0 is not positive")
	wantError(t, g.Var(&def.Size).Override(t.Context(), 0, ""), "pool.size: 0 is not positive")
	wantError(t, g.Var(&def.Timeout).Override(t.Context(), 0, ""), "pool.timeout: 0s is not positive")
}

// format is a named string type, for the messages of TestOptionPanics.
type format string

// TestOptionPanics checks the panics of the options, and those of Define and
// Bind for an option that does not apply to the type of the var. A panic
// suggests the code to write when there is one.
func TestOptionPanics(t *testing.T) {
	t.Parallel()
	type limits struct {
		Burst int
		Rate  float64
	}
	tests := []struct {
		name string
		f    func(s *Set)
		want string
	}{
		{"between float", func(s *Set) { s.Define("rate", 1.5, "", Between(1, 100)) },
			`midflight: Define("rate"): Between(int) given to a var of type float64; write Between(1.0, 100.0)`},
		{"between float32", func(s *Set) { s.Define("rate", float32(0.5), "", Between(0.1, 2)) },
			`midflight: Define("rate"): Between(float64) given to a var of type float32; write Between[float32](0.1, 2.0)`},
		{"between int", func(s *Set) { s.Define("n", 2, "", Between(1.0, 10.0)) },
			`midflight: Define("n"): Between(float64) given to a var of type int; write Between(1, 10)`},
		{"between int fraction", func(s *Set) { s.Define("n", 2, "", Between(0.5, 10.0)) },
			`midflight: Define("n"): Between(float64) given to a var of type int; give values of type int`},
		{"min uint", func(s *Set) { s.Define("n", uint(1), "", Min(0)) },
			`midflight: Define("n"): Min(int) given to a var of type uint; write Min[uint](0)`},
		{"max uint negative", func(s *Set) { s.Define("n", uint(1), "", Max(-1)) },
			`midflight: Define("n"): Max(int) given to a var of type uint; give values of type uint`},
		{"max int8 overflow", func(s *Set) { s.Define("n", int8(1), "", Max(300)) },
			`midflight: Define("n"): Max(int) given to a var of type int8; give values of type int8`},
		{"max int64 wraps", func(s *Set) { s.Define("n", int64(1), "", Max(uint64(math.MaxUint64))) },
			`midflight: Define("n"): Max(uint64) given to a var of type int64; give values of type int64`},
		{"min float32 overflow", func(s *Set) { s.Define("x", float32(1), "", Min(1e300)) },
			`midflight: Define("x"): Min(float64) given to a var of type float32; give values of type float32`},
		{"min duration", func(s *Set) { s.Define("d", time.Second, "", Min(5)) },
			`midflight: Define("d"): Min(int) given to a var of type time.Duration; write Min[time.Duration](5) for nanoseconds, or a duration such as Min(time.Second)`},
		{"one of named", func(s *Set) { s.Define("format", format("json"), "", OneOf("json", "text")) },
			`midflight: Define("format"): OneOf(string) given to a var of type midflight.format; write OneOf[midflight.format]("json", "text")`},
		{"one of other kind", func(s *Set) { s.Define("s", "a", "", OneOf(1, 2)) },
			`midflight: Define("s"): OneOf(int) given to a var of type string; give values of type string`},
		{"check", func(s *Set) { s.Define("s", "a", "", Check(func(int) error { return nil })) },
			`midflight: Define("s"): Check(func(int) error) given to a var of type string; give a func(string) error`},
		{"check interface", func(s *Set) { s.Define("d", time.Second, "", Check(func(fmt.Stringer) error { return nil })) },
			`midflight: Define("d"): Check(func(fmt.Stringer) error) given to a var of type time.Duration; give a func(time.Duration) error`},
		{"positive string", func(s *Set) { s.Define("s", "a", "", Positive()) },
			`midflight: Define("s"): Positive() given to a var of type string, which is not a number`},
		{"non-negative pointer", func(s *Set) { s.Define("p", new(1), "", NonNegative()) },
			`midflight: Define("p"): NonNegative() given to a var of type *int, which is not a number`},
		{"not empty int", func(s *Set) { s.Define("n", 1, "", NotEmpty()) },
			`midflight: Define("n"): NotEmpty() given to a var of type int, which is not a string, slice or map`},
		{"or zero inner", func(s *Set) { s.Define("rate", 1.5, "", OrZero(Positive(), Min(1))) },
			`midflight: Define("rate"): Min(int) given to a var of type float64; write Min(1.0)`},
		{"or zero not empty string", func(s *Set) { s.Define("url", "", "", OrZero(NotEmpty())) },
			`midflight: Define("url"): OrZero(NotEmpty()) given to a var of type string, which it never refuses, as its only empty value is the zero value; write Required(), NotEmpty() to require a value that is not empty`},
		{"or zero not empty named", func(s *Set) {
			s.Define("format", format(""), "", OrZero(Check(func(format) error { return nil }), NotEmpty()))
		},
			`midflight: Define("format"): OrZero(NotEmpty()) given to a var of type midflight.format, which it never refuses, as its only empty value is the zero value; write Required(), NotEmpty() to require a value that is not empty`},
		{"or zero not empty nested", func(s *Set) { s.Define("url", "", "", OrZero(OrZero(NotEmpty()))) },
			`midflight: Define("url"): OrZero(NotEmpty()) given to a var of type string, which it never refuses, as its only empty value is the zero value; write Required(), NotEmpty() to require a value that is not empty`},
		{"zero", func(s *Set) { s.Define("n", 1, "", Dynamic(), VarOption{}) },
			`midflight: Define("n"): the zero VarOption given`},
		{"or zero secret", func(*Set) { OrZero(Secret()) }, `midflight: OrZero called with Secret(), which is not a check`},
		{"or zero dynamic", func(*Set) { OrZero(Min(1), Dynamic()) }, `midflight: OrZero called with Dynamic(), which is not a check`},
		{"or zero env", func(*Set) { OrZero(EnvVar("PORT")) }, `midflight: OrZero called with EnvVar("PORT"), which is not a check`},
		{"or zero required", func(*Set) { OrZero(Required()) }, `midflight: OrZero called with Required(), which is not a check`},
		{"or zero zero", func(*Set) { OrZero(VarOption{}) }, `midflight: OrZero called with a zero VarOption`},
		{"or zero empty", func(*Set) { OrZero() }, `midflight: OrZero called without options`},
		{"one of empty", func(*Set) { OneOf[int]() }, `midflight: OneOf called without values`},
		{"field", func(s *Set) {
			def := limits{Burst: 10, Rate: 1.5}
			s.Bind("limits", &def, Field(&def.Burst, "", Positive()), Field(&def.Rate, "", Between(1, 100)))
		}, `midflight: Bind("limits"): field Rate: Between(int) given to a var of type float64; write Between(1.0, 100.0)`},
		{"field kind", func(s *Set) {
			def := limits{Burst: 10, Rate: 1.5}
			s.Bind("limits", &def, Field(&def.Burst, "", NotEmpty()), Skip(&def.Rate))
		}, `midflight: Bind("limits"): field Burst: NotEmpty() given to a var of type int, which is not a string, slice or map`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := New(WithLogger(discard))
			func() {
				defer func() {
					if r := recover(); fmt.Sprint(r) != tt.want {
						t.Errorf("panic %v, want %s", r, tt.want)
					}
				}()
				tt.f(s)
			}()
			// Nothing was defined: every key is still free.
			if n := len(slices.Collect(s.All())); n != 0 {
				t.Errorf("%d vars defined", n)
			}
			for _, key := range []string{"rate", "n", "x", "d", "s", "p", "format", "url", "limits.burst", "limits.rate"} {
				s.Define(key, 0, "")
			}
		})
	}
}

// TestChecksCallingTheSet checks that a var check may call read methods of
// its Set, such as All, during Init without a deadlock.
func TestChecksCallingTheSet(t *testing.T) {
	t.Parallel()
	path := writeFile(t, "a: 1\n")
	s := New(WithFiles(path), WithLogger(discard))
	var n int
	s.Define("a", 0, "", Check(func(int) error {
		for range s.All() {
			n++
		}
		return nil
	}), Dynamic())
	done := make(chan error)
	go func() { done <- s.Init(t.Context()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("deadlock")
	}
	if n == 0 {
		t.Error("check not called")
	}
}

// TestCheckPanics checks that a panic in a var check becomes the error of
// the update, with the key and origin of the value, on every path that runs
// the check, and that the update changes nothing.
func TestCheckPanics(t *testing.T) {
	t.Parallel()
	t.Run("Init env", func(t *testing.T) {
		t.Parallel()
		var r recorder
		env := mapEnv(map[string]string{"CHECKPANIC_A": "13"})
		s := New(WithEnvPrefix("CHECKPANIC"), WithLookupEnv(env), WithLogger(discard), WithMetricsHooks(r.metrics()))
		a := s.Define("a", 0, "", Check(checkBug))
		wantPanic(t, s.Init(t.Context()), "check bug", "a", "$CHECKPANIC_A")
		wantValue(t, a, 0, SourceDefault)
		if st := s.Status(); st.Loaded || st.Err == nil {
			t.Errorf("status %+v", st)
		}
		r.wantPanics(t, "a/check")
	})
	t.Run("Init file", func(t *testing.T) {
		t.Parallel()
		var r recorder
		path := writeFile(t, "a: 13\n")
		s := New(WithFiles(path), WithLogger(discard), WithMetricsHooks(r.metrics()))
		a := s.Define("a", 0, "", Check(checkBug))
		wantPanic(t, s.Init(t.Context()), "check bug", "a", path+":1:4")
		wantValue(t, a, 0, SourceDefault)
		r.wantPanics(t, "a/check")
	})
	t.Run("flag", func(t *testing.T) {
		t.Parallel()
		var r recorder
		s := New(WithFlags(newFlags()), WithLogger(discard), WithMetricsHooks(r.metrics()))
		a := s.Define("a", 0, "", Check(checkBug))
		wantPanic(t, s.flags.Set("a", "13"), "check bug", "a", "-a") // before Init, as flags are
		s.flags.Parse(nil)
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantValue(t, a, 0, SourceDefault)
		r.wantPanics(t, "a/check")
		r.mu.Lock()
		defer r.mu.Unlock()
		if want := []string{"a/flag/panic"}; !slices.Equal(r.rejected, want) {
			t.Errorf("rejected %q, want %q", r.rejected, want)
		}
	})
	for _, tt := range []struct {
		name     string
		update   func(t *testing.T, s *Set, a *Var[int], path string) error
		origin   string // with $path for the path of the file
		rejected []string
	}{
		{"Var.Override", func(_ *testing.T, _ *Set, a *Var[int], _ string) error {
			return a.Override(context.Background(), 13, "admin")
		}, "admin", []string{"a/override/panic"}},
		{"Tx.Patch", func(_ *testing.T, s *Set, _ *Var[int], _ string) error { return patch(s, "a", "13", "admin") }, "admin", []string{"a/override/panic"}},
		{"Reload", func(t *testing.T, s *Set, _ *Var[int], path string) error {
			replaceFile(t, path, "a: 13\n")
			return s.Reload(t.Context())
		}, "$path:1:4", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var r recorder
			path := writeFile(t, "a: 1\n")
			s := New(WithFiles(path), WithFlags(newFlags()), WithLogger(discard), WithMetricsHooks(r.metrics()))
			a := s.Define("a", 0, "", Check(checkBug), Dynamic())
			s.flags.Parse(nil)
			if err := s.Init(t.Context()); err != nil {
				t.Fatal(err)
			}
			err := tt.update(t, s, a, path)
			wantPanic(t, err, "check bug", "a", strings.ReplaceAll(tt.origin, "$path", path))
			wantError(t, err, "panic: check bug")
			wantValue(t, a, 1, SourceFile)
			r.wantPanics(t, "a/check")
			r.mu.Lock()
			defer r.mu.Unlock()
			if !slices.Equal(r.rejected, tt.rejected) {
				t.Errorf("rejected %q, want %q", r.rejected, tt.rejected)
			}
		})
	}
}

// TestBetween checks that Between includes its bounds and rejects NaN and
// infinity.
func TestBetween(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	x := s.Define("x", 0.5, "", Between(0.0, 1.0), Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		text string
		ok   bool
	}{{"0", true}, {"1", true}, {"-0.1", false}, {"1.1", false}, {".nan", false}, {".inf", false}} {
		if err := patch(s, "x", tt.text, ""); (err == nil) != tt.ok {
			t.Errorf("Override(%q) = %v", tt.text, err)
		}
	}
	wantValue(t, x, 1.0, SourceOverride)
}
