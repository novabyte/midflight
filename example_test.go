// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight_test

import (
	"context"
	"crypto/tls"
	"errors"
	"expvar"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing/fstest"
	"time"

	"github.com/novabyte/midflight"
)

func Example() {
	dir, err := os.MkdirTemp("", "midflight")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "config.yaml")
	config := "server:\n  port: 9090\n  timeout: 30s\nworkers: 2\n"
	if err := os.WriteFile(path, []byte(config), 0o644); err != nil {
		log.Fatal(err)
	}
	os.Setenv("MYAPP_LOG_LEVEL", "debug")
	defer os.Unsetenv("MYAPP_LOG_LEVEL")

	flags := flag.NewFlagSet("myapp", flag.ExitOnError)
	cfg := midflight.New(midflight.WithFiles(path), midflight.WithEnvPrefix("MYAPP"), midflight.WithFlags(flags),
		midflight.WithLogger(slog.New(slog.DiscardHandler)))
	port := cfg.Define("server.port", 8080, "HTTP listen port", midflight.Between(1, 65535))
	timeout := cfg.Define("server.timeout", 5*time.Second, "request timeout", midflight.Positive(), midflight.Dynamic())
	cfg.Define("log.level", slog.LevelInfo, "log level", midflight.Dynamic())
	cfg.Define("workers", 4, "number of workers", midflight.Dynamic())
	cfg.Define("api.token", "", "API token", midflight.Secret())

	flags.Parse([]string{"-workers=8"})
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}

	fmt.Println(port.Load(), timeout.Load())
	for info := range cfg.All() {
		fmt.Printf("%s = %v (%s)\n", info.Key, info.Value, info.Source)
	}
	// Output:
	// 9090 30s
	// api.token = <nil> (default)
	// log.level = DEBUG (env)
	// server.port = 9090 (file)
	// server.timeout = 30s (file)
	// workers = 8 (flag)
}

func ExampleVar_Observe() {
	cfg := midflight.New(midflight.WithLogger(slog.New(slog.DiscardHandler)))
	limit := cfg.Define("limit", 10, "requests per second", midflight.Dynamic())
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}

	stop := limit.Observe(context.Background(), func(c midflight.Change[int]) {
		if c.Initial {
			fmt.Println("limit:", c.Value)
			return
		}
		fmt.Printf("limit: %d -> %d, from %s %q\n", c.Previous, c.Value, c.Source, c.Origin)
	})
	defer stop()
	// Observers run on the delivery goroutine after an update returns. Sync
	// waits for them, so this observer sees each value. Without it, a busy
	// observer may see only the latest of several changes.
	ctx := context.Background()
	limit.Override(ctx, 20, "admin")
	cfg.Sync(ctx)
	limit.Override(ctx, 20, "ops") // same value, new origin: no call
	limit.ClearOverride(ctx, "admin")
	cfg.Sync(ctx)
	// Output:
	// limit: 10
	// limit: 10 -> 20, from override "admin"
	// limit: 20 -> 10, from default ""
}

// Two nodes of a cluster send each other their overrides and clears. A
// node replays the operations it receives in one update, with the origin
// "peer:" plus the sender's name, and does not send them back.
//
// A patch builds on each node's own value, while a replace gives both
// nodes the same value. A clear is sent even if it clears an override that
// came from the other node. The last operation applied wins, so a cluster
// must order concurrent overrides itself, for example by letting one node
// accept all admin overrides.
func ExampleSet_OnOverride() {
	type DB struct {
		Host string
		Port int
	}
	type node struct {
		name  string
		cfg   *midflight.Set
		limit *midflight.Var[int]
		db    *midflight.Var[DB]
	}
	newNode := func(name string) *node {
		cfg := midflight.New(midflight.WithLogger(slog.New(slog.DiscardHandler)))
		n := &node{name: name, cfg: cfg,
			limit: cfg.Define("limit", 10, "requests per second", midflight.Dynamic()),
			db:    cfg.Define("db", DB{Host: "db-" + name, Port: 5432}, "database", midflight.Dynamic()),
		}
		if err := cfg.Init(context.Background()); err != nil {
			log.Fatal(err)
		}
		return n
	}
	a, b := newNode("a"), newNode("b")
	describe := func(ops []midflight.OverrideOp) string {
		var list []string
		for _, op := range ops {
			switch {
			case op.Clear:
				list = append(list, op.Key+" cleared")
			case op.Patch:
				list = append(list, op.Key+" patched with "+op.Text)
			default:
				list = append(list, op.Key+" = "+op.Text)
			}
		}
		return strings.Join(list, ", ")
	}
	send := func(from, to *node) {
		from.cfg.OnOverride(context.Background(), func(origin string, ops []midflight.OverrideOp) {
			if strings.HasPrefix(origin, "peer:") {
				return // received: not sent back
			}
			fmt.Printf("%s sends: %s\n", from.name, describe(ops))
			// A real cluster needs an encrypted transport: the ops of a
			// secret var hold its value.
			err := to.cfg.Update(context.Background(), "peer:"+from.name, func(tx *midflight.Tx) error {
				for _, op := range ops {
					tx.Apply(op)
				}
				return nil
			})
			if err != nil {
				fmt.Println(err)
			}
		})
	}
	send(a, b)
	send(b, a)
	// OnOverride functions run on each Set's delivery goroutine, in update
	// order. Delivering an update on one node makes an update on the
	// other, so sync waits for both nodes twice.
	sync := func() {
		for _, n := range []*node{a, b, a, b} {
			n.cfg.Sync(context.Background())
		}
	}
	show := func() {
		for _, n := range []*node{a, b} {
			for info := range n.cfg.All() {
				fmt.Printf("%s: %s = %v (%s %q)\n", n.name, info.Key, info.Value, info.Source, info.Origin)
			}
		}
	}

	a.limit.Override(context.Background(), 20, "admin")
	sync()
	err := b.cfg.Update(context.Background(), "admin", func(tx *midflight.Tx) error {
		tx.Patch("db", "{port: 6432}")
		tx.ClearOverride("limit") // received from a, but still sent
		return nil
	})
	if err != nil {
		log.Fatal(err)
	}
	sync()
	show()
	// Output:
	// a sends: limit = 20
	// b sends: db patched with {port: 6432}, limit cleared
	// a: db = {db-a 6432} (override "peer:b")
	// a: limit = 10 (default "")
	// b: db = {db-b 6432} (override "admin")
	// b: limit = 10 (default "")
}

// A node that joins a cluster replays the current overrides of another
// node in one update, with Tx.Apply.
func ExampleSet_Overrides() {
	newNode := func() (*midflight.Set, *midflight.Var[int], *midflight.Var[[]string]) {
		cfg := midflight.New(midflight.WithLogger(slog.New(slog.DiscardHandler)))
		limit := cfg.Define("limit", 10, "requests per second", midflight.Dynamic())
		tags := cfg.Define("tags", []string{"default"}, "tags of the requests", midflight.Dynamic())
		if err := cfg.Init(context.Background()); err != nil {
			log.Fatal(err)
		}
		return cfg, limit, tags
	}
	running, limit, tags := newNode()
	limit.Override(context.Background(), 20, "admin")
	tags.Override(context.Background(), []string{"a", "b,c"}, "admin")

	ops := running.Overrides() // send them encrypted in a real cluster
	for _, op := range ops {
		fmt.Printf("%s = %s\n", op.Key, op.Text)
	}
	joined, limit, tags := newNode()
	err := joined.Update(context.Background(), "peer:running", func(tx *midflight.Tx) error {
		for _, op := range ops {
			tx.Apply(op)
		}
		return nil
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%d %q from %s\n", limit.Load(), tags.Load(), tags.Info().Origin)
	// Output:
	// limit = 20
	// tags = [a, "b,c"]
	// 20 ["a" "b,c"] from peer:running
}

// Set.Observe calls a function once per update that changes any of the
// watched vars, with the Snapshot of that update.
func ExampleSet_Observe() {
	cfg := midflight.New(midflight.WithLogger(slog.New(slog.DiscardHandler)))
	host := cfg.Define("db.host", "localhost", "database host", midflight.Dynamic())
	port := cfg.Define("db.port", 5432, "database port", midflight.Dynamic())
	limit := cfg.Define("limit", 100, "requests per second", midflight.Dynamic())
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}

	// Reconnect once however many of host and port change. Reading both
	// from the same Snapshot keeps them consistent.
	cfg.Observe(context.Background(), func(snap *midflight.Snapshot) {
		fmt.Printf("connect to %s:%d\n", host.In(snap), port.In(snap))
	}, host, port)
	limit.Override(context.Background(), 50, "admin") // not watched: no call
	port.Override(context.Background(), 6432, "admin")
	cfg.Sync(context.Background())
	// Output:
	// connect to localhost:5432
	// connect to localhost:6432
}

// Set.Observe can watch a group as well as single vars.
func ExampleSet_Observe_group() {
	cfg := midflight.New(midflight.WithLogger(slog.New(slog.DiscardHandler)))
	def := PoolConfig{MinConns: 2, MaxConns: 10}
	pool := cfg.Bind("pool", &def,
		midflight.Field(&def.MinConns, "minimum connections", midflight.Dynamic()),
		midflight.Field(&def.MaxConns, "maximum connections", midflight.Dynamic()),
	)
	limit := cfg.Define("limit", 100, "requests per second", midflight.Dynamic())
	level := cfg.Define("log.level", "info", "log level", midflight.Dynamic())
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}

	// Resize the pool and the per-connection rate once per update of the
	// pool or the limit.
	cfg.Observe(context.Background(), func(snap *midflight.Snapshot) {
		p := pool.In(snap)
		fmt.Printf("pool %d-%d, %d requests per second each\n", p.MinConns, p.MaxConns, limit.In(snap)/p.MaxConns)
	}, pool, limit)
	ctx := context.Background()
	level.Override(ctx, "debug", "admin") // not watched: no call
	pool.Var(&def.MaxConns).Override(ctx, 20, "admin")
	cfg.Sync(ctx) // without it, one call may see both updates
	limit.Override(ctx, 400, "admin")
	cfg.Sync(ctx)
	// Output:
	// pool 2-10, 10 requests per second each
	// pool 2-20, 5 requests per second each
	// pool 2-20, 20 requests per second each
}

