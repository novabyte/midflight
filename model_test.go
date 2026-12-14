// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestModel runs random operations on Sets and compares each Set with a
// plain reference model after every operation. The operations cover every
// source: file rewrites, Reload, a second Init, environment variables and
// flags (which only Init reads), overrides and clears (alone or batched
// with Set.Update) and snapshots. Overrides made before Init are made one
// by one or in one Update.
//
// After each operation, once delivered (see syncSet), it compares:
//   - whether the operation fails, and its error; a failed operation must
//     change nothing;
//   - the value, source and origin of every var through Load, Info, the
//     flag, Snapshot and All;
//   - the Status, the observer and Set.OnOverride calls, Set.Overrides,
//     and the snapshots taken earlier.
//
// Besides int vars, the struct var p merges its sources: file onto
// default, env onto file, flag onto env, and Tx.Patch text onto the flag.
// Merged layers are rebuilt on each reload, including the startup
// override for the restart checks. Var.Override, Tx.Override and an
// Tx.Apply replace set the whole value. With odd seeds, the var c is
// Required: an update that leaves only its default set, now or after a
// restart, fails.
func TestModel(t *testing.T) {
	// Not parallel: t.Setenv.
	for seed := range uint64(20) {
		t.Run(fmt.Sprint("seed=", seed), func(t *testing.T) {
			// Not parallel: t.Setenv.
			newModelRun(t, seed).run(200)
		})
	}
}

// modelPrefix is the environment prefix of the Sets of TestModel.
const modelPrefix = "MIDFLIGHT_MODEL"

// modelEnv returns the environment variable of key.
func modelEnv(key string) string {
	return modelPrefix + "_" + strings.ToUpper(strings.ReplaceAll(key, ".", "_"))
}

// modelPairKey is the key of the struct var of TestModel.
const modelPairKey = "p"

// modelPair is the type of the struct var of TestModel. Its var check
// wants each field between 0 and 100 and a sum of at most 150; a Set
// check wants x <= y. The sum check makes a reload fail when a source
// merged onto the new files gives a bad value.
type modelPair struct{ X, Y int }

// modelPairDefault is the default of the struct var of TestModel.
var modelPairDefault = modelPair{X: 30, Y: 70}

// A modelPatch is a YAML value of the struct var. It sets some fields (a
// null field sets nothing, so it keeps the value below), or, if null
// itself, nothing at all: the source then gives no value.
type modelPatch struct {
	null bool
	x, y *int
}

// apply returns the patch merged onto v. A null patch gives no value, so
// callers make no layer of it; for one, apply changes nothing.
func (pt *modelPatch) apply(v modelPair) modelPair {
	if pt.x != nil {
		v.X = *pt.x
	}
	if pt.y != nil {
		v.Y = *pt.y
	}
	return v
}

// modelCheck returns the error message of the var check of key for v, or
// "".
func modelCheck(key string, v any) string {
	if key != modelPairKey {
		if n := v.(int); n < 0 || n > 100 {
			return fmt.Sprintf("%d is not between 0 and 100", n)
		}
		return ""
	}
	p := v.(modelPair)
	for _, f := range []struct {
		name string
		v    int
	}{{"x", p.X}, {"y", p.Y}} {
		if f.v < 0 || f.v > 100 {
			return fmt.Sprintf("%s %d is not between 0 and 100", f.name, f.v)
		}
	}
	if sum := p.X + p.Y; sum > 150 {
		return fmt.Sprintf("x + y %d exceeds 150", sum)
	}
	return ""
}

// modelString returns v, a value of a var, as text.
func modelString(v any) string {
	if p, ok := v.(modelPair); ok {
		return fmt.Sprintf("{x: %d, y: %d}", p.X, p.Y)
	}
	return strconv.Itoa(v.(int))
}

// A modelLayer is the value of a var from one source, if ok. For the
// struct var's env, flag and text override layers, patch is merged again
// when the files change, and text is the override text that OnOverride
// reports as a patch.
type modelLayer struct {
	ok     bool
	value  any
	origin string
	patch  *modelPatch
	text   string
}

// modelLayers holds the layers of every var, by source and key. Index 0
// (the zero Source) is unused.
type modelLayers [numSources + 1]map[string]modelLayer

// get returns the value of key from the highest layer that has one, with
// its source and origin.
func (ls *modelLayers) get(key string) (any, Source, string) { return ls.below(key, SourceOverride+1) }

// below returns the value of key from the highest layer below src that
// has one, with its source and origin.
func (ls *modelLayers) below(key string, src Source) (any, Source, string) {
	src--
	for !ls[src][key].ok {
		src--
	}
	l := ls[src][key]
	return l.value, src, l.origin
}

// clone returns a copy of ls whose maps can be changed independently.
func (ls *modelLayers) clone() modelLayers {
	var c modelLayers
	for i := range ls {
		c[i] = maps.Clone(ls[i])
	}
	return c
}

// A modelText is the text of a value and, if ok, what it parses to: an
// int, or the patch of the struct var, unless null, which gives no value
// (the source sets nothing).
type modelText struct {
	text  string
	value int
	patch *modelPatch
	ok    bool
	null  bool
}

// A modelFile is a YAML file written by TestModel, with the values it
// provides. A bad file fails to load, whatever its values.
type modelFile struct {
	text   string
	values map[string]modelLayer
	bad    bool
}

// A modelWant is the result that the model predicts for an operation.
type modelWant struct {
	err      bool     // the operation fails
	msg      string   // the exact error message, if known
	contains []string // substrings of the error message

	ops []opCall // the calls of OnOverride, in order

	overridden []string              // vars whose override the operation sets or clears
	start      map[string]modelLayer // startup overrides, rebuilt if the operation reads the sources
}

// A model is the reference that TestModel compares a Set with. The vars
// are ints between 0 and 100, plus the struct var p. The Set checks that
// a <= b, g.x <= g.y and p.x <= p.y.
type model struct {
	keys    []string // in key order
	layers  modelLayers
	start   map[string]modelLayer // overrides made before Init, which a restart makes again
	changed map[string]bool       // vars whose override was set or cleared after Init
	file    modelFile             // the file on disk
	environ map[string]modelText  // the environment variables, by key
	failing bool                  // the last Init or Reload failed
	mustSet string                // the key of the Required var, or ""
}

