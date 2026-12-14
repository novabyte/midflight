// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"bytes"
	"context"
	"io"
	"log"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// TestStartupLogs checks that Init logs one summary after its observers
// run, so it follows a level they set, and per-var records at trace level.
func TestStartupLogs(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	level := new(slog.LevelVar)
	flags := newFlags()
	s := New(WithFiles(writeFile(t, "log:\n  level: WARN\n")), WithFlags(flags), WithLogger(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: level}))))
	lvl := s.Define("log.level", slog.LevelInfo, "", Dynamic())
	s.Define("port", 80, "")
	lvl.Observe(context.Background(), func(c Change[slog.Level]) { level.Set(c.Value) })
	if err := flags.Parse([]string{"-port=81"}); err != nil {
		t.Fatal(err)
	}
	if out := logs.String(); out != "" {
		t.Errorf("logs before Init:\n%s", out)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if out := logs.String(); out != "" {
		t.Errorf("logs at WARN:\n%s", out)
	}

	var info syncBuffer
	s = New(WithFiles(writeFile(t, "a: 2\n")), WithFlags(newFlags()), WithLogger(textLogger(&info, false)))
	s.Define("a", 1, "")
	s.Define("b", 1, "")
	s.flags.Parse([]string{"-b=2"})
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := `level=INFO msg="midflight: config loaded" files=1 vars=2 changes=2 default=0 file=1 env=0 flag=1 override=0` + "\n"
	if got := info.String(); got != want {
		t.Errorf("logs:\n%s\nwant:\n%s", got, want)
	}
}

// TestReloadFailureLogs checks that an updater logs a failed reload as
// one record per problem, with its key and origin.
func TestReloadFailureLogs(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	path := writeFile(t, "a: 1\n")
	s := New(WithFiles(path), WithLogger(textLogger(&logs, false)))
	s.Define("a", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	replaceFile(t, path, "zz: 1\na: x\n")
	_, err := s.reloadAs(t.Context(), TriggerSignal)
	s.logReloadFailure("signal", err)
	for _, want := range []string{
		`level=ERROR msg="midflight: reload failed, values unchanged" updater=signal key=zz origin=` + path + `:1:1 err=`,
		`level=ERROR msg="midflight: reload failed, values unchanged" updater=signal key=a origin=` + path + `:2:4 err=`,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("no record %s in:\n%s", want, logs.String())
		}
	}
}