// An update returns once its values are applied. The Set then delivers
// it on another goroutine: logs, observers and Set.OnOverride functions
// run one update at a time, in order. Sync waits for that, for example
// before a program reports that a change is in effect.
func ExampleSet_Sync() {
	cfg := midflight.New(midflight.WithLogger(slog.New(slog.DiscardHandler)))
	limit := cfg.Define("limit", 10, "requests per second", midflight.Dynamic())
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}
	var limiter atomic.Int64 // a limiter's rate, set by the observer
	limit.Observe(context.Background(), func(c midflight.Change[int]) { limiter.Store(int64(c.Value)) })

	if err := limit.Override(context.Background(), 20, "admin"); err != nil {
		log.Fatal(err)
	}
	fmt.Println("limit:", limit.Load()) // applied
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := cfg.Sync(ctx); err != nil {
		log.Fatal(err)
	}
	fmt.Println("limiter:", limiter.Load()) // and delivered
	// Output:
	// limit: 20
	// limiter: 20
}

// A Snapshot keeps the values it was taken with.
func ExampleSet_Snapshot() {
	cfg := midflight.New(midflight.WithLogger(slog.New(slog.DiscardHandler)))
	host := cfg.Define("db.host", "localhost", "database host", midflight.Dynamic())
	port := cfg.Define("db.port", 5432, "database port", midflight.Dynamic())
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}

	before := cfg.Snapshot()
	port.Override(context.Background(), 6432, "admin")
	after := cfg.Snapshot()
	fmt.Printf("%s:%d\n", host.In(before), port.In(before))
	fmt.Printf("%s:%d\n", host.In(after), port.In(after))
	// Output:
	// localhost:5432
	// localhost:6432
}

// A check of the Set validates values that depend on each other.
func ExampleSet_Check() {
	cfg := midflight.New(midflight.WithLogger(slog.New(slog.DiscardHandler)))
	lo := cfg.Define("pool.min", 2, "minimum connections", midflight.Dynamic())
	hi := cfg.Define("pool.max", 10, "maximum connections", midflight.Dynamic())
	cfg.Check(func(s *midflight.Snapshot) error {
		if lo.In(s) > hi.In(s) {
			return fmt.Errorf("pool.min (%d) exceeds pool.max (%d)", lo.In(s), hi.In(s))
		}
		return nil
	})
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}

	fmt.Println(hi.Override(context.Background(), 1, "admin"))
	fmt.Println(lo.Load(), hi.Load())
	// Output:
	// midflight: pool.min (2) exceeds pool.max (1) (read pool.max from override "admin")
	// 2 10
}

// A reload is also checked against the values a restart would apply,
// that is, without the overrides made after Init. Here the new file passes
// with the running values, because an override hides pool.min, but it
// would make the next start fail.
func ExampleSet_Check_restart() {
	dir, err := os.MkdirTemp("", "midflight")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("pool:\n  min: 2\n  max: 10\n"), 0o644); err != nil {
		log.Fatal(err)
	}
	cfg := midflight.New(midflight.WithFiles(path), midflight.WithLogger(slog.New(slog.DiscardHandler)))
	lo := cfg.Define("pool.min", 1, "minimum connections", midflight.Dynamic())
	hi := cfg.Define("pool.max", 1, "maximum connections", midflight.Dynamic())
	cfg.Check(func(s *midflight.Snapshot) error {
		if lo.In(s) > hi.In(s) {
			return fmt.Errorf("pool.min (%d) exceeds pool.max (%d)", lo.In(s), hi.In(s))
		}
		return nil
	})
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}
	if err := lo.Override(context.Background(), 4, "admin"); err != nil {
		log.Fatal(err)
	}

	if err := os.WriteFile(path, []byte("pool:\n  min: 20\n  max: 10\n"), 0o644); err != nil {
		log.Fatal(err)
	}
	err = cfg.Reload(context.Background())
	quoted := strings.Trim(strconv.Quote(path), `"`) // origins in the error are quoted
	fmt.Println(strings.ReplaceAll(err.Error(), quoted, "config.yaml"))
	fmt.Println(lo.Load(), hi.Load())
	// Output:
	// midflight: after a restart: pool.min (20) exceeds pool.max (10) (read pool.min from file "config.yaml:2:8", pool.max from file "config.yaml:3:8")
	// 4 10
}

// Vars tied together by a Set check must change together, in one Update.
// Overriding just one of them fails the check. The observer is called
// once, with both new values.
func ExampleSet_Update() {
	cfg := midflight.New(midflight.WithLogger(slog.New(slog.DiscardHandler)))
	host := cfg.Define("db.host", "db-1.internal", "database host", midflight.Dynamic())
	name := cfg.Define("db.tls_name", "db-1.internal", "name in the certificate of the database", midflight.Dynamic())
	cfg.Check(func(s *midflight.Snapshot) error {
		if host.In(s) != name.In(s) {
			return fmt.Errorf("db.tls_name %s does not match db.host %s", name.In(s), host.In(s))
		}
		return nil
	})
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}
	cfg.Observe(context.Background(), func(s *midflight.Snapshot) {
		fmt.Println("connect to", host.In(s), "as", name.In(s))
	}, host, name)

	fmt.Println(host.Override(context.Background(), "db-2.internal", "admin"))
	err := cfg.Update(context.Background(), "admin", func(tx *midflight.Tx) error {
		tx.Override(host, "db-2.internal")
		tx.Override(name, "db-2.internal")
		return nil
	})
	cfg.Sync(context.Background())
	fmt.Println(err)
	fmt.Println(host.Info().Source, host.Info().Origin)
	// Output:
	// connect to db-1.internal as db-1.internal
	// midflight: db.tls_name db-1.internal does not match db.host db-2.internal (read db.host from override "admin")
	// connect to db-2.internal as db-2.internal
	// <nil>
	// override admin
}

// PoolConfig is the config struct of a package that does not import
// midflight. It validates itself with a method.
type PoolConfig struct {
	MinConns int
	MaxConns int
}

// Validate reports whether c is valid.
func (c PoolConfig) Validate() error {
	if c.MinConns > c.MaxConns {
		return fmt.Errorf("min_conns (%d) exceeds max_conns (%d)", c.MinConns, c.MaxConns)
	}
	return nil
}

// Group.Check checks the whole struct of a group. Here the check is the
// struct's Validate method, as a method expression.
func ExampleGroup_Check() {
	cfg := midflight.New(midflight.WithLogger(slog.New(slog.DiscardHandler)))
	def := PoolConfig{MinConns: 2, MaxConns: 10}
	pool := cfg.Bind("pool", &def,
		midflight.Field(&def.MinConns, "minimum connections", midflight.Dynamic()),
		midflight.Field(&def.MaxConns, "maximum connections", midflight.Dynamic()),
	)
	pool.Check(PoolConfig.Validate)
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}

	fmt.Println(pool.Var(&def.MaxConns).Override(context.Background(), 1, "admin"))
	fmt.Printf("%+v\n", pool.Load())
	// Output:
	// midflight: pool: min_conns (2) exceeds max_conns (1) (read pool.max_conns from override "admin")
	// {MinConns:2 MaxConns:10}
}

