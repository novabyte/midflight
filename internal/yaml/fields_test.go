// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yaml

import (
	"errors"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// TestDeriveName checks the name that each naming style derives from Go
// names, through deriveName and Naming.Name.
func TestDeriveName(t *testing.T) {
	tests := []struct {
		goName                     string
		snake, kebab, camel, lower string
	}{
		{"MaxConns", "max_conns", "max-conns", "maxConns", "maxconns"},
		{"HTTPPort", "http_port", "http-port", "httpPort", "httpport"},
		{"UserID", "user_id", "user-id", "userId", "userid"},
		{"Port8080", "port8080", "port8080", "port8080", "port8080"},
		{"ID", "id", "id", "id", "id"},
		{"A", "a", "a", "a", "a"},
		{"TLS_Cert", "tls_cert", "tls-cert", "tlsCert", "tlscert"},
		{"Max_conns", "max_conns", "max-conns", "maxConns", "maxconns"},
		{"Foo__Bar_", "foo_bar", "foo-bar", "fooBar", "foobar"},
		{"HTTP2Server", "http2_server", "http2-server", "http2Server", "http2server"},
		{"Ipv6Addr", "ipv6_addr", "ipv6-addr", "ipv6Addr", "ipv6addr"},
		{"X509Cert", "x509_cert", "x509-cert", "x509Cert", "x509cert"},
		{"ABc", "a_bc", "a-bc", "aBc", "abc"},
		{"Ünïcode", "ünïcode", "ünïcode", "ünïcode", "ünïcode"},
		{"ÄpfelBaum", "äpfel_baum", "äpfel-baum", "äpfelBaum", "äpfelbaum"},
		{"IOReader", "io_reader", "io-reader", "ioReader", "ioreader"},
		{"GetHTTPSURLv2", "get_httpsur_lv2", "get-httpsur-lv2", "getHttpsurLv2", "gethttpsurlv2"},
		{"URLs", "urls", "urls", "urls", "urls"},
		{"IDs", "ids", "ids", "ids", "ids"},
		{"UserIDs", "user_ids", "user-ids", "userIds", "userids"},
		{"HTTPServers", "http_servers", "http-servers", "httpServers", "httpservers"},
		{"URLsByHost", "urls_by_host", "urls-by-host", "urlsByHost", "urlsbyhost"},
		{"IDs_Map", "ids_map", "ids-map", "idsMap", "idsmap"},
		{"APIsV2", "apis_v2", "apis-v2", "apisV2", "apisv2"},
		{"HTTPs", "https", "https", "https", "https"},
		{"CPUsage", "cp_usage", "cp-usage", "cpUsage", "cpusage"},
		{"HTTPSettings", "http_settings", "http-settings", "httpSettings", "httpsettings"},
		{"Bs", "bs", "bs", "bs", "bs"},
	}
	for _, tt := range tests {
		for naming, want := range map[Naming]string{GoName: tt.goName, SnakeCase: tt.snake, KebabCase: tt.kebab, LowerCamelCase: tt.camel, LowerCase: tt.lower} {
			if got := deriveName(tt.goName, naming); got != want {
				t.Errorf("deriveName(%q, %v) = %q, want %q", tt.goName, naming, got, want)
			}
			if got := naming.Name(tt.goName); got != want {
				t.Errorf("%v.Name(%q) = %q, want %q", naming, tt.goName, got, want)
			}
		}
	}
}

// TestNamingName checks the names that Naming.Name gives to struct fields,
// and that an unknown Naming value is GoName.
func TestNamingName(t *testing.T) {
	if got := Naming(200).Name("MaxConns"); got != "MaxConns" {
		t.Errorf("Naming(200).Name(%q) = %q, want the Go name", "MaxConns", got)
	}
	// An uppercase run is one word up to the last uppercase letter before
	// a lowercase one.
	for goName, want := range map[string]string{
		"OperatorJWKSURL": "operator_jwksurl",
		"JWKSMaxAge":      "jwks_max_age",
	} {
		if got := SnakeCase.Name(goName); got != want {
			t.Errorf("SnakeCase.Name(%q) = %q, want %q", goName, got, want)
		}
	}

	// The names of struct fields are the same.
	type fields struct {
		MaxConns, HTTPPort, UserID, UserIDs, URLs, Port8080, TLS_Cert, OperatorJWKSURL, JWKSMaxAge int
	}
	for naming := range Naming(numNamings) {
		var keys []string
		out, err := Marshal(fields{}, KeyNaming(naming))
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.Lines(string(out)) {
			key, _, _ := strings.Cut(line, ":")
			keys = append(keys, key)
		}
		var want []string
		for _, name := range []string{"MaxConns", "HTTPPort", "UserID", "UserIDs", "URLs", "Port8080", "TLS_Cert", "OperatorJWKSURL", "JWKSMaxAge"} {
			want = append(want, naming.Name(name))
		}
		if strings.Join(keys, " ") != strings.Join(want, " ") {
			t.Errorf("KeyNaming(%v) keys = %v, want %v", naming, keys, want)
		}
	}
}

type (
	namingConfig struct {
		MaxConns int
		HTTPPort int `yaml:",omitzero"`
		UserID   string
		Explicit int `yaml:"ExplicitName"`
		Nested   namingNested
		NamingEmbedded
		Extra map[string]int `yaml:",unknown"`
	}
	namingNested   struct{ InnerValue int }
	NamingEmbedded struct{ EmbeddedField int }
)

// TestKeyNaming checks that each naming style names the fields when
// marshaling and matches them when unmarshaling, explicit names aside, and
// that the option also works when set on an Encoder or Decoder.
func TestKeyNaming(t *testing.T) {
	in := namingConfig{MaxConns: 1, HTTPPort: 2, UserID: "u", Explicit: 3, Nested: namingNested{4}, NamingEmbedded: NamingEmbedded{5}, Extra: map[string]int{"other": 6}}
	tests := []struct {
		naming Naming
		want   string
	}{
		{GoName, "MaxConns: 1\nHTTPPort: 2\nUserID: u\nExplicitName: 3\nNested:\n  InnerValue: 4\nEmbeddedField: 5\nother: 6\n"},
		{SnakeCase, "max_conns: 1\nhttp_port: 2\nuser_id: u\nExplicitName: 3\nnested:\n  inner_value: 4\nembedded_field: 5\nother: 6\n"},
		{KebabCase, "max-conns: 1\nhttp-port: 2\nuser-id: u\nExplicitName: 3\nnested:\n  inner-value: 4\nembedded-field: 5\nother: 6\n"},
		{LowerCamelCase, "maxConns: 1\nhttpPort: 2\nuserId: u\nExplicitName: 3\nnested:\n  innerValue: 4\nembeddedField: 5\nother: 6\n"},
		{LowerCase, "maxconns: 1\nhttpport: 2\nuserid: u\nExplicitName: 3\nnested:\n  innervalue: 4\nembeddedfield: 5\nother: 6\n"},
	}
	for _, tt := range tests {
		t.Run(tt.naming.String(), func(t *testing.T) {
			got, err := Marshal(&in, KeyNaming(tt.naming))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.want {
				t.Errorf("Marshal:\ngot  %q\nwant %q", got, tt.want)
			}
			var out namingConfig
			if err := Unmarshal([]byte(tt.want), &out, KeyNaming(tt.naming), RejectUnknownKeys(false)); err != nil {
				t.Fatal(err)
			}
			if !equalValues(out, in) {
				t.Errorf("Unmarshal:\ngot  %+v\nwant %+v", out, in)
			}
		})
	}

	// The default does not match derived names, so they are unknown keys.
	var out namingConfig
	err := Unmarshal([]byte("max_conns: 1\n"), &out, RejectUnknownKeys(true))
	if !errors.Is(err, ErrUnknownKey) {
		t.Errorf("default naming: error = %v, want ErrUnknownKey", err)
	}
	// Nor does a naming style match Go names.
	err = Unmarshal([]byte("MaxConns: 1\n"), &out, KeyNaming(SnakeCase), RejectUnknownKeys(true))
	if !errors.Is(err, ErrUnknownKey) {
		t.Errorf("SnakeCase naming: error = %v, want ErrUnknownKey", err)
	}

	// The options of an Encoder or Decoder apply, as for other options.
	var sb strings.Builder
	enc := yamltext.NewEncoder(&sb, KeyNaming(KebabCase))
	if err := MarshalEncode(enc, namingNested{1}); err != nil || sb.String() != "inner-value: 1\n" {
		t.Errorf("MarshalEncode = %q, %v", sb.String(), err)
	}
	dec := yamltext.NewDecoder(strings.NewReader("inner_value: 2\n"), KeyNaming(KebabCase))
	var nn namingNested
	if err := UnmarshalDecode(dec, &nn, KeyNaming(SnakeCase)); err != nil || nn.InnerValue != 2 {
		t.Errorf("UnmarshalDecode = %+v, %v", nn, err)
	}
}

// TestKeyNamingCaseInsensitive checks how case-insensitive matching and the
// case tag options combine with derived names, when unmarshaling and when
// marshaling an unknown field.
func TestKeyNamingCaseInsensitive(t *testing.T) {
	type config struct {
		MaxConns int
		Strict   int `yaml:",strictcase"`
		NoCase   int `yaml:"no_case,nocase"`
		Ignore   int `yaml:",case:ignore"`
	}
	tests := []struct {
		name    string
		opts    []Options
		in      string
		want    config
		wantErr error
	}{
		{name: "Exact", opts: []Options{KeyNaming(SnakeCase)}, in: "max_conns: 1\nstrict: 2\nno_case: 3\nignore: 4\n", want: config{1, 2, 3, 4}},
		{name: "Folded", opts: []Options{KeyNaming(SnakeCase), MatchCaseInsensitiveKeys(true)}, in: "MaxConns: 1\nMAX-CONNS_x: 9\n", want: config{MaxConns: 1}},
		{name: "FoldedKebab", opts: []Options{KeyNaming(KebabCase), MatchCaseInsensitiveKeys(true)}, in: "max_conns: 1\n", want: config{MaxConns: 1}},
		{name: "StrictIgnoresFold", opts: []Options{KeyNaming(SnakeCase), MatchCaseInsensitiveKeys(true)}, in: "STRICT: 2\n", want: config{}},
		{name: "NoCaseWithoutOption", opts: []Options{KeyNaming(LowerCamelCase)}, in: "NoCase: 3\nIGNORE: 4\nmaxconns: 1\n", want: config{NoCase: 3, Ignore: 4}},
		{name: "FoldedDuplicate", opts: []Options{KeyNaming(SnakeCase), MatchCaseInsensitiveKeys(true)}, in: "max_conns: 1\nmaxConns: 2\n", wantErr: yamltext.ErrDuplicateKey},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got config
			err := Unmarshal([]byte(tt.in), &got, tt.opts...)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Errorf("error = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}

	// A key of the unknown field that folds to a known field's derived
	// name is a duplicate when marshaling.
	v := struct {
		MaxConns int
		Extra    map[string]int `yaml:",unknown"`
	}{1, map[string]int{"MAX_CONNS": 2}}
	if _, err := Marshal(v, KeyNaming(SnakeCase), MatchCaseInsensitiveKeys(true)); !errors.Is(err, yamltext.ErrDuplicateKey) {
		t.Errorf("Marshal error = %v, want ErrDuplicateKey", err)
	}
	if _, err := Marshal(v, KeyNaming(SnakeCase)); err != nil {
		t.Errorf("Marshal error = %v", err)
	}
}

type (
	namingCollision struct {
		HTTPPort int
		HttpPort int
	}
	namingExplicitCollision struct {
		MaxConns int
		Other    int `yaml:"max_conns"`
	}
	namingShadow struct {
		UserID int
		NamingInner
	}
	NamingInner struct {
		User_ID int
		Inner   int
	}
	namingTie struct {
		NamingTieA
		NamingTieB
	}
	NamingTieA struct{ UserID int }
	NamingTieB struct {
		User_ID int
		Kept    int
	}
	namingTieExplicit struct {
		NamingTieA
		NamingTieExplicitB
	}
	NamingTieExplicitB struct {
		Explicit int `yaml:"user_id"`
	}
)

// TestKeyNamingCollisions checks that derived names that collide are an
// error under that style only, and that the dominance rules of Go embedding
// apply to them.
func TestKeyNamingCollisions(t *testing.T) {
	// Two fields whose derived names collide are an error under that style
	// only.
	if _, err := Marshal(namingCollision{}); err != nil {
		t.Errorf("GoName: %v", err)
	}
	for _, naming := range []Naming{SnakeCase, KebabCase, LowerCamelCase, LowerCase} {
		_, err := Marshal(namingCollision{}, KeyNaming(naming))
		if err == nil || !strings.Contains(err.Error(), "Go struct fields HTTPPort and HttpPort conflict over YAML mapping key") {
			t.Errorf("Marshal(%v) error = %v", naming, err)
		}
		err = Unmarshal([]byte("{}"), new(namingCollision), KeyNaming(naming))
		if err == nil || !strings.Contains(err.Error(), "conflict over YAML mapping key") {
			t.Errorf("Unmarshal(%v) error = %v", naming, err)
		}
	}
	_, err := Marshal(namingExplicitCollision{}, KeyNaming(SnakeCase))
	if err == nil || !strings.Contains(err.Error(), `conflict over YAML mapping key "max_conns"`) {
		t.Errorf("explicit collision error = %v", err)
	}

	// Across inlined structs, the dominance rules of Go embedding apply
	// to the derived names: the shallowest field wins.
	got, err := Marshal(namingShadow{UserID: 1, NamingInner: NamingInner{User_ID: 2, Inner: 3}}, KeyNaming(SnakeCase))
	if err != nil || string(got) != "user_id: 1\ninner: 3\n" {
		t.Errorf("shadowed: %q, %v", got, err)
	}
	var shadow namingShadow
	if err := Unmarshal([]byte("user_id: 1\n"), &shadow, KeyNaming(SnakeCase)); err != nil || shadow.UserID != 1 || shadow.User_ID != 0 {
		t.Errorf("shadowed unmarshal: %+v, %v", shadow, err)
	}
	// A tie at the same depth drops both fields, unless one has an
	// explicit name.
	got, err = Marshal(namingTie{NamingTieA{1}, NamingTieB{2, 3}}, KeyNaming(SnakeCase))
	if err != nil || string(got) != "kept: 3\n" {
		t.Errorf("tie: %q, %v", got, err)
	}
	got, err = Marshal(namingTie{NamingTieA{1}, NamingTieB{2, 3}})
	if err != nil || string(got) != "UserID: 1\nUser_ID: 2\nKept: 3\n" {
		t.Errorf("tie under GoName: %q, %v", got, err)
	}
	got, err = Marshal(namingTieExplicit{NamingTieA{1}, NamingTieExplicitB{2}}, KeyNaming(SnakeCase))
	if err != nil || string(got) != "user_id: 2\n" {
		t.Errorf("explicit tie: %q, %v", got, err)
	}
}

// TestKeyNamingOption checks that GetOption, JoinOptions and DefaultOptions
// handle KeyNaming, that an unknown Naming is GoName, and that methods see
// the naming through the coder.
func TestKeyNamingOption(t *testing.T) {
	if v, ok := GetOption(KeyNaming(SnakeCase), KeyNaming); v != SnakeCase || !ok {
		t.Errorf("GetOption(KeyNaming(SnakeCase)) = %v, %v", v, ok)
	}
	if v, ok := GetOption(Deterministic(true), KeyNaming); v != GoName || ok {
		t.Errorf("GetOption(absent) = %v, %v", v, ok)
	}
	if v, ok := GetOption(DefaultOptions(), KeyNaming); v != GoName || !ok {
		t.Errorf("GetOption(DefaultOptions()) = %v, %v", v, ok)
	}
	opts := JoinOptions(KeyNaming(SnakeCase), Deterministic(true), KeyNaming(KebabCase))
	if v, ok := GetOption(opts, KeyNaming); v != KebabCase || !ok {
		t.Errorf("GetOption(joined) = %v, %v", v, ok)
	}
	opts = JoinOptions(opts, Deterministic(false))
	if v, _ := GetOption(opts, KeyNaming); v != KebabCase {
		t.Errorf("GetOption(joined struct) = %v", v)
	}
	if v, _ := GetOption(JoinOptions(opts, DefaultOptions()), KeyNaming); v != GoName {
		t.Errorf("GetOption(reset by DefaultOptions) = %v", v)
	}
	if v, ok := GetOption(KeyNaming(Naming(200)), KeyNaming); v != GoName || !ok {
		t.Errorf("GetOption(invalid) = %v, %v", v, ok)
	}
	if s := Naming(200).String(); s != "Naming(200)" {
		t.Errorf("String() = %q", s)
	}
	if s := LowerCamelCase.String(); s != "LowerCamelCase" {
		t.Errorf("String() = %q", s)
	}

	// The naming is visible to methods through the coder.
	var seen Naming
	m := MarshalToFunc(func(enc *yamltext.Encoder, v int) error {
		seen, _ = GetOption(enc.Options(), KeyNaming)
		return errors.ErrUnsupported
	})
	if _, err := Marshal(1, WithMarshalers(m), KeyNaming(LowerCase)); err != nil || seen != LowerCase {
		t.Errorf("naming not visible to MarshalToFunc: %v, %v", seen, err)
	}
}

// namingConcurrent is used only by TestKeyNamingConcurrent, so that its
// field cache starts cold.
type namingConcurrent struct {
	MaxConns int
	UserID   string
}

// TestKeyNamingConcurrent checks that the naming styles build their field
// caches correctly when used concurrently.
func TestKeyNamingConcurrent(t *testing.T) {
	var wg sync.WaitGroup
	for i := range 32 {
		naming := Naming(i % numNamings)
		wg.Go(func() {
			in := namingConcurrent{MaxConns: i, UserID: "u"}
			b, err := Marshal(in, KeyNaming(naming))
			if err != nil {
				t.Error(err)
				return
			}
			var out namingConcurrent
			if err := Unmarshal(b, &out, KeyNaming(naming), RejectUnknownKeys(true)); err != nil || out != in {
				t.Errorf("%v: %+v, %v", naming, out, err)
			}
		})
	}
	wg.Wait()
}

// TestFlowTag checks that the flow tag option writes a mapping or sequence
// field in flow style, and changes nothing for scalars, omitted fields or
// unmarshaling.
func TestFlowTag(t *testing.T) {
	type point struct{ X, Y int }
	type flowFields struct {
		Ports   []int             `yaml:"ports,flow"`
		Labels  map[string]string `yaml:",flow"`
		Point   point             `yaml:",flow"`
		Nested  map[string]any    `yaml:",flow,omitempty"`
		Pointer *[]string         `yaml:",flow"`
		Array   [2]bool           `yaml:",flow,omitzero"`
		Block   []int
		Empty   []int  `yaml:",flow"`
		Name    string `yaml:",flow"`
	}
	in := flowFields{
		Ports:   []int{80, 443},
		Labels:  map[string]string{"a": "b"},
		Point:   point{1, 2},
		Nested:  map[string]any{"a": []any{int64(1), int64(2)}},
		Pointer: &[]string{"x"},
		Array:   [2]bool{true, false},
		Block:   []int{1},
		Name:    "n",
	}
	want := "ports: [80, 443]\nLabels: {a: b}\nPoint: {X: 1, Y: 2}\nNested: {a: [1, 2]}\nPointer: [x]\nArray: [true, false]\nBlock:\n  - 1\nEmpty: []\nName: n\n"
	got, err := Marshal(&in)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("Marshal:\ngot  %q\nwant %q", got, want)
	}

	// The flow option has no effect on unmarshaling.
	var out flowFields
	if err := Unmarshal([]byte("ports:\n- 80\n- 443\nLabels:\n  a: b\nPoint: {X: 1, Y: 2}\nNested: {a: [1, 2]}\nPointer: [x]\nArray: [true, false]\nBlock: [1]\nName: n\n"), &out); err != nil {
		t.Fatal(err)
	}
	in.Empty = nil
	if !equalValues(out, in) {
		t.Errorf("Unmarshal:\ngot  %+v\nwant %+v", out, in)
	}

	// Omitted fields are not written and do not change later fields.
	got, err = Marshal(flowFields{Block: []int{1}})
	if err != nil || string(got) != "ports: []\nLabels: {}\nPoint: {X: 0, Y: 0}\nPointer: null\nBlock:\n  - 1\nEmpty: []\nName: \"\"\n" {
		t.Errorf("Marshal zero = %q, %v", got, err)
	}

	// Scalars are written as without the option, including multi-line
	// strings and values of marshal methods.
	type scalars struct {
		S    string
		Text textString
		M    methodsTo
	}
	type scalarsFlow struct {
		S    string     `yaml:",flow"`
		Text textString `yaml:",flow"`
		M    methodsTo  `yaml:",flow"`
	}
	sv := scalars{S: "line 1\nline 2\n", Text: textString{"x"}, M: methodsTo{"a", "b"}}
	wantScalars, err := Marshal(sv)
	if err != nil {
		t.Fatal(err)
	}
	got, err = Marshal(scalarsFlow(sv))
	if err != nil || string(got) != string(wantScalars) {
		t.Errorf("scalars with flow = %q, %v; want %q", got, err, wantScalars)
	}

	// A nested struct with flow fields inside a block collection, and
	// flow fields inside a flow field.
	type inner struct {
		List []int `yaml:"list,flow"`
		Map  map[string]int
	}
	type outer struct {
		Items []inner
		All   inner `yaml:",flow"`
	}
	got, err = Marshal(outer{Items: []inner{{List: []int{1}, Map: map[string]int{"k": 1}}}, All: inner{List: []int{2}, Map: map[string]int{"m": 2}}})
	if want := "Items:\n  - list: [1]\n    Map:\n      k: 1\nAll: {list: [2], Map: {m: 2}}\n"; err != nil || string(got) != want {
		t.Errorf("nested = %q, %v; want %q", got, err, want)
	}

	// The encoder's FlowStyle option still applies to every field.
	got, err = Marshal(outer{Items: []inner{{}}}, yamltext.FlowStyle(true))
	if want := "{Items: [{list: [], Map: {}}], All: {list: [], Map: {}}}\n"; err != nil || string(got) != want {
		t.Errorf("FlowStyle = %q, %v; want %q", got, err, want)
	}
}

// TestStructTagOptions checks that every supported tag option is accepted,
// and that unknown options and invalid values are errors.
func TestStructTagOptions(t *testing.T) {
	type accepted struct {
		A int               `yaml:"a,omitzero,omitempty,nocase"`
		B int               `yaml:",strictcase"`
		C int               `yaml:",case:ignore"`
		D int               `yaml:",case:strict"`
		E []int             `yaml:",flow,format:emitnull"`
		F map[string]string `yaml:",unknown"`
		G struct{ X int }   `yaml:",inline"`
		H []byte            `yaml:",format:'base64'"`
	}
	if _, err := Marshal(accepted{}); err != nil {
		t.Errorf("Marshal error: %v", err)
	}
	if err := Unmarshal([]byte("{a: 1}"), new(accepted)); err != nil {
		t.Errorf("Unmarshal error: %v", err)
	}

	// Unknown options and invalid values are errors.
	tests := []struct {
		name string
		in   any
		want string
	}{
		{"String", &struct {
			A int `yaml:",string"`
		}{}, "Go struct field A has unsupported `string` tag option"},
		{"Embed", &struct {
			A struct{} `yaml:",embed"`
		}{}, "Go struct field A has unknown `embed` tag option; specify `inline` instead"},
		{"OmitEmptyCase", &struct {
			A int `yaml:",omitEmpty"`
		}{}, "invalid appearance of `omitEmpty` tag option; specify `omitempty` instead"},
		{"OmitEmptyUnderscore", &struct {
			A int `yaml:",omit_empty"`
		}{}, "specify `omitempty` instead"},
		{"FlowCase", &struct {
			A int `yaml:",Flow"`
		}{}, "specify `flow` instead"},
		{"Unknown", &struct {
			A int `yaml:"a,bogus"`
		}{}, "Go struct field A has unknown `bogus` tag option"},
		{"UnknownAfterValid", &struct {
			A int `yaml:",omitzero,required"`
		}{}, "unknown `required` tag option"},
		{"CaseMissingValue", &struct {
			A int `yaml:",case"`
		}{}, "missing value for `case` tag option; specify `case:ignore` or `case:strict` instead"},
		{"CaseBadValue", &struct {
			A int `yaml:",case:upper"`
		}{}, "unknown `case:upper` tag value"},
		{"CaseBoth", &struct {
			A int `yaml:",case:ignore,case:strict"`
		}{}, "cannot have both"},
		{"NoCaseAndCaseStrict", &struct {
			A int `yaml:",nocase,case:strict"`
		}{}, "cannot have both"},
		{"InlineFlow", &struct {
			A map[string]int `yaml:",inline,flow"`
		}{}, "cannot have any options other than"},
		{"Nested", &struct {
			A []struct {
				B int `yaml:",omitEmpty"`
			}
		}{A: make([]struct {
			B int `yaml:",omitEmpty"`
		}, 1)}, "specify `omitempty` instead"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Marshal(tt.in)
			var serr *SemanticError
			if err == nil || !strings.Contains(err.Error(), tt.want) || !errors.As(err, &serr) {
				t.Errorf("Marshal error = %v, want SemanticError with %q", err, tt.want)
			}
			in := "{}"
			if reflect.TypeOf(tt.in).Elem().Field(0).Type.Kind() == reflect.Slice {
				in = "{A: [{}]}"
			}
			err = Unmarshal([]byte(in), tt.in)
			if err == nil || !strings.Contains(err.Error(), tt.want) || !errors.As(err, &serr) {
				t.Errorf("Unmarshal error = %v, want SemanticError with %q", err, tt.want)
			}
		})
	}
}

// TestCaseTagOption checks the case:ignore and case:strict spellings of
// nocase and strictcase, with and without MatchCaseInsensitiveKeys.
func TestCaseTagOption(t *testing.T) {
	type config struct {
		Ignore int `yaml:"ignore_me,case:ignore"`
		Strict int `yaml:"strict_me,case:strict"`
		Plain  int `yaml:"plain_me"`
	}
	tests := []struct {
		name string
		opts []Options
		in   string
		want config
	}{
		{name: "Ignore", in: "IGNORE-ME: 1\nSTRICT-ME: 2\nPLAIN-ME: 3\n", want: config{Ignore: 1}},
		{name: "StrictWithOption", opts: []Options{MatchCaseInsensitiveKeys(true)}, in: "IGNORE-ME: 1\nSTRICT-ME: 2\nPLAIN-ME: 3\n", want: config{Ignore: 1, Plain: 3}},
		{name: "Exact", opts: []Options{MatchCaseInsensitiveKeys(true)}, in: "ignore_me: 1\nstrict_me: 2\nplain_me: 3\n", want: config{1, 2, 3}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got config
			if err := Unmarshal([]byte(tt.in), &got, tt.opts...); err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestStructFieldErrors checks that malformed or conflicting struct tags are
// errors when marshaling and when unmarshaling.
func TestStructFieldErrors(t *testing.T) {
	tests := []struct {
		name string
		in   any
		want string
	}{
		{"UnexportedTagged", &struct {
			a int `yaml:"a"`
		}{}, "unexported Go struct field a cannot have non-ignored"},
		{"DuplicateOption", &struct {
			A int `yaml:",omitzero,omitzero"`
		}{}, "duplicate appearance of `omitzero`"},
		{"FormatNotLast", &struct {
			A []byte `yaml:",format:hex,omitzero"`
		}{}, "`format` tag option that was not specified last"},
		{"MissingFormat", &struct {
			A []byte `yaml:",format"`
		}{}, "missing value for `format`"},
		{"BothCases", &struct {
			A int `yaml:",nocase,strictcase"`
		}{}, "cannot have both `nocase` and `strictcase`"},
		{"InlineNonStruct", &struct {
			A int `yaml:",inline"`
		}{}, "must be a Go struct, a Go map of string key, or yamltext.Value"},
		{"InlineWithOptions", &struct {
			A structEmpty `yaml:",inline,omitzero"`
		}{}, "cannot have any options other than"},
		{"TwoUnknown", &struct {
			A map[string]int `yaml:",unknown"`
			B map[string]int `yaml:",unknown"`
		}{}, "cannot both be a Go map or yamltext.Value"},
		{"InlineMethods", &struct {
			T textString `yaml:",inline"`
		}{}, "must not implement marshal or unmarshal methods"},
		{"UnterminatedQuote", &struct {
			A int `yaml:"'abc"`
		}{}, "single-quoted string not terminated"},
		{"TrailingComma", &struct {
			A int `yaml:"a,"`
		}{}, "invalid trailing ',' character"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Marshal(tt.in)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Marshal error = %v, want substring %q", err, tt.want)
			}
			err = Unmarshal([]byte("{}"), tt.in)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Unmarshal error = %v, want substring %q", err, tt.want)
			}
		})
	}
}

// TestManyFieldsDuplicate checks duplicate detection and field matching on a
// struct with 100 fields.
func TestManyFieldsDuplicate(t *testing.T) {
	fields := make([]reflect.StructField, 100)
	for i := range fields {
		fields[i] = reflect.StructField{Name: "F" + strconv.Itoa(i), Type: reflect.TypeFor[int]()}
	}
	typ := reflect.StructOf(fields)
	v := reflect.New(typ)
	if err := Unmarshal([]byte("F99: 1\nf99: 2\n"), v.Interface(), MatchCaseInsensitiveKeys(true)); !errors.Is(err, yamltext.ErrDuplicateKey) {
		t.Errorf("Unmarshal error = %v, want duplicate", err)
	}
	if err := Unmarshal([]byte("F99: 1\nF70: 2\n"), v.Interface()); err != nil || v.Elem().Field(70).Int() != 2 {
		t.Errorf("Unmarshal error = %v", err)
	}
}
