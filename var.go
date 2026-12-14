// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/novabyte/midflight/internal/yaml"
	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// A Var is a configuration value of type T, made by [Set.Define] or
// [Set.Bind]. [Var.Load] returns its current value, [Var.In] its value in
// a [Snapshot], and [Var.Observe] reports its changes. [Var.Override] and
// [Var.ClearOverride] change it at runtime. A var is restart-only unless
// it is [Dynamic].
//
// Reads return copies that the caller may modify, and the var keeps its
// own copy of the values given to it (see "Reading values" in the
// package docs). Values that need no copy, such as numbers, strings and
// durations, are read without allocating.
//
// A panic in user code that a read calls, such as a [WithClone] function
// or a marshaler, goes on to the reader: Load, In, Info, String,
// [Set.All], the reads of a [Group], the flag's String and
// [Set.PrintDefaults]. So does one that Set.Define or Set.Bind calls for
// the default. Updates recover such panics (see "Errors and panics" in
// the package docs).
//
// A Var is safe for concurrent use.
type Var[T any] struct {
	base
	set    *Set
	def    T // the default value, never changed
	checks []func(T) error
	clone  func(T) T                // copies a value for a reader, nil if T needs no copy
	cur    atomic.Pointer[state[T]] // the current state

	// layers and startOverride are written with set.updateMu and set.mu
	// held, and read with either. obs is guarded by set.mu.
	layers sourceLayers[T]
	// startOverride is the override layer that the first successful read
	// applied (the overrides made before Init). A restart gives it back
	// once the override layer has changed (base.overrideChanged). If it
	// is text for a var that merges, each read of the sources reads it
	// again onto them, as for the current override (see Set.derive).
	startOverride layer[T]
	obs           []*observer[Change[T]] // copied on write

	// readEarly records that the program read the early state of the var
	// (see state.early). Load, In and the reads of a Group set it (see
	// loadSlow, Group.readBefore), but not the reads of a Set check (see
	// Set.runsCheck) nor the first call of a Set.Observe observer of
	// the var, which the first successful read calls again (see
	// Set.keepUnread). That read reports the var if it changes its value
	// (see settle); nothing reads readEarly afterwards. It sits just
	// before typ, after the fields of the read path (see typ).
	readEarly atomic.Bool

	// typ is the value type of the Var[any] that Set.Bind makes for a
	// field bound from its usage tag alone, as no type parameter can name
	// a type found by reflection. It is nil for every other var. The
	// parts of a Var that depend on the value type read it (see
	// newTyped), and clone copies the typ that a value holds, or is nil
	// if typ needs no copy (see typedClone), so that Load and Ref.Load
	// return such values without allocating. It must stay the last
	// field, so that the fields used on the read path keep their
	// offsets.
	typ reflect.Type
}

// base holds the fields of a Var that do not depend on T. A Set reads
// them directly (see entry).
type base struct {
	key     string
	usage   string
	env     string     // environment variable, if any
	aliases []aliasKey // the old keys of the var (see Alias)
	index   int        // in Set.entries
	secret  bool
	dynamic bool
	mustSet bool // a source other than the default must set it (see Required)
	envFile bool // env names a file that holds the value with the suffix _FILE (see EnvFile)
	isText  bool // read from text as is (see isText)
	commas  bool // a list of simple values, which text other than a flag may give as a,b (see Var.parseList)
	repeat  bool // a list, whose flag may be repeated to add items (see repeats)
	merge   bool // each source builds on the value of the one below (see merges)
	pairs   bool // a KeyValues, read from text as one pair or a YAML list (see Var.readPairs)
	boolean bool // a bool, whose text also takes the forms of strconv.ParseBool (see boolText)

	// overrideChanged records that the override layer has changed since
	// the first successful read, so a restart gives the var
	// Var.startOverride rather than its current override. It is written
	// with Set.updateMu and Set.mu held, and read with either.
	overrideChanged bool
}

// An aliasKey is an old key of a var (see Alias). env is the environment
// variable derived from it, if the var reads one derived from its key.
type aliasKey struct {
	key string
	env string
}

func (b *base) common() *base { return b }

// layer is the value of a var from one source, if ok. texts holds the
// text it was read from, for the environment, flags and the text
// overrides of a var that merges (see staged).
type layer[T any] struct {
	ok     bool
	value  T
	origin string
	texts  []string
}

// sourceLayers holds the layers of a var, one per source.
type sourceLayers[T any] [numSources]layer[T]

// at returns the layer of source src.
func (ls *sourceLayers[T]) at(src Source) *layer[T] { return &ls[src-1] }

// top returns the highest layer that provides a value, and its source.
func (ls *sourceLayers[T]) top() (Source, *layer[T]) {
	src := SourceOverride
	for !ls.at(src).ok {
		src--
	}
	return src, ls.at(src)
}

// state is a value of a var with its source and origin:
//
//   - version starts at 1 and increases with each change of value, not
//     with a change of source or origin alone.
//   - pending is, for a restart-only var, the state its sources give,
//     which only a restart applies.
//   - cleared is the origin given to ClearOverride when the state comes
//     from clearing an override, for the logs.
//   - direct tells Var.Load to return value as it is, unless a Set check
//     runs: the value needs no copy, and the state was stored by or after
//     the first successful read, so its reads are not reads before Init
//     (see Var.settle).
//   - early marks the state that Set.Define stores, holding the default,
//     until the first successful read replaces it (see Var.settle). It
//     is never direct, so the reads that get it are recorded (see
//     Var.readEarly).
type state[T any] struct {
	value   T
	source  Source
	origin  string
	cleared string
	version uint64
	pending *state[T]
	direct  bool
	early   bool
}

// A stateHead is what a Set reads of a state other than its value, which
// does not depend on T (see entry.head).
type stateHead struct {
	source  Source
	origin  string
	version uint64
	early   bool // see state.early
	pending bool // the state has a value pending for a restart
}

// A Change is what a [Var.Observe] function gets: the new value of the
// var with its source and origin, and the value of the previous call.
type Change[T any] struct {
	// Value is the current value of the var. Its slices, maps and
	// pointers are copies that the function may modify.
	Value T
	// Source is the source of Value (see [Info].Source).
	Source Source
	// Origin says where Value was read from or who set it (see
	// [Info].Origin).
	Origin string
	// Previous is the Value of the previous call, or the zero value in
	// the first call. It may be older than the value this change
	// replaced, as calls are folded (see "Observing changes" in the
	// package docs).
	Previous T
	// Initial reports the first call, which Observe makes before it
	// returns, with the value of the var at that time.
	Initial bool
}

// A VarOption configures a var in [Set.Define] or [Field]. [Secret],
// [Dynamic], [Required], [EnvVar], [EnvFile] and [Alias] set how the var
// is read. The checks ([Check], [Between], [Min], [Max], [Positive],
// [NonNegative], [NotEmpty], [OneOf] and [OrZero]) validate its values. A
// VarOption has no type parameter, so vars of different types can share
// options:
//
//	live := []midflight.VarOption{midflight.Dynamic()}
//	limit := cfg.Define("limit", 100, "requests per second", live...)
//	level := cfg.Define("log.level", "info", "log level", live...)
//
// A check takes values of exactly the type of the var, not of an
// interface it implements. Define panics otherwise, with the code to
// write: given Between(1, 100), whose values are ints, for a float64 var,
// it suggests Between(1.0, 100.0). Define also panics if given the zero
// VarOption.
type VarOption struct {
	o *option
}

// An option is what a VarOption holds. Define turns its typed checks into
// functions of the type of the var, once.
type option struct {
	kind  optionKind
	name  string       // of the function that made it, for messages
	env   string       // optEnv
	alias string       // optAlias: the old key
	fn    any          // optCheck: a func(A) error
	arg   reflect.Type // optCheck: A
	args  []any        // optCheck: the values given, of type A, for the fix in messages
	inner []VarOption  // optOrZero
}

// An optionKind tells what an option sets.
type optionKind uint8

