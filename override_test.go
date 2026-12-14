// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"testing/synctest"
)

// TestOnOverride checks that OnOverride reports each successful override
// and clear after Init once, in order, once applied, with its origin, text
// and whether it clears. Refused changes, clears that change nothing and
// overrides staged before Init are not reported. A refused clear names its
// origin in its error.
func TestOnOverride(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	a := s.Define("a", 10, "", Dynamic(), Between(0, 100))
	b := s.Define("b", 50, "", Dynamic())
	port := s.Define("port", 80, "")
	s.Check(func(snap *Snapshot) error {
		a, b := a.In(snap), b.In(snap)
		if a == 77 {
			panic("check bug")
		}
		if a > b {
			return errors.New("a exceeds b")
		}
		return nil
	})
	var calls opCalls
	s.OnOverride(context.Background(), func(origin string, ops []OverrideOp) {
		calls.record(origin, ops)
		// The override is applied, and no lock of the Set is held.
		for _, op := range ops {
			info := infoOf(s, op.Key)
			if !op.Clear && (info.Text != op.Text || info.Source != SourceOverride || info.Origin != origin) ||
				op.Clear && info.Source == SourceOverride {
				t.Errorf("%s %+v: Info %+v", origin, op, info)
			}
		}
		s.Snapshot()
	})

	// Overrides before Init are part of startup: not reported.
	for _, err := range []error{a.Override(t.Context(), 20, "deploy"), a.ClearOverride(t.Context(), "deploy"), a.Override(t.Context(), 30, "deploy"), port.Override(t.Context(), 81, "deploy")} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantValue(t, a, 30, SourceOverride)
	calls.want(t) // before and at Init: none

	for _, change := range []func() error{
		func() error { return a.Override(context.Background(), 40, "peer:b") },
		func() error { return a.Override(context.Background(), 40, "peer:b") }, // the same value and origin again
		func() error { return a.Override(context.Background(), 40, "admin") },  // the origin alone
		func() error { return patch(s, "a", "45", "http") },
		func() error { return a.ClearOverride(context.Background(), "admin") },
		func() error { return a.ClearOverride(context.Background(), "admin") }, // nothing to clear
		func() error { return clearKey(s, "a", "ops") },
		func() error { return a.Override(context.Background(), 5, "peer:c") },
		func() error { return clearKey(s, "a", "peer:c") },
	} {
		if err := change(); err != nil {
			t.Fatal(err)
		}
		syncSet(t, s) // fn sees the Info of each operation
	}
	wantError(t, a.Override(t.Context(), 101, "admin"), "is not between")
	wantError(t, a.Override(t.Context(), 60, "admin"), "a exceeds b")
	wantError(t, a.Override(t.Context(), 77, "admin"), "panic: check bug")
	wantError(t, patch(s, "a", "x", "admin"), "midflight: a: ")
	wantError(t, port.Override(t.Context(), 82, "admin"), "restart-only")
	err := port.ClearOverride(t.Context(), "ops")
	if e, ok := errors.AsType[*Error](err); !ok || !errors.Is(err, ErrRestartOnly) || e.Key != "port" || e.Source != SourceOverride || e.Origin != "ops" {
		t.Errorf("refused clear: %#v", err)
	}
	syncSet(t, s)
	calls.want(t,
		opCall{"peer:b", []OverrideOp{replace("a", "40")}},
		opCall{"peer:b", []OverrideOp{replace("a", "40")}},
		opCall{"admin", []OverrideOp{replace("a", "40")}},
		opCall{"http", []OverrideOp{replace("a", "45")}}, // a does not merge: its text gives its value
		opCall{"admin", []OverrideOp{clearOp("a")}},
		opCall{"peer:c", []OverrideOp{replace("a", "5")}},
		opCall{"peer:c", []OverrideOp{clearOp("a")}},
	)
	wantValue(t, a, 10, SourceDefault)
	wantValue(t, port, 81, SourceOverride)
}

// overrideDB is a merging struct var for the tests of operation kinds.
type overrideDB struct {
	Host     string            `yaml:"host"`
	Port     int               `yaml:"port"`
	Tags     map[string]string `yaml:"tags"`
	Password Redacted[string]  `yaml:"password"`
}