// TestHiddenValueLogged checks that a change of the files hidden by an
// override is logged at Info, but not the values hidden at Init.
func TestHiddenValueLogged(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	flags := newFlags()
	path := writeFile(t, "a: 1\nb: 1\ntoken: x\n")
	s := New(WithFiles(path), WithFlags(flags), WithLogger(textLogger(&logs, false)))
	a := s.Define("a", 0, "", Dynamic())
	s.Define("b", 0, "", Dynamic())
	token := s.Define("token", "", "", Secret(), Dynamic())
	if err := flags.Parse([]string{"-b=5"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := a.Override(t.Context(), 5, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := token.Override(t.Context(), "y", "admin"); err != nil {
		t.Fatal(err)
	}
	replaceFile(t, path, "a: 2\nb: 2\ntoken: z\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	var hidden []string
	for line := range strings.Lines(logs.String()) {
		if strings.Contains(line, "hidden value changed") {
			hidden = append(hidden, strings.TrimSpace(line))
		}
	}
	want := []string{
		`level=INFO msg="midflight: hidden value changed" key=a value=2 source=file origin=` + path + `:1:4 hidden_by=override hidden_by_origin=admin`,
		`level=INFO msg="midflight: hidden value changed" key=b value=2 source=file origin=` + path + `:2:4 hidden_by=flag hidden_by_origin=-b`,
		`level=INFO msg="midflight: hidden value changed" key=token value=[redacted] source=file origin=` + path + `:3:8 hidden_by=override hidden_by_origin=admin`,
	}
	if !slices.Equal(hidden, want) {
		t.Errorf("hidden value logs:\n%s\nwant:\n%s", strings.Join(hidden, "\n"), strings.Join(want, "\n"))
	}
}

// TestChangeLogs checks the Info records of changes: a changed value, a
// changed source or origin alone, and a cleared override (cleared_by). A
// move within the files and an unchanged override log nothing at Info.
func TestChangeLogs(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	path := writeFile(t, "a: 3\n")
	s := New(WithFiles(path), WithLogger(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	}))))
	a := s.Define("a", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	replaceFile(t, path, "\na: 3\n") // the origin alone, within the files: trace only
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	a.Override(t.Context(), 1, "")
	a.Override(t.Context(), 1, "")
	a.Override(t.Context(), 2, "peer:b")
	a.Override(t.Context(), 2, "admin")
	a.ClearOverride(t.Context(), "admin")
	syncSet(t, s)
	want := `level=INFO msg="midflight: config loaded" files=1 vars=1 changes=1 default=0 file=1 env=0 flag=0 override=0
level=INFO msg="midflight: value changed" key=a value=1 source=override origin=""
level=INFO msg="midflight: value changed" key=a value=2 source=override origin=peer:b
level=INFO msg="midflight: source changed" key=a source=override origin=admin
level=INFO msg="midflight: value changed" key=a value=3 source=file origin=` + path + `:2:4 cleared_by=admin
`
	if logs.String() != want {
		t.Errorf("logs:\n%s\nwant:\n%s", logs.String(), want)
	}
}

// TestUnknownEnv checks that Init lists in Status.UnknownEnv, and logs at
// Warn by name only (cut to 100 bytes, once per cut name), the prefixed
// variables no var reads, except empty ones and Kubernetes service links.
// It lists them whatever the logger and unknown keys policy (the last
// one applies), except with IgnoreUnknownKeys or without a prefix. A read
// after a failed Init lists them again; one after a successful read does
// not.
func TestUnknownEnv(t *testing.T) {
	// Not parallel: t.Setenv.
	long := "UE_" + strings.Repeat("L", 120)
	for name, value := range map[string]string{
		"UE_A":                 "1",
		"UE_TYPO":              "s3cret",
		"UE_SERVER_PORT":       "8080",
		"UE_EMPTY":             "",
		"UE_CONFIG":            writeFile(t, "a: 2\n"),
		"UEX_A":                "1",
		"UE_SERVICE_HOST":      "10.0.0.1",
		"UE_SERVICE_PORT":      "80",
		"UE_SERVICE_PORT_HTTP": "80",
		"UE_PORT":              "tcp://10.0.0.1:80",
		"UE_PORT_80_TCP":       "tcp://10.0.0.1:80",
		"UE_PORT_80_TCP_PROTO": "tcp",
		"UE_PORT_80_TCP_PORT":  "80",
		"UE_PORT_80_TCP_ADDR":  "10.0.0.1",
		long:                   "1",
		long + "2":             "1",
	} {
		t.Setenv(name, value)
	}
	load := func(opts ...Option) (warnings string, unknown []string) {
		t.Helper()
		var logs syncBuffer
		s := New(append([]Option{WithLogger(textLogger(&logs, false)), WithFilesFlag("config"),
			withLogDest(textLogger(&logs, false).Handler())}, opts...)...) // for WithLogger(nil)
		s.Define("a", 0, "")
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		for line := range strings.Lines(logs.String()) {
			if strings.HasPrefix(line, "level=WARN") {
				warnings += line
			}
		}
		st := s.Status()
		if !st.OK() {
			t.Errorf("status not OK: %+v", st)
		}
		return warnings, st.UnknownEnv
	}
	cut := long[:maxQuoted] + "..."
	wantList := []string{cut, "UE_SERVER_PORT", "UE_TYPO"}
	want := `level=WARN msg="midflight: unknown environment variable, ignored" var=` + cut + `
level=WARN msg="midflight: unknown environment variable, ignored" var=UE_SERVER_PORT
level=WARN msg="midflight: unknown environment variable, ignored" var=UE_TYPO
`
	if got, list := load(WithEnvPrefix("UE")); got != want || !slices.Equal(list, wantList) {
		t.Errorf("warnings:\n%s\nwant:\n%s\nUnknownEnv %q, want %q", got, want, list, wantList)
	}
	if got, list := load(WithEnvPrefix("UE"), WithLogger(nil)); got != want || !slices.Equal(list, wantList) {
		t.Errorf("without a logger: warnings:\n%s\nwant:\n%s\nUnknownEnv %q, want %q", got, want, list, wantList)
	}
	if got, list := load(WithEnvPrefix("UE"), WithLogger(slog.New(slog.DiscardHandler))); got != "" || !slices.Equal(list, wantList) {
		t.Errorf("with a logger that discards: warnings:\n%s\nUnknownEnv %q, want %q", got, list, wantList)
	}
	var logs syncBuffer
	quiet := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelError}))
	if _, list := load(WithEnvPrefix("UE"), WithLogger(quiet)); logs.String() != "" || !slices.Equal(list, wantList) {
		t.Errorf("with Warn disabled: logs:\n%s\nUnknownEnv %q, want %q", logs.String(), list, wantList)
	}
	for _, tt := range []struct {
		name     string
		policies []UnknownKeys
	}{
		{"reject on reload", []UnknownKeys{RejectUnknownKeysOnReload}},
		{"reject", []UnknownKeys{RejectUnknownKeys}},
		{"warn", []UnknownKeys{WarnUnknownKeys}},
		{"ignore then warn", []UnknownKeys{IgnoreUnknownKeys, WarnUnknownKeys}},
	} {
		opts := []Option{WithEnvPrefix("UE")}
		for _, u := range tt.policies {
			opts = append(opts, WithUnknownKeys(u))
		}
		if got, list := load(opts...); got != want || !slices.Equal(list, wantList) {
			t.Errorf("with %s: warnings:\n%s\nwant:\n%s\nUnknownEnv %q, want %q", tt.name, got, want, list, wantList)
		}
	}
	if got, list := load(WithEnvPrefix("UE"), WithUnknownKeys(IgnoreUnknownKeys)); got != "" || list != nil {
		t.Errorf("with IgnoreUnknownKeys: warnings:\n%s\nUnknownEnv %q", got, list)
	}
	if got, list := load(); got != "" || list != nil {
		t.Errorf("without a prefix: warnings:\n%s\nUnknownEnv %q", got, list)
	}

	// Status returns a copy. Every read of the environment lists the
	// variables again until one succeeds.
	path := writeFile(t, "a: x\n")
	s := New(WithFiles(path), WithEnvPrefix("UE"), WithLogger(discard))
	s.Define("a", 0, "", Dynamic())
	s.Define("config", "", "")
	if s.Init(t.Context()) == nil {
		t.Fatal("Init succeeded")
	}
	st := s.Status()
	if !slices.Equal(st.UnknownEnv, wantList) {
		t.Errorf("after a failed Init: UnknownEnv %q, want %q", st.UnknownEnv, wantList)
	}
	st.UnknownEnv[0] = "changed"
	if got := s.Status().UnknownEnv; got[0] != cut {
		t.Errorf("UnknownEnv is not a copy: %q", got)
	}
	t.Setenv("UE_LATER", "1")
	replaceFile(t, path, "a: 1\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"UE_LATER", cut, "UE_SERVER_PORT", "UE_TYPO"}; !slices.Equal(s.Status().UnknownEnv, want) {
		t.Errorf("after a Reload after a failed Init: UnknownEnv %q, want %q", s.Status().UnknownEnv, want)
	}
	t.Setenv("UE_AFTER", "1")
	replaceFile(t, path, "a: 2\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"UE_LATER", cut, "UE_SERVER_PORT", "UE_TYPO"}; !slices.Equal(s.Status().UnknownEnv, want) {
		t.Errorf("after a Reload: UnknownEnv %q, want %q (the environment is read once)", s.Status().UnknownEnv, want)
	}
}