// Section gives a section of a config tree bound by one Bind a group of
// its own, here to check it. Its Check reads only the section, so its
// errors start with the key of the section, and are redacted only if the
// section has a secret field: the error of the matchmaker shows its
// message, although the tree holds secrets in other sections.
func ExampleGroup_Section() {
	type SessionConfig struct { // in the packages that use them
		EncryptionKey string `yaml:"encryption_key" usage:"Session encryption key."`
	}
	type MatchmakerConfig struct {
		MaxTickets   int `yaml:"max_tickets" usage:"Most tickets per session."`
		MaxIntervals int `yaml:"max_intervals" usage:"Intervals before a ticket expires."`
	}
	type SatoriConfig struct {
		URL    string                     `yaml:"url" usage:"Satori URL."`
		APIKey midflight.Redacted[string] `yaml:"api_key" usage:"Satori API key."`
	}
	type Config struct {
		Session    SessionConfig     `yaml:"session" usage:"Sessions."`
		Matchmaker *MatchmakerConfig `yaml:"matchmaker" usage:"Matchmaker."`
		Satori     *SatoriConfig     `yaml:"satori" usage:"Satori integration."`
	}
	flags := flag.NewFlagSet("server", flag.ContinueOnError)
	cfg := midflight.New(midflight.WithFlags(flags), midflight.WithLogger(slog.New(slog.DiscardHandler)))
	def := &Config{Session: SessionConfig{EncryptionKey: "defaultkey"}, Matchmaker: &MatchmakerConfig{MaxTickets: 3, MaxIntervals: 2}}
	root := cfg.Bind("", def, midflight.Field(&def.Session.EncryptionKey, "", midflight.Secret()))

	matchmaker := root.Section(def.Matchmaker) // a *Group[MatchmakerConfig]
	matchmaker.Check(func(m MatchmakerConfig) error {
		if m.MaxTickets < 1 {
			return fmt.Errorf("max_tickets (%d) must be at least 1", m.MaxTickets)
		}
		return nil
	})
	satori := root.Section(def.Satori) // Bind set the nil section pointer
	satori.Check(func(s SatoriConfig) error {
		if (s.URL == "") != (s.APIKey.Reveal() == "") {
			return errors.New("url and api_key must be set together")
		}
		return nil
	})
	if err := flags.Parse([]string{"-matchmaker.max_tickets", "0", "-satori.url", "https://satori.example"}); err != nil {
		log.Fatal(err)
	}
	fmt.Println(cfg.Init(context.Background()))
	// Output:
	// midflight: matchmaker: max_tickets (0) must be at least 1 (read matchmaker.max_tickets from flag "-matchmaker.max_tickets")
	// midflight: satori: check failed (redacted, as it read the secret satori.api_key) (read satori.url from flag "-satori.url")
}

// An application can serve its own endpoint to read and change values,
// behind its own authentication. Set.Update changes a var by key, from
// text, with "http" as the origin, and the text null clears the override.
// Only Dynamic vars can change. The context of the request bounds the
// wait for other updates, and no update waits for a reload that reads the
// files. The handler may send the errors to the client: they never show
// the value of a secret var, nor do those of the Set checks that read one
// with In.
func Example_handler() {
	cfg := midflight.New(midflight.WithLogger(slog.New(slog.DiscardHandler)))
	cfg.Define("server.port", 8080, "HTTP listen port", midflight.Between(1, 65535))
	cfg.Define("server.limit", 100, "requests per second", midflight.Between(1, 1000), midflight.Dynamic())
	cfg.Define("api.token", "", "API token", midflight.Secret())
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /config", func(w http.ResponseWriter, r *http.Request) {
		for info := range cfg.All() {
			text := info.Text // the same syntax that PUT accepts
			if info.Secret {
				text = "[secret]"
			}
			fmt.Fprintf(w, "%s = %s, from %s", info.Key, text, info.Source)
			if info.Origin != "" {
				fmt.Fprintf(w, " (%s)", info.Origin)
			}
			fmt.Fprintln(w)
		}
	})
	status := func(err error) int {
		switch {
		case errors.Is(err, midflight.ErrUnknownKey):
			return http.StatusNotFound
		case errors.Is(err, midflight.ErrRestartOnly):
			return http.StatusConflict
		}
		return http.StatusBadRequest
	}
	mux.HandleFunc("PUT /config/{key}", func(w http.ResponseWriter, r *http.Request) {
		text, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err == nil {
			// The body is the value: drop the line break that clients such
			// as curl --data-binary @file may send.
			err = cfg.Update(r.Context(), "http", func(tx *midflight.Tx) error {
				tx.Patch(r.PathValue("key"), strings.TrimRight(string(text), "\r\n"))
				return nil
			})
		}
		if err != nil {
			http.Error(w, err.Error(), status(err))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /config/{key}", func(w http.ResponseWriter, r *http.Request) {
		err := cfg.Update(r.Context(), "http", func(tx *midflight.Tx) error {
			tx.ClearOverride(r.PathValue("key"))
			return nil
		})
		if err != nil {
			http.Error(w, err.Error(), status(err))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	// Serve mux behind the application's authentication (left out here).

	for _, r := range []*http.Request{
		httptest.NewRequest("PUT", "/config/server.limit", strings.NewReader("50\n")),
		httptest.NewRequest("PUT", "/config/server.limit", strings.NewReader("0")),
		httptest.NewRequest("PUT", "/config/server.limt", strings.NewReader("50")),
		httptest.NewRequest("PUT", "/config/server.port", strings.NewReader("9090")),
		httptest.NewRequest("GET", "/config", nil),
		httptest.NewRequest("PUT", "/config/server.limit", strings.NewReader("null")),
		httptest.NewRequest("GET", "/config", nil),
	} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		fmt.Printf("%s %s: %d\n%s", r.Method, r.URL, w.Code, w.Body)
	}
	// Output:
	// PUT /config/server.limit: 204
	// PUT /config/server.limit: 400
	// midflight: server.limit: 0 is not between 1 and 1000
	// PUT /config/server.limt: 404
	// midflight: unknown key "server.limt"
	// PUT /config/server.port: 409
	// midflight: server.port: restart-only: its value changes only on restart (see midflight.Dynamic)
	// GET /config: 200
	// api.token = [secret], from default
	// server.limit = 50, from override (http)
	// server.port = 8080, from default
	// PUT /config/server.limit: 204
	// GET /config: 200
	// api.token = [secret], from default
	// server.limit = 100, from default
	// server.port = 8080, from default
}

// SetLogger swaps in a logger that the program builds from its
// configuration, once Init has read it. Here the log level is a Dynamic
// var, which an observer applies to the handler. The new logger writes
// the change of the level, which is logged before the observers run.
func ExampleSet_SetLogger() {
	cfg := midflight.New() // until SetLogger, Warn and Error records go to slog.Default
	level := cfg.Define("log.level", slog.LevelInfo, "log level", midflight.Dynamic())
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}

	var lv slog.LevelVar
	level.Observe(context.Background(), func(c midflight.Change[slog.Level]) { lv.Set(c.Value) })
	cfg.SetLogger(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: &lv,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		}})))
	if err := level.Override(context.Background(), slog.LevelDebug, "admin"); err != nil {
		log.Fatal(err)
	}
	if err := cfg.Sync(context.Background()); err != nil {
		log.Fatal(err)
	}
	fmt.Println(lv.Level())
	// Output:
	// level=INFO msg="midflight: value changed" key=log.level value=DEBUG source=override origin=admin
	// DEBUG
}

// Status lets a health check tell whether the configuration is up to
// date, without showing it. It also lists environment variables with the
// Set's prefix that no var reads, such as a misspelt one. It does so
// whatever the logger; this Set discards its logs, which would otherwise
// warn through slog.Default.
func ExampleSet_Status() {
	dir, err := os.MkdirTemp("", "midflight")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("workers: 4\n"), 0o644); err != nil {
		log.Fatal(err)
	}
	os.Setenv("MYAPP_WORKER", "8") // misspelt: the var reads MYAPP_WORKERS
	defer os.Unsetenv("MYAPP_WORKER")
	cfg := midflight.New(midflight.WithFiles(path), midflight.WithEnvPrefix("MYAPP"),
		midflight.WithLogger(slog.New(slog.DiscardHandler)))
	workers := cfg.Define("workers", 1, "number of workers", midflight.Dynamic())

	healthz := func(w http.ResponseWriter, r *http.Request) {
		st := cfg.Status()
		switch {
		case !st.Loaded:
			// Before Init, or Init failed: the values are the defaults.
			http.Error(w, "config not loaded", http.StatusServiceUnavailable)
		case st.Err != nil:
			// Still serving the last good values. st.Err names files
			// and keys, so log it rather than serve it.
			fmt.Fprintln(w, "ok, config stale")
		default:
			fmt.Fprintln(w, "ok")
		}
	}
	check := func() {
		w := httptest.NewRecorder()
		healthz(w, httptest.NewRequest("GET", "/healthz", nil))
		fmt.Printf("%d %s", w.Code, w.Body)
	}

	check()
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}
	check()
	fmt.Println("unknown environment variables:", cfg.Status().UnknownEnv)
	if err := os.WriteFile(path, []byte("workers: many\n"), 0o644); err != nil {
		log.Fatal(err)
	}
	fmt.Println(cfg.Reload(context.Background()) != nil, workers.Load())
	check()
	// Output:
	// 503 config not loaded
	// 200 ok
	// unknown environment variables: [MYAPP_WORKER]
	// true 4
	// 200 ok, config stale
}

