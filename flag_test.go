// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"testing"
)

// TestFlags checks that flags set vars with SourceFlag and their name as
// origin, reject invalid text when parsed, and print help with the
// environment variable and default.
func TestFlags(t *testing.T) {
	t.Parallel()
	flags := newFlags()
	s := New(WithEnvPrefix("APP"), WithFlags(flags), WithLogger(discard))
	port := s.Define("server.port", 8080, "HTTP `port`", Dynamic())
	debug := s.Define("debug", false, "debug mode", Dynamic())
	name := s.Define("name", "", "the name", Dynamic())
	hosts := s.Define("hosts", []string{"a"}, "hosts", Dynamic())
	s.Define("token", "default-token", "API token", Secret(), Dynamic())
	err := flags.Parse([]string{"-server.port", "abc"})
	wantError(t, err, `invalid value "abc" for flag -server.port: yaml: cannot unmarshal YAML string "abc" into Go int`)
	if err := flags.Parse([]string{"-debug", "-server.port=9090", "-name", "x y", "-hosts=[b, c]"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, port, 9090, SourceFlag)
	wantValue(t, debug, true, SourceFlag)
	wantValue(t, name, "x y", SourceFlag)
	if got := hosts.Load(); !slices.Equal(got, []string{"b", "c"}) {
		t.Errorf("hosts = %q", got)
	}
	if got := infoOf(s, "debug").Origin; got != "-debug" {
		t.Errorf("origin = %q", got)
	}
	if got := flags.Lookup("server.port").Value.(flag.Getter).Get(); got != 9090 {
		t.Errorf("Get() = %v", got)
	}

	var help bytes.Buffer
	flags.SetOutput(&help)
	flags.PrintDefaults()
	want := `  -debug
    	debug mode ($APP_DEBUG)
  -hosts value
    	hosts (YAML list, e.g. [a, b]; repeat the flag to add items) ($APP_HOSTS) (default [a])
  -name value
    	the name ($APP_NAME)
  -server.port port
    	HTTP port ($APP_SERVER_PORT) (default 8080)
  -token value
    	API token ($APP_TOKEN)
`
	if help.String() != want {
		t.Errorf("help:\n%s\nwant:\n%s", help.String(), want)
	}
}

// TestFlagValueBeforeInit checks that a var's flag shows the parsed value
// through String and Get before Init applies it, while the var still holds
// its default. Repeated list flags show every occurrence, each one item
// unless it is a YAML list, and secrets are hidden. Once the value
// changes, the flag shows the current value.
func TestFlagValueBeforeInit(t *testing.T) {
	t.Parallel()
	flags := newFlags()
	s := New(WithFlags(flags), WithLogger(discard))
	port := s.Define("port", 8080, "", Dynamic())
	s.Define("tags", []string{"a"}, "")
	s.Define("limits", map[string]int{"a": 1}, "")
	s.Define("token", "s3cret-def", "", Secret())
	s.Define("name", "def", "")
	if err := flags.Parse([]string{"-port=9090", "-tags", "x", "-tags=y, z", "-tags=[u, v]", "-limits={b: 2}", "-token=s3cret-flag"}); err != nil {
		t.Fatal(err)
	}
	visit := func() map[string]string {
		got := make(map[string]string)
		flags.Visit(func(f *flag.Flag) { got[f.Name] = fmt.Sprintf("%s %v", f.Value.String(), f.Value.(flag.Getter).Get()) })
		return got
	}
	want := map[string]string{"port": "9090 9090", "tags": `[x, "y, z", u, v] [x y, z u v]`, "limits": "{a: 1, b: 2} map[a:1 b:2]", "token": " "}
	if got := visit(); !maps.Equal(got, want) {
		t.Errorf("before Init: %q, want %q", got, want)
	}
	if got := flags.Lookup("name").Value.String(); got != "def" {
		t.Errorf("flag not given = %q, want the default", got)
	}
	wantValue(t, port, 8080, SourceDefault)
	flags.Lookup("tags").Value.(flag.Getter).Get().([]string)[0] = "changed" // Get returns a copy
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := visit(); !maps.Equal(got, want) {
		t.Errorf("after Init: %q, want %q", got, want)
	}
	if err := port.Override(t.Context(), 1, "admin"); err != nil {
		t.Fatal(err)
	}
	if got := flags.Lookup("port").Value.String(); got != "1" {
		t.Errorf("after Override = %q, want the current value", got)
	}
}

// TestFlagAfterInit checks that setting a flag after Init, with Set or by
// parsing again, fails with an error that points to Override, whatever the
// value and whether the var is Dynamic. It changes nothing and is not
// reported as a rejected value.
func TestFlagAfterInit(t *testing.T) {
	t.Parallel()
	var r recorder
	flags := newFlags()
	s := New(WithFlags(flags), WithLogger(discard), WithMetricsHooks(r.metrics()))
	port := s.Define("port", 80, "")
	limit := s.Define("limit", 1, "", Between(1, 10), Dynamic())
	if err := flags.Parse([]string{"-limit=2"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	const msg = "flags are read once, by Init; use Override to change a value at runtime"
	for _, tt := range []struct {
		name string
		err  error
		key  string
	}{
		{"valid value", flags.Set("limit", "3"), "limit"},
		{"invalid value", flags.Set("limit", "x"), "limit"},
		{"restart-only", flags.Set("port", "81"), "port"},
	} {
		e, ok := errors.AsType[*Error](tt.err)
		if !ok || e.Key != tt.key || e.Source != SourceFlag || e.Origin != "-"+tt.key || errors.Is(tt.err, ErrRestartOnly) ||
			e.Error() != "midflight: -"+tt.key+": "+msg {
			t.Errorf("%s: %#v", tt.name, tt.err)
		}
	}
	wantError(t, flags.Parse([]string{"-limit=4"}), `invalid value "4" for flag -limit: midflight: -limit: `+msg)
	wantValue(t, limit, 2, SourceFlag)
	wantValue(t, port, 80, SourceDefault)
	if err := limit.Override(t.Context(), 4, "admin"); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.rejected) != 0 {
		t.Errorf("rejected %q", r.rejected)
	}
}

// TestRepeatedFlags checks that a list flag may repeat, each occurrence
// adding one item, commas included, or the items of a YAML list, staged
// until Init replaces the default and environment with them. An
// occurrence that is null (or ~) adds nothing, so null and [] in any
// order give an empty list that reads back from its text, and a flag
// given only null sets nothing. A failed occurrence adds nothing, and
// other flags keep their last occurrence, which sets nothing if null.
// Before, an occurrence was split at commas, so -tags b,c gave two items,
// and null gave a nil list.
func TestRepeatedFlags(t *testing.T) {
	t.Parallel()
	flags := newFlags()
	s := New(WithFlags(flags), WithEnvPrefix("RF"), WithLogger(discard),
		WithLookupEnv(func(name string) (string, bool) { return "e1,e2", name == "RF_TAGS" }))
	maxThree := Check(func(p []int) error {
		if len(p) > 3 {
			return errors.New("at most 3 ports")
		}
		return nil
	})
	tags := s.Define("tags", []string{"d"}, "", Dynamic())
	quoted := s.Define("quoted", []string(nil), "")
	ports := s.Define("ports", []int(nil), "", maxThree)
	lists := s.Define("lists", [][]int(nil), "")
	port := s.Define("port", 0, "")
	key := s.Define("key", []byte(nil), "")
	pair := s.Define("pair", [2]int{}, "")
	nullEmpty := s.Define("null.empty", []string{"d"}, "")
	emptyNull := s.Define("empty.null", []int{1}, "")
	nulls := s.Define("nulls", []string{"d"}, "")
	dropped := s.Define("dropped", 7, "")
	err := flags.Parse([]string{
		"-tags", "a", "-tags=b,c", "-tags", "[::1]:7970,[::2]:7970",
		"-quoted", "[a, 'b,c']", "-quoted", "null", "-quoted", "d",
		"-ports", "1", "-ports", "[2]", "-lists", "[[1]]", "-lists", "[[2], [3]]",
		"-port", "1", "-port", "2", "-key", "aGk=", "-key", "Ynll", "-pair", "[1, 2]", "-pair", "[3, 4]",
		"-null.empty", "null", "-null.empty", "[]", "-empty.null", "[]", "-empty.null", "~", "-nulls", "null", "-nulls", "~",
		"-dropped", "5", "-dropped", "null",
	})
	if err != nil {
		t.Fatal(err)
	}
	wantError(t, flags.Set("ports", "[3, 4]"), "at most 3 ports")
	wantError(t, flags.Set("ports", "x"), `item 1 of the list: yaml: cannot unmarshal YAML string "x" into Go int`)
	wantError(t, flags.Set("ports", "3,4"), `item 1 of the list: yaml: cannot unmarshal YAML string "3,4" into Go int`)
	if err := flags.Set("ports", "3"); err != nil {
		t.Fatal(err)
	}
	if got := tags.Load(); !slices.Equal(got, []string{"d"}) {
		t.Errorf("tags before Init = %q, want the default", got)
	}
	if got := tags.textLayer(SourceFlag).texts; !slices.Equal(got, []string{"a", "b,c", "[::1]:7970,[::2]:7970"}) {
		t.Errorf("tags staged from %q, want every occurrence in order", got)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		v    interface{ Info() Info }
		want any
		text string
	}{
		{tags, []string{"a", "b,c", "[::1]:7970,[::2]:7970"}, `[a, "b,c", "[::1]:7970,[::2]:7970"]`},
		{quoted, []string{"a", "b,c", "d"}, `[a, "b,c", d]`},
		{ports, []int{1, 2, 3}, "[1, 2, 3]"},
		{lists, [][]int{{1}, {2}, {3}}, "[[1], [2], [3]]"},
		{port, 2, "2"},
		{key, []byte("bye"), "!!binary Ynll"},
		{pair, [2]int{3, 4}, "[3, 4]"},
		{nullEmpty, []string{}, "[]"},
		{emptyNull, []int{}, "[]"},
	} {
		info := tt.v.Info()
		if !reflect.DeepEqual(info.Value, tt.want) || info.Text != tt.text || info.Source != SourceFlag || info.Origin != "-"+info.Key {
			t.Errorf("%s = %#v (text %q) from %v %q; want %#v (text %q) from the flag", info.Key, info.Value, info.Text, info.Source, info.Origin, tt.want, tt.text)
		}
		if got := flags.Lookup(info.Key).Value.String(); got != info.Text {
			t.Errorf("flag %s: String() = %q, want %q", info.Key, got, info.Text)
		}
		if v, err := parseText(s.keys[info.Key], info.Text); err != nil || !reflect.DeepEqual(v, tt.want) {
			t.Errorf("%s: text %q reads back as %#v, %v; want %#v", info.Key, info.Text, v, err, tt.want)
		}
	}
	for _, v := range []interface{ Info() Info }{nulls, dropped} {
		if info := v.Info(); info.Source != SourceDefault {
			t.Errorf("%s given null last = %#v from %v, want its default", info.Key, info.Value, info.Source)
		}
	}
	wantError(t, flags.Set("tags", "x"), "midflight: -tags: flags are read once, by Init; use Override to change a value at runtime")
	if err := patch(s, "tags", "x,y", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := tags.ClearOverride(t.Context(), "admin"); err != nil {
		t.Fatal(err)
	}
	if got := tags.Load(); !slices.Equal(got, []string{"a", "b,c", "[::1]:7970,[::2]:7970"}) || tags.Info().Source != SourceFlag {
		t.Errorf("tags after clearing the override = %q from %v, want the flag's", got, tags.Info().Source)
	}
}
