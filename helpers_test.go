// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"
)

var discard = slog.New(slog.DiscardHandler)

// writeFile writes a file in a new temporary directory and returns its
// path.
func writeFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// withoutPath returns text with path removed, both plain (as in errors)
// and escaped (as in quoted log values, where a Windows path doubles its
// backslashes). Tests that check text hides a secret number use it, so
// the random digits of a temp dir cannot match, as the "644" of
// TestRedactedInStruct4264468956 did.
func withoutPath(text, path string) string {
	quoted := strconv.Quote(path)
	text = strings.ReplaceAll(text, quoted[1:len(quoted)-1], "")
	return strings.ReplaceAll(text, path, "")
}

// replaceFile replaces the file at path atomically by rename, as editors
// and Kubernetes do, so its identity changes.
func replaceFile(t *testing.T, path, content string) {
	t.Helper()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// manyUnknownKeys returns a YAML mapping of n keys k0, k1, ..., one per
// line.
func manyUnknownKeys(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "k%d: 1\n", i)
	}
	return b.String()
}

// newFlags returns a FlagSet with ContinueOnError and discarded output.
func newFlags() *flag.FlagSet {
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	return flags
}

// wantValue checks the value and source of f.
func wantValue[T comparable](t *testing.T, f *Var[T], want T, src Source) {
	t.Helper()
	if got := f.Load(); got != want {
		t.Errorf("%s = %v, want %v", f.Key(), got, want)
	}
	if got := f.Info().Source; got != src {
		t.Errorf("%s source = %v, want %v", f.Key(), got, src)
	}
}

// syncSet waits until all updates of s are delivered, including those
// that observers and OnOverride functions make during delivery. Tests then
// check what observers, OnOverride functions, logs and metrics received.
// Set.Sync alone waits only for the updates applied before it.
func syncSet(t testing.TB, s *Set) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	enqueued := func() uint64 {
		s.queueMu.Lock()
		defer s.queueMu.Unlock()
		return s.enqueued
	}
	for n := enqueued(); ; {
		if err := s.Sync(ctx); err != nil {
			t.Fatalf("Sync: %v", err)
		}
		m := enqueued()
		if m == n {
			return
		}
		n = m
	}
}

// wantError checks that err is not nil and contains each of substrs.
func wantError(t *testing.T, err error, substrs ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("got no error, want one containing %q", substrs)
	}
	for _, s := range substrs {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("error %q does not contain %q", err, s)
		}
	}
}

// parseText parses text as an override of e, merged onto its default
// (see Var.parseOnto), and checks the result.
func parseText(e entry, text string) (any, error) { return e.parseOnto([]string{text}, staged{}) }

// entryInfo returns the Info of e, as Var.Info does.
func entryInfo(e entry) Info { return e.info(e.state()) }

// wantPanic checks that err holds a *PanicError with the given value and
// a stack, inside an *Error with the given key and origin.
func wantPanic(t *testing.T, err error, value any, key, origin string) *PanicError {
	t.Helper()
	p, ok := errors.AsType[*PanicError](err)
	if !ok {
		t.Fatalf("error %v holds no PanicError", err)
	}
	if p.Value != value || !bytes.Contains(p.Stack, []byte("goroutine ")) {
		t.Errorf("panic value %v, want %v; stack:\n%s", p.Value, value, p.Stack)
	}
	found := false
	for e := range Errors(err) {
		if _, ok := errors.AsType[*PanicError](e); ok {
			found = true
			if e.Key != key || e.Origin != origin {
				t.Errorf("panic of key %q at %q, want %q at %q", e.Key, e.Origin, key, origin)
			}
		}
	}
	if !found {
		t.Errorf("Errors(%v) has no panic", err)
	}
	return p
}

// wantHiddenPanic checks that err, the error of a reload that an updater
// recovered as given to Status or MetricsHooks.Read, holds a *PanicError
// without its value and stack, and does not show value.
func wantHiddenPanic(t *testing.T, err error, value string) {
	t.Helper()
	p, ok := errors.AsType[*PanicError](err)
	if !ok {
		t.Fatalf("error %v holds no PanicError", err)
	}
	if p.Value != "(value and stack logged by the updater)" || p.Stack != nil || strings.Contains(err.Error(), value) {
		t.Errorf("panic value %v, error %q, stack:\n%s", p.Value, err, p.Stack)
	}
}

// infoOf returns the Info of key from s.All, or the zero Info.
func infoOf(s *Set, key string) Info {
	for info := range s.All() {
		if info.Key == key {
			return info
		}
	}
	return Info{}
}

type point struct{ X, Y int }

// mergeCfg is the var type of the merge tests, with every kind of field:
// scalars, a map, a list, a pointer to a struct, a map of structs and a
// nested struct.
type mergeCfg struct {
	Host  string
	Port  int
	Tags  map[string]int
	Hosts []string
	TLS   *mergeTLS
	Pools map[string]mergePool
	Inner mergePool
}

type mergeTLS struct{ Cert, Key string }

type mergePool struct{ Min, Max int }