// TestPanicLogs checks the Error records of panics: one for an observer
// after Init, with its key, origin and stack, and one per problem of an
// updater's reload that a check made fail, with the stack.
func TestPanicLogs(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	path := writeFile(t, "a: 1\n")
	s := New(WithFiles(path), WithLogger(textLogger(&logs, false)))
	a := s.Define("a", 0, "", Dynamic(), Check(checkBug))
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	a.Observe(context.Background(), func(c Change[int]) {
		if c.Value == 2 {
			panic("observer bug")
		}
	})
	if err := a.Override(t.Context(), 2, "admin"); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s) // else the observer may get only the value of the clear
	if err := a.ClearOverride(t.Context(), "admin"); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	replaceFile(t, path, "a: 13\n")
	_, err := s.reloadAs(t.Context(), TriggerSignal)
	s.logReloadFailure("signal", err)
	for _, want := range []string{
		`level=ERROR msg="midflight: observer panicked, values applied" key=a origin=admin err="midflight: admin: a: panic: observer bug" stack="goroutine `,
		`level=ERROR msg="midflight: reload failed, values unchanged" updater=signal key=a origin=` + path + `:1:4 err=` + strconv.Quote("midflight: "+path+":1:4: a: panic: check bug") + ` stack="goroutine `,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("no record %s in\n%s", want, logs.String())
		}
	}
	if n := strings.Count(logs.String(), "level=ERROR"); n != 2 {
		t.Errorf("%d Error records, want 2:\n%s", n, logs.String())
	}
}

