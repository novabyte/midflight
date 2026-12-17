# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html). Until v1.0.0, a minor release may change the API; each such change is listed under Changed or Removed and starts with **Breaking:**.

## [Unreleased]

### Added

- JSON config files are supported: `WithFiles("config.json")` reads a JSON file as YAML, since YAML 1.2 is a superset of JSON, with the same precedence, merging, reloads and errors as a YAML file. "Files" in the package docs lists where it differs from `encoding/json`: keys come from `yaml` tags or `WithKeyNaming`, not `json` tags, a duration is a string with a unit such as `"30s"`, not nanoseconds, and a duplicate key is an error. The usage of the flag of `WithFilesFlag` now reads "read settings from the YAML or JSON file".

### Changed

- **Breaking:** Environment variables, `EnvFile` files and `Tx.Patch` no longer split lists at commas, as flags already did not: `MYAPP_TAGS=b,c` is one item. Write `MYAPP_TAGS='[b, c]'` for several. Before, a value holding commas, such as a database address with several hosts, was split into items silently.
- A Set or Group check that returns `errors.Join(a, b)` reports two errors, each naming the vars the check read, instead of one error over two lines. So does the check of a var, from any source and from `Override`, each error with the key and origin of the var. The redacted error of a secret var stays one.
- A scalar of the wrong kind in a file, such as an unquoted number for a string, no longer stops the reading of the file: `Init` and `Reload` report all such mistakes at once, where each used to take another run to find. A syntax error, or a mapping or list where a var takes another kind, still stops it.
- A failed `Init` logs the unknown keys of its files at Warn, as the first successful read does, since a misspelt section name may be why a `Required` setting is missing. They are listed in `Status.UnknownKeys` once a read succeeds.
- When a var cannot read an environment variable that Kubernetes set for a service, such as `MYAPP_SERVER_PORT=tcp://10.0.0.11:8080` for a service named `myapp-server`, the error adds a hint: set `enableServiceLinks: false` or rename the service. "Sources and precedence" in the package docs explains the clash.
- `Define` and `Bind` allocate less: a config of 250 settings loads with 8% fewer allocations. Updates allocate less too, as string, bool, int, int64 and `time.Duration` values are compared without boxing them.

## [0.10.0] - 2026-12-15

The second preview release. `Set.Bind` binds nested config structs, and reloads no longer make overrides wait. Most entries below are breaking: read them before you upgrade. It requires Go 1.27 or later and has no dependencies outside the standard library.

### Changed

