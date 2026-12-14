// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// redactedVerbs are the fmt verbs and flags with which the Redacted tests
// print values.
var redactedVerbs = []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "% x", "%d", "%t", "%e", "%g", "%b", "%o",
	"%c", "%U", "%10v", "%-10s", "%.3s", "%08d", "%+q", "%#q", "%#x"}

// TestRedactedFormat checks that a Redacted prints as "[redacted]" with every
// verb, and that a struct holding one, in an exported or unexported field,
// never prints the value it holds.
func TestRedactedFormat(t *testing.T) {
	t.Parallel()
	const secret = "s3cret-pw"
	r := Redact(secret)
	type config struct {
		User     string
		Password Redacted[string]
		pin      Redacted[string]
		Ptr      *Redacted[string]
		List     []Redacted[string]
		Map      map[string]Redacted[string]
	}
	c := config{User: "app", Password: r, pin: r, Ptr: &r, List: []Redacted[string]{r}, Map: map[string]Redacted[string]{"k": r}}
	hidden := []string{secret, hex.EncodeToString([]byte(secret)), strings.ToUpper(hex.EncodeToString([]byte(secret)))}
	for _, verb := range redactedVerbs {
		if got := fmt.Sprintf(verb, r); got != "[redacted]" {
			t.Errorf("Sprintf(%q, r) = %q", verb, got)
		}
		if got := fmt.Sprintf(verb, &r); got != "[redacted]" {
			t.Errorf("Sprintf(%q, &r) = %q", verb, got)
		}
		if got := fmt.Sprintf(verb, Redact(987654321)); got != "[redacted]" {
			t.Errorf("Sprintf(%q, Redact(987654321)) = %q", verb, got)
		}
		for _, v := range []any{c, &c, []config{c}, map[string]config{"c": c}} {
			got := fmt.Sprintf(verb, v)
			for _, h := range hidden {
				if strings.Contains(got, h) {
					t.Errorf("Sprintf(%q, %T) = %q shows the secret", verb, v, got)
				}
			}
		}
	}
	for _, got := range []string{fmt.Sprint(r), fmt.Sprintln(r), r.String(), r.GoString()} {
		if got != "[redacted]" && got != "[redacted]\n" {
			t.Errorf("printed %q", got)
		}
	}
	// %p is not a verb for structs, so fmt calls no method and prints the
	// pointer that the Redacted holds.
	if got := fmt.Sprintf("%p %T", r, r); strings.Contains(got, secret) || !strings.HasSuffix(got, " midflight.Redacted[string]") {
		t.Errorf("printed %q", got)
	}
	got := fmt.Sprintf("%+v", c)
	if !strings.HasPrefix(got, "{User:app Password:[redacted] pin:{secret:0x") || !strings.Contains(got, "List:[[redacted]] Map:map[k:[redacted]]}") {
		t.Errorf("%%+v = %s", got)
	}
	if got := fmt.Sprintf("%v", struct{ r Redacted[string] }{}); got != "{{<nil>}}" {
		t.Errorf("zero in an unexported field = %s", got)
	}

	err := errors.Join(fmt.Errorf("connect with %+v: %w", c, io.EOF), fmt.Errorf("token %v, %s, %q", r, r, r))
	if !errors.Is(err, io.EOF) || strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "token [redacted], [redacted], [redacted]") {
		t.Errorf("error %v", err)
	}
}

