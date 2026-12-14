// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/novabyte/midflight/internal/yaml"
	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// Update changes the overrides of several vars of s as one update, all
// or none. fn records the changes in the [Tx] it receives. Once fn
// returns, Update applies them together, each with origin as its origin
// (see [Var.Override]):
//
//	err := cfg.Update(ctx, "admin", func(tx *midflight.Tx) error {
//		tx.Override(primary, "db-2:5432")
//		tx.Override(replica, "db-2:5432")
//		return nil
//	})
//
// Use Update to change or clear together vars that a Set check refuses to
// change one at a time, to set a var by key from text ([Tx.Patch]), or to
// replay the overrides of another node ([Tx.Apply]). See "Overrides and
// clusters" in the package docs.
//
// fn runs on the calling goroutine, before anything is applied and with
// no lock of s held, so it may read vars. A var given twice gets the last
// change. If fn returns an error, Update applies nothing and returns that
// error unchanged. If fn panics, Update applies nothing and the panic
// propagates, as fn is not code that the update runs. If fn records no
// change, Update does nothing and returns nil.
//
// Each change follows the rules of Var.Override, [Var.ClearOverride] or
// Tx.Patch. Update checks the changes while it holds the lock of the
// updates of s, then runs the Set checks once on all of them. ctx bounds
// the wait for that lock, as for Var.Override. It returns once the values
// are applied, without waiting for their delivery, so an observer may
// call it. The changes are delivered as one update: the [Set.OnOverride]
// functions get one call, and an observer of [Set.Observe] one call for
// all the changes.
//
// Before [Set.Init], Update checks and stages all the changes, or none,
// for Init (see "Before Init" in the package docs).
//
// Update returns an error and changes nothing if:
//   - a key given to Tx is unknown (the error wraps [ErrUnknownKey]);
//   - a var is restart-only and the sources have been read (the error
//     wraps [ErrRestartOnly]);
//   - a [Required] var would have no source but its default;
//   - a value fails a check of its var, or a text cannot be read;
//   - the values fail a Set check;
//   - a check, a [WithEqual] or [WithClone] function or an unmarshaling
//     method panics (see [PanicError]);
//   - ctx is done before the lock is taken (the error wraps ctx.Err());
//   - it is called by code that an update runs (see [ErrReentrant]). As
//     Update runs the var checks while it holds the lock, this includes a
//     var check that makes an update, unlike a check of the value given
//     to Var.Override, which runs before the lock is taken.
//
// The error is the [*Error] of a value, with its key, SourceOverride and
// origin, or the joined errors of the Set checks that failed.
// [MetricsHooks.Rejected] reports a refused update once.
//
// Update panics if ctx or fn is nil.
func (s *Set) Update(ctx context.Context, origin string, fn func(*Tx) error) error {
	if ctx == nil {
		panic("midflight: Set.Update called with a nil Context")
	}
	if fn == nil {
		panic("midflight: Set.Update called with a nil function")
	}
	tx := &Tx{set: s, origin: origin}
	err := tx.run(fn)
	if err != nil {
		return err
	}
	if err := tx.errs.err(); err != nil {
		// Unknown keys are errors of the program, which are not reported;
		// the panic of a Clone function is a rejected value.
		for e := range Errors(err) {
			if _, ok := panicOf(e); ok {
				s.metricRejected(e.Key, SourceOverride, RejectPanic, err)
				break
			}
		}
		return err
	}
	if len(tx.changes) == 0 {
		return nil
	}
	s.trace(ctx, "midflight: updating vars", "origin", origin, "vars", len(tx.changes))
	a, err, wait := s.change(ctx, tx.changes)
	switch {
	case wait == ErrReentrant:
		return reentrantError("Update called")
	case wait != nil:
		return &messageError{msg: updateCanceled("Update", wait), err: wait}
	}
	if err != nil && a.reason != 0 {
		s.metricRejected(rejectedKey(err, tx.changes), SourceOverride, a.reason, err)
	}
	return err
}

