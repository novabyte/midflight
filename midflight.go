// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"iter"
	"log/slog"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/novabyte/midflight/internal/yaml"
	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// A Source is where the value of a var comes from. The value of a var comes
// from the highest source that provides one, and SourceDefault always does
// (see "Sources and precedence" in the package docs). The zero Source is
// none, used by an error that comes from no single source, such as a failed
// Set check (see [Error]).
type Source uint8

const (
	SourceDefault  Source = iota + 1 // the default value given to Set.Define
	SourceFile                       // a YAML file (see WithFiles)
	SourceEnv                        // an environment variable (see WithEnvPrefix and EnvVar)
	SourceFlag                       // a command-line flag (see WithFlags)
	SourceOverride                   // a runtime override, until it is cleared

	numSources = int(SourceOverride) // the number of sources, from SourceDefault
)

var sourceNames = [numSources + 1]string{"none", "default", "file", "env", "flag", "override"}

// String returns the lower-case name of the source, such as "env", or
// "none" for the zero Source.
func (src Source) String() string {
	if int(src) < len(sourceNames) {
		return sourceNames[src]
	}
	return fmt.Sprintf("Source(%d)", uint8(src))
}

// MarshalText implements [encoding.TextMarshaler]. It returns the name
// that String returns.
func (src Source) MarshalText() ([]byte, error) { return []byte(src.String()), nil }

// A Set holds the vars of a program and the sources they are read from.
// Create one with [New].
//
// A Set is safe for concurrent use. It must not be copied after first use.
type Set struct {
	options // set by New, never changed

	// readMu serializes the reads of the sources: Init and Reload hold it
	// while they read and decode the files and the environment, with no
	// other lock, and until their values are applied, so that the reads
	// apply in the order they were made and a read never applies over a
	// newer one. Overrides, flags and Set.Update never take it, so they
	// never wait for a file. It is taken before updateMu, only through
	// reading, which turns a read made by code that an update or a read
	// runs into ErrReentrant, and whose wait stops when the context of the
	// read is done (see updateLock).
	readMu updateLock

	// updateMu serializes the updates: the application of the values that
	// Init and Reload read (see Set.reload), and every other change (see
	// apply). It is taken after readMu and before mu, and held while Set
	// checks and Equal functions run, never while a file is read. The
	// layers and states of the vars and status.loaded are written with
	// both updateMu and mu held, so either is enough to read them. It is
	// taken only through updating, which turns an update made by the code
	// it runs into ErrReentrant, and whose wait stops when the update's
	// context is done (see updateLock).
	updateMu updateLock

	// mu guards the fields below, and the layers and observers of the
	// vars. It is held only for short steps, never while user code runs
	// (checks, unmarshalers, Equal and Clone functions, observers, the
	// logger).
	mu        sync.Mutex
	entries   []entry             // in definition order; fixed once loaded
	keys      map[string]entry    // by key
	envs      map[string]envOwner // the environment variables read, by name
	root      node                // fixed once loaded
	files     []fileState         // read by Init and Reload, fixed when Init is called; written with readMu held too (see reload)
	loaded    bool                // Init has been called; written with readMu held too, or once Init stops waiting for it
	checks    []*setCheck         // of Set.Check and Group.Check; fixed once loaded
	secrets   bool                // a var is secret; fixed once loaded
	aliases   bool                // a var has old keys (see Alias); fixed once loaded
	sections  map[string]string   // the usage of the sections of Bind, by key, for the help
	flagFiles []string            // given with the files flag (see WithFilesFlag)
	// aliasFlags are the uses of the flags of old keys (see Alias), set
	// before the first successful read.
	aliasFlags []aliasUse

	// overrides counts the overrides and clears applied, and the flags and
	// overrides staged before the first read (see apply). When the Set
	// checks refuse a read of the files, reload sets checkRefused and
	// records overrides in refusedAt, so that Watch reads the files again
	// once an override may have changed the outcome. All three are
	// written with mu held, and overrides and refusedAt with updateMu too;
	// a read whose files are invalid clears checkRefused with readMu and
	// mu held (see reload).
	overrides    uint64
	refusedAt    uint64
	checkRefused bool

	observers     []*setObserver  // of Set.Observe, copied on write
	overrideHooks []*overrideHook // of Set.OnOverride, copied on write
	status        sourceStatus    // see Set.Status

	// snap holds the current values for Snapshot, never nil. New stores an
	// empty one, Define one with the new var (see addState), and each
	// update that changes states its own (see apply). It is stored with mu
	// held and read with no lock.
	snap atomic.Pointer[Snapshot]

	// log holds the logger of SetLogger, or of WithLogger until then; nil
	// for the default (see logger). It is stored and loaded with no lock,
	// so that the logger can be swapped while updates are applied and
	// delivered.
	log atomic.Pointer[slog.Logger]

	// checking holds, while a Set check of s runs, what the check reads
	// (see checkReads), and is nil otherwise. runChecks stores it with
	// updateMu held; Var.Load and Group.Load read it with no lock, so that
	// a Load by the check fails it, at the cost of one atomic load when no
	// check runs.
	checking atomic.Pointer[checkReads]

	// The notifications of the updates (see enqueue), delivered in update
	// order by one goroutine at a time (see drain) and folded past a limit
	// (see fold). queueMu guards the fields below. queueMu is a leaf: no
	// other lock is taken while it is held.
	queueMu   sync.Mutex
	queue     []notification // from head on, oldest first
	head      int
	fold      *fold         // the fold that ends the queue, nil if none (see enqueue)
	folding   bool          // notifications are folded until delivery catches up (see drain)
	draining  bool          // a goroutine runs drain
	enqueued  uint64        // updates enqueued
	delivered uint64        // updates delivered, folded ones included
	progress  chan struct{} // closed on each delivery; nil unless a goroutine waits (see await)
	startErrs []error       // the observer panics of the first successful read's notification
	startLeft bool          // awaitStartup stopped waiting for that notification, whose panics drain then logs
	reporting bool          // a goroutine runs reportQueue
	reported  int           // the depth last reported to MetricsHooks.QueueDepth
	folded    int           // updates folded, not yet reported to MetricsHooks.Folded
	warnFold  bool          // folding started, and its warning is not yet logged
	// run and calls are the notifications being delivered and the
	// observers to call, reused by drain.
	run   []notification
	calls []deliverer

	optsOnce sync.Once
	opts     yaml.Options
}

// options is the configuration of a Set, set by the Options of New.
type options struct {
	envPrefix    string
	flags        *flag.FlagSet
	unknown      UnknownKeys  // 0 for RejectUnknownKeysOnReload
	withLog      *slog.Logger // of WithLogger, which New stores in Set.log
	naming       KeyNaming    // 0 for SnakeCase
	metrics      MetricsHooks
	maxFileSize  int64  // 0 for defaultMaxFileSize, negative for no limit
	defaultFiles []File // see WithFiles and WithOptionalFiles
	filesFlag    string // see WithFilesFlag
	filesEnv     string // the environment variable of filesFlag, set by New
	// lookupEnv reads the environment (see WithLookupEnv); nil for
	// os.LookupEnv.
	lookupEnv func(key string) (string, bool)
	fsys      fs.FS // the file system of the files (see WithFS); nil for the operating system's
	// hooks are the hooks of the package tests, nil otherwise.
	hooks *testHooks
	// funcs holds the functions of WithClone and WithEqual, nil for none
	// (see valueFuncs).
	funcs *valueFuncs
}

// testHooks are the hooks that only the package tests set, with Options of
// their own, so that the Set of a program carries one nil pointer for them.
type testHooks struct {
	// beforeUpdate, if not nil, is called by Set.set after the refusals
	// made before parsing and before it takes updateMu, so a test can run
	// an Init in between.
	beforeUpdate func()
	// afterRead, if not nil, is called by Set.reload once it has read the
	// sources, before it takes updateMu, with readMu held, so a test can
	// try to make a newer read apply first.
	afterRead func()
	// logDest, if not nil, replaces the handler of slog.Default for a Set
	// without a logger (see defaultHandler), so that parallel tests can
	// check those records without slog.SetDefault. New makes logDefault,
	// the logger that writes to it, once.
	logDest    slog.Handler
	logDefault *slog.Logger
	// maxQueue, if not 0, replaces maxQueue (see Set.enqueue), so that a
	// test folds a few updates.
	maxQueue int
}

// ownFuncs returns the valueFuncs of o, made if o has none, for WithClone
// and WithEqual to add their functions to.
func (o *options) ownFuncs() *valueFuncs {
	if o.funcs == nil {
		o.funcs = &valueFuncs{clones: make(map[reflect.Type]cloneFn), equals: make(map[reflect.Type]equalFn)}
	}
	return o.funcs
}

// getenv returns the value of the environment variable key and whether it
// is set, read through the function of WithLookupEnv or os.LookupEnv.
func (o *options) getenv(key string) (string, bool) {
	if o.lookupEnv != nil {
		return o.lookupEnv(key)
	}
	return os.LookupEnv(key)
}

// defaultMaxFileSize is the size limit of files without WithMaxFileSize.
const defaultMaxFileSize = 4 << 20

// fileLimit returns the size limit of the files of s, or 0 for none.
func (s *Set) fileLimit() int64 {
	switch {
	case s.maxFileSize == 0:
		return defaultMaxFileSize
	case s.maxFileSize < 0:
		return 0
	}
	return s.maxFileSize
}

// aliasFactor is how many times the file size limit the text that YAML
// aliases expand to may reach (see yamltext.WithAliasLimit).
const aliasFactor = 4

// New returns a Set configured by opts. Without options, the Set reads
// only the defaults of its vars. The options name its sources: the files
// ([WithFiles], [WithOptionalFiles] and [WithFilesFlag]), the environment
// ([WithEnvPrefix]) and the flags ([WithFlags]). The package docs show the
// order in which a program defines vars, parses flags, calls Init and runs
// updaters.
//
// New panics if given the zero Option.
func New(opts ...Option) *Set {
	s := &Set{readMu: newUpdateLock(), updateMu: newUpdateLock()}
	s.snap.Store(&Snapshot{set: s})
	for _, opt := range opts {
		if opt.apply == nil {
			panic("midflight: New called with the zero Option")
		}
		opt.apply(&s.options)
	}
	s.log.Store(s.withLog)
	if s.hooks != nil && s.hooks.logDest != nil {
		s.hooks.logDefault = slog.New(defaultHandler{dest: s.hooks.logDest})
	}
	if name := s.filesFlag; name != "" {
		usage := filesFlagUsage(s.defaultFiles)
		var notes []string
		if s.envPrefix != "" {
			s.filesEnv = envName(s.envPrefix, name)
			s.envs = map[string]envOwner{s.filesEnv: {key: name, files: true}}
			notes = append(notes, "$"+s.filesEnv+": files separated as in PATH")
		}
		if len(s.defaultFiles) > 0 {
			notes = append(notes, "default "+defaultFilesText(s.defaultFiles))
		}
		if len(notes) > 0 {
			usage += " (" + strings.Join(notes, "; ") + ")"
		}
		if s.flags != nil {
			s.flags.Func(name, usage, func(path string) error {
				s.mu.Lock()
				defer s.mu.Unlock()
				if s.loaded {
					return newErrorMsg("", SourceFlag, "-"+name, errFilesFlag, "midflight: -"+name+": "+errFilesFlag.Error())
				}
				s.flagFiles = append(s.flagFiles, path)
				return nil
			})
		}
	}
	return s
}

// An Option configures a Set in [New]. The With functions, such as
// [WithFiles], return them. New panics if given the zero Option.
type Option struct {
	apply func(*options) // sets the option in the options of a Set
}

// WithEnvPrefix returns an Option that reads the vars from environment
// variables named with prefix (see "Sources and precedence" in the package
// docs): with prefix "MYAPP", the var "server.port" is read from
// MYAPP_SERVER_PORT. An empty prefix reads none. Init reads the
// environment once.
//
// Init lists the variables with the prefix that no var reads, by name
// only, in [Status].UnknownEnv, and logs each at Warn. The list skips the
// variables that Kubernetes sets for a service named like the prefix
// (MYAPP_SERVICE_HOST, MYAPP_PORT=tcp://..., and so on). It is empty with
// [IgnoreUnknownKeys] and with [WithLookupEnv].
//
// WithEnvPrefix panics if prefix is not empty and is not made of ASCII
// letters, digits and underscores, not starting with a digit.
func WithEnvPrefix(prefix string) Option {
	if prefix != "" && !validEnvName(prefix) {
		panic(fmt.Sprintf("midflight: invalid environment variable prefix %q", prefix))
	}
	return Option{func(o *options) { o.envPrefix = prefix }}
}

// WithLookupEnv returns an Option that makes the Set read every
// environment variable through lookup, which works as [os.LookupEnv]: the
// variables of the vars, the NAME_FILE variables of [EnvFile] and the
// variable of [WithFilesFlag]. Tests can then give each Set its own
// environment and run in parallel, which t.Setenv does not allow:
//
//	env := map[string]string{"MYAPP_SERVER_PORT": "9090"}
//	cfg := midflight.New(midflight.WithEnvPrefix("MYAPP"),
//		midflight.WithLookupEnv(func(key string) (string, bool) { v, ok := env[key]; return v, ok }))
//
// A function cannot list its variables, so [Status].UnknownEnv stays
// empty. A nil lookup reads the environment of the process. lookup must be
// safe for concurrent use, as [Set.Files] may call it while Init does. A
// panic in lookup is not recovered.
func WithLookupEnv(lookup func(key string) (string, bool)) Option {
	return Option{func(o *options) { o.lookupEnv = lookup }}
}

// WithFlags returns an Option that adds to flags one flag per var, named
// after its key (as in -server.port=8080). Only the flags set on the
// command line provide a value, read as text (see "Sources and precedence"
// in the package docs). Define the vars before flags is parsed, and parse
// flags before Init.
//
// The flag of a list (a slice other than []byte) may be repeated. Each
// occurrence adds one item, commas included, or the items of a YAML list
// such as [a, b]; an occurrence that is null adds none, and the flag sets
// nothing if every occurrence is null. The flag of any other var takes
// its last occurrence, which sets nothing if null. The flag of a bool may
// be given without a value, as -debug.
//
// A flag is checked as flags is parsed, and its error returned to the flag
// package, but Init applies its value (see "Before Init"). Until then, its
// String and Get methods return the value it was given, or the zero value
// for a secret var. Setting a flag after Init returns an error.
func WithFlags(flags *flag.FlagSet) Option { return Option{func(o *options) { o.flags = flags }} }