const (
	_ optionKind = iota
	optSecret
	optDynamic
	optEnv
	optCheck // Check, Between, Min, Max, OneOf: fn takes the type arg
	optPositive
	optNonNegative
	optNotEmpty
	optOrZero
	optAlias
	optEnvFile
	optRequired
)

// varOptions holds what the VarOptions given to Set.Define set for a var
// of type T.
type varOptions[T any] struct {
	secret  bool
	dynamic bool
	mustSet bool // see Required
	envFile bool
	env     string
	aliases []string // the old keys, in the order given
	checks  []func(T) error
}

// resolveOptions returns what opts set for a var of type T, or the reason
// why one of them does not apply to T.
func resolveOptions[T any](opts []VarOption) (varOptions[T], string) {
	var o varOptions[T]
	for _, opt := range opts {
		switch op := opt.o; {
		case op == nil:
			return o, "the zero VarOption given"
		case op.kind == optSecret:
			o.secret = true
		case op.kind == optDynamic:
			o.dynamic = true
		case op.kind == optRequired:
			o.mustSet = true
		case op.kind == optEnv:
			if o.env != "" {
				return o, fmt.Sprintf("EnvVar given twice (%q and %q): give one EnvVar", o.env, op.env)
			}
			o.env = op.env
		case op.kind == optAlias:
			o.aliases = append(o.aliases, op.alias)
		case op.kind == optEnvFile:
			o.envFile = true
		default:
			var msg string
			if o.checks, msg = appendChecks(o.checks, op); msg != "" {
				return o, msg
			}
		}
	}
	return o, ""
}

// Secret returns a VarOption that marks a var as secret. Its value never
// shows in logs, errors (those of checks too), [Set.All], [Var.Info], the
// flag help or the flag's Get method:
//
//	token := cfg.Define("api.token", "", "API token", midflight.Secret())
//
// Only the value of the var as a whole is protected: Load, In and the
// observers return it. A struct with one secret field must be secret as
// a whole, or hold the field as a [Redacted]. The flag package still
// quotes an invalid flag value in its own error message. See "Secrets"
// in the package docs for what else is not protected.
//
// A var of type Redacted[T], or bound with [Set.Bind] from a field of
// that type, is secret without this option. A Redacted also keeps the
// value out of the program's output: it prints, logs and encodes as
// "[redacted]".
func Secret() VarOption { return secretOption }

// Dynamic returns a VarOption for a var whose value may change while the
// program runs. A reload that changes its files applies the new value and
// calls its observers, and [Var.Override] and [Var.ClearOverride] change
// it after Init. Use it for values that the program reads where it uses
// them (with Load, In or an observer), such as a timeout or a log level:
//
//	timeout := cfg.Define("server.timeout", 5*time.Second, "request timeout", midflight.Dynamic())
//
// Without Dynamic, a var is restart-only, for values that the program
// reads once, such as a listen port. See "Restart-only and dynamic vars"
// in the package docs for what a reload, an override and a restart do to
// each kind.
func Dynamic() VarOption { return dynamicOption }

var (
	secretOption  = VarOption{&option{kind: optSecret, name: "Secret"}}
	dynamicOption = VarOption{&option{kind: optDynamic, name: "Dynamic"}}
)

// Required returns a VarOption for a var that a source other than the
// default must set, for a setting with no sensible default, such as the
// URL of a database. Otherwise Init fails with an error that names the
// key and the ways to set the var, here for a Set with the prefix MYAPP,
// flags and files:
//
//	dbURL := cfg.Define("db.url", "", "database URL", midflight.Required(), midflight.NotEmpty())
//	// midflight: db.url: required: set $MYAPP_DB_URL, -db.url, or db.url in a file
//
// The ways listed are those that exist for the var: its environment
// variable (and NAME_FILE with [EnvFile]), its flag (see [WithFlags]),
// its key in a file if the Set reads files, or else an override made
// before Init. Init reports one [*Error] per var that no source sets,
// with Source [SourceDefault] and an Err that wraps [ErrRequired], once
// the values it read are valid (an error in a file may hide a value).
//
// Required is about the source, not the value. A source that gives the
// zero value, such as 0 or "" in a file, sets the var; a null, an empty
// environment variable or a key with no value sets nothing (see "Sources
// and precedence" in the package docs). Add
// [NotEmpty] to refuse empty values too, or wrap the checks of the var in
// [OrZero] to let a source turn the setting off with the zero value. The
// default is never the value after Init, so the checks of the var do not
// run on it: Define does not panic for an empty default that NotEmpty
// refuses.
//
// Every update keeps the rule, for restart-only and Dynamic vars alike: a
// reload or a [Var.ClearOverride] that leaves no source setting the var,
// now or after a restart, fails and changes nothing. In the restart case,
// as when only an override made after Init sets the var, the error starts
// with "after a restart: " (see [Set.Check]). [Info].Required and
// [Set.PrintDefaults] report Required vars.
func Required() VarOption { return requiredOption }

var requiredOption = VarOption{&option{kind: optRequired, name: "Required"}}

// ErrRequired is the error, in an [*Error], of a [Required] var that no
// source other than its default sets. Test for it with [errors.Is].
var ErrRequired = errors.New("required")

// Check returns a VarOption that makes fn validate every value of the
// var, from any source, before it is applied. A value for which fn
// returns an error or panics (see [PanicError]) is rejected, and the var
// keeps its value. Checks run in order. See "Checks" in the package docs
// for when they run, and when one that changes values or reloads gets
// [ErrReentrant]. To check values that depend on each other, see
// [Set.Check].
//
// Define runs the checks on the default and panics if one fails, except
// for a [Required] var. The package provides common checks: [Between],
// [Min], [Max], [Positive], [NonNegative], [NotEmpty], [OneOf] and
// [OrZero].
//
// Check panics if fn is nil. Define panics if T is not the type of the
// var.
func Check[T any](fn func(T) error) VarOption {
	if fn == nil {
		panic("midflight: Check called with a nil function")
	}
	return typedCheck("Check", fn)
}

// EnvVar returns a VarOption that reads the var from the environment
// variable name, such as PORT, instead of the one derived from its key
// (see [WithEnvPrefix]). Its text follows the same rules (see "Sources
// and precedence" in the package docs). The variable is read even if the
// Set has no prefix:
//
//	port := cfg.Define("server.port", 8080, "HTTP port", midflight.EnvVar("PORT"))
//
// EnvVar panics if name is not made of ASCII letters, digits and
// underscores, or starts with a digit. Define panics if given EnvVar
// twice, as a var has one variable of its own.
func EnvVar(name string) VarOption {
	if !validEnvName(name) {
		panic(fmt.Sprintf("midflight: invalid environment variable name %q", name))
	}
	return VarOption{&option{kind: optEnv, name: "EnvVar", env: name}}
}

// Alias returns a VarOption that makes a var also answer to key, an old
// key from before it was renamed, so that the files, environment
// variables and command lines written for an earlier version of the
// program keep working:
//
//	minCount := cfg.Define("runtime.lua_min_count", 16, "Lua VMs kept ready", midflight.Alias("runtime.min_count"))
//
// The old key is read:
//
//   - in a file that does not give the key of the var. A file that gives
//     both uses the key of the var; a later file still wins over an
//     earlier one, whichever key each gives;
//   - from the environment variable named after it (see [WithEnvPrefix])
//     if the variable of the key is not set, unless the var has an
//     [EnvVar]. If several are set, the first Alias given wins;
//   - from the flag named after it (with [WithFlags]), which acts as the
//     flag of the var: the last occurrence of either wins, and those of a
//     list add up. The help of package flag lists it as "deprecated: use
//     -key"; [Set.PrintDefaults] omits it.
//
// Each use of an old key is listed in [Status].DeprecatedKeys and logged
// at Warn ("midflight: deprecated key") once per file, variable or flag
// while it stays. The [Info].Origin of a value read through an old key
// names it, such as "$MYAPP_RUNTIME_MIN_COUNT" or "-runtime.min_count".
// [Tx.Patch], [Tx.ClearOverride] and [Tx.Apply] take the key of the var
// only.
//
// Define panics if an old key is the key or an old key of another var,
// or a prefix of one, or the other way around. Alias may be given several
// times, for keys renamed more than once. Given to [Field], key is
// relative to the prefix of [Set.Bind]. Alias panics if key is not a
// valid key (see [Set.Define]).
func Alias(key string) VarOption {
	if validKey(key) != nil {
		panic(fmt.Sprintf("midflight: Alias called with the invalid key %q", key))
	}
	return VarOption{&option{kind: optAlias, name: "Alias", alias: key}}
}