// rejectedKey returns the key that MetricsHooks.Rejected reports for err,
// the error of the changes of Set.Update that apply refused. It is the key
// of the first problem of err that names a var. Otherwise, as for the
// errors of Set checks, it is the key of the only var of changes, or ""
// if they change several vars.
func rejectedKey(err error, changes []layerUpdate) string {
	for e := range Errors(err) {
		if e.Key != "" {
			return e.Key
		}
	}
	if len(changes) == 1 {
		return changes[0].e.common().key
	}
	return ""
}

// A Tx records the changes of an update made with [Set.Update]:
// overrides to make and to clear. Update applies them together once its
// function returns, with the origin given to Update. A Tx is valid only
// while that function runs: its methods panic once it has returned,
// whether it returned an error, panicked or not.
type Tx struct {
	set    *Set
	origin string

	// mu guards the fields below, so that a Tx used after its function
	// has returned, as by a goroutine that the function started, panics
	// rather than races. It is never held while user code runs.
	mu   sync.Mutex
	done bool // the function of Update has returned
	// changes holds one change of the override layer per var: the last
	// one given, at the place of the first (see record).
	changes []layerUpdate
	// index maps each var to the index of its change in changes, once
	// changes holds linearScan of them, so that record finds the change
	// to replace in constant time and an update of k changes costs O(k).
	// A smaller update scans changes and allocates no map.
	index map[entry]int
	// errs holds the problems found while the changes are recorded:
	// unknown keys and the panics of Clone functions.
	errs errorList
}

// run calls fn with tx and makes tx unusable once fn returns or panics.
func (tx *Tx) run(fn func(*Tx) error) error {
	defer func() {
		tx.mu.Lock()
		tx.done = true
		tx.mu.Unlock()
	}()
	return fn(tx)
}

// Override records an override of v with value, as [Var.Override] makes
// it: value replaces the whole value of v, also for a struct or map var.
// The checks of v run when Update applies the changes. Get the var of a
// field of a Group with [Group.Var].
//
// The var keeps its own copy of value, made by Override, so the caller
// may modify value afterwards. A panic of the [WithClone] function that
// copies it makes Update fail (see [PanicError]).
//
// Override panics if v is nil or a var of another Set, or if the
// function given to Update has returned.
func (tx *Tx) Override[T any](v *Var[T], value T) {
	tx.checkVar("Override", v)
	if err := v.store(&value); err != nil {
		tx.fail("Override", newErrorMsg(v.key, SourceOverride, tx.origin, err, fmt.Sprintf("midflight: %s: %v", v.key, err)))
		return
	}
	tx.record("Override", layerUpdate{e: v, src: SourceOverride, st: staged{ok: true, value: value, origin: tx.origin}, given: true})
}

// Patch records an override, from text, of the var with the given key.
// It reaches every var by its key, including the fields of a Group bound
// from their usage tag, which [Group.Var] cannot return, so it suits an
// admin endpoint that takes changes from a request. The text is read as
// that of an environment variable, or of a flag, except that a list may
// also be written a, b.
//
// For a struct or map var, or a pointer to one, the text merges onto the
// value of the sources below the override: with files that give db
// {host: prod.db, port: 5432}, "{port: 6432}" gives {host: prod.db, port:
// 6432}, and so does "{host: null, port: 6432}". The override keeps its
// text, and every read of the sources merges it again onto their new
// values. Such a read fails if the result fails a check of the var, with
// an error that names the override and its origin ("override "admin": db:
// ..."), until the override is cleared. See "Sources and precedence" in
// the package docs.
//
// A text that is null, such as "null" or "~", sets nothing, so Patch then
// clears the override of the var, as [Tx.ClearOverride] does, except for a
// var read from text as it is, such as a string, which takes it as it is.
//
// The text is read and checked when Update applies the changes. An
// unknown key makes Update fail with an error that wraps [ErrUnknownKey].
//
// Patch panics if the function given to Update has returned.
func (tx *Tx) Patch(key, text string) { tx.patch("Patch", key, text, false) }

// ClearOverride records the clearing of the override of the var with the
// given key, as [Var.ClearOverride] makes it: the var takes its value
// from its other sources again. A var without an override when Update
// applies the changes is left as it is. An unknown key makes Update fail
// with an error that wraps [ErrUnknownKey].
//
// ClearOverride panics if the function given to Update has returned.
func (tx *Tx) ClearOverride(key string) { tx.clear("ClearOverride", key) }