// WithLogger returns an Option that sends the records of the Set to l, at
// every level its handler enables (see "Status, metrics and logs" in the
// package docs):
//   - Info: a summary of each Init and of each reload by [Signal], and each
//     change after Init;
//   - Warn and Error: values pending a restart, unknown environment
//     variables and keys, uses of old keys, problems of updaters, and
//     panics recovered after Init;
//   - [LevelTrace]: the reads of the sources, the updates and the updaters.
//
// Without WithLogger, or with a nil l, the Set sends its Warn and Error
// records to the [slog.Default] of the time. To silence it, give it a
// logger that discards its records; [Set.Status] and [MetricsHooks] still
// show its problems:
//
//	cfg := midflight.New(midflight.WithLogger(slog.New(slog.DiscardHandler)))
//
// [Set.SetLogger] replaces l later, such as with a logger that the program
// builds from its configuration once Init has read it.
//
// Some trace records are written under the update lock, so a slow handler
// at LevelTrace delays updates, and a change of values that the handler
// makes for such a record fails with [ErrReentrant]. The delivery
// goroutine writes the records of value changes, so they may come after
// other records of the goroutine that made the update. A panic in the
// handler is not recovered, as in log/slog.
func WithLogger(l *slog.Logger) Option { return Option{func(o *options) { o.withLog = l }} }

// WithKeyNaming returns an Option that sets how the YAML key of a struct
// field is derived from its Go name when its yaml tag gives no name, for
// the fields of a [Group] and of struct values. The default is
// [SnakeCase].
//
// The Go name is split into words before an upper-case letter that
// follows a lower-case letter or a digit, and before the last upper-case
// letter of a run followed by a lower-case letter. A lower-case "s" right
// after an upper-case run, at the end of the name or before an upper-case
// letter or an underscore, stays with the run as a plural. Underscores
// separate words and are dropped:
//
//	Go name     SnakeCase   KebabCase   LowerCamelCase  LowerCase  GoName
//	MaxConns    max_conns   max-conns   maxConns        maxconns   MaxConns
//	HTTPPort    http_port   http-port   httpPort        httpport   HTTPPort
//	UserIDs     user_ids    user-ids    userIds         userids    UserIDs
//	Port8080    port8080    port8080    port8080        port8080   Port8080
//	TLS_Cert    tls_cert    tls-cert    tlsCert         tlscert    TLS_Cert
//
// WithKeyNaming panics if n is not one of the KeyNaming constants.
func WithKeyNaming(n KeyNaming) Option {
	if n < SnakeCase || int(n) >= len(keyNamings) {
		panic("midflight: invalid key naming " + n.String())
	}
	return Option{func(o *options) { o.naming = n }}
}

// A KeyNaming is how the YAML key of a struct field is derived from its Go
// name (see [WithKeyNaming]). Values never change meaning; new ones may be
// added.
type KeyNaming int

// The key namings, with the key each derives from the Go name MaxConns.
const (
	// SnakeCase is lower-case words separated by underscores: max_conns.
	// It is the default.
	SnakeCase KeyNaming = iota + 1
	// KebabCase is lower-case words separated by dashes: max-conns.
	KebabCase
	// LowerCamelCase is words joined, all but the first capitalized:
	// maxConns.
	LowerCamelCase
	// LowerCase is lower-case words joined: maxconns.
	LowerCase
	// GoName is the Go name as it is: MaxConns.
	GoName
)

// keyNamings holds the name of each KeyNaming, for String, and the
// naming of the YAML layer it stands for, indexed by KeyNaming.
var keyNamings = [...]struct {
	name   string
	naming yaml.Naming
}{
	SnakeCase:      {"snake_case", yaml.SnakeCase},
	KebabCase:      {"kebab_case", yaml.KebabCase},
	LowerCamelCase: {"lower_camel_case", yaml.LowerCamelCase},
	LowerCase:      {"lower_case", yaml.LowerCase},
	GoName:         {"go_name", yaml.GoName},
}

// String returns the lower-case name of the key naming, such as
// "snake_case".
func (n KeyNaming) String() string {
	if n >= SnakeCase && int(n) < len(keyNamings) {
		return keyNamings[n].name
	}
	return fmt.Sprintf("KeyNaming(%d)", int(n))
}

// MarshalText implements [encoding.TextMarshaler]. It returns the name
// that String returns.
func (n KeyNaming) MarshalText() ([]byte, error) { return []byte(n.String()), nil }

// keyNaming returns the YAML naming of the options: that of WithKeyNaming,
// or SnakeCase.
func (o *options) keyNaming() yaml.Naming {
	if o.naming == 0 {
		return keyNamings[SnakeCase].naming
	}
	return keyNamings[o.naming].naming
}

// WithUnknownKeys returns an Option that sets the policy for the unknown
// keys of the files: mapping keys that are neither the key of a var nor a
// prefix of one, and unknown fields of struct values (see "Files" in the
// package docs). The default is [RejectUnknownKeysOnReload]. Given more
// than once, the last one applies.
//
// An unknown key is the same as one of an earlier read if it is the same
// key, or the same struct field, in the same file, as listed in
// [Status].UnknownKeys. A field in the value of a secret var is known by
// the var only, so a reload accepts any unknown field of a secret var that
// had one. A read that fails changes nothing.
//
// Even when unknown keys are warnings, a key that is not a string, a
// collection used as a key and YAML syntax errors are errors. With every
// policy but IgnoreUnknownKeys, so are the unknown fields in the text of a
// struct var from an environment variable, a flag or an override.
//
// WithUnknownKeys panics if u is not one of the UnknownKeys constants.
func WithUnknownKeys(u UnknownKeys) Option {
	if u < RejectUnknownKeysOnReload || int(u) >= len(unknownKeysNames) {
		panic("midflight: invalid unknown key policy " + u.String())
	}
	return Option{func(o *options) { o.unknown = u }}
}

// An UnknownKeys tells what a Set does with the unknown keys of its files
// (see [WithUnknownKeys]). Values never change meaning; new ones may be
// added.
type UnknownKeys int

// The policies for unknown keys.
const (
	// RejectUnknownKeysOnReload, the default, makes unknown keys warnings
	// at startup (the first read that succeeds), so an older binary that
	// restarts on newer files starts. A later read accepts the unknown keys
	// that the last successful read had, which stay listed in
	// Status.UnknownKeys and are not logged again. It fails on any other,
	// so a misspelt key added to an edited file is not missed.
	RejectUnknownKeysOnReload UnknownKeys = iota + 1
	// RejectUnknownKeys makes unknown keys errors, at Init too. An older
	// binary that restarts then fails on a key that only a newer one reads,
	// so deploy the binary before the files.
	RejectUnknownKeys
	// WarnUnknownKeys makes unknown keys warnings, always. Each read that
	// succeeds lists them in Status.UnknownKeys, and logs at Warn each key
	// that the previous successful read did not list, with its position
	// and the message of the error it would have been. It suits files that
	// may still hold keys the program no longer reads.
	WarnUnknownKeys
	// IgnoreUnknownKeys ignores unknown keys silently, and unknown
	// environment variables too, as suits a Set that reads a few of the
	// settings of a program.
	IgnoreUnknownKeys
)

// unknownKeysNames holds the name of each UnknownKeys, for String.
var unknownKeysNames = [...]string{
	RejectUnknownKeysOnReload: "reject-on-reload",
	RejectUnknownKeys:         "reject",
	WarnUnknownKeys:           "warn",
	IgnoreUnknownKeys:         "ignore",
}

// String returns the lower-case name of the policy, such as "warn".
func (u UnknownKeys) String() string {
	if u >= RejectUnknownKeysOnReload && int(u) < len(unknownKeysNames) {
		return unknownKeysNames[u]
	}
	return fmt.Sprintf("UnknownKeys(%d)", int(u))
}

// MarshalText implements [encoding.TextMarshaler]. It returns the name
// that String returns.
func (u UnknownKeys) MarshalText() ([]byte, error) { return []byte(u.String()), nil }

// unknownKeys returns the unknown keys policy of the Set.
func (o *options) unknownKeys() UnknownKeys {
	if o.unknown == 0 {
		return RejectUnknownKeysOnReload
	}
	return o.unknown
}

// unknownRead returns how a read of the files treats their unknown keys.
// WarnUnknownKeys and RejectUnknownKeysOnReload list and warn about them.
// RejectUnknownKeysOnReload also records the identity of each and, unless
// first (the first successful read, see Set.reload), refuses those not in
// known, the identities recorded by the last successful read (see
// sourceStatus.seenUnknown).
func (o *options) unknownRead(first bool, known []string) unknownRead {
	switch o.unknownKeys() {
	case WarnUnknownKeys:
		return unknownRead{warn: true}
	case RejectUnknownKeysOnReload:
		return unknownRead{warn: true, track: true, refuse: !first, known: known}
	}
	return unknownRead{}
}

// An unknownRead tells how a read of the files treats their unknown keys
// (see options.unknownRead).
type unknownRead struct {
	warn   bool     // list them and warn about them (in fileReport.unknown)
	track  bool     // record the identity of each (in unknownKeys.seen)
	refuse bool     // fail on those whose identity is not in known
	known  []string // sorted
}

// WithMaxFileSize returns an Option that limits the size of the files that
// Init and Reload read to n bytes; a larger file is an error. The default
// limit, also for n == 0, is 4 MiB; n < 0 removes it. A pipe or a device
// that Init reads (see "Files" in the package docs) is checked as it is
// read; without a limit, its read stops when the context of Init is done.
func WithMaxFileSize(n int64) Option { return Option{func(o *options) { o.maxFileSize = n }} }

// WithClone returns an Option that makes the Set copy values of type T
// with fn, wherever they are in the value of a var: the value itself, a
// struct field, an element of a slice, array or map, and what a pointer
// points to or an interface holds. Use it for a type that keeps its state
// in unexported fields (see "Reading values" in the package docs):
//
//	cfg := midflight.New(midflight.WithClone(func(c *tls.Config) *tls.Config { return c.Clone() }))
//
// fn returns a copy that shares nothing a reader could change (what it
// shares is up to fn), and must not change its argument. It is not called
// for a nil pointer, slice, map or interface, nor for values inside
// unexported fields, which are copied as they are.
//
// fn is called with no lock of the Set held: by reads, on the goroutine of
// the caller, so it must be safe for concurrent use, by updates, under the
// update lock, and by reloads as they read the files, before they take it
// (see [ErrReentrant]). A read, [Set.Define] and
// [Set.Bind] pass its panics on; an update recovers them as a [PanicError]
// of kind [PanicClone].
//
// Given twice for the same T, the last function given to New is used.
// WithClone panics if fn is nil.
func WithClone[T any](fn func(T) T) Option {
	if fn == nil {
		panic("midflight: WithClone called with a nil function")
	}
	t := reflect.TypeFor[T]()
	c := cloneFn{fn: fn, call: func(v reflect.Value, _ map[uintptr]reflect.Value) reflect.Value {
		c := fn(v.Interface().(T))
		return reflect.ValueOf(&c).Elem()
	}}
	return Option{func(o *options) { o.ownFuncs().clones[t] = c }}
}

// WithEqual returns an Option that makes the Set compare values of type T
// with fn in place of [reflect.DeepEqual], wherever they are in the value of
// a var, as for [WithClone] (see "Reading values" in the package docs). An
// update that gives a var an equal value does not change it, so its
// observers are not called. fn must not change a or b. It is not called if
// either is a nil pointer, slice, map or interface (two nils are equal),
// nor for values inside unexported fields.
//
// fn is called only by updates, with the update lock of the Set held and
// no other (see [ErrReentrant]). A panic in fn fails the update with a
// [PanicError] of kind [PanicEqual]. Given twice for the same T, the last
// function given to New is used. WithEqual panics if fn is nil.
func WithEqual[T any](fn func(a, b T) bool) Option {
	if fn == nil {
		panic("midflight: WithEqual called with a nil function")
	}
	t := reflect.TypeFor[T]()
	e := equalFn{fn: fn, nilable: canBeNil(t), call: func(a, b reflect.Value) bool {
		return fn(a.Interface().(T), b.Interface().(T))
	}}
	return Option{func(o *options) { o.ownFuncs().equals[t] = e }}
}

// ErrUnknownKey is wrapped by the error of a key that no var has: given to
// [Tx.Patch], [Tx.ClearOverride] or [Tx.Apply], or found in a file by a
// read that rejects unknown keys (see [WithUnknownKeys]).
var ErrUnknownKey = errors.New("unknown key")

// entry is the part of a *Var[T] that depends on T, through which a Set
// reads the sources of the var, updates it and reports its values. The
// rest of a var is its base (see common), which the Set uses directly,
// with plain functions where it needs no value (such as refusal, unset
// and restartDiffers). States are *state[T] values, held as any, of which
// head gives what does not depend on T.
//
// The methods come in groups:
//
//   - Reading values: decode reads one from a file, parseOnto from text
//     onto the value of the sources below, readOverride an override that
//     apply reads or checks itself (see overrideValue), and validate
//     checks one. They run unmarshalers, checks and Clone functions, so
//     Set.mu must not be held.
//   - Layers: textLayer and restartLayer give a layer without its value,
//     overrideLayer the override layer with its value. Set.mu or
//     Set.updateMu must be held.
//   - Updates: resolve calls Equal functions, so Set.updateMu must be
//     held, and Set.mu not. commit (which only stages the layers before
//     the first successful read) and settle need both held, sourcesState
//     either.
//   - States: state, head, info (which copies and formats the value with
//     the program's marshalers), readBefore (see Var.readEarly) and help
//     (the default, for Set.PrintDefaults) need no lock.
//   - Delivery: logChange and logHidden, used by the delivery goroutine,
//     appendObservers (Set.mu must be held), and overrideText, which
//     encodes the operations of Set.OnOverride and Set.Overrides.
type entry interface {
	common() *base

	decode(dec *yamltext.Decoder, below staged) (any, error)
	parseOnto(texts []string, below staged) (any, error)
	readOverride(st staged, whole, read bool) (any, error)
	validate(v any) error

	textLayer(src Source) staged
	restartLayer() staged
	overrideLayer() staged

	resolve(updates []layerUpdate, frozen bool) (st any, kind changeKind, hidden []hiddenValue)
	commit(updates []layerUpdate, st any)
	sourcesState(updates []layerUpdate) (st any)
	settle() bool

	state() any
	head(st any) stateHead
	info(st any) Info
	readBefore() *atomic.Bool
	help() (typ, def, hint string)

	logChange(l *slog.Logger, c stateChange) error
	logHidden(l *slog.Logger, h hiddenValue) error
	appendObservers(list []deliverer) []deliverer
	overrideText(value any) (string, error)
}