// EnvFile returns a VarOption that lets the environment give the var
// through a file, as Docker and Kubernetes mount secrets. If NAME is the
// environment variable of the var (see [WithEnvPrefix] and [EnvVar]),
// NAME_FILE names a file whose content is the value of NAME, minus one
// trailing newline ("\n" or "\r\n"):
//
//	password := cfg.Define("db.password", "", "database password", midflight.Secret(), midflight.EnvFile())
//	// MYAPP_DB_PASSWORD_FILE=/run/secrets/db_password
//
// The file must be a regular file, not a pipe, within the size limit
// (see [WithMaxFileSize]), in the file system of [WithFS] if given. Like
// the environment, it is read once, by Init, so a value that must change
// at runtime, such as a rotated credential, belongs in a watched YAML file
// instead (see [Watch]). An empty file is ignored, like an empty variable,
// and so is one that holds null, unless the var takes text as it is (see
// "Sources and precedence" in the package docs). NAME_FILE is never listed
// as an unknown environment variable (see [Status].UnknownEnv).
//
// Init fails with an [*Error] whose Source is [SourceEnv] and Origin is
// "$NAME_FILE" if NAME and NAME_FILE are both set, if the file cannot be
// read (the error names its path, never its content), or if the value is
// invalid (the error is the one NAME would give). Define panics if the
// var has no environment variable, or if NAME_FILE is the environment
// variable of another var.
func EnvFile() VarOption { return envFileOption }

var envFileOption = VarOption{&option{kind: optEnvFile, name: "EnvFile"}}

// Key returns the key of the var.
func (v *Var[T]) Key() string { return v.key }

// Load returns the current value of the var with one atomic load. Call
// it wherever the value is used, rather than once at startup, so that the
// program follows the changes of a Dynamic var. A value holding slices,
// maps or pointers is copied (see "Reading values" in the package docs).
//
// A Set check must read with [Var.In], not Load: a call of Load from a
// check of the Set of the var makes the update fail (see "Checks" in the
// package docs). Before [Set.Init], Load returns the default (see "Before
// Init" in the package docs); only [Set.Status] reports a missing Init.
func (v *Var[T]) Load() T {
	if st := v.cur.Load(); st.direct && v.set.checking.Load() == nil {
		return st.value
	}
	return v.loadSlow()
}

// loadSlow is Load off the fast path: for a value that needs a copy,
// before the first successful read, or while a Set check of the Set of v
// runs. A call made by a goroutine that runs a check is recorded, for
// runChecks to fail the check if the call is its own (see
// checkReads.load). Any other call that gets the early state of v is
// recorded for the warning of the first successful read (see readEarly),
// with one atomic store the first time. Once the sources are read, and
// when no check runs, this costs one test of the state loaded.
func (v *Var[T]) loadSlow() T {
	st := v.loadState()
	if r := v.set.checking.Load(); r != nil {
		var secret *base
		if v.secret {
			secret = &v.base
		}
		if r.load(v.key, secret) {
			return v.copy(st.value)
		}
	}
	if st.early && !v.readEarly.Load() { // a store on each read would make readers write a shared line
		v.readEarly.Store(true)
	}
	return v.copy(st.value)
}

// loadState returns the current state of v.
func (v *Var[T]) loadState() *state[T] { return v.cur.Load() }

// storeState makes st the current state of v.
func (v *Var[T]) storeState(st *state[T]) { v.cur.Store(st) }

// copy returns a copy of value for a reader (see Var). The panic of a
// WithClone function goes on, as a read returns no error.
func (v *Var[T]) copy(value T) T {
	if v.clone == nil {
		return value
	}
	return v.clone(value)
}

// store replaces *ptr with a copy, as copy does, for an update: the panic
// of a WithClone function is its error (see PanicError).
func (v *Var[T]) store(ptr *T) error {
	if v.clone == nil {
		return nil
	}
	if p := catch(PanicClone, func() { *ptr = v.clone(*ptr) }); p != nil {
		return v.redactPanic(p)
	}
	return nil
}

// Info describes the var: its key, usage and options, and its current
// value with its source and origin. The value and its text are empty if
// the var is secret; Load returns it. The panic of a marshaler or a
// [WithClone] function goes on to the caller.
func (v *Var[T]) Info() Info { return v.info(v.loadState()) }

// info describes the var with the value of st, a *state[T].
func (v *Var[T]) info(st any) Info {
	s := st.(*state[T])
	info := Info{Key: v.key, Usage: v.usage, Source: s.source, Origin: s.origin, Secret: v.secret,
		Dynamic: v.dynamic, RestartRequired: s.pending != nil, Required: v.mustSet}
	if !v.secret {
		info.Value = v.copy(s.value)
		info.Text = formatText(s.value, v.isText, v.set.yamlOptions())
	}
	return info
}

// String returns the current value as text that every source of text
// reads back as the same value (see [Info].Text), or "[redacted]" if the
// var is secret. The panic of a marshaler goes on to the caller.
func (v *Var[T]) String() string {
	if v.secret {
		return "[redacted]"
	}
	return formatText(v.loadState().value, v.isText, v.set.yamlOptions())
}

// LogValue implements [slog.LogValuer], so that a logged var shows its
// current value, or "[redacted]" if it is secret.
func (v *Var[T]) LogValue() slog.Value { return slog.StringValue(v.String()) }

// GoString implements [fmt.GoStringer]. It keeps %#v from printing the
// internal fields of the var, so a secret value never leaks through fmt.
// It shows the key and the current value, or "[redacted]" if secret.
func (v *Var[T]) GoString() string {
	return fmt.Sprintf("midflight.Var[%v]{%q: %s}", v.valueType(), v.key, v.String())
}

// Override sets the value of the var at the highest precedence, until
// [Var.ClearOverride] removes it. origin records who made the change,
// such as "admin" or "peer:node-7" (see [Info].Origin); it is not
// authenticated, so an application that takes it from a request must
// check it.
//
// value replaces the whole value, also for a struct or map var; use
// [Tx.Patch] to merge text onto the lower sources instead. The var keeps
// its own copy of value.
//
// Override returns once the value is applied. Logs, [Set.OnOverride]
// functions and observers run afterwards on the delivery goroutine (see
// "Observing changes" in the package docs). Overriding with the current
// value changes only the source and origin and calls no observer, but is
// still reported to Set.OnOverride.
//
// ctx bounds the wait for the lock of the updates of the Set, which
// another update may hold while it runs its checks. A reload does not
// hold it while it reads the files, so a hung file read never delays an
// override.
//
// Before [Set.Init], Override checks value and stages it for Init (see
// "Before Init" in the package docs).
//
// Override returns an error and changes nothing if:
//
//   - the var is restart-only and the sources have been read (the error
//     wraps [ErrRestartOnly], whatever value is);
//   - value fails a check of the var or, after Init, of the Set;
//   - a check or a [WithEqual] or [WithClone] function panics (see
//     [PanicError]);
//   - ctx is done before the lock is taken (the error wraps ctx.Err());
//   - it is called by code that an update runs (see [ErrReentrant]).
//
// To change vars that a Set check ties together, use [Set.Update].
// Override panics if ctx is nil.
func (v *Var[T]) Override(ctx context.Context, value T, origin string) error {
	if ctx == nil {
		panic("midflight: Override called with a nil Context")
	}
	if refused, err := v.set.refused(v, SourceOverride, staged{ok: true, origin: origin}); refused {
		return err
	}
	err := v.store(&value)
	if err == nil {
		err = v.check(value)
	}
	if err != nil {
		e := newErrorMsg(v.key, SourceOverride, origin, err, fmt.Sprintf("midflight: %s: %v", v.key, err))
		v.set.metricRejected(v.key, SourceOverride, rejectReason(err), e)
		return e
	}
	return v.set.set(ctx, v, SourceOverride, staged{ok: true, value: value, origin: origin})
}