// update returns what an update to next gives. It fails, in this order:
//   - if bad, with an error containing contains;
//   - if the Required var is unset;
//   - if the Set checks fail.
//
// Each of the last two is checked on next, then, if start is not nil, on
// the layers a restart would give: next with start as the overrides.
func (m *model) update(next modelLayers, start map[string]modelLayer, bad bool, contains []string) (modelLayers, modelWant) {
	if bad {
		return next, modelWant{err: true, contains: contains}
	}
	if msg := m.unset(next, ""); msg != "" {
		return next, modelWant{err: true, msg: msg}
	}
	if start != nil {
		sources := next.clone()
		sources[SourceOverride] = start
		if msg := m.unset(sources, "after a restart: "); msg != "" {
			return next, modelWant{err: true, msg: msg}
		}
	}
	msgs := setChecks(next, "midflight: ")
	if len(msgs) == 0 && start != nil {
		sources := next.clone()
		sources[SourceOverride] = start
		msgs = setChecks(sources, "midflight: after a restart: ")
	}
	if len(msgs) > 0 {
		return next, modelWant{err: true, msg: strings.Join(msgs, "\n")}
	}
	return next, modelWant{start: start}
}

// unset returns the error of the Required var, with prefix before its
// key, if only its default sets it in layers. Otherwise it returns "".
func (m *model) unset(layers modelLayers, prefix string) string {
	if m.mustSet == "" {
		return ""
	}
	if _, src, _ := layers.get(m.mustSet); src != SourceDefault {
		return ""
	}
	key := m.mustSet
	return fmt.Sprintf("midflight: %s%s: required: set $%s, -%s, or %s in a file", prefix, key, modelEnv(key), key, key)
}

// setChecks returns the errors of the Set checks on layers, each starting
// with prefix.
func setChecks(layers modelLayers, prefix string) []string {
	var msgs []string
	for _, keys := range [][2]string{{"a", "b"}, {"g.x", "g.y"}, {"p.x", "p.y"}} {
		var lo, hi int
		read := keys[:] // the vars that the check reads
		if keys[0] == "p.x" {
			v, _, _ := layers.get(modelPairKey)
			lo, hi, read = v.(modelPair).X, v.(modelPair).Y, []string{modelPairKey}
		} else {
			l, _, _ := layers.get(keys[0])
			h, _, _ := layers.get(keys[1])
			lo, hi = l.(int), h.(int)
		}
		if lo <= hi {
			continue
		}
		msg := fmt.Sprintf("%s%s %d exceeds %s %d", prefix, keys[0], lo, keys[1], hi)
		var from []string // the error names values read from non-default sources
		for _, key := range read {
			if _, src, origin := layers.get(key); src != SourceDefault {
				from = append(from, fmt.Sprintf("%s from %s %q", key, src, origin))
			}
		}
		if len(from) > 0 {
			msg += " (read " + strings.Join(from, ", ") + ")"
		}
		msgs = append(msgs, msg)
	}
	return msgs
}

// commit applies next unless want is an error, and returns want.
func (m *model) commit(next modelLayers, want modelWant) modelWant {
	if !want.err {
		m.layers = next
		if want.start != nil {
			m.start = want.start
		}
		for _, key := range want.overridden {
			m.changed[key] = true
		}
	}
	return want
}

// reload returns what reading the file, and the environment if initialize
// is true (at Init), gives. The struct var's file value is checked only
// if the file has no other problem. Its env, flag and text override values
// are then merged onto the new file value and checked, if nothing failed
// yet. The startup text override is rebuilt separately once the override
// has changed since Init.
func (m *model) reload(initialize bool) (modelLayers, modelWant) {
	next := m.layers.clone()
	next[SourceFile] = make(map[string]modelLayer)
	if initialize {
		next[SourceEnv] = make(map[string]modelLayer)
	}
	var contains []string
	bad := m.file.bad
	fail := func(prefix, msg string) {
		if msg != "" {
			bad = true
			contains = append(contains, prefix+msg)
		}
	}
	for key, l := range m.file.values {
		next[SourceFile][key] = l
		if key != modelPairKey {
			fail(fmt.Sprintf("midflight: %s: %s: ", l.origin, key), modelCheck(key, l.value))
		}
	}
	below := next[SourceDefault][modelPairKey]
	if l, ok := next[SourceFile][modelPairKey]; ok {
		below = l
		if !bad {
			fail(fmt.Sprintf("midflight: %s: %s: ", l.origin, modelPairKey), modelCheck(modelPairKey, l.value))
		}
	}
	if initialize {
		for key, txt := range m.environ {
			prefix := fmt.Sprintf("midflight: $%s: %s: ", modelEnv(key), key)
			switch {
			case txt.text == "" || txt.null: // unset, or sets nothing
			case !txt.ok:
				bad = true
				contains = append(contains, prefix)
			case key == modelPairKey:
				l := modelLayer{ok: true, value: txt.patch.apply(below.value.(modelPair)), origin: "$" + modelEnv(key), patch: txt.patch}
				next[SourceEnv][key] = l
				fail(prefix, modelCheck(key, l.value))
			default:
				next[SourceEnv][key] = modelLayer{ok: true, value: txt.value, origin: "$" + modelEnv(key)}
				fail(prefix, modelCheck(key, txt.value))
			}
		}
		if l := next[SourceEnv][modelPairKey]; l.ok {
			below = l
		}
	}
	start := maps.Clone(m.start)
	if !bad {
	derive:
		for _, src := range []Source{SourceEnv, SourceFlag, SourceOverride} {
			if l := start[modelPairKey]; src == SourceOverride && m.changed[modelPairKey] && l.patch != nil {
				l.value = l.patch.apply(below.value.(modelPair))
				start[modelPairKey] = l
				if msg := modelCheck(modelPairKey, l.value); msg != "" {
					fail(fmt.Sprintf("midflight: after a restart: override %q: %s: ", l.origin, modelPairKey), msg)
					break
				}
			}
			l := next[src][modelPairKey]
			if !l.ok || l.patch == nil || src == SourceEnv && initialize {
				continue
			}
			l.value = l.patch.apply(below.value.(modelPair))
			next[src][modelPairKey] = l
			below = l
			prefix := fmt.Sprintf("midflight: %s: %s: ", l.origin, modelPairKey)
			if src == SourceOverride {
				prefix = fmt.Sprintf("midflight: override %q: %s: ", l.origin, modelPairKey)
				if !m.changed[modelPairKey] { // still the startup override
					start[modelPairKey] = l
				}
			}
			if msg := modelCheck(modelPairKey, l.value); msg != "" {
				fail(prefix, msg)
				break derive
			}
		}
	}
	return m.update(next, start, bad, contains)
}