// MetricsHooks connect a Set to any metrics library. This example uses
// expvar maps; a Prometheus CounterVec or an OpenTelemetry counter works
// the same way, with the labels as attributes. Gauges, such as the number
// of updates waiting to be delivered, are read from Status when the
// metrics are collected, as a Prometheus GaugeFunc does.
func ExampleMetricsHooks() {
	var reads, changes, rejected expvar.Map
	hooks := midflight.MetricsHooks{
		Read: func(trigger midflight.Trigger, _ time.Duration, _ int, err error) {
			result := "ok"
			if err != nil {
				result = "error"
			}
			reads.Add(trigger.String()+" "+result, 1)
		},
		Changed: func(key string, src midflight.Source) { changes.Add(key+" "+src.String(), 1) },
		Rejected: func(key string, _ midflight.Source, reason midflight.RejectReason, _ error) {
			rejected.Add(key+" "+reason.String(), 1)
		},
	}
	cfg := midflight.New(midflight.WithLogger(slog.New(slog.DiscardHandler)), midflight.WithMetricsHooks(hooks))
	limit := cfg.Define("limit", 10, "requests per second", midflight.Between(1, 100), midflight.Dynamic())
	pending := expvar.Func(func() any { return cfg.Status().Pending })
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}

	limit.Override(context.Background(), 20, "admin")
	limit.Override(context.Background(), 500, "admin") // rejected
	limit.Override(context.Background(), 60, "admin")
	cfg.Reload(context.Background())
	cfg.Sync(context.Background()) // changes are reported on delivery
	fmt.Println("reads:", reads.String())
	fmt.Println("changes:", changes.String())
	fmt.Println("rejected:", rejected.String())
	fmt.Println("pending:", pending.String())
	fmt.Println("limit:", limit.Load())
	// Output:
	// reads: {"init ok": 1, "reload ok": 1}
	// changes: {"limit override": 2}
	// rejected: {"limit check": 1}
	// pending: 0
	// limit: 60
}

// A var is restart-only unless it is Dynamic. A restart-only var, such as
// a listen port, keeps its Init value: a reload that changes it marks a
// restart as required, and overrides fail. A Dynamic var follows reloads
// and overrides.
func ExampleDynamic() {
	dir, err := os.MkdirTemp("", "midflight")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("port: 8080\nlimit: 10\n"), 0o644); err != nil {
		log.Fatal(err)
	}
	cfg := midflight.New(midflight.WithFiles(path), midflight.WithLogger(slog.New(slog.DiscardHandler)))
	port := cfg.Define("port", 80, "HTTP port")
	limit := cfg.Define("limit", 1, "requests per second", midflight.Dynamic())
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}

	if err := os.WriteFile(path, []byte("port: 9090\nlimit: 20\n"), 0o644); err != nil {
		log.Fatal(err)
	}
	if err := cfg.Reload(context.Background()); err != nil {
		log.Fatal(err)
	}
	fmt.Println(port.Load(), limit.Load(), port.Info().RestartRequired)
	fmt.Println(port.Override(context.Background(), 9091, "admin"))
	// Output:
	// 8080 20 true
	// midflight: port: restart-only: its value changes only on restart (see midflight.Dynamic)
}

// A setting with no sensible default, such as a database URL, is
// Required. Init fails unless a source other than the default sets it,
// with one error per missing var that lists the ways to set it. The var's
// checks (here NotEmpty) skip its default, which it never holds after
// Init.
func ExampleRequired() {
	fsys := fstest.MapFS{
		"config.yaml":             {Data: []byte("server: {port: 9090}\n")},
		"run/secrets/db_password": {Data: []byte("s3cr3t\n")},
	}
	newConfig := func(env map[string]string) (*midflight.Set, *midflight.Var[string]) {
		flags := flag.NewFlagSet("myapp", flag.ContinueOnError)
		cfg := midflight.New(midflight.WithEnvPrefix("MYAPP"), midflight.WithFlags(flags), midflight.WithFiles("config.yaml"),
			midflight.WithFS(fsys), midflight.WithLookupEnv(func(key string) (string, bool) {
				v, ok := env[key]
				return v, ok
			}), midflight.WithLogger(slog.New(slog.DiscardHandler)))
		cfg.Define("server.port", 8080, "HTTP port")
		dbURL := cfg.Define("db.url", "", "database URL", midflight.Required(), midflight.NotEmpty())
		cfg.Define("db.password", "", "database password", midflight.Required(), midflight.Secret(), midflight.EnvFile())
		flags.Parse(nil)
		return cfg, dbURL
	}

	cfg, _ := newConfig(nil)
	for e := range midflight.Errors(cfg.Init(context.Background())) {
		fmt.Println(e)
	}

	cfg, dbURL := newConfig(map[string]string{"MYAPP_DB_URL": "postgres://db/app", "MYAPP_DB_PASSWORD_FILE": "run/secrets/db_password"})
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}
	fmt.Println(dbURL.Load(), dbURL.Info().Source)
	// Output:
	// midflight: db.url: required: set $MYAPP_DB_URL, -db.url, or db.url in a file
	// midflight: db.password: required: set $MYAPP_DB_PASSWORD, $MYAPP_DB_PASSWORD_FILE, -db.password, or db.password in a file
	// postgres://db/app env
}

// Options have no type parameter, so one list can serve vars of several
// types. A check must take the var's type; otherwise Define panics with
// the code to write.
func ExampleVarOption() {
	cfg := midflight.New(midflight.WithLogger(slog.New(slog.DiscardHandler)))
	live := []midflight.VarOption{midflight.Dynamic(), midflight.Positive()}
	workers := cfg.Define("workers", 4, "number of workers", live...)
	timeout := cfg.Define("timeout", 5*time.Second, "request timeout", live...)
	ratio := cfg.Define("ratio", 0.5, "share of traffic", live...)
	window := cfg.Define("window", time.Minute, "0 to disable", midflight.OrZero(midflight.Positive()), midflight.Dynamic())
	func() {
		defer func() { fmt.Println(recover()) }()
		cfg.Define("burst", 1.5, "burst factor", midflight.Between(1, 10))
	}()
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}

	fmt.Println(workers.Override(context.Background(), 0, "admin"))
	fmt.Println(timeout.Override(context.Background(), -time.Second, "admin"))
	fmt.Println(ratio.Override(context.Background(), 0, "admin"))
	fmt.Println(window.Override(context.Background(), 0, "admin"), window.Load())
	// Output:
	// midflight: Define("burst"): Between(int) given to a var of type float64; write Between(1.0, 10.0)
	// midflight: workers: 0 is not positive
	// midflight: timeout: -1s is not positive
	// midflight: ratio: 0 is not positive
	// <nil> 0s
}

// An Updater can apply changes from any source, such as a message queue,
// with the methods of the Set.
func ExampleUpdater() {
	cfg := midflight.New(midflight.WithLogger(slog.New(slog.DiscardHandler)))
	limit := cfg.Define("limit", 10, "requests per second", midflight.Between(1, 100), midflight.Dynamic())
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}

	messages := make(chan string)
	var queue midflight.Updater = func(ctx context.Context, s *midflight.Set) error {
		for {
			select {
			case <-ctx.Done():
				return nil
			case msg := <-messages:
				key, value, _ := strings.Cut(msg, "=")
				// A message taken from the queue is applied, even as ctx ends.
				err := s.Update(context.Background(), "queue", func(tx *midflight.Tx) error {
					tx.Patch(key, value)
					return nil
				})
				if err != nil {
					fmt.Println(err)
				}
			}
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- cfg.Run(ctx, queue) }()

	messages <- "limit=500"
	messages <- "limit=50"
	cancel()
	if err := <-done; err != nil {
		log.Fatal(err)
	}
	fmt.Println(limit.Load())
	// Output:
	// midflight: limit: 500 is not between 1 and 100
	// 50
}