// ClearOverride removes the override of the var, if any, so that its
// value, source and origin come from the other sources again. origin
// records who cleared it, as for [Var.Override]; the logs and
// [Set.OnOverride] show it. Without an override, ClearOverride does
// nothing and returns nil. Like Override, it returns once the change is
// applied, ctx bounds the wait for the lock of the updates, and before
// [Set.Init] it only changes what Init will apply.
//
// ClearOverride returns an error and changes nothing if:
//
//   - the var is restart-only and the sources have been read (the error
//     wraps [ErrRestartOnly]);
//   - the var is [Required] and no other source sets it;
//   - the revealed value fails a check of the Set, or a check or a
//     [WithEqual] function panics (see [PanicError]);
//   - ctx is done before the lock is taken (the error wraps ctx.Err());
//   - it is called by code that an update runs (see [ErrReentrant]).
//
// Overrides that a Set check ties together, or that together make every
// reload fail, are cleared together with [Set.Update]. ClearOverride
// panics if ctx is nil.
func (v *Var[T]) ClearOverride(ctx context.Context, origin string) error {
	if ctx == nil {
		panic("midflight: ClearOverride called with a nil Context")
	}
	return v.set.set(ctx, v, SourceOverride, staged{origin: origin})
}

// Observe calls fn with the current value of the var before it returns,
// then with each new value until ctx is done or stop is called, as
// [context.AfterFunc] does. If ctx is already done, Observe returns
// without calling fn. An observer that is never stopped stays registered.
//
// Each call gets a [Change]: the value with its source and origin, and
// the value of the previous call. The first call has Initial set. A
// change of source or origin alone does not call fn; to replicate
// overrides, use [Set.OnOverride]. Before [Set.Init] the value is the
// default, so Init usually calls fn again.
//
// Later calls run on the delivery goroutine of the Set, one at a time,
// with the latest value: fn never sees an older value after a newer one,
// but may miss values (see "Observing changes" in the package docs). fn
// may change vars, but must return quickly, as it delays every later
// update; [Set.Sync] called by fn returns an error that wraps
// [ErrReentrant]. If an update is delivered during the first call,
// Observe calls fn again before it returns. Neither Init nor Sync waits
// for that call, so the first call may call them, unless Observe itself
// runs on the delivery goroutine.
//
// A panic in fn is recovered (see [PanicError]), and fn keeps getting
// changes. Init returns the panic of a call with the values it read, so
// fn must not wait for Init to return. If the first call panics, the
// observer is removed and the panic goes on.
//
// After stop, fn is not called again, though a call already started may
// still run. Observe panics if ctx or fn is nil.
func (v *Var[T]) Observe(ctx context.Context, fn func(Change[T])) (stop func()) {
	if fn == nil {
		panic("midflight: Observe called with a nil function")
	}
	return v.observe(ctx, fn)
}

// observe adds an observer that calls fn with each change of value until
// ctx is done (see Observe). v.set.mu must not be held.
func (v *Var[T]) observe(ctx context.Context, fn func(Change[T])) (stop func()) {
	if ctx == nil {
		panic("midflight: Observe called with a nil Context")
	}
	if ctx.Err() != nil {
		return func() {}
	}
	var last *state[T] // of the last call, nil before the first
	o := &observer[Change[T]]{fn: fn, starting: true}
	o.fail = func(c Change[T], p *PanicError) error { return newError(v.key, c.Source, c.Origin, v.redactPanic(p)) }
	o.next = func() (Change[T], bool) {
		st := v.loadState()
		if last != nil && st.version == last.version {
			return Change[T]{}, false
		}
		c := Change[T]{Value: st.value, Source: st.source, Origin: st.origin, Initial: last == nil}
		if last != nil {
			c.Previous = last.value
		}
		last = st
		return c, true
	}
	if v.clone != nil {
		o.prepare = func(c Change[T]) Change[T] {
			c.Value = v.copy(c.Value)
			if !c.Initial {
				c.Previous = v.copy(c.Previous)
			}
			return c
		}
	}
	v.set.mu.Lock()
	v.obs = append(slices.Clip(v.obs), o)
	v.set.mu.Unlock()
	return stopWith(ctx, o.start(v.set, func() {
		v.set.mu.Lock()
		v.obs = slices.DeleteFunc(slices.Clone(v.obs), func(x *observer[Change[T]]) bool { return x == o })
		v.set.mu.Unlock()
	}))
}

// stopWith calls stop when ctx is done. It returns a function that calls
// stop at once and releases ctx.
func stopWith(ctx context.Context, stop func()) func() {
	release := context.AfterFunc(ctx, stop)
	return func() {
		release()
		stop()
	}
}

// An observer calls fn with the values that next returns, one call at a
// time. start makes the first call, on the goroutine of Observe. Then
// the delivery goroutine calls deliver (see Set.drain), which calls fn
// unless the first call is in progress: it then marks the observer
// pending, and start makes one more call once the first returns. next
// and the fields below mu are used with mu held. The panic of a call is
// recovered and returned as the error that fail gives.
type observer[T any] struct {
	fn      func(T)
	next    func() (T, bool)               // the value to call fn with, if any
	prepare func(T) T                      // nil, or copies the value of next for fn (see Var.copy)
	fail    func(v T, p *PanicError) error // the error of the panic p of fn, or of prepare, called with v

	mu       sync.Mutex
	starting bool // start makes its calls: set when the observer is made, before it is added
	pending  bool // deliver was called while starting
	stopped  bool // stop was called
}

// start makes the first call to fn and returns the function that stops
// the observer, which calls remove. The observer must be created
// starting, so that deliver makes no call before start is done.
//
// If the first call panics, in fn or prepare, the observer is stopped and
// removed, as its stop function is never returned, and the panic goes
// on. Otherwise, while deliver was called during its calls, start calls
// fn again with the latest value. It logs and reports the panics of those
// calls with s, as after an update; nothing waits for them, not even
// Init or Sync. o.mu must not be held.
func (o *observer[T]) start(s *Set, remove func()) (stop func()) {
	stop = sync.OnceFunc(func() {
		remove()
		o.mu.Lock()
		o.stopped = true
		o.mu.Unlock()
	})
	o.mu.Lock()
	v, ok := o.next()
	o.mu.Unlock()
	if ok {
		func() {
			done := false
			defer func() {
				if !done {
					o.mu.Lock()
					o.starting, o.stopped = false, true
					o.mu.Unlock()
					stop()
				}
			}()
			if o.prepare != nil {
				v = o.prepare(v)
			}
			o.fn(v)
			done = true
		}()
	}
	var errs []error
	o.mu.Lock()
	for o.pending && !o.stopped {
		o.pending = false
		v, ok := o.next()
		o.mu.Unlock()
		if ok {
			if err := o.call(v); err != nil {
				errs = append(errs, err)
			}
		}
		o.mu.Lock()
	}
	o.starting = false
	o.mu.Unlock()
	s.reportPanics(errors.Join(errs...), true)
	return stop
}

// deliver calls fn with the value of next, if any, unless the observer is
// stopped, and returns the error of the panic of the call. If start is
// making its calls, deliver marks the observer pending and returns at
// once, for start to call fn again: the first call may be waiting for
// Init or Sync, which wait for deliver to return. Only the delivery
// goroutine calls it (see Set.drain), so its calls never overlap. o.mu
// must not be held.
func (o *observer[T]) deliver() error {
	o.mu.Lock()
	if o.starting {
		o.pending = true
		o.mu.Unlock()
		return nil
	}
	if o.stopped {
		o.mu.Unlock()
		return nil
	}
	v, ok := o.next()
	o.mu.Unlock()
	if !ok {
		return nil
	}
	return o.call(v)
}

