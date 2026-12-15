// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/netip"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// FuzzText sets the vars of several Sets of many types from the same text:
//   - as an override after Init (Tx.Patch, one Set.Update each);
//   - as a flag before Init, which Init applies;
//   - as a flag given twice;
//   - from the environment, read by Init;
//   - as a flag and an override before Init. For a struct or map the
//     override merges onto the flag, and merging the same text twice
//     changes nothing, so it must give the value of the override alone;
//   - with Tx.Apply after Init, from a patch of the text and from the
//     operation that Set.OnOverride and Set.Overrides gave for the first
//     override, which must replay it.
//
// Invariants: nothing panics. A rejected text changes nothing, and a flag
// changes nothing before Init. Every source reads the text the same way:
// an accepted text gives the same value through each, with its source and
// origin (a list flag given twice holds twice the items, another flag the
// value of one occurrence), and a rejected one the same error. The one
// exception is a text that the environment and Tx.Patch read as several
// items separated by commas (see splitsAtCommas): a flag reads it as one
// item (see checkOneItem). A text that is null (see base.nullText) sets
// nothing through every source: the var keeps its default, and Tx.Patch
// clears the override, of which there is none. The value survives a round
// trip through its text form. Errors of secret vars are redacted and do
// not show the text.
//
// For most types each Set also has the var that Set.Bind makes for a
// field bound from its usage tag (a Var[any], see Var.typ), made Dynamic.
// Its overrides must give the same values and errors as the typed var.
func FuzzText(f *testing.F) {
	seeds := []string{
		// Accepted by TestTextValues.
		"123", " a: b # c ", "", "null", "8080", "--- 2", " 0x10 ", "255",
		"1.5", "2", "true", "1m30s", "[a, b]", "{x: 1}", "{x: 1, y: 2}",
		"10.0.0.1", "[1, a]",
		// Rejected by TestTextValues.
		"abc", "  ", "---", "...", "# x", "--- # x\n", "256", "yes", "5",
		"{x: 1, z: 2}", "nope", "1",
		// Lists (TestTextLists).
		"a, b", "1,2,3", "1,,3", "1,x", "a,", "[a, 'b,c']", "[::1]:7970, [fd00::2]:7970,10.0.0.3:7970",
		"[::1]:7970", "[::1]", "[a, b", `["[::1]:7970"`, "[a]b, [c", " ~ ", "Null", "[[1], [2, 3]]",
		// Key-value pairs (TestKeyValuesText).
		"A=1", "C=x=y", "FEATURE_FLAGS=store,events", "=x", "[A=1, B=2]", "[A=1, nope]", "[A=1, 2]", " [A=1]",
		"A=1 # c", `["a=b\nc"]`, "{A: 1}", "[]", "a\x00=b",
		// YAML edge cases.
		"!!str 1", "&a 1", "*a", "&a [1, *a]", "[1, {a: b}]", "{a: [1, 2], b: {c: d}}",
		"0x10", "0o17", "-0x10", ".nan", ".NaN", ".inf", "-.inf", "-0", "-0.0",
		"1e309", "-1e309", "4.9e-324", "18446744073709551615", "-9223372036854775808",
		"~", "!!null", "null # c", "--- null", "!!null ''", "&a ~", "null\n---\nnull", "!!str null", "'null'",
		"!!int 1", "!!float 1", "!!binary aGk=", "'quoted'",
		"\"d\\u00e9\\x00\"", "|\n  block\n", ">\n  folded\n", "? a\n: 1", "a: 1\nb: 2",
		"- 1\n- 2", "%YAML 1.2\n--- 1", "--- 1\n--- 2", "{x: 1, x: 2}", "[", "{",
		"\ufeff1", "\t1", "1 # c", "\r\n", "a\x00b", "\x00", "\xff\xfe", "a\xc3",
		"DEBUG-4", "info+2", "ERROR+9223372036854775807", "::1", "fe80::1%eth0",
		"-2562047h47m16.854775808s", ".5s", "[redacted]", "invalid value",
		// Bools (TestBoolText).
		"t", "F", "True", "0", " 1 ", "tRUE",
		// Merge keys (TestMergeKeys).
		"{<<: {x: 1}}", "{'<<': 1}", "{\"<<\": {x: 1}}", "[{<<: {x: 1}}]", "<<: 1", "!!str <<",
		strings.Repeat("a", 1100), strings.Repeat("a: ", 400) + "1",
		"[" + strings.Repeat("1, ", 300) + "1]", strings.Repeat("[", 1000),
		strings.Repeat("- ", 100) + "1", strings.Repeat("1,", 300) + "1",
	}
	for _, text := range seeds {
		f.Add(text)
	}
	f.Fuzz(func(t *testing.T, text string) {
		t.Parallel()
		s, _, vars := newTextSet(t, true, nil)
		var reported opCalls
		s.OnOverride(t.Context(), reported.record)
		flagged, flagSet, flagVars := newTextSet(t, false, nil)
		repeated, rfs, repeatedVars := newTextSet(t, false, nil)
		patched, pfs, patchedVars := newTextSet(t, false, nil)
		overrides := make([]textResult, len(vars))
		flags := make([]error, len(vars))
		for i, tf := range vars {
			overrides[i] = checkOverride(t, s, tf, text)
			flags[i] = setFlag(t, flagSet, flagVars[i], text)
			checkRepeatedFlag(t, rfs, repeatedVars[i], text, flags[i])
		}
		checkTagged(t, vars, text, overrides)
		checkReported(t, s, &reported, overrides)
		for _, set := range []*Set{flagged, repeated} {
			if err := set.Init(t.Context()); err != nil {
				t.Fatalf("Init with the flags set to %q: %v", text, err)
			}
		}
		var items oneItems
		for i, tf := range flagVars {
			if !splitsAtCommas(tf, text) {
				checkFlag(t, tf, text, overrides[i], flags[i])
				checkRepeated(t, repeatedVars[i], text, overrides[i])
				continue
			}
			once := checkOneItem(t, tf, text, flags[i], &items)
			checkRepeated(t, repeatedVars[i], text, once)
		}
		checkEnv(t, vars, text, overrides)
		checkPatched(t, patched, pfs, patchedVars, text, overrides, flags)
		applied, _, appliedVars := newTextSet(t, true, nil)
		checkApply(t, applied, appliedVars, text, overrides)
	})
}