// Apply records op, an operation that [Set.OnOverride] or [Set.Overrides]
// gave, so that a node replays an override made on another node (see
// "Overrides and clusters" in the package docs). A clear (op.Clear, which
// wins over op.Patch) is recorded as [Tx.ClearOverride] does, a patch as
// [Tx.Patch] does, onto the sources of this node. A replace gives the
// whole value, read onto no value below it (not even the default), also
// for a struct or map var: its text null, that of a nil pointer, gives
// the zero value rather than nothing. A node replays the operations of
// one call of an OnOverride function in one update, with the origin of
// the sender:
//
//	err := cfg.Update(ctx, "peer:"+id, func(tx *midflight.Tx) error {
//		for _, op := range ops {
//			tx.Apply(op)
//		}
//		return nil
//	})
//
// Update fails as for Tx.Patch on an unknown key ([ErrUnknownKey]), a text
// that the var cannot read, or a value that fails a check.
//
// Apply panics if the function given to Update has returned.
func (tx *Tx) Apply(op OverrideOp) {
	if op.Clear {
		tx.clear("Apply", op.Key)
		return
	}
	tx.patch("Apply", op.Key, op.Text, !op.Patch)
}

// patch records, for method, an override of the var of key from text: a
// patch (see Tx.Patch) or, if whole, a replace whose text gives the whole
// value (see Tx.Apply). A patch whose text is null sets nothing (see
// base.nullText), so it records the clearing of the override; a replace
// reads null as the zero value, as the text of a nil value is null.
func (tx *Tx) patch(method, key, text string, whole bool) {
	if e, ok := tx.lookup(method, key); ok {
		st := staged{ok: true, origin: tx.origin, texts: []string{text}}
		if !whole && e.common().nullText(text) {
			st = staged{origin: tx.origin}
		}
		tx.record(method, layerUpdate{e: e, src: SourceOverride, st: st, given: true, whole: whole})
	}
}

// clear records, for method, the clearing of the override of the var of
// key (see Tx.ClearOverride).
func (tx *Tx) clear(method, key string) {
	if e, ok := tx.lookup(method, key); ok {
		tx.record(method, layerUpdate{e: e, src: SourceOverride, st: staged{origin: tx.origin}, given: true})
	}
}

// checkVar panics, for method, if tx is done, or if v is nil or not a var
// of the Set of tx.
func (tx *Tx) checkVar[T any](method string, v *Var[T]) {
	tx.checkOpen(method)
	switch {
	case v == nil:
		panic("midflight: Tx." + method + " called with a nil Var")
	case v.set != tx.set:
		panic(fmt.Sprintf("midflight: Tx.%s called with %s, a var of another Set", method, v.key))
	}
}

// checkOpen panics, for method, a method of tx, if the function given to
// Set.Update has returned.
func (tx *Tx) checkOpen(method string) {
	tx.mu.Lock()
	done := tx.done
	tx.mu.Unlock()
	if done {
		tx.closed(method)
	}
}

// closed panics for method, a method of tx called after the function
// given to Set.Update returned.
func (tx *Tx) closed(method string) {
	panic("midflight: Tx." + method + " called after the function given to Set.Update returned")
}

// lookup returns the var of key, for method. It records the error of an
// unknown key, which makes Update fail. It panics if tx is done.
func (tx *Tx) lookup(method, key string) (entry, bool) {
	tx.checkOpen(method)
	e, err := tx.set.lookup(key)
	if err != nil {
		tx.fail(method, err)
		return nil, false
	}
	return e, true
}

// fail records err, the problem of a change given to method, which
// makes Update fail. It panics if tx is done.
func (tx *Tx) fail(method string, err error) {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.done {
		tx.closed(method)
	}
	tx.errs.add(err)
}

// linearScan is the number of changes at which a Tx stops scanning them
// to find the change of a var and builds its index (see Tx.index).
// One-change updates thus allocate no map (TestUpdateAllocs).
const linearScan = 8