// staged is a value read from a source, not yet applied. For a var that
// merges, texts holds the text of its environment variable, flag (one per
// occurrence) or Tx.Patch, read again when the sources below change (see
// Set.derive).
type staged struct {
	ok     bool // the source provides a value
	value  any
	origin string
	texts  []string
}

// A changeKind tells what an update changes in the state of a var.
type changeKind uint8

const (
	noChange         changeKind = iota
	provenanceChange            // the source or origin, not the value
	valueChange
	restartChange  // the value pending for a restart-only var (see Dynamic)
	restartCleared // the sources of a restart-only var give its value again
)

// A stateChange is a new state of a var, stored by commit: st and prev are
// the new and the previous *state[T]. hidden holds the changed values of
// the sources below that of st.
type stateChange struct {
	e        entry
	st, prev any
	kind     changeKind
	hidden   []hiddenValue
}

// A hiddenValue is a new value of source src of a var, hidden by the
// value of source by, from origin byOrigin.
type hiddenValue struct {
	src      Source
	value    any
	origin   string
	by       Source
	byOrigin string
}

// A layerUpdate is a new staged value of one source of a var. It may be:
//   - derived: the layer of the environment, a flag or a text override,
//     read again from its text onto a new value of the sources below (see
//     Set.derive). It is never refused, never logged as a hidden value and
//     never reported to Set.OnOverride.
//   - start: derived too, the override layer that a restart gives the var
//     once it is no longer the current one (see Var.startOverride). It
//     changes no running value.
//   - given: a change recorded by a Tx (see Set.Update), whose value apply
//     checks, or reads from its text, itself (see readOverrides).
//     Var.Override checks its own before it takes Set.updateMu.
//   - whole: a given change whose text is the whole value, read onto no
//     value below (a replace of Tx.Apply, see OverrideOp).
type layerUpdate struct {
	e       entry
	src     Source
	st      staged
	derived bool
	start   bool
	given   bool
	whole   bool
}

// A resolvedUpdate is the new state of a var that resolve returned, with
// the layer changes of the update that gave it.
type resolvedUpdate struct {
	stateChange
	updates []layerUpdate
}

// Define adds a var with the given key, default value and usage string to
// s and returns it. The var is restart-only unless given [Dynamic] (see
// "Restart-only and dynamic vars" in the package docs).
//
// A key is a sequence of names separated by dots, such as "server.port",
// each made of ASCII letters, digits, underscores and dashes, and not
// starting with a dash. The names are nested mapping keys in the files, so a key cannot be
// a prefix of another.
//
// T may be any type that package yaml can unmarshal. "Sources and
// precedence" in the package docs tells how text is read as a T, and how
// the sources of a struct or map var merge.
//
// Define panics, before changing anything, if:
//   - the key is invalid, or conflicts with the key, the environment
//     variable or the flag of another var or of the files flag;
//   - T cannot be read from YAML (a channel, function or complex number);
//   - T holds a type with a Clone method and unexported fields that is not
//     given to [WithClone];
//   - the default fails a check and the var is not [Required];
//   - an option is the zero [VarOption] or does not apply to T, such as a
//     check of another type, or Positive, NonNegative or NotEmpty on a kind
//     they do not check;
//   - [EnvVar] is given twice;
//   - Init has been called or the flags parsed.
//
// The panics of misuse show the code to write.
func (s *Set) Define[T any](key string, def T, usage string, opts ...VarOption) *Var[T] {
	o, msg := resolveOptions[T](opts)
	if msg != "" {
		panic(fmt.Sprintf("midflight: Define(%q): %s", key, msg))
	}
	return s.define(key, def, usage, o, nil)
}

// define is Define with the options resolved. typ is nil, except for the
// var of a field that Set.Bind binds from its struct tag, a Var[any]
// whose values are of type typ (see Var.typ).
func (s *Set) define[T any](key string, def T, usage string, o varOptions[T], typ reflect.Type) *Var[T] {
	f, d := s.newVar(key, def, usage, o, typ)
	s.register(fmt.Sprintf("Define(%q)", key), nil, d)
	return f
}

// newVar returns the var that define adds to s and its definition for
// register, without changing s. It panics if the key is invalid, if the
// type cannot be read from YAML or is a clone hazard (see Set.checkClone),
// or if the default fails a check and the var is not Required. s.mu must
// not be held, as the checks are user code.
func (s *Set) newVar[T any](key string, def T, usage string, o varOptions[T], typ reflect.Type) (*Var[T], definition) {
	if err := validKey(key); err != nil {
		panic(err.Error())
	}
	t := reflect.TypeFor[T]()
	if typ != nil {
		t = typ
	}
	if err := supported(t); err != nil {
		panic(fmt.Sprintf("midflight: Define(%q): %v", key, err))
	}
	s.checkClone(fmt.Sprintf("Define(%q)", key), t)
	pt := plainType(t)  // a Redacted is read as the value it holds
	redacted := pt != t // and is secret (see Redacted)
	pairs, checks := pt == keyValuesType, o.checks
	if pairs { // its keys must be valid for its text to read back (see KeyValues)
		checks = append([]func(T) error{pairsCheck[T]}, checks...)
	}
	clone := cloneFunc[T](s.funcs)
	if typ != nil && typ.Kind() != reflect.Interface { // T is any: copy the typ it holds
		clone, _ = any(typedClone(s.funcs, typ)).(func(T) T)
	}
	f := &Var[T]{key: key, usage: usage, env: o.env, secret: o.secret || redacted, dynamic: o.dynamic, envFile: o.envFile, isText: isTextType(t),
		commas: isSimpleList(pt), repeat: repeats(pt) || pairs, merge: merges(t), pairs: pairs, boolean: isBoolType(t), typ: typ, set: s, checks: checks,
		clone: clone, mustSet: o.mustSet}
	def = f.copy(def)
	f.def = def
	if !f.mustSet { // the default of a Required var is never its value after Init (see Required)
		if err := f.check(def); err != nil {
			panic(fmt.Sprintf("midflight: invalid default value for %s: %v", key, err))
		}
	}
	*f.layers.at(SourceDefault) = layer[T]{ok: true, value: def}
	f.storeState(&state[T]{value: def, source: SourceDefault, version: 1, early: true})

	if f.env == "" && s.envPrefix != "" {
		f.env = envName(s.envPrefix, key)
	}
	f.aliases = s.aliasKeys(key, o.env, o.aliases)
	if hint := syntaxHintFor(t, s.flags != nil); hint != "" {
		usage += " (" + hint + ")"
	}
	switch {
	case f.envFile:
		usage += " ($" + f.env + ", or the file named by $" + f.env + "_FILE)"
	case f.env != "":
		usage += " ($" + f.env + ")"
	}
	d := definition{e: f}
	if s.flags != nil {
		d.flags = func() {
			shared := new(flagState)
			s.flags.Var(&flagValue[T]{f: f, flagState: shared}, key, usage)
			for _, a := range f.aliases {
				s.flags.Var(&flagValue[T]{f: f, alias: a.key, flagState: shared}, a.key, "deprecated: use -"+key)
			}
		}
	}
	return f, d
}

// A definition is a var made by newVar, checked but not yet added to its
// Set by register. flags defines the flags of its key and old keys on the
// FlagSet of the Set; it is nil if the Set has none.
type definition struct {
	e     entry
	flags func()
}

// register adds the vars of defs to s, in order, all or none, with the
// sections of a Bind for the help (see Set.PrintDefaults): it checks
// everything before it changes anything, so a recovered panic leaves s as
// it was. It panics, naming call (such as `Define("port")`), if Init has
// been called or the flags parsed, or if a key or old key conflicts with
// another key, or a flag or environment variable with that of another var
// or of the files flag, in s or in defs. The first usage given to a
// section is kept. s.mu must not be held.
func (s *Set) register(call string, sections []helpSection, defs ...definition) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.loaded:
		panic(fmt.Sprintf("midflight: %s called after Init", call))
	case s.flags != nil && s.flags.Parsed():
		panic(fmt.Sprintf("midflight: %s called after the flags were parsed", call))
	}
	var envs []namedEnv // of the vars of defs
	for _, d := range defs {
		b := d.e.common()
		if s.flags != nil {
			if s.flags.Lookup(b.key) != nil {
				panic(fmt.Sprintf("midflight: flag redefined: %s", b.key))
			}
			for _, a := range b.aliases {
				if s.flags.Lookup(a.key) != nil {
					panic(fmt.Sprintf("midflight: flag redefined: %s", a.key))
				}
			}
		}
		envs = append(envs, s.newEnvs(b, envs)...)
	}
	// Inserting the keys in the tree checks them. A panic removes them
	// again, in reverse order (see node.remove).
	inserted := 0 // the vars of defs in s.root
	defer func() {
		if inserted == len(defs) {
			return
		}
		for _, d := range slices.Backward(defs[:inserted]) {
			b := d.e.common()
			for _, a := range slices.Backward(b.aliases) {
				s.root.remove(a.key)
			}
			s.root.remove(b.key)
		}
	}()
	for _, d := range defs {
		b := d.e.common()
		if err := s.root.insertVar(b.key, d.e, b.aliases); err != nil { // changes nothing if it fails
			panic(err.Error())
		}
		inserted++
	}
	for _, env := range envs {
		if s.envs == nil {
			s.envs = make(map[string]envOwner)
		}
		s.envs[env.name] = env.owner
	}
	if s.keys == nil {
		s.keys = make(map[string]entry)
	}
	for _, sec := range sections {
		if s.sections == nil {
			s.sections = make(map[string]string)
		}
		if _, ok := s.sections[sec.key]; !ok {
			s.sections[sec.key] = sec.usage
		}
	}
	for _, d := range defs {
		if d.flags != nil {
			d.flags()
		}
		b := d.e.common()
		b.index = len(s.entries)
		s.entries = append(s.entries, d.e)
		s.keys[b.key] = d.e
		s.secrets = s.secrets || b.secret
		s.aliases = s.aliases || len(b.aliases) > 0
		s.addState(d.e)
	}
}

// aliasKeys returns the old keys olds of the var key (see Alias), or nil
// if there are none. Each gets the environment variable derived from it
// if the variable of the var is derived from its key (envVar, from EnvVar,
// is empty) and differs from the ones before.
func (s *Set) aliasKeys(key, envVar string, olds []string) []aliasKey {
	if len(olds) == 0 {
		return nil
	}
	aliases := make([]aliasKey, len(olds))
	seen := []string{envName(s.envPrefix, key)}
	for i, old := range olds {
		aliases[i].key = old
		if env := envName(s.envPrefix, old); envVar == "" && s.envPrefix != "" && !slices.Contains(seen, env) {
			aliases[i].env = env
			seen = append(seen, env)
		}
	}
	return aliases
}

// A namedEnv is an environment variable that a var reads, with what reads
// it.
type namedEnv struct {
	name  string
	owner envOwner
}

// An envOwner is what reads an environment variable of a Set: the var key
// through its own variable, its NAME_FILE variable (file, see EnvFile) or
// the variable of its old key alias (see Alias); or, if files, the files
// flag named key (see WithFilesFlag).
type envOwner struct {
	key   string
	alias string
	file  bool
	files bool
}

// String describes o for the panic of a collision.
func (o envOwner) String() string {
	switch {
	case o.files:
		return fmt.Sprintf("the files flag %q", o.key)
	case o.file:
		return fmt.Sprintf("the file variable (EnvFile) of key %q", o.key)
	case o.alias != "":
		return fmt.Sprintf("the old key %q of key %q", o.alias, o.key)
	}
	return fmt.Sprintf("key %q", o.key)
}

// newEnvs returns the environment variables that the var b reads (its own,
// NAME_FILE with EnvFile, those of its old keys). It panics if one is read
// by another var, in s or in batch (those of the vars that register adds
// with b), or by the files flag, or if b has EnvFile but no variable. s.mu
// must be held.
func (s *Set) newEnvs(b *base, batch []namedEnv) []namedEnv {
	if b.env == "" {
		if b.envFile {
			panic(fmt.Sprintf("midflight: Define(%q): EnvFile given to a var without an environment variable "+
				"(see WithEnvPrefix and EnvVar)", b.key))
		}
		return nil
	}
	envs := []namedEnv{{b.env, envOwner{key: b.key}}}
	if b.envFile {
		envs = append(envs, namedEnv{b.env + "_FILE", envOwner{key: b.key, file: true}})
	}
	for _, a := range b.aliases {
		if a.env != "" {
			envs = append(envs, namedEnv{a.env, envOwner{key: b.key, alias: a.key}})
		}
	}
	for i, env := range envs {
		other, ok := s.envs[env.name]
		if !ok {
			named := func(e namedEnv) bool { return e.name == env.name }
			if j := slices.IndexFunc(batch, named); j >= 0 {
				other = batch[j].owner
			} else if j := slices.IndexFunc(envs[:i], named); j >= 0 {
				other = envs[j].owner
			} else {
				continue
			}
		}
		switch {
		case other.files && env.owner == envOwner{key: b.key}:
			panic(fmt.Sprintf("midflight: key %q has the environment variable %s of the files flag %q", b.key, env.name, other.key))
		case other == envOwner{key: other.key} && env.owner == envOwner{key: b.key}:
			panic(fmt.Sprintf("midflight: keys %q and %q have the same environment variable %s", other.key, b.key, env.name))
		}
		panic(fmt.Sprintf("midflight: %v and %v have the same environment variable %s", other, env.owner, env.name))
	}
	return envs
}

