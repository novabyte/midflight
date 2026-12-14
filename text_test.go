// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/netip"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestDurationZero checks that 0 is a zero duration in files, environment,
// flags and overrides (from package yaml), and that the error for another
// number gives advice that applies to vars.
func TestDurationZero(t *testing.T) {
	// Not parallel: t.Setenv.
	t.Setenv("DZ_B", "0")
	path := writeFile(t, "a: 0\n")
	flags := newFlags()
	s := New(WithFiles(path), WithEnvPrefix("DZ"), WithFlags(flags), WithLogger(discard))
	a := s.Define("a", time.Second, "")
	b := s.Define("b", time.Second, "")
	c := s.Define("c", time.Second, "")
	d := s.Define("d", time.Second, "", Dynamic())
	if err := flags.Parse([]string{"-c=0"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, a, 0, SourceFile)
	wantValue(t, b, 0, SourceEnv)
	wantValue(t, c, 0, SourceFlag)
	if err := patch(s, "d", "0", "admin"); err != nil {
		t.Fatal(err)
	}
	wantValue(t, d, 0, SourceOverride)
	wantError(t, patch(s, "d", "5", "admin"), "midflight: d: yaml: cannot unmarshal YAML number 5 into Go time.Duration: use a unit, e.g. 5s")

	bad := writeFile(t, "a: 5\n")
	s2 := New(WithFiles(bad), WithLogger(discard))
	s2.Define("a", time.Second, "")
	err := s2.Init(t.Context())
	wantError(t, err, ":1:4: a: yaml: cannot unmarshal YAML number 5 into Go time.Duration: use a unit, e.g. 5s")
	if strings.Contains(err.Error(), "format:") {
		t.Errorf("error %q names a struct tag option", err)
	}
}

// TestLeadingZeros checks that integers written with leading zeros are
// rejected for numbers and `any` values, with a hint.
func TestLeadingZeros(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ file, want string }{
		{"mode: 0644\n", "mode: yaml: cannot unmarshal YAML number 0644 into Go fs.FileMode: leading zeros: use 0o644 for octal or 644"},
		{"port: 0080\n", "leading zeros: use 80"},
		{"port: -007\n", "leading zeros: use -0o7 for octal or -7"},
		{"anything: 01\n", "leading zeros"},
		{"list: [1, 02]\n", "leading zeros"},
		{"ratio: 01\n", "leading zeros"},
	} {
		s := New(WithFiles(writeFile(t, tt.file)), WithLogger(discard))
		s.Define("mode", fs.FileMode(0), "")
		s.Define("port", 0, "")
		s.Define("anything", any(nil), "")
		s.Define("list", []int(nil), "")
		s.Define("ratio", 0.0, "")
		wantError(t, s.Init(t.Context()), tt.want)
	}
	s := New(WithFiles(writeFile(t, "mode: 0o644\nport: 0\nname: \"0644\"\n")), WithLogger(discard))
	mode := s.Define("mode", fs.FileMode(0), "")
	port := s.Define("port", 1, "", Dynamic())
	name := s.Define("name", "", "")
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if mode.Load() != 0o644 || port.Load() != 0 || name.Load() != "0644" {
		t.Errorf("mode %v, port %d, name %q", mode.Load(), port.Load(), name.Load())
	}
	wantError(t, patch(s, "port", "0080", ""), "leading zeros: use 80")
}

// sourceResults is the outcome of reading the same text through each text
// source: the environment, a flag and Tx.Patch.
type sourceResults[T any] struct {
	values [3]T
	errs   [3]error // without the origin and key
}

// textSources names the sources of sourceResults, in order.
var textSources = [3]string{"env", "flag", "Tx.Patch"}