// mergeFiles writes each file, given as {name, content}, into a new
// directory and returns their paths in order.
func mergeFiles(t *testing.T, files ...[2]string) []string {
	t.Helper()
	dir := t.TempDir()
	var paths []string
	for _, f := range files {
		path := filepath.Join(dir, f[0])
		if err := os.WriteFile(path, []byte(f[1]), 0o644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	return paths
}

// wantPanicMsg checks that fn panics with the string msg.
func wantPanicMsg(t *testing.T, msg string, fn func()) {
	t.Helper()
	defer func() {
		t.Helper()
		if r := recover(); r != msg {
			t.Errorf("panic %v, want %q", r, msg)
		}
	}()
	fn()
}

// statError returns the os.Stat error message for the missing file at
// path, which depends on the operating system.
func statError(t *testing.T, path string) string {
	t.Helper()
	_, err := os.Stat(path)
	if err == nil {
		t.Fatalf("%s exists", path)
	}
	return err.Error()
}

// warnLines returns the Warn records of logs.
func warnLines(logs string) string {
	var b strings.Builder
	for line := range strings.Lines(logs) {
		if strings.HasPrefix(line, "level=WARN") {
			b.WriteString(line)
		}
	}
	return b.String()
}

// syncBuffer is a bytes.Buffer that is safe for concurrent use, for logs
// written by updaters.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// textLogger returns a logger writing text records without times to buf,
// at LevelTrace if trace.
func textLogger(buf *syncBuffer, trace bool) *slog.Logger {
	level := slog.LevelInfo
	if trace {
		level = LevelTrace
	}
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	}))
}

// patch overrides the var of key from text with origin, as an update of
// one change (see Tx.Patch).
func patch(s *Set, key, text, origin string) error {
	return s.Update(context.Background(), origin, func(tx *Tx) error {
		tx.Patch(key, text)
		return nil
	})
}

// clearKey clears the override of the var of key with origin, as an
// update of one change (see Tx.ClearOverride).
func clearKey(s *Set, key, origin string) error {
	return s.Update(context.Background(), origin, func(tx *Tx) error {
		tx.ClearOverride(key)
		return nil
	})
}

// An opCall is a call of a Set.OnOverride function.
type opCall struct {
	origin string
	ops    []OverrideOp
}

func (c opCall) String() string { return fmt.Sprintf("%s %+v", c.origin, c.ops) }

// opCalls records the calls of a Set.OnOverride function. A test reads
// them once the updates are delivered (see syncSet), or with mu held.
type opCalls struct {
	mu    sync.Mutex
	calls []opCall
}

// record is a function for Set.OnOverride.
func (c *opCalls) record(origin string, ops []OverrideOp) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, opCall{origin, ops})
}

// take returns the recorded calls and forgets them.
func (c *opCalls) take() []opCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	calls := c.calls
	c.calls = nil
	return calls
}

// want reports the recorded calls if they differ from want, and forgets
// them.
func (c *opCalls) want(t *testing.T, want ...opCall) {
	t.Helper()
	if got := c.take(); !reflect.DeepEqual(got, want) && (len(got) != 0 || len(want) != 0) {
		t.Errorf("OnOverride got %v\nwant %v", got, want)
	}
}

// replace, patchOp and clearOp return the OverrideOps of a replace, a
// patch and a clear.
func replace(key, text string) OverrideOp { return OverrideOp{Key: key, Text: text} }
func patchOp(key, text string) OverrideOp { return OverrideOp{Key: key, Text: text, Patch: true} }
func clearOp(key string) OverrideOp       { return OverrideOp{Key: key, Clear: true} }

// mapEnv returns a function for WithLookupEnv that reads env.
func mapEnv(env map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) { v, ok := env[key]; return v, ok }
}

// lockedFS is a file system whose files a test may replace while a Set polls
// and reads them, which a fstest.MapFS does not allow. A file is replaced as
// a whole, never changed in place, so an already open file keeps its
// content.
type lockedFS struct {
	mu    sync.Mutex
	files fstest.MapFS
}

func (l *lockedFS) Open(name string) (fs.File, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.files.Open(name)
}

func (l *lockedFS) Stat(name string) (fs.FileInfo, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.files.Stat(name)
}

// set replaces the file name with f, or removes it if f is nil.
func (l *lockedFS) set(name string, f *fstest.MapFile) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if f == nil {
		delete(l.files, name)
	} else {
		l.files[name] = f
	}
}

type bindCfg struct {
	URL      string `yaml:"url"`
	MaxConns int
	Timeout  time.Duration
	Hosts    []string
	Note     string // given with Skip
	internal int
}

// limitsCfg is a config struct whose package validates it with a method.
type limitsCfg struct {
	Min, Max int
	Password string
}

func (c limitsCfg) Validate() error {
	if c.Min > c.Max {
		return fmt.Errorf("min %d exceeds max %d", c.Min, c.Max)
	}
	if c.Password != "" && strings.Contains(c.Password, strconv.Itoa(c.Max)) {
		return fmt.Errorf("password %q contains max", c.Password)
	}
	return nil
}

type poolCfg struct {
	Host string
	Port int
	Tags map[string]int
}

// checkBug is a check that panics on 13.
func checkBug(v int) error {
	if v == 13 {
		panic("check bug")
	}
	return nil
}

// setFile replaces the content of the file name of fsys, for a Reload. It is
// safe only because no updater reads fsys concurrently.
func setFile(fsys fstest.MapFS, name, content string) {
	fsys[name] = &fstest.MapFile{Data: []byte(content)}
}

// hangTimeout bounds how long a test waits for a call or an event that
// should come promptly, so one that blocks or deadlocks fails the test
// instead of hanging the suite.
const hangTimeout = 10 * time.Second

// mustReturn calls fn on another goroutine and returns its error. It fails
// t if fn has not returned within hangTimeout. fn must not call t.Fatal.
func mustReturn(t *testing.T, what string, fn func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		return err
	case <-time.After(hangTimeout):
		t.Fatalf("%s did not return within %v", what, hangTimeout)
		return nil
	}
}