// record records u, a change of the override layer of its var given to
// method. It replaces the change given before for the same var, if any:
// the last change given for a var wins, at the place of the first. It
// finds that change by a scan, or through Tx.index once there are
// linearScan changes. It panics if tx is done.
func (tx *Tx) record(method string, u layerUpdate) {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.done {
		tx.closed(method)
	}
	if tx.index == nil {
		for i, c := range tx.changes {
			if c.e == u.e {
				tx.changes[i] = u
				return
			}
		}
		tx.changes = append(tx.changes, u)
		if len(tx.changes) == linearScan {
			tx.index = make(map[entry]int, 2*linearScan)
			for i, c := range tx.changes {
				tx.index[c.e] = i
			}
		}
		return
	}
	if i, ok := tx.index[u.e]; ok {
		tx.changes[i] = u
		return
	}
	tx.index[u.e] = len(tx.changes)
	tx.changes = append(tx.changes, u)
}

// An OverrideOp is an override of a var made or cleared, as
// [Set.OnOverride] reports it and [Set.Overrides] lists it. Another node
// replays it with [Tx.Apply] to get the same override. It holds only
// strings and bools, so a program may encode it as it likes, such as in
// JSON. There are three kinds:
//   - A replace, with neither Patch nor Clear, gives the whole value, made
//     by [Var.Override], [Tx.Override], Tx.Apply of a replace, or
//     [Tx.Patch] of a var that does not merge. Text is the value as
//     [Info.Text] gives it (YAML in flow style, with the key naming of the
//     Set), except that secrets and [Redacted] values are revealed, so
//     that a var of the same type reads it back as the same value.
//   - A patch (Patch): the text given to Tx.Patch for a var that merges.
//     Each node merges it onto its own sources.
//   - A clear (Clear): the override is removed. Text is empty.
//
// The operations of a secret var carry its value as text: they are the
// only texts where a secret leaves its Set unredacted. Never log them,
// and send them over an encrypted and authenticated transport only.
type OverrideOp struct {
	// Key is the key of the var.
	Key string
	// Text is the text of the operation: the whole value for a replace,
	// the text given to Tx.Patch for a patch, and "" for a clear.
	Text string
	// Patch reports a patch: Text merges onto the value of the sources
	// below the override, rather than replaces it.
	Patch bool
	// Clear reports a clear: the override of the var is removed.
	Clear bool
}

// OnOverride calls fn once for each successful update after [Set.Init]
// that makes or clears overrides, with the origin of the update and its
// operations, until ctx is done or stop is called. It lets the nodes of a
// cluster replicate their overrides (see "Overrides and clusters" in the
// package docs):
//
//	cfg.OnOverride(ctx, func(origin string, ops []midflight.OverrideOp) {
//		if !strings.HasPrefix(origin, "peer:") { // not received from a peer
//			cluster.Broadcast(ops)
//		}
//	})
//
// There is one operation (see [OverrideOp]) per [Var.Override] or
// [Var.ClearOverride], and for [Set.Update] one per var it changes, in
// the order of the first change recorded for each var. Operations are
// reported even if they leave the value as it was. OnOverride does not
// report a refused change, a clear of a var without an override, the
// overrides made before Init (part of startup), or a patch merged again
// onto new files (see [Tx.Patch]). An update with nothing to report gives
// no call.
//
// fn runs on the delivery goroutine of the Set with no lock held, so it
// may read or change vars (see "Observing changes" in the package docs).
// For each update it runs after the changes are logged and reported to
// [MetricsHooks.Changed], and before the observers. Calls are made one at
// a time, in the order the updates were applied, also across goroutines.
// The update does not wait for fn, and fn must return quickly, as it
// delays every later update. fn gets its own ops, which it may keep or
// modify.
//
// A panic in fn is recovered, logged and reported (see [PanicError] and
// PanicOnOverride), without its value if an operation is of a secret var.
// The update stays applied, the other functions are called, and fn keeps
// receiving operations. Values are encoded as text on the delivery
// goroutine. An operation whose marshaler panics (see PanicMarshal) or
// fails is left out and logged at Error.
//
// Past 1024 updates waiting to be delivered, the updates are folded (see
// [MetricsHooks.Folded]). Each var then keeps only its latest operation,
// delivered in one call per origin, in the order of the latest update of
// each origin. A call may thus miss intermediate operations, and a
// function registered meanwhile may get operations applied before it. A
// program that replicates should then resync its peers with
// [Set.Overrides].
//
// If ctx is already done, OnOverride returns without registering fn.
// After stop is called, fn is not called again, although a call already
// started may still run. OnOverride panics if ctx or fn is nil.
func (s *Set) OnOverride(ctx context.Context, fn func(origin string, ops []OverrideOp)) (stop func()) {
	if fn == nil {
		panic("midflight: OnOverride called with a nil function")
	}
	if ctx == nil {
		panic("midflight: OnOverride called with a nil Context")
	}
	if ctx.Err() != nil {
		return func() {}
	}
	h := &overrideHook{fn: fn}
	s.mu.Lock()
	s.overrideHooks = append(slices.Clip(s.overrideHooks), h)
	s.mu.Unlock()
	return stopWith(ctx, sync.OnceFunc(func() {
		h.stopped.Store(true)
		s.mu.Lock()
		s.overrideHooks = slices.DeleteFunc(slices.Clone(s.overrideHooks), func(x *overrideHook) bool { return x == h })
		s.mu.Unlock()
	}))
}