// Init reads the sources of s and sets every var from them, as one update:
// the files (see [Set.Files]), the environment, the flags and the
// overrides staged before it (see "Before Init" in the package docs). The
// Set checks run once, on the values of all the sources, and each observer
// is called once. Call Init once, after the vars are defined and the flags
// parsed; [Set.Reload] reads the files again.
//
// If a value cannot be read or fails a check, Init changes nothing. A YAML
// error of syntax or type stops the reading of its file, as do an alias
// that copies a secret and a key that is not a scalar; unknown keys and
// failed var checks are collected. Required vars are reported, and the Set
// checks run, only once every value is valid, so fixing the reported
// errors may reveal others.
//
// Init returns once its values are delivered, with the panics of their
// observers (see "Observing changes" in the package docs). So an observer
// must not wait for Init, nor for a lock held by the caller of Init. Init
// does not wait for an observer whose first call (see [Var.Observe]) runs
// meanwhile: that observer gets the values once its first call returns,
// and the panic of that call is logged, not returned. If ctx is done
// before the observers return, Init returns at once an error that wraps
// ctx.Err() and says that the config was applied but its observers had
// not finished. The values then stay applied, as the sources were read
// successfully ([Status].Loaded is true), and the panics of those
// observers are logged when they come, not returned.
//
// Once its observers have run, so that one that sets the level of the
// logger applies first, Init logs a summary at Info and a trace record per
// var whose value or source is not the default. It warns about unknown keys and environment
// variables (see [WithUnknownKeys] and [WithEnvPrefix]), and about the
// vars read before it whose value it changed (see "Before Init").
//
// Init returns an error if:
//   - a value cannot be read or fails a check (see [Error]);
//   - the flags are not parsed, or Init was called before;
//   - code of the program that it calls panics, such as a check, an
//     unmarshaler or an observer (see "Errors and panics");
//   - ctx is done while Init waits for a reload, reads the files or waits
//     for another update to apply its values. The error wraps ctx.Err(),
//     nothing is applied, and the read, if started, is reported to
//     [MetricsHooks].Read and [Set.Status] as failed. A file read that Init
//     stops finishes in its own goroutine, which then closes the file;
//   - ctx is done while Init waits for its observers, as above;
//   - it is called by code that an update or a reload runs (see
//     [ErrReentrant]). It then reads nothing and may be called again.
func (s *Set) Init(ctx context.Context) error {
	if s.flags != nil && !s.flags.Parsed() {
		return errors.New("midflight: Init called before the flags were parsed")
	}
	files := s.Files()
	// claim records that Init was called and reports whether it was
	// before. It runs with s.readMu held, or once ctx is done while Init
	// waits for it, as a cancelled Init is a failed Init.
	claim := func() (again bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.loaded {
			return true
		}
		s.loaded = true
		s.files = make([]fileState, len(files))
		for i, f := range files {
			s.files[i].File = f
		}
		return false
	}
	var (
		again bool // Init was called before
		r     readResult
	)
	switch rerr := s.reading(ctx, func() {
		if again = claim(); again {
			return
		}
		r = s.reload(ctx, true, "Init", TriggerInit)
	}); {
	case rerr == ErrReentrant:
		return reentrantError("Init called")
	case rerr != nil:
		again = claim()
		if !again {
			return waitCanceled("Init", rerr)
		}
	}
	if again {
		return errors.New("midflight: Init called twice; use Reload to read the files again")
	}
	s.reportPanics(r.err, false)
	if r.seq != 0 {
		s.reportQueue()
	}
	var errs errorList // the read's, then the panics once the values are applied
	errs.add(r.err)
	panics, werr := s.awaitStartup(ctx, r.seq)
	s.reportPanics(errors.Join(panics...), false)
	for _, err := range panics {
		errs.add(err)
	}
	if werr != nil {
		errs.add(observersCanceled("Init", werr))
	}
	if merr := s.metricRead(TriggerInit, r.took, len(r.changes), r.err); merr != nil {
		s.reportPanics(merr, false)
		errs.add(merr)
	}
	if r.err == nil {
		s.logInit(len(r.changes))
	}
	s.warnEarlyReads(r.warn.early)
	s.warnUnknownKeys(r.warn.unknown)
	s.warnDeprecated(r.warn.deprecated)
	s.warnUnknownEnv()
	return errs.err()
}

// waitCanceled returns the error, wrapping err, of what (Init or Reload)
// whose context was done before it could read the sources: when it was
// called, or while it waited for another read (see Set.reading).
func waitCanceled(what string, err error) error {
	return fmt.Errorf("midflight: %s stopped before reading the sources: %w", what, err)
}

// readCanceled returns the error, wrapping ctx.Err(), of what (Init or
// Reload), which stopped reading the sources because ctx was done.
func readCanceled(ctx context.Context, what string) error {
	return fmt.Errorf("midflight: %s stopped while reading the sources: %w", what, ctx.Err())
}

// applyCanceled returns the error, wrapping err, of what (Init or Reload),
// whose context was done once it had read the sources, while it waited for
// another update to apply them (see Set.reload).
func applyCanceled(what string, err error) error {
	return fmt.Errorf("midflight: %s stopped before applying the sources: %w", what, err)
}

// observersCanceled returns the error, wrapping err, of what (Init, or a
// Reload that makes the first successful read), whose context was done
// once it had applied its values, while it waited for their observers
// (see Set.awaitStartup).
func observersCanceled(what string, err error) error {
	return fmt.Errorf("midflight: %s applied the config, but its observers had not finished: %w", what, err)
}

// logInit logs the Info record of the first successful read, which made
// changes changes.
func (s *Set) logInit(changes int) {
	l := s.logger()
	if !l.Enabled(context.Background(), slog.LevelInfo) {
		return
	}
	s.mu.Lock()
	files := len(s.files)
	s.mu.Unlock()
	var counts [numSources]int // by source, from SourceDefault
	snap := s.Snapshot()
	for i, e := range snap.entries {
		counts[e.head(snap.state(i)).source-1]++
	}
	args := []any{"files", files, "vars", len(snap.entries), "changes", changes}
	for i, n := range counts {
		args = append(args, Source(i+1).String(), n)
	}
	l.Info("midflight: config loaded", args...)
}

// warnEarlyReads logs at Warn each var of reads, read before the first
// successful read, which changed its value (see Var.readEarly). A record
// gives the key and the source and origin of the new value, never the
// value, which may be secret. s.mu must not be held, as the logger is user
// code.
func (s *Set) warnEarlyReads(reads []earlyRead) {
	if len(reads) == 0 || !s.logger().Enabled(context.Background(), slog.LevelWarn) {
		return
	}
	for _, r := range reads {
		s.logger().Warn("midflight: read before Init, got the default", "key", r.key, "source", r.source, "origin", r.origin)
	}
}

// readDone records the outcome of a read by trigger in the status of s,
// and traces a read that succeeds after a failed one. s.readMu must be
// held, and s.updateMu too if err is nil, as the read then sets
// status.loaded (see apply), and s.mu not.
func (s *Set) readDone(trigger Trigger, err error) {
	if s.recordRead(err) {
		s.trace(context.Background(), "midflight: sources read again after a failure", "trigger", trigger.String())
	}
}

// Reload reads the files of s again (see [Set.Files]) and applies the
// changes. The environment, the flags and the overrides keep their values;
// a value of the files that one of them hides is logged at Info. The
// sources of a struct or map var are merged again onto the new files (see
// "Sources and precedence" in the package docs), and restart-only vars
// keep their values (see "Restart-only and dynamic vars").
//
// Reload reads the files before it takes the lock of the updates, so
// overrides and other updates do not wait for the files, and Reload
// applies whatever overrides were made meanwhile. Reloads run one at a
// time, each from its read to its update, so that a reload never applies
// older files over newer ones.
//
// Reload returns once the values are applied; their logs and observers run
// afterwards (see "Observing changes"). Until a read succeeds, as after a
// failed Init, Reload reads and applies everything that Init reads, and
// waits for the observers, as [Set.Init] does, also when ctx is done
// before they return: the values then stay applied, and the error wraps
// ctx.Err() and says so.
//
// Reload returns an error and changes nothing, so the vars keep their last
// good values, if:
//   - Init has not been called;
//   - a value cannot be read or fails a check, or a check, an Equal
//     function or an unmarshaler panics;
//   - the files have an unknown key that the policy refuses (see
//     [WithUnknownKeys]);
//   - the values that a restart would apply fail a Set check, or no source
//     but its default would set a [Required] var, now or after a restart;
//   - ctx is done while Reload waits for another reload, reads the files
//     or waits for another update to apply them. The error wraps
//     ctx.Err(), and a read that Reload started is reported to
//     MetricsHooks.Read and Set.Status as failed. Watch and Signal reload
//     with the context of Run, so their reload stops with them;
//   - it is called by code that an update or a reload runs (see
//     [ErrReentrant]).
//
// A panic in an observer is logged, and the values stay applied.
func (s *Set) Reload(ctx context.Context) error {
	_, err := s.reloadAs(ctx, TriggerReload)
	return err
}

// reloadAs is Reload, reporting trigger to MetricsHooks.Read, and returns
// the number of changes.
func (s *Set) reloadAs(ctx context.Context, trigger Trigger) (int, error) {
	var (
		read  bool // the sources were read: the read is reported to MetricsHooks.Read
		first bool // the sources had not been read successfully yet
		r     readResult
	)
	switch rerr := s.reading(ctx, func() {
		s.mu.Lock()
		loaded := s.loaded
		first = !s.status.loaded // only reads change it, and readMu is held
		s.mu.Unlock()
		if !loaded {
			r.err = errors.New("midflight: Reload called before Init")
			return
		}
		r, read = s.reload(ctx, first, "Reload", trigger), true
	}); {
	case rerr == ErrReentrant:
		return 0, reentrantError("Reload called")
	case rerr != nil:
		return 0, waitCanceled("Reload", rerr)
	}
	if !read {
		return 0, r.err
	}
	err := r.err
	s.reportPanics(err, false)
	if r.seq != 0 {
		s.reportQueue()
	}
	if first {
		panics, werr := s.awaitStartup(ctx, r.seq)
		s.reportPanics(errors.Join(panics...), true)
		if werr != nil { // r.seq is not 0, so the read succeeded
			err = observersCanceled("Reload", werr)
		}
	}
	s.reportPanics(s.metricRead(trigger, r.took, len(r.changes), r.err), true)
	if first && r.err == nil {
		s.logInit(len(r.changes))
	}
	s.warnEarlyReads(r.warn.early)
	s.warnUnknownKeys(r.warn.unknown)
	s.warnDeprecated(r.warn.deprecated)
	return len(r.changes), err
}

// A readResult is the outcome of a read of the sources (see Set.reload):
// the changes it applied and their notification, to deliver, and the
// warnings to log once the locks are released.
type readResult struct {
	changes []stateChange
	warn    readWarnings
	seq     uint64        // the notification of the read, 0 if none (see enqueue)
	took    time.Duration // how long the read took, for MetricsHooks.Read
	err     error
}

// reload reads the files and, if first (no read has succeeded yet), the
// environment, applies their values if all are valid, enqueues the
// changes (see Set.enqueue) and records the outcome of the read for
// trigger in the status of s (see readDone). The flags and overrides set
// before the first read are already in their layers (see apply). what
// (Init or Reload) names the read in its errors.
//
// reload runs in two steps, so that no update waits for a file:
//   - readSources reads and decodes the files and the environment with
//     no lock of s held but readMu. The unmarshalers and var checks of
//     their values, and the Clone functions they call, run then.
//   - Once all are valid, reload takes updateMu (see updating) and
//     applySources reads again the derived layers of the vars that merge
//     onto the new values (see Set.derive), applies everything and
//     enqueues the changes.
//
// The overrides made between the two steps are applied before the read,
// and the read builds on them, as every update resolves the vars from all
// their layers. Nothing that readSources read can change in between, as
// only a read changes the files, the versions of the files, the unknown
// keys accepted (status.seenUnknown) and status.loaded, and readMu
// serializes the reads until they are applied: a read that waits for
// updateMu holds readMu, so no newer read can apply first. s.readMu must
// be held, and no other lock of s.
//
// After a failure, the versions of the files read are kept if every file
// could be read, so that Watch waits for the next version; a file that
// could not be read makes Watch read the files again at each poll. If
// apply refused the update (a Set check, a Required var that no source
// sets, or a panicking Equal function), which an override may cause,
// reload also records the count of overrides in s.refusedAt, and Watch
// reads the files again once an override is made or cleared.
//
// A read that warns about unknown keys (see unknownRead) records them in
// the status of s once it succeeds, and returns those that the previous
// successful read did not find, for the caller to warn about. It does the
// same for the uses of old keys (see Alias), if a var has some. The first
// read that succeeds also returns the vars read before it whose value it
// changed (see Var.settle).
//
// If first, reload also reads the files that are read once, such as pipes
// (see readOnce), unless an earlier read did. It records in s.files what
// the read of such a file gives as soon as it has it, whatever the
// outcome of the reload, and every later read gets the same (see
// readFile).
//
// If ctx is done, reload stops before the next file, during the read of a
// file (see readFile), or before it applies anything, also while it waits
// for updateMu, and returns the error of readCanceled or applyCanceled. It
// then changes nothing, not even the versions of the files read, so that
// Watch reads a changed file again; only what it read of a file read once
// stays recorded.
func (s *Set) reload(ctx context.Context, first bool, what string, trigger Trigger) (res readResult) {
	start := time.Now()
	defer func() { res.took = time.Since(start) }()
	r, err := s.readSources(ctx, first, what)
	switch {
	case err != nil: // ctx is done
		s.readDone(trigger, err)
		return readResult{err: err}
	case r.errs.len() > 0:
		s.trace(ctx, "midflight: sources rejected", "errors", r.errs.len(), "unread", r.unread)
		if !r.unread {
			s.mu.Lock()
			s.files, s.checkRefused = r.files, false
			s.mu.Unlock()
		}
		err = r.errs.err()
		s.readDone(trigger, err)
		return readResult{err: err}
	}
	if s.hooks != nil && s.hooks.afterRead != nil {
		s.hooks.afterRead()
	}
	if uerr := s.updating(ctx, func() { res = s.applySources(ctx, r, first, trigger) }); uerr != nil {
		// Only ctx.Err(): reading refused the calls that updating would
		// refuse, so this goroutine runs no code of an update.
		err = applyCanceled(what, uerr)
		s.readDone(trigger, err)
		return readResult{err: err}
	}
	return res
}

// sourcesRead is what readSources read of the sources: the values of the
// files and, for the first read, of the environment, one per var of
// entries, the files with the versions read, and the problems found.
type sourcesRead struct {
	entries  []entry
	files    []fileState
	fileVals []staged
	envVals  []staged // if first
	errs     errorList
	unread   bool           // a file could not be read
	mode     unknownRead    // how the read treats unknown keys
	unknown  []*unknownKeys // of each file, if the read warns about them (see unknownRead)
	uses     []aliasUse     // of old keys (see Alias) in the files
	envUses  []aliasUse     // of the variables of old keys
}

