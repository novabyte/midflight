// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yaml

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// Types for the duplicate key tests. No other test uses them, so their
// struct field caches start cold.
type (
	dupPlain struct {
		A int       `yaml:"a"`
		B int       `yaml:"b"`
		N *dupPlain `yaml:"n"`
	}
	dupFold struct {
		FooBar int
		Baz    int `yaml:",nocase"`
		Qux    int `yaml:",strictcase"`
	}
	dupNaming struct {
		FooBar int
		UserID int
		Inner  struct{ MaxConns int }
	}
	dupUnknownMap struct {
		A    int            `yaml:"a"`
		Rest map[string]any `yaml:",unknown"`
	}
	dupUnknownValue struct {
		A    int            `yaml:"a"`
		Rest yamltext.Value `yaml:",unknown"`
	}
	dupEmbedded struct {
		dupPlain
		C int `yaml:"c"`
	}
)

// dupManyFields returns a struct type with more than 64 fields, whose IDs
// do not fit in the low word of a uintSet.
func dupManyFields() reflect.Type {
	fields := make([]reflect.StructField, 80)
	for i := range fields {
		fields[i] = reflect.StructField{Name: "F" + strconv.Itoa(i), Type: reflect.TypeFor[int]()}
	}
	return reflect.StructOf(fields)
}

// withDecoderKeys runs f with the duplicate key check of the semantic layer
// replaced by that of the Decoder if decoder is set.
func withDecoderKeys(decoder bool, f func()) {
	defer func(v bool) { trustDecoderKeys = v }(trustDecoderKeys)
	trustDecoderKeys = !decoder
	f()
}