// Bind makes a var of each setting of a package's config struct, so the
// package does not need to import midflight. Field gives each field its
// usage and options.
func ExampleSet_Bind() {
	type DBConfig struct { // in the package that uses it
		URL      string `yaml:"url"`
		MaxConns int
		Timeout  time.Duration
	}
	os.Setenv("MYAPP_DB_MAX_CONNS", "20")
	defer os.Unsetenv("MYAPP_DB_MAX_CONNS")

	cfg := midflight.New(midflight.WithEnvPrefix("MYAPP"), midflight.WithLogger(slog.New(slog.DiscardHandler)))
	def := DBConfig{URL: "postgres://localhost/app", MaxConns: 10, Timeout: 5 * time.Second}
	db := cfg.Bind("db", &def,
		midflight.Field(&def.URL, "database URL", midflight.NotEmpty()),
		midflight.Field(&def.MaxConns, "most open connections", midflight.Positive()),
		midflight.Field(&def.Timeout, "query timeout", midflight.Positive(), midflight.Dynamic()),
	)
	db.Observe(context.Background(), func(c DBConfig) { fmt.Printf("%+v\n", c) })
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}
	if err := db.Var(&def.Timeout).Override(context.Background(), time.Second, "admin"); err != nil {
		log.Fatal(err)
	}
	cfg.Sync(context.Background())
	// Output:
	// {URL:postgres://localhost/app MaxConns:10 Timeout:5s}
	// {URL:postgres://localhost/app MaxConns:20 Timeout:5s}
	// {URL:postgres://localhost/app MaxConns:20 Timeout:1s}
}

// Bind reads usage tags: each field with one becomes a var with the tag
// as its usage. Field with an empty usage adds options without repeating
// the text. A field tagged yaml:"-" is not a setting. A field whose type
// is a struct, or a pointer to one, is a section: its fields are settings
// under its key, and its usage tag is its heading in the help.
func ExampleSet_Bind_tags() {
	type PoolSizes struct {
		Min int `usage:"fewest open connections"`
		Max int `usage:"most open connections"`
	}
	type DBConfig struct { // in the package that uses it
		URL     string        `yaml:"url" usage:"database URL"`
		Timeout time.Duration `usage:"query timeout"`
		Pool    *PoolSizes    `usage:"Connection pool."`
		DSN     string        `yaml:"-"` // derived from URL by the package
	}
	flags := flag.NewFlagSet("myapp", flag.ContinueOnError)
	cfg := midflight.New(midflight.WithFlags(flags), midflight.WithLogger(slog.New(slog.DiscardHandler)))
	def := DBConfig{URL: "postgres://localhost/app", Timeout: 5 * time.Second, Pool: &PoolSizes{Max: 10}}
	db := cfg.Bind("db", &def,
		midflight.Field(&def.Timeout, "", midflight.Positive(), midflight.Dynamic()),
		midflight.Field(&def.Pool.Max, "", midflight.Positive()),
	)
	cfg.PrintDefaults(os.Stdout)
	if err := flags.Parse([]string{"-db.pool.max", "20"}); err != nil {
		log.Fatal(err)
	}
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}
	c := db.Load()
	fmt.Printf("%+v %+v\n", c.Timeout, *c.Pool)
	// Output:
	// db:
	//   -db.timeout duration
	//     	query timeout (default 5s; dynamic)
	//   -db.url string
	//     	database URL (default "postgres://localhost/app")
	//
	// db.pool: Connection pool.
	//   -db.pool.max int
	//     	most open connections (default 10)
	//   -db.pool.min int
	//     	fewest open connections
	// 5s {Min:0 Max:20}
}

// One Bind takes a whole tree of config structs, as a server keeps them:
// each section is a struct or a pointer to one, at any depth. Field and
// Skip point to fields at any depth. A nil section pointer is a struct of
// zero values. Each Load returns a new tree, which the caller owns.
func ExampleSet_Bind_nested() {
	type SteamConfig struct {
		AppID        int                        `yaml:"app_id" usage:"Steam App ID."`
		PublisherKey midflight.Redacted[string] `yaml:"publisher_key" usage:"Steam publisher key."`
	}
	type AppleConfig struct {
		BundleID string `yaml:"bundle_id" usage:"Apple Sign In bundle ID."`
	}
	type SocialConfig struct {
		Steam *SteamConfig `yaml:"steam" usage:"Steam settings."`
		Apple *AppleConfig `yaml:"apple" usage:"Apple settings."`
	}
	type SocketConfig struct {
		Port        int           `yaml:"port" usage:"The port for accepting connections."`
		IdleTimeout time.Duration `yaml:"idle_timeout" usage:"Idle timeout of connections."`
	}
	type Config struct { // in the package that uses it
		Name   string        `yaml:"name" usage:"Node name."`
		Socket *SocketConfig `yaml:"socket" usage:"Socket settings."`
		Social *SocialConfig `yaml:"social" usage:"Social provider integrations."`
		Limit  int           // set by a command
	}
	files := fstest.MapFS{"config.yaml": {Data: []byte("socket:\n  port: 7450\nsocial:\n  steam:\n    app_id: 42\n")}}
	env := map[string]string{"NAKAMA_SOCIAL_STEAM_PUBLISHER_KEY": "pk-123"}
	flags := flag.NewFlagSet("nakama", flag.ContinueOnError)
	cfg := midflight.New(midflight.WithFS(files), midflight.WithFiles("config.yaml"), midflight.WithFlags(flags),
		midflight.WithEnvPrefix("NAKAMA"), midflight.WithLookupEnv(func(name string) (string, bool) { v, ok := env[name]; return v, ok }),
		midflight.WithLogger(slog.New(slog.DiscardHandler)))
	def := &Config{Name: "nakama", Socket: &SocketConfig{Port: 7350, IdleTimeout: time.Minute}, Social: &SocialConfig{}}
	server := cfg.Bind("", def,
		midflight.Field(&def.Socket.Port, "", midflight.Between(1, 65535), midflight.Dynamic()),
		midflight.Skip(&def.Limit),
	)
	if err := flags.Parse([]string{"-social.apple.bundle_id", "com.example.game"}); err != nil {
		log.Fatal(err)
	}
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}
	for info := range cfg.All() {
		if info.Secret {
			info.Text = "[secret]"
		}
		fmt.Printf("%s = %s (%s)\n", info.Key, info.Text, info.Source)
	}
	c := server.Load()
	c.Socket.Port = 1 // the caller's own copy
	fmt.Println(c.Social.Steam.AppID, c.Social.Steam.PublisherKey, c.Social.Apple.BundleID, server.Load().Socket.Port)
	// Output:
	// name = nakama (default)
	// social.apple.bundle_id = com.example.game (flag)
	// social.steam.app_id = 42 (file)
	// social.steam.publisher_key = [secret] (env)
	// socket.idle_timeout = 1m0s (default)
	// socket.port = 7450 (file)
	// 42 [redacted] com.example.game 7450
}

// Group.Ref reads one field of a group, at any depth, with its own type,
// also for a field bound from its usage tag. A check of the Set that
// compares two fields reads them with In, so that its error names only
// them, and is not redacted for the secret field of the struct.
func ExampleGroup_Ref() {
	type SocketConfig struct {
		ServerKey    string `yaml:"server_key" usage:"Server key."`
		PingPeriodMs int    `yaml:"ping_period_ms" usage:"Ping period, in milliseconds."`
		PongWaitMs   int    `yaml:"pong_wait_ms" usage:"Pong wait, in milliseconds."`
	}
	type Config struct {
		Socket *SocketConfig `yaml:"socket" usage:"Socket settings."`
	}
	cfg := midflight.New(midflight.WithLogger(slog.New(slog.DiscardHandler)))
	def := &Config{Socket: &SocketConfig{ServerKey: "defaultkey", PingPeriodMs: 15000, PongWaitMs: 25000}}
	server := cfg.Bind("", def,
		midflight.Field(&def.Socket.ServerKey, "", midflight.Secret(), midflight.Dynamic()),
		midflight.Field(&def.Socket.PingPeriodMs, "", midflight.Dynamic()),
	)
	ping, pong := server.Ref(&def.Socket.PingPeriodMs), server.Ref(&def.Socket.PongWaitMs)
	cfg.Check(func(s *midflight.Snapshot) error {
		if p, w := ping.In(s), pong.In(s); p >= w {
			return fmt.Errorf("%s (%d) must be less than %s (%d)", ping.Key(), p, pong.Key(), w)
		}
		return nil
	})
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}
	fmt.Println(pong.Key(), pong.Load(), pong.Info().Source)
	fmt.Println(server.Var(&def.Socket.PingPeriodMs).Override(context.Background(), 30000, "admin"))
	// Output:
	// socket.pong_wait_ms 25000 default
	// midflight: socket.ping_period_ms (30000) must be less than socket.pong_wait_ms (25000) (read socket.ping_period_ms from override "admin")
}

