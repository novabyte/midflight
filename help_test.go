// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"log/slog"
	"strings"
	"testing"
	"time"
)

// TestPrintDefaults pins the help output of a Set.
func TestPrintDefaults(t *testing.T) {
	t.Parallel()
	flags := newFlags()
	flags.Bool("v", false, "verbose")
	s := New(WithEnvPrefix("APP"), WithFlags(flags), WithFilesFlag("config"), WithLogger(discard))
	s.Define("workers", 4, "number of workers", Dynamic())
	s.Define("debug", false, "debug mode")
	s.Define("server.addr", ":8080", "listen `address`")
	s.Define("server.timeout", 5*time.Second, "request timeout", Dynamic())
	s.Define("server.hosts", []string{"a"}, "allowed hosts")
	s.Define("db.password", "s3cret", "database password", Secret())
	s.Define("log.level", slog.LevelInfo, "log level", Dynamic())
	s.Define("log.format", "", "log format")
	var b strings.Builder
	s.PrintDefaults(&b)
	want := `  -config file
    	read settings from the YAML or JSON file; repeat the flag for more files, later ones taking precedence ($APP_CONFIG: files separated as in PATH)
  -v
    	verbose

  -debug
    	debug mode ($APP_DEBUG)
  -workers int
    	number of workers ($APP_WORKERS; default 4; dynamic)

db:
  -db.password string
    	database password ($APP_DB_PASSWORD; secret)

log:
  -log.format string
    	log format ($APP_LOG_FORMAT)
  -log.level level
    	log level ($APP_LOG_LEVEL; default INFO; dynamic)

server:
  -server.addr address
    	listen address ($APP_SERVER_ADDR; default ":8080")
  -server.hosts list
    	allowed hosts (YAML list, e.g. [a, b]; repeat the flag to add items; $APP_SERVER_HOSTS; default [a])
  -server.timeout duration
    	request timeout ($APP_SERVER_TIMEOUT; default 5s; dynamic)
`
	if got := b.String(); got != want {
		t.Errorf("help:\n%s\nwant:\n%s", got, want)
	}

	// The files flag replaces the files of WithFiles and WithOptionalFiles,
	// so its usage lists them as its default, in order.
	for _, tc := range []struct {
		opts []Option
		want string
	}{
		{nil, "read settings from the YAML or JSON file; repeat the flag for more files, later ones taking precedence"},
		{[]Option{WithOptionalFiles("local.yaml"), WithFiles("base.yaml")},
			"read settings from the YAML or JSON file in place of the default files; repeat the flag for more files, later ones taking precedence (default optional local.yaml, base.yaml)"},
		{[]Option{WithFiles("base.yaml"), WithEnvPrefix("APP"), WithOptionalFiles("local.yaml")},
			`read settings from the YAML or JSON file in place of the default files; repeat the flag for more files, later ones taking precedence ($APP_CONFIG: files separated as in PATH; default base.yaml, optional local.yaml)`},
	} {
		flags := newFlags()
		New(append(tc.opts, WithFlags(flags), WithFilesFlag("config"))...)
		var b strings.Builder
		flags.SetOutput(&b)
		flags.PrintDefaults()
		if want := "  -config file\n    \t" + tc.want + "\n"; b.String() != want {
			t.Errorf("files flag:\n%q\nwant:\n%q", b.String(), want)
		}
	}

	s = New(WithLogger(discard))
	s.Define("a.b", true, "on", Dynamic())
	b.Reset()
	s.PrintDefaults(&b)
	if want := "a:\n  a.b bool\n    \ton (default true; dynamic)\n"; b.String() != want {
		t.Errorf("help without flags:\n%q\nwant:\n%q", b.String(), want)
	}
}