// override returns what setting the override of key to l gives, or
// removing it if l is not ok. A value that fails its var check gives an
// error with prefix. A restart loses the override, so only the running
// values are checked.
func (m *model) override(key string, l modelLayer, prefix string) (modelLayers, modelWant) {
	if l.ok {
		if msg := modelCheck(key, l.value); msg != "" {
			return m.layers, modelWant{err: true, msg: prefix + msg}
		}
	}
	next := m.layers.clone()
	if l.ok {
		next[SourceOverride][key] = l
	} else {
		delete(next[SourceOverride], key)
	}
	next, want := m.update(next, nil, false, nil)
	want.overridden = []string{key}
	return next, want
}

// clear returns what clearing the override of key from origin gives. It
// reports an OnOverride operation only if key had an override.
func (m *model) clear(key, origin string) (modelLayers, modelWant) {
	next, want := m.override(key, modelLayer{}, "")
	if _, ok := m.layers[SourceOverride][key]; ok && !want.err {
		want.ops = []opCall{{origin, []OverrideOp{clearOp(key)}}}
	}
	return next, want
}

// set returns what overriding key with l gives, with an OnOverride
// operation if it succeeds.
func (m *model) set(key string, l modelLayer, prefix string) (modelLayers, modelWant) {
	next, want := m.override(key, l, prefix)
	if !want.err {
		want.ops = []opCall{{l.origin, []OverrideOp{l.op(key)}}}
	}
	return next, want
}

// op returns the operation for l, the override layer of key, as
// Set.OnOverride reports it and Set.Overrides lists it: a patch with the
// patch text for a struct var patch, otherwise a replace with the value
// as text.
func (l modelLayer) op(key string) OverrideOp {
	if l.patch != nil {
		return patchOp(key, l.text)
	}
	return replace(key, modelString(l.value))
}

// A modelChange is an override change made in a Tx (see Set.Update): an
// override if l.ok, else a clear. bad means its text does not parse.
type modelChange struct {
	key string
	l   modelLayer
	bad bool
}

// batch returns what an Update of changes gives. The last change of a var
// wins, and vars keep the order of their first change. The update fails
// and changes nothing, checking in this order:
//   - the Required var is unset;
//   - a text does not parse or a value fails its var check, in var order;
//   - the Set checks fail on the new values.
//
// Otherwise OnOverride gets one call, with one operation per var set or
// cleared (if it had an override), in the same order. As for override,
// the values a restart would apply are not checked.
func (m *model) batch(changes []modelChange) (modelLayers, modelWant) {
	var keys []string // in order of first change
	last := make(map[string]modelChange)
	for _, c := range changes {
		if _, ok := last[c.key]; !ok {
			keys = append(keys, c.key)
		}
		last[c.key] = c
	}
	next := m.layers.clone()
	for _, key := range keys {
		if c := last[key]; c.l.ok {
			next[SourceOverride][key] = c.l
		} else {
			delete(next[SourceOverride], key)
		}
	}
	if msg := m.unset(next, ""); msg != "" {
		return next, modelWant{err: true, msg: msg}
	}
	for _, key := range keys {
		c := last[key]
		switch {
		case c.bad:
			return next, modelWant{err: true, contains: []string{"midflight: " + key + ": "}}
		case !c.l.ok:
		default:
			if msg := modelCheck(key, c.l.value); msg != "" {
				return next, modelWant{err: true, msg: "midflight: " + key + ": " + msg}
			}
		}
	}
	next, want := m.update(next, nil, false, nil)
	if want.err {
		return next, want
	}
	var call opCall
	for _, key := range keys {
		c := last[key]
		want.overridden = append(want.overridden, key)
		call.origin = c.l.origin
		switch _, had := m.layers[SourceOverride][key]; {
		case c.l.ok:
			call.ops = append(call.ops, c.l.op(key))
		case had:
			call.ops = append(call.ops, clearOp(key))
		}
	}
	if len(call.ops) > 0 {
		want.ops = []opCall{call}
	}
	return next, want
}

// A modelRun runs the operations of one seed of TestModel on a Set and on
// its model.
type modelRun struct {
	t     *testing.T
	seed  uint64
	rng   *rand.Rand
	m     model
	s     *Set
	flags *flag.FlagSet
	path  string
	vars  map[string]*Var[int]
	pair  *Var[modelPair]

	calls    map[string][]Change[any] // var observer calls since the last check
	last     map[string]any           // the value of each var observer's last call
	ops      []opCall                 // OnOverride calls since the last check
	setCalls []map[string]any         // Set observer calls since the last check, as values
	pairObs  []map[string]any         // the same, for the Set observer of p alone
	snaps    []modelSnap
	status   Status // after the last operation
	log      []string
}

// A modelSnap is a Snapshot with the values it held when it was taken.
type modelSnap struct {
	snap   *Snapshot
	values map[string]any
}

// observe adds an observer to v that records its calls in r.calls.
func observe[T any](r *modelRun, v *Var[T]) {
	v.Observe(context.Background(), func(c Change[T]) {
		r.calls[v.Key()] = append(r.calls[v.Key()], Change[any]{Value: c.Value, Source: c.Source, Origin: c.Origin,
			Previous: c.Previous, Initial: c.Initial})
	})
}

// onOverride is r's Set.OnOverride function. It records calls in r.ops.
func (r *modelRun) onOverride(origin string, ops []OverrideOp) {
	r.ops = append(r.ops, opCall{origin, ops})
}

// load returns the value of the var key, as Var.Load does.
func (r *modelRun) load(key string) any {
	if key == modelPairKey {
		return r.pair.Load()
	}
	return r.vars[key].Load()
}

// values returns the value of every var in snap, by key.
func (r *modelRun) values(snap *Snapshot) map[string]any {
	values := make(map[string]any, len(r.m.keys))
	for _, key := range r.m.keys {
		values[key] = r.in(key, snap)
	}
	return values
}

// in returns the value of the var key in snap.
func (r *modelRun) in(key string, snap *Snapshot) any {
	if key == modelPairKey {
		return r.pair.In(snap)
	}
	return r.vars[key].In(snap)
}

// entry returns the var key.
func (r *modelRun) entry(key string) entry {
	if key == modelPairKey {
		return r.pair
	}
	return r.vars[key]
}

// override overrides the var key with v from origin.
func (r *modelRun) override(key string, v any, origin string) error {
	if key == modelPairKey {
		return r.pair.Override(context.Background(), v.(modelPair), origin)
	}
	return r.vars[key].Override(context.Background(), v.(int), origin)
}