// TestTrustedKeys checks that the semantic layer, when the Decoder leaves
// duplicate keys of structs and string-keyed maps to it, reports them as
// the Decoder would: same error, message, position, partial result and
// later sticky error.
func TestTrustedKeys(t *testing.T) {
	keys := []string{
		"a", "A", "b", "!!str a", "! a", "!t a", "!u a", `"a"`, "x", "!t x",
		"FooBar", "foobar", "!t FooBar", "BAZ", "baz", "user_id", "F70", "f70", "1",
	}
	if testing.Short() || raceEnabled {
		keys = []string{"a", "!!str a", "!t a", "x", "FooBar", "foobar", "baz", "F70"}
	}
	var inputs []string
	for _, k1 := range keys {
		for _, k2 := range keys {
			inputs = append(inputs,
				k1+": 1\n"+k2+": 2\n",
				"{"+k1+": 1, b: 3, "+k2+": 2}",
			)
		}
		inputs = append(inputs, k1+": 1\nb: 2\n"+k1+": 3\n")
	}
	inputs = append(inputs,
		"&k a: 1\n*k : 2\n",
		"&k a: 1\nb: 2\n*k : 2\n",
		"a: &m {a: 1}\nn: *m\nb: 2\nn: 3\n",
		"n: {a: 1, a: 2}\n",
		"n: {a: 1, b: {}, !t a: 2}\n",
		"a: 1\nn: {a: 1}\na: 2\n",
		"a: 1\na: 2\na: 3\n",
		"x: 1\ny: 2\n!t x: 3\nx: 4\n",
		"a:\na:\n",
		"? a\n? a\n",
		"a: 1\n[a]: 2\n",
	)
	manyFields := dupManyFields()
	targets := []func() any{
		func() any { return new(dupPlain) },
		func() any { return new(dupFold) },
		func() any { return new(dupNaming) },
		func() any { return new(dupUnknownMap) },
		func() any { return &dupUnknownMap{Rest: map[string]any{"x": 0}} },
		func() any { return new(dupUnknownValue) },
		func() any { return new(dupEmbedded) },
		func() any { return reflect.New(manyFields).Interface() },
		func() any { return new(map[string]any) },
		func() any { return new(any) },
		func() any { return new(map[string]int) },
		func() any { return &map[string]int{"a": 5, "x": 6} },
		func() any { return new(map[string]map[string]int) },
		func() any { return new([]map[string]any) },
	}
	optionSets := map[string][]Options{
		"Default":           nil,
		"CaseInsensitive":   {MatchCaseInsensitiveKeys(true)},
		"LowerCamelCaseCI":  {KeyNaming(LowerCamelCase), MatchCaseInsensitiveKeys(true)},
		"AllowDuplicates":   {yamltext.AllowDuplicateKeys(true)},
		"RejectUnknownKeys": {RejectUnknownKeys(true)},
		"NoExpand":          {yamltext.ExpandAliases(false)},
	}
	var trusted, checked int
	for name, opts := range optionSets {
		for _, newTarget := range targets {
			typ := reflect.TypeOf(newTarget()).Elem()
			for _, in := range inputs {
				if typ.Kind() == reflect.Slice {
					in = "- " + strings.ReplaceAll(strings.TrimSuffix(in, "\n"), "\n", "\n  ") + "\n"
				}
				run := func(decoder bool) (out any, err, sticky error) {
					withDecoderKeys(decoder, func() {
						out = newTarget()
						err = Unmarshal([]byte(in), out, opts...)
						// The same through a Decoder of the caller, which
						// must report the error again.
						dec := yamltext.NewDecoder(strings.NewReader(in), opts...)
						out2 := newTarget()
						if err2 := UnmarshalDecode(dec, out2); fmt.Sprint(err2) != fmt.Sprint(err) {
							t.Errorf("%s/%v/%q: UnmarshalDecode error = %v, Unmarshal error = %v", name, typ, in, err2, err)
						}
						if err != nil {
							_, sticky = dec.ReadToken()
						}
					})
					return out, err, sticky
				}
				gotOut, gotErr, gotSticky := run(false)
				wantOut, wantErr, wantSticky := run(true)
				checked++
				if errors.Is(gotErr, yamltext.ErrDuplicateKey) {
					trusted++
				}
				if fmt.Sprintf("%T %v", gotErr, gotErr) != fmt.Sprintf("%T %v", wantErr, wantErr) {
					t.Errorf("%s/%v/%q:\n got error %T %v\nwant error %T %v", name, typ, in, gotErr, gotErr, wantErr, wantErr)
					continue
				}
				if errors.Is(gotErr, yamltext.ErrDuplicateKey) != errors.Is(wantErr, yamltext.ErrDuplicateKey) {
					t.Errorf("%s/%v/%q: errors.Is(ErrDuplicateKey) differs: %v", name, typ, in, gotErr)
				}
				gl, gc, gp, gok := Position(gotErr)
				wl, wc, wp, wok := Position(wantErr)
				if gl != wl || gc != wc || gp != wp || gok != wok {
					t.Errorf("%s/%v/%q: Position = %d:%d %q %v, want %d:%d %q %v", name, typ, in, gl, gc, gp, gok, wl, wc, wp, wok)
				}
				// After another error, the Decoder no longer checks the
				// keys of a mapping it left to the semantic layer, as
				// jsontext does after json/v2 disables a namespace.
				var se *yamltext.SyntacticError
				isDup := errors.As(wantErr, &se) && errors.Is(se, yamltext.ErrDuplicateKey)
				if isDup && fmt.Sprint(gotSticky) != fmt.Sprint(wantSticky) {
					t.Errorf("%s/%v/%q: error after the failed call = %v, want %v", name, typ, in, gotSticky, wantSticky)
				}
				if !reflect.DeepEqual(gotOut, wantOut) {
					t.Errorf("%s/%v/%q: result = %#v, want %#v", name, typ, in, gotOut, wantOut)
				}
			}
		}
	}
	if trusted == 0 {
		t.Errorf("none of the %d inputs reported a duplicate key", checked)
	}
}