- **Breaking:** `Var.Override`, `Var.ClearOverride` and `Set.Update` take a context first: `rate.Override(ctx, 20, "admin")`. It bounds the wait for an update in progress; if it ends first, nothing is applied and the error wraps `ctx.Err()`. They panic if it is nil.
- **Breaking:** `Init` returns when its context is done, even if observers of its values are still running. The values stay applied, and the error says so.
- **Breaking:** Reloads read the files before they take the update lock. So the unmarshalers and var checks of file and environment values may run while another update is applied, and may make overrides, which used to fail with `ErrReentrant`.
- **Breaking:** `Set.Bind` binds nested structs. A struct or struct-pointer field is now a section whose fields are settings under its key (`-social.steam.app_id`), and its `usage` tag is a heading in the help; before, a tagged one was one var. Give it with `Field` to keep it one var, or tag it `yaml:"-"` or give it with `Skip` if it is not config, such as a `*tls.Config`. Types that read themselves, such as `time.Time`, stay one var, and an embedded struct without a yaml name is inlined. Bind sets nil section pointers to new zero structs.
- **Breaking:** `PrintDefaults` groups bound settings under their innermost section, and some panic and error messages of `Bind`, `Group.Var` and `Group.Check` changed. `Bind` also panics on a section that holds its own type, on two fields that point to the same struct, and on an embedded pointer to a struct of an unexported type.
- **Breaking:** A null (`null` or `~`) sets nothing, so the next source down applies: `port: ~` keeps the port of an earlier file or the default. To set a zero value, write it (`0`, `[]`, or `""` in a file). A null still deletes a map entry, and a `Tx.Patch` of null clears the override. A string var, read from text as it is, takes the text `null` of an environment variable, a flag or `Tx.Patch` as it is.
- **Breaking:** List flags no longer split at commas: `-tag b,c` is one item. Repeat the flag or write `-tag [a, b]` for several items. Environment variables and `Tx.Patch` still accept `a, b`.
- **Breaking:** A YAML merge key (`<<`) is now an error, in a file (with its position and a hint) or in the text of another source. Before, it was treated as an unknown key, and the merged keys were silently dropped. A quoted `'<<'` is still an ordinary key.
- **Breaking:** Every Set and Group check runs on every update. Before, a check was skipped when none of the vars it read with `In` had changed since it last passed.
- **Breaking:** `Load` in a check returns the running values instead of failing startup. Read the values being checked with `In(s)`.
- **Breaking:** Panics are recovered only on the delivery goroutine (observers, `OnOverride` functions, `MetricsHooks.Changed`) and by `Watch` and `Signal`. Elsewhere, those of checks, unmarshalers and the `Read`, `Rejected` and `Folded` hooks reach the caller, and a panic in a check or an unmarshaler applies nothing. The panic of a marshaler that encodes the `OverrideOp`s of `OnOverride` functions is no longer recovered either, so it ends the program. A panic in a call that `Observe` makes itself, with the current value, reaches its caller and removes the observer. `Watch` and `Signal` log a panic at Error with its value and stack, not redacted even for a secret var, and keep running; a reload that panics in a check or an unmarshaler fails, and `Status` and `MetricsHooks.Read` get its error without the value and stack.
- **Breaking:** `MetricsHooks.Folded` is called by each update that folds, before it returns, with the number of updates it folded: 1 when it joins a fold, or all those waiting plus itself when it starts one (1025 at the 1024-update limit). Calls for several updates may overlap and come in any order. Its panics reach the caller of that update, unless `Watch` or `Signal` made it, and the values stay applied.
- **Breaking:** Change log records give values to the handler as `slog.LogValuer`s. A marshaler that panics there leaves slog's text of the panic in the record, instead of `[marshaler panicked]` and an Error record.
- **Breaking:** The error of an invalid value of a secret var, from a check or from parsing, no longer repeats its key: `db.password: invalid value (redacted)`. For a secret var, the checks of the package, such as `Between` and `NotEmpty`, give their reason without the value: `db.pin: must be between 1000 and 9999`.
- The error of an `Init` or `Reload` stopped by its context during a file read names the file: `midflight: Init stopped while reading config.yaml: context deadline exceeded`.
- `Watch` logs at Info the first reload that succeeds after a failed one, so a fix that changes no value, such as a revert, shows in the logs too.

### Added

- Bool vars accept the forms of `strconv.ParseBool` (`1`, `0`, `t`, `F`, `TRUE` and so on) in environment variables, flags and `Tx.Patch`. Files still take only `true` and `false`.
- A config file may be a named pipe or a character device, as with `-config <(gen-config)`, `/dev/stdin` or a FIFO, also through `WithFS`, and so may the file of `EnvFile`. `Init` reads it once, waiting for a FIFO's writer until its context is done, and reloads keep that content.
- `Set.SetLogger` replaces the logger at any time, for programs that build their logger from their config.
- `Group.Ref(&def.Socket.Port)` returns a `Ref[F]`, which reads one field of a group with its own type (`Load`, `In`, `Key`, `Info`), including fields bound from their `usage` tag, which have no `Var`.
- `Group.Section(def.Satori)` returns the group of one section. Its `Check` reads only that section, so its errors start with the section's key and are redacted only if the section holds a secret.
- `Field` and `Skip` accept fields at any depth, such as `&def.Socket.Port`, and the old keys of an `Alias` are relative to the field's section.
- `Status.Pending`: the number of updates applied but not yet delivered to the logs, hooks and observers. Read it as a gauge when metrics are collected.

### Removed

- **Breaking:** `PanicKind` and its constants, `MetricsHooks.Panicked` and `RejectPanic`, as most panics are no longer recovered. The other `RejectReason` values keep their numbers.
- **Breaking:** `MetricsHooks.QueueDepth`. Read `Status().Pending` as a gauge instead.
- **Breaking:** `ErrReentrant`. The calls that returned it, such as an update made by a check or `Sync` called by an observer, now wait until their context is done. The package docs list the calls to avoid.
- **Breaking:** `WithClone` and `WithEqual`. Values are compared as types without them were: by `reflect.DeepEqual`, except `time.Time`, NaN and `Redacted`. Reads still copy slices, maps and pointers, and now share the values of fields tagged `yaml:"-"`, as they did those of unexported fields: do not modify them. `Define` and `Bind` no longer panic for a type with a Clone method.
- The error for a YAML alias that copies the value of a secret var. The alias now works like any other, so the var that uses it shows the secret unless it is secret too.
- The warning about vars read before `Init`. `Status().Loaded` still reports a missing `Init`.

