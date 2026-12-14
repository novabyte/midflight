// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// TestKeyValuesFiles reproduces how Nakama merges its runtime environment,
// with a KeyValues var. Pairs merge by key across files, then the repeated
// flag, the last value winning: A=1,B=2 then B=3,C=x=y then -runtime.env
// A=9 -runtime.env D=4 give A=9 B=3 C=x=y D=4.
//
// It also checks that a reload merges the flag onto the new files, that a
// mapping also gives pairs (null deletes a pair, an empty value changes
// nothing), that a null for the whole var keeps the pairs of the files
// before it (before, it gave nil), that observers see each change, that a
// restart-only var keeps its value, that reads are copies, and that
// invalid pairs fail at their position and change nothing.
func TestKeyValuesFiles(t *testing.T) {
	t.Parallel()
	paths := mergeFiles(t,
		[2]string{"a.yaml", "runtime:\n  env:\n    - A=1\n    - B=2\n  fixed: [F=1]\n"},
		[2]string{"b.yaml", "runtime:\n  env: [B=3, C=x=y]\n"})
	a, b := paths[0], paths[1]
	flags := newFlags()
	s := New(WithFiles(paths...), WithFlags(flags), WithLogger(discard))
	env := s.Define("runtime.env", KeyValues(nil), "", Dynamic(), OrZero(NotEmpty()))
	fixed := s.Define("runtime.fixed", KeyValues{"D": "0"}, "")
	if err := flags.Parse([]string{"-runtime.env", "A=9", "-runtime.env", "D=4"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := KeyValues{"A": "9", "B": "3", "C": "x=y", "D": "4"}
	if got := env.Load(); !reflect.DeepEqual(got, want) {
		t.Errorf("runtime.env = %#v, want %#v", got, want)
	}
	if info := env.Info(); info.Source != SourceFlag || info.Origin != "-runtime.env" || info.Text != "[A=9, B=3, C=x=y, D=4]" {
		t.Errorf("info %+v", info)
	}
	if got := fixed.Load(); !reflect.DeepEqual(got, KeyValues{"D": "0", "F": "1"}) {
		t.Errorf("runtime.fixed = %#v", got)
	}
	got := env.Load()
	got["A"] = "changed"
	if env.Load()["A"] != "9" {
		t.Error("the value is shared with a reader")
	}
	var seen []KeyValues
	env.Observe(t.Context(), func(c Change[KeyValues]) { seen = append(seen, c.Value) })

	for _, step := range []struct {
		file string
		want KeyValues
	}{
		{"runtime:\n  env: {B: \"5\", E: e}\n", KeyValues{"A": "9", "B": "5", "D": "4", "E": "e"}},
		{"runtime:\n  env: {B: null, E: f, G:}\n", KeyValues{"A": "9", "D": "4", "E": "f"}},
		{"runtime:\n  env: null\n", KeyValues{"A": "9", "B": "2", "D": "4"}},
	} {
		replaceFile(t, b, step.file)
		if err := s.Reload(t.Context()); err != nil {
			t.Fatal(err)
		}
		syncSet(t, s) // so the observer sees each value
		if got := env.Load(); !reflect.DeepEqual(got, step.want) {
			t.Errorf("after %q: runtime.env = %#v, want %#v", step.file, got, step.want)
		}
	}
	if len(seen) != 4 || !reflect.DeepEqual(seen[3], KeyValues{"A": "9", "B": "2", "D": "4"}) {
		t.Errorf("observer calls %#v", seen)
	}

	// A restart-only var keeps its value; the new one is pending.
	replaceFile(t, a, "runtime:\n  env: [A=1]\n  fixed: [F=2]\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, st := fixed.Load(), s.Status(); !reflect.DeepEqual(got, KeyValues{"D": "0", "F": "1"}) ||
		!slices.Equal(st.RestartRequired, []string{"runtime.fixed"}) {
		t.Errorf("runtime.fixed = %#v, RestartRequired %q", got, st.RestartRequired)
	}

	for _, tt := range []struct{ file, err string }{
		{"runtime:\n  env: [A=1, B]\n", b + `:2:8: runtime.env: yaml: cannot unmarshal into Go midflight.KeyValues: item 2 of the list: "B" is not a KEY=VALUE pair`},
		{"runtime:\n  env: [A=1, =2]\n", `item 2 of the list: the pair "=2" has an empty key`},
		{"runtime:\n  env: [A=1, 2]\n", "item 2 of the list is not a KEY=VALUE string"},
		{"runtime:\n  env: {A: 1}\n", `the value of "A" is not a string (quote it if it is text)`},
		{"runtime:\n  env: {A=B: c}\n", `the key "A=B" holds "="`},
		{"runtime:\n  env: {\"\": c}\n", "a key-value pair has an empty key"},
		{"runtime:\n  env: A=1\n", "key-value pairs must be a list of KEY=VALUE strings or a mapping, e.g. [A=1, B=2]"},
		{"runtime:\n  env: []\n", "runtime.env: must not be empty"},
	} {
		replaceFile(t, a, "")
		replaceFile(t, b, tt.file)
		err := s.Reload(t.Context())
		wantError(t, err, tt.err)
		if got := env.Load(); !reflect.DeepEqual(got, KeyValues{"A": "9", "D": "4"}) {
			t.Errorf("after the failed Reload of %q: runtime.env = %#v", tt.file, got)
		}
	}
}

// TestKeyValuesSecret checks that a secret KeyValues var keeps its pairs
// out of its text, errors and logs, whether set from files or text.
func TestKeyValuesSecret(t *testing.T) {
	t.Parallel()
	path := writeFile(t, "env: [TOKEN=hunter2]\n")
	var logs syncBuffer
	s := New(WithFiles(path), WithLogger(textLogger(&logs, true)))
	env := s.Define("env", KeyValues(nil), "", Secret(), Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := env.Load(); !reflect.DeepEqual(got, KeyValues{"TOKEN": "hunter2"}) {
		t.Errorf("env = %#v", got)
	}
	errs := []error{patch(s, "env", "hunter2", "admin"), patch(s, "env", "[TOKEN=x, hunter2]", "admin")}
	replaceFile(t, path, "env: [TOKEN=x, hunter2]\n")
	errs = append(errs, s.Reload(t.Context()))
	if err := patch(s, "env", "TOKEN=hunter3", "admin"); err != nil {
		t.Fatal(err)
	}
	for _, err := range errs {
		wantError(t, err, "invalid value for env (redacted)")
	}
	shown := fmt.Sprint(errs, env.String(), env.Info(), logs.String())
	if strings.Contains(shown, "hunter") || strings.Contains(shown, "TOKEN") {
		t.Errorf("the secret is shown: %s", shown)
	}
}

// TestKeyValuesText checks the text of a KeyValues var through Tx.Patch.
// Text not starting with "[" is one KEY=VALUE pair taken as is (commas
// and later "=" kept), a YAML list gives several pairs, null sets nothing
// (it clears the override, so the value below stays; before, it gave
// nil), and pairs merge onto the value below. A pair without "=" or with an
// empty key, a non-string list item and invalid text are errors. The text
// of a value reads back as the value.
func TestKeyValuesText(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		text string
		want KeyValues
		err  string
	}{
		{"A=1", KeyValues{"A": "1", "X": "0"}, ""},
		{"C=x=y", KeyValues{"C": "x=y", "X": "0"}, ""},
		{"FEATURE_FLAGS=store,events", KeyValues{"FEATURE_FLAGS": "store,events", "X": "0"}, ""},
		{"X=", KeyValues{"X": ""}, ""},
		{"A=1 # kept", KeyValues{"A": "1 # kept", "X": "0"}, ""},
		{" A=1", KeyValues{" A": "1", "X": "0"}, ""},
		{"[A=1, B=2, A=3]", KeyValues{"A": "3", "B": "2", "X": "0"}, ""},
		{` ["C=x=y", "F=a,b"]`, KeyValues{"C": "x=y", "F": "a,b", "X": "0"}, ""},
		{"[]", KeyValues{"X": "0"}, ""},
		{"null", KeyValues{"X": "0"}, ""},
		{" ~ ", KeyValues{"X": "0"}, ""},
		{"nope", nil, `"nope" is not a KEY=VALUE pair (a pair is KEY=VALUE; several are [A=1, B=2])`},
		{"", nil, `"" is not a KEY=VALUE pair`},
		{"{A: 1}", nil, `"{A: 1}" is not a KEY=VALUE pair`},
		{"=1", nil, `the pair "=1" has an empty key`},
		{"[A=1, nope]", nil, `item 2 of the list: "nope" is not a KEY=VALUE pair`},
		{"[A=1, 2]", nil, "item 2 of the list is not a KEY=VALUE string"},
		{"[A=1, [B=2]]", nil, "item 2 of the list is not a KEY=VALUE string"},
		{"[A=1", nil, "yaml: "},
		{"a\xc3=1", nil, "invalid UTF-8"},
	} {
		t.Run(tt.text, func(t *testing.T) {
			t.Parallel()
			s := New(WithLogger(discard))
			env := s.Define("env", KeyValues{"X": "0"}, "", Dynamic())
			if err := s.Init(t.Context()); err != nil {
				t.Fatal(err)
			}
			err := patch(s, "env", tt.text, "admin")
			if tt.err != "" {
				wantError(t, err, "midflight: env: ", tt.err)
				if got := env.Load(); !reflect.DeepEqual(got, KeyValues{"X": "0"}) {
					t.Errorf("value %#v after a failed Override", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := env.Load(); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Override(%q) gives %#v, want %#v", tt.text, got, tt.want)
			}
			text := env.Info().Text
			if v, err := parseText(env, text); err != nil || !reflect.DeepEqual(v, tt.want) {
				t.Errorf("text %q reads back as %#v, %v", text, v, err)
			}
		})
	}
}

// TestKeyValuesSources checks that the environment and a repeated flag
// read KeyValues text as Tx.Patch does, each merging onto the value below:
// the environment onto the default, each flag occurrence onto what came
// before. The text is a flow list of pairs sorted by key, the flag help
// shows the syntax, and keys given in Go are validated.
func TestKeyValuesSources(t *testing.T) {
	t.Parallel()
	flags := newFlags()
	s := New(WithFlags(flags), WithEnvPrefix("APP"), WithLogger(discard),
		WithLookupEnv(func(name string) (string, bool) {
			return map[string]string{"APP_ENV": "FEATURE_FLAGS=store,events"}[name], name == "APP_ENV"
		}))
	env := s.Define("env", KeyValues{"X": "0"}, "environment of the runtime")
	var help strings.Builder
	s.PrintDefaults(&help)
	wantHelp := "  -env key=value\n    \tenvironment of the runtime (KEY=VALUE, or a YAML list of pairs, e.g. [A=1, B=2]; " +
		"repeat the flag to add items; $APP_ENV; default [X=0])\n"
	if help.String() != wantHelp {
		t.Errorf("help:\n%s\nwant:\n%s", help.String(), wantHelp)
	}
	if err := flags.Parse([]string{"-env", "A=9", "-env", "D=4", "-env", "[E=5, A=1]", "-env", "C=x=y"}); err != nil {
		t.Fatal(err)
	}
	if got := flags.Lookup("env").Value.String(); got != "[A=1, C=x=y, D=4, E=5, X=0]" {
		t.Errorf("flag before Init: %s", got)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := KeyValues{"A": "1", "C": "x=y", "D": "4", "E": "5", "FEATURE_FLAGS": "store,events", "X": "0"}
	if got := env.Load(); !reflect.DeepEqual(got, want) {
		t.Errorf("value %#v, want %#v", got, want)
	}
	if info := env.Info(); info.Source != SourceFlag || info.Origin != "-env" ||
		info.Text != `[A=1, C=x=y, D=4, E=5, "FEATURE_FLAGS=store,events", X=0]` {
		t.Errorf("info %+v", info)
	}
	// The flag needs a pair, so a bad one is refused when given.
	fs2 := newFlags()
	s2 := New(WithFlags(fs2), WithLogger(discard))
	s2.Define("env", KeyValues(nil), "")
	wantError(t, fs2.Parse([]string{"-env", "A=1", "-env", "B"}), `invalid value "B" for flag -env: "B" is not a KEY=VALUE pair`)

	// Keys of a value given in Go must be valid so its text reads back.
	s3 := New(WithLogger(discard))
	wantPanicMsg(t, `midflight: invalid default value for bad: the key "a=b" holds "="`, func() {
		s3.Define("bad", KeyValues{"a=b": "c"}, "")
	})
	dyn := s3.Define("dyn", KeyValues(nil), "", Dynamic())
	if err := s3.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantError(t, dyn.Override(t.Context(), KeyValues{"": "x"}, "admin"), "midflight: dyn: a key-value pair has an empty key")
	given := KeyValues{"A": "1"}
	if err := dyn.Override(t.Context(), given, "admin"); err != nil {
		t.Fatal(err)
	}
	given["A"] = "changed"
	if got := dyn.Load(); got["A"] != "1" {
		t.Errorf("the value given to Override is shared: %#v", got)
	}
}

// TestKeyValuesFieldNull checks that a null, or no value, for a KeyValues
// field of a struct var keeps the pairs of the files before, as for any
// field, without calling its unmarshaler, while a mapping deletes the pair
// of a null key. Before, both gave nil.
func TestKeyValuesFieldNull(t *testing.T) {
	t.Parallel()
	type runtime struct{ Env KeyValues }
	for _, tt := range []struct {
		local string
		want  KeyValues
	}{
		{"rt: {env: null}\n", KeyValues{"A": "1", "B": "2"}},
		{"rt:\n  env:\n", KeyValues{"A": "1", "B": "2"}},
		{"rt: {env: {A: null, C: '3'}}\n", KeyValues{"B": "2", "C": "3"}},
	} {
		fsys := fstest.MapFS{}
		setFile(fsys, "base.yaml", "rt: {env: [A=1, B=2]}\n")
		setFile(fsys, "local.yaml", tt.local)
		s := New(WithFiles("base.yaml", "local.yaml"), WithFS(fsys), WithLogger(discard))
		rt := s.Define("rt", runtime{}, "")
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := rt.Load().Env; !reflect.DeepEqual(got, tt.want) {
			t.Errorf("after %q: env = %#v, want %#v", tt.local, got, tt.want)
		}
	}
}