// marshalBug is a text value whose MarshalText panics for the text "bug".
type marshalBug string

func (p marshalBug) MarshalText() ([]byte, error) {
	if p == "bug" {
		panic("marshal bug")
	}
	return []byte(p), nil
}

func (p *marshalBug) UnmarshalText(b []byte) error {
	*p = marshalBug(b)
	return nil
}

// TestMarshalPanics checks that a marshaler panic while formatting a value
// for update logs (a change, a hidden value, a value pending a restart) is
// recovered: the update succeeds, the record shows a placeholder, and the
// panic is logged at Error with its stack and reported to Panicked. Reads
// that format the value (String, Info.Text, Set.All, the flag's String,
// PrintDefaults) and Define for a flag's default let it reach the caller.
func TestMarshalPanics(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	var r recorder
	flags := newFlags()
	path := writeFile(t, "a: ok\nb: ok\nc: ok\n")
	s := New(WithFiles(path), WithFlags(flags), WithLogger(textLogger(&logs, false)), WithMetricsHooks(r.metrics()))
	a := s.Define("a", marshalBug(""), "", Dynamic())
	b := s.Define("b", marshalBug(""), "", Dynamic())
	c := s.Define("c", marshalBug(""), "")
	if err := flags.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := a.Override(t.Context(), "bug", "admin"); err != nil {
		t.Fatalf("Override: %v", err)
	}
	if err := b.Override(t.Context(), "x", "admin"); err != nil {
		t.Fatal(err)
	}
	replaceFile(t, path, "a: ok\nb: bug\nc: bug\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	syncSet(t, s)
	if got := a.Load(); got != "bug" {
		t.Errorf("a = %q, want the override", got)
	}
	if got := c.Info(); !got.RestartRequired {
		t.Errorf("c: no restart required: %+v", got)
	}
	r.wantPanics(t, "a/marshal", "b/marshal", "c/marshal")
	for _, want := range []string{
		`level=INFO msg="midflight: value changed" key=a value="[marshaler panicked]" source=override origin=admin` + "\n",
		`level=ERROR msg="midflight: marshaler panicked, values applied" key=a origin=admin err="midflight: admin: a: panic: marshal bug" stack="goroutine `,
		`level=INFO msg="midflight: hidden value changed" key=b value="[marshaler panicked]" source=file origin=` + path + `:2:4 hidden_by=override hidden_by_origin=admin` + "\n",
		`level=ERROR msg="midflight: marshaler panicked, values applied" key=b origin=` + path + `:2:4 err=`,
		`level=WARN msg="midflight: value changed, restart required" key=c value="[marshaler panicked]" source=file origin=` + path + `:3:4` + "\n",
		`level=ERROR msg="midflight: marshaler panicked, values applied" key=c origin=` + path + `:3:4 err=`,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("no record %s in\n%s", want, logs.String())
		}
	}
	if n := strings.Count(logs.String(), "level=ERROR"); n != 3 {
		t.Errorf("%d Error records, want 3:\n%s", n, logs.String())
	}

	wantPanicMsg(t, "marshal bug", func() { _ = a.String() })
	wantPanicMsg(t, "marshal bug", func() { _ = a.Info() })
	wantPanicMsg(t, "marshal bug", func() {
		for range s.All() {
		}
	})
	wantPanicMsg(t, "marshal bug", func() { _ = flags.Lookup("a").Value.String() })
	s = New(WithLogger(discard))
	s.Define("d", marshalBug("bug"), "")
	wantPanicMsg(t, "marshal bug", func() { s.PrintDefaults(io.Discard) })
	wantPanicMsg(t, "marshal bug", func() { New(WithFlags(newFlags())).Define("d", marshalBug("bug"), "") })
}