// checkReported checks that the Set.OnOverride function of s, which
// recorded its calls in reported, got one call per accepted override and
// one per clear that followed it, with the operation that Set.Overrides
// listed for it.
func checkReported(t *testing.T, s *Set, reported *opCalls, overrides []textResult) {
	t.Helper()
	syncSet(t, s)
	var want []opCall
	for _, r := range overrides {
		if r.err == nil && !r.none {
			want = append(want, opCall{"fuzz", []OverrideOp{r.op}}, opCall{"admin", []OverrideOp{clearOp(r.op.Key)}})
		}
	}
	reported.want(t, want...)
}

// checkApply sets every var of s, an initialized Set, from text with
// Tx.Apply, one Set.Update each. A patch must give the value or error of
// Tx.Patch. If that override was accepted, the operation that
// Set.Overrides gave for it must replay it to the same value, whatever its
// kind. A rejected text changes nothing.
func checkApply(t *testing.T, s *Set, vars []textVar, text string, overrides []textResult) {
	t.Helper()
	apply := func(op OverrideOp) error {
		return s.Update(context.Background(), "fuzz", func(tx *Tx) error {
			tx.Apply(op)
			return nil
		})
	}
	for i, tf := range vars {
		before := tf.e.state()
		err := apply(patchOp(tf.key, text))
		want := overrides[i]
		switch {
		case (err == nil) != (want.err == nil) || err != nil && err.Error() != want.err.Error():
			t.Errorf("Apply of a patch (%q, %q): %v; Tx.Patch gives %v", tf.key, text, err, want.err)
		case err != nil:
			if tf.e.state() != before {
				t.Errorf("Apply of a patch (%q, %q) failed but changed the value: %v", tf.key, text, err)
			}
		case want.none:
			if tf.e.state() != before {
				t.Errorf("Apply of a patch (%q, %q), which sets nothing, changed the value", tf.key, text)
			}
		default:
			checkApplied(t, tf, text, SourceOverride, "fuzz")
			if goString(tf.value()) != goString(want.value) {
				t.Errorf("Apply of a patch (%q, %q) gives %s, Tx.Patch %s", tf.key, text, goString(tf.value()), goString(want.value))
			}
		}
		if err := clearKey(s, tf.key, "admin"); err != nil {
			t.Fatalf("ClearOverride(%q): %v", tf.key, err)
		}
		if want.err != nil || want.none {
			continue
		}
		if err := apply(want.op); err != nil {
			t.Errorf("Apply of %+v, the override of %q: %v", want.op, text, err)
			continue
		}
		checkApplied(t, tf, text, SourceOverride, "fuzz")
		if goString(tf.value()) != goString(want.value) {
			t.Errorf("Apply of %+v, the override of %q, gives %s, Tx.Patch %s", want.op, text, goString(tf.value()), goString(want.value))
		}
	}
}