// txOverride records the override of the var key with v in tx.
func (r *modelRun) txOverride(tx *Tx, key string, v any) {
	if key == modelPairKey {
		tx.Override(r.pair, v.(modelPair))
		return
	}
	tx.Override(r.vars[key], v.(int))
}

// txClear clears the override of key in tx, with Tx.ClearOverride, or
// with a Tx.Apply clear if apply.
func (r *modelRun) txClear(tx *Tx, key string, apply bool) {
	if apply {
		tx.Apply(clearOp(key))
		return
	}
	tx.ClearOverride(key)
}

// update makes an Update from origin with one to three override changes
// of random vars (possibly the same var twice). It returns a description,
// the model's prediction and the error.
func (r *modelRun) update(origin string) (string, modelWant, error) {
	var (
		changes []modelChange
		record  []func(tx *Tx) // replays the changes in the Tx
		desc    []string
	)
	for range 1 + r.rng.IntN(3) {
		key := r.m.keys[r.rng.IntN(len(r.m.keys))]
		c := modelChange{key: key, l: modelLayer{origin: origin}}
		apply := r.rng.IntN(2) == 0 // through Tx.Apply, as a peer replays ops
		switch n := r.rng.IntN(3); n {
		case 0:
			v := r.randValue(key)
			c.l.ok, c.l.value = true, v
			if apply { // a replace: the text is the whole value, merged onto nothing
				desc = append(desc, fmt.Sprintf("Apply(%s replace %q)", key, modelString(v)))
				record = append(record, func(tx *Tx) { tx.Apply(replace(key, modelString(v))) })
				break
			}
			desc = append(desc, fmt.Sprintf("Override(%s, %v)", key, v))
			record = append(record, func(tx *Tx) { r.txOverride(tx, key, v) })
		case 1:
			txt := r.randText(key, false)
			// A null text clears the override. A patch of the struct var
			// merges onto the sources below the override.
			c.l.ok, c.l.value, c.bad = !txt.null, txt.value, !txt.ok
			if key == modelPairKey && txt.ok && !txt.null {
				below, _, _ := r.m.layers.below(key, SourceOverride)
				c.l.value, c.l.patch, c.l.text = txt.patch.apply(below.(modelPair)), txt.patch, txt.text
			}
			if apply {
				desc = append(desc, fmt.Sprintf("Apply(%s patch %q)", key, txt.text))
				record = append(record, func(tx *Tx) { tx.Apply(patchOp(key, txt.text)) })
				break
			}
			desc = append(desc, fmt.Sprintf("Patch(%q, %q)", key, txt.text))
			record = append(record, func(tx *Tx) { tx.Patch(key, txt.text) })
		default:
			desc = append(desc, fmt.Sprintf("ClearOverride(%s, Apply %v)", key, apply))
			record = append(record, func(tx *Tx) { r.txClear(tx, key, apply) })
		}
		changes = append(changes, c)
	}
	want := r.m.commit(r.m.batch(changes))
	err := r.s.Update(context.Background(), origin, func(tx *Tx) error {
		for _, fn := range record {
			fn(tx)
		}
		return nil
	})
	return fmt.Sprintf("Update(%q, %s)", origin, strings.Join(desc, ", ")), want, err
}

// clearOverride clears the override of the var key from origin.
func (r *modelRun) clearOverride(key, origin string) error {
	if key == modelPairKey {
		return r.pair.ClearOverride(context.Background(), origin)
	}
	return r.vars[key].ClearOverride(context.Background(), origin)
}