// TestDefaultLogger checks that a Set without a logger, or with a nil one,
// writes Warn and Error records to the default logger (here the withLogDest
// destination) and drops Info and trace records even if it enables them.
// Levels the destination disables are dropped too, and a discarding logger
// silences the Set.
func TestDefaultLogger(t *testing.T) {
	t.Parallel()
	// run makes a Set write records of every level, with Info and trace
	// ones throughout: Warn for an unknown key, an old key, a value pending
	// a restart and a file Watch cannot find, and Error for an observer
	// panic after Init and a failed updater reload. It returns the sorted
	// level and message of each record that reached a destination enabling
	// level.
	run := func(level slog.Level, opts ...Option) []string {
		t.Helper()
		var logs syncBuffer
		path := writeFile(t, "port: 1\nold_limit: 1\nextra: 1\n")
		s := New(append([]Option{WithFiles(path), WithUnknownKeys(WarnUnknownKeys),
			withLogDest(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: level}))}, opts...)...)
		s.Define("port", 0, "")
		limit := s.Define("limit", 0, "", Dynamic(), Alias("old_limit"))
		limit.Observe(context.Background(), func(c Change[int]) {
			if c.Value == 3 {
				panic("observer bug")
			}
		})
		if err := s.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		replaceFile(t, path, "port: 2\nold_limit: 2\nextra: 1\n")
		if err := s.Reload(t.Context()); err != nil {
			t.Fatal(err)
		}
		syncSet(t, s)
		if err := limit.Override(context.Background(), 3, "admin"); err != nil {
			t.Fatal(err)
		}
		syncSet(t, s)
		replaceFile(t, path, "port: 2\nold_limit: x\nextra: 1\n")
		_, err := s.reloadAs(t.Context(), TriggerSignal)
		if err == nil {
			t.Fatal("the reload of an invalid file succeeded")
		}
		s.logReloadFailure("signal", err)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		w := watcher{seen: make(map[string]os.FileInfo), failed: make(map[string]string)}
		w.changed(context.Background(), s)
		var records []string
		for line := range strings.Lines(logs.String()) {
			_, record, _ := strings.Cut(line, " level=")
			record, _, _ = strings.Cut(record, `" `)
			records = append(records, record+`"`)
		}
		slices.Sort(records)
		return records
	}
	want := []string{
		`ERROR msg="midflight: observer panicked, values applied"`,
		`ERROR msg="midflight: reload failed, values unchanged"`,
		`WARN msg="midflight: cannot watch file, values unchanged"`,
		`WARN msg="midflight: deprecated key"`,
		`WARN msg="midflight: unknown key, ignored"`,
		`WARN msg="midflight: value changed, restart required"`,
	}
	if got := run(LevelTrace); !slices.Equal(got, want) {
		t.Errorf("without a logger: records\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if got := run(LevelTrace, WithLogger(nil)); !slices.Equal(got, want) {
		t.Errorf("with a nil logger: records\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if got := run(slog.LevelError); !slices.Equal(got, want[:2]) {
		t.Errorf("with a destination at Error: records\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want[:2], "\n"))
	}
	if got := run(LevelTrace, WithLogger(slog.New(slog.DiscardHandler))); len(got) != 0 {
		t.Errorf("with a logger that discards: records\n%s", strings.Join(got, "\n"))
	}

	s := New(withLogDest(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: LevelTrace})))
	for _, level := range []slog.Level{LevelTrace, slog.LevelDebug, slog.LevelInfo, slog.LevelWarn, slog.LevelError} {
		want := level >= slog.LevelWarn
		if got := s.logger().Enabled(context.Background(), level); got != want {
			t.Errorf("Enabled(%v) = %v, want %v", level, got, want)
		}
		if level < slog.LevelWarn && defaultLogger.Enabled(context.Background(), level) {
			t.Errorf("the default logger enables %v", level)
		}
	}

	// The attributes and groups of a derived logger reach the destination
	// with the records.
	var logs syncBuffer
	l := slog.New(defaultHandler{dest: textLogger(&logs, true).Handler()}).With("a", 1).WithGroup("g").With("b", 2)
	l.Info("dropped", "c", 3)
	l.Warn("kept", "c", 3)
	if got, want := logs.String(), `level=WARN msg=kept a=1 g.b=2 g.c=3`+"\n"; got != want {
		t.Errorf("derived logger: logs\n%s\nwant\n%s", got, want)
	}
}