// TestTrustedKeyErrors pins the errors for duplicate keys that the
// semantic layer detects in place of the Decoder.
func TestTrustedKeyErrors(t *testing.T) {
	tests := []struct {
		name   string
		in     string
		out    any
		opts   []Options
		want   string
		syntax bool // a SyntacticError, as the Decoder reports it
	}{
		{"Struct", "a: 1\nb: 2\na: 3\n", new(dupPlain), nil,
			`yaml: line 3, column 1: duplicate mapping key "a" (at "/a")`, true},
		{"StructImpliedTags", "a: 1\n!!str a: 2\n", new(dupPlain), nil,
			`yaml: line 2, column 1: duplicate mapping key "a" (at "/a")`, true},
		{"StructNested", "n:\n  b: 1\n  b: 2\n", new(dupPlain), nil,
			`yaml: line 3, column 3: duplicate mapping key "b" (at "/n/b")`, true},
		{"StructSameCustomTag", "!t a: 1\n!t a: 2\n", new(dupPlain), nil,
			`yaml: line 2, column 1: duplicate mapping key "a" (at "/a")`, true},
		{"StructCustomTag", "a: 1\n!t a: 2\n", new(dupPlain), nil,
			`yaml: line 2, column 1: cannot unmarshal YAML string into Go yaml.dupPlain: duplicate mapping key (at "/a")`, false},
		{"StructCustomTagFirst", "!t a: 1\na: 2\n", new(dupPlain), nil,
			`yaml: line 2, column 1: cannot unmarshal YAML string into Go yaml.dupPlain: duplicate mapping key (at "/a")`, false},
		{"StructUnknown", "x: 1\na: 2\nx: 3\n", new(dupPlain), nil,
			`yaml: line 3, column 1: duplicate mapping key "x" (at "/x")`, true},
		{"StructFolded", "foobar: 1\nfoobar: 2\n", new(dupFold), []Options{MatchCaseInsensitiveKeys(true)},
			`yaml: line 2, column 1: duplicate mapping key "foobar" (at "/foobar")`, true},
		{"StructFoldedDistinct", "FooBar: 1\nfoobar: 2\n", new(dupFold), []Options{MatchCaseInsensitiveKeys(true)},
			`yaml: line 2, column 1: cannot unmarshal YAML string into Go yaml.dupFold: duplicate mapping key (at "/foobar")`, false},
		{"StructNocase", "BAZ: 1\nbaz: 2\n", new(dupFold), nil,
			`yaml: line 2, column 1: cannot unmarshal YAML string into Go yaml.dupFold: duplicate mapping key (at "/baz")`, false},
		{"StructNocaseSame", "BAZ: 1\nBAZ: 2\n", new(dupFold), nil,
			`yaml: line 2, column 1: duplicate mapping key "BAZ" (at "/BAZ")`, true},
		{"StructKeyNaming", "user_id: 1\nuser_id: 2\n", new(dupNaming), []Options{KeyNaming(SnakeCase)},
			`yaml: line 2, column 1: duplicate mapping key "user_id" (at "/user_id")`, true},
		{"StructUnknownMap", "x: 1\nx: 2\n", new(dupUnknownMap), nil,
			`yaml: line 2, column 1: duplicate mapping key "x" (at "/x")`, true},
		{"StructUnknownValue", "x: 1\nx: 2\n", new(dupUnknownValue), nil,
			`yaml: line 2, column 1: duplicate mapping key "x" (at "/x")`, true},
		{"StructManyFields", "F70: 1\nF70: 2\n", reflect.New(dupManyFields()).Interface(), nil,
			`yaml: line 2, column 1: duplicate mapping key "F70" (at "/F70")`, true},
		{"MapStringAny", "a: 1\nb: 2\na: 3\n", new(map[string]any), nil,
			`yaml: line 3, column 1: duplicate mapping key "a" (at "/a")`, true},
		{"Any", "{a: 1, ! a: 2}", new(any), nil,
			`yaml: line 1, column 8: duplicate mapping key "a" (at "/a")`, true},
		{"AnyCustomTag", "a: 1\n!t a: 2\n", new(any), nil,
			`yaml: line 2, column 1: cannot unmarshal YAML string into Go map[string]interface {}: duplicate mapping key (at "/a")`, false},
		{"AnySameCustomTag", "!t a: 1\n!t a: 2\n", new(any), nil,
			`yaml: line 2, column 1: duplicate mapping key "a" (at "/a")`, true},
		{"MapString", "a: 1\na: 2\n", new(map[string]int), nil,
			`yaml: line 2, column 1: duplicate mapping key "a" (at "/a")`, true},
		{"MapStringMerge", "b: 1\na: 2\nb: 3\n", &map[string]int{"b": 0}, nil,
			`yaml: line 3, column 1: duplicate mapping key "b" (at "/b")`, true},
		{"Alias", "&k a: 1\n*k : 2\n", new(dupPlain), nil,
			`yaml: line 2, column 1: duplicate mapping key "a" (at "/a")`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Unmarshal([]byte(tt.in), tt.out, tt.opts...)
			if err == nil || err.Error() != tt.want {
				t.Fatalf("error = %v\nwant    %s", err, tt.want)
			}
			if !errors.Is(err, yamltext.ErrDuplicateKey) {
				t.Errorf("error %v does not match ErrDuplicateKey", err)
			}
			if _, ok := err.(*yamltext.SyntacticError); ok != tt.syntax {
				t.Errorf("error type = %T", err)
			}
		})
	}
}