// call calls fn with v, after prepare if any, and returns the error of
// the panic of either. o.mu must not be held.
func (o *observer[T]) call(v T) error {
	if o.prepare != nil {
		if p := catch(PanicClone, func() { v = o.prepare(v) }); p != nil {
			return o.fail(v, p)
		}
	}
	if p := catch(PanicObserver, func() { o.fn(v) }); p != nil {
		return o.fail(v, p)
	}
	return nil
}

// check runs the checks of the var on value. The panic of a check is its
// error (see PanicError). Errors are redacted for a secret var.
func (v *Var[T]) check(value T) error {
	for _, fn := range v.checks {
		var err error
		if p := catch(PanicCheck, func() { err = fn(value) }); p != nil {
			return v.redactPanic(p)
		}
		if err != nil {
			return &checkError{v.redact(err)} // checks may show the value
		}
	}
	return nil
}

// start returns the value that a source of v is read onto: the zero
// value, or for a var that merges (see merges) a deep copy of below if
// below.ok, else of the default. It is a copy because package yaml
// writes into it in place. The error is the panic of a WithClone
// function (see store).
func (v *Var[T]) start(below staged) (T, error) {
	var value T
	if !v.merge {
		return value, nil
	}
	if below.ok {
		value, _ = below.value.(T)
	} else {
		value = v.def
	}
	err := v.store(&value)
	return value, err
}

// decode reads a value of the var from dec onto below, the value of the
// files before (see start). Its error is not redacted, as the caller
// redacts it with its position (see yamlError), except for the
// *PanicError of an unmarshaler, after which dec cannot be read further.
func (v *Var[T]) decode(dec *yamltext.Decoder, below staged) (any, error) {
	value, err := v.start(below)
	if err != nil {
		return nil, err
	}
	ptr := v.target(&value)
	if p := catch(PanicUnmarshal, func() { err = yaml.UnmarshalDecode(dec, ptr, v.set.yamlOptions()) }); p != nil {
		return nil, v.redactPanic(p)
	}
	v.result(&value, ptr)
	if err != nil {
		return nil, err
	}
	return value, nil
}

// validate runs the checks of the var on value, a value of the var read
// from a source (see check).
func (v *Var[T]) validate(value any) error {
	t, _ := value.(T)
	return v.check(t)
}

// readOverride returns the checked value of st, an override that apply
// reads or checks itself (see overrideValue):
//
//   - the value given to Tx.Override, as it is;
//   - the text of a replace of Tx.Apply (whole), read onto the zero
//     value rather than the default or the sources below, also for a var
//     that merges;
//   - the text of Tx.Patch for a var that merges, once the sources have
//     been read (read), read onto the sources below the override;
//   - any other text, as parseGiven reads it.
//
// Set.updateMu must be held, and Set.mu not.
func (v *Var[T]) readOverride(st staged, whole, read bool) (any, error) {
	switch {
	case len(st.texts) == 0:
		return st.value, v.validate(st.value)
	case whole:
		return v.parseOnto(st.texts[:1], staged{ok: true, value: v.zero()})
	case read && v.merge:
		return v.parseOnto(st.texts, v.below(SourceOverride))
	}
	return v.parseGiven(st.texts, false)
}

// parseOnto reads a value of the var from texts onto below, the value of
// the sources below (see start), and checks it. Every source of text
// gives one text, except a repeated flag, which gives one per occurrence
// (see unmarshal).
func (v *Var[T]) parseOnto(texts []string, below staged) (any, error) {
	value, err := v.unmarshal(texts, below, false)
	if err != nil {
		return nil, err
	}
	if err := v.check(value); err != nil {
		return nil, err
	}
	return value, nil
}

// unmarshal reads a value of the var from texts onto below, as parseOnto
// does, without checking it. flag tells that texts are the occurrences of
// the flag, which only a list of simple values reads differently (see
// Var.parseList); as such a list does not merge, parseOnto passes false
// also for Set.derive, which reads the flags of vars that merge again.
// Only a repeated flag gives more than one text (see repeats): the items
// of each later list are appended, and the pairs of each later KeyValues
// text are added (see Var.readPairs).
func (v *Var[T]) unmarshal(texts []string, below staged, flag bool) (T, error) {
	value, err := v.start(below)
	if err != nil {
		return value, err
	}
	if p := catch(PanicUnmarshal, func() {
		value, err = v.fromText(texts[0], value, flag)
		for _, text := range texts[1:] {
			if err != nil {
				break
			}
			if v.pairs {
				value, err = v.readPairs(text, value)
				continue
			}
			var more T
			if more, err = v.fromText(text, more, flag); err == nil {
				value = appendItems(value, more)
			}
		}
	}); p != nil {
		return value, v.redactPanic(p)
	}
	if err != nil {
		return value, v.redact(err)
	}
	return value, nil
}

// fromText reads a value of the var from text onto value, with the rules
// shared by every source of text: those of Var.parseList for a list of
// simple values, where flag tells that text is an occurrence of the flag,
// of Var.readPairs for a KeyValues, or else of unmarshalText, after
// boolText for a bool.
func (v *Var[T]) fromText(text string, value T, flag bool) (T, error) {
	switch {
	case v.commas:
		return v.parseList(text, flag)
	case v.pairs:
		return v.readPairs(text, value)
	case v.boolean:
		text = boolText(text)
	}
	return v.readText(text, value)
}

// readPairs reads the pairs of a KeyValues from text onto value (see
// KeyValues): a YAML list if text starts with "[", the YAML null, or else
// one KEY=VALUE pair, taken as it is. It does not split on commas, as a
// value may hold them.
func (v *Var[T]) readPairs(text string, value T) (T, error) {
	if isListText(text) {
		return v.readText(text, value)
	}
	kv, _ := reveal(value).(KeyValues) // also for a Var[any] of a KeyValues field (see Var.typ), or a Redacted
	kv, err := addPair(kv, text)
	out, _ := redactLike(value, kv).(T)
	return out, err
}

// readText reads a value of the var from text onto value, as unmarshalText
// does.
func (v *Var[T]) readText(text string, value T) (T, error) {
	ptr := v.target(&value)
	err := unmarshalText(text, ptr, v.isText, v.set.yamlOptions())
	v.result(&value, ptr)
	return value, err
}

// target returns the pointer that package yaml reads a value of the var
// into, set to *value. It is value itself, or, for a var bound from a
// struct tag (see Var.typ), a pointer to a new value of the field's type
// (see newTyped), which result then stores in *value.
func (v *Var[T]) target(value *T) any {
	if v.typ == nil {
		return value
	}
	return newTyped(v.typ, *value).Interface()
}

// result stores in *value the value that package yaml read into ptr, the
// pointer that target returned for value.
func (v *Var[T]) result(value *T, ptr any) {
	if v.typ != nil {
		*value, _ = reflect.ValueOf(ptr).Elem().Interface().(T)
	}
}

// newTyped returns a pointer to a new value of type t, set to v if v is
// not nil, for package yaml to read the value of a var bound from a
// struct tag into (see Var.typ). The paths of other vars must not call
// it, nor make closures in their generic code: such closures capture its
// dictionary and so allocate on every call.
func newTyped(t reflect.Type, v any) reflect.Value {
	p := reflect.New(t)
	if x := reflect.ValueOf(v); x.IsValid() {
		p.Elem().Set(x)
	}
	return p
}

// zero returns the zero value of the type of the values of the var.
func (v *Var[T]) zero() T {
	var zero T
	if v.typ != nil {
		zero, _ = reflect.Zero(v.typ).Interface().(T)
	}
	return zero
}

// valueType returns the type of the values of the var.
func (v *Var[T]) valueType() reflect.Type {
	if v.typ != nil {
		return v.typ
	}
	return reflect.TypeFor[T]()
}

// equal reports whether a and b are equal values of the var, with the
// WithEqual functions of its Set (see equalWith).
func (v *Var[T]) equal(a, b T) bool {
	if v.typ != nil {
		return v.set.funcs.equalValues(v.typ, a, b)
	}
	return equalWith(v.set.funcs, a, b)
}