// checkPatched sets both the flag and an override from text on the vars of
// s, before Init, where flag and override (after Init, in another Set)
// accepted it. After Init each override must give the value it gave alone:
// for a struct or map it merges onto the flag's value from the same text,
// and for other vars it replaces it.
func checkPatched(t *testing.T, s *Set, flagSet *flag.FlagSet, vars []textVar, text string, overrides []textResult, flags []error) {
	t.Helper()
	for i, tf := range vars {
		if overrides[i].err != nil || flags[i] != nil {
			continue
		}
		if err := flagSet.Set(tf.key, text); err != nil {
			t.Fatalf("flag %s set to %q: %v, accepted in another Set", tf.key, text, err)
		}
		if err := patch(s, tf.key, text, "fuzz"); err != nil {
			t.Errorf("Override(%q, %q) before Init: %v, accepted after Init", tf.key, text, err)
		}
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatalf("Init with the flags and overrides set to %q: %v", text, err)
	}
	for i, tf := range vars {
		if overrides[i].err != nil || flags[i] != nil {
			continue
		}
		if overrides[i].none {
			if src := entryInfo(tf.e).Source; src != SourceDefault {
				t.Errorf("%s set to %q, which sets nothing, as a flag and an override: source %v", tf.key, text, src)
			}
			continue
		}
		checkApplied(t, tf, text, SourceOverride, "fuzz")
		if goString(tf.value()) != goString(overrides[i].value) {
			t.Errorf("%s set to %q as a flag and an override: %s, the override alone %s", tf.key, text,
				goString(tf.value()), goString(overrides[i].value))
		}
	}
}

// A textVar is a var of newTextSet, with typed access to its value.
type textVar struct {
	key    string
	secret bool
	isText bool
	e      entry
	value  func() any    // the current value
	text   func() string // the current value as text, even if secret
}