// newModelRun returns an initialized Set with valid random sources, and
// its model.
func newModelRun(t *testing.T, seed uint64) *modelRun {
	r := &modelRun{
		t:     t,
		seed:  seed,
		rng:   rand.New(rand.NewPCG(seed, 0x6d6f64656c)),
		flags: newFlags(),
		path:  filepath.Join(t.TempDir(), "config.yaml"),
		vars:  make(map[string]*Var[int]),
		calls: make(map[string][]Change[any]),
		last:  make(map[string]any),
	}
	defaults := map[string]any{"a": 10, "b": 90, "c": 50, "g.x": 0, "g.y": 100, modelPairKey: modelPairDefault}
	r.m.keys = slices.Sorted(maps.Keys(defaults))
	if seed%2 == 1 {
		r.m.mustSet = "c"
	}
	for i := range r.m.layers {
		r.m.layers[i] = make(map[string]modelLayer)
	}
	r.m.environ = make(map[string]modelText)
	r.m.changed = make(map[string]bool)
	r.s = New(WithEnvPrefix(modelPrefix), WithFlags(r.flags), WithFiles(r.path), WithLogger(discard))
	for _, key := range r.m.keys {
		r.m.layers[SourceDefault][key] = modelLayer{ok: true, value: defaults[key]}
		if key == modelPairKey {
			r.pair = r.s.Define(key, modelPairDefault, "", Dynamic(), Check(func(p modelPair) error {
				if msg := modelCheck(modelPairKey, p); msg != "" {
					return errors.New(msg)
				}
				return nil
			}))
		} else {
			opts := []VarOption{Between(0, 100), Dynamic()}
			if key == r.m.mustSet {
				opts = append(opts, Required())
			}
			r.vars[key] = r.s.Define(key, defaults[key].(int), "", opts...)
		}
		t.Setenv(modelEnv(key), "")
	}
	r.s.OnOverride(context.Background(), r.onOverride)
	r.s.Check(func(snap *Snapshot) error {
		if lo, hi := r.vars["a"].In(snap), r.vars["b"].In(snap); lo > hi {
			return fmt.Errorf("a %d exceeds b %d", lo, hi)
		}
		return nil
	})
	r.s.Check(func(snap *Snapshot) error {
		if lo, hi := r.vars["g.x"].In(snap), r.vars["g.y"].In(snap); lo > hi {
			return fmt.Errorf("g.x %d exceeds g.y %d", lo, hi)
		}
		return nil
	})
	r.s.Check(func(snap *Snapshot) error {
		if p := r.pair.In(snap); p.X > p.Y {
			return fmt.Errorf("p.x %d exceeds p.y %d", p.X, p.Y)
		}
		return nil
	})

	// Draw sources and overrides until Init can succeed. The Set checks
	// flags and overrides made before Init only at Init.
	var args []string
	nullPatches := make(map[string]string) // Tx.Patch texts that set nothing, by key
	for {
		r.m.file = r.validFile()
		clear(r.m.environ)
		clear(r.m.layers[SourceFlag])
		clear(r.m.layers[SourceOverride])
		clear(nullPatches)
		args = nil
		for _, key := range r.m.keys {
			if r.rng.IntN(3) == 0 {
				r.m.environ[key] = r.randText(key, true)
			}
			if r.rng.IntN(4) == 0 {
				l := modelLayer{ok: true, origin: "-" + key}
				var text string
				if key == modelPairKey {
					text, l.patch, _ = r.randPatch()
					l.value = l.patch.apply(modelPairDefault) // Init merges it again onto file and env
				} else {
					v := r.rng.IntN(101)
					text, l.value = strconv.Itoa(v), v
					if r.rng.IntN(8) == 0 {
						text, l.patch = "~", &modelPatch{null: true}
					}
				}
				if l.patch == nil || !l.patch.null { // a null flag sets nothing
					r.m.layers[SourceFlag][key] = l
				}
				args = append(args, fmt.Sprintf("-%s=%s", key, text))
			}
			if r.rng.IntN(6) == 0 {
				l := modelLayer{ok: true, value: r.rng.IntN(101), origin: "deploy"}
				switch {
				case key != modelPairKey:
				case r.rng.IntN(2) == 0: // valid, as Override checks it at once
					l.value = modelPair{r.rng.IntN(76), r.rng.IntN(76)}
				default: // Init merges it onto file, env and flag
					l.text, l.patch, _ = r.randPatch()
					l.value = l.patch.apply(modelPairDefault)
				}
				if l.patch != nil && l.patch.null { // it clears the override, of which there is none
					nullPatches[key] = l.text
					continue
				}
				r.m.layers[SourceOverride][key] = l
			}
		}
		r.m.start = maps.Clone(r.m.layers[SourceOverride])
		if _, want := r.m.reload(true); !want.err {
			break
		}
	}
	if err := os.WriteFile(r.path, []byte(r.m.file.text), 0o644); err != nil {
		t.Fatal(err)
	}
	for key, txt := range r.m.environ {
		t.Setenv(modelEnv(key), txt.text)
	}
	if err := r.flags.Parse(args); err != nil {
		t.Fatal(err)
	}
	together := r.rng.IntN(2) == 0 // one Update, staged as one until Init
	for _, key := range r.m.keys {
		l, ok := r.m.start[key]
		text, null := nullPatches[key]
		switch {
		case null && !together:
			if err := patch(r.s, key, text, "deploy"); err != nil {
				t.Fatal(err)
			}
		case !ok || together:
		case l.patch != nil:
			if err := patch(r.s, key, l.text, l.origin); err != nil {
				t.Fatal(err)
			}
		default:
			if err := r.override(key, l.value, l.origin); err != nil {
				t.Fatal(err)
			}
		}
	}
	if together {
		if err := r.s.Update(t.Context(), "deploy", func(tx *Tx) error {
			for _, key := range r.m.keys {
				if text, ok := nullPatches[key]; ok {
					tx.Patch(key, text)
				} else if l, ok := r.m.start[key]; ok && l.patch != nil {
					tx.Patch(key, l.text)
				} else if ok {
					r.txOverride(tx, key, l.value)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range r.m.keys { // staged until Init
		if got, info := r.load(key), entryInfo(r.entry(key)); got != defaults[key] || info.Source != SourceDefault {
			t.Fatalf("seed %d: %s before Init = %v from %v, want the default %v", seed, key, got, info.Source, defaults[key])
		}
	}
	r.log = append(r.log, fmt.Sprintf("setup: file %q, environment %s, flags %q, overrides %v, null patches %v (with one Update: %v)",
		r.m.file.text, r.environ(), args, r.m.start, nullPatches, together))
	want := r.m.commit(r.m.reload(true))
	err := r.s.Init(r.t.Context())
	r.log = append(r.log, fmt.Sprintf("Init: %v", err))
	if err != nil || want.err {
		t.Fatalf("seed %d: Init: %v, want no error\n%s", seed, err, strings.Join(r.log, "\n"))
	}
	r.status = r.s.Status()
	if !r.status.OK() {
		t.Fatalf("seed %d: Status after Init: %+v", seed, r.status)
	}

	for _, key := range r.m.keys {
		if key == modelPairKey {
			observe(r, r.pair)
		} else {
			observe(r, r.vars[key])
		}
	}
	r.s.Observe(context.Background(), func(snap *Snapshot) { r.setCalls = append(r.setCalls, r.values(snap)) })
	r.s.Observe(context.Background(), func(snap *Snapshot) { r.pairObs = append(r.pairObs, r.values(snap)) }, r.pair)
	values := make(map[string]any)
	for _, key := range r.m.keys {
		values[key], _, _ = r.m.layers.get(key)
	}
	for _, key := range r.m.keys {
		v, src, origin := r.m.layers.get(key)
		var zero any = 0 // Previous of the initial call
		if key == modelPairKey {
			zero = modelPair{}
		}
		want := []Change[any]{{Value: v, Source: src, Origin: origin, Previous: zero, Initial: true}}
		r.last[key] = v
		if got := r.calls[key]; !slices.Equal(got, want) {
			t.Fatalf("seed %d: first calls of the observer of %s: %+v, want %+v", seed, key, got, want)
		}
	}
	for _, calls := range [][]map[string]any{r.setCalls, r.pairObs} {
		if len(calls) != 1 || !maps.Equal(calls[0], values) {
			t.Fatalf("seed %d: first calls of a Set observer: %v, want one with %v", seed, calls, values)
		}
	}
	if len(r.ops) > 0 { // overrides before Init are part of startup, not reported
		t.Fatalf("seed %d: OnOverride reported %+v before and at Init, want nothing", seed, r.ops)
	}
	clear(r.calls)
	r.setCalls, r.pairObs = nil, nil
	return r
}

// environ returns the environment variables of the model, as text.
func (r *modelRun) environ() string {
	var vars []string
	for _, key := range r.m.keys {
		if txt, ok := r.m.environ[key]; ok {
			vars = append(vars, fmt.Sprintf("%s=%q", modelEnv(key), txt.text))
		}
	}
	return "[" + strings.Join(vars, " ") + "]"
}

// run runs n random operations, checking the Set after each one.
func (r *modelRun) run(n int) {
	for i := range n {
		r.step(i)
	}
}

// step runs one random operation and checks the Set.
func (r *modelRun) step(i int) {
	before := make(map[string]Change[any])
	for _, key := range r.m.keys {
		v, src, origin := r.m.layers.get(key)
		before[key] = Change[any]{Value: v, Source: src, Origin: origin}
	}
	var (
		desc string
		err  error
		want modelWant
		read bool // the operation reads the sources (Reload)
	)
	origin := []string{"admin", "", "http", "peer:node-7"}[r.rng.IntN(4)]
	key := r.m.keys[r.rng.IntN(len(r.m.keys))]
	switch n := r.rng.IntN(100); {
	case n < 22:
		f := r.genFile()
		replaceFile(r.t, r.path, f.text)
		r.m.file = f
		desc = fmt.Sprintf("write %q", f.text)
		if r.rng.IntN(5) > 0 {
			desc += ", Reload"
			want = r.m.commit(r.m.reload(false))
			err, read = r.s.Reload(r.t.Context()), true
		}
	case n < 30:
		txt := r.randText(key, true)
		r.t.Setenv(modelEnv(key), txt.text)
		r.m.environ[key] = txt
		desc = fmt.Sprintf("setenv %s=%q", modelEnv(key), txt.text)
	case n < 38:
		desc, read = "Reload", true
		want = r.m.commit(r.m.reload(false))
		err = r.s.Reload(r.t.Context())
	case n < 41:
		desc = "Init"
		want = modelWant{err: true, msg: "midflight: Init called twice; use Reload to read the files again"}
		err = r.s.Init(r.t.Context())
	case n < 53:
		v := r.randValue(key)
		desc = fmt.Sprintf("%s.Override(%v, %q)", key, v, origin)
		want = r.m.commit(r.m.set(key, modelLayer{ok: true, value: v, origin: origin}, "midflight: "+key+": "))
		err = r.override(key, v, origin)
	case n < 63:
		txt := r.randText(key, false)
		desc = fmt.Sprintf("Tx.Patch(%q, %q) from %q", key, txt.text, origin)
		switch {
		case txt.null: // sets nothing: clears the override
			want = r.m.commit(r.m.clear(key, origin))
		case txt.ok:
			l := modelLayer{ok: true, value: txt.value, origin: origin}
			if key == modelPairKey { // merged onto the sources below the override
				below, _, _ := r.m.layers.below(key, SourceOverride)
				l.value, l.patch, l.text = txt.patch.apply(below.(modelPair)), txt.patch, txt.text
			}
			want = r.m.commit(r.m.set(key, l, "midflight: "+key+": "))
		default:
			want = modelWant{err: true, contains: []string{"midflight: " + key + ": "}}
		}
		err = patch(r.s, key, txt.text, origin)
	case n < 69:
		desc = fmt.Sprintf("%s.ClearOverride(%q)", key, origin)
		want = r.m.commit(r.m.clear(key, origin))
		err = r.clearOverride(key, origin)
	case n < 73:
		desc = fmt.Sprintf("Tx.ClearOverride(%q) from %q", key, origin)
		want = r.m.commit(r.m.clear(key, origin))
		err = clearKey(r.s, key, origin)
	case n < 80:
		desc, want, err = r.update(origin)
	case n < 87:
		txt := r.randText(key, false)
		desc = fmt.Sprintf("flag set %s=%q", key, txt.text)
		want = modelWant{err: true, msg: fmt.Sprintf("midflight: -%s: flags are read once, by Init; use Override to change a value at runtime", key)}
		err = r.flags.Set(key, txt.text)
	case n < 96:
		desc = "Snapshot"
		values := make(map[string]any)
		for _, key := range r.m.keys {
			values[key], _, _ = r.m.layers.get(key)
		}
		r.snaps = append(r.snaps, modelSnap{r.s.Snapshot(), values})
		if len(r.snaps) > 8 {
			r.snaps = slices.Delete(r.snaps, 0, 1)
		}
	default:
		bad := []string{"g", "nokey", "a.b", ""}[r.rng.IntN(4)]
		desc = fmt.Sprintf("Tx.Patch(%q, \"1\") from %q", bad, origin)
		want = modelWant{err: true, msg: fmt.Sprintf("midflight: unknown key %q", bad)}
		err = patch(r.s, bad, "1", origin)
	}
	if read {
		r.m.failing = want.err
	}
	r.log = append(r.log, fmt.Sprintf("%d: %s: %v", i, desc, err))
	if problems := r.check(before, err, want, read); len(problems) > 0 {
		r.t.Fatalf("seed %d, operation %d: %s: %v\n%s\n\noperations:\n%s",
			r.seed, i, desc, err, strings.Join(problems, "\n"), strings.Join(r.log, "\n"))
	}
}

// check compares the Set with the model after an operation that returned
// err, and returns the differences. before holds each var's value, source
// and origin before the operation.
func (r *modelRun) check(before map[string]Change[any], err error, want modelWant, read bool) []string {
	syncSet(r.t, r.s) // observers and OnOverride functions have run
	var problems []string
	report := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	switch {
	case want.err != (err != nil):
		report("error %v, want error: %v", err, want.err)
	case want.msg != "" && err.Error() != want.msg:
		report("error %q, want %q", err, want.msg)
	}
	for _, part := range want.contains {
		if err != nil && !strings.Contains(err.Error(), part) {
			report("error %q does not contain %q", err, part)
		}
	}

	snap := r.s.Snapshot()
	all := slices.Collect(r.s.All())
	if len(all) != len(r.m.keys) {
		report("All lists %d vars, want %d", len(all), len(r.m.keys))
	}
	var changed []string
	values := make(map[string]any, len(r.m.keys))
	for i, key := range r.m.keys {
		v, src, origin := r.m.layers.get(key)
		values[key] = v
		if got := r.load(key); got != v {
			report("%s.Load() = %v, want %v", key, got, v)
		}
		wantInfo := Info{Key: key, Value: v, Text: modelString(v), Source: src, Origin: origin, Dynamic: true, Required: key == r.m.mustSet}
		if got := entryInfo(r.entry(key)); got != wantInfo {
			report("%s.Info() = %+v, want %+v", key, got, wantInfo)
		}
		if i < len(all) && all[i] != wantInfo {
			report("All()[%d] = %+v, want %+v", i, all[i], wantInfo)
		}
		if got := r.in(key, snap); got != v {
			report("%s.In(Snapshot()) = %v, want %v", key, got, v)
		}
		fl := r.flags.Lookup(key)
		if got, want := fl.Value.String(), modelString(v); got != want {
			report("flag %s String() = %q, want %q", key, got, want)
		}
		if got := fl.Value.(flag.Getter).Get(); got != v {
			report("flag %s Get() = %v, want %v", key, got, v)
		}

		calls := r.calls[key]
		delete(r.calls, key)
		if v != before[key].Value {
			changed = append(changed, key)
		}
		// An observer gets value changes since its last call, not changes
		// of source or origin alone.
		prev := r.last[key]
		if v == prev {
			if len(calls) > 0 {
				report("observer of %s called with %+v, want no call", key, calls)
			}
			continue
		}
		r.last[key] = v
		wantCalls := []Change[any]{{Value: v, Source: src, Origin: origin, Previous: prev}}
		if !slices.Equal(calls, wantCalls) {
			report("observer of %s called with %+v, want %+v", key, calls, wantCalls)
		}
	}
	// A Set observer is called once per update that changes a watched
	// var, with all the values of that update.
	for _, o := range []struct {
		name    string
		calls   []map[string]any
		changed bool
	}{
		{"Set observer", r.setCalls, len(changed) > 0},
		{"Set observer of " + modelPairKey, r.pairObs, slices.Contains(changed, modelPairKey)},
	} {
		switch {
		case !o.changed && len(o.calls) > 0:
			report("%s called with %v, want no call", o.name, o.calls)
		case o.changed && (len(o.calls) != 1 || !maps.Equal(o.calls[0], values)):
			report("%s called with %v, want one call with %v", o.name, o.calls, values)
		}
	}
	r.setCalls, r.pairObs = nil, nil
	if !reflect.DeepEqual(r.ops, want.ops) && (len(r.ops) > 0 || len(want.ops) > 0) {
		report("OnOverride reported %+v, want %+v", r.ops, want.ops)
	}
	r.ops = nil
	var overrides []OverrideOp // Overrides lists them in key order
	for _, key := range r.m.keys {
		if l, ok := r.m.layers[SourceOverride][key]; ok {
			overrides = append(overrides, l.op(key))
		}
	}
	if got := r.s.Overrides(); !slices.Equal(got, overrides) {
		report("Overrides() = %+v, want %+v", got, overrides)
	}

	for i, sn := range r.snaps {
		for key, v := range sn.values {
			if got := r.in(key, sn.snap); got != v {
				report("snapshot %d: %s = %v, want %v", i, key, got, v)
			}
		}
	}

	st, prev := r.s.Status(), r.status
	r.status = st
	switch {
	case (st.Err != nil) != r.m.failing || !st.Loaded:
		report("Status %+v, want Loaded and failing %v", st, r.m.failing)
	case !read:
		if !st.LastRead.Equal(prev.LastRead) || !st.FailingSince.Equal(prev.FailingSince) || fmt.Sprint(st.Err) != fmt.Sprint(prev.Err) {
			report("Status changed from %+v to %+v", prev, st)
		}
	case err == nil:
		if !st.OK() || !st.FailingSince.IsZero() || st.LastRead.Before(prev.LastRead) {
			report("Status after a success %+v, previous %+v", st, prev)
		}
	default:
		since := prev.FailingSince
		if prev.Err == nil {
			since = st.FailingSince
		}
		if st.Err == nil || st.Err.Error() != err.Error() || !st.LastRead.Equal(prev.LastRead) ||
			st.FailingSince.IsZero() || !st.FailingSince.Equal(since) || st.FailingSince.Before(prev.LastRead) {
			report("Status after a failure %+v, previous %+v", st, prev)
		}
	}
	return problems
}

// randValue returns a value for key, sometimes the current or default
// one. It is an int from -10 to 110 or, for the struct var, fields in
// that range with x usually lower than y.
func (r *modelRun) randValue(key string) any {
	switch r.rng.IntN(20) {
	case 0, 1, 2:
		v, _, _ := r.m.layers.get(key)
		return v
	case 3:
		return r.m.layers[SourceDefault][key].value
	}
	if key == modelPairKey {
		return modelPair{r.randField("x"), r.randField("y")}
	}
	return r.rng.IntN(121) - 10
}

// randInt returns a value for the int var key (see randValue).
func (r *modelRun) randInt(key string) int { return r.randValue(key).(int) }

// randField returns a value for the struct var's field name, from -10 to
// 110. It is usually valid, with x usually lower than y.
func (r *modelRun) randField(name string) int {
	switch n := r.rng.IntN(15); {
	case n == 0:
		return r.rng.IntN(121) - 10
	case name == "x":
		return r.rng.IntN(61)
	}
	return 40 + r.rng.IntN(61)
}

// randPatch returns a valid YAML value of the struct var in flow style,
// its patch, and (unless null) its fields as "name: value" lines for
// block style. A null field keeps the value below.
func (r *modelRun) randPatch() (text string, pt *modelPatch, fields []string) {
	if r.rng.IntN(15) == 0 {
		return []string{"null", "~"}[r.rng.IntN(2)], &modelPatch{null: true}, nil
	}
	pt = new(modelPatch)
	fields = []string{}
	for _, name := range r.subset("x", "y") {
		if r.rng.IntN(15) == 0 {
			fields = append(fields, name+": "+[]string{"null", "~"}[r.rng.IntN(2)])
			continue
		}
		v := r.randField(name)
		text := r.formatInt(v, false)
		if name == "x" {
			pt.x = &v
		} else {
			pt.y = &v
		}
		fields = append(fields, name+": "+text)
	}
	return "{" + strings.Join(fields, ", ") + "}", pt, fields
}

// formatInt returns v as YAML in one of several forms. If decorated, it
// may add spaces, a document marker or a comment.
func (r *modelRun) formatInt(v int, decorated bool) string {
	switch n := r.rng.IntN(20); {
	case v >= 0 && n == 0:
		return fmt.Sprintf("0x%x", v)
	case v >= 0 && n == 1:
		return fmt.Sprintf("0o%o", v)
	case v >= 0 && n == 2:
		return fmt.Sprintf("+%d", v)
	case decorated && n == 3:
		return fmt.Sprintf(" %d ", v)
	case decorated && n == 4:
		return fmt.Sprintf("--- %d", v)
	case decorated && n == 5:
		return fmt.Sprintf("%d # c", v)
	}
	return strconv.Itoa(v)
}

// randText returns text for key as an environment variable (if env), a
// flag or an override. It is sometimes invalid. An empty variable counts
// as unset.
func (r *modelRun) randText(key string, env bool) modelText {
	if key == modelPairKey {
		switch n := r.rng.IntN(100); {
		case n < 5 || !env && n < 10:
			bad := []string{"", "x", "1", "  ", "[1]", "{z: 1}", "{x: a}", "{x: 1.5}", "{x: 1", "{x: 1, x: 2}"}
			return modelText{text: bad[r.rng.IntN(len(bad))]}
		case env && n < 30:
			return modelText{}
		}
		text, pt, _ := r.randPatch()
		return modelText{text: text, patch: pt, ok: true, null: pt.null}
	}
	switch n := r.rng.IntN(100); {
	case n < 5 || !env && n < 10:
		bad := []string{"", "x", "1.5", "  ", "[1]", "true", "-0x10", "'5'", "{a: 1}", "1e2", "99999999999999999999"}
		return modelText{text: bad[r.rng.IntN(len(bad))]}
	case n < 15:
		return modelText{text: []string{"null", "~", " Null # c", "--- NULL"}[n%4], ok: true, null: true}
	case env && n < 35:
		return modelText{}
	}
	v := r.randInt(key)
	return modelText{text: r.formatInt(v, true), value: v, ok: true}
}

// genFile returns a random file, usually valid.
func (r *modelRun) genFile() modelFile {
	if r.rng.IntN(4) > 0 {
		return r.validFile()
	}
	if r.rng.IntN(3) == 0 {
		return modelFile{text: r.validFile().text + "zz: 1\n", bad: true}
	}
	bad := []string{
		"a: x\n", "a: [1\n", "g: 5\n", "- 1\n", "a: 1\na: 2\n", "{a: 1\n",
		"a: 1\n---\nb: 2\n", "a: 1.5\n", "b: '5'\n", "c: 99999999999999999999\n",
		"b:\n  - 1\n", "g:\n  x: true\n", "g:\n  z: 1\n", "a: -0x10\n", "? [a]\n: 1\n",
		"p: 5\n", "p: {x: a}\n", "p:\n  z: 1\n", "p: [1]\n",
	}
	return modelFile{text: bad[r.rng.IntN(len(bad))], bad: true}
}

// validFile returns a valid file with a random subset of the keys, in
// block or flow style.
func (r *modelRun) validFile() modelFile {
	w := &modelWriter{path: r.path, line: 1, col: 1, values: make(map[string]modelLayer)}
	top := r.subset("a", "b", "c", "g", modelPairKey)
	if r.rng.IntN(5) == 0 {
		w.write("{")
		for i, name := range top {
			if i > 0 {
				w.write(", ")
			}
			w.write(name + ": ")
			if name == modelPairKey {
				text, pt, _ := r.randPatch()
				w.pair(text, pt)
				continue
			}
			if name != "g" {
				w.value(name, r.fileValue(name))
				continue
			}
			sub := r.subset("x", "y")
			if len(sub) == 0 {
				w.write([]string{"{}", "null"}[r.rng.IntN(2)])
				continue
			}
			w.write("{")
			for j, s := range sub {
				if j > 0 {
					w.write(", ")
				}
				w.write(s + ": ")
				w.value("g."+s, r.fileValue("g."+s))
			}
			w.write("}")
		}
		w.write("}\n")
		return modelFile{text: w.b.String(), values: w.values}
	}
	if r.rng.IntN(8) == 0 {
		w.write("---\n")
	}
	if r.rng.IntN(8) == 0 {
		w.write("# config\n")
	}
	for _, name := range top {
		if name == modelPairKey {
			text, pt, fields := r.randPatch()
			switch n := r.rng.IntN(10); {
			case n == 0: // no value
				w.write(name + ":\n")
			case n < 5 && len(fields) > 0:
				w.write(name + ":\n  ")
				w.pair(strings.Join(fields, "\n  "), pt)
				w.write("\n")
			default:
				w.write(name + ": ")
				w.pair(text, pt)
				w.write("\n")
			}
			continue
		}
		if name != "g" {
			w.write(name + ":")
			r.blockValue(w, name)
			continue
		}
		sub := r.subset("x", "y")
		if len(sub) == 0 {
			w.write([]string{"g:\n", "g: {}\n", "g: null\n", "g: ~\n"}[r.rng.IntN(4)])
			continue
		}
		w.write("g:\n")
		for _, s := range sub {
			w.write("  " + s + ":")
			r.blockValue(w, "g."+s)
		}
	}
	return modelFile{text: w.b.String(), values: w.values}
}

// blockValue writes the value of key after "key:" in block style. It
// sometimes writes nothing, which provides no value.
func (r *modelRun) blockValue(w *modelWriter, key string) {
	if r.rng.IntN(10) > 0 {
		w.write(" ")
		w.value(key, r.fileValue(key))
		if r.rng.IntN(8) == 0 {
			w.write(" # c")
		}
	}
	w.write("\n")
}

// fileValue returns a value for key in a file. A null gives no value.
func (r *modelRun) fileValue(key string) modelText {
	switch r.rng.IntN(20) {
	case 0:
		return modelText{text: "null", ok: true, null: true}
	case 1:
		return modelText{text: "~", ok: true, null: true}
	}
	v := r.randInt(key)
	return modelText{text: r.formatInt(v, false), value: v, ok: true}
}

// subset returns a random subset of names, in random order.
func (r *modelRun) subset(names ...string) []string {
	var sub []string
	for _, name := range names {
		if r.rng.IntN(10) < 7 {
			sub = append(sub, name)
		}
	}
	r.rng.Shuffle(len(sub), func(i, j int) { sub[i], sub[j] = sub[j], sub[i] })
	return sub
}

// A modelWriter writes a file and records the values it provides, with
// their origins as the Set reports them.
type modelWriter struct {
	path      string
	b         strings.Builder
	line, col int
	values    map[string]modelLayer
}

// write appends s, keeping line and col at the next position.
func (w *modelWriter) write(s string) {
	w.b.WriteString(s)
	for _, c := range []byte(s) {
		if c == '\n' {
			w.line, w.col = w.line+1, 1
		} else {
			w.col++
		}
	}
}

// value writes txt as the value of key, which gives none if null.
func (w *modelWriter) value(key string, txt modelText) {
	if !txt.null {
		w.values[key] = modelLayer{ok: true, value: txt.value, origin: fmt.Sprintf("%s:%d:%d", w.path, w.line, w.col)}
	}
	w.write(txt.text)
}

// pair writes text as the value of the struct var; pt is its patch,
// merged onto the default, which gives none if null.
func (w *modelWriter) pair(text string, pt *modelPatch) {
	if !pt.null {
		w.values[modelPairKey] = modelLayer{ok: true, value: pt.apply(modelPairDefault), origin: fmt.Sprintf("%s:%d:%d", w.path, w.line, w.col)}
	}
	w.write(text)
}