// parseList reads a list of simple values from text: items separated by
// commas (see the function parseList), or a single item if flag (the text
// of one occurrence of the flag), a YAML list, or the YAML null (no list),
// so that the text of any list reads back as the same list. Text that
// starts with "[" is a YAML list. If it is not valid YAML (see
// syntaxError), it is read as items when every item that starts with "["
// holds a "]" and no item holds a quote, as for IPv6 addresses with a
// port ([::1]:7970). Otherwise the YAML syntax error is reported, as for a
// YAML list with a typo.
func (v *Var[T]) parseList(text string, flag bool) (T, error) {
	zero := v.zero()
	opts := v.set.yamlOptions()
	switch {
	case isNull(text):
		return zero, nil
	case !isListText(text):
		return v.items(text, opts, false, flag)
	}
	value, err := v.readText(text, zero)
	if err == nil {
		return value, nil
	}
	if syntaxErr := syntaxError(text); syntaxErr != nil {
		if items, itemsErr := v.items(text, opts, true, flag); itemsErr == nil {
			return items, nil
		}
		return zero, syntaxErr
	}
	return zero, err
}

// items reads a list of simple values from text, as items separated by
// commas, or as one item (see the function parseList).
func (v *Var[T]) items(text string, opts yaml.Options, brackets, one bool) (T, error) {
	if v.typ == nil {
		return parseList[T](text, opts, brackets, one)
	}
	rv, err := parseItems(text, v.typ, opts, brackets, one)
	if err != nil {
		return v.zero(), err
	}
	value, _ := rv.Interface().(T)
	return value, nil
}

// textLayer returns the layer of source src of the var without its value:
// whether it is set, its origin and the texts it was read from. Set.mu or
// Set.updateMu must be held.
func (v *Var[T]) textLayer(src Source) staged {
	l := v.layers.at(src)
	return staged{ok: l.ok, origin: l.origin, texts: l.texts}
}

// restartLayer returns, without its value, the override layer that a
// restart gives the var (see startOverride), if it is no longer the
// current one, and none otherwise. Set.mu or Set.updateMu must be held.
func (v *Var[T]) restartLayer() staged {
	if !v.overrideChanged {
		return staged{}
	}
	l := v.startOverride
	return staged{ok: l.ok, origin: l.origin, texts: l.texts}
}

// overrideLayer returns the override layer of the var, with its value, as
// Set.Overrides lists it. Set.mu or Set.updateMu must be held.
func (v *Var[T]) overrideLayer() staged {
	l := v.layers.at(SourceOverride)
	if !l.ok {
		return staged{}
	}
	return staged{ok: true, value: l.value, origin: l.origin, texts: l.texts}
}

// below returns the value of the highest source of the var below src
// that provides one: the value that src is read onto (see start).
// Set.mu or Set.updateMu must be held.
func (v *Var[T]) below(src Source) staged {
	for src--; !v.layers.at(src).ok; src-- { // the default always provides one
	}
	l := v.layers.at(src)
	return staged{ok: true, value: l.value, origin: l.origin}
}

// toLayer returns the layer of a staged value.
func toLayer[T any](st staged) layer[T] {
	if !st.ok {
		return layer[T]{}
	}
	v, _ := st.value.(T) // a nil value of an interface type T is not a T
	return layer[T]{ok: true, value: v, origin: st.origin, texts: st.texts}
}

// layered returns the highest layer that provides a value, and its
// source, once the layer changes in updates (all of v) are made. Start
// updates are skipped, as they do not change the running layers.
func (v *Var[T]) layered(updates []layerUpdate) (Source, layer[T]) {
	layers := v.layers
	for _, u := range updates {
		if !u.start {
			*layers.at(u.src) = toLayer[T](u.st)
		}
	}
	src, l := layers.top()
	return src, *l
}

// resolve returns the state that the layer changes in updates (all of v)
// would give v, the kind of change from its current state, and the new
// values of lower sources that stay hidden by a higher one. It changes
// nothing, as it calls WithEqual functions, which may panic. Once frozen
// (the sources have been read successfully), a restart-only var keeps
// its value and records the one its sources give as pending. It returns
// the current state for a var that does not change: Set check skipping
// relies on that identity. Set.updateMu must be held, and Set.mu not.
func (v *Var[T]) resolve(updates []layerUpdate, frozen bool) (any, changeKind, []hiddenValue) {
	src, l := v.layered(updates)
	old := v.loadState()
	if !v.dynamic && frozen {
		same := v.equal(old.value, l.value) // once, as it may call a function of WithEqual
		return v.resolveRestartOnly(old, src, l, same), v.restartKind(old, l, same), nil
	}
	hidden := v.hidden(updates, src, l)
	valueChanged := !v.equal(old.value, l.value)
	if !valueChanged && old.source == src && old.origin == l.origin {
		return old, noChange, hidden
	}
	st := &state[T]{value: l.value, source: src, origin: l.origin, cleared: v.cleared(updates), version: old.version,
		direct: v.clone == nil} // stored by the first successful read at the earliest (see settle)
	if valueChanged {
		st.version++
		return st, valueChange, hidden
	}
	return st, provenanceChange, hidden
}

// resolveRestartOnly returns the state of a frozen restart-only var whose
// sources give the value of l from source src: its current value, with
// the value of l pending if it differs (same is false).
func (v *Var[T]) resolveRestartOnly(old *state[T], src Source, l layer[T], same bool) *state[T] {
	st := *old
	st.pending = nil
	if !same {
		st.pending = &state[T]{value: l.value, source: src, origin: l.origin}
	}
	if st.pending == nil && old.pending == nil {
		return old
	}
	return &st
}

// restartKind returns restartChange for a frozen restart-only var whose
// sources now give a value that differs from both its current value and
// the pending one, and restartCleared if they give its current value
// again while one was pending. same reports whether the value of l is
// the current value.
func (v *Var[T]) restartKind(old *state[T], l layer[T], same bool) changeKind {
	switch {
	case same:
		if old.pending != nil {
			return restartCleared
		}
		return noChange
	case old.pending != nil && v.equal(old.pending.value, l.value):
		return noChange
	}
	return restartChange
}

// cleared returns the origin of the clearing of the override of v in
// updates, if v has an override and updates clear it.
func (v *Var[T]) cleared(updates []layerUpdate) string {
	for _, u := range updates {
		if u.src == SourceOverride && !u.st.ok && v.layers.at(SourceOverride).ok {
			return u.st.origin
		}
	}
	return ""
}

// hidden returns the values that the layer changes in updates give the
// sources below top, the source of the value of v, where they differ
// from the current ones. It reports them only when the top layer l hides
// the ones below: always for a var that does not merge, and for one that
// merges only if l is an override that is not text. Otherwise the value
// builds on the lower layers and shows their changes. Derived layers are
// skipped: the change of the files they come from is the news.
func (v *Var[T]) hidden(updates []layerUpdate, top Source, l layer[T]) []hiddenValue {
	if v.merge && (top < SourceOverride || len(l.texts) > 0) {
		return nil
	}
	var hidden []hiddenValue
	for _, u := range updates {
		if u.src >= top || !u.st.ok || u.derived {
			continue
		}
		next := toLayer[T](u.st)
		if old := v.layers.at(u.src); old.ok && v.equal(old.value, next.value) {
			continue
		}
		hidden = append(hidden, hiddenValue{src: u.src, value: next.value, origin: next.origin, by: top, byOrigin: l.origin})
	}
	return hidden
}

// commit makes the layer changes in updates (all of v) and stores st, the
// state that resolve returned for them.
//
// The first change of the override layer since the sources were read,
// by an override or a clear, records the layer it replaces (that of
// startup) as the one a restart gives (see sourcesState). A derived
// layer (see layerUpdate) is that layer read again or, if it is a start
// update, replaces it.
//
// If st is nil, before the first successful read, commit only stages the
// changes of a flag or an override: they are the layers of startup, and
// that read resolves the value of v (see Set.apply). Set.updateMu and
// Set.mu must be held.
func (v *Var[T]) commit(updates []layerUpdate, st any) {
	for _, u := range updates {
		switch {
		case st == nil: // staged: the layers are those of startup
		case u.start:
			v.startOverride = toLayer[T](u.st)
			continue
		case u.src == SourceOverride && !u.derived && !v.overrideChanged:
			v.startOverride, v.overrideChanged = *v.layers.at(SourceOverride), true
		}
		*v.layers.at(u.src) = toLayer[T](u.st)
	}
	if st != nil {
		v.storeState(st.(*state[T]))
	}
}

