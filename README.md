Midflight
===

> Use config values from flags, environment, or files as controls you can change mid-flight.

Midflight is a configuration library for Go. You define each setting once, as a typed value with a key, a default and a description, and Midflight reads it from YAML files, environment variables and command-line flags. Settings can change while the program runs: edit a file, send a signal, or override a value from your own admin endpoint, and the program picks up the new value without a restart.

Every change is validated before it's applied, and is applied as a whole or not at all. A bad value or a typo pushed to a config file can't break a running service: it keeps its last good values and reports what's wrong.

Midflight was created and is maintained by Chris Molozian ([@novabyte](https://github.com/novabyte)) and contributors.

## Features

* **Typed settings** - Numbers, durations, strings, lists, maps, structs and your own types, written with the same syntax in every source.
* **Clear precedence** - Defaults, files, environment variables, flags and runtime overrides, in that order. The highest source that sets a value wins, every time.
* **Live updates** - Reload files when they change on disk, Kubernetes ConfigMaps included, or on SIGHUP, and override values at runtime.
* **Restart-only by default** - Settings read once at startup, such as a listen address, keep their value and report that a restart is needed. The ones you mark dynamic follow every change.
* **Validation** - Built-in checks for ranges, signs, empty values and allowed values, your own checks, and checks across settings that depend on each other.
* **Change notifications** - Observe a setting, a set of related settings or a whole struct, and receive changes in the order they happened.
* **Plain config structs** - Bind the config struct of another package, which never has to import Midflight.
* **Typo detection** - Unknown keys in files are reported at startup and new ones are rejected on reload. Misspelt environment variables are reported, and renamed keys keep working.
* **Secrets** - Keep secret values out of logs, errors and help text, and read them from mounted secret files.
* **Built for operations** - Health status, metrics hooks for any metrics library, structured logs with `log/slog`, and generated help for your flags.
* **No dependencies** - Only the Go standard library, with a YAML 1.2 parser built in.

Have a look at the [package documentation](https://pkg.go.dev/github.com/novabyte/midflight) for the full reference, and at [`example_test.go`](example_test.go) for runnable examples.

## Getting Started

Midflight requires Go 1.27 or later.

1. Add Midflight to your module.

   ```sh
   go get github.com/novabyte/midflight
   ```

2. Define your settings, parse the flags and read the config with `Init`. Then start the updaters, which apply changes while the program runs:

   ```go
   cfg := midflight.New(
       midflight.WithEnvPrefix("SHOP"),
       midflight.WithFlags(flag.CommandLine),
       midflight.WithFilesFlag("config"),
       midflight.WithLogger(slog.Default()),
   )
   addr := cfg.Define("http.addr", ":8080", "listen address")
   rate := cfg.Define("http.rate_limit", 100, "requests per second per client", midflight.Positive(), midflight.Dynamic())
   token := cfg.Define("payments.token", "", "payment provider API token", midflight.Secret())

   flag.Parse()
   if err := cfg.Init(ctx); err != nil {
       log.Fatal(err)
   }
   go func() {
       if err := cfg.Run(ctx, midflight.Watch(0), midflight.Signal(syscall.SIGHUP)); err != nil {
           slog.Error("config updaters stopped", "err", err)
       }
   }()
   ```

3. Read each setting where you use it. `Load` is a cheap atomic read, so a handler that calls it on every request always sees the current value:

   ```go
   srv := &http.Server{Addr: addr.Load(), Handler: handler}

   // In the handler:
   if !limiter.Allow(client, rate.Load()) {
       http.Error(w, "slow down", http.StatusTooManyRequests)
       return
   }
   ```

4. Write a config file, and run the program with it. Each setting can come from a different source:

   ```yaml
   http:
     addr: ":9090"
     rate_limit: 50
   ```

   ```sh
   SHOP_PAYMENTS_TOKEN=sk_test_123 ./shop -config shop.yaml
   ```

   Now change `rate_limit` to 20 and `addr` to `":9091"` in `shop.yaml`. Within a few seconds the program applies the new rate limit. The address is restart-only, so it keeps its value and the program logs that it's waiting for a restart:

   ```
   2026/12/13 22:34:33 INFO midflight: config loaded files=1 vars=3 changes=3 default=0 file=2 env=1 flag=0 override=0
   2026/12/13 22:34:37 WARN midflight: value changed, restart required key=http.addr value=:9091 source=file origin=shop.yaml:2:9
   2026/12/13 22:34:37 INFO midflight: value changed key=http.rate_limit value=20 source=file origin=shop.yaml:3:15
   ```

## Usage

A `Set` holds the settings of a program, and each setting is a `Var` of the type of its default. Both are safe for concurrent use.

### Sources

| Source | Example | Read |
|--------|---------|------|
| Default | `cfg.Define("http.rate_limit", 100, ...)` | Always there |
| File | `http: {rate_limit: 50}` | At startup, and on each reload |
| Environment | `SHOP_HTTP_RATE_LIMIT=50` | Once, at startup |
| Flag | `-http.rate_limit=50` | Once, at startup |
| Override | `rate.Override(ctx, 20, "admin")` | At runtime, until cleared |

Each source takes precedence over the ones above it. Environment variables, flags and text overrides use YAML syntax, so `50` is a number, `30s` a duration and `[a, b]` a list, while a string setting takes the text exactly as given. A bool also takes Go's forms such as `1` and `0`, an environment variable or a text override may write a list as `a, b`, and a list flag may be repeated, one item each: `-tag a -tag b,c` gives two tags. The sources of a struct or a map merge: a local file can change one field and keep the others from a base file, an override of `{port: 6432}` changes only the port, and `null` removes an entry from a map. Anywhere else `null` sets nothing, so the source below applies: `http: {rate_limit: ~}` in a local file keeps the rate limit of the base file, and `SHOP_HTTP_RATE_LIMIT=null` is ignored like an empty variable. To set a zero value, write it, such as `0` or `[]`.

### Changing Settings at Runtime

`Set.Run` runs updaters, which apply changes from outside the program:

* `Watch` - Polls the config files and reloads them when they change, whether they're edited in place or replaced, as Kubernetes does when it updates a ConfigMap.
* `Signal` - Reloads the config files when the process receives a signal such as SIGHUP.

An updater is just a function, so you can write your own, for example to apply changes from a message queue.

Overrides change a value at runtime, with an origin that records who made the change. `Var.Override` replaces a value, and `Update` changes values by key, with `Tx.Patch` reading text as the environment does. Midflight doesn't serve an endpoint of its own, so you put overrides behind your own API and authentication:

```go
mux.HandleFunc("PUT /config/{key}", func(w http.ResponseWriter, r *http.Request) {
    value, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<10))
    if err == nil {
        err = cfg.Update(r.Context(), "admin-api", func(tx *midflight.Tx) error {
            tx.Patch(r.PathValue("key"), string(value))
            return nil
        })
    }
    if err != nil {
        http.Error(w, err.Error(), http.StatusBadRequest)
        return
    }
    w.WriteHeader(http.StatusNoContent)
})
```

The handler can send the error to the client: the errors of secret settings, and of checks that read them with `In`, never show their values. A body of `null` clears the override, which brings back the value from the sources below it. Overrides made at runtime are lost on restart. An override never waits for a file: reloads read the files before they take the lock of the updates, so a stalled network mount cannot hang the endpoint, and the context bounds the wait for other updates.

Settings that a check keeps equal, such as a database host and the name in its certificate, can't change one override at a time, since the check refuses the first one. `Update` makes and clears several overrides as one change, checked once, and applies all of them or none:

```go
err := cfg.Update(ctx, "admin-api", func(tx *midflight.Tx) error {
    tx.Override(dbHost, "db-2.internal")
    tx.Override(dbTLSName, "db-2.internal")
    return nil
})
```

If the program runs on several nodes, `OnOverride` reports each update of the overrides as operations that the other nodes replay with `Tx.Apply`, and `Overrides` gives a joining node the current ones. The last operation wins, so ordering concurrent changes is up to your cluster. The operations of secret settings hold their values, so send them over an encrypted transport only:

```go
cfg.OnOverride(ctx, func(origin string, ops []midflight.OverrideOp) {
    if !strings.HasPrefix(origin, "peer:") { // not received from another node
        cluster.Broadcast(ops)
    }
})

// On another node, for the ops received from node id:
err := cfg.Update(ctx, "peer:"+id, func(tx *midflight.Tx) error {
    for _, op := range ops {
        tx.Apply(op)
    }
    return nil
})
```

### Validation

Each setting can have checks. Settings that depend on each other are best kept in one config struct and validated by a method of the struct, which `Group.Check` calls with the values of each update (see [Config Structs](#config-structs)); in a large tree, check each section with the `Group` of that section. For settings that aren't in one struct or section, a check of the `Set` reads each value from the `Snapshot` of the update with `In`:

```go
baseDelay := cfg.Define("retry.base_delay", 100*time.Millisecond, "first retry delay", midflight.Positive(), midflight.Dynamic())
maxDelay := cfg.Define("retry.max_delay", 10*time.Second, "longest retry delay", midflight.Positive(), midflight.Dynamic())
cfg.Check(func(s *midflight.Snapshot) error {
    if baseDelay.In(s) > maxDelay.In(s) {
        return errors.New("retry.base_delay exceeds retry.max_delay")
    }
    return nil
})
```

A check of the `Set` must read with `In(s)`, never `Load`, which returns the running values instead of those of the update. A check that calls `Load` on a setting of its `Set` fails the update, at startup and on every later run, with an error that names the setting and never shows its value; a method of a config struct gets the values and can't make that mistake. An update runs only the checks that read a value it changes, so checks must be deterministic and read values only with `In`.

If an update fails a check it changes nothing, and the error says where the bad value came from. The error of a check of the `Set` has no name of its own, so its message says what it checks; the errors of `Group.Check` start with the key of the group or section:

```
midflight: retry.base_delay exceeds retry.max_delay (read retry.base_delay from file "shop.yaml:5:15")
```

A setting with no sensible default, such as a database URL, can be `Required()`: `Init` then fails unless a file, the environment, a flag or an override sets it, with an error that names every way to set it. `Required()` only asks for a value from a source, so add `NotEmpty()` to refuse an empty one too.

### Reacting to Changes

Most code just calls `Load` where it uses a value. Code that must act when a value changes, such as resizing a pool, observes it:

```go
rate.Observe(ctx, func(c midflight.Change[int]) {
    limiter.SetLimit(c.Value)
})
```

To react once to several related settings, observe the `Set` and read their values from the `Snapshot` of the update, which holds every value from the same moment:

```go
cfg.Observe(ctx, func(snap *midflight.Snapshot) {
    backoff.Configure(baseDelay.In(snap), maxDelay.In(snap))
}, baseDelay, maxDelay)
```

Observers run on a goroutine of the `Set`, in the order the updates happened, never on the goroutine that made the change. Each call gets the latest value: when updates come faster than the observers return, the waiting updates are delivered together and an observer may skip intermediate values.

### Config Structs

A package can take its settings as a plain struct, and the program binds it to the `Set`. Each field with a `usage` tag becomes a setting, with its own key, environment variable and flag. A field whose type is a struct, or a pointer to one, is a section: its fields are settings too, under its key, however deep the tree:

```go
// In package search, which doesn't import Midflight:
type Config struct {
    Endpoint string        `usage:"search cluster URL"`
    Timeout  time.Duration `usage:"query timeout"`
    Retry    *RetryConfig  `usage:"Retries of failed queries."`
}

type RetryConfig struct {
    Attempts int           `usage:"most attempts per query"`
    Backoff  time.Duration `usage:"delay before the first retry"`
}

func (c Config) Validate() error {
    if c.Retry.Backoff > c.Timeout {
        return errors.New("retry.backoff exceeds timeout")
    }
    return nil
}

// New returns a client that calls cfg on each query.
func New(cfg func() Config) *Client {
    return &Client{cfg: cfg}
}

// In the program:
def := search.Config{Endpoint: "http://localhost:9200", Timeout: 2 * time.Second,
    Retry: &search.RetryConfig{Attempts: 3, Backoff: 100 * time.Millisecond}}
searchCfg := cfg.Bind("search", &def,
    midflight.Field(&def.Timeout, "", midflight.Positive(), midflight.Dynamic()),
    midflight.Field(&def.Retry.Attempts, "", midflight.Between(1, 10)),
)
searchCfg.Check(search.Config.Validate)
client := search.New(searchCfg.Load)
```

This defines `search.endpoint`, `search.timeout`, `search.retry.attempts` and `search.retry.backoff`, with flags such as `-search.retry.attempts` and environment variables such as `SHOP_SEARCH_RETRY_ATTEMPTS`. `Field` gives options to a field at any depth, and the `usage` tag of a section is its heading in the help. `Bind` panics if an exported field is neither a setting, a section nor explicitly skipped, so a field added to the struct later can't be left out of the config by mistake.

`Group.Check` calls `Validate` with the struct of each update, so the package checks its own rules without importing Midflight. The client gets the function `searchCfg.Load`, not its result, and calls it on each query: a struct passed once is a copy that never sees a later change. Each call returns a new struct with new sections, which the caller may change.

To read one field, `searchCfg.Ref(&def.Retry.Backoff)` returns a typed handle with `Load`, `In`, `Key` and `Info`, also for the fields bound from their tags. `searchCfg.Section(def.Retry)` returns the `Group` of one section, which reads, observes and checks that section alone: its `Check` gets a `RetryConfig`, and its errors start with `search.retry:` and aren't redacted for a secret field of another section. A program that binds its whole config with one `Bind` checks each section that way, and the rules that span sections with a check of the `Set` that reads the fields it compares with `In`, so that its error names only them.

### Operations

* **Health checks** - `Status` reports whether the config loaded, whether the last reload failed and since when, and which settings are waiting for a restart.
* **Metrics** - `WithMetricsHooks` reports reads, changes, rejected updates and recovered panics through plain functions, so any metrics library can count them.
* **Logs** - With `WithLogger`, a `Set` logs what it loaded, each change with its source, and each problem. Without a logger, it sends its warnings and errors to `slog.Default()`, and `WithLogger(slog.New(slog.DiscardHandler))` silences it. A program that builds its logger from its config swaps it in with `SetLogger` after `Init`, even while changes are being delivered.
* **Secrets** - A setting marked `Secret` is redacted in logs, errors, help text and flags, and `EnvFile` reads it from a file such as a Docker or Kubernetes secret.
* **Redacted values** - A field of type `Redacted[T]` is a secret setting that also prints, logs and encodes to JSON as `[redacted]`, so a program can log its whole config struct; `Reveal` returns the value.
* **Typos and renames** - A file key that no setting reads is a warning at startup, so an older binary still starts on config written for a newer one. On reload, a new unknown key is an error: the program keeps its last good values, while the unknown keys it already had don't block updates. `WithUnknownKeys(RejectUnknownKeys)` makes them errors at startup too, and `WithUnknownKeys(WarnUnknownKeys)` keeps them warnings on reload. Environment variables with your prefix that no setting reads are reported, and `Alias` keeps an old key working after a rename.
* **Help** - `PrintDefaults` writes the help of the flags that aren't settings, such as `-config`, then of every setting, grouped by section, with its type, environment variable and default:

  ```
    -config file
      	read settings from the YAML file; repeat the flag for more files, later ones taking precedence ($SHOP_CONFIG: files separated as in PATH)

  http:
    -http.addr string
      	listen address ($SHOP_HTTP_ADDR; default ":8080")
    -http.rate_limit int
      	requests per second per client ($SHOP_HTTP_RATE_LIMIT; default 100; dynamic)

  payments:
    -payments.token string
      	payment provider API token ($SHOP_PAYMENTS_TOKEN; secret)
  ```
* **Tests** - `WithFS` and `WithLookupEnv` give a `Set` its files and environment variables from an `fstest.MapFS` and a map, so the tests of your config run in parallel, without `t.Setenv` or temporary files.

### Why Restart-only?

Programs read some settings only once, like the address a server listens on or the size of a buffer it allocates at startup. If such a setting changed in memory after it was read, the program would report one value while it runs with another. So Midflight keeps the value the program runs with, and reports the pending change in its logs and `Status`: an operator sees that a restart is needed, rather than a change that seems to have taken effect.

Settings that the program reads each time it uses them, such as timeouts, limits and log levels, are marked `Dynamic` and follow every change.

## Versioning

Midflight's first releases are v0.9.x, so it can run in production before its API is frozen at v1.0.0. Until then, a minor release may change the API, as Go allows for v0 modules; [CHANGELOG.md](CHANGELOG.md) lists each breaking change.

## Contribute

Bug reports and pull requests are welcome on GitHub. If you'd like to add a feature, please open an issue first to discuss it.

The codebase requires Go 1.27 or later. Run these commands from the repository root:

```sh
go test ./...                                           # run the tests
go test -race -count=3 -shuffle=on ./...                # run the tests as CI does
go vet ./...                                            # vet the code
go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...  # lint with staticcheck
go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...  # check for known vulnerabilities
go test -run '^$' -fuzz '^FuzzText$' -fuzztime 30s .    # fuzz how values are read from text
```

The YAML parser in `internal/yaml` is tested against the [YAML test suite](https://github.com/yaml/yaml-test-suite). The tests download it once into your user cache directory and skip it when offline. Set `YAML_TEST_SUITE_REQUIRED=1` to make a failed download fail the tests, as CI does, or set `YAML_TEST_SUITE_DIR` to the path of a local checkout of the suite's `data` branch.

### Special Thanks

A huge thank you to the Go team for `encoding/json/v2` and `encoding/json/jsontext`, whose design Midflight's YAML packages follow and some of whose code they're derived from, and to the authors of the [YAML test suite](https://github.com/yaml/yaml-test-suite), which they're tested against.

## License

This project is licensed under the [Apache License 2.0](LICENSE). The parts of `internal/yaml` derived from Go's source code are also under [Go's BSD license](internal/yaml/LICENSE).