// TestOverrideOpKinds checks the operations OnOverride reports for an
// update: one call, in the order of each var's first change, with each
// var's last change. Tx.Patch of a struct or map var gives a patch with
// its text. Var.Override, Tx.Override, Tx.Apply replaces and Tx.Patch of
// a var that does not merge (a list given as a, b included) give a
// replace with the whole value, Redacted and secret values revealed. A
// clear gives a clear, and an update whose clears change nothing no call.
func TestOverrideOpKinds(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard), WithFS(fstest.MapFS{"c.yaml": {Data: []byte("db: {host: prod, port: 5432, tags: {a: x}}\n")}}), WithFiles("c.yaml"))
	db := s.Define("db", overrideDB{Tags: map[string]string{"d": "y"}}, "", Dynamic())
	tags := s.Define("tags", []string{"a"}, "", Dynamic())
	token := s.Define("token", "", "", Secret(), Dynamic())
	limits := s.Define("limits", map[string]int{"x": 1}, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var calls opCalls
	s.OnOverride(context.Background(), calls.record)

	err := s.Update(t.Context(), "admin", func(tx *Tx) error {
		tx.Patch("db", "{host: x}") // replaced by the patch below, in this position
		tx.Patch("tags", "b, c")
		tx.Override(token, "s3cret")
		tx.Apply(OverrideOp{Key: "limits", Text: "{y: 2}"})
		tx.Patch("db", "{port: 6432, password: pw}")
		tx.ClearOverride("token") // the last change of token: a clear without an override
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	calls.want(t, opCall{"admin", []OverrideOp{
		patchOp("db", "{port: 6432, password: pw}"),
		replace("tags", "[b, c]"),
		replace("limits", "{y: 2}"),
	}})
	if got, want := limits.Load(), map[string]int{"y": 2}; !reflect.DeepEqual(got, want) {
		t.Errorf("limits = %v, want %v: a replace of Apply reads onto nothing", got, want)
	}
	if got, want := tags.Load(), []string{"b", "c"}; !slices.Equal(got, want) {
		t.Errorf("tags = %q, want %q", got, want)
	}
	if got := db.Load(); got.Host != "prod" || got.Port != 6432 || got.Password.Reveal() != "pw" || !reflect.DeepEqual(got.Tags, map[string]string{"a": "x", "d": "y"}) {
		t.Errorf("db = %+v", got)
	}

	full := overrideDB{Host: "h", Port: 1, Tags: map[string]string{"k": "v"}, Password: Redact("s3cret-pw")}
	for _, err := range []error{
		db.Override(t.Context(), full, "peer:a"),
		token.Override(t.Context(), "s3cret-2", "admin"),
		s.Update(t.Context(), "admin", func(tx *Tx) error {
			tx.ClearOverride("db")
			tx.ClearOverride("token")
			return nil
		}),
		s.Update(t.Context(), "admin", func(tx *Tx) error { tx.ClearOverride("token"); return nil }), // nothing to clear
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	syncSet(t, s)
	calls.want(t,
		opCall{"peer:a", []OverrideOp{replace("db", "{host: h, port: 1, tags: {k: v}, password: s3cret-pw}")}},
		opCall{"admin", []OverrideOp{replace("token", "s3cret-2")}},
		opCall{"admin", []OverrideOp{clearOp("db"), clearOp("token")}},
	)
	if got := infoOf(s, "db").Text; strings.Contains(got, "s3cret") {
		t.Errorf("Info.Text of db shows the Redacted value: %s", got)
	}
	wantValue(t, token, "", SourceDefault)
}

// TestApplyReplays checks that operations reported by one Set, replayed on
// another with Tx.Apply, give it the same overrides. A replace gives the
// same value whatever the files (struct, map with deleted entries, list,
// secret, Redacted, nil pointer, KeyValues; FuzzText covers more types).
// A patch merges onto the replaying Set's own files, and a clear leaves no
// override.
func TestApplyReplays(t *testing.T) {
	t.Parallel()
	type vars struct {
		db     *Var[overrideDB]
		list   *Var[[]string]
		m      *Var[map[string]*int]
		secret *Var[string]
		red    *Var[Redacted[[]string]]
		ptr    *Var[*string]
		kv     *Var[KeyValues]
		dur    *Var[map[string]int]
	}
	newSet := func(file string) (*Set, vars) {
		s := New(WithLogger(discard), WithFS(fstest.MapFS{"c.yaml": {Data: []byte(file)}}), WithFiles("c.yaml"))
		live := Dynamic()
		v := vars{
			db:     s.Define("db", overrideDB{}, "", live),
			list:   s.Define("list", []string{"a"}, "", live),
			m:      s.Define("m", map[string]*int{"keep": nil}, "", live),
			secret: s.Define("secret", "", "", Secret(), live),
			red:    s.Define("red", Redact([]string{"x"}), "", live),
			ptr:    s.Define("ptr", new(string), "", live),
			kv:     s.Define("kv", KeyValues{"A": "1"}, "", live),
			dur:    s.Define("dur", map[string]int{"z": 26}, "", live),
		}
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		return s, v
	}
	a, va := newSet("db: {host: a-host, port: 1, tags: {t: a}}\n")
	b, vb := newSet("db: {host: b-host, port: 2, tags: {t: b, u: b}}\n")
	var calls opCalls
	a.OnOverride(context.Background(), calls.record)
	one := 1
	for _, err := range []error{
		va.db.Override(t.Context(), overrideDB{Host: "h", Tags: map[string]string{"x": "y"}, Password: Redact("s3cret")}, "admin"),
		va.list.Override(t.Context(), []string{"p, q", "r"}, "admin"),
		va.m.Override(t.Context(), map[string]*int{"one": &one}, "admin"),
		va.secret.Override(t.Context(), "s3cret: \"quoted\"", "admin"),
		va.red.Override(t.Context(), Redact([]string{"s3cret-1", "s3cret-2"}), "admin"),
		va.ptr.Override(t.Context(), nil, "admin"),
		va.kv.Override(t.Context(), KeyValues{"B": "x,y=z"}, "admin"),
		patch(a, "dur", "{y: 25}", "admin"),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	syncSet(t, a)
	got := calls.take()
	if len(got) != 8 {
		t.Fatalf("got %d calls, want 8: %v", len(got), got)
	}
	for _, c := range got {
		if err := b.Update(t.Context(), "peer:a", func(tx *Tx) error {
			for _, op := range c.ops {
				tx.Apply(op)
			}
			return nil
		}); err != nil {
			t.Fatalf("Apply %v: %v", c, err)
		}
	}
	same := func(name string, x, y any) {
		t.Helper()
		if !reflect.DeepEqual(x, y) {
			t.Errorf("%s: %#v on the peer, want %#v", name, y, x)
		}
	}
	same("db", va.db.Load().Password.Reveal(), vb.db.Load().Password.Reveal())
	dbA, dbB := va.db.Load(), vb.db.Load()
	dbA.Password, dbB.Password = Redacted[string]{}, Redacted[string]{}
	same("db", dbA, dbB) // not merged onto the files of b
	same("list", va.list.Load(), vb.list.Load())
	same("m", va.m.Load(), vb.m.Load())
	same("secret", va.secret.Load(), vb.secret.Load())
	same("red", va.red.Load().Reveal(), vb.red.Load().Reveal())
	same("ptr", va.ptr.Load(), vb.ptr.Load())
	same("kv", va.kv.Load(), vb.kv.Load())
	same("dur", map[string]int{"y": 25, "z": 26}, vb.dur.Load())
	if info := infoOf(b, "db"); info.Source != SourceOverride || info.Origin != "peer:a" {
		t.Errorf("db on the peer: %+v", info)
	}

	// A patch merges onto the files of each node.
	if err := patch(a, "db", "{port: 9, tags: {t: null}}", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := va.list.ClearOverride(t.Context(), "admin"); err != nil {
		t.Fatal(err)
	}
	syncSet(t, a)
	for _, c := range calls.take() {
		if err := b.Update(t.Context(), "peer:a", func(tx *Tx) error {
			for _, op := range c.ops {
				tx.Apply(op)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := vb.db.Load(), (overrideDB{Host: "b-host", Port: 9, Tags: map[string]string{"u": "b"}}); !reflect.DeepEqual(got, want) {
		t.Errorf("db on the peer = %+v, want %+v", got, want)
	}
	wantSlice := []string{"a"}
	same("list", wantSlice, vb.list.Load())
	if info := infoOf(b, "list"); info.Source != SourceDefault {
		t.Errorf("list on the peer: %+v", info)
	}
}

// TestApplyErrors checks that Tx.Apply fails the update for an unknown
// key, unreadable text or a value that fails a check, as other Tx changes
// do, and that Clear wins over Patch.
func TestApplyErrors(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	a := s.Define("a", 1, "", Dynamic(), Between(0, 10))
	m := s.Define("m", map[string]int{"x": 1}, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	apply := func(ops ...OverrideOp) error {
		return s.Update(context.Background(), "peer:x", func(tx *Tx) error {
			for _, op := range ops {
				tx.Apply(op)
			}
			return nil
		})
	}
	err := apply(replace("a", "2"), replace("nope", "1"))
	if !errors.Is(err, ErrUnknownKey) {
		t.Errorf("unknown key: %v", err)
	}
	wantError(t, apply(replace("a", "x")), "midflight: a: ")
	wantError(t, apply(replace("a", "11")), "midflight: a: 11 is not between 0 and 10")
	wantError(t, apply(replace("m", "{y: x}")), "midflight: m: ")
	wantValue(t, a, 1, SourceDefault)
	if err := apply(replace("a", "3"), replace("m", "{y: 2}")); err != nil {
		t.Fatal(err)
	}
	wantValue(t, a, 3, SourceOverride)
	if err := apply(OverrideOp{Key: "a", Text: "4", Patch: true, Clear: true}); err != nil {
		t.Fatal(err)
	}
	wantValue(t, a, 1, SourceDefault)
	if got, want := m.Load(), map[string]int{"y": 2}; !reflect.DeepEqual(got, want) {
		t.Errorf("m = %v, want %v", got, want)
	}
	wantPanicMsg(t, "midflight: Tx.Apply called after the function given to Set.Update returned", func() {
		var kept *Tx
		s.Update(context.Background(), "", func(tx *Tx) error { kept = tx; return nil })
		kept.Apply(replace("a", "1"))
	})
}

// TestOverrides checks that Overrides lists nothing before Init. After
// Init it lists the overrides of Dynamic vars, staged ones included, by
// key: patches with the Tx.Patch text for merging vars, replaces
// otherwise, which another Set replays with Tx.Apply. Restart-only vars
// and cleared overrides are left out.
func TestOverrides(t *testing.T) {
	t.Parallel()
	newSet := func() (*Set, *Var[overrideDB], *Var[int], *Var[string]) {
		s := New(WithLogger(discard))
		db := s.Define("db", overrideDB{Host: "def"}, "", Dynamic())
		b := s.Define("b", 1, "", Dynamic())
		token := s.Define("a.token", "", "", Secret(), Dynamic())
		s.Define("port", 80, "")
		return s, db, b, token
	}
	s, db, b, token := newSet()
	if err := patch(s, "db", "{port: 5}", "deploy"); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(t.Context(), "deploy", func(tx *Tx) error { tx.Patch("port", "81"); return nil }); err != nil {
		t.Fatal(err)
	}
	if ops := s.Overrides(); ops != nil {
		t.Errorf("before Init: %+v, want nil", ops)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := b.Override(t.Context(), 7, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := token.Override(t.Context(), "s3cret", "admin"); err != nil {
		t.Fatal(err)
	}
	ops := s.Overrides()
	want := []OverrideOp{replace("a.token", "s3cret"), replace("b", "7"), patchOp("db", "{port: 5}")}
	if !slices.Equal(ops, want) {
		t.Errorf("Overrides() = %+v\nwant %+v", ops, want)
	}

	peer, pdb, pb, ptoken := newSet()
	if err := peer.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := peer.Update(t.Context(), "peer:s", func(tx *Tx) error {
		for _, op := range ops {
			tx.Apply(op)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(pdb.Load(), db.Load()) {
		t.Errorf("db on the peer = %+v, want %+v", pdb.Load(), db.Load())
	}
	wantValue(t, pb, 7, SourceOverride)
	wantValue(t, ptoken, "s3cret", SourceOverride)
	if got := peer.Overrides(); !slices.Equal(got, want) {
		t.Errorf("Overrides() of the peer = %+v\nwant %+v", got, want)
	}

	if err := clearKey(s, "db", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := db.Override(t.Context(), overrideDB{Port: 3}, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := b.ClearOverride(t.Context(), "admin"); err != nil {
		t.Fatal(err)
	}
	want = []OverrideOp{replace("a.token", "s3cret"), replace("db", "{host: \"\", port: 3, tags: null, password: \"\"}")}
	if got := s.Overrides(); !slices.Equal(got, want) {
		t.Errorf("Overrides() = %+v\nwant %+v", got, want)
	}
}

// overrideMarshalBug is a value whose marshaler panics or fails when its
// text says so.
type overrideMarshalBug string

func (b overrideMarshalBug) MarshalText() ([]byte, error) {
	switch b {
	case "panic":
		panic("marshal bug")
	case "fail":
		return nil, errors.New("marshal failure")
	}
	return []byte(b), nil
}

func (b *overrideMarshalBug) UnmarshalText(text []byte) error {
	*b = overrideMarshalBug(text)
	return nil
}

// TestOverrideMarshalBug checks that an override whose value cannot be
// encoded is applied but left out of the OnOverride call, which keeps the
// other operations; a marshaler panic is logged and reported, an error
// logged. Overrides leaves out a value whose marshaler fails and lets a
// marshaler panic reach the caller.
func TestOverrideMarshalBug(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	var r recorder
	s := New(WithLogger(textLogger(&logs, false)), WithMetricsHooks(r.metrics()))
	v := s.Define("v", overrideMarshalBug("ok"), "", Dynamic())
	w := s.Define("w", 1, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var calls opCalls
	s.OnOverride(context.Background(), calls.record)
	for _, text := range []string{"panic", "fail"} {
		if err := s.Update(t.Context(), "admin", func(tx *Tx) error {
			tx.Override(v, overrideMarshalBug(text))
			tx.Override(w, 2)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := v.Override(t.Context(), "panic", "admin"); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	calls.want(t, opCall{"admin", []OverrideOp{replace("w", "2")}}, opCall{"admin", []OverrideOp{replace("w", "2")}})
	r.wantPanics(t, "v/marshal", "v/marshal", "v/marshal", "v/marshal") // from the change logs and the OnOverride calls
	for _, want := range []string{
		`level=ERROR msg="midflight: override not reported: its value cannot be encoded" key=v origin=admin err=`,
		`marshal failure`,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("no record %s in\n%s", want, logs.String())
		}
	}
	func() {
		defer func() {
			if r := recover(); r != "marshal bug" {
				t.Errorf("Overrides panicked with %v, want the panic of the marshaler", r)
			}
		}()
		s.Overrides()
	}()
	if err := v.Override(t.Context(), "fail", "admin"); err != nil {
		t.Fatal(err)
	}
	if got, want := s.Overrides(), []OverrideOp{replace("w", "2")}; !slices.Equal(got, want) {
		t.Errorf("Overrides() = %+v, want %+v", got, want)
	}
}

// TestOnOverrideNotFolded checks that every update reaches fn in order,
// even while a busy observer of the var folds its changes, and that
// writers do not wait for a running call of fn.
func TestOnOverrideNotFolded(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	a := s.Define("a", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var (
		mu       sync.Mutex
		observed []int
		calls    opCalls
	)
	entered, release := make(chan struct{}), make(chan struct{})
	a.Observe(context.Background(), func(c Change[int]) {
		mu.Lock()
		observed = append(observed, c.Value)
		mu.Unlock()
		if c.Value == 1 {
			close(entered)
			<-release
		}
	})
	hookEntered, hookRelease := make(chan struct{}), make(chan struct{})
	s.OnOverride(context.Background(), func(origin string, ops []OverrideOp) {
		calls.record(origin, ops)
		if origin == "slow" {
			close(hookEntered)
			<-hookRelease
		}
	})
	if err := a.Override(t.Context(), 1, "x"); err != nil {
		t.Fatal(err)
	}
	<-entered // the observer is busy with 1
	if err := a.Override(t.Context(), 9, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := a.Override(t.Context(), 7, "peer:b"); err != nil {
		t.Fatal(err)
	}
	calls.want(t, opCall{"x", []OverrideOp{replace("a", "1")}}) // while the observer is busy
	close(release)
	syncSet(t, s)
	calls.want(t, opCall{"admin", []OverrideOp{replace("a", "9")}}, opCall{"peer:b", []OverrideOp{replace("a", "7")}})
	mu.Lock()
	if want := []int{0, 1, 7}; !slices.Equal(observed, want) { // 9 folded
		t.Errorf("observed %v, want %v", observed, want)
	}
	mu.Unlock()

	if err := a.Override(t.Context(), 2, "slow"); err != nil {
		t.Fatal(err)
	}
	<-hookEntered // fn is running, and Override does not wait for it
	if err := a.Override(t.Context(), 3, "fast"); err != nil {
		t.Fatal(err)
	}
	close(hookRelease)
	syncSet(t, s)
	calls.want(t, opCall{"slow", []OverrideOp{replace("a", "2")}}, opCall{"fast", []OverrideOp{replace("a", "3")}})
}

// TestOnOverridePanic checks that a panic in fn is logged and reported
// (redacted if the call has an operation of a secret var), keeps the
// override applied and the change successful, and does not keep the
// operations from other functions. fn stays registered.
func TestOnOverridePanic(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	var r recorder
	s := New(WithLogger(textLogger(&logs, false)), WithMetricsHooks(r.metrics()))
	a := s.Define("a", 0, "", Dynamic())
	token := s.Define("token", "", "", Secret(), Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var calls, others int
	s.OnOverride(context.Background(), func(_ string, ops []OverrideOp) {
		calls++
		for _, op := range ops {
			if op.Text == "1" || op.Key == "token" {
				panic("hook bug " + op.Text)
			}
		}
	})
	s.OnOverride(context.Background(), func(string, []OverrideOp) { others++ })
	if err := a.Override(t.Context(), 1, "admin"); err != nil {
		t.Fatal(err)
	}
	wantValue(t, a, 1, SourceOverride)
	if err := a.ClearOverride(t.Context(), "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(t.Context(), "admin", func(tx *Tx) error {
		tx.Override(a, 2)
		tx.Override(token, "s3cret")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	if calls != 3 || others != 3 {
		t.Errorf("%d calls and %d of the other function, want 3 each", calls, others)
	}
	r.wantPanics(t, "a/on_override", "/on_override")
	for _, want := range []string{
		`level=ERROR msg="midflight: OnOverride function panicked, override applied" key=a origin=admin err="midflight: admin: a: panic: hook bug 1" stack="goroutine `,
		`level=ERROR msg="midflight: OnOverride function panicked, override applied" origin=admin err="midflight: admin: panic: (redacted, as token is secret)"`,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("no record %s in\n%s", want, logs.String())
		}
	}
	if strings.Contains(logs.String(), "s3cret") {
		t.Errorf("secret in the logs:\n%s", logs.String())
	}
	if got, want := PanicOnOverride.String(), "on_override"; got != want {
		t.Errorf("PanicOnOverride = %q, want %q", got, want)
	}
}

// TestOnOverrideStop checks that fn is not called once stopped (even from
// within fn) or once its context is done, that a done context registers
// nothing, and that OnOverride panics without a function or a context.
func TestOnOverrideStop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := New(WithLogger(discard))
		a := s.Define("a", 0, "", Dynamic())
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		var got []string
		var stop func()
		stop = s.OnOverride(context.Background(), func(_ string, ops []OverrideOp) {
			got = append(got, ops[0].Text)
			stop()
		})
		ctx, cancel := context.WithCancel(context.Background())
		var byCtx []string
		s.OnOverride(ctx, func(_ string, ops []OverrideOp) { byCtx = append(byCtx, ops[0].Text) })
		a.Override(t.Context(), 1, "")
		synctest.Wait() // delivered
		cancel()
		synctest.Wait() // stopped on the context.AfterFunc goroutine
		a.Override(t.Context(), 2, "")
		called := false
		s.OnOverride(ctx, func(string, []OverrideOp) { called = true })()
		a.Override(t.Context(), 3, "")
		synctest.Wait()
		if !slices.Equal(got, []string{"1"}) || !slices.Equal(byCtx, []string{"1"}) || called {
			t.Errorf("got %v and %v, called %v; want [1], [1] and no call", got, byCtx, called)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if len(s.overrideHooks) != 0 {
			t.Errorf("%d functions left", len(s.overrideHooks))
		}
	})
	s := New()
	wantPanicMsg(t, "midflight: OnOverride called with a nil function", func() { s.OnOverride(context.Background(), nil) })
	var nilCtx context.Context
	wantPanicMsg(t, "midflight: OnOverride called with a nil Context", func() { s.OnOverride(nilCtx, func(string, []OverrideOp) {}) })
}