// newTextSet returns a Set with vars of many types and its parsed
// FlagSet, and initializes the Set if initialize is true. If lookup is not
// nil, it gives the environment variables of the vars (named FUZZ_KEY),
// which Init reads.
func newTextSet(t *testing.T, initialize bool, lookup func(name string) (string, bool)) (*Set, *flag.FlagSet, []textVar) {
	t.Helper()
	flags := newFlags()
	prefix := ""
	if lookup != nil {
		prefix = "FUZZ"
	}
	s := New(WithFlags(flags), WithEnvPrefix(prefix), WithLogger(discard),
		WithLookupEnv(lookup))
	var vars []textVar
	addTextVar(s, &vars, "str", "")
	addTextVar(s, &vars, "int", 0)
	addTextVar(s, &vars, "uint8", uint8(0))
	addTextVar(s, &vars, "float", 0.0)
	addTextVar(s, &vars, "bool", false)
	addTextVar(s, &vars, "duration", time.Duration(0))
	addTextVar(s, &vars, "strings", []string(nil))
	addTextVar(s, &vars, "ints", []int(nil))
	addTextVar(s, &vars, "addrs", []netip.AddrPort(nil))
	addTextVar(s, &vars, "lists", [][]int(nil))
	addTextVar(s, &vars, "bytes", []byte(nil))
	addTextVar(s, &vars, "map", map[string]int(nil))
	addTextVar(s, &vars, "point", point{})
	addTextVar(s, &vars, "ptr", new(7))
	addTextVar(s, &vars, "addr", netip.Addr{})
	addTextVar(s, &vars, "level", slog.LevelInfo)
	addTextVar(s, &vars, "any", any(nil))
	addTextVar(s, &vars, "env", KeyValues(nil))
	addTextVar(s, &vars, "secret.int", 0, Secret(), Between(0, 100))
	addTextVar(s, &vars, "secret.str", "", Secret())
	addTextVar(s, &vars, "secret.list", []int(nil), Secret())
	addTextVar(s, &vars, "secret.env", KeyValues(nil), Secret())
	for _, tf := range slices.Clone(vars) {
		if v := tf.value(); !tf.secret && v != nil {
			addTaggedVar(s, &vars, tf.key, v)
		}
	}
	if err := flags.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if initialize {
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	return s, flags, vars
}

func addTextVar[T any](s *Set, vars *[]textVar, key string, def T, opts ...VarOption) {
	f := s.Define(key, def, "", append(opts, Dynamic())...)
	*vars = append(*vars, textVar{
		key:    key,
		secret: f.secret,
		isText: f.isText,
		e:      f,
		value:  func() any { return f.Load() },
		text: func() string {
			if f.secret {
				return formatText(f.Load(), f.isText, s.yamlOptions())
			}
			return f.String()
		},
	})
}

// taggedPrefix is the first name of the keys of the vars of addTaggedVar.
const taggedPrefix = "tagged."

// addTaggedVar adds the var that Set.Bind makes for a field of def's type
// bound from its usage tag, made Dynamic. Its key is taggedPrefix + of,
// where of is the key of the typed var of newTextSet.
func addTaggedVar(s *Set, vars *[]textVar, of string, def any) {
	key := taggedPrefix + of
	f := s.define(key, def, "", varOptions[any]{dynamic: true}, reflect.TypeOf(def))
	*vars = append(*vars, textVar{
		key:    key,
		isText: f.isText,
		e:      f,
		value:  func() any { return f.Load() },
		text:   f.String,
	})
}

// checkTagged checks that the overrides of the vars of addTaggedVar gave
// the same values and errors as those of the typed vars.
func checkTagged(t *testing.T, vars []textVar, text string, overrides []textResult) {
	t.Helper()
	index := make(map[string]int)
	for i, tf := range vars {
		index[tf.key] = i
	}
	for i, tf := range vars {
		key, ok := strings.CutPrefix(tf.key, taggedPrefix)
		if !ok {
			continue
		}
		got, want := overrides[i], overrides[index[key]]
		if (got.err == nil) != (want.err == nil) || got.err != nil && strings.ReplaceAll(got.err.Error(), tf.key, key) != want.err.Error() ||
			got.none != want.none || goString(got.value) != goString(want.value) {
			t.Errorf("Override(%q, %q) = %s, %v; the var of the type gives %s, %v", tf.key, text, goString(got.value), got.err, goString(want.value), want.err)
		}
	}
}

// A textResult is the outcome of an override: its error, none if the text
// set nothing (it is null), or its value and its operation as
// Set.Overrides lists it.
type textResult struct {
	err   error
	none  bool
	value any
	op    OverrideOp
}

// checkOverride sets the var tf from text as an override, checks the
// result and clears the override.
func checkOverride(t *testing.T, s *Set, tf textVar, text string) textResult {
	t.Helper()
	prefix := "midflight: " + tf.key + ": "
	before := tf.e.state()
	var r textResult
	r.err = patch(s, tf.key, text, "fuzz")
	switch {
	case r.err != nil:
		if tf.e.state() != before {
			t.Errorf("Override(%q, %q) failed but changed the value: %v", tf.key, text, r.err)
		}
		checkRedacted(t, tf, text, prefix, r.err)
	case tf.e.common().nullText(text):
		// It clears the override, of which there is none. The text must be
		// a YAML null, which the var reads as its zero value.
		r.none = true
		if tf.e.state() != before || len(s.Overrides()) > 0 {
			t.Errorf("Override(%q, %q), which sets nothing, changed the value or made an override", tf.key, text)
		}
		if v, err := parseText(tf.e, text); err != nil || reflect.ValueOf(v).IsValid() && !reflect.ValueOf(v).IsZero() {
			t.Errorf("%s: %q sets nothing, but reads as %s, %v, not the zero value", tf.key, text, goString(v), err)
		}
	default:
		checkApplied(t, tf, text, SourceOverride, "fuzz")
		// Keep the value, not its text, so that values holding unique
		// handles (the zone of a netip.Addr) keep the same handle.
		r.value = tf.value()
		ops := s.Overrides()
		if len(ops) != 1 || ops[0].Key != tf.key || ops[0].Clear || ops[0].Patch != (tf.e.common().merge) {
			t.Fatalf("Override(%q, %q): Overrides() = %+v", tf.key, text, ops)
		}
		r.op = ops[0]
	}
	if err := clearKey(s, tf.key, "admin"); err != nil {
		t.Fatalf("ClearOverride(%q): %v", tf.key, err)
	}
	// Empty text is an error for values not read as text.
	if !tf.isText && strings.Trim(text, " \t\r\n") == "" && r.err == nil {
		t.Errorf("Override(%q, %q) accepted empty text", tf.key, text)
	}
	return r
}

// setFlag sets the flag of tf from text before Init and returns its
// error. The value stays the default until Init.
func setFlag(t *testing.T, flags *flag.FlagSet, tf textVar, text string) error {
	t.Helper()
	before := tf.e.state()
	err := flags.Set(tf.key, text)
	if tf.e.state() != before {
		t.Errorf("flag %s set to %q before Init changed the value: %v", tf.key, text, err)
	}
	if err != nil {
		checkRedacted(t, tf, text, "", err)
	}
	return err
}

// checkRepeatedFlag sets the flag of tf from text twice before Init and
// checks that each occurrence gives flagErr, the error of the flag given
// once. Each occurrence of a list flag adds items, so the second could
// fail a check of the var, but newTextSet has no checks on lists.
func checkRepeatedFlag(t *testing.T, flags *flag.FlagSet, tf textVar, text string, flagErr error) {
	t.Helper()
	for i := range 2 {
		err := setFlag(t, flags, tf, text)
		if (err == nil) != (flagErr == nil) || err != nil && err.Error() != flagErr.Error() {
			t.Errorf("flag %s set to %q, occurrence %d: error %v, want %v", tf.key, text, i+1, err, flagErr)
		}
	}
}

// checkRepeated checks tf after Init applied its flag, given twice with
// text, against the override. A list flag holds the items of both
// occurrences, any other flag the value of the last one (for KeyValues,
// the pairs of the second occurrence replace the same ones).
func checkRepeated(t *testing.T, tf textVar, text string, override textResult) {
	t.Helper()
	if override.err != nil || override.none {
		if src := entryInfo(tf.e).Source; src != SourceDefault {
			t.Errorf("flag %s given twice as %q failed or set nothing, but Init applied a value from %v", tf.key, text, src)
		}
		return
	}
	checkApplied(t, tf, text, SourceFlag, "-"+tf.key)
	want := override.value
	if b := tf.e.common(); b.repeat && !b.pairs {
		v := reflect.ValueOf(override.value)
		want = reflect.AppendSlice(v, v).Interface()
	}
	if goString(tf.value()) != goString(want) {
		t.Errorf("flag %s given twice as %q gives %s, want %s", tf.key, text, goString(tf.value()), goString(want))
	}
}

// checkEnv sets every var of a new Set from text through its environment
// variable and checks the errors and values of Init against overrides, the
// results for vars. An empty variable is ignored, as if unset.
func checkEnv(t *testing.T, vars []textVar, text string, overrides []textResult) {
	t.Helper()
	all := func(string) (string, bool) { return text, true }
	s, _, envVars := newTextSet(t, false, all)
	err := s.Init(t.Context())
	failed := make(map[string]bool)
	for _, e := range slices.Collect(Errors(err)) {
		i := slices.IndexFunc(vars, func(tf textVar) bool { return tf.key == e.Key })
		if i < 0 || e.Source != SourceEnv || e.Origin != "$"+envVars[i].e.common().env {
			t.Errorf("$FUZZ_* set to %q: unexpected error %v", text, e)
			continue
		}
		failed[e.Key] = true
		checkRedacted(t, envVars[i], text, "", e.Err)
		if o := overrides[i].err; o == nil || o.Error() != "midflight: "+e.Key+": "+e.Err.Error() {
			t.Errorf("%s set to %q: Override error %v, env error %q", e.Key, text, o, e.Err)
		}
	}
	// Check the values of the accepted variables in a Set that reads only
	// those.
	accepted := make(map[string]bool) // by environment variable
	s, _, envVars = newTextSet(t, false, func(name string) (string, bool) { return text, accepted[name] })
	for _, tf := range envVars {
		accepted[tf.e.common().env] = !failed[tf.key]
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatalf("Init with the accepted environment variables set to %q: %v", text, err)
	}
	for i, tf := range envVars {
		switch {
		case text == "" || overrides[i].none:
			if src := entryInfo(tf.e).Source; src != SourceDefault {
				t.Errorf("%s set to %q, an empty or null variable: source %v", tf.key, text, src)
			}
		case failed[tf.key]:
		case overrides[i].err != nil:
			t.Errorf("%s set to %q: Override error %v, env accepted", tf.key, text, overrides[i].err)
		default:
			checkApplied(t, tf, text, SourceEnv, "$"+tf.e.common().env)
			if goString(tf.value()) != goString(overrides[i].value) {
				t.Errorf("%s set to %q: Override gives %s, env %s", tf.key, text, goString(overrides[i].value), goString(tf.value()))
			}
		}
	}
}

// checkFlag checks tf after Init applied its flag, set from text with the
// error flagErr, against the override.
func checkFlag(t *testing.T, tf textVar, text string, override textResult, flagErr error) {
	t.Helper()
	prefix := "midflight: " + tf.key + ": "
	if override.none {
		if src := entryInfo(tf.e).Source; flagErr != nil || src != SourceDefault {
			t.Errorf("flag %s set to %q, which sets nothing: error %v, source %v", tf.key, text, flagErr, src)
		}
		return
	}
	if flagErr == nil {
		checkApplied(t, tf, text, SourceFlag, "-"+tf.key)
	} else if src := entryInfo(tf.e).Source; src != SourceDefault {
		t.Errorf("flag %s set to %q failed but Init applied a value from %v", tf.key, text, src)
	}
	// The text is parsed the same way on both paths.
	switch {
	case (override.err == nil) != (flagErr == nil):
		t.Errorf("%s set to %q: Override error %v, flag error %v", tf.key, text, override.err, flagErr)
	case override.err != nil && override.err.Error() != prefix+flagErr.Error():
		t.Errorf("%s set to %q: Override error %q, flag error %q", tf.key, text, override.err, flagErr)
	case override.err == nil && goString(tf.value()) != goString(override.value):
		t.Errorf("%s set to %q: Override gives %s, flag %s", tf.key, text, goString(override.value), goString(tf.value()))
	}
}

// splitsAtCommas reports whether the environment and Tx.Patch read text,
// as the value of tf, as items separated by commas, more than one, where
// a flag reads it as one item (see Var.parseList): text that holds a
// comma, for a list of simple values, unless it is null or a valid YAML
// list.
func splitsAtCommas(tf textVar, text string) bool {
	return tf.e.common().commas && strings.Contains(text, ",") && !isNull(text) &&
		(!isListText(text) || syntaxError(text) != nil)
}

// oneItems holds an initialized Set like that of the vars of FuzzText,
// made on first use, which checkOneItem overrides with YAML lists of one
// item.
type oneItems struct {
	s    *Set
	vars map[string]textVar
}

// checkOneItem checks tf after Init applied its flag, set from text with
// the error flagErr, where the environment and Tx.Patch read text as
// several items (see splitsAtCommas). It returns the result of the flag,
// as that of an override. An accepted flag gives a list of one item. For
// a list of text values (strings and encoding.TextUnmarshaler types), and
// text that does not start with "[", that item is the text trimmed of
// spaces: the flag must be accepted if and only if Tx.Patch accepts the
// YAML list of that item quoted, and give the same value.
func checkOneItem(t *testing.T, tf textVar, text string, flagErr error, items *oneItems) textResult {
	t.Helper()
	r := textResult{err: flagErr}
	if flagErr == nil {
		checkApplied(t, tf, text, SourceFlag, "-"+tf.key)
		r.value = tf.value()
		if n := reflect.ValueOf(r.value).Len(); n != 1 {
			t.Errorf("flag %s set to %q gives %d items, want 1: %s", tf.key, text, n, goString(r.value))
		}
	} else if src := entryInfo(tf.e).Source; src != SourceDefault {
		t.Errorf("flag %s set to %q failed but Init applied a value from %v", tf.key, text, src)
	}
	quoted, err := yamltext.AppendQuote(nil, strings.TrimSpace(text))
	if err != nil || isListText(text) || !isTextType(reflect.TypeOf(tf.value()).Elem()) {
		return r
	}
	if items.s == nil {
		var vars []textVar
		items.s, _, vars = newTextSet(t, true, nil)
		items.vars = make(map[string]textVar)
		for _, v := range vars {
			items.vars[v.key] = v
		}
	}
	list := "[" + string(quoted) + "]"
	want := checkOverride(t, items.s, items.vars[tf.key], list)
	switch {
	case (want.err == nil) != (flagErr == nil):
		t.Errorf("flag %s set to %q: error %v; Tx.Patch of %q gives %v", tf.key, text, flagErr, list, want.err)
	case flagErr == nil && goString(r.value) != goString(want.value):
		t.Errorf("flag %s set to %q gives %s; Tx.Patch of %q gives %s", tf.key, text, goString(r.value), list, goString(want.value))
	}
	return r
}

// checkApplied checks the source and origin of tf, set from text, and
// that its value survives a round trip through its text form.
func checkApplied(t *testing.T, tf textVar, text string, src Source, origin string) {
	t.Helper()
	info := entryInfo(tf.e)
	if info.Source != src || info.Origin != origin {
		t.Errorf("%s set to %q: source %v, origin %q; want %v, %q", tf.key, text, info.Source, info.Origin, src, origin)
	}
	if tf.secret && info.Value != nil {
		t.Errorf("%s set to %q: Info shows the secret value", tf.key, text)
	}
	want := tf.value()
	formatted := tf.text()
	v, err := parseText(tf.e, formatted)
	if err != nil || !roundTrips(v, want) {
		t.Errorf("%s set to %q: text %q parses as %s, %v; want %s", tf.key, text, formatted, goString(v), err, goString(want))
	}
}

// roundTrips reports whether got, read from the text form of want, is the
// same value.
func roundTrips(got, want any) bool { return goString(got) == goString(want) }

// redactedError matches the error of a rejected secret value, after the
// prefix that Tx.Patch adds: redacted, or the reason of a check of the
// package (secret.int has Between(0, 100)), which shows no value.
var redactedError = regexp.MustCompile(`^(?:(?:yaml: line [1-9][0-9]*, column [1-9][0-9]*: )?invalid value \(redacted\)|must be between 0 and 100)$`)

// checkRedacted checks that err, an error of a secret var after prefix,
// is redacted and does not show text.
func checkRedacted(t *testing.T, tf textVar, text, prefix string, err error) {
	t.Helper()
	if !tf.secret {
		return
	}
	msg, ok := strings.CutPrefix(err.Error(), prefix)
	m := redactedError.FindString(msg)
	if !ok || m == "" {
		t.Errorf("%s set to %q: error %q is not redacted", tf.key, text, err)
	}
	fixed := prefix + m
	if len(text) >= 4 && !strings.Contains(fixed, text) && strings.Contains(err.Error(), text) {
		t.Errorf("%s set to %q: error %q shows the text", tf.key, text, err)
	}
}

// goString returns v in Go syntax, as %#v does, but shows what a non-nil
// pointer points to rather than its address.
func goString(v any) string {
	if rv := reflect.ValueOf(v); rv.Kind() == reflect.Pointer && !rv.IsNil() {
		return "&" + goString(rv.Elem().Interface())
	}
	return fmt.Sprintf("%#v", v)
}
