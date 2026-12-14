# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html). Until v1.0.0, a minor release may change the API; each such change is listed under Changed or Removed and starts with **Breaking:**.

## [Unreleased]

### Changed

- **Breaking:** A YAML merge key (`<<`) in a file is now an error, with its position and a hint. Before, it was only an unknown-key warning and the merged keys were silently dropped. A quoted `'<<'` is still an ordinary key.
- **Breaking:** List flags no longer split at commas: `-tag b,c` is one item. Repeat the flag or write `-tag [a, b]` for several items. Environment variables and `Tx.Patch` still accept `a, b`.
- **Breaking:** A null (`null` or `~`) sets nothing, so the source below applies: `port: ~` keeps the port of an earlier file or the default. To set a zero value, write it (`0`, `""`, `[]`). A null still deletes a map entry, and a `Tx.Patch` of null clears the override.
- **Breaking:** A check that calls `Load` on a var of its own Set fails the update at every run, not only at startup, so its error cannot show a running secret. Checks read values with `In(s)`.
- **Breaking:** `Var.Override`, `Var.ClearOverride` and `Set.Update` take a context first. It bounds the wait for another update; if it ends first, nothing is applied.
- **Breaking:** `Init` returns when its context is done, even if the observers of its values are still running. The values stay applied, and the error says so.
- **Breaking:** Reloads read files before they take the update lock, so the unmarshalers and var checks of file and environment values run outside it. `Init` and `Reload` called from code that an update or a reload runs return `ErrReentrant`.
- **Breaking:** `Set.Bind` binds nested config structs. A field of struct or struct-pointer type is a section whose fields are settings under its key (`-social.steam.app_id`), and its `usage` tag is its heading in the help. Give a struct field with `Field` to keep it one var. Bind allocates nil section pointers.
- **Breaking:** `PrintDefaults` groups bound settings under their innermost section, and some panic and error texts of `Bind`, `Group.Var` and `Group.Check` changed.

### Added

- Bool vars accept the forms of `strconv.ParseBool` (`1`, `0`, `t`, `F`, `TRUE` and so on) in environment variables, flags and `Tx.Patch`. Files still take only `true` and `false`.
- A config file may be a pipe or a device, as with `-config <(gen-config)`, `/dev/stdin` or a FIFO. `Init` reads it once, waiting for a FIFO's writer within its context, and reloads keep that content.
- `Set.SetLogger` replaces the logger at any time, for programs that build their logger from their config.
- `Group.Ref(&def.Socket.Port)` reads one field of a group with its own type (`Load`, `In`, `Key`, `Info`), including fields bound from their usage tag.
- `Group.Section(def.Satori)` returns the group of one section. Its checks read only that section, start with its key, and are redacted only if the section holds a secret.
- `Field` and `Skip` take fields at any depth, and the old keys of `Alias` are relative to the field's section.

### Fixed

- A reload stuck in a hung file read, as on a stalled network file system, no longer blocks `Override`, `ClearOverride` and `Update`.
- A check of one Set that loads a var of another Set no longer fails the other Set's update with a false "check read x with Load".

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

[Unreleased]: https://github.com/novabyte/midflight/compare/v0.9.0...HEAD
[0.9.0]: https://github.com/novabyte/midflight/releases/tag/v0.9.0