// A Redacted field keeps a secret out of all program output, not only the
// package's: the group's struct prints and logs "[redacted]" in its place,
// and Reveal returns the value. Its var is secret, as if Secret were
// given.
func ExampleRedacted() {
	type DBConfig struct { // in the package that uses it
		URL      string                     `usage:"database URL"`
		Password midflight.Redacted[string] `usage:"database password"`
	}
	flags := flag.NewFlagSet("myapp", flag.ContinueOnError)
	cfg := midflight.New(midflight.WithFlags(flags), midflight.WithLogger(slog.New(slog.DiscardHandler)))
	def := DBConfig{URL: "postgres://db.internal/app"}
	db := cfg.Bind("db", &def)
	if err := flags.Parse([]string{"-db.password", "hunter2"}); err != nil {
		log.Fatal(err)
	}
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}
	c := db.Load()
	fmt.Printf("%v %+v\n", c, c)
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	}}))
	logger.Info("connecting", "db", c, "password", c.Password)
	for info := range cfg.All() {
		fmt.Printf("%s secret=%t text=%q\n", info.Key, info.Secret, info.Text)
	}
	fmt.Println(c.Password.Reveal())
	// Output:
	// {postgres://db.internal/app [redacted]} {URL:postgres://db.internal/app Password:[redacted]}
	// level=INFO msg=connecting db="{URL:postgres://db.internal/app Password:[redacted]}" password=[redacted]
	// db.password secret=true text=""
	// db.url secret=false text="postgres://db.internal/app"
	// hunter2
}

// WithUnknownKeys(WarnUnknownKeys) lets a program read files written for
// an earlier version that hold keys it no longer reads. Instead of
// failing, Init logs each one at Warn, with its position and the hint the
// error would carry, and lists it in Status.UnknownKeys.
func ExampleWithUnknownKeys() {
	dir, err := os.MkdirTemp("", "midflight")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "config.yaml")
	os.WriteFile(path, []byte("server:\n  port: 8080\n  max_procs: 4 # removed in v2\nserver.timeout: 5s\n"), 0o644)

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		switch a.Key {
		case slog.TimeKey:
			return slog.Attr{}
		case "origin":
			return slog.String(a.Key, strings.TrimPrefix(a.Value.String(), dir+string(os.PathSeparator)))
		}
		return a
	}}))
	cfg := midflight.New(midflight.WithFiles(path), midflight.WithUnknownKeys(midflight.WarnUnknownKeys), midflight.WithLogger(logger))
	port := cfg.Define("server.port", 80, "HTTP listen port")
	cfg.Define("server.timeout", time.Second, "request timeout")
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}
	fmt.Println(port.Load())
	for _, key := range cfg.Status().UnknownKeys {
		fmt.Println(strings.TrimPrefix(key, dir+string(os.PathSeparator)))
	}
	// Output:
	// level=INFO msg="midflight: config loaded" files=1 vars=2 changes=1 default=1 file=1 env=0 flag=0 override=0
	// level=WARN msg="midflight: unknown key, ignored" key=server.max_procs origin=config.yaml:3:3 err="unknown key \"server.max_procs\""
	// level=WARN msg="midflight: unknown key, ignored" key=server.timeout origin=config.yaml:4:1 err="unknown key \"server.timeout\" (keys nest in files: server: {timeout: ...})"
	// 8080
	// config.yaml: "server.max_procs"
	// config.yaml: "server.timeout"
}

// RejectUnknownKeysOnReload is the default policy for unknown keys. Init
// warns about them, as WarnUnknownKeys does, so a binary restarted on
// files written for a newer version still starts. A reload accepts the
// unknown keys that the last successful read had too, but fails if the
// files gain a new one, and the vars keep their values, as with
// RejectUnknownKeys.
func ExampleWithUnknownKeys_default() {
	dir, err := os.MkdirTemp("", "midflight")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "config.yaml")
	os.WriteFile(path, []byte("port: 8080\ncache_size: 64 # read from v2 on\n"), 0o644)

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelWarn,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			switch a.Key {
			case slog.TimeKey:
				return slog.Attr{}
			case "origin":
				return slog.String(a.Key, strings.TrimPrefix(a.Value.String(), dir+string(os.PathSeparator)))
			}
			return a
		}}))
	cfg := midflight.New(midflight.WithFiles(path), midflight.WithLogger(logger))
	limit := cfg.Define("limit", 10, "request limit", midflight.Dynamic())
	cfg.Define("port", 80, "HTTP listen port")
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}

	os.WriteFile(path, []byte("port: 8080\ncache_size: 64\nlimit: 20\n"), 0o644)
	if err := cfg.Reload(context.Background()); err != nil {
		log.Fatal(err)
	}
	fmt.Println(limit.Load(), len(cfg.Status().UnknownKeys))

	os.WriteFile(path, []byte("port: 8080\ncache_size: 64\nlimt: 30\n"), 0o644)
	err = cfg.Reload(context.Background())
	fmt.Println(strings.ReplaceAll(err.Error(), dir+string(os.PathSeparator), ""))
	fmt.Println(limit.Load())

	os.WriteFile(path, []byte("port: 8080\nlimit: 30\n"), 0o644)
	if err := cfg.Reload(context.Background()); err != nil {
		log.Fatal(err)
	}
	fmt.Println(limit.Load(), cfg.Status().UnknownKeys)
	// Output:
	// level=WARN msg="midflight: unknown key, ignored" key=cache_size origin=config.yaml:2:1 err="unknown key \"cache_size\""
	// 20 1
	// midflight: config.yaml:3:1: unknown key "limt"
	// 20
	// 30 []
}

// The sources of a struct var merge, as if every file were read onto one
// struct. Here local.yaml changes the port from base.yaml and keeps its
// host, and the environment changes the pool size and keeps the rest.
func ExampleSet_Define_structs() {
	type DBConfig struct {
		Host     string
		Port     int
		MaxConns int
	}
	dir, err := os.MkdirTemp("", "midflight")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)
	base, local := filepath.Join(dir, "base.yaml"), filepath.Join(dir, "local.yaml")
	os.WriteFile(base, []byte("db:\n  host: db.internal\n  port: 5432\n"), 0o644)
	os.WriteFile(local, []byte("db:\n  port: 5433\n"), 0o644)
	os.Setenv("MYAPP_DB", "{max_conns: 20}")
	defer os.Unsetenv("MYAPP_DB")

	cfg := midflight.New(midflight.WithEnvPrefix("MYAPP"), midflight.WithFiles(base, local),
		midflight.WithLogger(slog.New(slog.DiscardHandler)))
	db := cfg.Define("db", DBConfig{Host: "localhost", Port: 5432, MaxConns: 10}, "database settings")
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%+v from %s\n", db.Load(), db.Info().Source)
	// Output:
	// {Host:db.internal Port:5433 MaxConns:20} from env
}