// readSources reads text as the value of a var of type T with opts through
// each text source, each in its own Set: an environment variable (through
// WithLookupEnv, as the test may be parallel), a flag before Init, and
// Tx.Patch after Init.
func readSources[T any](t *testing.T, def T, text string, opts ...VarOption) sourceResults[T] {
	t.Helper()
	var r sourceResults[T]
	errOf := func(err error) error {
		if e, ok := errors.AsType[*Error](err); ok {
			return e.Err
		}
		return err
	}

	s := New(WithEnvPrefix("TS"), WithLogger(discard),
		WithLookupEnv(func(name string) (string, bool) { return text, name == "TS_V" }))
	v := s.Define("v", def, "", opts...)
	r.errs[0], r.values[0] = errOf(s.Init(t.Context())), v.Load()

	flags := newFlags()
	s = New(WithFlags(flags), WithLogger(discard))
	v = s.Define("v", def, "", opts...)
	r.errs[1] = flags.Set("v", text)
	if err := flags.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.values[1] = v.Load()

	s = New(WithLogger(discard))
	v = s.Define("v", def, "", append(opts, Dynamic())...)
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.errs[2], r.values[2] = errOf(patch(s, "v", text, "admin")), v.Load()
	return r
}

// wantSources checks that every text source reads text as want, with the
// same type T.
func wantSources[T any](t *testing.T, def T, text string, want T, opts ...VarOption) {
	t.Helper()
	r := readSources(t, def, text, opts...)
	for i, src := range textSources {
		if r.errs[i] != nil || !reflect.DeepEqual(r.values[i], want) {
			t.Errorf("%s %q gives %#v, %v; want %#v", src, text, r.values[i], r.errs[i], want)
		}
	}
}

// wantSourcesError checks that every text source rejects text with the
// same error, which contains want.
func wantSourcesError[T any](t *testing.T, def T, text, want string, opts ...VarOption) {
	t.Helper()
	r := readSources(t, def, text, opts...)
	for i, src := range textSources {
		if r.errs[i] == nil || !strings.Contains(r.errs[i].Error(), want) || r.errs[i].Error() != r.errs[0].Error() {
			t.Errorf("%s %q: error %v, want %q, as env gives", src, text, r.errs[i], want)
		}
	}
}

// TestTextLists checks that every text source (environment, flags,
// Tx.Patch) reads lists by the same rules, with the same errors, except
// that a flag does not split at commas. Lists of simple values and of IPv6
// addresses with a port are comma-separated items, or one item in a flag,
// [::1] alone is a YAML list, null sets nothing (the default stays), []
// is the empty list, and other lists are YAML. Before, null gave nil.
func TestTextLists(t *testing.T) {
	t.Parallel()
	wantSources(t, []string{}, "a", []string{"a"})
	wantSources(t, []string{}, "[a, 'b,c']", []string{"a", "b,c"})
	wantSources(t, []string{}, "[::1]:7970", []string{"[::1]:7970"})
	wantSources(t, []string{}, "[::1]", []string{"::1"}) // valid YAML: the list [::1]
	wantSources(t, []string{"d"}, "null", []string{"d"})
	wantSources(t, []int{1}, " ~ ", []int{1})
	wantSources(t, []string{"d"}, "[]", []string{})
	wantSources(t, [][]int{}, "[[1], [2, 3]]", [][]int{{1}, {2, 3}})
	wantSources(t, []point{}, "[{x: 1}]", []point{{X: 1}})
	wantSources(t, []netip.AddrPort{}, "[::1]:7970", []netip.AddrPort{netip.MustParseAddrPort("[::1]:7970")})

	// Comma-separated items, which a flag reads as one item.
	wantItems(t, []string{"d"}, " a:1 , b:2", []string{"a:1", "b:2"}, "", []string{"a:1 , b:2"}, "")
	wantItems(t, []string{}, "[::1]:7970, [fd00::2]:7970,10.0.0.3:7970", []string{"[::1]:7970", "[fd00::2]:7970", "10.0.0.3:7970"}, "",
		[]string{"[::1]:7970, [fd00::2]:7970,10.0.0.3:7970"}, "")
	wantItems(t, []string{}, "a,", nil, "item 2 of the list is empty", []string{"a,"}, "")
	wantItems(t, []string{}, "[a]b, [c", nil, "unexpected content after node", []string{"[a]b, [c"}, "")
	wantItems(t, []int{}, "1,2,3", []int{1, 2, 3}, "", nil, `item 1 of the list: yaml: cannot unmarshal YAML string "1,2,3" into Go int`)
	wantItems(t, []time.Duration{}, "1s, 2m", []time.Duration{time.Second, 2 * time.Minute}, "", nil, `unknown unit "s, " in duration "1s, 2m"`)
	wantItems(t, []slog.Level{}, "debug,WARN", []slog.Level{slog.LevelDebug, slog.LevelWarn}, "", nil, `level string "debug,WARN": unknown name`)
	wantItems(t, []netip.AddrPort{}, "[::1]:7970,[::2]:7970",
		[]netip.AddrPort{netip.MustParseAddrPort("[::1]:7970"), netip.MustParseAddrPort("[::2]:7970")}, "", nil, "mapping values are not allowed")

	tooMany := Check(func(p []int) error {
		if len(p) > 3 {
			return errors.New("too many")
		}
		return nil
	})
	wantItems(t, []int{}, "1,,3", nil, "item 2 of the list is empty", nil, `cannot unmarshal YAML string "1,,3" into Go int`)
	wantItems(t, []int{}, "1,x", nil, `item 2 of the list: yaml: cannot unmarshal YAML string "x" into Go int`, nil, `"1,x"`)
	wantItems(t, []int{}, "1,2,3,4", nil, "too many", nil, `"1,2,3,4"`, tooMany)
	// A YAML list with a typo is not read as items.
	wantSourcesError(t, []string{}, "[a, b", "yaml: line 1, column 6: unexpected end of input in flow collection")
	wantSourcesError(t, []string{}, `["[::1]:7970"`, "unexpected end of input in flow collection")
	// Other lists accept only YAML lists.
	wantSourcesError(t, []point{}, "{x: 1}", "(YAML list, e.g. [a, b])")
	wantSourcesError(t, [][]int{}, "1,2", "(YAML list, e.g. [a, b])")
	// The errors of a secret list do not show the text.
	wantSourcesError(t, []int{}, "1,s3cret", "invalid value for v (redacted)", Secret())
	wantSourcesError(t, []int{}, "s3cret", "invalid value for v (redacted)", Secret())
}