// TestTrustedKeysAllowed checks that AllowDuplicateKeys accepts duplicate
// keys, and the later value wins.
func TestTrustedKeysAllowed(t *testing.T) {
	opt := yamltext.AllowDuplicateKeys(true)
	var s dupPlain
	if err := Unmarshal([]byte("a: 1\na: 2\n!t a: 3\nb: 4\n"), &s, opt); err != nil || s.A != 3 || s.B != 4 {
		t.Errorf("struct = %+v, %v", s, err)
	}
	var m map[string]any
	if err := Unmarshal([]byte("a: 1\na: 2\n!t a: 3\n"), &m, opt); err != nil || m["a"] != int64(3) {
		t.Errorf("map = %v, %v", m, err)
	}
	dec := yamltext.NewDecoder(strings.NewReader("a: 1\na: 2\n"), opt)
	if err := UnmarshalDecode(dec, &m); err != nil || m["a"] != int64(2) {
		t.Errorf("UnmarshalDecode = %v, %v", m, err)
	}
}

// TestMarshalUniqueKeys checks the keys written without the duplicate key
// check of the Encoder.
func TestMarshalUniqueKeys(t *testing.T) {
	// Distinct invalid UTF-8 strings may become equal once replaced.
	m := map[string]int{"a\xff": 1, "a\xfe": 2}
	for _, in := range []any{m, map[string]any{"a\xff": 1, "a\xfe": 2}} {
		if _, err := Marshal(in, yamltext.AllowInvalidUTF8(true)); !errors.Is(err, yamltext.ErrDuplicateKey) {
			t.Errorf("Marshal(%T) error = %v, want a duplicate key", in, err)
		}
		if _, err := Marshal(in, yamltext.AllowInvalidUTF8(true), Deterministic(true)); !errors.Is(err, yamltext.ErrDuplicateKey) {
			t.Errorf("Marshal(%T, Deterministic) error = %v, want a duplicate key", in, err)
		}
		if _, err := Marshal(in); err == nil || !strings.Contains(err.Error(), "invalid UTF-8") {
			t.Errorf("Marshal(%T) error = %v, want invalid UTF-8", in, err)
		}
	}

	// Field and map keys that need quotes or are not plain strings.
	type fields struct {
		Plain  int            `yaml:"plain"`
		Number int            `yaml:"'1'"`
		Null   int            `yaml:"'null'"`
		Colon  int            `yaml:"'a: b'"`
		Space  int            `yaml:"' x'"`
		Dash   int            `yaml:"'-'"`
		Empty  string         `yaml:"e,omitempty"`
		Map    map[string]int `yaml:"m"`
		Any    any            `yaml:"any,omitempty"`
		Inner  struct {
			UserID int
		} `yaml:"inner"`
	}
	v := fields{Map: map[string]int{"true": 1}, Any: map[string]any{}}
	want := "plain: 0\n\"1\": 0\n\"null\": 0\n\"a: b\": 0\n\" x\": 0\n-: 0\nm:\n  \"true\": 1\ninner:\n  user_id: 0\n"
	for _, flow := range []bool{false, true} {
		got, err := Marshal(v, KeyNaming(SnakeCase), yamltext.FlowStyle(flow))
		if flow {
			want = "{plain: 0, \"1\": 0, \"null\": 0, \"a: b\": 0, \" x\": 0, \"-\": 0, m: {\"true\": 1}, inner: {user_id: 0}}\n"
		}
		if err != nil || string(got) != want {
			t.Errorf("Marshal(flow=%v) = %q, %v\nwant %q", flow, got, err, want)
		}
	}

	// A rolled back omitempty field leaves no key behind, so a fallback key
	// with the same name is not a duplicate. With a fallback field, the
	// Encoder checks the known names.
	type rollback struct {
		Any  any            `yaml:"a,omitempty"`
		B    int            `yaml:"b"`
		Rest map[string]int `yaml:",unknown"`
	}
	got, err := Marshal(rollback{Any: []any{}, Rest: map[string]int{"a": 1}})
	if err != nil || string(got) != "b: 0\na: 1\n" {
		t.Errorf("Marshal = %q, %v", got, err)
	}
	if _, err := Marshal(rollback{Rest: map[string]int{"b": 1}}); !errors.Is(err, yamltext.ErrDuplicateKey) {
		t.Errorf("Marshal error = %v, want a duplicate key", err)
	}
	got, err = Marshal(rollback{Rest: map[string]int{"b": 1}}, yamltext.AllowDuplicateKeys(true))
	if err != nil || string(got) != "b: 0\nb: 1\n" {
		t.Errorf("Marshal = %q, %v", got, err)
	}

	// The output limit applies to keys written directly.
	var buf bytes.Buffer
	enc := yamltext.NewEncoder(&buf, yamltext.WithByteLimit(8))
	err = MarshalEncode(enc, dupPlain{A: 1})
	var se *yamltext.SyntacticError
	if !errors.Is(err, yamltext.ErrByteLimit) || !errors.As(err, &se) {
		t.Errorf("MarshalEncode error = %v, want a byte limit error", err)
	}
}