// Lists take a YAML list, whose items may contain commas, in environment
// variables, flags and Tx.Patch. Text that is not a YAML list is one item,
// commas included, as an IPv6 address with a port or a database address
// is. A flag may be repeated, each use adding its items.
func ExampleSet_Define_lists() {
	flags := flag.NewFlagSet("myapp", flag.ContinueOnError)
	cfg := midflight.New(midflight.WithFlags(flags), midflight.WithLogger(slog.New(slog.DiscardHandler)))
	seeds := cfg.Define("cluster.seeds", []netip.AddrPort(nil), "addresses of the seed nodes")
	tags := cfg.Define("tags", []string{"default"}, "tags of the node", midflight.Dynamic())
	args := []string{"-cluster.seeds=[::1]:7970", "-cluster.seeds", "10.0.0.3:7970", "-tags", "a", "-tags", "b,c", "-tags", "[d, e]"}
	if err := flags.Parse(args); err != nil {
		log.Fatal(err)
	}
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}
	fmt.Println(seeds.Load())
	fmt.Printf("%q\n", tags.Load())
	err := cfg.Update(context.Background(), "admin", func(tx *midflight.Tx) error {
		tx.Patch("tags", "[x, 'y,z']")
		return nil
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%q as %s\n", tags.Load(), tags.Info().Text)
	// Output:
	// [[::1]:7970 10.0.0.3:7970]
	// ["a" "b,c" "d" "e"]
	// ["x" "y,z"] as [x, "y,z"]
}

// PrintDefaults writes the help for a program's settings, for use in the
// Usage function of its flags.
func ExampleSet_PrintDefaults() {
	flags := flag.NewFlagSet("myapp", flag.ContinueOnError)
	cfg := midflight.New(midflight.WithEnvPrefix("MYAPP"), midflight.WithFlags(flags), midflight.WithFilesFlag("config"),
		midflight.WithFiles("/etc/myapp/config.yaml"), midflight.WithOptionalFiles("/etc/myapp/local.yaml"))
	cfg.Define("server.port", 8080, "HTTP listen port", midflight.Between(1, 65535))
	cfg.Define("server.timeout", 5*time.Second, "request timeout", midflight.Positive(), midflight.Dynamic())
	cfg.Define("server.hosts", []string{"localhost"}, "allowed hosts")
	cfg.Define("log.level", slog.LevelInfo, "minimum level of the logs", midflight.Dynamic())
	cfg.Define("api.token", "", "API token", midflight.Secret())
	flags.Usage = func() {
		fmt.Fprintf(flags.Output(), "Usage: %s [flags]\n\n", flags.Name())
		cfg.PrintDefaults(flags.Output())
	}
	flags.SetOutput(os.Stdout)
	flags.Usage()
	// Output:
	// Usage: myapp [flags]
	//
	//   -config file
	//     	read settings from the YAML or JSON file in place of the default files; repeat the flag for more files, later ones taking precedence ($MYAPP_CONFIG: files separated as in PATH; default /etc/myapp/config.yaml, optional /etc/myapp/local.yaml)
	//
	// api:
	//   -api.token string
	//     	API token ($MYAPP_API_TOKEN; secret)
	//
	// log:
	//   -log.level level
	//     	minimum level of the logs ($MYAPP_LOG_LEVEL; default INFO; dynamic)
	//
	// server:
	//   -server.hosts list
	//     	allowed hosts (YAML list, e.g. [a, b]; repeat the flag to add items; $MYAPP_SERVER_HOSTS; default [localhost])
	//   -server.port int
	//     	HTTP listen port ($MYAPP_SERVER_PORT; default 8080)
	//   -server.timeout duration
	//     	request timeout ($MYAPP_SERVER_TIMEOUT; default 5s; dynamic)
}

// WithKeyNaming sets how keys are derived from Go field names, both for
// the fields of a group and for those of struct values.
func ExampleWithKeyNaming() {
	type DBConfig struct {
		MaxConns    int
		IdleTimeout time.Duration
	}
	cfg := midflight.New(midflight.WithKeyNaming(midflight.KebabCase), midflight.WithLogger(slog.New(slog.DiscardHandler)))
	def := DBConfig{MaxConns: 10, IdleTimeout: time.Minute}
	cfg.Bind("db", &def,
		midflight.Field(&def.MaxConns, "most open connections"),
		midflight.Field(&def.IdleTimeout, "how long a connection may stay idle"),
	)
	for info := range cfg.All() {
		fmt.Println(info.Key)
	}
	// Output:
	// db.idle-timeout
	// db.max-conns
}

// WithFiles reads a JSON file as a YAML file, since YAML 1.2 is a
// superset of JSON (see "Files" in the package docs). Here
// WithKeyNaming(LowerCamelCase) gives the fields of a struct the keys that
// JSON usually has, and a reload refuses a duration in nanoseconds, as
// encoding/json writes one, with its line and column.
func ExampleWithFiles_json() {
	type PoolConfig struct { // in the package that uses it
		MaxConns    int
		IdleTimeout time.Duration
		Hosts       []string
	}
	config := `{
	"server": {"port": 9090, "timeout": "30s"},
	"pool": {
		"maxConns": 20,
		"idleTimeout": "2m",
		"hosts": ["db1:5432", "db2:5432"]
	}
}`
	fsys := fstest.MapFS{"config.json": {Data: []byte(config)}}
	cfg := midflight.New(midflight.WithFS(fsys), midflight.WithFiles("config.json"),
		midflight.WithKeyNaming(midflight.LowerCamelCase), midflight.WithLogger(slog.New(slog.DiscardHandler)))
	port := cfg.Define("server.port", 8080, "HTTP listen port", midflight.Between(1, 65535))
	timeout := cfg.Define("server.timeout", 5*time.Second, "request timeout", midflight.Dynamic())
	def := PoolConfig{MaxConns: 10, IdleTimeout: time.Minute}
	pool := cfg.Bind("pool", &def,
		midflight.Field(&def.MaxConns, "most open connections", midflight.Positive()),
		midflight.Field(&def.IdleTimeout, "how long a connection may stay idle"),
		midflight.Field(&def.Hosts, "database hosts"),
	)
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}
	fmt.Println(port.Load(), port.Info().Origin, timeout.Load())
	fmt.Printf("%+v\n", pool.Load())

	fsys["config.json"] = &fstest.MapFile{Data: []byte(strings.Replace(config, `"30s"`, `30000000000`, 1))}
	fmt.Println(cfg.Reload(context.Background()))
	fsys["config.json"] = &fstest.MapFile{Data: []byte(strings.Replace(config, `"30s"`, `"10s"`, 1))}
	fmt.Println(cfg.Reload(context.Background()), timeout.Load(), timeout.Info().Origin)
	// Output:
	// 9090 config.json:2:21 30s
	// {MaxConns:20 IdleTimeout:2m0s Hosts:[db1:5432 db2:5432]}
	// midflight: config.json:2:38: server.timeout: yaml: cannot unmarshal YAML number 30000000000 into Go time.Duration: use a unit, e.g. 5s
	// <nil> 10s config.json:2:38
}

// WithFilesFlag lets the command line (-config, repeatable) or an
// environment variable ($MYAPP_CONFIG, a list like PATH) name the YAML
// files to load. They replace the files given to New, as a flag replaces
// its default.
func ExampleWithFilesFlag() {
	dir, err := os.MkdirTemp("", "midflight")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)
	def := filepath.Join(dir, "default.yaml")
	base, local := filepath.Join(dir, "base.yaml"), filepath.Join(dir, "local.yaml")
	os.WriteFile(def, []byte("workers: 1\nname: default\n"), 0o644)
	os.WriteFile(base, []byte("workers: 2\nname: base\n"), 0o644)
	os.WriteFile(local, []byte("workers: 8\n"), 0o644)
	os.Setenv("MYAPP_CONFIG", base+string(os.PathListSeparator)+local)
	defer os.Unsetenv("MYAPP_CONFIG")

	flags := flag.NewFlagSet("myapp", flag.ExitOnError)
	cfg := midflight.New(midflight.WithEnvPrefix("MYAPP"), midflight.WithFlags(flags), midflight.WithFilesFlag("config"),
		midflight.WithOptionalFiles(def), midflight.WithLogger(slog.New(slog.DiscardHandler)))
	workers := cfg.Define("workers", 1, "number of workers")
	name := cfg.Define("name", "", "instance name")
	flags.Parse(nil)
	if err := cfg.Init(context.Background()); err != nil { // reads cfg.Files()
		log.Fatal(err)
	}
	for _, f := range cfg.Files() {
		fmt.Println(filepath.Base(f.Path), f.Optional)
	}
	fmt.Println(workers.Load(), name.Load())
	// Output:
	// base.yaml false
	// local.yaml false
	// 8 base
}

// WithFS and WithLookupEnv supply a Set's files and environment, so tests
// of a program's configuration need neither temp files nor t.Setenv and
// can run in parallel. Here the program builds its Set in a function, and
// its tests pass the two options with an fstest.MapFS and a map.
func ExampleWithFS() {
	// The program's function; main calls it without options.
	newConfig := func(opts ...midflight.Option) (*midflight.Set, *midflight.Var[int], *midflight.Var[time.Duration]) {
		cfg := midflight.New(append([]midflight.Option{midflight.WithEnvPrefix("MYAPP"), midflight.WithFiles("config.yaml")}, opts...)...)
		port := cfg.Define("server.port", 8080, "port to listen on", midflight.Between(1, 65535))
		timeout := cfg.Define("server.timeout", 5*time.Second, "timeout of a request")
		return cfg, port, timeout
	}

	// A test, which may call t.Parallel:
	fsys := fstest.MapFS{"config.yaml": {Data: []byte("server:\n  port: 9090\n")}}
	env := map[string]string{"MYAPP_SERVER_TIMEOUT": "2s"}
	opts := []midflight.Option{midflight.WithFS(fsys), midflight.WithLookupEnv(func(key string) (string, bool) {
		v, ok := env[key]
		return v, ok
	}), midflight.WithLogger(slog.New(slog.DiscardHandler))}
	cfg, port, timeout := newConfig(opts...)
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}
	fmt.Println(port.Load(), port.Info().Origin, timeout.Load(), timeout.Info().Origin)

	fsys["config.yaml"] = &fstest.MapFile{Data: []byte("server:\n  port: 0\n")}
	cfg, _, _ = newConfig(opts...)
	fmt.Println(cfg.Init(context.Background()))
	// Output:
	// 9090 config.yaml:2:9 2s $MYAPP_SERVER_TIMEOUT
	// midflight: config.yaml:2:9: server.port: 0 is not between 1 and 65535
}