// TestDefaultLoggerSetDefault checks that a Set without a logger writes
// Warn records with the default logger current at each record, so a
// program calling slog.SetDefault after New gets them, but none of its
// Info and trace records, although that logger enables them.
func TestDefaultLoggerSetDefault(t *testing.T) {
	// Not parallel: slog.SetDefault changes the logger of the whole process.
	path := writeFile(t, "default_port: 1\ndefault_limit: 1\n")
	s := New(WithFiles(path))
	s.Define("default_port", 0, "")
	s.Define("default_limit", 0, "", Dynamic())

	var logs syncBuffer
	prev, w, flags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(textLogger(&logs, true))
	defer func() {
		slog.SetDefault(prev)
		log.SetOutput(w) // SetDefault sends the output of package log to the new logger
		log.SetFlags(flags)
	}()
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	replaceFile(t, path, "default_port: 2\ndefault_limit: 2\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	out := logs.String()
	if want := `level=WARN msg="midflight: value changed, restart required" key=default_port value=2 source=file`; !strings.Contains(out, want) {
		t.Errorf("no record %s in\n%s", want, out)
	}
	for line := range strings.Lines(out) {
		if !strings.HasPrefix(line, "level=WARN ") && !strings.HasPrefix(line, "level=ERROR ") && strings.Contains(line, `msg="midflight: `) {
			t.Errorf("record below Warn: %s", line)
		}
	}
}

// TestTrace checks that records at LevelTrace are written only if the
// handler enables the level, and never show the value of a secret var.
func TestTrace(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	path := writeFile(t, "a: 1\ntoken: s3cret-file\n")
	s := New(WithFiles(path), WithLogger(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: LevelTrace}))))
	a := s.Define("a", 0, "", Dynamic())
	token := s.Define("token", "", "", Secret(), Dynamic())
	s.Check(func(*Snapshot) error { return nil })
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	a.Observe(context.Background(), func(Change[int]) {})
	if err := token.Override(t.Context(), "s3cret-override", "admin"); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s) // the records of its delivery too
	out := logs.String()
	for _, want := range []string{
		`level=DEBUG-4 msg="midflight: reading sources" init=true files=1 vars=2`,
		`msg="midflight: file read" path=` + path + ` bytes=24`,
		`msg="midflight: checks of the set ran" checks=1 failed=0`,
		`msg="midflight: update applied" layers=4 changes=2`,
		`msg="midflight: notifying observers" keys="[a token]" changes=2 observers=0`,
		`msg="midflight: value loaded" key=a source=file origin=` + path + `:1:4`,
		`msg="midflight: value loaded" key=token source=file origin=` + path + `:2:8`,
		`level=INFO msg="midflight: config loaded" files=1 vars=2 changes=2 default=0 file=2 env=0 flag=0 override=0`,
		`msg="midflight: setting a source" key=token source=override origin=admin clear=false`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no record %s in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "s3cret") {
		t.Errorf("trace shows a secret:\n%s", out)
	}

	// Without LevelTrace enabled, Init logs only its summary.
	var info syncBuffer
	s = New(WithFiles(writeFile(t, "a: 1\n")), WithLogger(slog.New(slog.NewTextHandler(&info, &slog.HandlerOptions{Level: slog.LevelDebug}))))
	s.Define("a", 0, "", Dynamic())
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if out := info.String(); strings.Contains(out, "DEBUG-4") || strings.Contains(out, "value") ||
		!strings.Contains(out, `msg="midflight: config loaded" files=1 vars=1 changes=1 default=0 file=1 env=0 flag=0 override=0`) {
		t.Errorf("logs without trace:\n%s", out)
	}
}