// settle replaces the current state of v with a copy that is not early
// and that Load may return as it is if the value needs no copy. It does
// so if the state is early (see state.early), or if it is not direct
// although the value needs no copy (see state.direct). The first
// successful read calls it once its values are stored: until then, reads
// of early states are recorded. It reports whether the program read v
// before (see readEarly) and the read changed its value: the early state
// holds the default at version 1, and only a change of value increases
// it. Set.updateMu and Set.mu must be held.
func (v *Var[T]) settle() bool {
	st := v.loadState()
	if st.early || !st.direct && v.clone == nil {
		c := *st
		c.early, c.direct = false, v.clone == nil
		v.storeState(&c)
	}
	return st.version > 1 && v.readEarly.Load()
}

// readBefore returns the record of the reads of v before the first
// successful read (see readEarly).
func (v *Var[T]) readBefore() *atomic.Bool { return &v.readEarly }

// sourcesState returns the state that a restart would give v once the
// layer changes in updates (all of v) are made. That is the state of its
// sources with the override that the first successful read applied, as
// the program makes it again before Init (read again onto the sources if
// it is text, see Set.derive), but without the overrides made or cleared
// since, which a restart loses. For a frozen restart-only var, it is the
// pending state, if any. It calls no WithEqual function. Set.mu or
// Set.updateMu must be held.
func (v *Var[T]) sourcesState(updates []layerUpdate) any {
	start := *v.layers.at(SourceOverride)
	if v.overrideChanged {
		start = v.startOverride
	}
	layers := v.layers
	for _, u := range updates {
		if u.derived && u.src == SourceOverride && (u.start || !v.overrideChanged) {
			start = toLayer[T](u.st) // the override of startup, read again
		}
		if !u.start {
			*layers.at(u.src) = toLayer[T](u.st)
		}
	}
	*layers.at(SourceOverride) = start
	src, l := layers.top()
	return &state[T]{value: l.value, source: src, origin: l.origin}
}

// restartDiffers reports whether the state that a restart would give e
// (see Var.sourcesState) may differ from st, a state that resolve
// returned for an update that leaves the override layer of e unchanged.
// It does if st has a pending value, or if the override layer of e is
// not the one a restart gives. It calls no WithEqual function, so the
// states may still hold the same value. Set.mu or Set.updateMu must be
// held.
func restartDiffers(e entry, st any) bool {
	return e.head(st).pending ||
		e.common().overrideChanged && (e.textLayer(SourceOverride).ok || e.restartLayer().ok)
}

// state returns the current state of v.
func (v *Var[T]) state() any { return v.loadState() }

// head returns what a Set reads of st, a *state[T], other than its value.
func (v *Var[T]) head(st any) stateHead {
	s := st.(*state[T])
	return stateHead{source: s.source, origin: s.origin, version: s.version, early: s.early, pending: s.pending != nil}
}

// observed implements Observable.
func (v *Var[T]) observed() (*Set, []int) {
	if v == nil {
		return nil, nil
	}
	return v.set, []int{v.index}
}

// text returns value, a value of src at origin, as text for the logs of
// an update, or "[redacted]" if v is secret. The panic of a marshaler of
// value (see formatText) is recovered, as the update is applied: the
// text is then a placeholder, and the error of the panic is returned for
// the caller to report.
func (v *Var[T]) text(value T, src Source, origin string) (string, error) {
	if v.secret {
		return "[redacted]", nil
	}
	var text string
	if p := catch(PanicMarshal, func() { text = formatText(value, v.isText, v.set.yamlOptions()) }); p != nil {
		return "[marshaler panicked]", newError(v.key, src, origin, p)
	}
	return text, nil
}

// overrideText returns value, a value of the var, as the text of a
// replace (see OverrideOp), with its secrets revealed (see revealedText).
// Its error is that of a marshaler of value; a marshaler's panic goes on
// to the caller.
func (v *Var[T]) overrideText(value any) (string, error) {
	t, _ := value.(T) // a nil value of an interface type T is not a T
	return revealedText(t, v.isText, v.set.yamlOptions())
}

// logChange logs c, a change of v, and returns the panic of a marshaler
// of the value (see text). A change of origin alone within the files, as
// when a value moves to another line, and a restart no longer required
// are trace records. It formats nothing for a level that the logger does
// not enable, such as Info for the default logger (see defaultHandler),
// so their marshalers do not run either. Set.mu must not be held, as the
// logger is user code.
func (v *Var[T]) logChange(l *slog.Logger, c stateChange) error {
	ctx := context.Background()
	s, prev := c.st.(*state[T]), c.prev.(*state[T])
	switch c.kind {
	case provenanceChange:
		level := slog.LevelInfo
		if s.source == SourceFile && prev.source == SourceFile {
			level = LevelTrace
		}
		if l.Enabled(ctx, level) {
			l.Log(ctx, level, "midflight: source changed", v.changeAttrs(s, "", false)...)
		}
	case restartChange:
		if !l.Enabled(ctx, slog.LevelWarn) {
			return nil
		}
		p := s.pending
		text, err := v.text(p.value, p.source, p.origin)
		l.Warn("midflight: value changed, restart required", "key", v.key, "value", text, "source", p.source, "origin", p.origin)
		return err
	case restartCleared:
		if l.Enabled(ctx, LevelTrace) {
			l.Log(ctx, LevelTrace, "midflight: restart no longer required", "key", v.key, "source", s.source, "origin", s.origin)
		}
	default:
		if !l.Enabled(ctx, slog.LevelInfo) {
			return nil
		}
		text, err := v.text(s.value, s.source, s.origin)
		l.Info("midflight: value changed", v.changeAttrs(s, text, true)...)
		return err
	}
	return nil
}

// changeAttrs returns the attributes of the log record of the change of v
// to s: its key, its value as text if withValue, its source and origin,
// and who cleared an override, if the change comes from a clear.
func (v *Var[T]) changeAttrs(s *state[T], text string, withValue bool) []any {
	attrs := []any{"key", v.key}
	if withValue {
		attrs = append(attrs, "value", text)
	}
	attrs = append(attrs, "source", s.source, "origin", s.origin)
	if s.cleared != "" {
		attrs = append(attrs, "cleared_by", s.cleared)
	}
	return attrs
}

// logHidden logs h, a value of a source of v hidden by a higher one, and
// returns the panic of a marshaler of the value (see text). Like
// logChange, it formats nothing if the logger does not enable Info.
// Set.mu must not be held.
func (v *Var[T]) logHidden(l *slog.Logger, h hiddenValue) error {
	if !l.Enabled(context.Background(), slog.LevelInfo) {
		return nil
	}
	value, _ := h.value.(T)
	text, err := v.text(value, h.src, h.origin)
	l.Info("midflight: hidden value changed", "key", v.key, "value", text, "source", h.src, "origin", h.origin,
		"hidden_by", h.by, "hidden_by_origin", h.byOrigin)
	return err
}

// appendObservers appends the observers of v to list, for the delivery
// goroutine to call (see Set.notify), which collects those of every var
// of a run with one lock of Set.mu. Set.mu must be held.
func (v *Var[T]) appendObservers(list []deliverer) []deliverer {
	for _, o := range v.obs {
		list = append(list, o)
	}
	return list
}

// equal is equalWith without WithEqual functions.
func equal[T any](a, b T) bool { return equalWith(nil, a, b) }