// A command that needs only a few settings, such as a health check run as
// its own process, reads them with a small Set that ignores the other keys
// in the files. An invalid value elsewhere, which the server rejected
// while keeping its last good values, then does not make it fail.
//
// The small Set reads the same files as the program's Set: once the flags
// are parsed, Files returns them, in order, for WithFiles and
// WithOptionalFiles. Here the health check also takes its own flags after
// its name on the command line.
func Example_auxiliaryCommand() {
	dir, err := os.MkdirTemp("", "midflight")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "config.yaml")
	os.WriteFile(path, []byte("server:\n  addr: :9090\n  timeout: soon\n"), 0o644) // timeout is invalid

	// The program's Set defines every setting, so it rejects the file.
	flags := flag.NewFlagSet("myapp", flag.ContinueOnError)
	cfg := midflight.New(midflight.WithFlags(flags), midflight.WithFilesFlag("config"),
		midflight.WithOptionalFiles("/etc/myapp/config.yaml"))
	cfg.Define("server.addr", ":8080", "listen address")
	cfg.Define("server.timeout", 5*time.Second, "request timeout")

	flags.Parse([]string{"-config", path, "healthcheck", "-server.addr=:7070"})
	fmt.Println(cfg.Init(context.Background()) != nil)
	if flags.Arg(0) == "healthcheck" {
		// The health check: a Set of just the settings it needs, over
		// the files of cfg, with a FlagSet of its own.
		checkFlags := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
		opts := []midflight.Option{midflight.WithFlags(checkFlags), midflight.WithUnknownKeys(midflight.IgnoreUnknownKeys)}
		for _, f := range cfg.Files() {
			if f.Optional {
				opts = append(opts, midflight.WithOptionalFiles(f.Path))
			} else {
				opts = append(opts, midflight.WithFiles(f.Path))
			}
		}
		probe := midflight.New(opts...)
		addr := probe.Define("server.addr", ":8080", "listen address")
		checkFlags.Parse(flags.Args()[1:])
		if err := probe.Init(context.Background()); err != nil { // reads the files of -config
			log.Fatal(err)
		}
		fmt.Println(addr.Load(), addr.Info().Source)
	}
	// Output:
	// true
	// :7070 flag
}

// Init and Reload report each problem as an *Error. Ranging over Errors
// lets a program log one record per problem, with its key and origin.
// With RejectUnknownKeys, a misspelt key also fails Init.
func ExampleError() {
	dir, err := os.MkdirTemp("", "midflight")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "config.yaml")
	os.WriteFile(path, []byte("wokers: 4\nserver:\n  port: http\n"), 0o644)

	cfg := midflight.New(midflight.WithFiles(path), midflight.WithUnknownKeys(midflight.RejectUnknownKeys))
	cfg.Define("server.port", 8080, "HTTP listen port")
	cfg.Define("workers", 1, "number of workers")
	err = cfg.Init(context.Background())
	for e := range midflight.Errors(err) {
		fmt.Printf("key=%s source=%s origin=%s: %v\n", e.Key, e.Source, strings.TrimPrefix(e.Origin, dir+string(os.PathSeparator)), e.Err)
	}
	// Output:
	// key=wokers source=file origin=config.yaml:1:1: unknown key "wokers"
	// key=server.port source=file origin=config.yaml:3:9: yaml: cannot unmarshal YAML string "http" into Go int
}

// A KeyValues var holds KEY=VALUE pairs, such as the environment of code
// a server runs. Pairs merge by key across files, environment and flags;
// the last value of a key wins. Text that does not start with "[" is a
// single pair, commas included.
func ExampleKeyValues() {
	dir, err := os.MkdirTemp("", "midflight")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)
	base, local := filepath.Join(dir, "base.yaml"), filepath.Join(dir, "local.yaml")
	os.WriteFile(base, []byte("runtime:\n  env:\n    - A=1\n    - B=2\n"), 0o644)
	os.WriteFile(local, []byte("runtime:\n  env: [B=3, C=x=y]\n"), 0o644)
	os.Setenv("MYAPP_RUNTIME_ENV", "FEATURE_FLAGS=store,events")
	defer os.Unsetenv("MYAPP_RUNTIME_ENV")

	flags := flag.NewFlagSet("myapp", flag.ContinueOnError)
	cfg := midflight.New(midflight.WithFiles(base, local), midflight.WithEnvPrefix("MYAPP"), midflight.WithFlags(flags),
		midflight.WithLogger(slog.New(slog.DiscardHandler)))
	env := cfg.Define("runtime.env", midflight.KeyValues(nil), "environment of the runtime modules")
	if err := flags.Parse([]string{"-runtime.env", "A=9", "-runtime.env", "D=4"}); err != nil {
		log.Fatal(err)
	}
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}
	pairs := env.Load()
	fmt.Println(pairs["A"], pairs["B"], pairs["C"], pairs["D"], pairs["FEATURE_FLAGS"])
	fmt.Println(env.Info().Text)
	// Output:
	// 9 3 x=y 4 store,events
	// [A=9, B=3, C=x=y, D=4, "FEATURE_FLAGS=store,events"]
}

// Alias keeps the old key of a renamed var, so files, environment
// variables and flags written for an earlier version still set it. Each
// use of an old key is reported.
func ExampleAlias() {
	dir, err := os.MkdirTemp("", "midflight")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "config.yaml")
	os.WriteFile(path, []byte("runtime:\n  min_count: 32 # renamed lua_min_count in v2\n"), 0o644)

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		switch a.Key {
		case slog.TimeKey:
			return slog.Attr{}
		case "origin":
			return slog.String(a.Key, strings.TrimPrefix(a.Value.String(), dir+string(os.PathSeparator)))
		}
		return a
	}}))
	cfg := midflight.New(midflight.WithFiles(path), midflight.WithLogger(logger))
	type RuntimeConfig struct {
		LuaMinCount int `yaml:"lua_min_count" usage:"Lua VMs kept ready"`
	}
	def := RuntimeConfig{LuaMinCount: 16}
	runtimeCfg := cfg.Bind("runtime", &def, midflight.Field(&def.LuaMinCount, "", midflight.Alias("min_count")))
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}
	fmt.Println(runtimeCfg.Load().LuaMinCount)
	for _, use := range cfg.Status().DeprecatedKeys {
		fmt.Println(strings.TrimPrefix(use, dir+string(os.PathSeparator)))
	}
	// Output:
	// level=INFO msg="midflight: config loaded" files=1 vars=1 changes=1 default=0 file=1 env=0 flag=0 override=0
	// level=WARN msg="midflight: deprecated key" key=runtime.lua_min_count old=runtime.min_count use=runtime.lua_min_count origin=config.yaml:2:3
	// 32
	// config.yaml: "runtime.min_count" (use "runtime.lua_min_count")
}

// EnvFile reads a secret from the file named by an environment variable,
// the way Docker and Kubernetes mount secrets, rather than from the
// environment or the command line.
func ExampleEnvFile() {
	dir, err := os.MkdirTemp("", "midflight")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)
	secret := filepath.Join(dir, "db_password")
	os.WriteFile(secret, []byte("s3cr3t\n"), 0o600)
	os.Setenv("MYAPP_DB_PASSWORD_FILE", secret)
	defer os.Unsetenv("MYAPP_DB_PASSWORD_FILE")

	cfg := midflight.New(midflight.WithEnvPrefix("MYAPP"), midflight.WithLogger(slog.New(slog.DiscardHandler)))
	password := cfg.Define("db.password", "", "database password", midflight.Secret(), midflight.EnvFile())
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}
	info := password.Info()
	fmt.Println(len(password.Load()), info.Source, info.Origin, password)
	// Output:
	// 6 env $MYAPP_DB_PASSWORD_FILE [redacted]
}

// A read copies the slices, maps and pointers of a value, but shares the
// fields tagged yaml:"-", such as a *tls.Config that the program sets, and
// the unexported fields: the Set calls no Clone method, and the program
// must not modify what they point to.
func ExampleVar_Load_shared() {
	type server struct {
		Addr  string
		Peers []string
		TLS   *tls.Config `yaml:"-"` // set by the program
	}
	def := server{Addr: ":8443", Peers: []string{"a"}, TLS: &tls.Config{MinVersion: tls.VersionTLS13}}
	cfg := midflight.New(midflight.WithLogger(slog.New(slog.DiscardHandler)))
	srv := cfg.Define("server", def, "HTTPS server")
	if err := cfg.Init(context.Background()); err != nil {
		log.Fatal(err)
	}
	s := srv.Load()
	s.Peers[0] = "b" // changes the copy only
	fmt.Println(srv.Load().Peers, srv.Load().TLS == def.TLS)
	// Output:
	// [a] true
}