// Overrides returns the current overrides of the Dynamic vars of s,
// ordered by key, as the operations that [Tx.Apply] replays (see
// [OverrideOp]): a patch for an override made with [Tx.Patch] of a var
// that merges, and a replace for any other. A node that joins a cluster
// gets them from another node and replays them in one update, before or
// after its own Init. If it registers its [Set.OnOverride] function
// first, it misses no later update: calls for updates that Overrides
// already lists, replayed after them, give the same overrides.
//
// Before [Set.Init], Overrides returns nil, as the overrides made before
// Init are only staged (see "Before Init" in the package docs). The
// overrides of restart-only vars are left out, as no override can change
// them once the sources are read.
//
// The operations of a secret var carry its value (see OverrideOp). A
// panic of the marshaler of a value propagates to the caller, as for the
// other reads of values (see [Var.String]). An override whose marshaler
// fails is left out and logged at Error.
func (s *Set) Overrides() []OverrideOp {
	var ops []pendingOp
	s.mu.Lock()
	if s.status.loaded {
		for _, e := range s.entries {
			if !e.common().dynamic {
				continue
			}
			if st := e.overrideLayer(); st.ok {
				ops = append(ops, pendingOp{e: e, st: st})
			}
		}
	}
	s.mu.Unlock()
	slices.SortFunc(ops, func(a, b pendingOp) int { return cmp.Compare(a.e.common().key, b.e.common().key) })
	var list []OverrideOp
	for _, p := range ops {
		op, err := p.op()
		if err != nil {
			s.encodeFailed(p, err)
			continue
		}
		list = append(list, op)
	}
	return list
}

// An overrideHook is a function given to Set.OnOverride.
type overrideHook struct {
	fn      func(origin string, ops []OverrideOp)
	stopped atomic.Bool
}

// A pendingOp is an operation of an update on the override layer of the
// var e, before it is encoded as an OverrideOp (see op). st is the new
// layer, a clear if !st.ok.
type pendingOp struct {
	e  entry
	st staged
}

// op returns p as an OverrideOp: a clear if the layer has no value, a
// patch if it keeps the text it was read from (see Tx.Patch), and
// otherwise a replace whose text is the whole value, encoded so that
// Tx.Apply reads it back (see revealedText). The error is that of a
// marshaler of the value; a panic of one propagates to the caller.
func (p pendingOp) op() (OverrideOp, error) {
	key := p.e.common().key
	switch {
	case !p.st.ok:
		return OverrideOp{Key: key, Clear: true}, nil
	case len(p.st.texts) > 0:
		return OverrideOp{Key: key, Text: p.st.texts[0], Patch: true}, nil
	}
	text, err := p.e.overrideText(p.st.value)
	if err != nil {
		return OverrideOp{}, err
	}
	return OverrideOp{Key: key, Text: text}, nil
}