// equalWith reports whether two values of a var are the same. It uses the
// WithEqual functions in funcs (nil for none) wherever their types are in
// the values, and otherwise compares as reflect.DeepEqual does, except
// for:
//
//   - a time.Time, compared with its Equal method;
//   - a float64 or float32 NaN, equal to NaN, so that setting it again is
//     not a change (a NaN inside a larger value is compared as
//     reflect.DeepEqual does, which never finds it equal);
//   - two Redacted, compared by the values they hold, with these rules.
//
// It calls no other method of the values.
func equalWith[T any](funcs *valueFuncs, a, b T) bool {
	funcs = funcs.orNone()
	if len(funcs.equals) > 0 {
		if e, ok := funcs.equals[reflect.TypeFor[T]()]; ok {
			return equalBy(e, a, b)
		}
	}
	switch x := any(&a).(type) { // the type T itself, not a dynamic type in an interface T
	case *float64:
		y := *any(&b).(*float64)
		return *x == y || *x != *x && y != y
	case *float32:
		y := *any(&b).(*float32)
		return *x == y || *x != *x && y != y
	case *time.Time:
		return x.Equal(*any(&b).(*time.Time))
	}
	x := any(a) // once, for both, as each conversion of a string or a slice allocates
	if r, ok := asRedacted(x); ok {
		return r.equalTo(b, funcs)
	}
	if funcs.reachesEqual(reflect.TypeFor[T]()) {
		return deepEqualOf(funcs, a, b)
	}
	return reflect.DeepEqual(x, b)
}

// equalBy reports whether a and b are equal for e, the WithEqual function
// for T (see equalFn.compare). It takes a and b by value, as deepEqualOf
// does, so that only its calls move them to the heap.
func equalBy[T any](e equalFn, a, b T) bool {
	if e.nilable {
		x, y := reflect.ValueOf(&a).Elem(), reflect.ValueOf(&b).Elem()
		if x.IsNil() || y.IsNil() {
			return x.IsNil() && y.IsNil()
		}
	}
	return e.fn.(func(T, T) bool)(a, b)
}

// deepEqualOf is deepEqual for a and b.
func deepEqualOf[T any](funcs *valueFuncs, a, b T) bool {
	return funcs.deepEqual(reflect.ValueOf(&a).Elem(), reflect.ValueOf(&b).Elem(), true, make(map[visit]bool))
}

// equalValues is equalWith for the values a and b of type t, held in
// interfaces, for a var bound from a struct tag (see Var.typ).
func (r *valueFuncs) equalValues(t reflect.Type, a, b any) bool {
	r = r.orNone()
	if e, ok := r.equals[t]; ok && t.Kind() != reflect.Interface {
		x, y := reflect.ValueOf(a), reflect.ValueOf(b)
		if !x.IsValid() {
			x = reflect.Zero(t)
		}
		if !y.IsValid() {
			y = reflect.Zero(t)
		}
		return e.compare(x, y)
	}
	switch t {
	case float64Type:
		x, y := a.(float64), b.(float64)
		return x == y || x != x && y != y
	case float32Type:
		x, y := a.(float32), b.(float32)
		return x == y || x != x && y != y
	case timeType:
		x, _ := a.(time.Time)
		y, _ := b.(time.Time)
		return x.Equal(y)
	}
	if red, ok := asRedacted(a); ok {
		return red.equalTo(b, r)
	}
	if r.reachesEqual(t) {
		return r.deepEqual(reflect.ValueOf(a), reflect.ValueOf(b), true, make(map[visit]bool))
	}
	return reflect.DeepEqual(a, b)
}

// reachesEqual reports whether a value of type t may hold, in its
// exported structure, a value whose type has a WithEqual function in r,
// which reflect.DeepEqual would not call. It looks at t itself, the
// elements of pointers, slices, arrays and maps, the exported fields of
// structs, and the value held by a Redacted; any interface may hold such
// a value. Each type is looked at once (r.equalReach caches the answers).
func (r *valueFuncs) reachesEqual(t reflect.Type) bool {
	if len(r.equals) == 0 {
		return false
	}
	if reach, ok := r.equalReach.Load(t); ok {
		return reach.(bool)
	}
	reach := r.findEqual(t, map[reflect.Type]bool{})
	r.equalReach.Store(t, reach)
	return reach
}

// findEqual is reachesEqual without its cache. visited holds the types
// looked at.
func (r *valueFuncs) findEqual(t reflect.Type, visited map[reflect.Type]bool) bool {
	if visited[t] {
		return false
	}
	visited[t] = true
	if _, ok := r.equals[t]; ok {
		return true
	}
	if e := redactedElem(t); e != nil {
		return r.findEqual(e, visited)
	}
	switch t.Kind() {
	case reflect.Interface:
		return true
	case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
		return r.findEqual(t.Elem(), visited)
	case reflect.Struct:
		for i := range t.NumField() {
			if f := t.Field(i); f.IsExported() && r.findEqual(f.Type, visited) {
				return true
			}
		}
	}
	return false
}

// A visit is a comparison that deepEqual has started, of the pointers,
// slices or maps a and b (a <= b) of type t, so that a value that holds
// itself is compared once.
type visit struct {
	a, b uintptr
	t    reflect.Type
}

// deepEqual reports whether x and y are deeply equal, as
// reflect.DeepEqual does, and must stay in step with it. Where funcs is
// true, it compares the values of a type with a WithEqual function in r
// with that function (see equalFn.compare), and two Redacted by the
// values they hold, with the rules of equalWith. funcs is false in the
// unexported fields of structs, whose values cannot be passed to a
// function: they are compared as reflect.DeepEqual compares them.
// visited holds the comparisons started.
func (r *valueFuncs) deepEqual(x, y reflect.Value, funcs bool, visited map[visit]bool) bool {
	if !x.IsValid() || !y.IsValid() {
		return x.IsValid() == y.IsValid()
	}
	t := x.Type()
	if t != y.Type() {
		return false
	}
	if funcs {
		if e, ok := r.equals[t]; ok {
			return e.compare(x, y)
		}
		if redactedElem(t) != nil {
			red, _ := asRedacted(x.Interface())
			return red.equalTo(y.Interface(), r)
		}
	}
	switch x.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Map:
		if x.IsNil() || y.IsNil() {
			return x.IsNil() == y.IsNil()
		}
		if x.Kind() != reflect.Pointer && x.Len() != y.Len() {
			return false
		}
		a, b := x.Pointer(), y.Pointer()
		if a == b {
			return true
		}
		if a > b {
			a, b = b, a
		}
		if visited[visit{a, b, t}] {
			return true
		}
		visited[visit{a, b, t}] = true
	}
	switch x.Kind() {
	case reflect.Array, reflect.Slice:
		for i := range x.Len() {
			if !r.deepEqual(x.Index(i), y.Index(i), funcs, visited) {
				return false
			}
		}
		return true
	case reflect.Interface:
		if x.IsNil() || y.IsNil() {
			return x.IsNil() == y.IsNil()
		}
		return r.deepEqual(x.Elem(), y.Elem(), funcs, visited)
	case reflect.Pointer:
		return r.deepEqual(x.Elem(), y.Elem(), funcs, visited)
	case reflect.Struct:
		for i := range x.NumField() {
			if !r.deepEqual(x.Field(i), y.Field(i), funcs && t.Field(i).IsExported(), visited) {
				return false
			}
		}
		return true
	case reflect.Map:
		for it := x.MapRange(); it.Next(); {
			v := y.MapIndex(it.Key())
			if !v.IsValid() || !r.deepEqual(it.Value(), v, funcs, visited) {
				return false
			}
		}
		return true
	case reflect.Func:
		return x.IsNil() && y.IsNil()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return x.Int() == y.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return x.Uint() == y.Uint()
	case reflect.Float32, reflect.Float64:
		return x.Float() == y.Float()
	case reflect.Complex64, reflect.Complex128:
		return x.Complex() == y.Complex()
	case reflect.Bool:
		return x.Bool() == y.Bool()
	case reflect.String:
		return x.String() == y.String()
	case reflect.Chan, reflect.UnsafePointer:
		return x.Pointer() == y.Pointer()
	}
	return false
}

var (
	float64Type = reflect.TypeFor[float64]()
	float32Type = reflect.TypeFor[float32]()
	timeType    = reflect.TypeFor[time.Time]()
)