// wantItems checks that the environment and Tx.Patch read text, a list
// of items separated by commas, as want, or reject it with an error that
// contains err if err is not empty, and that a flag reads it as one item:
// flagWant, or an error that contains flagErr if flagErr is not empty.
func wantItems[T any](t *testing.T, def T, text string, want T, err string, flagWant T, flagErr string, opts ...VarOption) {
	t.Helper()
	r := readSources(t, def, text, opts...)
	for _, i := range []int{0, 2} {
		switch {
		case err == "" && (r.errs[i] != nil || !reflect.DeepEqual(r.values[i], want)):
			t.Errorf("%s %q gives %#v, %v; want %#v", textSources[i], text, r.values[i], r.errs[i], want)
		case err != "" && (r.errs[i] == nil || !strings.Contains(r.errs[i].Error(), err)):
			t.Errorf("%s %q: error %v, want %q", textSources[i], text, r.errs[i], err)
		}
	}
	switch {
	case flagErr == "" && (r.errs[1] != nil || !reflect.DeepEqual(r.values[1], flagWant)):
		t.Errorf("flag %q gives %#v, %v; want %#v", text, r.values[1], r.errs[1], flagWant)
	case flagErr != "" && (r.errs[1] == nil || !strings.Contains(r.errs[1].Error(), flagErr)):
		t.Errorf("flag %q: error %v, want %q", text, r.errs[1], flagErr)
	}
}