// encodeFailed logs at Error err, the error of the marshaler of the value
// of p, whose operation is therefore left out of what Set.OnOverride or
// Set.Overrides gives. It leaves out err itself if the var is secret.
// No lock of s may be held, as the logger is user code.
func (s *Set) encodeFailed(p pendingOp, err error) {
	b := p.e.common()
	s.logger().Error("midflight: override not reported: its value cannot be encoded",
		"key", b.key, "origin", p.st.origin, "err", b.redact(err).Error())
}

// An overrideCall is the call of the Set.OnOverride functions for one
// update: its origin, its operations in the order of its changes, and the
// functions registered when it was applied. apply prepares it (or unfold
// builds one per origin from a fold), and the delivery goroutine makes it
// (see Set.callOverride).
type overrideCall struct {
	origin string
	ops    []pendingOp
	hooks  []*overrideHook
}

// callOverride calls the functions of c that are not stopped with its
// origin and operations, encoded as OverrideOps (see pendingOp.op), each
// function with its own slice. It returns the errors of the panics it
// recovered: of the marshalers of values, whose operations are left out,
// and of the functions, without their value if an operation is of a
// secret var. Only Set.notify calls it, with no lock of s held.
func (s *Set) callOverride(c *overrideCall) []error {
	var errs []error
	ops := make([]OverrideOp, 0, len(c.ops))
	var secret *base // a var of the ops that is secret, whose value a panic may show
	for _, p := range c.ops {
		b := p.e.common()
		var op OverrideOp
		var err error
		if pe := catch(PanicMarshal, func() { op, err = p.op() }); pe != nil {
			errs = append(errs, newError(b.key, SourceOverride, p.st.origin, b.redactPanic(pe)))
			continue
		}
		if err != nil {
			s.encodeFailed(p, err)
			continue
		}
		if b.secret && secret == nil {
			secret = b
		}
		ops = append(ops, op)
	}
	if len(ops) == 0 {
		return errs
	}
	key := "" // of the var of the ops if there is one, for the error of a panic
	if len(ops) == 1 {
		key = ops[0].Key
	}
	for _, h := range c.hooks {
		if h.stopped.Load() {
			continue
		}
		if p := catch(PanicOnOverride, func() { h.fn(c.origin, slices.Clone(ops)) }); p != nil {
			if secret != nil {
				p = secret.redactPanic(p)
			}
			errs = append(errs, newError(key, SourceOverride, c.origin, p))
		}
	}
	return errs
}

// revealedText returns v as the text of a replace (see OverrideOp): the
// YAML text of v in flow style, with the options opts of its Set and the
// values that Redacted holds revealed (see revealMarshaler). If isText,
// it returns the string that the YAML text holds instead, as formatText
// does, so that a var of the type of v reads the text back as v. Its
// error is that of a marshaler of v; a panic of one propagates to the
// caller.
//
// It does not redact secret vars, so that Tx.Apply on a peer gets the
// same value. Use it only for the texts of OverrideOps: every other text
// of a value goes through formatText or Var.text, which redact.
func revealedText[T any](v T, isText bool, opts yaml.Options) (string, error) {
	b, err := yaml.Marshal(v, opts, yaml.WithMarshalers(revealMarshaler), yamltext.FlowStyle(true),
		yaml.Deterministic(true), yaml.FormatNilSliceAsNull(true), yaml.FormatNilMapAsNull(true))
	if err != nil {
		return "", err
	}
	if isText {
		var s string
		if yaml.Unmarshal(b, &s) == nil {
			return s, nil
		}
	}
	return strings.TrimSuffix(string(b), "\n"), nil
}

// revealMarshaler encodes a Redacted as the value it holds, for the text
// of a replace only (see revealedText), which a peer reads back as the
// same Redacted (see redactedUnmarshaler). Every other text of the
// package shows a Redacted as "[redacted]" (see Redacted.MarshalText).
var revealMarshaler = yaml.MarshalToFunc(func(enc *yamltext.Encoder, r redactedValue) error {
	// r points to the value (see yaml.MarshalToFunc).
	if self, _ := r.redactedTypes(); reflect.TypeOf(r).Elem() != self {
		return errors.ErrUnsupported // a struct that embeds a Redacted
	}
	return yaml.MarshalEncode(enc, r.revealAny())
})