// TestDuplicateKeyErrors checks that keys distinct in YAML but equal as Go
// values are duplicates, for maps, struct fields and unknown fields.
func TestDuplicateKeyErrors(t *testing.T) {
	type nameFields struct {
		Name string
		Rest map[string]any `yaml:",unknown"`
	}
	type valueFields struct {
		Name string
		Rest yamltext.Value `yaml:",unknown"`
	}
	tests := []struct {
		name  string
		in    string
		inVal any
		opts  []Options
	}{
		{"FloatKeys", "1: a\n1.0: b\n", new(map[float64]string), nil},
		{"StringKeysByTag", "a: 1\n!foo a: 2\n", new(map[string]int), nil},
		{"MapStringAnyByTag", "a: 1\n!foo a: 2\n", new(map[string]any), nil},
		{"FieldsFolded", "Name: a\nname: b\n", new(nameFields), []Options{MatchCaseInsensitiveKeys(true)}},
		{"UnknownMap", "x: 1\n!t x: 2\n", new(nameFields), nil},
		{"UnknownValue", "x: 1\n!t x: 2\n", new(valueFields), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Unmarshal([]byte(tt.in), tt.inVal, tt.opts...)
			if !errors.Is(err, yamltext.ErrDuplicateKey) || !isSemanticError(err) {
				t.Fatalf("error = %T %v, want a SemanticError matching yamltext.ErrDuplicateKey", err, err)
			}
			if !strings.Contains(err.Error(), "duplicate mapping key") {
				t.Errorf("error = %q, want it to mention a duplicate mapping key", err)
			}
		})
	}
}