// TestSetLogger checks that SetLogger sends the records written after it
// returns to the new logger, also those of a change applied before but
// delivered after, and that SetLogger(nil) brings back the logger of a Set
// without WithLogger, which drops Info records and sends Warn and Error
// ones to slog.Default (here the withLogDest destination).
func TestSetLogger(t *testing.T) {
	t.Parallel()
	var first, second, third, dest syncBuffer
	s := New(WithLogger(textLogger(&first, false)), withLogDest(slog.NewTextHandler(&dest, nil)))
	v := s.Define("v", 0, "", Dynamic())
	block, release := make(chan struct{}), make(chan struct{})
	v.Observe(context.Background(), func(c Change[int]) {
		switch c.Value {
		case 4:
			panic("observer bug")
		case 5:
			close(block)
			<-release
		}
	})
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	set := func(n int) {
		t.Helper()
		if err := v.Override(context.Background(), n, "admin"); err != nil {
			t.Fatal(err)
		}
	}
	changed := func(n int) string { return `msg="midflight: value changed" key=v value=` + strconv.Itoa(n) + " " }
	set(1)
	syncSet(t, s)
	s.SetLogger(textLogger(&second, false))
	set(2)
	syncSet(t, s)
	if !strings.Contains(first.String(), changed(1)) || strings.Contains(first.String(), changed(2)) || !strings.Contains(second.String(), changed(2)) {
		t.Errorf("after SetLogger: first logger\n%s\nsecond logger\n%s", first.String(), second.String())
	}

	// The change to 6 is applied while the delivery of 5 waits, and
	// delivered after SetLogger.
	set(5)
	<-block
	set(6)
	s.SetLogger(textLogger(&third, false))
	close(release)
	syncSet(t, s)
	if !strings.Contains(second.String(), changed(5)) || strings.Contains(second.String(), changed(6)) || !strings.Contains(third.String(), changed(6)) {
		t.Errorf("a change delivered after SetLogger: second logger\n%s\nthird logger\n%s", second.String(), third.String())
	}

	s.SetLogger(nil)
	set(3)
	set(4)
	syncSet(t, s)
	if strings.Contains(third.String(), changed(3)) || strings.Contains(dest.String(), changed(3)) {
		t.Errorf("after SetLogger(nil), an Info record was written: third logger\n%s\ndefault\n%s", third.String(), dest.String())
	}
	if !strings.Contains(dest.String(), `level=ERROR msg="midflight: observer panicked, values applied"`) {
		t.Errorf("after SetLogger(nil), the default destination has no Error record:\n%s", dest.String())
	}
}

// TestSetLoggerConcurrent swaps the logger of a Set, from other goroutines,
// from an observer and from a Set check, while updates are applied and
// delivered, so that the race detector sees any unsynchronized access.
// Once the swaps stop, the records go to the last logger.
func TestSetLoggerConcurrent(t *testing.T) {
	t.Parallel()
	var a, b, last countHandler
	loggers := []*slog.Logger{slog.New(&a), slog.New(&b), nil}
	s := New(WithLogger(slog.New(&a)))
	v := s.Define("v", 0, "", Dynamic())
	var swaps atomic.Int64
	swap := func() { s.SetLogger(loggers[swaps.Add(1)%int64(len(loggers))]) }
	s.Check(func(snap *Snapshot) error {
		if v.In(snap)%7 == 0 {
			swap()
		}
		return nil
	})
	v.Observe(context.Background(), func(c Change[int]) {
		if c.Value%5 == 0 {
			swap()
		}
	})
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Go(func() {
			for i := range 200 {
				if g == 0 {
					swap()
					continue
				}
				if err := v.Override(context.Background(), g*1000+i, "admin"); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	syncSet(t, s)
	s.SetLogger(slog.New(&last))
	if err := v.Override(t.Context(), -1, "admin"); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	if last.n.Load() != 1 || a.n.Load()+b.n.Load() == 0 {
		t.Errorf("records: %d to the last logger, want 1; %d to the others, want some", last.n.Load(), a.n.Load()+b.n.Load())
	}
}

// countHandler is a slog.Handler that counts the Info and higher records
// it gets.
type countHandler struct{ n atomic.Int64 }

func (h *countHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelInfo
}
func (h *countHandler) Handle(context.Context, slog.Record) error { h.n.Add(1); return nil }
func (h *countHandler) WithAttrs([]slog.Attr) slog.Handler        { return h }
func (h *countHandler) WithGroup(string) slog.Handler             { return h }