// TestBoolText checks that the text of a bool, of a named bool type, of a
// *bool and of a Redacted[bool] takes the forms of strconv.ParseBool
// through every text source, with the same errors for other text, that a
// bool flag still works without a value, and that files take only the
// YAML booleans. Before, 1 and t were errors, so -debug=1 failed.
func TestBoolText(t *testing.T) {
	t.Parallel()
	type toggle bool
	for _, text := range []string{"1", "t", "T", "TRUE", "true", "True", " 1 ", "1\n"} {
		wantSources(t, false, text, true)
		wantSources(t, toggle(false), text, toggle(true))
		wantSources(t, (*bool)(nil), text, new(true))
		wantSources(t, Redact(false), text, Redact(true))
	}
	for _, text := range []string{"0", "f", "F", "FALSE", "false", "False"} {
		wantSources(t, true, text, false)
		wantSources(t, Redact(true), text, Redact(false))
	}
	for _, text := range []string{"2", "yes", "tRUE", "'1'", "!!str t", "01", "1 0"} {
		wantSourcesError(t, false, text, "into Go bool")
	}
	wantSourcesError(t, false, "y", "(use true or false)")
	wantSources(t, new(true), "null", new(true))

	flags := newFlags()
	s := New(WithFlags(flags), WithLogger(discard))
	debug := s.Define("debug", false, "")
	quiet := s.Define("quiet", true, "")
	verbose := s.Define("verbose", Redact(false), "")
	if err := flags.Parse([]string{"-debug", "-quiet=0", "-verbose=T"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !debug.Load() || quiet.Load() || !verbose.Load().Reveal() {
		t.Errorf("debug %v, quiet %v, verbose %v", debug.Load(), quiet.Load(), verbose.Load().Reveal())
	}

	for _, text := range []string{"1", "t", "F"} {
		s := New(WithFiles(writeFile(t, "debug: "+text+"\n")), WithLogger(discard))
		s.Define("debug", false, "")
		wantError(t, s.Init(t.Context()), "into Go bool")
	}
}

// TestTextRoundTrip checks that the text of a list (Info.Text and the
// String of its flag) reads back as the same value through every text
// source.
func TestTextRoundTrip(t *testing.T) {
	t.Parallel()
	roundTrip(t, []string(nil))
	roundTrip(t, []string{})
	roundTrip(t, []string{"a", "b,c", "", " d ", "null", "~", "[::1]:7970", "[x", `"q"`, "#", "a: b"})
	roundTrip(t, []int{1, -2, 3})
	roundTrip(t, []netip.AddrPort{netip.MustParseAddrPort("[::1]:7970"), netip.MustParseAddrPort("10.0.0.1:80")})
	roundTrip(t, []slog.Level{slog.LevelDebug, slog.LevelError + 2})
	roundTrip(t, [][]int{{1}, nil, {}})
	roundTrip(t, []point{{X: 1}, {Y: 2}})
	roundTrip(t, []time.Duration{0, time.Second})
}

// roundTrip sets a var to v with Var.Override and checks that its text
// reads back as v through every text source.
func roundTrip[T any](t *testing.T, v T) {
	t.Helper()
	flags := newFlags()
	s := New(WithFlags(flags), WithLogger(discard))
	f := s.Define("v", v, "", Dynamic())
	if err := flags.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := f.Override(t.Context(), v, "test"); err != nil {
		t.Fatal(err)
	}
	text := f.Info().Text
	if got := flags.Lookup("v").Value.String(); got != text {
		t.Errorf("flag String() = %q, Info.Text %q", got, text)
	}
	var zero T
	wantSources(t, zero, text, v)
}

// TestMapText checks that the text of a map lists its keys in order, so
// Info.Text, String, the flag and the change logs give the same text on
// every call.
func TestMapText(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	flags := newFlags()
	s := New(WithFlags(flags), WithLogger(textLogger(&logs, false)))
	limits := s.Define("limits", map[string]int{"e": 5, "a": 1, "d": 4, "b": 2, "c": 3}, "", Dynamic())
	ports := s.Define("ports", map[int]bool{10: true, 9: false, 100: true}, "", Dynamic())
	if err := flags.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	const want = "{a: 1, b: 2, c: 3, d: 4, e: 5}"
	for range 20 {
		if got := limits.Info().Text; got != want {
			t.Fatalf("Info.Text = %q, want %q", got, want)
		}
		if got := limits.String(); got != want {
			t.Fatalf("String() = %q, want %q", got, want)
		}
		if got := flags.Lookup("limits").Value.String(); got != want {
			t.Fatalf("flag String() = %q, want %q", got, want)
		}
		if got, want := ports.String(), "{9: false, 10: true, 100: true}"; got != want {
			t.Fatalf("String() = %q, want %q", got, want)
		}
	}
	if err := patch(s, "limits", "{f: 6, b: 0, a: 9}", "admin"); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	if want := `key=limits value="{a: 9, b: 0, c: 3, d: 4, e: 5, f: 6}"`; !strings.Contains(logs.String(), want) {
		t.Errorf("no %s in the logs:\n%s", want, logs.String())
	}
}

// TestNilTextPointer checks that empty text is nil for a pointer to a text
// type, so the text of a nil value reads back as nil.
func TestNilTextPointer(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	name := s.Define("name", (*string)(nil), "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := patch(s, "name", "bob", ""); err != nil || *name.Load() != "bob" {
		t.Fatalf("name = %v, %v", name.Load(), err)
	}
	if err := clearKey(s, "name", "admin"); err != nil {
		t.Fatal(err)
	}
	text := name.String()
	if err := patch(s, "name", text, ""); err != nil || name.Load() != nil {
		t.Errorf("String() = %q reads back as %v, %v; want nil", text, name.Load(), err)
	}
}

// panicText is a text type whose UnmarshalText panics on "boom".
type panicText string

func (p *panicText) UnmarshalText(b []byte) error {
	if string(b) == "boom" {
		panic("unmarshal bug")
	}
	*p = panicText(b)
	return nil
}

// TestUnmarshalerPanics checks that an unmarshaler panic becomes the
// update's error, with the key and origin of the text, from files,
// environment (comma lists too), flags and overrides. A file is not read
// further, and the decoders stay usable.
func TestUnmarshalerPanics(t *testing.T) {
	// Not parallel: t.Setenv.
	t.Setenv("UNMARSHALPANIC_L", "x, boom")
	var r recorder
	path := writeFile(t, "a: boom\nb: x\n")
	s := New(WithFiles(path), WithEnvPrefix("UNMARSHALPANIC"), WithFlags(newFlags()), WithLogger(discard), WithMetricsHooks(r.metrics()))
	a := s.Define("a", panicText("d"), "", Dynamic())
	b := s.Define("b", 0, "", Dynamic())
	s.Define("l", []panicText(nil), "", Dynamic())
	s.flags.Parse(nil)
	wantPanic(t, s.flags.Set("a", "boom"), "unmarshal bug", "a", "-a")
	err := s.Init(t.Context())
	errs := slices.Collect(Errors(err))
	if len(errs) != 2 {
		t.Fatalf("errors %v, want 2, as the file is not read further", err)
	}
	wantPanic(t, errs[0], "unmarshal bug", "a", path+":1:4")
	wantPanic(t, errs[1], "unmarshal bug", "l", "$UNMARSHALPANIC_L")
	os.Unsetenv("UNMARSHALPANIC_L")
	replaceFile(t, path, "a: v\nb: 2\n")
	if err := s.Reload(t.Context()); err != nil { // reads the environment again, as Init does
		t.Fatal(err)
	}
	wantValue(t, a, "v", SourceFile)
	wantValue(t, b, 2, SourceFile)

	replaceFile(t, path, "a: boom\nb: 3\n")
	wantPanic(t, s.Reload(t.Context()), "unmarshal bug", "a", path+":1:4")
	wantPanic(t, patch(s, "a", "boom", "admin"), "unmarshal bug", "a", "admin")
	wantValue(t, a, "v", SourceFile)
	wantValue(t, b, 2, SourceFile)
	r.wantPanics(t, "a/unmarshal", "a/unmarshal", "l/unmarshal", "a/unmarshal", "a/unmarshal")
}

// TestTextMerge checks that the environment merges onto the files, a flag
// onto the environment or files, and Tx.Patch text onto the flag, where
// null deletes a map entry, while Var.Override replaces the whole value.
// The checks of a merging flag run at Init, on the merged value.
func TestTextMerge(t *testing.T) {
	// Not parallel: t.Setenv.
	t.Setenv("TM_DB", "{port: 3, tags: {e: 1}}")
	t.Setenv("TM_ENV", "{port: 4}")
	t.Setenv("TM_BAD", "{port: 0}")
	path := writeFile(t, "db: {host: a, port: 1, tags: {f: 1}, tls: {cert: c}}\nm: {f: 1}\nok: {port: 5}\nbad: {host: b, port: 6}\n")
	hostNeedsPort := Check(func(c mergeCfg) error {
		if c.Host != "" && c.Port == 0 {
			return errors.New("a host needs a port")
		}
		return nil
	})
	def := mergeCfg{Host: "def", Port: 9, Tags: map[string]int{"d": 0}}
	var (
		db, env, ok *Var[mergeCfg]
		m           *Var[map[string]int]
	)
	newSet := func() *Set {
		t.Helper()
		flags := newFlags()
		s := New(WithFiles(path), WithEnvPrefix("TM"), WithFlags(flags), WithLogger(discard))
		db = s.Define("db", def, "", Dynamic())
		m = s.Define("m", map[string]int{"d": 0}, "", Dynamic())
		env = s.Define("env", def, "", Dynamic())
		ok = s.Define("ok", mergeCfg{}, "", hostNeedsPort)
		s.Define("bad", mergeCfg{}, "", hostNeedsPort)
		// The flag of ok fails its check alone, but not merged onto the file.
		if err := flags.Parse([]string{"-db={tls: {key: k}, hosts: [h]}", "-m={g: 1}", "-ok={host: x}"}); err != nil {
			t.Fatal(err)
		}
		return s
	}
	wantError(t, newSet().Init(t.Context()), "midflight: $TM_BAD: bad: a host needs a port")
	t.Setenv("TM_BAD", "")
	s := newSet()
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	flagged := mergeCfg{Host: "a", Port: 3, Tags: map[string]int{"d": 0, "f": 1, "e": 1}, Hosts: []string{"h"},
		TLS: &mergeTLS{Cert: "c", Key: "k"}}
	for _, tt := range []struct {
		v         any
		got, want any
		src       Source
		origin    string
	}{
		{db, db.Load(), flagged, SourceFlag, "-db"},
		{m, m.Load(), map[string]int{"d": 0, "f": 1, "g": 1}, SourceFlag, "-m"},
		{env, env.Load(), mergeCfg{Host: "def", Port: 4, Tags: map[string]int{"d": 0}}, SourceEnv, "$TM_ENV"},
		{ok, ok.Load(), mergeCfg{Host: "x", Port: 5}, SourceFlag, "-ok"},
	} {
		info := tt.v.(interface{ Info() Info }).Info()
		if !reflect.DeepEqual(tt.got, tt.want) || info.Source != tt.src || info.Origin != tt.origin {
			t.Errorf("%s = %+v from %v %q, want %+v from %v %q", info.Key, tt.got, info.Source, info.Origin, tt.want, tt.src, tt.origin)
		}
	}

	// Var.Override replaces the whole value; Tx.Patch text merges onto
	// the flag.
	if err := db.Override(t.Context(), mergeCfg{Port: 7}, "admin"); err != nil {
		t.Fatal(err)
	}
	if got := db.Load(); !reflect.DeepEqual(got, mergeCfg{Port: 7}) {
		t.Errorf("db overridden = %+v", got)
	}
	if err := patch(s, "db", "{port: 8, tags: {e: null}}", "admin"); err != nil {
		t.Fatal(err)
	}
	want := flagged
	want.Port, want.Tags = 8, map[string]int{"d": 0, "f": 1}
	if got := db.Load(); !reflect.DeepEqual(got, want) {
		t.Errorf("db overridden from text = %+v, want %+v (from the flag)", got, want)
	}
	if err := patch(s, "m", "{o: 1, f: null}", "admin"); err != nil {
		t.Fatal(err)
	}
	if got, want := m.Load(), map[string]int{"d": 0, "g": 1, "o": 1}; !reflect.DeepEqual(got, want) {
		t.Errorf("m overridden from text = %v, want %v (from the flag)", got, want)
	}
	if err := db.ClearOverride(t.Context(), "admin"); err != nil {
		t.Fatal(err)
	}
	if got := db.Load(); !reflect.DeepEqual(got, flagged) || db.Info().Source != SourceFlag {
		t.Errorf("db after clearing = %+v from %v", got, db.Info().Source)
	}
}

// TestTextMergeReload checks that a reload merges the environment and
// flags of a merging var onto the new files: the value follows the files
// while its source stays the environment or flag. A merged value that
// fails a check refuses the reload, naming the variable or flag.
func TestTextMergeReload(t *testing.T) {
	// Not parallel: t.Setenv.
	t.Setenv("TR_DB", "{port: 3}")
	t.Setenv("TR_LIST", "a, b")
	path := writeFile(t, "db: {host: a, port: 1}\nfl: {host: a}\nlist: [x]\n")
	var buf syncBuffer
	flags := newFlags()
	s := New(WithFiles(path), WithEnvPrefix("TR"), WithFlags(flags), WithLogger(textLogger(&buf, false)))
	noBad := Check(func(c mergeCfg) error {
		if c.Host == "bad" && c.Port != 0 {
			return errors.New("bad host")
		}
		return nil
	})
	db := s.Define("db", mergeCfg{}, "", Dynamic(), noBad)
	fl := s.Define("fl", mergeCfg{}, "", Dynamic(), noBad)
	list := s.Define("list", []string(nil), "", Dynamic())
	if err := flags.Parse([]string{"-fl={port: 2}"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var calls []mergeCfg
	db.Observe(context.Background(), func(ch Change[mergeCfg]) { calls = append(calls, ch.Value) })

	replaceFile(t, path, "db: {host: b, port: 1}\nfl: {host: b}\nlist: [y]\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	for _, tt := range []struct {
		v      *Var[mergeCfg]
		want   mergeCfg
		src    Source
		origin string
	}{
		{db, mergeCfg{Host: "b", Port: 3}, SourceEnv, "$TR_DB"},
		{fl, mergeCfg{Host: "b", Port: 2}, SourceFlag, "-fl"},
	} {
		if got, info := tt.v.Load(), tt.v.Info(); !reflect.DeepEqual(got, tt.want) || info.Source != tt.src || info.Origin != tt.origin {
			t.Errorf("%s = %+v from %v %q, want %+v from %v %q", tt.v.Key(), got, info.Source, info.Origin, tt.want, tt.src, tt.origin)
		}
	}
	if len(calls) != 2 || !reflect.DeepEqual(calls[1], mergeCfg{Host: "b", Port: 3}) {
		t.Errorf("observer calls %+v", calls)
	}
	if got := list.Load(); !slices.Equal(got, []string{"a", "b"}) || list.Info().Source != SourceEnv {
		t.Errorf("list = %q from %v, want the environment's", got, list.Info().Source)
	}
	logs := buf.String()
	for _, want := range []string{`msg="midflight: value changed" key=db value="{host: b, port: 3`, `source=env origin=$TR_DB`,
		`msg="midflight: value changed" key=fl value="{host: b, port: 2`, `msg="midflight: hidden value changed" key=list`} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs do not contain %q:\n%s", want, logs)
		}
	}
	if strings.Contains(logs, "hidden value changed\" key=db") || strings.Contains(logs, "hidden value changed\" key=fl") {
		t.Errorf("a change of the files under the environment or a flag is logged as hidden:\n%s", logs)
	}

	// The environment and flag merged onto these files fail a check, so
	// the reload changes nothing.
	for _, tt := range []struct{ file, want string }{
		{"db: {host: bad, port: 0}\nfl: {host: b}\n", "midflight: $TR_DB: db: bad host"},
		{"db: {host: b}\nfl: {host: bad}\n", "midflight: -fl: fl: bad host"},
	} {
		replaceFile(t, path, tt.file)
		err := s.Reload(t.Context())
		wantError(t, err, tt.want)
		if n := len(slices.Collect(Errors(err))); n != 1 {
			t.Errorf("%d errors, want 1: %v", n, err)
		}
		if got := db.Load(); !reflect.DeepEqual(got, mergeCfg{Host: "b", Port: 3}) {
			t.Errorf("db after a failed reload = %+v", got)
		}
		if got := fl.Load(); !reflect.DeepEqual(got, mergeCfg{Host: "b", Port: 2}) {
			t.Errorf("fl after a failed reload = %+v", got)
		}
	}
	if e, ok := errors.AsType[*Error](s.Reload(t.Context())); !ok || e.Key != "fl" || e.Source != SourceFlag || e.Origin != "-fl" {
		t.Errorf("error %#v, want one of the flag", e)
	}
}

// TestTextValues checks that text parses to the expected value for each
// supported type, that invalid text fails with a useful error, and that
// every value round-trips through its text form.
func TestTextValues(t *testing.T) {
	t.Parallel()
	check := func(t *testing.T, s *Set, key, text string, want any) {
		t.Helper()
		if err := patch(s, key, text, ""); err != nil {
			t.Errorf("Override(%q, %q): %v", key, text, err)
			return
		}
		got := infoOf(s, key).Value
		if goString(got) != goString(want) {
			t.Errorf("Override(%q, %q): value %#v, want %#v", key, text, got, want)
		}
	}
	s := New(WithLogger(discard))
	str := s.Define("str", "", "", Dynamic())
	s.Define("int", 0, "", Dynamic())
	s.Define("uint8", uint8(0), "", Dynamic())
	s.Define("float", 0.0, "", Dynamic())
	b := s.Define("bool", false, "", Dynamic())
	s.Define("duration", time.Duration(0), "", Dynamic())
	s.Define("strings", []string(nil), "", Dynamic())
	s.Define("map", map[string]int(nil), "", Dynamic())
	s.Define("point", point{}, "", Dynamic())
	s.Define("ptr", new(7), "", Dynamic())
	addr := s.Define("addr", netip.Addr{}, "", Dynamic())
	s.Define("any", any(nil), "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}

	check(t, s, "str", "123", "123")
	check(t, s, "str", " a: b # c ", " a: b # c ")
	check(t, s, "str", "", "")
	check(t, s, "str", "null", "null")
	check(t, s, "int", "8080", 8080)
	check(t, s, "int", "--- 2", 2)
	check(t, s, "int", " 0x10 ", 16)
	check(t, s, "uint8", "255", uint8(255))
	check(t, s, "float", "1.5", 1.5)
	check(t, s, "float", "2", 2.0)
	check(t, s, "bool", "true", true)
	check(t, s, "duration", "1m30s", 90*time.Second)
	check(t, s, "strings", "[a, b]", []string{"a", "b"})
	check(t, s, "map", "{x: 1}", map[string]int{"x": 1})
	check(t, s, "point", "{x: 1, y: 2}", point{1, 2})
	check(t, s, "ptr", "5", new(5))
	check(t, s, "addr", "10.0.0.1", netip.MustParseAddr("10.0.0.1"))
	check(t, s, "any", "[1, a]", []any{int64(1), "a"})

	for _, tt := range []struct{ key, text, want string }{
		{"int", "abc", `yaml: cannot unmarshal YAML string "abc" into Go int`},
		{"int", "1.5", "cannot unmarshal YAML number 1.5 into Go int"},
		{"int", "", "empty value"},
		{"int", "  ", "empty value"},
		{"int", "---", "empty value"},
		{"int", "...", "empty value"},
		{"int", "# x", "empty value"},
		{"int", "--- # x\n", "empty value"},
		{"uint8", "256", "cannot unmarshal"},
		{"bool", "yes", `cannot unmarshal YAML string "yes" into Go bool`},
		{"duration", "5", "Go time.Duration: use a unit, e.g. 5s"},
		{"point", "{x: 1, z: 2}", "unknown mapping key"},
		{"addr", "nope", "nope"},
		{"nokey", "1", `unknown key "nokey"`},
	} {
		if err := patch(s, tt.key, tt.text, ""); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("Override(%q, %q) = %v, want an error containing %q", tt.key, tt.text, err, tt.want)
		}
	}

	for info := range s.All() { // values round-trip through their text form
		e, _ := s.lookup(info.Key)
		text := fmt.Sprint(e) // Var.String
		v, err := parseText(e, text)
		if err != nil || goString(v) != goString(info.Value) {
			t.Errorf("%s: text %q parses as %#v, %v; want %#v", info.Key, text, v, err, info.Value)
		}
	}
	if got := str.String(); got != "null" {
		t.Errorf("String() = %q", got)
	}
	if got := b.String(); got != "true" {
		t.Errorf("String() = %q", got)
	}
	if got := addr.String(); got != "10.0.0.1" {
		t.Errorf("String() = %q", got)
	}
}

// TestFlagSyntaxHints checks the YAML syntax shown in the flag help of
// lists, mappings and structs, and that the flag of a list may be repeated.
func TestFlagSyntaxHints(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		hint string
		want string
	}{
		{syntaxHint[[]string](false), "YAML list, e.g. [a, b]"},
		{syntaxHint[[]string](true), "YAML list, e.g. [a, b]; repeat the flag to add items"},
		{syntaxHint[[]point](true), "YAML list, e.g. [a, b]; repeat the flag to add items"},
		{syntaxHint[[2]string](true), "YAML list, e.g. [a, b]"},
		{syntaxHint[map[string]int](true), "YAML mapping, e.g. {a: 1, b: 2}"},
		{syntaxHint[poolCfg](true), "YAML mapping of fields, e.g. {name: value}"},
		{syntaxHint[[]byte](true), ""},
		{syntaxHint[time.Duration](true), ""},
		{syntaxHint[time.Time](true), ""},
	} {
		if tt.hint != tt.want {
			t.Errorf("hint %q, want %q", tt.hint, tt.want)
		}
	}
}
