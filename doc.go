// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

// Package midflight reads typed configuration values from YAML files,
// environment variables, command-line flags and defaults in code, and lets
// them change while the program runs.
//
// A [Set] holds the vars. [Set.Define] adds a [Var] with a key, a default
// (whose type is the type of the var) and a usage string. A program defines
// its vars, parses its flags, calls [Set.Init], then runs its updaters:
//
//	cfg := midflight.New(midflight.WithEnvPrefix("MYAPP"), midflight.WithFlags(flag.CommandLine),
//		midflight.WithFilesFlag("config"), midflight.WithOptionalFiles("/etc/myapp/config.yaml"),
//		midflight.WithLogger(logger))
//	port := cfg.Define("server.port", 8080, "HTTP listen port", midflight.Between(1, 65535))
//	timeout := cfg.Define("server.timeout", 5*time.Second, "request timeout", midflight.Positive(), midflight.Dynamic())
//	token := cfg.Define("api.token", "", "API token", midflight.Secret())
//
//	flag.Parse()
//	if err := cfg.Init(ctx); err != nil { // reads the files of -config, $MYAPP_CONFIG or WithOptionalFiles
//		log.Fatal(err)
//	}
//	go func() {
//		if err := cfg.Run(ctx, midflight.Watch(0), midflight.Signal(syscall.SIGHUP)); err != nil {
//			logger.Error("config updaters stopped", "err", err)
//		}
//	}()
//	srv := &http.Server{Addr: fmt.Sprintf(":%d", port.Load())}
//
// The sections below state the rules that the whole API shares.
//
// # Sources and precedence
//
// A var takes its value from the highest of its sources that gives one, in
// this order (see [Source]): Default < File < Env < Flag < Override.
//
//   - File: the YAML files (see "Files"), a later one winning. The key
//     "server.port" is port in the mapping server.
//   - Env: with [WithEnvPrefix]("MYAPP"), MYAPP_SERVER_PORT: the prefix and
//     the key in upper case, dots and dashes as underscores, or the name
//     given with [EnvVar]. An empty variable is ignored. Init warns about
//     the variables with the prefix that no var reads.
//   - Flag: -server.port (see [WithFlags]), if set.
//   - Override: a value set by the program (see "Overrides and clusters").
//
// Every update resolves each var again from all of its sources, so the
// order of events does not matter: a flag keeps winning over a reloaded
// file, and clearing an override reveals the source below. Init reads the
// environment and the flags once. The files are read again by each reload.
// [Var.Info] and [Set.All] name the source and origin of each value.
//
// A null (null, ~ or a node tagged !!null) sets nothing, as an empty
// variable or a key with no value does, so the source below applies:
//
//   - A key of a file whose value is null leaves the var as the files
//     before it, or the default, give it.
//   - An environment variable, a flag or a [Tx.Patch] whose whole text is
//     null gives the var no value. The patch clears the override, as
//     [Tx.ClearOverride] does. A var read from text as it is, such as a
//     string, takes the text null as it is.
//   - A null field of a struct merged onto the value below keeps the value
//     below, and a null map entry is deleted (see below).
//
// So a null never sets a [Required] var. To set a zero value, write it: 0,
// "", false or []. A struct or a map merges, so {} keeps the value below:
// write each field, or delete each entry with null. A pointer or an
// interface that a source sets is set back to nil only by [Var.Override]
// or [Tx.Override] with nil, or by the replace of [Tx.Apply] that reports
// such an override.
//
// Environment variables, flags and [Tx.Patch] read text the same way, as
// YAML, but for the commas of lists: 8080 is a number, 5s a duration,
// [a, b] a list, {x: 1} a mapping.
//
//   - Strings and [encoding.TextUnmarshaler] types take the text as it is.
//   - A bool also takes the forms of strconv.ParseBool: 1, 0, t, f, T and
//     F, as in -debug=1. Files take only the YAML true and false.
//   - In an environment variable or a patch, a list of simple values may
//     also be written a, b. Text that starts with "[" is a YAML list,
//     unless it is invalid YAML, as in [::1]:7970, [::2]:7970. [] is the
//     empty list.
//   - The flag of a list takes one item, commas included, unless its text
//     is a YAML list. It may be repeated to add items: -tag a -tag b,c
//     -tag [d, e] gives a, "b,c", d and e. An occurrence that is null adds
//     no item, so the flag sets nothing if every occurrence is null, and
//     -tag [] gives the empty list.
//   - A [KeyValues] takes one KEY=VALUE pair per text, or a YAML list.
//
// The sources of a struct or a map, or a pointer to one, merge as in a JSON
// merge patch (RFC 7386). Each file is read onto the files before it (or
// the default), the environment onto the files, a flag onto the
// environment, and a patch onto all of them:
//
//   - Structs and maps merge at every depth. A [KeyValues] merges its pairs
//     by key, also across the occurrences of its flag.
//   - Lists and other values, interfaces included, replace the value below.
//   - A null deletes a map entry. A null field, or a field with no value
//     (port: with nothing after it), keeps the value below. A struct that
//     a list replaces starts from its zero value, so its null fields are
//     zero.
//   - When the files change, the environment, the flags and the patches are
//     read again onto them, so a patch of the port keeps the host of the
//     files. [Var.Override] replaces the whole value instead.
//
// # Restart-only and dynamic vars
//
// A var is restart-only unless it is given [Dynamic]. Once the sources have
// been read successfully, its value no longer changes:
//
//   - A reload that would change it logs at Warn that a restart is required,
//     and reports it in [Info].RestartRequired and [Status].RestartRequired.
//   - [Var.Override], and [Var.ClearOverride] of an override made before
//     Init, return an error that wraps [ErrRestartOnly]. So does an override
//     made while Init runs, if Init applies first.
//
// A Dynamic var follows reloads and overrides, so the program reads it where
// it uses it. An override made after Init is temporary: a restart loses it,
// while the program makes those made before Init again. So the values that
// a restart would apply may differ from the running ones, as restart-only
// vars also ignore their new sources. Reloads check those values too (see
// "Checks").
//
// # Before Init
//
//   - [Set.Define] and [Set.Bind] panic once Init has been called or the
//     flags are parsed. [Set.Check] and [Group.Check] panic once Init has
//     been called. Init fails if the flags are not parsed, or if called
//     twice.
//   - Until Init, every var has its default. Init warns about each var read
//     before it, by Load, [Group.Load] (for each field), [Ref.Load] or In,
//     whose value it changes. The reads of checks during Init, and of the
//     first call of a [Set.Observe] observer, do not count. Only
//     [Status].Loaded reports a missing Init.
//   - Flags and overrides given before Init are checked with the checks of
//     their var, then staged. A later override or clear of a var only
//     changes what Init applies for it.
//   - The flag or [Tx.Patch] text of a struct or map var is read when given,
//     so an invalid text fails at once. Init reads it again onto the files
//     and checks it, so its later errors are those of Init.
//   - Init applies the staged values with the files and the environment as
//     one update: the Set checks and each observer run once.
//   - The overrides made before Init are part of startup, which a restart
//     makes again. [Set.OnOverride] does not report them, and
//     [Set.Overrides] returns nil before Init.
//
// A failed Init changes nothing, but counts as called: a second Init
// returns an error, and the staged values are kept. Until a read succeeds,
// Reload and the updaters read everything that Init reads, and apply it as
// Init does, staged values included. Init and Reload stop when their
// context is done, even in a hung file read, with an error that wraps
// ctx.Err(). A cancelled Init is a failed Init, unless it had applied its
// values and was waiting for their observers: the values then stay
// applied, and its error says so (see "Observing changes").
//
// # Checks
//
// Var checks are options of Define: [Check], [Between], [Min], [Max],
// [Positive], [NonNegative], [NotEmpty], [OneOf] and [OrZero].
//
//   - They take values of the type of their var. Otherwise Define panics
//     with the code to write, such as Between(1.0, 100.0) for a float64.
//   - They run in order on every value from every source, before it is
//     applied. Define panics if the default fails one.
//   - Those of a struct or map var run on its merged value, at Init and
//     whenever the files change.
//
// [Required] makes Init fail unless a source other than the default sets
// the var, with an error that wraps [ErrRequired]. Every later update keeps
// the rule, also for the values of a restart. The checks never run on the
// default of a Required var. Required is about the source, not the value:
// add NotEmpty to refuse an empty value, or wrap the checks in OrZero, which
// skips them for the zero value, to let a source turn the setting off.
//
// Set checks validate vars that depend on each other. [Group.Check] gets
// the struct of a group: prefer it, as it cannot read the running values by
// mistake. [Set.Check] gets the [Snapshot] of the update, and must read each
// var with In. The Set checks run at Init and on every update (once per
// [Set.Update]), after the var checks, in order, one update at a time. If
// one fails, the update fails with all their errors and changes nothing.
// Each error names the vars that its check read from a source other than
// the default, with their origins.
//
// A Group.Check reads every field of its group, at any depth. For a config
// tree bound by one [Set.Bind], check each section with the Check of its
// own group, from [Group.Section]: it reads only that section, so its
// errors start with the key of the section ("midflight: satori: ..."),
// and are redacted only if that section has a secret field. Check rules
// that span sections with Set.Check, reading the fields with [Ref.In].
//
//   - Skipping: an update skips a check if no var that it read with In in
//     its last run, which passed, changes. So a check must be deterministic,
//     and read what it checks only with In. A check that read no var, or
//     that failed, runs on every update, and every check runs on the first
//     successful read.
//   - Load: [Var.Load], [Ref.Load] and Group.Load return the running
//     values, not those of the update. A check that calls them on a var of its Set fails the
//     update, at Init and in every later run that takes the branch that
//     calls them, with an error that names the vars it loaded and shows no
//     value. Only the calls made by the goroutine that runs the check
//     count: the reads of other goroutines meanwhile, such as the checks
//     of another Set, are not mistaken for it. A check that needs the
//     running values reads [Set.Snapshot], and the same vars with In. The
//     vars of another Set are not part of the update, so a check may Load
//     them.
//   - Restart: a reload (Reload, Watch, Signal) also runs every Set check
//     on the values that a restart would apply: the sources as they are now
//     (a restart-only var takes its new value), the overrides made before
//     Init, with their patch texts read again onto the sources, and none
//     made after Init. These errors start with "after a restart: ".
//     Overrides cannot change those values, so they are checked on the
//     running ones only.
//   - Retry: Watch reads a version of the files that a Set check refused
//     again when an override is made or cleared, or a file changes.
//
// A check that panics fails the update. A Set check runs while its update
// holds the lock of the updates, so one that changes values or reloads gets
// [ErrReentrant]. The var checks of the values of the files and the
// environment run while a reload reads them, before it takes that lock:
// one that reloads gets ErrReentrant, and one that makes an override
// applies it before the reload. The errors of checks that read a secret with In, or that
// get a group with a secret field, are redacted, so an admin endpoint may
// return the error of an override to its client (see "Secrets" for what is
// not protected).
//
// # Reading values
//
// [Var.Load] is one atomic load: call it where the value is used. A
// [Snapshot] ([Set.Snapshot], also one atomic load) holds all the values of
// one update or none. Read them with In, which panics for a var that is not
// in the Snapshot. [Group.Load] reads a group from one Snapshot.
//
// Reads return copies: the slices, maps and pointers that Load, In, Info,
// [Set.All], a group or an observer return belong to the caller. Values that
// need no copy, such as numbers, are read without allocating. The copy
// follows the exported structure of the value, and copies unexported fields
// as they are. The values given to the Set, such as a default or an
// override, are copied too.
//
// The Set calls no Clone or Equal method of a value by itself. A type that
// keeps its state in unexported fields, such as *tls.Config, needs a copy
// function from [WithClone]: Define and Bind panic for a type with a Clone
// method and unexported fields that has none. An update changes a value only
// if it differs, by reflect.DeepEqual or the function of [WithEqual]. The
// exceptions: a time.Time var is compared with its Equal method, a float
// NaN equals NaN, and a [Redacted] is compared by the value it holds.
//
// # Observing changes
//
// An observer gets the current value before Observe returns, then each
// change, until its context is done or stop is called. [Var.Observe] gets a
// [Change], [Set.Observe] the Snapshot of each update that changes the vars
// it watches (any var if none is given), and [Group.Observe] the struct of
// a group.
//
// An update returns once its values are applied. One goroutine of the Set,
// which runs only while there is work, then delivers the updates in the
// order they were applied: to the logs, [MetricsHooks].Changed, the
// [Set.OnOverride] functions, then the observers.
//
//   - Observers get states, not operations: only changes of value, always
//     with the current value, never an older value after a newer one.
//   - The updates that wait while others are delivered come as one run: each
//     is logged and reported to Changed and OnOverride, then each observer
//     is called at most once, with the latest values. Values changed
//     together, as by one Reload, also give one call.
//   - Past 1024 waiting updates, later ones are folded into one, so writers
//     never wait and memory stays bounded by the number of vars. A fold
//     keeps the latest change of each var, and its latest override
//     operation, delivered in one OnOverride call per origin. The logs and
//     Changed then get one change per var. The Set logs a warning, once
//     per episode, and calls MetricsHooks.Folded.
//   - The calls of one observer never overlap. An observer may change vars,
//     but must return quickly, as it delays every later update of its Set.
//
// [Set.Init] waits until its values are delivered and returns the panics of
// their observers, so an observer must not wait for Init. If the context of
// Init is done first, Init returns an error that wraps ctx.Err() and says
// that the config was applied but its observers had not finished; the
// panics of those observers are then logged, not returned. [Set.Sync] waits
// for the updates applied before it. While updates wait to be delivered,
// Sync returns an error that wraps [ErrReentrant] if called on the
// delivering goroutine or by code that an update runs.
//
// # Overrides and clusters
//
// An override sets a value at runtime with the highest precedence.
// [Var.Override] replaces the whole value, and [Var.ClearOverride] reveals
// the sources below. [Set.Update] makes and clears the overrides of several
// vars as one update, all or none, with one run of the Set checks: use it
// for vars that a Set check ties together. Its [Tx] also reaches vars by
// key. [Tx.Patch] reads text as the environment does; for a struct or a map,
// it merges onto the sources below, again whenever the files change.
//
// An override waits only for the updates in progress, which run checks but
// read no file: a reload reads its files before it takes the lock of the
// updates, so a file read that hangs, as on a stalled network file system,
// delays no override. Its context bounds that wait: an override whose
// context is done first applies nothing and returns an error that wraps
// ctx.Err(), so an admin endpoint may pass the context of its request.
//
// Each change has an origin, such as "admin" (see [Info].Origin). It is
// free text, not authenticated: an application that takes it, or the text
// of an override, from a request must authenticate the request, check the
// origin and limit the size of the text. An override that makes the values
// fail a check makes every reload fail, naming the override, until it is
// cleared.
//
// The nodes of a cluster replicate their overrides:
//
//   - [Set.OnOverride] reports each update after Init that makes or clears
//     overrides, as [OverrideOp] values, in the order of the updates.
//   - A node replays them in one Update with [Tx.Apply], under an origin
//     such as "peer:"+sender, so that it does not send them back.
//   - A node that joins gets the current overrides with [Set.Overrides].
//   - The last operation applied wins: there are no versions or clocks.
//     Ordering concurrent overrides of several nodes is up to the cluster.
//   - When updates are folded (see "Observing changes"), a call holds the
//     latest operation of each var of one origin: a clear after an
//     override folds to the clear, an override after a clear to the
//     override. Replayed, it may give a combination of values that no node
//     had, which a check may refuse. Resync the peers with Set.Overrides
//     then.
//   - A replace carries the whole value as [Info].Text gives it, but with
//     secrets revealed: a nil map entry is null, and fields that YAML does
//     not encode (yaml:"-") are left out. [Tx.Apply] reads it onto no
//     value, so its null, that of a nil value, gives nil.
//   - The operations of a secret var carry its value. Never log them, and
//     send them over an encrypted transport only.
//
// # Files
//
// [WithFiles] names files that must exist, and [WithOptionalFiles] files
// that may be missing. A later file takes precedence, also across several
// of these options:
//
//	cfg := midflight.New(midflight.WithFiles("/etc/myapp/config.yaml"),
//		midflight.WithOptionalFiles("/etc/myapp/local.yaml"))
//
// [WithFilesFlag] lets a repeated flag, or an environment variable, name
// other files, which must exist. They replace the files of the code.
// [Set.Files] returns the files that Init reads. [WithFS] reads them, and
// those of [EnvFile], in an [io/fs.FS]. Errors name a file by its path as
// given.
//
// A file holds at most one YAML document, whose top level is a mapping. It
// is read with the YAML 1.2 core schema, and errors give hints for the
// usual mistakes:
//
//   - yes, no, on and off are strings.
//   - There are no merge keys: a plain << key is an error at every read,
//     wherever it is and whatever the policy for unknown keys, as it is in
//     the text of the other sources. Repeat the keys, or split the config
//     into several files. A quoted '<<' is an ordinary key.
//   - Kinds are strict: quote text that looks like a number.
//   - Integers with leading zeros, such as 0644, are refused: write 0o644.
//
// A file is found through symbolic links. It holds at most 4 MiB (see
// [WithMaxFileSize]), and its aliases may expand to four times that. An
// alias must not copy the value of a secret var. File permissions are not
// checked. A file must be a regular file, except at Init: a named pipe or
// a character device, as in -config <(gen-config) or -config /dev/stdin,
// is read once, to its end. Later reads keep its content, and [Watch]
// does not poll it, so its values change only with a restart.
//
//   - A named pipe made with mkfifo that no writer has opened yet is read
//     once a writer opens it, as other programs read one. Init waits for
//     the writer until its context is done, then fails with the error of
//     its context, so a pipe that never gets a writer blocks an Init whose
//     context is never done. The next read waits for a writer again.
//   - A pipe is opened only once: if Init stops while it reads one, the
//     read goes on, and the next read waits for it and gets what it gives.
//     Without a size limit, that read stops with Init instead, and every
//     later read fails, until a restart.
//
// A directory, a socket or another kind of file is an error, and so are
// pipes and devices in the file system of [WithFS] and the files of
// [EnvFile].
//
// An unknown key names no var nor struct field. [WithUnknownKeys] sets the
// policy, and the errors wrap [ErrUnknownKey]:
//
//   - [RejectUnknownKeysOnReload], the default. Startup (the first read that
//     succeeds) lists them in [Status].UnknownKeys and logs them at Warn, so
//     an older binary starts on files written for a newer one. A later
//     reload fails only on a key that the last successful read did not have
//     (the same key in the same file), such as a typo in an edited file. The
//     keys it accepts are not logged again.
//   - [RejectUnknownKeys]: errors, at Init too.
//   - [WarnUnknownKeys]: warnings, each logged once while it stays.
//   - [IgnoreUnknownKeys]: ignored, and unknown environment variables too.
//
// [Alias] keeps the old key of a renamed var working, and reports each use
// in [Status].DeprecatedKeys and at Warn.
//
// # Config structs
//
// [Set.Bind] defines a var for each setting of a plain struct, at any
// depth, so that a package can take its settings without importing
// midflight. It returns a [Group], which reads the struct with
// [Group.Load] or [Group.In], one field with [Group.Ref], the var of a
// field given with Field with [Group.Var], and one section, as a Group of
// its own, with [Group.Section].
//
//   - A field whose type is a struct, or a pointer to one, is a section:
//     Bind binds its fields by the same rules, under its key, and its usage
//     tag is its heading in the help. A struct that reads itself, such as
//     time.Time or a type with an UnmarshalText method, a [Redacted] and a
//     type copied by a [WithClone] function are not sections; neither are
//     maps, slices and interfaces. The fields of a nil section pointer have
//     their zero values as defaults.
//   - A field is a setting if it is given with [Field], with its usage and
//     options, or if it has a usage tag. Every other exported field needs
//     [Skip] or the yaml tag "-", so a field added later cannot be left out
//     unnoticed. Field and Skip take a field at any depth, such as
//     &def.Pool.MaxConns. A section given with Field is one var; one given
//     with Skip is not a setting.
//   - The key of a field is the prefix, its sections and its name, joined
//     by dots, each the name in the yaml tag or the Go name in snake case:
//     MaxConns in the section Pool of the prefix db is db.pool.max_conns.
//     [WithKeyNaming] sets another [KeyNaming]. An embedded struct without
//     a yaml name is inlined, as in the files: its fields have the keys of
//     fields of the struct that embeds it.
//   - A field bound from its tag alone has no options, so it is
//     restart-only. Group.Ref reads it; Group.Var cannot return its var.
//   - The old keys of an [Alias] given to Field are relative to the
//     field's section, as its key is.
//
// For example:
//
//	type Config struct { // in package db
//		URL     string        `yaml:"url" usage:"database URL"`
//		Timeout time.Duration `usage:"query timeout"`
//		Pool    *PoolConfig   `usage:"Connection pool."`
//		Dialer  Dialer        // set by the program
//	}
//
//	type PoolConfig struct {
//		MinConns int `usage:"fewest open connections"`
//		MaxConns int `usage:"most open connections"`
//	}
//
//	def := db.Config{URL: "postgres://localhost/app", Timeout: 5 * time.Second, Pool: &db.PoolConfig{MaxConns: 10}}
//	dbCfg := cfg.Bind("db", &def,
//		midflight.Field(&def.URL, "", midflight.NotEmpty()), // the usage of the tag
//		midflight.Field(&def.Timeout, "", midflight.Positive(), midflight.Dynamic()),
//		midflight.Field(&def.Pool.MaxConns, "", midflight.Positive()),
//		midflight.Skip(&def.Dialer),
//	)
//	dbCfg.Check(db.Config.Validate) // fields that depend on each other
//	dbCfg.Section(def.Pool).Check(db.PoolConfig.Validate) // "midflight: db.pool: ..."
//	pool := db.Open(dbCfg.Load) // Open takes a func() db.Config
//
// This defines db.url, db.timeout, db.pool.min_conns and
// db.pool.max_conns. The package gets the method value dbCfg.Load, a
// func() Config with no midflight type, and calls it each time it uses
// the settings. Each read returns a new struct, sections included, which
// the caller may change; a struct passed once is a copy, which never sees
// a later change. [Group.Check] is the way to check fields that depend on
// each other (see "Checks"). The Check of the group of a section reads
// only that section, so its errors start with its key and are not
// redacted for a secret field of another section: check each section of
// a tree bound whole that way. A check of the Set that compares fields of
// several sections reads them with Ref.In.
//
// A struct may also be one var made by Define. Its checks see the whole
// struct, and its environment variable and flag take YAML mappings.
//
// # Updaters
//
// An [Updater] changes values in response to outside events. [Set.Run] runs
// updaters, after Init, until its context is done or one fails. [Signal]
// reloads on a signal such as SIGHUP. [Watch] polls the files (every 2s by
// default) and reloads them when they change, Kubernetes ConfigMaps
// included. Kubernetes takes up to a minute or more to update a ConfigMap
// volume, so the default interval is rarely what delays a change there;
// local development and tests may poll every 100ms.
//
// A failed reload is logged and keeps the values; it does not stop the
// updater. A reload in progress stops with the context of its updater.
// Reloads run one at a time, from the read of their files to the update
// that applies them, so the newest files win. A reload reads the files
// before it takes the lock of the updates, so overrides do not wait for
// it; those made meanwhile apply before it, and it applies over them.
// Programs may write their own updaters, or serve an admin endpoint (see
// the handler example).
//
// # Secrets
//
// A [Secret] var never shows its value in the output of midflight: the
// logs, the errors (also of the checks that read it), [Var.String] and
// %#v, [Info], [Set.All], the help, its flag, [Status] or recovered panics.
// A [Redacted] value also keeps it out of the program's own output: it
// prints, logs and encodes as "[redacted]", and a var of type Redacted is
// secret. So a program can log a whole config struct:
//
//	type Config struct {
//		URL      string                     `usage:"database URL"`
//		Password midflight.Redacted[string] `usage:"database password"`
//	}
//
//	c := dbCfg.Load()
//	logger.Info("connecting", "db", c) // db="{URL:postgres://db/app Password:[redacted]}"
//	pool := db.Open(c.URL, c.Password.Reveal())
//
// What is not protected:
//
//   - Load, In and observers return the value.
//   - The operations of [Set.OnOverride] and [Set.Overrides] carry it as
//     text, for other nodes. Never log them, and send them encrypted.
//   - A Set check that reads it through Set.Snapshot, or from another Set,
//     must not show it in its error. One that reads it with Load fails
//     with an error that does not show it (see "Checks").
//   - Only a whole var is secret: a struct with a secret field must be
//     secret, or hold the field as a Redacted.
//   - The flag package quotes invalid flag values in its errors.
//   - Other users may see the command line, and the owner the environment.
//     Read secrets from files: with [EnvFile], or from a YAML file that
//     [Watch] reloads for one that rotates, as EnvFile is read once.
//
// # Errors and panics
//
// An update that fails changes nothing. Init and Reload return all their
// problems, at most 100 then a count, joined; each is an [*Error] with its
// key, source and origin, and [Errors] lists them. Text quoted from files
// is escaped and cut to 100 bytes, so a file cannot forge log lines. Test
// with errors.Is for [ErrRequired], [ErrRestartOnly], [ErrUnknownKey], the
// context errors, and [ErrReentrant]: a call that would deadlock, waiting
// for the code that made it, returns it at once and changes nothing.
//
// Every update (Init, Reload, Watch, Signal, Var.Override,
// Var.ClearOverride, Set.Update, a flag, an updater) recovers the panics of
// the code of the program that it runs: checks, [WithEqual] and [WithClone]
// functions, unmarshalers, marshalers formatting values for the logs,
// observers, OnOverride functions and [MetricsHooks] functions. Each
// becomes a [PanicError], with its stack, in an *Error:
//
//   - Before the values are applied, as in a check, an Equal function or an
//     unmarshaler, it fails the update as a failed check does. A reload
//     reports it as it reports an invalid value.
//   - After, as in an observer, an OnOverride function or a MetricsHooks
//     function, the values stay applied. Init returns the panic, so a bug
//     shows at startup. After Init, the goroutine that made the call logs it
//     at Error with its stack (the delivering goroutine, or that of Observe
//     for the calls it makes), and the update succeeds. The other observers
//     run, and the one that panicked keeps receiving changes. It is not an
//     error of the sources in [Status].
//   - A marshaler that panics while an update logs a value leaves
//     "[marshaler panicked]" in the record (see [PanicMarshal]).
//   - Each is reported once to MetricsHooks.Panicked. For a secret var, its
//     value and stack are removed.
//
// Reads return no error, so their panics (of WithClone functions or
// marshalers, in Load, In, Info or String) reach the caller. So do those of
// the function given to [Set.Update], the handler of the logger, [WithFS]
// and [WithLookupEnv].
//
// # Status, metrics and logs
//
// [Set.Status] tells whether the values are up to date with the sources,
// for health checks. [WithMetricsHooks] reports reads, changes, rejected
// updates, recovered panics and the delivery queue to any metrics library.
//
// A Set logs with [log/slog] to the logger of [WithLogger]: the changes at
// Info, the problems at Warn and Error, and its work at [LevelTrace], whose
// records show no values. Each entry of Status.UnknownEnv, UnknownKeys and
// DeprecatedKeys is logged at Warn when it first appears. The delivering
// goroutine logs the changes, in order. Without WithLogger, a Set sends its
// Warn and Error records to [slog.Default], as it is when each record is
// written, and drops the others. A program that builds its logger from its
// configuration gives it to [Set.SetLogger] after Init: each record goes
// to the logger of the Set at the time it is written, and SetLogger(nil)
// brings back the default.
//
// # Help and auxiliary commands
//
// [Set.PrintDefaults] writes the help of the vars and flags, under the
// headings of their sections, which show the usage tags of the sections
// of [Set.Bind]. A command that
// needs a few settings, such as a health probe, defines them in a small Set
// of its own that reads the [Set.Files] of the program with
// [IgnoreUnknownKeys], so that other invalid settings cannot fail it (see
// the auxiliary command example).
//
// # Testing
//
// [WithLookupEnv] gives a Set its own environment, and [WithFS] its own
// files, such as a [testing/fstest.MapFS]. Tests then run in parallel,
// without t.Setenv or temporary files. With WithLookupEnv, a Set cannot
// list unknown environment variables.
package midflight