// TestRedactedEncoding checks that a Redacted encodes as "[redacted]" with
// encoding/json, encoding.TextMarshaler and log/slog, alone and in a struct.
func TestRedactedEncoding(t *testing.T) {
	t.Parallel()
	const secret = "s3cret-pw"
	type config struct {
		User     string
		Password Redacted[string]
		Pin      Redacted[int]
		Keys     Redacted[[]string]
		pin      Redacted[string]
	}
	c := config{User: "app", Password: Redact(secret), Pin: Redact(4242), Keys: Redact([]string{secret}), pin: Redact(secret)}

	b, err := json.Marshal(c)
	if err != nil || string(b) != `{"User":"app","Password":"[redacted]","Pin":"[redacted]","Keys":"[redacted]"}` {
		t.Errorf("json.Marshal = %s, %v", b, err)
	}
	if b, err := c.Password.MarshalText(); err != nil || string(b) != "[redacted]" {
		t.Errorf("MarshalText = %s, %v", b, err)
	}

	var text, js bytes.Buffer
	for _, h := range []slog.Handler{slog.NewTextHandler(&text, nil), slog.NewJSONHandler(&js, nil)} {
		l := slog.New(h)
		l.Info("config", "config", c, "pointer", &c, "token", c.Password, "group", slog.GroupValue(slog.Any("pin", c.Pin)))
	}
	if got := text.String(); !strings.Contains(got, `config="{User:app Password:[redacted] Pin:[redacted] Keys:[redacted] pin:{secret:0x`) ||
		!strings.Contains(got, "token=[redacted] group.pin=[redacted]") {
		t.Errorf("text logs:\n%s", got)
	}
	if got := js.String(); !strings.Contains(got, `"config":{"User":"app","Password":"[redacted]","Pin":"[redacted]","Keys":"[redacted]"}`) ||
		!strings.Contains(got, `"token":"[redacted]","group":{"pin":"[redacted]"}`) {
		t.Errorf("JSON logs:\n%s", got)
	}
	if got := text.String() + js.String(); strings.Contains(got, secret) || strings.Contains(got, "4242") {
		t.Errorf("logs show the secret:\n%s", got)
	}
}

// TestRedactedValue checks Redact and Reveal, and that a Redacted of the zero
// value is the zero Redacted, both for reflect.DeepEqual and for the checks
// of OrZero.
func TestRedactedValue(t *testing.T) {
	t.Parallel()
	var zero Redacted[string]
	if zero.Reveal() != "" || Redact("x").Reveal() != "x" || Redact(42).Reveal() != 42 {
		t.Error("Reveal")
	}
	if Redact("") != zero || !reflect.ValueOf(Redact("")).IsZero() || reflect.ValueOf(Redact("x")).IsZero() {
		t.Error("Redact of the zero value is not the zero Redacted")
	}
	if !reflect.DeepEqual(Redact("x"), Redact("x")) || reflect.DeepEqual(Redact("x"), Redact("y")) {
		t.Error("DeepEqual compares the values held")
	}
	// An empty list is not nil, as for a []string.
	if Redact([]string{}).Reveal() == nil || Redact([]string(nil)).Reveal() != nil || reflect.DeepEqual(Redact([]string{}), Redact([]string(nil))) {
		t.Error("Redact of an empty list")
	}
	if !equal(Redact(math.NaN()), Redact(math.NaN())) || equal(Redact(1.0), Redact(2.0)) {
		t.Error("equal does not compare the values held as equal does")
	}
	t1 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if !equal(Redact(t1), Redact(t1.In(time.FixedZone("X", 3600)))) { // with the Equal method of time.Time
		t.Error("equal does not use the Equal method of the value held")
	}
	if !noFuncs.equalValues(reflect.TypeFor[Redacted[float64]](), Redact(math.NaN()), Redact(math.NaN())) {
		t.Error("equalValues does not compare the values held")
	}
	// A struct that embeds a Redacted is not itself a Redacted.
	type embeds struct{ Redacted[string] }
	if redactedElem(reflect.TypeFor[embeds]()) != nil || redactedElem(reflect.TypeFor[Redacted[int]]()) != reflect.TypeFor[int]() {
		t.Error("redactedElem")
	}
	if _, ok := asRedacted(embeds{Redact("x")}); ok {
		t.Error("asRedacted of a struct that embeds a Redacted")
	}
}

// redactedDB is a config struct with Redacted fields.
type redactedDB struct {
	URL      string           `usage:"database URL"`
	Password Redacted[string] `usage:"database password"`
	Pin      Redacted[int]    `usage:"PIN"`
	Token    Redacted[string]
}