// readSources is the first step of reload: it reads and decodes the files
// and, if first, the environment, and checks their values. It returns an
// error only if ctx is done (see readCanceled); the problems of the
// sources are in errs. It runs unmarshalers, var checks and Clone
// functions, and records in s.files what it reads of a file read once (see
// reload). s.readMu must be held, and no other lock of s.
func (s *Set) readSources(ctx context.Context, first bool, what string) (*sourcesRead, error) {
	s.mu.Lock()
	r := &sourcesRead{entries: s.entries, files: slices.Clone(s.files)}
	r.mode = s.unknownRead(first, s.status.seenUnknown)
	s.mu.Unlock()
	entries, files := r.entries, r.files
	s.trace(ctx, "midflight: reading sources", "init", first, "files", len(files), "vars", len(entries))
	r.fileVals = make([]staged, len(entries))
	for i := range files {
		if ctx.Err() != nil {
			return nil, readCanceled(ctx, what)
		}
		data, err := readFile(ctx, s.fsys, &files[i], s.fileLimit(), first)
		if f := files[i]; first {
			// A file read once cannot be read again: what its read gave, or
			// the read that goes on once ctx is done, is kept whatever the
			// outcome of this read.
			s.mu.Lock()
			s.files[i].pending = f.pending
			if f.once {
				s.files[i].info, s.files[i].once, s.files[i].data, s.files[i].readErr = f.info, true, f.data, f.readErr
			}
			s.mu.Unlock()
		}
		if err == nil {
			s.trace(ctx, "midflight: file read", "path", files[i].Path, "bytes", len(data))
			var fr fileReport
			if fr, err = s.decodeFile(files[i].Path, data, r.fileVals, r.mode); fr.unknown != nil {
				r.unknown = append(r.unknown, fr.unknown)
			}
			r.uses = append(r.uses, fr.uses...)
		} else {
			r.unread = true
		}
		if err != nil {
			r.errs.add(err)
		}
	}
	if r.errs.len() == 0 {
		// The value of the files of a var that merges is complete only
		// once every file is read.
		for i, e := range entries {
			if b := e.common(); b.merge && r.fileVals[i].ok {
				if err := e.validate(r.fileVals[i].value); err != nil {
					r.errs.add(newError(b.key, SourceFile, r.fileVals[i].origin, err))
				}
			}
		}
	}
	if first {
		r.envVals = make([]staged, len(entries))
		for i, e := range entries {
			b := e.common()
			if b.env == "" {
				continue
			}
			er, err := s.envText(ctx, b)
			r.envUses = append(r.envUses, er.uses...)
			if err != nil {
				r.errs.add(err)
				continue
			}
			if !er.ok {
				continue
			}
			s.trace(ctx, "midflight: environment variable read", "key", b.key, "var", er.origin[1:])
			texts := []string{er.text}
			v, err := e.parseOnto(texts, r.fileVals[i])
			if err != nil {
				r.errs.add(newError(b.key, SourceEnv, er.origin, err))
				continue
			}
			r.envVals[i] = staged{ok: true, value: v, origin: er.origin, texts: texts}
		}
		unknown := s.unknownEnv()
		s.mu.Lock()
		s.status.unknownEnv = unknown
		s.mu.Unlock()
	}
	if ctx.Err() != nil { // the errors may be those of the reads it stopped
		return nil, readCanceled(ctx, what)
	}
	return r, nil
}

// applySources is the second step of reload: it reads the derived layers
// of the vars that merge onto the values of r (see Set.derive), all valid,
// applies them all as one update, records the outcome for trigger (see
// readDone) and enqueues the changes, with first as the startup
// notification. s.updateMu and s.readMu must be held, and s.mu not.
func (s *Set) applySources(ctx context.Context, r *sourcesRead, first bool, trigger Trigger) readResult {
	entries := r.entries
	var errs errorList
	updates := make([]layerUpdate, 0, 2*len(entries))
	for i, e := range entries {
		updates = append(updates, layerUpdate{e: e, src: SourceFile, st: r.fileVals[i]})
		below := r.fileVals[i]
		if first {
			updates = append(updates, layerUpdate{e: e, src: SourceEnv, st: r.envVals[i]})
			if r.envVals[i].ok {
				below = r.envVals[i]
			}
		}
		if e.common().merge {
			updates = s.derive(updates, e, below, first, &errs)
		}
	}
	if errs.len() > 0 {
		s.trace(ctx, "midflight: sources rejected", "errors", errs.len(), "unread", false)
		s.mu.Lock()
		s.files, s.checkRefused = r.files, false
		s.mu.Unlock()
		err := errs.err()
		s.readDone(trigger, err)
		return readResult{err: err}
	}
	a, err := s.apply(updates, func() { s.files, s.checkRefused = r.files, false })
	if err != nil {
		s.mu.Lock()
		s.files, s.checkRefused, s.refusedAt = r.files, true, s.overrides
		s.mu.Unlock()
	}
	warn := readWarnings{early: a.early}
	if u := s.unknownKeys(); (u == WarnUnknownKeys || u == RejectUnknownKeysOnReload) && err == nil {
		s.mu.Lock()
		warn.unknown = s.status.recordUnknownKeys(r.unknown, r.mode.track)
		s.mu.Unlock()
	}
	if s.aliases && err == nil {
		s.mu.Lock()
		if first { // the environment and the flags are read once
			s.status.startUses = slices.Concat(r.envUses, s.aliasFlags)
		}
		warn.deprecated = s.status.recordDeprecated(slices.Concat(r.uses, s.status.startUses))
		s.mu.Unlock()
	}
	changes := a.changes
	if first { // values hidden from the start are not news
		changes = slices.DeleteFunc(changes, func(c stateChange) bool { return c.kind == noChange })
		for i := range changes {
			changes[i].hidden = nil
		}
	}
	s.readDone(trigger, err)
	return readResult{changes: changes, warn: warn, seq: s.enqueue(changes, nil, first), err: err}
}

// readWarnings are the warnings of a read of the sources, which the caller
// logs once it has released Set.updateMu: the unknown keys of the files
// and the uses of old keys that the previous successful read did not find,
// and the vars read before the first successful read whose value it
// changed.
type readWarnings struct {
	unknown    []*Error
	deprecated []aliasUse
	early      []earlyRead
}

// An earlyRead is a var that the program read before the first successful
// read, which changed its value (see Var.readEarly), with the source and
// origin of its new value.
type earlyRead struct {
	key    string
	source Source
	origin string
}

// derive appends to updates the layers of e, a var that merges, that
// build on the files, read again from their text onto below, the new value
// of the sources below them. These are the environment (unless first, as
// it was just read onto the files), the flag, the text override (see
// Tx.Patch), and the override that a restart gives, if it is text and no
// longer the current one (see Var.startOverride). A value that cannot be
// read or fails a check of e is added to errs, as the error of its source.
// s.updateMu must be held.
func (s *Set) derive(updates []layerUpdate, e entry, below staged, first bool, errs *errorList) []layerUpdate {
	key := e.common().key
	for _, src := range []Source{SourceEnv, SourceFlag, SourceOverride} {
		if src == SourceOverride {
			if l := e.restartLayer(); l.ok && len(l.texts) > 0 {
				v, err := e.parseOnto(l.texts, below)
				if err != nil {
					errs.add(overrideTextError(key, l.origin, err, true))
					return updates
				}
				l.value = v
				updates = append(updates, layerUpdate{e: e, src: src, st: l, derived: true, start: true})
			}
		}
		l := e.textLayer(src)
		if !l.ok || len(l.texts) == 0 || src == SourceEnv && first {
			continue // Var.Override gives no text
		}
		v, err := e.parseOnto(l.texts, below)
		switch {
		case err != nil && src == SourceOverride:
			errs.add(overrideTextError(key, l.origin, err, false))
			return updates
		case err != nil:
			errs.add(newError(key, src, l.origin, err))
			return updates
		}
		l.value = v
		updates = append(updates, layerUpdate{e: e, src: src, st: l, derived: true})
		below = l
	}
	return updates
}

// overrideTextError returns the *Error of err, the problem of the text
// override of key from origin read again onto the sources below it (see
// Set.derive); if restart, of the override that a restart gives (see
// Var.startOverride). The message names the override, as its origin is
// free text.
func overrideTextError(key, origin string, err error, restart bool) *Error {
	msg := "midflight: "
	if restart {
		msg += "after a restart: "
	}
	msg += fmt.Sprintf("override %q: %s: %v", origin, key, err)
	return newErrorMsg(key, SourceOverride, origin, err, msg)
}

// lookup returns the var of key, or the *Error of an unknown key (see
// ErrUnknownKey). s.mu must not be held.
func (s *Set) lookup(key string) (entry, error) {
	s.mu.Lock()
	e, ok := s.keys[key]
	s.mu.Unlock()
	if !ok {
		err := fmt.Errorf("%w %s", ErrUnknownKey, quote(key))
		return nil, newErrorMsg(truncate(key), SourceOverride, "", err, "midflight: "+err.Error())
	}
	return e, nil
}

// set changes one layer of one var: a flag or an override (see
// Var.Override and Var.ClearOverride). Before the first read, the change
// is only staged (see apply). After, it is applied and its notification
// enqueued, unless it is refused (see refusal). Made by code that an
// update runs, it fails with ErrReentrant (see updating). If ctx is done
// before it can take updateMu, it applies nothing and returns an error
// that wraps ctx.Err(). A flag, whose Set method takes no context, passes
// context.Background(). No lock of s may be held.
func (s *Set) set(ctx context.Context, e entry, src Source, v staged) error {
	key := e.common().key
	s.trace(ctx, "midflight: setting a source", "key", key, "source", src, "origin", v.origin, "clear", !v.ok)
	if s.hooks != nil && s.hooks.beforeUpdate != nil {
		s.hooks.beforeUpdate()
	}
	a, err, wait := s.change(ctx, []layerUpdate{{e: e, src: src, st: v}})
	if wait != nil {
		what := "Override of " + key
		switch {
		case src == SourceFlag:
			what = "flag " + v.origin
		case !v.ok:
			what = "ClearOverride of " + key
		}
		if wait != ErrReentrant {
			return newErrorMsg(key, src, v.origin, wait, updateCanceled(what, wait))
		}
		if src == SourceFlag {
			return newErrorMsg(key, src, v.origin, ErrReentrant, reentrantMsg(what+" set"))
		}
		return newErrorMsg(key, src, v.origin, ErrReentrant, reentrantMsg(what+" called"))
	}
	if err != nil && a.reason != 0 {
		s.metricRejected(key, src, a.reason, err)
	}
	return err
}

// updateCanceled returns the message of the error of what, an update such
// as "Override of db.port", whose context was done, with error err, before
// it could take updateMu: it applied nothing.
func updateCanceled(what string, err error) string {
	return "midflight: " + what + " stopped while waiting for another update, nothing applied: " + err.Error()
}

// change applies updates as one update (see apply), with one call of
// updating, enqueues its notification and reports the new queue depth.
// The updates are those of a flag, an override or its clearing (see set),
// or of a Set.Update. It returns the error of apply as err. It applies
// nothing and returns as wait the error of updating if it is called by
// code that an update runs (ErrReentrant) or if ctx is done before it
// takes updateMu (ctx.Err()). s.updateMu and s.mu must not be held.
func (s *Set) change(ctx context.Context, updates []layerUpdate) (a applied, err, wait error) {
	var seq uint64 // the notification of the change, 0 if none (see enqueue)
	if wait = s.updating(ctx, func() {
		if a, err = s.apply(updates, nil); err == nil {
			seq = s.enqueue(a.changes, a.ops, false)
		}
	}); wait != nil {
		return a, nil, wait
	}
	if seq != 0 {
		s.reportQueue()
	}
	return a, err, nil
}

// refused reports whether the change of source src of e to v is refused
// because the sources have been read (see refusal), and returns its error,
// reported to the metrics if it has a reason. Var.Override and the flags
// call it before they parse and check a value, so that the error does not
// depend on the value. apply decides again, as the sources may be read in
// between.
func (s *Set) refused(e entry, src Source, v staged) (bool, error) {
	s.mu.Lock()
	refused, reason, err := refusal(e, src, v, s.status.loaded)
	s.mu.Unlock()
	if reason != 0 {
		s.metricRejected(e.common().key, src, reason, err)
	}
	return refused, err
}

// refusal reports whether the change of source src of e to v is refused
// because the sources have been read (read), with its error and the reason
// to report, if any. It refuses a flag, which only Init reads (not
// reported, as the program set it), and an override or its clearing for a
// restart-only var (ErrRestartOnly, RejectRestartOnly). Clearing an
// override that e does not have is refused with a nil error, as it changes
// nothing. A restart-only var keeps its value when its files change (see
// resolve). Set.updateMu or Set.mu must be held.
func refusal(e entry, src Source, v staged, read bool) (bool, RejectReason, error) {
	b := e.common()
	switch {
	case !read || src < SourceFlag:
		return false, 0, nil
	case src == SourceFlag:
		origin := v.origin // that of the flag of an old key (see Alias)
		if origin == "" {
			origin = "-" + b.key
		}
		return true, 0, newErrorMsg(b.key, src, origin, errFlagAfterLoad, "midflight: "+origin+": "+errFlagAfterLoad.Error())
	case b.dynamic:
		return false, 0, nil
	case !v.ok && !e.textLayer(src).ok:
		return true, 0, nil
	}
	return true, RejectRestartOnly, newErrorMsg(b.key, src, v.origin, ErrRestartOnly, fmt.Sprintf("midflight: %s: %v", b.key, ErrRestartOnly))
}

// ErrRestartOnly is wrapped by the [*Error] of an override, or the clearing
// of one, refused once the sources have been read because its var is
// restart-only (see "Restart-only and dynamic vars" in the package docs).
var ErrRestartOnly = errors.New("restart-only: its value changes only on restart (see midflight.Dynamic)")

// applied is the outcome of apply.
type applied struct {
	changes []stateChange // to enqueue (see Set.enqueue)
	ops     *overrideCall // the call of Set.OnOverride, made by notify; nil if none
	reason  RejectReason  // why the update was refused, if it was; 0 if not to report
	// early holds, if the update is the first successful read, the vars
	// read before it whose value it changed (see Var.settle), for its
	// warning.
	early []earlyRead
}