### Fixed

- Overrides, `ClearOverride` and `Update` no longer wait for a reload stuck in a hung file read, as on a stalled network file system.
- `Set.Observe` with no vars sees the changes of vars defined after it is called. Before, it missed them until a var defined earlier changed.
- A config file can no longer make a read slow or memory-hungry with thousands of `%TAG` directives or aliases that expand to millions of tiny values: a document holds at most 64 `%TAG` directives, and its aliases expand to at most 1,048,576 YAML tokens.
- Memory stays bounded behind a stuck observer when updates change many vars: waiting updates are also folded once they hold 65,536 changes. Before, they were folded only past 1024 updates, whatever their size.
- `Sync` waits for every update whose values `Load` already returns, including one still being applied. Before, it could return before an update that was applied but not yet queued for delivery. With a context that is already done, it now returns the context's error at once.

## [0.9.0] - 2026-12-14

The first preview release. It requires Go 1.27 or later and has no dependencies outside the standard library.

### Added

- Typed configuration values: `Set.Define` adds a `Var[T]` with a key, a default whose type is the type of the var, and a usage string. Numbers, durations, strings, lists, maps, structs, pointers, `encoding.TextUnmarshaler` types and `KeyValues` (`KEY=VALUE` pairs) are supported.
- Five sources in a fixed order of precedence: defaults, YAML files, environment variables (`WithEnvPrefix`, `EnvVar`), flags (`WithFlags`) and runtime overrides. Every update resolves each var again from all of its sources, so a flag keeps winning over a reloaded file, and clearing an override brings back the value below it.
- Environment variables, flags and text overrides are read as YAML, the same way in every source: `8080` is a number, `5s` a duration and `[a, b]` a list. A list may also be written `a, b`, and the flag of a list may be repeated.
- The sources of a struct or a map merge as in a JSON merge patch (RFC 7386), so a local file, an environment variable, a flag or an override can change one field and keep the others. `null` deletes a map entry.
- YAML files, named in code with `WithFiles` and `WithOptionalFiles`, or by a repeatable flag and an environment variable with `WithFilesFlag`, and read from an `fs.FS` with `WithFS`. Files use the YAML 1.2 core schema: `yes`, `no`, `on` and `off` are strings, there are no merge keys, and integers with leading zeros such as `0644` are refused. Errors give the position in the file and hints for these usual mistakes. A file must be a regular file of at most 4 MiB (`WithMaxFileSize`), and its aliases may expand to four times that.
- `Set.Init` reads all the sources, checks the values and applies them as one update, all or nothing. `Set.Init` and `Set.Reload` stop when their context is done, even during a hung file read.
- Live updates: `Set.Run` runs updaters until its context is done. `Watch` polls the files (every 2s by default) and reloads them when they change, Kubernetes ConfigMaps included, and `Signal` reloads them on a signal such as SIGHUP. An `Updater` is a plain function, so a program can write its own.
- Vars are restart-only unless given `Dynamic`. A reload that would change a restart-only var keeps its running value, logs that a restart is required and reports it in `Info` and `Status`. Overriding one after `Init` returns an error that wraps `ErrRestartOnly`.
- Runtime overrides: `Var.Override` and `Var.ClearOverride` set and clear a value with an origin that records who made the change. `Set.Update` makes and clears the overrides of several vars as one update, all or none, with a `Tx` that also reaches vars by key; `Tx.Patch` reads text as the environment does.
- Replication of overrides across a cluster: `Set.OnOverride` reports each update after `Init` that makes or clears overrides as `OverrideOp` values, which the other nodes replay with `Tx.Apply`. `Set.Overrides` gives a joining node the current overrides.
- Checks of single vars, which run on every value from every source before it is applied: `Between`, `Min`, `Max`, `Positive`, `NonNegative`, `NotEmpty`, `OneOf`, `OrZero` and `Check` for custom functions. `Define` panics with the code to write when a check does not take the type of its var, such as `Between(1.0, 100.0)` for a float64. `Required` makes `Init` fail unless a source other than the default sets the var.
- Checks of vars that depend on each other: `Group.Check` gets the struct of a group, and `Set.Check` the `Snapshot` of each update. An update skips a check when none of the vars it read changes. A reload also checks the values that a restart would apply, so a change that would only fail after a restart is refused.
- Consistent reads: `Var.Load` is one atomic load, and does not allocate for values that need no copy. `Set.Snapshot` holds the values of one update, read with `Var.In`. Reads return copies that belong to the caller. `WithClone` and `WithEqual` register copy and comparison functions for types that keep their state in unexported fields, such as `*tls.Config`.
- Change notifications: `Var.Observe`, `Set.Observe` and `Group.Observe` call a function with the current value, then with each change, in the order of the updates. Updates that arrive while observers run are delivered together, and past 1024 waiting updates they are folded into one, so a writer never waits and memory stays bounded. `Set.Sync` waits until the updates applied before it are delivered.
- Config structs: `Set.Bind` defines one var per field of a plain struct, so a package can take its settings without importing midflight. A field is a setting if it has a `usage` tag or is given with `Field`; every other exported field needs `Skip`, so a field added later cannot be left out by mistake. `Group.Load` reads the struct from one snapshot and `Group.Var` returns the var of a field. Keys are the field names in snake case by default; `WithKeyNaming` selects kebab case, lower camel case, lower case or the Go name.
- Detection of typos and renamed keys. With the default policy, `RejectUnknownKeysOnReload`, an unknown file key is a warning at startup, so an older binary starts on config written for a newer one, and a new unknown key fails a reload. `WithUnknownKeys` selects `RejectUnknownKeys`, `WarnUnknownKeys` or `IgnoreUnknownKeys` instead. `Init` reports environment variables with the prefix that no var reads, and `Alias` keeps the old key of a renamed var working and reports each use.
- Secrets: a `Secret` var never shows its value in logs, errors, `Info`, `Set.All`, help, its flag, `Status` or recovered panics. A `Redacted[T]` value prints, logs and encodes as `[redacted]`, so a program can log a whole config struct. `EnvFile` reads a var from the file that `NAME_FILE` names, as Docker and Kubernetes mount secrets.
- Errors: an update that fails changes nothing. `Init` and `Reload` return all their problems, at most 100, each an `*Error` with its key, source and origin, which `Errors` lists. Text quoted from files is escaped and cut to 100 bytes, so a file cannot forge log lines. `ErrRequired`, `ErrRestartOnly`, `ErrUnknownKey` and `ErrReentrant` work with `errors.Is`; a call that would deadlock, such as a check that makes an override, returns `ErrReentrant` at once.
- Panics in the program's code that an update runs, such as checks, unmarshalers, observers and `WithClone`, `WithEqual`, `OnOverride` and `MetricsHooks` functions, are recovered as a `*PanicError` with its stack. A panic before the values are applied fails the update. After, the values stay applied, and `Init` returns the panic or, once `Init` has returned, the Set logs it.
- Operations: `Set.Status` reports whether the values are up to date with the sources, for health checks. `WithMetricsHooks` reports reads, changes, rejected updates, watch failures, recovered panics and the delivery queue to any metrics library through plain functions. `WithLogger` logs with `log/slog`: changes at Info, problems at Warn and Error, and the work of the Set at `LevelTrace`, whose records show no values. `Var.Info` and `Set.All` name the source and origin of each value.
- `Set.PrintDefaults` writes the help of the flags, with the vars grouped by key and each shown with its type, environment variable and default.
- Support for tests: `WithLookupEnv` and `WithFS` give a Set its own environment and files, such as an `fstest.MapFS`, so tests run in parallel without `t.Setenv` or temporary files.
- A YAML 1.2 parser and encoder of its own, internal to the module, modelled on `encoding/json/v2` and partly derived from its code under Go's BSD license, and tested against the [YAML test suite](https://github.com/yaml/yaml-test-suite).

[Unreleased]: https://github.com/novabyte/midflight/compare/v0.10.0...HEAD
[0.10.0]: https://github.com/novabyte/midflight/compare/v0.9.0...v0.10.0
[0.9.0]: https://github.com/novabyte/midflight/releases/tag/v0.9.0