// TestRedactedSources checks that the vars of the Redacted fields of a group
// read their values from every source as vars of the held types do, and are
// secret: Info, All, Status, errors and logs do not show their values.
func TestRedactedSources(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	path := writeFile(t, "db:\n  url: postgres://db/app\n  password: s3cret-file\n  pin: 1234\n")
	flags := newFlags()
	s := New(WithFiles(path), WithEnvPrefix("APP"), WithFlags(flags), WithLogger(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: LevelTrace}))))
	s.lookupEnv = func(name string) (string, bool) { return "s3cret-env", name == "APP_DB_TOKEN" }
	def := redactedDB{Token: Redact("s3cret-default")}
	g := s.Bind("db", &def, Field(&def.Token, "API token", Dynamic()))
	token := g.Var(&def.Token)
	if err := flags.Parse([]string{"-db.pin", "5678"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	c := g.Load()
	if c.URL != "postgres://db/app" || c.Password.Reveal() != "s3cret-file" || c.Pin.Reveal() != 5678 || c.Token.Reveal() != "s3cret-env" {
		t.Errorf("config %#v: %q %d %q", c, c.Password.Reveal(), c.Pin.Reveal(), c.Token.Reveal())
	}
	if err := token.Override(t.Context(), Redact("s3cret-override"), "admin"); err != nil {
		t.Fatal(err)
	}
	if got := token.Load().Reveal(); got != "s3cret-override" {
		t.Errorf("token = %q", got)
	}
	if err := patch(s, "db.token", "s3cret-text", "admin"); err != nil {
		t.Fatal(err)
	}
	if got := g.Load().Token.Reveal(); got != "s3cret-text" {
		t.Errorf("token = %q", got)
	}
	var shown strings.Builder
	for info := range s.All() {
		if info.Key != "db.url" && (!info.Secret || info.Value != nil || info.Text != "") {
			t.Errorf("info %+v", info)
		}
		fmt.Fprintf(&shown, "%+v\n", info)
	}
	if !token.Info().Secret || token.String() != "[redacted]" {
		t.Errorf("token info %+v", token.Info())
	}
	fmt.Fprintf(&shown, "%+v %v %#v\n", s.Status(), token, token)
	s.PrintDefaults(&shown)
	if !strings.Contains(shown.String(), "-db.password string\n    \tdatabase password ($APP_DB_PASSWORD; secret)") {
		t.Errorf("help:\n%s", shown.String())
	}
	if got := flags.Lookup("db.token").Value.(flag.Getter).Get(); got != (Redacted[string]{}) {
		t.Errorf("flag Get = %v", got)
	}

	// Errors name the key, never the value.
	replaceFile(t, path, "db:\n  pin: s3cret-file-pin\n")
	err := s.Reload(t.Context())
	wantError(t, err, "midflight: "+path+":2:8: db.pin: invalid value for db.pin (redacted)")
	fmt.Fprintln(&shown, err)
	s2 := New(WithEnvPrefix("APP"), WithLogger(discard))
	s2.lookupEnv = func(name string) (string, bool) { return "s3cret-env-pin", name == "APP_DB_PIN" }
	def2 := redactedDB{}
	s2.Bind("db", &def2, Skip(&def2.Token))
	err = s2.Init(t.Context())
	wantError(t, err, "midflight: $APP_DB_PIN: db.pin: invalid value for db.pin (redacted)")
	fmt.Fprintln(&shown, err)
	syncSet(t, s)
	if got := shown.String() + logs.String(); strings.Contains(got, "s3cret") {
		t.Errorf("secret shown:\n%s", got)
	}
	if !strings.Contains(logs.String(), `msg="midflight: value changed" key=db.token value=[redacted] source=override origin=admin`) {
		t.Errorf("logs:\n%s", logs.String())
	}
}

// TestRedactedTextSources checks that a Redacted var reads text from every
// source as a var of the type it holds: comma lists, repeated flags and the
// pairs of KeyValues.
func TestRedactedTextSources(t *testing.T) {
	t.Parallel()
	flags := newFlags()
	s := New(WithEnvPrefix("APP"), WithFlags(flags), WithLogger(discard))
	env := map[string]string{"APP_KEYS": "a, b", "APP_ENV": "A=1,2", "APP_ON": "true"}
	s.lookupEnv = func(name string) (string, bool) { v, ok := env[name]; return v, ok }
	keys := s.Define("keys", Redacted[[]string]{}, "", Dynamic())
	tags := s.Define("tags", Redact([]string{"x"}), "")
	pairs := s.Define("env", Redacted[KeyValues]{}, "", Dynamic())
	on := s.Define("on", Redacted[bool]{}, "")
	debug := s.Define("debug", Redacted[bool]{}, "")
	ptr := s.Define("ptr", Redact(new("x")), "")
	type lists struct { // bound from their tags: vars of type any (see Var.typ)
		Tags Redacted[[]string]  `usage:"tags"`
		Env  Redacted[KeyValues] `usage:"env"`
	}
	var def lists
	g := s.Bind("l", &def)
	if err := flags.Parse([]string{"-tags", "a,b", "-tags", "[c]", "-env", "B=2", "-env", "[C=3]", "-debug", "-ptr", "",
		"-l.tags", "a", "-l.tags", "[b, c]", "-l.tags", "d, e", "-l.env", "A=1", "-l.env", "B=2,3"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := keys.Load().Reveal(); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("keys = %q", got)
	}
	if got := tags.Load().Reveal(); !slices.Equal(got, []string{"a,b", "c"}) { // one item per occurrence
		t.Errorf("tags = %q", got)
	}
	if got := pairs.Load().Reveal(); !reflect.DeepEqual(got, KeyValues{"A": "1,2", "B": "2", "C": "3"}) { // pairs merge
		t.Errorf("env = %v", got)
	}
	if !on.Load().Reveal() || !debug.Load().Reveal() || ptr.Load().Reveal() != nil {
		t.Errorf("on, debug, ptr = %v %v %v", on.Load().Reveal(), debug.Load().Reveal(), ptr.Load().Reveal())
	}
	if l := g.Load(); !slices.Equal(l.Tags.Reveal(), []string{"a", "b", "c", "d, e"}) || !reflect.DeepEqual(l.Env.Reveal(), KeyValues{"A": "1", "B": "2,3"}) {
		t.Errorf("group = %q %v", l.Tags.Reveal(), l.Env.Reveal())
	}
	if err := patch(s, "env", "s3cret", ""); err == nil || !strings.Contains(err.Error(), "invalid value for env (redacted)") {
		t.Errorf("override: %v", err)
	}
	if err := patch(s, "keys", "[a, b", ""); err == nil || !strings.Contains(err.Error(), "invalid value for keys (redacted)") {
		t.Errorf("override: %v", err)
	}
	var help bytes.Buffer
	s.PrintDefaults(&help)
	for _, want := range []string{"-env key=value\n", "-keys list\n", "(YAML list, e.g. [a, b]; repeat the flag to add items; $APP_KEYS; dynamic; secret)", "-on\n"} {
		if !strings.Contains(help.String(), want) {
			t.Errorf("help has no %q:\n%s", want, help.String())
		}
	}
	// The pairs of a KeyValues are checked.
	if err := pairs.Override(t.Context(), Redact(KeyValues{"=": "x"}), ""); err == nil {
		t.Error("no error for an invalid key")
	}
}

// TestRedactedMerge checks that the sources of a Redacted struct or map, as
// a var or a group field, build on each other as those of the struct or map
// it holds do.
func TestRedactedMerge(t *testing.T) {
	t.Parallel()
	type creds struct {
		User     string
		Password string
		Port     int
	}
	type group struct {
		Creds Redacted[creds]             `usage:"credentials"`
		Keys  Redacted[map[string]string] `usage:"keys"`
	}
	base := writeFile(t, "creds: {user: app, password: s3cret-base}\nkeys: {a: s3cret-a, b: s3cret-b}\ng:\n  creds: {user: g}\n  keys: {a: x}\n")
	local := writeFile(t, "creds: {password: s3cret-local}\nkeys: {b: s3cret-local-b}\ng:\n  creds: {port: 5}\n  keys: {b: y}\n")
	flags := newFlags()
	s := New(WithFiles(base, local), WithEnvPrefix("APP"), WithFlags(flags), WithLogger(discard))
	env := map[string]string{"APP_CREDS": "{port: 5433}", "APP_G_KEYS": "{c: z}"}
	s.lookupEnv = func(name string) (string, bool) { v, ok := env[name]; return v, ok }
	cr := s.Define("creds", Redact(creds{Port: 5432}), "", Dynamic())
	keys := s.Define("keys", Redact(map[string]string{"z": "0"}), "")
	var def group
	g := s.Bind("g", &def)
	if err := flags.Parse([]string{"-keys", "{c: s3cret-flag}"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, want := cr.Load().Reveal(), (creds{User: "app", Password: "s3cret-local", Port: 5433}); got != want {
		t.Errorf("creds = %+v, want %+v", got, want)
	}
	if got, want := keys.Load().Reveal(), map[string]string{"z": "0", "a": "s3cret-a", "b": "s3cret-local-b", "c": "s3cret-flag"}; !reflect.DeepEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
	c := g.Load()
	if got, want := c.Creds.Reveal(), (creds{User: "g", Port: 5}); got != want {
		t.Errorf("g.creds = %+v, want %+v", got, want)
	}
	if got, want := c.Keys.Reveal(), map[string]string{"a": "x", "b": "y", "c": "z"}; !reflect.DeepEqual(got, want) {
		t.Errorf("g.keys = %v, want %v", got, want)
	}
	// The environment builds on the files again when they change.
	replaceFile(t, local, "creds: {user: other}\ng: {creds: {port: 5}, keys: {b: y}}\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, want := cr.Load().Reveal(), (creds{User: "other", Password: "s3cret-base", Port: 5433}); got != want {
		t.Errorf("creds = %+v, want %+v", got, want)
	}
	// An explicit null gives no value: the base file applies again, as
	// does a null field. Before, a null gave the zero value.
	replaceFile(t, local, "creds: null\ng: {creds: {port: 5}, keys: {b: y}}\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, want := cr.Load().Reveal(), (creds{User: "app", Password: "s3cret-base", Port: 5433}); got != want {
		t.Errorf("creds = %+v, want %+v", got, want)
	}
	replaceFile(t, local, "creds: {user: null, password: other}\ng: {creds: {port: 5}, keys: {b: y}}\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, want := cr.Load().Reveal(), (creds{User: "app", Password: "other", Port: 5433}); got != want {
		t.Errorf("creds = %+v, want %+v", got, want)
	}
}

// TestRedactedNoChange checks that an update that reads a Redacted value
// equal to the current one is not a change: no observer call and no change
// log.
func TestRedactedNoChange(t *testing.T) {
	t.Parallel()
	const content = "token: s3cret\nkeys: [a, b]\nm: {a: 1}\nf: .nan\nwhen: 2026-01-02T03:04:05Z\ng: {token: s3cret-g, n: 1}\n"
	path := writeFile(t, content)
	var logs bytes.Buffer
	s := New(WithFiles(path), WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	token := s.Define("token", Redacted[string]{}, "", Dynamic())
	keys := s.Define("keys", Redacted[[]string]{}, "", Dynamic())
	m := s.Define("m", Redacted[map[string]int]{}, "", Dynamic())
	f := s.Define("f", Redacted[float64]{}, "", Dynamic())
	when := s.Define("when", Redacted[time.Time]{}, "", Dynamic())
	type tagged struct {
		Token Redacted[string] `usage:"token"`
		N     int              `usage:"n"`
	}
	var def tagged
	g := s.Bind("g", &def)
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	calls := 0
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.Observe(ctx, func(*Snapshot) { calls++ }, token, keys, m, f, when, g)
	replaceFile(t, path, "# rewritten\n"+content)
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := token.Override(t.Context(), Redact("s3cret"), "admin"); err != nil { // a change of source only
		t.Fatal(err)
	}
	syncSet(t, s)
	if calls != 1 || strings.Contains(logs.String(), "value changed") { // nor "value changed, restart required" for g.token
		t.Errorf("%d observer calls, logs:\n%s", calls, logs.String())
	}
	replaceFile(t, path, strings.Replace(content, "[a, b]", "[a, c]", 1))
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	if calls != 2 || !slices.Equal(keys.Load().Reveal(), []string{"a", "c"}) || strings.Contains(logs.String(), "s3cret") {
		t.Errorf("%d observer calls, logs:\n%s", calls, logs.String())
	}
}

// TestRedactedCopy checks that the value held by a Redacted is copied on
// each read and from the values given to the Set, as a value of its type
// is. A Redacted of a value that needs no copy is read without a copy.
func TestRedactedCopy(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	def := []string{"a", "b"}
	keys := s.Define("keys", Redact(def), "", Dynamic())
	n := 1
	ptr := s.Define("ptr", Redact([]*int{&n, &n}), "")
	type holder struct {
		Keys Redacted[[]string]
		M    Redacted[map[string]int]
	}
	h := s.Define("h", holder{Keys: Redact([]string{"x"}), M: Redact(map[string]int{"a": 1})}, "", Dynamic())
	token := s.Define("token", Redact("s3cret"), "")
	if token.clone != nil || cloneFunc[holder](nil) == nil || cloneFunc[[]Redacted[string]](nil) == nil || noFuncs.copyFuncOf(reflect.TypeFor[[]Redacted[string]]().Elem()) != nil {
		t.Error("cloneFunc")
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	def[0] = "changed"
	got := keys.Load().Reveal()
	got[1] = "changed"
	if got := keys.Load().Reveal(); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("keys = %q", got)
	}
	v := []string{"c"}
	if err := keys.Override(t.Context(), Redact(v), ""); err != nil {
		t.Fatal(err)
	}
	v[0] = "changed"
	if got := keys.Load().Reveal(); !slices.Equal(got, []string{"c"}) {
		t.Errorf("keys = %q", got)
	}
	p := ptr.Load().Reveal()
	*p[0] = 7
	if q := ptr.Load().Reveal(); *q[0] != 1 || q[0] != q[1] {
		t.Errorf("ptr = %v %v", *q[0], q)
	}
	hv := h.Load()
	hv.Keys.Reveal()[0] = "changed"
	hv.M.Reveal()["a"] = 2
	if hv := h.Load(); hv.Keys.Reveal()[0] != "x" || hv.M.Reveal()["a"] != 1 {
		t.Errorf("h = %v %v", hv.Keys.Reveal(), hv.M.Reveal())
	}
	ptrToRedacted := cloneFunc[*Redacted[[]string]](nil)
	r := Redact([]string{"y"})
	if c := ptrToRedacted(&r); c == &r || &c.Reveal()[0] == &r.Reveal()[0] {
		t.Error("a pointer to a Redacted is copied shallowly")
	}
}

// TestRedactedChecks checks that a Redacted var accepts checks of Redacted
// values, whose errors are redacted, and OrZero. Define panics, suggesting
// the code to write, for the package checks that take or compare values.
func TestRedactedChecks(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	notEmpty := Check(func(v Redacted[string]) error {
		if v.Reveal() == "" {
			return errors.New("must not be empty")
		}
		if v.Reveal() == "s3cret-bad" {
			return fmt.Errorf("%s is bad", v.Reveal())
		}
		return nil
	})
	token := s.Define("token", Redact("s3cret"), "", notEmpty, Dynamic())
	opt := s.Define("opt", Redacted[string]{}, "", OrZero(notEmpty), Dynamic())
	panicky := s.Define("panicky", Redacted[string]{}, "", Check(func(v Redacted[string]) error {
		if v.Reveal() != "" {
			panic(v.Reveal())
		}
		return nil
	}), Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	err := panicky.Override(t.Context(), Redact("s3cret-panic"), "admin")
	if p, ok := errors.AsType[*PanicError](err); !ok || p.Value != "(redacted, as panicky is secret)" || strings.Contains(err.Error(), "s3cret") {
		t.Errorf("error %v", err)
	}
	for _, err := range []error{token.Override(t.Context(), Redact("s3cret-bad"), ""), patch(s, "token", "s3cret-bad", ""), opt.Override(t.Context(), Redact("s3cret-bad"), "")} {
		if err == nil || strings.Contains(err.Error(), "s3cret") || !strings.Contains(err.Error(), "(redacted)") {
			t.Errorf("error %v", err)
		}
	}
	if err := token.Override(t.Context(), Redact(""), ""); err == nil {
		t.Error("no error for an empty token")
	}
	if err := opt.Override(t.Context(), Redact(""), ""); err != nil {
		t.Errorf("OrZero: %v", err)
	}

	for _, tt := range []struct {
		opt  VarOption
		want string
	}{
		{NotEmpty(), `midflight: Define("k"): NotEmpty() given to a var of type midflight.Redacted[string], whose checks take Redacted values; write Check(func(v midflight.Redacted[string]) error { ... v.Reveal() ... })`},
		{OneOf("a", "b"), `OneOf(string) given to a var of type midflight.Redacted[string], whose checks take Redacted values`},
		{OrZero(NotEmpty()), `NotEmpty() given to a var of type midflight.Redacted[string]`},
		{Check(func(string) error { return nil }), `Check(func(string) error) given to a var of type midflight.Redacted[string]; give a func(midflight.Redacted[string]) error`},
	} {
		func() {
			defer func() {
				if got := fmt.Sprint(recover()); !strings.Contains(got, tt.want) {
					t.Errorf("panic %s, want %s", got, tt.want)
				}
			}()
			New(WithLogger(discard)).Define("k", Redacted[string]{}, "", tt.opt)
		}()
	}
	for _, opt := range []VarOption{Positive(), NonNegative(), Between(1, 9), Min(1), Max(9)} {
		func() {
			defer func() {
				if got := fmt.Sprint(recover()); !strings.Contains(got, "given to a var of type midflight.Redacted[int], whose checks take Redacted values") {
					t.Errorf("panic %s", got)
				}
			}()
			New(WithLogger(discard)).Define("k", Redacted[int]{}, "", opt)
		}()
	}
}

// TestRedactedInStruct checks that a Redacted field of a struct var that is
// not secret shows as "[redacted]" in the logs and in the text of the value,
// and that a YAML error in the field value does not quote it. The struct
// itself stays not secret.
func TestRedactedInStruct(t *testing.T) {
	t.Parallel()
	type db struct {
		User string
		Pin  Redacted[int]
		Keys Redacted[map[string]int]
	}
	var logs bytes.Buffer
	path := writeFile(t, "db: {user: app, pin: 1234}\n")
	s := New(WithFiles(path), WithEnvPrefix("APP"), WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	v := s.Define("db", db{}, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := v.Load(); got.User != "app" || got.Pin.Reveal() != 1234 {
		t.Errorf("db = %+v", got)
	}
	if got, want := v.String(), `{user: app, pin: "[redacted]", keys: "[redacted]"}`; got != want || v.Info().Secret {
		t.Errorf("String() = %s, want %s", got, want)
	}
	for _, tt := range []struct{ file, want string }{
		{"db: {pin: s3cret-text}\n", path + `:1:11: db: yaml: cannot unmarshal YAML string into Go int: invalid value (redacted) (at "/pin")`},
		{"db: {pin: 0644}\n", path + `:1:11: db: yaml: cannot unmarshal YAML number into Go int: invalid value (redacted) (at "/pin")`},
		{"db: {pin: true}\n", path + `:1:11: db: yaml: cannot unmarshal YAML boolean into Go int: invalid value (redacted) (at "/pin")`},
		{"db:\n  keys:\n    s3cret-key: s3cret-value\n", path + `:3:5: db: yaml: cannot unmarshal YAML string into Go int: invalid value (redacted) (at "/keys")`},
	} {
		replaceFile(t, path, tt.file)
		err := s.Reload(t.Context())
		wantError(t, err, tt.want)
		if err != nil && (strings.Contains(err.Error(), "s3cret") || strings.Contains(withoutPath(err.Error(), path), "644")) {
			t.Errorf("error %v", err)
		}
	}
	replaceFile(t, path, "db: {user: app, pin: 4321}\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	if !strings.Contains(logs.String(), `value="{user: app, pin: \"[redacted]\", keys: \"[redacted]\"}"`) || strings.Contains(withoutPath(logs.String(), path), "4321") {
		t.Errorf("logs:\n%s", logs.String())
	}
}