// apply applies updates, the layer changes of one update. It resolves
// every var of updates, then, with s.mu held, writes their layers, stores
// their states and the Snapshot of the update that the Set checks ran on
// (see Snapshot.with), and calls commit if not nil. s.updateMu must be
// held, and s.mu not: apply decides everything from the state it applies
// the updates to. The updates of a var must be next to each other, in
// increasing order of source.
//
// apply refuses the update if a change is refused once the sources have
// been read (see refusal), a Required var would be set by no source but
// its default (see checkRequired), an Equal function panics, or the Set
// checks fail on the values it would give (see checkUpdate).
//
// Until the first successful read, the changes of flags and overrides are
// only staged: written to their layers, which the first read resolves
// with the others, with no state stored, no Set check and nothing to
// notify. The changes of a Set.Update are all checked first, so they are
// staged together or not at all. After the first read, the text of
// Tx.Patch for a var that merges is read onto the sources below the
// override and checked, as are the changes of Set.Update (see
// readOverrides), after the refusals and Required vars and before anything
// else. Derived layers (see layerUpdate) come from a read of the sources,
// and are never staged, refused or counted as operations.
//
// If Set.OnOverride has functions, apply returns the call that reports
// every override made or cleared after the first read (see overrideCall).
// Every override or clear applied, and every change staged, counts in
// s.overrides, which tells Watch that a read refused by the Set checks may
// now pass (see Set.reload).
func (s *Set) apply(updates []layerUpdate, commit func()) (applied, error) {
	s.mu.Lock()
	read := s.status.loaded
	s.mu.Unlock()
	if !read && slices.ContainsFunc(updates, func(u layerUpdate) bool { return u.src >= SourceFlag && !u.derived }) {
		parsed, reason, err := readOverrides(updates, false)
		if err != nil {
			return applied{reason: reason}, err
		}
		s.mu.Lock()
		for i := range parsed {
			parsed[i].e.commit(parsed[i:i+1], nil)
		}
		s.overrides++
		s.mu.Unlock()
		s.trace(context.Background(), "midflight: update staged until the sources are read", "layers", len(updates))
		return applied{}, nil
	}
	var a applied
	for i := 0; i < len(updates); i++ {
		u := updates[i]
		if u.derived {
			continue
		}
		refused, reason, err := refusal(u.e, u.src, u.st, read)
		switch {
		case err != nil:
			a.reason = reason
			return a, err
		case refused:
			updates = slices.Delete(slices.Clone(updates), i, i+1)
			i--
		}
	}
	if len(updates) == 0 {
		return a, nil
	}
	if err := s.checkRequired(updates, read); err != nil {
		a.reason = RejectRequired
		return a, err
	}
	updates, reason, err := readOverrides(updates, true)
	if err != nil {
		a.reason = reason
		return a, err
	}
	// Resolve every var before storing anything, as resolve calls the
	// functions of WithEqual, which may panic.
	var all []resolvedUpdate
	for i := 0; i < len(updates); {
		e, j := updates[i].e, i+1
		for j < len(updates) && updates[j].e == e {
			j++
		}
		var r resolvedUpdate
		if p := catch(PanicEqual, func() {
			st, kind, hidden := e.resolve(updates[i:j], read)
			r = resolvedUpdate{stateChange{e: e, st: st, prev: e.state(), kind: kind, hidden: hidden}, updates[i:j]}
		}); p != nil {
			a.reason = RejectPanic
			return a, equalPanic(updates[i:j], p)
		}
		all = append(all, r)
		i = j
	}
	// The Snapshot of the update, which the checks run on and apply
	// stores. The vars are fixed, as Init has been called, so only apply
	// stores Snapshots now.
	next := s.snap.Load().with(all)
	sources := slices.ContainsFunc(updates, func(u layerUpdate) bool { return u.src != SourceOverride })
	if err := s.checkUpdate(next, all, sources, !read); err != nil {
		a.reason = RejectSetCheck
		if _, ok := panicOf(err); ok {
			a.reason = RejectPanic
		}
		return a, err
	}
	func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		hooks := s.overrideHooks
		for _, r := range all {
			for _, u := range r.updates {
				if u.src != SourceOverride || u.derived {
					continue
				}
				s.overrides++
				// A clear without an override is no operation.
				if len(hooks) > 0 && (u.st.ok || r.e.textLayer(SourceOverride).ok) {
					if a.ops == nil {
						a.ops = &overrideCall{origin: u.st.origin, hooks: hooks}
					}
					a.ops.ops = append(a.ops.ops, pendingOp{e: r.e, st: u.st})
				}
			}
			r.e.commit(r.updates, r.st)
			if r.kind != noChange || len(r.hidden) > 0 {
				a.changes = append(a.changes, r.stateChange)
			}
		}
		if !read {
			// The first successful read: its checks have run, so Init no
			// longer looks for them, and the reads before it are reported,
			// no longer recorded.
			for _, e := range s.entries {
				if e.settle() {
					h := e.head(e.state())
					a.early = append(a.early, earlyRead{key: e.common().key, source: h.source, origin: h.origin})
				}
			}
			// settle replaced the states, with the same values.
			entries := s.entries
			next = newSnapshot(s, entries, func(i int) any { return entries[i].state() })
			for _, c := range s.checks {
				c.resettle(next)
			}
		}
		s.snap.Store(next)
		if commit != nil {
			commit()
		}
	}()
	s.trace(context.Background(), "midflight: update applied", "layers", len(updates), "changes", len(a.changes))
	return a, nil
}

// readOverrides returns updates with the values of the overrides that
// apply reads or checks itself (see overrideValue): those recorded by a Tx
// (see Set.Update) and, once the sources have been read (read), the text
// of Tx.Patch for a var that merges. It does not change the array of
// updates. It returns the error of the first that fails, with the reason
// to report. s.updateMu must be held, and s.mu not, as it runs
// unmarshalers, checks and Clone functions.
func readOverrides(updates []layerUpdate, read bool) ([]layerUpdate, RejectReason, error) {
	cloned := false
	for i, u := range updates {
		if u.derived || u.src != SourceOverride || !u.st.ok || !u.given && (!read || len(u.st.texts) == 0) {
			continue
		}
		st, err := overrideValue(u, read)
		if err != nil {
			return nil, rejectReason(err), err
		}
		if !cloned {
			updates, cloned = slices.Clone(updates), true
		}
		updates[i].st = st
	}
	return updates, 0, nil
}

// overrideValue returns the layer of u, an override that apply reads or
// checks itself (see readOverrides), checked with the checks of its var:
//   - a value of Tx.Override, as it is;
//   - the text of a replace of Tx.Apply (whole), or of Tx.Patch for a var
//     that does not merge, read as the whole value. The layer does not
//     keep the text;
//   - the text of Tx.Patch for a var that merges, read onto the sources
//     below the override once they have been read (read), or else onto the
//     default, and read again onto them by the first read (see
//     Set.derive).
//
// The error is the *Error of the key of u, SourceOverride and its origin,
// laid out as that of Var.Override. Set.updateMu must be held, and Set.mu
// not.
func overrideValue(u layerUpdate, read bool) (staged, error) {
	b, st := u.e.common(), u.st
	value, err := u.e.readOverride(st, u.whole, read)
	if err != nil {
		return st, newErrorMsg(b.key, SourceOverride, st.origin, err, fmt.Sprintf("midflight: %s: %v", b.key, err))
	}
	st.value = value
	if u.whole || !b.merge {
		st.texts = nil // the text of a whole value, which the layer does not keep
	}
	return st, nil
}

// checkRequired returns the errors of the Required vars of updates that no
// source but their default would set once updates are applied, one per
// var, at most as many as a read reports (see errorList). It looks at the
// layers of each var and, once the sources have been read (read) and if
// the update reads the sources (an override cannot change what a restart
// gives), at the layers that a restart would give it (see unset). It calls
// no code of the program. s.updateMu must be held, and s.mu not (see
// requiredError). The updates of a var must be next to each other.
func (s *Set) checkRequired(updates []layerUpdate, read bool) error {
	var errs errorList
	for i := 0; i < len(updates); {
		e, j := updates[i].e, i+1
		for j < len(updates) && updates[j].e == e {
			j++
		}
		varUpdates := updates[i:j]
		sources := slices.ContainsFunc(varUpdates, func(u layerUpdate) bool { return u.src != SourceOverride })
		switch {
		case unset(e, varUpdates, false):
			errs.add(s.requiredError(e.common(), ""))
		case read && sources && unset(e, varUpdates, true):
			errs.add(s.requiredError(e.common(), "after a restart: "))
		}
		i = j
	}
	return errs.err()
}

// unset reports whether e is Required and no source but its default would
// set it once updates, all of e, are made. It looks at its layers, where
// the last change of a source counts (as in Var.layered), or, if restart,
// at the layers a restart would give it, without the overrides made or
// cleared after the first successful read (see Var.sourcesState). It
// calls no code of the program. Set.updateMu or Set.mu must be held.
func unset(e entry, updates []layerUpdate, restart bool) bool {
	switch {
	case !e.common().mustSet:
		return false
	case restart:
		return e.head(e.sourcesState(updates)).source == SourceDefault
	}
	for src := SourceOverride; src > SourceDefault; src-- {
		ok := e.textLayer(src).ok
		for _, u := range updates {
			if u.src == src && !u.start {
				ok = u.st.ok
			}
		}
		if ok {
			return false
		}
	}
	return true
}

// requiredError returns the *Error of b, a Required var that no source
// but its default sets. The message names the ways to set it that exist:
// its environment variable (and NAME_FILE, see EnvFile), its flag, its key
// in a file if s has files or a files flag or variable may name some, or
// else an override. prefix, such as "after a restart: ", goes before the
// key. It shows no value. s.updateMu must be held, and s.mu not, as it
// takes s.mu to read s.files.
func (s *Set) requiredError(b *base, prefix string) *Error {
	var ways []string
	if b.env != "" {
		ways = append(ways, "$"+b.env)
		if b.envFile {
			ways = append(ways, "$"+b.env+"_FILE")
		}
	}
	if s.flags != nil {
		ways = append(ways, "-"+b.key)
	}
	s.mu.Lock()
	files := len(s.files) > 0
	s.mu.Unlock()
	if files || s.filesFlag != "" && (s.flags != nil || s.filesEnv != "") { // files may be named
		ways = append(ways, b.key+" in a file")
	}
	how := "set it with an override"
	switch n := len(ways); {
	case n == 1:
		how = "set " + ways[0]
	case n == 2:
		how = "set " + ways[0] + " or " + ways[1]
	case n > 2:
		how = "set " + strings.Join(ways[:n-1], ", ") + ", or " + ways[n-1]
	}
	err := &messageError{ErrRequired.Error() + ": " + how, ErrRequired}
	return newErrorMsg(b.key, SourceDefault, "", err, "midflight: "+prefix+b.key+": "+err.msg)
}

// equalPanic returns the *Error of p, the panic of an Equal function called
// to resolve updates, the layer changes of one var. It has the source and
// origin of the highest layer that updates give a value.
func equalPanic(updates []layerUpdate, p *PanicError) error {
	u := updates[len(updates)-1]
	for _, x := range updates {
		if x.st.ok && !x.start {
			u = x
		}
	}
	b := u.e.common()
	return newError(b.key, u.src, u.st.origin, b.redactPanic(p))
}

// A notification is what an update delivers once its values are stored:
// its changes (to log, to report to MetricsHooks.Changed and to pass to
// the observers of the vars that changed), and the call of Set.OnOverride
// for the overrides and clears it applied, if any (see overrideCall). A
// folded notification holds only fold, the notifications of several
// updates.
//
// startup marks the notification of the first successful read, which
// drain delivers alone (see notify), so that Init gets the panics of its
// own observers. It is never folded (see enqueue). It is at the head of
// the queue only because it is the first that a Set enqueues: the changes
// made before it are only staged (see apply).
type notification struct {
	changes []stateChange
	ops     *overrideCall
	startup bool
	fold    *fold
}

// updates returns the number of updates that n delivers.
func (n notification) updates() int {
	if n.fold != nil {
		return n.fold.updates
	}
	return 1
}

// maxQueue is the number of notifications that may wait to be delivered
// before they are folded (see enqueue).
const maxQueue = 1024

// enqueue adds the notification of an update (its changes, and the call
// of Set.OnOverride in ops) to the queue of s, and starts drain if no
// goroutine runs it. It returns the count of updates enqueued, which await
// waits for, or 0 if the update has nothing to deliver, and then adds
// nothing. It runs no code of the program. s.updateMu must be held, so
// that the queue is in update order and a Sync called once the writer
// returns includes its update. Once it has released s.updateMu, the caller
// reports the queue with reportQueue.
//
// At most maxQueue notifications wait behind the run that drain delivers,
// as when an observer is stuck. The update that would wait past them is
// folded with them into one fold, which ends the queue and keeps one
// change and one operation per var. Later updates merge into that fold, in
// constant time per change, until drain takes it. The startup notification
// at the head of the queue is left out of the fold. Neither the writer nor
// enqueue ever waits for delivery, and the queue stays bounded.
func (s *Set) enqueue(changes []stateChange, ops *overrideCall, startup bool) uint64 {
	if len(changes) == 0 && ops == nil {
		return 0
	}
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	n := notification{changes: changes, ops: ops, startup: startup}
	s.enqueued++
	if s.fold != nil {
		s.fold.add(n)
		s.folded++
	} else if start, waiting := s.waiting(); waiting >= s.queueLimit() {
		f := newFold()
		for _, m := range s.queue[start:] {
			f.add(m)
		}
		f.add(n)
		clear(s.queue[start:])
		s.queue = append(s.queue[:start], notification{fold: f})
		s.fold = f
		s.folded += f.updates
		if !s.folding {
			s.folding, s.warnFold = true, true
		}
	} else {
		s.queue = append(s.queue, n)
	}
	if !s.draining {
		s.draining = true
		go s.drain()
	}
	return s.enqueued
}

// waiting returns the index in s.queue of the first waiting notification
// that could be folded (past the startup one at the head), and how many
// there are. s.queueMu must be held.
func (s *Set) waiting() (start, n int) {
	start = s.head
	if start < len(s.queue) && s.queue[start].startup {
		start++
	}
	return start, len(s.queue) - start
}

// queueLimit returns the number of notifications that may wait before
// they are folded: maxQueue, unless a test sets another.
func (s *Set) queueLimit() int {
	if s.hooks != nil && s.hooks.maxQueue > 0 {
		return s.hooks.maxQueue
	}
	return maxQueue
}

// maxIdleQueue is the capacity of the queue, and of the run that drain
// reuses, that a Set keeps while it is idle.
const maxIdleQueue = 64

// drain delivers the notifications of the queue of s with notify, in
// order, and returns once the queue is empty, so that no goroutine is left
// while s is idle. Only one goroutine runs it at a time (s.draining).
//
// Each delivery takes all the notifications waiting when it starts as one
// run, so that a backlog gives each observer one call with the latest
// values rather than one per update (see notify), and the queue holds only
// the updates applied while one run is delivered. A run that takes the
// fold ending the queue takes it whole, so that later updates queue again.
// When a run takes the whole queue, the queue restarts at the beginning of
// its array, so the array does not grow while updates keep coming. The
// startup notification is delivered alone: drain keeps its panics in
// s.startErrs for awaitStartup, unless awaitStartup stopped waiting for
// them (s.startLeft), and logs and reports those of the other runs, and
// those that awaitStartup left (see Set.reportPanics).
//
// After each run, drain counts every update of the run as delivered,
// folded ones included. It ends the folding once delivery has caught up
// (no fold waits and the run held none, or nothing waits at all), so that
// the next fold logs its warning again. It then calls reportQueue.
//
// Sync finds drain by name on the stack of its caller, to refuse to wait
// for itself (see waitError).
func (s *Set) drain() {
	for {
		s.queueMu.Lock()
		if s.head == len(s.queue) {
			s.queue, s.head, s.draining, s.folding = s.queue[:0], 0, false, false
			if cap(s.queue) > maxIdleQueue {
				s.queue = nil // let a burst of updates go
			}
			if cap(s.run) > maxIdleQueue {
				s.run = nil
			}
			s.queueMu.Unlock()
			return
		}
		end := len(s.queue)
		if s.queue[s.head].startup {
			end = s.head + 1
		}
		run := append(s.run[:0], s.queue[s.head:end]...)
		clear(s.queue[s.head:end])
		s.head = end
		if end == len(s.queue) {
			s.queue, s.head = s.queue[:0], 0
			s.fold = nil // taken by run, if it ends the queue
		}
		s.queueMu.Unlock()
		startup := run[0].startup
		errs := s.notify(run)
		if !startup {
			s.reportPanics(errors.Join(errs...), true)
		}
		updates, folded := 0, false
		for _, n := range run {
			updates += n.updates()
			folded = folded || n.fold != nil
		}
		clear(run)
		s.queueMu.Lock()
		s.run = run[:0]
		left := false // the panics of startup, which no Init or Reload waits for
		if startup {
			if left = s.startLeft; left {
				s.startLeft = false
			} else {
				s.startErrs = errs
			}
		}
		s.delivered += uint64(updates)
		if s.fold == nil && (!folded || s.head == len(s.queue)) {
			s.folding = false
		}
		if s.progress != nil {
			close(s.progress)
			s.progress = nil
		}
		s.queueMu.Unlock()
		if left {
			s.reportPanics(errors.Join(errs...), true)
		}
		s.reportQueue()
	}
}

// reportQueue reports the state of the queue of s: a Warn when folding
// starts (see enqueue), once per folding episode (see drain); the updates
// folded since its last report, to MetricsHooks.Folded; and the depth of
// the queue (the updates enqueued and not yet delivered), to
// MetricsHooks.QueueDepth if it changed. It logs and reports the panics of
// the hooks (see Set.reportPanics). The writer calls it once it has
// released s.updateMu, and drain after each run. No lock of s may be held,
// as the logger and the hooks are user code.
//
// One goroutine reports at a time (s.reporting). One that finds another
// reporting leaves the report to it, and that one reports again until it
// has reported the current state. So the calls never overlap, follow the
// changes in order, and the last one gives the current depth.
func (s *Set) reportQueue() {
	s.queueMu.Lock()
	if s.reporting {
		s.queueMu.Unlock()
		return
	}
	s.reporting = true
	for {
		depth := int(s.enqueued - s.delivered)
		report := s.metrics.QueueDepth != nil && depth != s.reported
		folded, warn := s.folded, s.warnFold
		if !report && folded == 0 {
			break
		}
		s.folded, s.warnFold = 0, false
		if report {
			s.reported = depth
		}
		s.queueMu.Unlock()
		if warn {
			s.logger().Warn("midflight: updates folded, delivery is behind", "updates", folded, "waiting", depth)
		}
		if folded > 0 && s.metrics.Folded != nil {
			s.reportPanics(s.hook("Folded", func() { s.metrics.Folded(folded) }), true)
		}
		if report {
			s.reportPanics(s.hook("QueueDepth", func() { s.metrics.QueueDepth(depth) }), true)
		}
		s.queueMu.Lock()
	}
	s.reporting = false
	s.queueMu.Unlock()
}

// await waits until the updates of s up to the count seq (see enqueue)
// have been delivered, and returns nil, or until ctx is done, and returns
// ctx.Err(). It makes the channel it waits on only when it has to wait.
// s.queueMu must not be held.
func (s *Set) await(ctx context.Context, seq uint64) error {
	for {
		s.queueMu.Lock()
		if s.delivered >= seq {
			s.queueMu.Unlock()
			return nil
		}
		if err := ctx.Err(); err != nil {
			s.queueMu.Unlock()
			return err
		}
		if s.progress == nil {
			s.progress = make(chan struct{})
		}
		progress := s.progress
		s.queueMu.Unlock()
		select {
		case <-progress:
		case <-ctx.Done():
		}
	}
}

// awaitStartup waits for seq, the notification of the first successful
// read (0 if there is none), and returns the panics its delivery
// recovered. If ctx is done first, it returns ctx.Err() and records in
// s.startLeft that no one waits for those panics, so that drain logs them
// once it has delivered the notification. No lock of s may be held.
func (s *Set) awaitStartup(ctx context.Context, seq uint64) ([]error, error) {
	if seq == 0 {
		return nil, nil
	}
	err := s.await(ctx, seq)
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if err != nil && s.delivered < seq { // delivered meanwhile: its panics are kept
		s.startLeft = true
		return nil, err
	}
	errs := s.startErrs
	s.startErrs = nil
	return errs, nil
}

// Sync waits until the updates applied before it was called have been
// delivered: their changes logged and reported to [MetricsHooks].Changed
// and the [Set.OnOverride] functions, and the observers called with their
// values or later ones (see "Observing changes" in the package docs). It
// returns nil, at once if nothing waits, or ctx.Err() if ctx is done
// first. A test can call it before it checks what an observer received.
//
// An update folded with later ones is delivered with them, whose changes
// and operations replace its own. Sync does not wait for the updates
// applied after it is called, such as those an observer makes while Sync
// waits, nor for the call that Observe makes once the first call of an
// observer returns (see [Var.Observe]).
//
// While updates wait, Sync returns at once an error that wraps
// [ErrReentrant] if called on the delivery goroutine (by an observer, a
// function of Set.OnOverride or MetricsHooks, or the handler of the
// logger), or by code that an update runs, such as a check.
//
// Sync panics if ctx is nil.
func (s *Set) Sync(ctx context.Context) error {
	if ctx == nil {
		panic("midflight: Sync called with a nil Context")
	}
	s.queueMu.Lock()
	seq, waiting := s.enqueued, s.delivered < s.enqueued
	s.queueMu.Unlock()
	if waiting {
		if err := waitError("Sync called"); err != nil {
			return err
		}
	}
	return s.await(ctx, seq)
}

// A deliverer is an observer of a var or of s (see Var.appendObservers).
type deliverer interface {
	// deliver calls the observer with the current value, unless it has
	// it already, and returns the error of the panic of the call.
	deliver() error
}

// notify delivers run, the notifications that drain found waiting, in
// update order. For each update, it logs the changes, reports the changes
// of value to MetricsHooks.Changed and makes the call of Set.OnOverride; a
// fold gives the latest change of each var and one call per origin (see
// fold.unfold). Then it calls once each observer of the vars whose value
// changed in run (those of the vars, then those of s), collected with one
// lock of s.mu. As an observer gets the current values (see Var.Observe),
// run gives it at most one call. A change of source or origin alone is
// logged but calls no observer.
//
// Only drain calls notify, with no lock of s held, so the notifications
// reach the logger and the program in update order. The startup
// notification comes alone (see drain), and its changes are logged at
// trace level after the observers run (see Init).
//
// notify returns the recovered panics of the observers, of the functions
// of Set.OnOverride and the marshalers of their values (see
// Set.callOverride), of MetricsHooks.Changed and of the marshalers of the
// logged values (see Set.reportPanics). Init fails with those of startup;
// those of other updates are logged.
func (s *Set) notify(run []notification) []error {
	startup := run[0].startup // alone in its run
	var (
		observed []entry         // the vars whose value changed
		indexes  []int           // of the same vars, in s.entries
		errs     []error         // the panics recovered
		changes  int             // of every update of run
		updates  int             // of run, folded ones included
		seen     map[int]bool    // the indexes in indexes, if run holds several notifications
		folded   []*overrideCall // the calls of Set.OnOverride of a folded notification
	)
	if len(run) > 1 {
		seen = make(map[int]bool)
	}
	calls := s.calls[:0]
	for _, n := range run {
		updates += n.updates()
		list := n.changes
		if n.fold != nil {
			list, folded = n.fold.unfold()
		}
		changes += len(list)
		for _, c := range list {
			if !startup {
				if c.kind != noChange {
					if err := c.e.logChange(s.logger(), c); err != nil {
						errs = append(errs, err)
					}
				}
				for _, h := range c.hidden {
					if err := c.e.logHidden(s.logger(), h); err != nil {
						errs = append(errs, err)
					}
				}
			}
			if c.kind != valueChange {
				continue
			}
			b := c.e.common()
			if err := s.metricChanged(b.key, c.e.head(c.st).source); err != nil {
				errs = append(errs, err)
			}
			if seen != nil {
				if seen[b.index] {
					continue
				}
				seen[b.index] = true
			}
			observed = append(observed, c.e)
			indexes = append(indexes, b.index)
		}
		if n.ops != nil {
			errs = append(errs, s.callOverride(n.ops)...)
		}
		for _, c := range folded {
			errs = append(errs, s.callOverride(c)...)
		}
		folded = nil
	}
	if len(observed) > 0 {
		s.mu.Lock()
		for _, e := range observed {
			calls = e.appendObservers(calls)
		}
		observers := s.observers
		s.mu.Unlock()
		for _, o := range observers {
			if o.watches(indexes) {
				calls = append(calls, o)
			}
		}
	}
	if l := s.logger(); l.Enabled(context.Background(), LevelTrace) {
		keys := make([]string, len(observed))
		for i, e := range observed {
			keys[i] = e.common().key
		}
		l.Log(context.Background(), LevelTrace, "midflight: notifying observers", "keys", keys, "changes", changes, "observers", len(calls), "updates", updates)
	}
	for _, o := range calls {
		if err := o.deliver(); err != nil {
			errs = append(errs, err)
		}
	}
	clear(calls)
	s.calls = calls[:0]
	if startup {
		for _, c := range run[0].changes {
			if c.kind == valueChange || c.kind == provenanceChange {
				h := c.e.head(c.st)
				s.trace(context.Background(), "midflight: value loaded", "key", c.e.common().key, "source", h.source, "origin", h.origin)
			}
		}
	}
	return errs
}

// An Observable is a var or a group that [Set.Observe] watches: a
// *[Var][T] or a *[Group][T]. Only this package implements it.
type Observable interface {
	// observed returns the Set of the var or group and the indexes of its
	// vars in Set.entries, or a nil Set if it is nil.
	observed() (*Set, []int)
}

// Observe calls fn with the current Snapshot of s before it returns, then
// with the Snapshot of each update that changes the value of one of vars
// (any var of a group counts), or of any var of s if vars is empty, until
// ctx is done or stop is called. One observer can so react once to values
// changed together:
//
//	cfg.Observe(ctx, func(snap *midflight.Snapshot) {
//		pool.Reconnect(host.In(snap), port.In(snap))
//	}, host, port)
//
// A change of source or origin alone does not call fn. Calls and panics
// follow the rules of [Var.Observe] (see "Observing changes" in the package
// docs): fn runs on the delivery goroutine, and may get a Snapshot that
// holds later updates. fn must return quickly, as it delays every later
// update of s.
//
// Observe panics if ctx or fn is nil, or if a var or group is nil or
// belongs to another Set.
func (s *Set) Observe(ctx context.Context, fn func(*Snapshot), vars ...Observable) (stop func()) {
	if fn == nil {
		panic("midflight: Set.Observe called with a nil function")
	}
	if ctx == nil {
		panic("midflight: Set.Observe called with a nil Context")
	}
	o := &setObserver{all: len(vars) == 0}
	for _, v := range vars {
		var set *Set
		var indexes []int
		if v != nil {
			set, indexes = v.observed()
		}
		switch set {
		case nil:
			panic("midflight: Set.Observe called with a nil var or group")
		case s:
		default:
			panic("midflight: Set.Observe called with a var or group of another Set")
		}
		o.indexes = append(o.indexes, indexes...)
	}
	slices.Sort(o.indexes)
	o.indexes = slices.Compact(o.indexes)
	if ctx.Err() != nil {
		return func() {}
	}
	var last *Snapshot // of the last call, nil before the first
	o.fn, o.starting = fn, true
	o.fail = func(_ *Snapshot, p *PanicError) error { return &Error{Err: p} }
	o.next = func() (*Snapshot, bool) {
		snap := s.Snapshot()
		if last != nil && !o.changed(last, snap) {
			return nil, false
		}
		last = snap
		return snap, true
	}
	s.mu.Lock()
	s.observers = append(slices.Clip(s.observers), o)
	s.mu.Unlock()
	defer s.keepUnread(o)() // Init calls o again if it changes what o watches
	return stopWith(ctx, o.start(s, func() {
		s.mu.Lock()
		s.observers = slices.DeleteFunc(slices.Clone(s.observers), func(x *setObserver) bool { return x == o })
		s.mu.Unlock()
	}))
}

// A setObserver is an observer of Set.Observe, with the vars it watches.
type setObserver struct {
	observer[*Snapshot]
	all     bool  // it watches every var
	indexes []int // of the vars it watches otherwise, in Set.entries, sorted
}

// watches reports whether o watches one of the vars of the given indexes.
func (o *setObserver) watches(indexes []int) bool {
	return o.all || slices.ContainsFunc(indexes, func(i int) bool {
		_, ok := slices.BinarySearch(o.indexes, i)
		return ok
	})
}

// changed reports whether a var that o watches has a new value in snap
// since last, the Snapshot of the previous call. An update delivered after
// a later one, whose call already had its values, thus makes no call.
func (o *setObserver) changed(last, snap *Snapshot) bool {
	differs := func(i int) bool {
		e := snap.entries[i]
		return i < len(last.entries) && e.head(snap.state(i)).version != e.head(last.state(i)).version
	}
	if o.all {
		for c, chunk := range snap.chunks {
			if c < len(last.chunks) && sameChunk(chunk, last.chunks[c]) {
				continue // the same states, or vars that last does not hold
			}
			for i := c << chunkBits; i < min(len(snap.entries), (c+1)<<chunkBits); i++ {
				if differs(i) {
					return true
				}
			}
		}
		return false
	}
	return slices.ContainsFunc(o.indexes, differs)
}

// yamlOptions returns the options of package yaml for the values of s,
// built once from its options.
func (s *Set) yamlOptions() yaml.Options {
	s.optsOnce.Do(func() {
		s.opts = yamlOptions(s.keyNaming(), s.unknownKeys() == IgnoreUnknownKeys, aliasFactor*s.fileLimit())
	})
	return s.opts
}

// yamlOptions returns the options of package yaml for the values of a Set,
// the only way the root package configures package yaml: its key naming,
// whether unknown keys are ignored or rejected, the alias expansion limit
// in bytes (none if aliasLimit is 0), what a null does when merging (it
// deletes a map entry and keeps the value below of a struct field, see
// "Sources and precedence"), the reading of Redacted values (see
// redactedUnmarshaler) and the rejection of integers written with leading
// zeros (see leadingZeros).
func yamlOptions(naming yaml.Naming, ignoreUnknown bool, aliasLimit int64) yaml.Options {
	return yaml.JoinOptions(yaml.KeyNaming(naming), yaml.RejectUnknownKeys(!ignoreUnknown),
		yamltext.WithAliasLimit(aliasLimit), yaml.DeleteNullMapEntries(true), yaml.SkipNullFields(true),
		yaml.WithUnmarshalers(yaml.JoinUnmarshalers(redactedUnmarshaler, leadingZerosUnmarshaler)))
}

// Info describes a var and its current value.
type Info struct {
	// Key is the key of the var, and Usage its usage string, as given to
	// [Set.Define].
	Key   string
	Usage string
	// Value is the current value, or nil if the var is secret. Its slices,
	// maps and pointers are copies, which the caller may modify.
	Value any
	// Text is the current value as text, which every source of text reads
	// back as the same value (see [Var.String]), or "" if the var is
	// secret. Map entries are sorted by key, so the same value always has
	// the same text. A nil value, and a map entry holding nil, which only
	// the program gives (in a default or an override), are null in the
	// text: a source of text then sets nothing, a null field keeps the
	// value below, and a null entry is deleted (see "Sources and
	// precedence" in the package docs). A replace of [Tx.Apply] reads a
	// null value back as nil.
	Text string
	// Source is the source of the current value. When several sources
	// build the value of a struct or map var, Source and Origin name the
	// highest.
	Source Source
	// Origin tells where the value was read from: the file, line and
	// column of a YAML value ("config.yaml:3:9"), the environment
	// variable ("$MYAPP_SERVER_PORT"), the flag ("-server.port") or the
	// origin given to an override, such as "admin". It is empty for
	// defaults.
	Origin string
	// Secret reports a secret var (see [Secret]), whose Value and Text are
	// empty.
	Secret bool
	// Dynamic reports a var whose value may change while the program runs
	// (see [Dynamic]), and RestartRequired a restart-only var whose sources
	// now give another value, which a restart would apply.
	Dynamic, RestartRequired bool
	// Required reports a var that a source other than its default must
	// set (see [Required]).
	Required bool
}

// All returns the current state of the vars of s, in key order, all from
// the same [Snapshot].
func (s *Set) All() iter.Seq[Info] {
	snap := s.Snapshot()
	order := make([]int, len(snap.entries))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		return cmp.Compare(snap.entries[a].common().key, snap.entries[b].common().key)
	})
	return func(yield func(Info) bool) {
		for _, i := range order {
			if !yield(snap.entries[i].info(snap.state(i))) {
				return
			}
		}
	}
}

// validKey reports whether key is a valid var key (see Set.Define).
func validKey(key string) error {
	for name := range strings.SplitSeq(key, ".") {
		if name == "" || name[0] == '-' {
			return fmt.Errorf("midflight: invalid key %q", key)
		}
		if strings.ContainsFunc(name, func(c rune) bool {
			return (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' && c != '-'
		}) {
			return fmt.Errorf("midflight: invalid key %q", key)
		}
	}
	return nil
}

// envName returns the environment variable of key (see WithEnvPrefix).
func envName(prefix, key string) string {
	name := strings.ToUpper(strings.TrimSuffix(prefix, "_") + "_" + key)
	return strings.NewReplacer(".", "_", "-", "_").Replace(name)
}

// unknownEnv returns, sorted, the names of the environment variables with
// the prefix of s that no var reads, never their values, which may be
// secret. Names are cut by truncate and listed once each as cut. It skips
// empty variables and those that Kubernetes sets for its services (see
// serviceLink). It returns none without a prefix, with IgnoreUnknownKeys,
// or with WithLookupEnv, whose function cannot list the variables.
func (s *Set) unknownEnv() []string {
	if s.envPrefix == "" || s.unknownKeys() == IgnoreUnknownKeys || s.lookupEnv != nil {
		return nil
	}
	prefix := envName(s.envPrefix, "")
	s.mu.Lock()
	envs := s.envs // fixed once loaded
	s.mu.Unlock()
	var unknown []string
	for _, kv := range os.Environ() {
		name, value, _ := strings.Cut(kv, "=")
		if _, known := envs[name]; known || value == "" || !strings.HasPrefix(name, prefix) || serviceLink(name, value) {
			continue
		}
		unknown = append(unknown, truncate(name))
	}
	slices.Sort(unknown)
	return slices.Compact(unknown)
}

// warnUnknownEnv logs at Warn each environment variable that the last
// read of the environment found unknown (see unknownEnv).
func (s *Set) warnUnknownEnv() {
	if !s.logger().Enabled(context.Background(), slog.LevelWarn) {
		return
	}
	s.mu.Lock()
	unknown := s.status.unknownEnv // never changed, only replaced
	s.mu.Unlock()
	for _, name := range unknown {
		s.logger().Warn("midflight: unknown environment variable, ignored", "var", name)
	}
}

// warnUnknownKeys logs at Warn each unknown key of the files in keys, with
// its position and the message of the error it would have been.
func (s *Set) warnUnknownKeys(keys []*Error) {
	if len(keys) == 0 || !s.logger().Enabled(context.Background(), slog.LevelWarn) {
		return
	}
	for _, e := range keys {
		args := make([]any, 0, 6)
		if e.Key != "" {
			args = append(args, "key", e.Key)
		}
		s.logger().Warn("midflight: unknown key, ignored", append(args, "origin", e.Origin, "err", e.Err)...)
	}
}

// serviceLink reports whether the environment variable name=value is one
// that Kubernetes sets in the containers of a namespace for each service
// (its service links, on by default). For a service my-svc, they are
// MY_SVC_SERVICE_HOST, MY_SVC_SERVICE_PORT, MY_SVC_SERVICE_PORT_NAME for a
// named port, MY_SVC_PORT=tcp://ip:port, and MY_SVC_PORT_80_TCP=tcp://ip:80
// with its _PROTO, _PORT and _ADDR.
func serviceLink(name, value string) bool {
	switch {
	case strings.HasSuffix(name, "_SERVICE_HOST"), strings.HasSuffix(name, "_SERVICE_PORT"), strings.Contains(name, "_SERVICE_PORT_"):
		return true
	case strings.HasSuffix(name, "_PORT") &&
		(strings.HasPrefix(value, "tcp://") || strings.HasPrefix(value, "udp://") || strings.HasPrefix(value, "sctp://")):
		return true
	}
	for rest := name; ; {
		_, after, found := strings.Cut(rest, "_PORT_")
		if !found {
			return false
		}
		rest = after
		port, after, _ := strings.Cut(after, "_")
		proto, suffix, _ := strings.Cut(after, "_")
		if port != "" && strings.Trim(port, "0123456789") == "" && (proto == "TCP" || proto == "UDP" || proto == "SCTP") &&
			(suffix == "" || suffix == "PROTO" || suffix == "PORT" || suffix == "ADDR") {
			return true
		}
	}
}

// validEnvName reports whether name is a portable environment variable
// name: ASCII letters, digits and underscores, not starting with a digit.
func validEnvName(name string) bool {
	if name == "" || name[0] >= '0' && name[0] <= '9' {
		return false
	}
	return !strings.ContainsFunc(name, func(c rune) bool {
		return (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_'
	})
}

// supported returns an error if values of type t can never be read from
// YAML or text.
func supported(t reflect.Type) error {
	switch unwrapType(t).Kind() {
	case reflect.Chan, reflect.Func, reflect.UnsafePointer, reflect.Complex64, reflect.Complex128:
		if !isTextType(t) {
			return fmt.Errorf("values of type %v cannot be read", t)
		}
	}
	return nil
}

// maxErrors is the number of errors that Init and Reload report at most,
// and collect per file, so that a file with many unknown keys cannot make
// a huge error.
const maxErrors = 100

// An errorList collects up to maxErrors errors and counts the others.
// Joined errors are added one by one, so that err returns one level of
// errors, each an *Error except the count of the others. The errors past
// the cap that hold a panic are kept with the count, so that every panic
// is reported (see Set.reportPanics).
type errorList struct {
	errs   []error
	more   int
	panics []error // past the cap
}

func (l *errorList) add(err error) {
	if err == nil {
		return
	}
	if j, ok := err.(interface{ Unwrap() []error }); ok { // the errors of a file, one each
		for _, err := range j.Unwrap() {
			l.add(err)
		}
		return
	}
	if m, ok := err.(*moreErrors); ok {
		l.more += m.n
		l.panics = append(l.panics, m.panics...)
		return
	}
	if len(l.errs) < maxErrors {
		l.errs = append(l.errs, err)
		return
	}
	l.more++
	if _, ok := panicOf(err); ok {
		l.panics = append(l.panics, err)
	}
}

// moreErrors is the count of the errors that an errorList does not report,
// with those of them that hold a panic, which it does not show either.
type moreErrors struct {
	n      int
	panics []error
}

func (e *moreErrors) Error() string { return fmt.Sprintf("midflight: and %d more errors", e.n) }

func (l *errorList) len() int { return len(l.errs) + l.more }

// err returns the errors joined, or nil if there are none.
func (l *errorList) err() error {
	if l.more > 0 {
		return errors.Join(append(slices.Clip(l.errs), &moreErrors{l.more, l.panics})...)
	}
	return errors.Join(l.errs...)
}

// A node is a node of the tree of keys, whose leaves are the vars at their
// keys and old keys (see Alias). It follows the nesting of the mappings in
// the files.
type node struct {
	entry    entry
	alias    string // the old key of entry that the node is, or "" for its key
	children map[string]*node
}

// name describes n, a leaf, for messages.
func (n *node) name() string {
	if n.alias != "" {
		return fmt.Sprintf("old key %q of key %q", n.alias, n.entry.common().key)
	}
	return fmt.Sprintf("key %q", n.entry.common().key)
}

func (n *node) insert(key string, e entry) error { return n.insertAs(key, "", e) }

// insertVar inserts e at its key and its old keys, aliases. It changes
// nothing if it fails.
func (n *node) insertVar(key string, e entry, aliases []aliasKey) error {
	if err := n.insert(key, e); err != nil {
		return err
	}
	for i, a := range aliases {
		if err := n.insertAs(a.key, a.key, e); err != nil {
			n.remove(key)
			for _, a := range aliases[:i] {
				n.remove(a.key)
			}
			return err
		}
	}
	return nil
}

// insertAs inserts e at key, its key, or its old key alias if not empty.
// It changes nothing if it fails.
func (n *node) insertAs(key, alias string, e entry) error {
	what := fmt.Sprintf("key %q", key)
	if alias != "" {
		what = fmt.Sprintf("old key %q of key %q", alias, e.common().key)
	}
	for name := range strings.SplitSeq(key, ".") {
		if n.entry != nil {
			return fmt.Errorf("midflight: %s is inside the value of %s", what, n.name())
		}
		if n.children == nil {
			n.children = make(map[string]*node)
		}
		child := n.children[name]
		if child == nil {
			child = new(node)
			n.children[name] = child
		}
		n = child
	}
	switch {
	case n.entry != nil && alias == "" && n.alias == "":
		return fmt.Errorf("midflight: key %q defined twice", key)
	case n.entry != nil:
		return fmt.Errorf("midflight: %s conflicts with %s", what, n.name())
	case n.children != nil:
		return fmt.Errorf("midflight: %s is a prefix of other keys", what)
	}
	n.entry, n.alias = e, alias
	return nil
}

// remove removes the leaf at key, inserted last, and the inner nodes that
// lead only to it.
func (n *node) remove(key string) {
	name, rest, inner := strings.Cut(key, ".")
	child := n.children[name]
	if inner {
		child.remove(rest)
	} else {
		child.entry, child.alias = nil, ""
	}
	if child.entry == nil && len(child.children) == 0 {
		delete(n.children, name)
	}
	if len(n.children) == 0 {
		n.children = nil
	}
}

// find returns the node of the key path below n, or nil if there is none.
func (n *node) find(path string) *node {
	for name := range strings.SplitSeq(path, ".") {
		if n = n.children[name]; n == nil {
			return nil
		}
	}
	return n
}

// secret returns the key of a secret var at or below n, or "" if there is
// none.
func (n *node) secret() string {
	if n.entry != nil {
		if b := n.entry.common(); b.secret {
			return b.key
		}
		return ""
	}
	for _, name := range slices.Sorted(maps.Keys(n.children)) {
		if key := n.children[name].secret(); key != "" {
			return key
		}
	}
	return ""
}
