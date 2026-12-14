// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

// nkConfig is a config tree shaped like Nakama's: sections that are
// pointers with usage tags, three levels deep, a plain struct section,
// settings of every kind at depth (a duration, a list, a map, KeyValues,
// a Redacted), a section given with Field to be one var, and fields that
// are not settings.
type nkConfig struct {
	Name    string     `yaml:"name" json:"name" usage:"Node name."`
	Config  []string   `yaml:"config" json:"config" usage:"Config files."` // given with Skip: the files flag
	Logger  *nkLogger  `yaml:"logger" json:"logger" usage:"Logger levels and output."`
	Socket  *nkSocket  `yaml:"socket" json:"socket" usage:"Socket configuration."`
	Social  *nkSocial  `yaml:"social" json:"social" usage:"Properties for social provider integrations."`
	Runtime *nkRuntime `yaml:"runtime" json:"runtime" usage:"Script Runtime properties."`
	Session nkSession  `yaml:"session" json:"session" usage:"Session settings."`
	Limit   int        `json:"-"` // given with Skip: only for the migrate command
	mf      *Set       // never a var
}

type nkLogger struct {
	Level  string `yaml:"level" usage:"Log level."`
	Stdout bool   `yaml:"stdout" usage:"Log to stdout."`
}

type nkSocket struct {
	ServerKey       string            `yaml:"server_key" usage:"Server key."`
	Port            int               `yaml:"port" usage:"The port for accepting connections."`
	PingPeriodMs    int               `yaml:"ping_period_ms" usage:"Ping period."`
	PongWaitMs      int               `yaml:"pong_wait_ms" usage:"Pong wait."`
	IdleTimeout     time.Duration     `yaml:"idle_timeout" usage:"Idle timeout."`
	ResponseHeaders []string          `yaml:"response_headers" usage:"Additional headers."`
	Headers         map[string]string `yaml:"-"`                      // parsed from ResponseHeaders
	TLS             nkTLS             `yaml:"tls" usage:"TLS files."` // given with Field: one var
}

type nkTLS struct{ Cert, Key string }

type nkSocial struct {
	Steam *nkSteam `yaml:"steam" usage:"Steam configuration."`
	Apple *nkApple `yaml:"apple"` // nil in the defaults; no usage
}

type nkSteam struct {
	PublisherKey Redacted[string] `yaml:"publisher_key" usage:"Steam Publisher Key."`
	AppID        int              `yaml:"app_id" usage:"Steam App ID."`
}

type nkApple struct {
	BundleID string `yaml:"bundle_id" usage:"Apple Sign In bundle ID."`
}

type nkRuntime struct {
	Env         KeyValues         `yaml:"env" usage:"Values to pass into Runtime."`
	Labels      map[string]string `yaml:"labels" usage:"Labels."`
	LuaMinCount int               `yaml:"lua_min_count" usage:"Minimum Lua VMs."`
	MinCount    int               `yaml:"min_count" usage:"Deprecated: use lua_min_count."` // given with Skip: an old key of lua_min_count
}

type nkSession struct {
	EncryptionKey  string `yaml:"encryption_key" usage:"Encryption key."`
	TokenExpirySec int64  `yaml:"token_expiry_sec" usage:"Token expiry."`
}

// nkDefaults returns the defaults of an nkConfig. Social.Apple is nil.
func nkDefaults() *nkConfig {
	return &nkConfig{
		Name:    "nakama",
		Logger:  &nkLogger{Level: "info"},
		Socket:  &nkSocket{ServerKey: "defaultkey", Port: 7350, PingPeriodMs: 15000, PongWaitMs: 25000, IdleTimeout: time.Minute, ResponseHeaders: []string{"X-A=1"}},
		Social:  &nkSocial{Steam: &nkSteam{}},
		Runtime: &nkRuntime{Env: KeyValues{"A": "1"}, LuaMinCount: 16},
		Session: nkSession{EncryptionKey: "defaultencryptionkey", TokenExpirySec: 60},
		Limit:   -1,
	}
}

// bindNakama binds the whole tree of def at the top level of s, with one
// Bind: the options of a few fields at depth, an old key, and the fields
// that are not settings.
func bindNakama(s *Set, def *nkConfig) *Group[nkConfig] {
	return s.Bind("", def,
		Skip(&def.Config), Skip(&def.Limit), Skip(&def.Runtime.MinCount),
		Field(&def.Logger.Level, "", OneOf("debug", "info", "warn", "error"), Dynamic()),
		Field(&def.Socket.Port, "", Between(1, 65535), Dynamic()),
		Field(&def.Socket.TLS, ""),
		Field(&def.Runtime.LuaMinCount, "", NonNegative(), Alias("min_count")),
		Field(&def.Session.EncryptionKey, "", Secret(), NotEmpty()),
	)
}

// nkKeys are the keys of the vars of bindNakama.
var nkKeys = []string{"logger.level", "logger.stdout", "name", "runtime.env", "runtime.labels", "runtime.lua_min_count",
	"session.encryption_key", "session.token_expiry_sec", "social.apple.bundle_id", "social.steam.app_id",
	"social.steam.publisher_key", "socket.idle_timeout", "socket.ping_period_ms", "socket.pong_wait_ms", "socket.port",
	"socket.response_headers", "socket.server_key", "socket.tls"}

// newNakama returns a Set with the tree of nkDefaults bound by bindNakama,
// reading the file content (if any), the environment env and the flags
// args, initialized.
func newNakama(t *testing.T, content string, env map[string]string, args ...string) (*Set, *Group[nkConfig], *nkConfig) {
	t.Helper()
	var opts []Option
	if content != "" {
		opts = append(opts, WithFiles(writeFile(t, content)))
	}
	flags := newFlags()
	s := New(append(opts, WithFlags(flags), WithEnvPrefix("NAKAMA"), WithLogger(discard), WithUnknownKeys(RejectUnknownKeys),
		WithLookupEnv(func(name string) (string, bool) { v, ok := env[name]; return v, ok }))...)
	def := nkDefaults()
	def.mf = s
	g := bindNakama(s, def)
	if err := flags.Parse(args); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	return s, g, def
}

// TestBindNested checks that one Bind binds a whole tree: the keys, flags
// and environment variables of the fields at every depth, their values
// from every source, the options of Field and the old keys of Alias at
// depth (relative to the section), Skip at depth, the defaults of a nil
// section pointer (which Bind allocates in def), and the fields that are
// not vars, which keep their values.
func TestBindNested(t *testing.T) {
	t.Parallel()
	file := "name: node1\nsocket:\n  server_key: filekey\n  tls: {cert: c.pem}\nsocial:\n  steam:\n    app_id: 42\n" +
		"runtime:\n  env: [B=2]\n  min_count: 4\nsession:\n  token_expiry_sec: 120\n"
	env := map[string]string{"NAKAMA_SOCIAL_STEAM_PUBLISHER_KEY": "secret-pk", "NAKAMA_SOCKET_IDLE_TIMEOUT": "2m",
		"NAKAMA_RUNTIME_LABELS": "{a: x}", "NAKAMA_SESSION_ENCRYPTION_KEY": "envkey"}
	s, g, def := newNakama(t, file, env, "-social.apple.bundle_id", "com.x", "-socket.response_headers", "X-B=2",
		"-logger.stdout", "-socket.port", "7450")
	var keys []string
	for info := range s.All() {
		keys = append(keys, info.Key)
	}
	if !slices.Equal(keys, nkKeys) {
		t.Errorf("keys %q,\nwant %q", keys, nkKeys)
	}
	if def.Social.Apple == nil {
		t.Error("Bind did not allocate the nil section pointer of def")
	}
	want := nkConfig{
		Name:    "node1",
		Logger:  &nkLogger{Level: "info", Stdout: true},
		Socket:  &nkSocket{ServerKey: "filekey", Port: 7450, PingPeriodMs: 15000, PongWaitMs: 25000, IdleTimeout: 2 * time.Minute, ResponseHeaders: []string{"X-B=2"}, TLS: nkTLS{Cert: "c.pem"}},
		Social:  &nkSocial{Steam: &nkSteam{PublisherKey: Redact("secret-pk"), AppID: 42}, Apple: &nkApple{BundleID: "com.x"}},
		Runtime: &nkRuntime{Env: KeyValues{"A": "1", "B": "2"}, Labels: map[string]string{"a": "x"}, LuaMinCount: 4},
		Session: nkSession{EncryptionKey: "envkey", TokenExpirySec: 120},
		Limit:   -1,
		mf:      s,
	}
	got := g.Load()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Load() =\n%s,\nwant\n%s", nkString(got), nkString(want))
	}
	if got := g.In(s.Snapshot()); !reflect.DeepEqual(got, want) {
		t.Errorf("In() =\n%s", nkString(got))
	}
	for key, want := range map[string]string{"socket.port": "-socket.port", "social.steam.publisher_key": "$NAKAMA_SOCIAL_STEAM_PUBLISHER_KEY",
		"runtime.lua_min_count": s.Files()[0].Path + ":10:14", "social.apple.bundle_id": "-social.apple.bundle_id"} {
		if info := infoOf(s, key); info.Origin != want {
			t.Errorf("origin of %s = %q, want %q", key, info.Origin, want)
		}
	}
	for key, want := range map[string]Info{
		"socket.port":                {Dynamic: true},
		"logger.level":               {Dynamic: true},
		"session.encryption_key":     {Secret: true},
		"social.steam.publisher_key": {Secret: true},
		"socket.idle_timeout":        {},
	} {
		if info := infoOf(s, key); info.Dynamic != want.Dynamic || info.Secret != want.Secret {
			t.Errorf("info of %s: %+v", key, info)
		}
	}
	if got := s.Status().DeprecatedKeys; len(got) != 1 || !strings.Contains(got[0], `"runtime.min_count" (use "runtime.lua_min_count")`) {
		t.Errorf("DeprecatedKeys %q", got)
	}
	if err := patch(s, "socket.idle_timeout", "1s", "admin"); !errors.Is(err, ErrRestartOnly) {
		t.Errorf("patch of a field bound from its tag: %v, want ErrRestartOnly", err)
	}
	wantError(t, patch(s, "socket.port", "0", "admin"), "socket.port") // Between, given to Field at depth
	wantError(t, patch(s, "logger.level", "loud", "admin"), "logger.level")
}

// nkString returns c with its sections, for test failures.
func nkString(c nkConfig) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%+v", c)
	for _, p := range []any{c.Logger, c.Socket, c.Social, c.Runtime} {
		fmt.Fprintf(&b, "\n  %+v", p)
	}
	if c.Social != nil {
		fmt.Fprintf(&b, "\n  %+v %+v", c.Social.Steam, c.Social.Apple)
	}
	return b.String()
}

// TestBindNestedFresh checks that each read of a group builds a tree of
// its own: new section pointers, never those of def or of another read,
// so that a caller that changes the tree it got changes nothing else. A
// change of def after Bind changes nothing either.
func TestBindNestedFresh(t *testing.T) {
	t.Parallel()
	s, g, def := newNakama(t, "", nil)
	want := g.Load()
	a, b := g.Load(), g.In(s.Snapshot())
	for name, ptrs := range map[string][3]any{
		"Socket":       {a.Socket, b.Socket, def.Socket},
		"Social":       {a.Social, b.Social, def.Social},
		"Social.Steam": {a.Social.Steam, b.Social.Steam, def.Social.Steam},
		"Social.Apple": {a.Social.Apple, b.Social.Apple, def.Social.Apple},
		"Runtime":      {a.Runtime, b.Runtime, def.Runtime},
	} {
		if ptrs[0] == ptrs[1] || ptrs[0] == ptrs[2] || ptrs[1] == ptrs[2] {
			t.Errorf("%s shared: %p %p %p", name, ptrs[0], ptrs[1], ptrs[2])
		}
	}
	a.Socket.Port, a.Socket.ResponseHeaders[0], a.Social.Steam.AppID, a.Social.Apple.BundleID = 1, "changed", 9, "changed"
	a.Runtime.Env["A"], a.Logger, a.Session.TokenExpirySec = "changed", nil, 1
	def.Socket.Port, def.Social.Steam.AppID, def.Runtime.Env["A"] = 2, 8, "def"
	for name, got := range map[string]nkConfig{"Load": g.Load(), "In": g.In(s.Snapshot())} {
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s after changes of another read and of def =\n%s", name, nkString(got))
		}
	}
	if got := g.Ref(&def.Runtime.Env).Load(); got["A"] != "1" {
		t.Errorf("Ref.Load() = %v", got)
	}
}

// TestBindNestedHelp checks the help of a tree: the usage tag of each
// section is its heading, a section without one has the plain heading,
// and a section with a usage tag and no var of its own heads the first
// section it holds.
func TestBindNestedHelp(t *testing.T) {
	t.Parallel()
	s := New(WithFlags(newFlags()), WithEnvPrefix("NAKAMA"), WithLogger(discard))
	def := nkDefaults()
	bindNakama(s, def)
	s.Define("socket-extra.x", 1, "a var of Define")
	var b strings.Builder
	s.PrintDefaults(&b)
	want := `  -name string
    	Node name. ($NAKAMA_NAME; default "nakama")

logger: Logger levels and output.
  -logger.level string
    	Log level. ($NAKAMA_LOGGER_LEVEL; default "info"; dynamic)
  -logger.stdout
    	Log to stdout. ($NAKAMA_LOGGER_STDOUT)

runtime: Script Runtime properties.
  -runtime.env key=value
    	Values to pass into Runtime. (KEY=VALUE, or a YAML list of pairs, e.g. [A=1, B=2]; repeat the flag to add items; $NAKAMA_RUNTIME_ENV; default [A=1])
  -runtime.labels mapping
    	Labels. (YAML mapping, e.g. {a: 1, b: 2}; $NAKAMA_RUNTIME_LABELS)
  -runtime.lua_min_count int
    	Minimum Lua VMs. ($NAKAMA_RUNTIME_LUA_MIN_COUNT; default 16)

session: Session settings.
  -session.encryption_key string
    	Encryption key. ($NAKAMA_SESSION_ENCRYPTION_KEY; secret)
  -session.token_expiry_sec int
    	Token expiry. ($NAKAMA_SESSION_TOKEN_EXPIRY_SEC; default 60)

social: Properties for social provider integrations.
social.apple:
  -social.apple.bundle_id string
    	Apple Sign In bundle ID. ($NAKAMA_SOCIAL_APPLE_BUNDLE_ID)

social.steam: Steam configuration.
  -social.steam.app_id int
    	Steam App ID. ($NAKAMA_SOCIAL_STEAM_APP_ID)
  -social.steam.publisher_key string
    	Steam Publisher Key. ($NAKAMA_SOCIAL_STEAM_PUBLISHER_KEY; secret)

socket: Socket configuration.
  -socket.idle_timeout duration
    	Idle timeout. ($NAKAMA_SOCKET_IDLE_TIMEOUT; default 1m0s)
  -socket.ping_period_ms int
    	Ping period. ($NAKAMA_SOCKET_PING_PERIOD_MS; default 15000)
  -socket.pong_wait_ms int
    	Pong wait. ($NAKAMA_SOCKET_PONG_WAIT_MS; default 25000)
  -socket.port int
    	The port for accepting connections. ($NAKAMA_SOCKET_PORT; default 7350; dynamic)
  -socket.response_headers list
    	Additional headers. (YAML list, e.g. [a, b]; repeat the flag to add items; $NAKAMA_SOCKET_RESPONSE_HEADERS; default [X-A=1])
  -socket.server_key string
    	Server key. ($NAKAMA_SOCKET_SERVER_KEY; default "defaultkey")
  -socket.tls mapping
    	TLS files. (YAML mapping of fields, e.g. {name: value}; $NAKAMA_SOCKET_TLS)

socket-extra:
  -socket-extra.x int
    	a var of Define ($NAKAMA_SOCKET_EXTRA_X; default 1)
`
	if got := b.String(); got != want {
		t.Errorf("help:\n%s\nwant:\n%s", got, want)
	}
}

// TestBindNestedPrefix checks a tree bound under a prefix: keys, flags and
// environment variables start with it, the old keys of Alias are relative
// to the field's section, and the prefix heads the vars of the top level
// in the help, even with dots in it.
func TestBindNestedPrefix(t *testing.T) {
	t.Parallel()
	type pool struct {
		Max int `usage:"most connections"`
	}
	type db struct {
		URL     string `usage:"URL"`
		Replica *struct {
			Pool *pool `usage:"Pool sizes."`
		} `usage:"The replica."`
	}
	path := writeFile(t, "app:\n  db:\n    replica:\n      pool:\n        old_max: 3\n")
	flags := newFlags()
	s := New(WithFiles(path), WithFlags(flags), WithEnvPrefix("X"), WithLogger(discard),
		WithLookupEnv(func(name string) (string, bool) { return "u", name == "X_APP_DB_URL" }))
	def := db{}
	def.Replica = &struct {
		Pool *pool `usage:"Pool sizes."`
	}{Pool: &pool{Max: 1}}
	g := s.Bind("app.db", &def, Field(&def.Replica.Pool.Max, "", Alias("old_max")))
	if flags.Lookup("app.db.replica.pool.max") == nil || flags.Lookup("app.db.replica.pool.old_max") == nil {
		t.Error("no flag for a key or old key at depth")
	}
	var b strings.Builder
	s.PrintDefaults(&b)
	want := `app.db:
  -app.db.url string
    	URL ($X_APP_DB_URL)

app.db.replica: The replica.
app.db.replica.pool: Pool sizes.
  -app.db.replica.pool.max int
    	most connections ($X_APP_DB_REPLICA_POOL_MAX; default 1)
`
	if b.String() != want {
		t.Errorf("help:\n%s\nwant:\n%s", b.String(), want)
	}
	if err := flags.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := g.Load(); got.URL != "u" || got.Replica.Pool.Max != 3 {
		t.Errorf("Load() = %+v %+v", got, got.Replica.Pool)
	}
}

// TestGroupRef checks Group.Ref on fields at every depth, given with
// Field or bound from their tags: Key, Info, Load and In, the copies of
// their values, and the panics for pointers that are not a var. It also
// checks Group.Var at depth.
func TestGroupRef(t *testing.T) {
	t.Parallel()
	s, g, def := newNakama(t, "social: {steam: {app_id: 42}}\n", map[string]string{"NAKAMA_SOCIAL_STEAM_PUBLISHER_KEY": "pk"})
	snap := s.Snapshot()
	appID, port, env := g.Ref(&def.Social.Steam.AppID), g.Ref(&def.Socket.Port), g.Ref(&def.Runtime.Env)
	key, tls, apple := g.Ref(&def.Social.Steam.PublisherKey), g.Ref(&def.Socket.TLS), g.Ref(&def.Social.Apple.BundleID)
	if appID.tag == nil || port.v == nil || tls.v == nil {
		t.Errorf("refs %+v %+v %+v", appID, port, tls)
	}
	if appID.Key() != "social.steam.app_id" || appID.Load() != 42 || appID.In(snap) != 42 {
		t.Errorf("app_id: %q %d %d", appID.Key(), appID.Load(), appID.In(snap))
	}
	if info := appID.Info(); info.Value != 42 || info.Source != SourceFile || info.Usage != "Steam App ID." {
		t.Errorf("app_id info %+v", info)
	}
	if port.Key() != "socket.port" || port.Load() != 7350 || port.In(snap) != 7350 || port.Info().Value != 7350 {
		t.Errorf("port: %q %d %+v", port.Key(), port.Load(), port.Info())
	}
	if key.Load().Reveal() != "pk" || key.In(snap).Reveal() != "pk" || !key.Info().Secret || key.Info().Value != nil {
		t.Errorf("publisher_key: %v %+v", key.Load(), key.Info())
	}
	if tls.Load() != (nkTLS{}) || apple.Load() != "" || apple.Key() != "social.apple.bundle_id" {
		t.Errorf("tls %+v, apple %q", tls.Load(), apple.Key())
	}
	e := env.Load()
	e["A"] = "changed"
	if env.Load()["A"] != "1" || env.In(snap)["A"] != "1" || env.Info().Value.(KeyValues)["A"] != "1" {
		t.Error("Ref shares the value of a map")
	}
	if g.Var(&def.Socket.Port) != port.v || g.Var(&def.Socket.TLS).Key() != "socket.tls" {
		t.Error("Var at depth")
	}
	if err := g.Var(&def.Socket.Port).Override(t.Context(), 7351, "admin"); err != nil || port.Load() != 7351 || g.Load().Socket.Port != 7351 {
		t.Errorf("Override: %v, port %d", err, port.Load())
	}

	// A field of type any is a Var[any] either way.
	type anyCfg struct {
		V any `usage:"anything"`
	}
	ad := anyCfg{V: 1}
	as := New(WithLogger(discard))
	ag := as.Bind("a", &ad)
	if r := ag.Ref(&ad.V); r.v == nil || r.Load() != 1 || ag.Var(&ad.V) != r.v {
		t.Errorf("Ref of an any field: %+v", r)
	}

	var other nkConfig
	for _, tt := range []struct {
		want string
		ref  func()
	}{
		{`midflight: Group.Ref: the field Socket of Bind("") is not a var: it is a section`, func() { g.Ref(&def.Socket) }},
		{`midflight: Group.Ref: the field Session of Bind("") is not a var: it is a section`, func() { g.Ref(&def.Session) }},
		{`midflight: Group.Ref: the field Social.Steam of Bind("") is not a var: it is a section`, func() { g.Ref(&def.Social.Steam) }},
		{`midflight: Group.Ref: the field Config of Bind("") is not a var: it is given with Skip`, func() { g.Ref(&def.Config) }},
		{`midflight: Group.Ref: the field Runtime.MinCount of Bind("") is not a var: it is given with Skip`, func() { g.Ref(&def.Runtime.MinCount) }},
		{`midflight: Group.Ref: the field Socket.Headers of Bind("") is not a var: it is tagged yaml:"-"`, func() { g.Ref(&def.Socket.Headers) }},
		{`midflight: Group.Ref: the pointer of type *string is not a field of the struct given to Bind("")`, func() { g.Ref(&other.Name) }},
		{`midflight: Group.Ref: the pointer of type *string is not a var of Bind(""): it points to the var Socket.TLS, of type midflight.nkTLS, or into it`,
			func() { g.Ref(&def.Socket.TLS.Cert) }},
		{`midflight: Group.Ref: the pointer of type *string is not a field of the struct given to Bind("")`, func() { g.Ref(&def.Socket.TLS.Key) }},
		{`midflight: Group.Ref: the pointer of type **midflight.Set is not a field of the struct given to Bind("")`, func() { g.Ref(&def.mf) }},
		{`midflight: Group.Ref: the pointer of type *int is not a field of the struct given to Bind("")`, func() { g.Ref((*int)(nil)) }},
		{`midflight: Group.Ref: the pointer of type *int64 is not a var of Bind(""): it points to the var Socket.Port, of type int, or into it`, func() {
			g.Ref((*int64)(unsafe.Pointer(&def.Socket.Port)))
		}},
		{`midflight: Group.Var: the field Social.Steam.AppID was bound from its usage tag: read it with Group.Ref(&def.Social.Steam.AppID), or give it with Field(&def.Social.Steam.AppID, "") to get its var`,
			func() { g.Var(&def.Social.Steam.AppID) }},
		{`midflight: Group.Var: the field Socket of Bind("") is not a var: it is a section`, func() { g.Var(&def.Socket) }},
		{`midflight: Group.Var: the pointer of type *int is not a field of the struct given to Bind("")`, func() { g.Var((*int)(nil)) }},
	} {
		wantPanicMsg(t, tt.want, tt.ref)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the zero Ref does not panic")
			}
		}()
		var zero Ref[int]
		zero.Load()
	}()
}

// TestRefChecks checks that a Set check that reads fields with Ref.In is
// skipped when they do not change, and names only them in its error, and
// that one that calls Ref.Load fails its update, at Init and at every
// later run, as for Var.Load: for a field given with Field and for one
// bound from its tag.
func TestRefChecks(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	def := nkDefaults()
	g := bindNakama(s, def)
	ping, pong, port := g.Ref(&def.Socket.PingPeriodMs), g.Ref(&def.Socket.PongWaitMs), g.Ref(&def.Socket.Port)
	runs := 0
	s.Check(func(snap *Snapshot) error {
		runs++
		if port.In(snap) == 1234 || ping.In(snap) >= pong.In(snap) {
			return errors.New("bad socket")
		}
		return nil
	})
	var load atomic.Pointer[func()]
	s.Check(func(*Snapshot) error {
		if fn := load.Load(); fn != nil {
			(*fn)()
		}
		return nil
	})
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	level := g.Var(&def.Logger.Level)
	if err := level.Override(t.Context(), "debug", "admin"); err != nil || runs != 1 {
		t.Errorf("override of a var that the check did not read: %v, %d runs", err, runs)
	}
	err := g.Var(&def.Socket.Port).Override(t.Context(), 1234, "admin")
	if err == nil || err.Error() != `midflight: bad socket (read socket.port from override "admin")` || runs != 2 {
		t.Errorf("override of a var that the check read: %v, %d runs", err, runs)
	}
	for name, fn := range map[string]func(){
		"socket.port":         func() { port.Load() },
		"socket.idle_timeout": func() { g.Ref(&def.Socket.IdleTimeout).Load() },
	} {
		load.Store(&fn)
		wantError(t, level.Override(t.Context(), "warn", "admin"), "check read "+name+" with Load")
	}
	load.Store(nil)
	if err := level.Override(t.Context(), "warn", "admin"); err != nil {
		t.Error(err)
	}

	// At Init, for a field bound from its tag.
	s2 := New(WithLogger(discard))
	def2 := nkDefaults()
	g2 := bindNakama(s2, def2)
	idle := g2.Ref(&def2.Socket.IdleTimeout)
	s2.Check(func(*Snapshot) error { _ = idle.Load(); return nil })
	wantError(t, s2.Init(t.Context()), "check read socket.idle_timeout with Load")
}

// TestRefBeforeInit checks that Ref.Load and Ref.In before Init return the
// defaults and record the read before Init (see Var.readEarly), as
// Var.Load does, for a field bound from its tag too.
func TestRefBeforeInit(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	def := nkDefaults()
	g := bindNakama(s, def)
	if got := g.Ref(&def.Socket.IdleTimeout).Load(); got != time.Minute || !s.keys["socket.idle_timeout"].readBefore().Load() {
		t.Errorf("Load() = %v, read before Init %v", got, s.keys["socket.idle_timeout"].readBefore().Load())
	}
	if got := g.Ref(&def.Socket.Port).In(s.Snapshot()); got != 7350 || !s.keys["socket.port"].readBefore().Load() {
		t.Errorf("In() = %v", got)
	}
	if s.keys["socket.pong_wait_ms"].readBefore().Load() {
		t.Error("a var not read is recorded")
	}
}

// TestBindNestedUpdates checks the updates of a tree: reloads of dynamic
// and restart-only fields at depth, Group.Check and Group.Observe on the
// whole tree, and Group.Load after each update.
func TestBindNestedUpdates(t *testing.T) {
	t.Parallel()
	path := writeFile(t, "logger: {level: info}\n")
	s := New(WithFiles(path), WithLogger(discard))
	def := nkDefaults()
	g := bindNakama(s, def)
	other := s.Define("other", 0, "", Dynamic())
	g.Check(func(c nkConfig) error {
		if c.Socket.PingPeriodMs >= c.Socket.PongWaitMs {
			return fmt.Errorf("ping %d not below pong %d", c.Socket.PingPeriodMs, c.Socket.PongWaitMs)
		}
		return nil
	})
	var mu sync.Mutex
	var seen, ports []string
	g.Var(&def.Socket.Port).Observe(t.Context(), func(c Change[int]) {
		mu.Lock()
		defer mu.Unlock()
		ports = append(ports, fmt.Sprint(c.Value))
	})
	g.Observe(t.Context(), func(c nkConfig) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, fmt.Sprintf("%s %d", c.Logger.Level, c.Socket.Port))
	})
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	replaceFile(t, path, "logger: {level: debug}\nsocket: {idle_timeout: 5s, port: 8000}\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := g.Load(); got.Logger.Level != "debug" || got.Socket.Port != 8000 || got.Socket.IdleTimeout != time.Minute {
		t.Errorf("Load() = %s", nkString(got))
	}
	if got := s.Status().RestartRequired; !slices.Equal(got, []string{"socket.idle_timeout"}) {
		t.Errorf("RestartRequired %q", got)
	}
	replaceFile(t, path, "socket: {ping_period_ms: 30000}\n")
	err := s.Reload(t.Context())
	// The tree holds secrets, so the error is redacted.
	wantError(t, err, "midflight: after a restart: the group of logger, name, runtime, session, social, socket: check failed (redacted, as it read the secret social.steam.publisher_key)")
	if err := other.Override(t.Context(), 1, "admin"); err != nil {
		t.Fatal(err)
	}
	syncSet(t, s)
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"info 7350", "debug 8000"}; !slices.Equal(seen, want) {
		t.Errorf("observed %q, want %q", seen, want)
	}
	if want := []string{"7350", "8000"}; !slices.Equal(ports, want) {
		t.Errorf("observed ports %q, want %q", ports, want)
	}
}

// TestBindNestedRequired checks Required on a field at depth: Init fails
// until a source sets it.
func TestBindNestedRequired(t *testing.T) {
	t.Parallel()
	for _, env := range []map[string]string{nil, {"NAKAMA_SOCIAL_STEAM_APP_ID": "7"}} {
		s := New(WithEnvPrefix("NAKAMA"), WithLogger(discard), WithLookupEnv(func(name string) (string, bool) { v, ok := env[name]; return v, ok }))
		def := nkDefaults()
		g := s.Bind("", def, Skip(&def.Limit), Skip(&def.Runtime.MinCount), Field(&def.Socket.TLS, ""),
			Field(&def.Social.Steam.AppID, "", Required()))
		err := s.Init(t.Context())
		if env == nil {
			wantError(t, err, "social.steam.app_id")
		} else if err != nil || g.Load().Social.Steam.AppID != 7 {
			t.Errorf("Init: %v, app_id %d", err, g.Load().Social.Steam.AppID)
		}
	}
}

// TestBindNestedFile checks how the files set the fields of a tree: a key
// unknown in a section is an unknown key, null on a section sets nothing,
// and a section must be a mapping.
func TestBindNestedFile(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		file, want string
	}{
		{"socket: {bogus: 1}\n", `"socket.bogus"`},
		{"social: {steam: {nope: 1}}\n", `"social.steam.nope"`},
		{"social: {nope: {a: 1}}\n", `"social.nope"`},
		{"socket: 5\n", "socket must be a mapping"},
		{"socket: ~\nsocial: {steam: ~, apple: null}\nruntime:\n", ""},
	} {
		path := writeFile(t, tt.file)
		s := New(WithFiles(path), WithLogger(discard), WithUnknownKeys(RejectUnknownKeys))
		def := nkDefaults()
		g := bindNakama(s, def)
		err := s.Init(t.Context())
		if tt.want == "" {
			if err != nil {
				t.Errorf("%q: %v", tt.file, err)
			} else if got := g.Load(); got.Socket.Port != 7350 || got.Social.Steam == nil || got.Runtime.Env["A"] != "1" {
				t.Errorf("%q: Load() = %s", tt.file, nkString(got))
			}
			continue
		}
		wantError(t, err, tt.want)
	}
}

// cycNode holds itself through a pointer, and cycA through cycB.
type (
	cycNode struct {
		Name string   `usage:"name"`
		Next *cycNode `usage:"next"`
	}
	cycA struct {
		X int   `usage:"x"`
		B *cycB `usage:"b"`
	}
	cycB struct {
		Y int   `usage:"y"`
		A *cycA `usage:"a"`
	}
	cycPlain struct {
		Name string `usage:"name"`
		Kids []cycPlain
	}
)

// TestBindCycles checks that Bind panics for a section that holds its own
// type, directly or through another section, and that such a section is
// fine given with Skip or tagged yaml:"-", as are a list of its own type
// and two sections of the same type.
func TestBindCycles(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	wantPanicMsg(t, `midflight: Bind("x"): the section Next holds its own type midflight.cycNode: give it with Field or Skip, or tag it yaml:"-"`, func() {
		s.Bind("x", &cycNode{})
	})
	wantPanicMsg(t, `midflight: Bind("x"): the section B.A holds its own type midflight.cycA: give it with Field or Skip, or tag it yaml:"-"`, func() {
		s.Bind("x", &cycA{})
	})
	if len(s.entries) != 0 {
		t.Errorf("vars defined: %v", s.keys)
	}
	n := cycNode{Name: "a", Next: &cycNode{Name: "b"}}
	g := s.Bind("n", &n, Skip(&n.Next))
	if got := g.Load(); got.Name != "a" || got.Next.Name != "b" || got.Next == n.Next {
		t.Errorf("Load() = %+v", got)
	}
	a := cycA{B: &cycB{}}
	s.Bind("a", &a, Skip(&a.B.A))
	type plain struct {
		Kids []cycPlain `usage:"kids"`
		L, R *nkApple
	}
	p := plain{}
	s.Bind("p", &p)
	var keys []string
	for info := range s.All() {
		keys = append(keys, info.Key)
	}
	if want := []string{"a.b.y", "a.x", "n.name", "p.kids", "p.l.bundle_id", "p.r.bundle_id"}; !slices.Equal(keys, want) {
		t.Errorf("keys %q, want %q", keys, want)
	}
}

// EmbBase, embPriv, EmbPtr, EmbNamed and EmbExtra are embedded in
// embCfg.
type (
	EmbBase struct {
		Host string `yaml:"host" usage:"host"`
	}
	embPriv struct {
		Port  int       `yaml:"port" usage:"port"`
		Inner *EmbExtra `yaml:"inner"` // a section in an inlined struct of an unexported type
	}
	EmbPtr struct {
		Debug bool `yaml:"debug" usage:"debug"`
	}
	EmbNamed struct {
		Level string `yaml:"level" usage:"level"`
	}
	EmbExtra struct {
		Extra string `yaml:"extra" usage:"extra"`
	}
	embCfg struct {
		EmbBase
		embPriv
		*EmbPtr
		EmbNamed `yaml:"log" usage:"Log settings."`
		More     EmbExtra `yaml:",inline"`
	}
)

// TestBindEmbedded checks that Bind reads embedded structs as package
// yaml does: an embedded struct or pointer without a yaml name is
// inlined, the exported fields of one of an unexported type too, one with
// a yaml name is a section, and so is inlined a section with the yaml
// option inline. The same file gives the same struct as a var of Define.
// A field inlined with the key of another field panics, as does an
// embedded pointer to a struct of an unexported type.
func TestBindEmbedded(t *testing.T) {
	t.Parallel()
	body := "  host: h\n  port: 1\n  debug: true\n  log: {level: x}\n  extra: e\n  inner: {extra: i}\n"
	path := writeFile(t, "srv:\n"+body+"whole:\n"+body)
	s := New(WithFiles(path), WithLogger(discard), WithUnknownKeys(RejectUnknownKeys))
	def := embCfg{}
	g := s.Bind("srv", &def)
	whole := s.Define("whole", embCfg{EmbPtr: &EmbPtr{}}, "")
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for info := range s.All() {
		keys = append(keys, info.Key)
	}
	if want := []string{"srv.debug", "srv.extra", "srv.host", "srv.inner.extra", "srv.log.level", "srv.port", "whole"}; !slices.Equal(keys, want) {
		t.Errorf("keys %q, want %q", keys, want)
	}
	got, want := g.Load(), whole.Load()
	if !reflect.DeepEqual(got, want) || got.Port != 1 || got.Debug != true || got.Level != "x" || got.Inner.Extra != "i" {
		t.Errorf("Bind: %+v %+v, Define: %+v %+v", got, got.EmbPtr, want, want.EmbPtr)
	}
	if again := g.Load(); again.Inner == got.Inner || again.EmbPtr == got.EmbPtr {
		t.Error("two reads share a section")
	}
	if def.EmbPtr == nil || g.Ref(&def.Debug).Key() != "srv.debug" || g.Ref(&def.Port).Key() != "srv.port" {
		t.Error("the embedded pointer of def is not allocated, or its fields have no Ref")
	}

	type clash struct {
		EmbBase
		Host string `yaml:"host" usage:"other host"`
	}
	wantPanicMsg(t, `midflight: Bind("x"): fields EmbBase.Host and Host both have the key "x.host"`, func() { s.Bind("x", &clash{}) })
	type ptrPriv struct {
		*embPriv
	}
	wantPanicMsg(t, `midflight: Bind("x"): the embedded field embPriv is a pointer to a struct of an unexported type: embed the struct, export its type, or tag the field yaml:"-"`,
		func() { s.Bind("x", &ptrPriv{}) })
	type ptrPrivSkipped struct {
		*embPriv `yaml:"-"`
		N        int `usage:"n"`
	}
	New(WithLogger(discard)).Bind("y", &ptrPrivSkipped{})
}

// TestBindNestedPanics checks the panics of Bind for a tree, and that
// each leaves the Set and def unchanged: no var, flag, environment
// variable or section heading, and no section pointer of def allocated.
func TestBindNestedPanics(t *testing.T) {
	t.Parallel()
	type leaf struct {
		X int `usage:"x"`
	}
	type deep struct {
		A *struct {
			B struct{ C int }
		}
	}
	type badSection struct {
		Sub leaf `yaml:"a.b"`
	}
	type twins struct {
		L, R *leaf
	}
	type into struct {
		A leaf
		P *leaf
	}
	type sameName struct {
		L leaf `yaml:"s"`
		R leaf `yaml:"s"`
	}
	flags := newFlags()
	s := New(WithFlags(flags), WithEnvPrefix("APP"), WithLookupEnv(func(string) (string, bool) { return "", false }), WithLogger(discard))
	s.Define("taken.x", 0, "")
	plain := New(WithLogger(discard)) // no flags: key conflicts are found by the key tree
	plain.Define("socket.port", 0, "")
	bare := New(WithLogger(discard))
	for _, tt := range []struct {
		name, want string
		s          *Set
		bind       func(s *Set, def *nkConfig)
	}{
		{"missing", `midflight: Bind(""): the field Limit has no usage tag: give it with Field, or with Skip if it is not a setting`, s, func(s *Set, def *nkConfig) {
			s.Bind("", def, Skip(&def.Runtime.MinCount), Field(&def.Socket.TLS, ""))
		}},
		{"missing at depth", `midflight: Bind("d"): the field A.B.C has no usage tag: give it with Field, or with Skip if it is not a setting`, s, func(s *Set, def *nkConfig) {
			s.Bind("d", &deep{})
		}},
		{"given twice", `midflight: Bind(""): field Socket.Port given twice`, s, func(s *Set, def *nkConfig) {
			s.Bind("", def, Skip(&def.Limit), Field(&def.Socket.Port, ""), Skip(&def.Socket.Port))
		}},
		{"inside a section given with Field", `midflight: Bind(""): a Field or Skip does not point to a field of the struct or of its sections`, s, func(s *Set, def *nkConfig) {
			s.Bind("", def, Skip(&def.Limit), Skip(&def.Runtime.MinCount), Field(&def.Socket.TLS, ""), Skip(&def.Socket.TLS.Key))
		}},
		{"inside a skipped section", `midflight: Bind(""): a Field or Skip does not point to a field of the struct or of its sections`, s, func(s *Set, def *nkConfig) {
			s.Bind("", def, Skip(&def.Limit), Skip(&def.Social), Field(&def.Social.Steam.AppID, ""))
		}},
		{"not exported", `midflight: Bind(""): field mf is not exported`, s, func(s *Set, def *nkConfig) {
			s.Bind("", def, Skip(&def.mf))
		}},
		{"option of another type", `midflight: Bind(""): field Socket.Port: NotEmpty() given to a var of type int, which is not a string, slice or map`, s, func(s *Set, def *nkConfig) {
			s.Bind("", def, Skip(&def.Limit), Skip(&def.Runtime.MinCount), Field(&def.Socket.TLS, ""), Field(&def.Socket.Port, "", NotEmpty()))
		}},
		{"yaml - with Field", `midflight: Bind(""): field Socket.Headers has the invalid key name ""`, s, func(s *Set, def *nkConfig) {
			s.Bind("", def, Skip(&def.Limit), Skip(&def.Runtime.MinCount), Field(&def.Socket.Headers, ""))
		}},
		{"invalid section name", `midflight: Bind("b"): field Sub has the invalid key name "a.b"`, s, func(s *Set, def *nkConfig) {
			s.Bind("b", &badSection{})
		}},
		{"shared section", `midflight: Bind("t"): fields L and R point to the same struct: give each section a struct of its own`, s, func(s *Set, def *nkConfig) {
			l := &leaf{}
			s.Bind("t", &twins{L: l, R: l})
		}},
		{"section into another", `midflight: Bind("t"): fields A.X and P.X are the same field: give each section a struct of its own`, s, func(s *Set, def *nkConfig) {
			d := &into{}
			d.P = &d.A
			s.Bind("t", d, Field(&d.A.X, ""))
		}},
		{"same key in two sections", `midflight: Bind("n"): fields L.X and R.X both have the key "n.s.x"`, s, func(s *Set, def *nkConfig) {
			s.Bind("n", &sameName{})
		}},
		{"old key of another field", `midflight: key "runtime.min_count" conflicts with old key "runtime.min_count" of key "runtime.lua_min_count"`, bare,
			func(s *Set, def *nkConfig) {
				s.Bind("", def, Skip(&def.Limit), Field(&def.Socket.TLS, ""), Field(&def.Runtime.LuaMinCount, "", Alias("min_count")))
			}},
		{"default", `midflight: invalid default value for socket.port: 0 is not between 1 and 65535`, s, func(s *Set, def *nkConfig) {
			def.Socket.Port = 0
			bindNakama(s, def)
		}},
		{"key of another var", `midflight: key "socket.port" defined twice`, plain, func(s *Set, def *nkConfig) {
			bindNakama(s, def)
		}},
		{"flag of another var", "midflight: flag redefined: taken.x", s, func(s *Set, def *nkConfig) {
			type taken struct{ X int }
			d := taken{}
			s.Bind("taken", &d, Field(&d.X, ""))
		}},
	} {
		def := nkDefaults()
		before, envs := len(tt.s.entries), len(tt.s.envs)
		wantPanicMsg(t, tt.want, func() { tt.bind(tt.s, def) })
		if len(tt.s.entries) != before || len(tt.s.keys) != before || len(tt.s.sections) != 0 || len(tt.s.envs) != envs || def.Social.Apple != nil {
			t.Errorf("%s: %d vars, sections %v, environment %v, Apple %v after the panic", tt.name, len(tt.s.entries), tt.s.sections, tt.s.envs, def.Social.Apple)
		}
	}
	if flags.Lookup("socket.port") != nil || s.root.find("socket.port") != nil {
		t.Error("a flag or key left after a panic")
	}
	// The Set is still usable.
	def := nkDefaults()
	g := bindNakama(s, def)
	if err := flags.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if g.Load().Socket.Port != 7350 || len(s.sections) == 0 {
		t.Errorf("Load() = %s, sections %v", nkString(g.Load()), s.sections)
	}
}

// bigLeaf, bigMid and bigCfg make a tree of 135 settings in 3 levels and
// 22 section pointers, with a list in each of the 15 leaves, the shape and
// size of Nakama's config.
type (
	bigLeaf struct {
		Host    string        `usage:"host"`
		Port    int           `usage:"port"`
		Timeout time.Duration `usage:"timeout"`
		Enabled bool          `usage:"enabled"`
		Ratio   float64       `usage:"ratio"`
		Key     string        `usage:"key"`
		Tags    []string      `usage:"tags"`
	}
	bigMid struct {
		Name  string   `usage:"name"`
		Size  int      `usage:"size"`
		Limit int64    `usage:"limit"`
		Debug bool     `usage:"debug"`
		A     *bigLeaf `usage:"first leaf"`
		B     *bigLeaf `usage:"second leaf"`
	}
	bigCfg struct {
		Name string  `usage:"name"`
		Port int     `usage:"port"`
		M1   *bigMid `usage:"m1"`
		M2   *bigMid `usage:"m2"`
		M3   *bigMid `usage:"m3"`
		M4   *bigMid `usage:"m4"`
		M5   *bigMid `usage:"m5"`
		M6   *bigMid `usage:"m6"`
		M7   *bigMid `usage:"m7"`
		Leaf *bigLeaf
	}
)

// newBigGroup returns an initialized Set with a bigCfg bound from its
// tags, but for M1.A.Port, given with Field.
func newBigGroup(tb testing.TB) (*Set, *Group[bigCfg], *bigCfg) {
	tb.Helper()
	s := New(WithLogger(discard))
	def := &bigCfg{M1: &bigMid{A: &bigLeaf{Tags: []string{"a", "b"}}}}
	g := s.Bind("big", def, Field(&def.M1.A.Port, "", Dynamic()))
	if n := len(s.entries); n != 135 {
		tb.Fatalf("%d vars", n)
	}
	if err := s.Init(tb.Context()); err != nil {
		tb.Fatal(err)
	}
	return s, g, def
}

// TestGroupNestedAllocs checks the allocations of the reads of a tree of
// 135 settings: a read of the group allocates its struct and its 22
// sections at once, and the copy of its one list that is not nil. A Ref
// of a scalar allocates nothing, whether bound from its tag or given with
// Field, and a Ref of a list bound from its tag allocates its copy and
// the interface that holds it.
func TestGroupNestedAllocs(t *testing.T) {
	// Not parallel: AllocsPerRun counts the allocations of the whole process.
	if raceEnabled {
		t.Skip("-race allocates")
	}
	s, g, def := newBigGroup(t)
	name, port, tags := g.Ref(&def.M2.B.Host), g.Ref(&def.M1.A.Port), g.Ref(&def.M1.A.Tags)
	for _, tt := range []struct {
		name string
		read func()
		want float64
	}{
		{"Load", func() { _ = g.Load() }, 2},
		{"In", func() { _ = g.In(s.Snapshot()) }, 2},
		{"Ref.Load from a tag", func() { _ = name.Load() }, 0},
		{"Ref.In from a tag", func() { _ = name.In(s.Snapshot()) }, 0},
		{"Ref.Load of Field", func() { _ = port.Load() }, 0},
		{"Ref.Load of a list", func() { _ = tags.Load() }, 2},
	} {
		if n := testing.AllocsPerRun(100, tt.read); n != tt.want {
			t.Errorf("%s allocates %v times, want %v", tt.name, n, tt.want)
		}
	}
}

// BenchmarkGroupNested reads a tree of 135 settings in 3 levels: the whole
// group with Load and In, the group after each update of one of its vars
// (which builds it again), and one field with a Ref.
func BenchmarkGroupNested(b *testing.B) {
	s, g, def := newBigGroup(b)
	name, port := g.Ref(&def.M2.B.Host), g.Ref(&def.M1.A.Port)
	b.Run("Load", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			_ = g.Load()
		}
	})
	b.Run("In", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			_ = g.In(s.Snapshot())
		}
	})
	b.Run("LoadAfterUpdate", func(b *testing.B) {
		b.ReportAllocs()
		v := g.Var(&def.M1.A.Port)
		for i := range b.N {
			if err := v.Override(context.Background(), i, "bench"); err != nil {
				b.Fatal(err)
			}
			_ = g.Load()
		}
	})
	b.Run("RefLoadTag", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			_ = name.Load()
		}
	})
	b.Run("RefLoadField", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			_ = port.Load()
		}
	})
	b.Run("RefIn", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			_ = name.In(s.Snapshot())
		}
	})
}

// TestGroupNestedConsistent checks that concurrent readers of a tree see
// whole updates in their sections, while reloads change fields at
// different depths together and overrides change one of them. Readers
// change the trees they get, which the race detector reports if a tree
// shares memory with another read or with the group.
func TestGroupNestedConsistent(t *testing.T) {
	t.Parallel()
	type leaf struct {
		Y    int      `usage:"y"`
		Tags []string `usage:"tags"`
	}
	type mid struct {
		X    int   `usage:"x"`
		Leaf *leaf `usage:"leaf"`
	}
	type cfg struct {
		W   int  `usage:"w"`
		Mid *mid `usage:"mid"`
	}
	path := writeFile(t, "g: {w: 0, mid: {x: 0, leaf: {y: 0}}}\n")
	s := New(WithFiles(path), WithLogger(discard))
	def := cfg{Mid: &mid{Leaf: &leaf{}}}
	dyn := Dynamic()
	g := s.Bind("g", &def, Field(&def.W, "", dyn), Field(&def.Mid.X, "", dyn), Field(&def.Mid.Leaf.Y, "", dyn), Field(&def.Mid.Leaf.Tags, "", dyn))
	y, tags := g.Ref(&def.Mid.Leaf.Y), g.Var(&def.Mid.Leaf.Tags)
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var readers sync.WaitGroup
	done := make(chan struct{})
	for range 4 {
		readers.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				snap := s.Snapshot()
				for _, v := range []cfg{g.Load(), g.In(snap)} {
					if v.W != v.Mid.X || v.Mid.X != v.Mid.Leaf.Y {
						t.Errorf("inconsistent tree: %d %d %d", v.W, v.Mid.X, v.Mid.Leaf.Y)
						return
					}
					v.Mid.Leaf.Y++
					if len(v.Mid.Leaf.Tags) > 0 {
						v.Mid.Leaf.Tags[0] = "changed by a reader"
					}
					v.Mid = &mid{}
				}
				if v := g.In(snap); v.Mid.Leaf.Y != y.In(snap) {
					t.Errorf("group %d, Ref %d in one snapshot", v.Mid.Leaf.Y, y.In(snap))
					return
				}
				_ = y.Load()
			}
		})
	}
	var writers sync.WaitGroup
	writers.Go(func() {
		for i := 1; i <= 100; i++ {
			replaceFile(t, path, fmt.Sprintf("g: {w: %d, mid: {x: %d, leaf: {y: %d}}}\n", i, i, i))
			if err := s.Reload(t.Context()); err != nil {
				t.Error(err)
				return
			}
		}
	})
	writers.Go(func() {
		for i := range 200 {
			if err := tags.Override(context.Background(), []string{fmt.Sprint(i)}, "admin"); err != nil {
				t.Error(err)
				return
			}
		}
	})
	writers.Wait()
	close(done)
	readers.Wait()
	if v := g.Load(); v.W != 100 || v.Mid.Leaf.Y != 100 || !slices.Equal(v.Mid.Leaf.Tags, []string{"199"}) {
		t.Errorf("Load() = %+v %+v %+v after the updates", v, v.Mid, v.Mid.Leaf)
	}
}

// TestGroupSection checks the groups of sections on a whole tree bound by
// one Bind: Load and In of a pointer section, of a plain one and of one
// with sections of its own, which equal the sections of the tree and share
// nothing with them, nested sections (the same group however reached),
// Ref and Var through a section, and the values after an update.
func TestGroupSection(t *testing.T) {
	t.Parallel()
	file := "socket: {server_key: filekey, tls: {cert: c.pem}}\nsocial: {steam: {app_id: 42}}\nsession: {token_expiry_sec: 120}\n"
	s, g, def := newNakama(t, file, map[string]string{"NAKAMA_SOCIAL_STEAM_PUBLISHER_KEY": "pk"}, "-social.apple.bundle_id", "com.x")
	snap := s.Snapshot()
	all := g.In(snap)
	sock, social, steam, session := g.Section(def.Socket), g.Section(def.Social), g.Section(def.Social.Steam), g.Section(&def.Session)
	if sock.prefix != "socket" || steam.prefix != "social.steam" || session.prefix != "session" || len(sock.fields) != 7 || len(social.fields) != 3 {
		t.Errorf("prefixes %q %q %q, %d and %d fields", sock.prefix, steam.prefix, session.prefix, len(sock.fields), len(social.fields))
	}
	if got := sock.Load(); !reflect.DeepEqual(got, *all.Socket) || got.ServerKey != "filekey" || got.TLS.Cert != "c.pem" {
		t.Errorf("socket: %+v", got)
	}
	if got := social.In(snap); !reflect.DeepEqual(got, *all.Social) || got.Steam.AppID != 42 || got.Apple.BundleID != "com.x" {
		t.Errorf("social: %+v %+v %+v", got, got.Steam, got.Apple)
	}
	if got := steam.Load(); got.AppID != 42 || got.PublisherKey.Reveal() != "pk" {
		t.Errorf("steam: %+v", got)
	}
	if got := session.Load(); got != all.Session || got.TokenExpirySec != 120 {
		t.Errorf("session: %+v", got)
	}
	// The same group, however reached, also after Init.
	if social.Section(def.Social.Steam) != steam || g.Section(def.Social.Steam) != steam || g.Section(def.Socket) != sock {
		t.Error("Section returns another group for the same section")
	}
	// The trees of the reads share nothing.
	a, b := social.Load(), social.Load()
	a.Steam.AppID, a.Apple.BundleID = 1, "changed"
	if b.Steam.AppID != 42 || social.Load().Apple.BundleID != "com.x" || g.Load().Social.Steam.AppID != 42 || a.Steam == all.Social.Steam {
		t.Error("the reads of a section share their sections")
	}
	h := sock.Load()
	h.ResponseHeaders[0] = "changed"
	if sock.Load().ResponseHeaders[0] != "X-A=1" {
		t.Error("the reads of a section share a list")
	}
	// Ref and Var, through the section.
	port := sock.Ref(&def.Socket.Port)
	if port.Load() != 7350 || sock.Var(&def.Socket.Port) != g.Var(&def.Socket.Port) || steam.Ref(&def.Social.Steam.AppID).In(snap) != 42 {
		t.Errorf("Ref through a section: %d", port.Load())
	}
	if err := sock.Var(&def.Socket.Port).Override(t.Context(), 7351, "admin"); err != nil {
		t.Fatal(err)
	}
	if sock.Load().Port != 7351 || sock.In(s.Snapshot()).Port != 7351 || sock.In(snap).Port != 7350 || g.Load().Socket.Port != 7351 {
		t.Errorf("after an override: %d", sock.Load().Port)
	}
	// An inlined section has the key of the struct that holds it.
	type base struct {
		ID int `usage:"id"`
	}
	type embeds struct {
		base
		Base nkApple `yaml:",inline"`
		Name string  `usage:"name"`
	}
	var ed embeds
	es := New(WithLogger(discard))
	eg := es.Bind("e", &ed)
	inl := eg.Section(&ed.Base)
	inl.Check(func(a nkApple) error { return fmt.Errorf("bad %q", a.BundleID) })
	if inl.prefix != "e" || len(inl.fields) != 1 || inl.fields[0].v.common().key != "e.bundle_id" {
		t.Errorf("inlined section: %q, %d fields", inl.prefix, len(inl.fields))
	}
	wantError(t, es.Init(t.Context()), `midflight: e: bad ""`)

	for _, tt := range []struct {
		want string
		fn   func()
	}{
		{`midflight: Group.Ref: the pointer of type *string is not a field of the section Socket of Bind("")`, func() { sock.Ref(&def.Name) }},
		{`midflight: Group.Ref: the field Social.Steam of the section Social of Bind("") is not a var: it is a section`, func() { social.Ref(&def.Social.Steam) }},
		{`midflight: Group.Var: the pointer of type *int is not a field of the section Social.Steam of Bind("")`, func() { steam.Var(&def.Socket.Port) }},
		{`midflight: Group.Ref: the pointer of type *string is not a var of the section Socket of Bind(""): it points to the var Socket.TLS, of type midflight.nkTLS, or into it`,
			func() { sock.Ref(&def.Socket.TLS.Cert) }},
	} {
		wantPanicMsg(t, tt.want, tt.fn)
	}
}

// TestGroupSectionPanics checks that Section panics, naming the call and
// what to write instead, for a pointer that does not point to the struct
// of a section of the group.
func TestGroupSectionPanics(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	def := nkDefaults()
	g := bindNakama(s, def)
	sock := g.Section(def.Socket)
	type skipped struct {
		A     int `usage:"a"`
		Plain nkLogger
		Ptr   *nkLogger
	}
	sd := skipped{Ptr: &nkLogger{}}
	sg := New(WithLogger(discard)).Bind("x", &sd, Skip(&sd.Plain), Skip(&sd.Ptr))
	var other nkSocket
	for _, tt := range []struct {
		want string
		fn   func()
	}{
		{`midflight: Group.Section called with a nil *midflight.nkSocket`, func() { g.Section((*nkSocket)(nil)) }},
		{`midflight: Group.Section: the field Name of Bind("") is a var, not a section: read it with Group.Ref(&def.Name)`, func() { g.Section(&def.Name) }},
		{`midflight: Group.Section: the field Socket.TLS of Bind("") is a var, not a section: read it with Group.Ref(&def.Socket.TLS)`,
			func() { g.Section(&def.Socket.TLS) }},
		{`midflight: Group.Section: the field Socket of Bind("") is a pointer to a section: write Group.Section(def.Socket)`, func() { g.Section(&def.Socket) }},
		{`midflight: Group.Section: the field Social.Steam of Bind("") is a pointer to a section: write Group.Section(def.Social.Steam)`,
			func() { g.Section(&def.Social.Steam) }},
		{`midflight: Group.Section: the field Config of Bind("") is not a section: it is given with Skip`, func() { g.Section(&def.Config) }},
		{`midflight: Group.Section: the pointer of type *midflight.nkSocket is not a section of the struct given to Bind("")`, func() { g.Section(&other) }},
		{`midflight: Group.Section: the pointer of type *midflight.nkConfig is not a section of the struct given to Bind("")`, func() { g.Section(def) }},
		{`midflight: Group.Section: the section Social.Steam of Bind("") is not in the section Socket of Bind("")`, func() { sock.Section(def.Social.Steam) }},
		{`midflight: Group.Section: the field Socket.Port of the section Socket of Bind("") is a var, not a section: read it with Group.Ref(&def.Socket.Port)`,
			func() { sock.Section(&def.Socket.Port) }},
		{`midflight: Group.Section: the pointer of type *string is not a section of the section Socket of Bind("")`, func() { sock.Section(&def.Name) }},
		{`midflight: Group.Section: the field Plain of Bind("x") is not a section: it is given with Skip`, func() { sg.Section(&sd.Plain) }},
		{`midflight: Group.Section: the pointer of type *midflight.nkLogger is not a section of the struct given to Bind("x")`, func() { sg.Section(sd.Ptr) }},
		{`midflight: Group.Check called with a nil function`, func() { sock.Check(nil) }},
	} {
		wantPanicMsg(t, tt.want, tt.fn)
	}
	if sock.Section(def.Socket) != sock {
		t.Error("the section of its own struct is not the group")
	}
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantPanicMsg(t, "midflight: Group.Check called after Init", func() { g.Section(def.Logger).Check(func(nkLogger) error { return nil }) })
	if g.Section(def.Logger).Load().Level != "info" {
		t.Error("Section after Init")
	}
}

// TestGroupSectionChecks checks the Check of the group of a section, on a
// tree that has secret fields in other sections: its errors start with the
// key of the section and show their message unless the section has a
// secret field, it runs again only when a var of the section changes, a
// Set check that calls Load on a section fails, and Observe on a section
// is called only for the changes of its vars. Before, the only check of a
// section was Group.Check on the whole tree, whose errors were always
// redacted, naming a secret of another section.
func TestGroupSectionChecks(t *testing.T) {
	t.Parallel()
	path := writeFile(t, "socket: {ping_period_ms: 15000}\n")
	s := New(WithFiles(path), WithLogger(discard))
	def := nkDefaults()
	g := bindNakama(s, def)
	sock, steam, session := g.Section(def.Socket), g.Section(def.Social.Steam), g.Section(&def.Session)
	if sock.secret != nil || steam.secret == nil || session.secret == nil || g.secret == nil {
		t.Fatalf("secrets: %v %v %v", sock.secret, steam.secret, session.secret)
	}
	var runs atomic.Int32
	sock.Check(func(c nkSocket) error {
		runs.Add(1)
		if c.PingPeriodMs >= c.PongWaitMs {
			return fmt.Errorf("ping %d not below pong %d", c.PingPeriodMs, c.PongWaitMs)
		}
		return nil
	})
	steam.Check(func(c nkSteam) error {
		if c.AppID < 0 {
			return fmt.Errorf("bad app id %d for key %s", c.AppID, c.PublisherKey.Reveal())
		}
		return nil
	})
	session.Check(func(c nkSession) error {
		if c.TokenExpirySec > 1000 {
			return errors.New("token expiry too long")
		}
		return nil
	})
	var load atomic.Bool
	s.Check(func(*Snapshot) error {
		if load.Load() {
			_ = sock.Load()
		}
		return nil
	})
	var mu sync.Mutex
	var seen []int
	stop := sock.Observe(t.Context(), func(c nkSocket) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, c.Port)
	})
	defer stop()
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	if runs.Load() != 1 {
		t.Errorf("%d runs at Init", runs.Load())
	}

	// A var outside the section: the check is skipped.
	if err := g.Var(&def.Logger.Level).Override(t.Context(), "debug", "admin"); err != nil || runs.Load() != 1 {
		t.Errorf("override of logger.level: %v, %d runs", err, runs.Load())
	}
	// A var of the section: the check runs again.
	if err := g.Var(&def.Socket.Port).Override(t.Context(), 7351, "admin"); err != nil || runs.Load() != 2 {
		t.Errorf("override of socket.port: %v, %d runs", err, runs.Load())
	}
	// The values of a restart (the fields bound from their tags are
	// restart-only).
	replaceFile(t, path, "socket: {ping_period_ms: 30000}\n")
	err := s.Reload(t.Context())
	want := fmt.Sprintf("midflight: after a restart: socket: ping 30000 not below pong 25000 (read socket.ping_period_ms from file %q)", path+":1:26")
	if err == nil || err.Error() != want {
		t.Errorf("Reload: %v,\nwant %s", err, want)
	}
	replaceFile(t, path, "socket: {ping_period_ms: 20000}\nsocial: {steam: {app_id: -1}}\nsession: {token_expiry_sec: 5000}\n")
	err = s.Reload(t.Context())
	wantError(t, err, `midflight: after a restart: social.steam: check failed (redacted, as it read the secret social.steam.publisher_key) (read social.steam.app_id from file`,
		`midflight: after a restart: session: check failed (redacted, as it read the secret session.encryption_key) (read session.token_expiry_sec from file`)
	if strings.Contains(err.Error(), "socket") {
		t.Errorf("the error of a section names a var of another: %v", err)
	}
	replaceFile(t, path, "socket: {ping_period_ms: 20000}\n")
	if err := s.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	load.Store(true)
	wantError(t, g.Var(&def.Logger.Level).Override(t.Context(), "warn", "admin"), "check read the group socket with Load")
	load.Store(false)
	if err := s.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	// Init and the override of the port: logger.level is not in the
	// section, and the reloads change only the values of a restart.
	if !slices.Equal(seen, []int{7350, 7351}) {
		t.Errorf("observer got %v", seen)
	}
}

// TestGroupSectionBeforeInit checks that the group of a section reads the
// defaults before Init and records the reads of its vars only as reads
// before Init.
func TestGroupSectionBeforeInit(t *testing.T) {
	t.Parallel()
	s := New(WithLogger(discard))
	def := nkDefaults()
	g := bindNakama(s, def)
	if got := g.Section(def.Social.Apple).Load(); got != (nkApple{}) || !s.keys["social.apple.bundle_id"].readBefore().Load() {
		t.Errorf("Load() = %+v", got)
	}
	if got := g.Section(def.Socket).In(s.Snapshot()); got.Port != 7350 || !s.keys["socket.port"].readBefore().Load() {
		t.Errorf("In() = %+v", got)
	}
	if s.keys["name"].readBefore().Load() || s.keys["logger.level"].readBefore().Load() {
		t.Error("a read of a section recorded a var outside it")
	}
}

// TestGroupSectionConsistent checks that concurrent readers of the groups
// of nested sections, which they get with concurrent calls of Section, see
// whole updates and the same values as the group of the whole tree in a
// Snapshot, while reloads and overrides change fields at every depth.
// Readers change the structs they get, which the race detector reports if
// a read shares memory with another.
func TestGroupSectionConsistent(t *testing.T) {
	t.Parallel()
	type leaf struct {
		Y    int      `usage:"y"`
		Tags []string `usage:"tags"`
	}
	type mid struct {
		X    int   `usage:"x"`
		Leaf *leaf `usage:"leaf"`
	}
	type cfg struct {
		W   int  `usage:"w"`
		Mid *mid `usage:"mid"`
	}
	path := writeFile(t, "g: {w: 0, mid: {x: 0, leaf: {y: 0}}}\n")
	s := New(WithFiles(path), WithLogger(discard))
	def := cfg{Mid: &mid{Leaf: &leaf{}}}
	dyn := Dynamic()
	g := s.Bind("g", &def, Field(&def.W, "", dyn), Field(&def.Mid.X, "", dyn), Field(&def.Mid.Leaf.Y, "", dyn), Field(&def.Mid.Leaf.Tags, "", dyn))
	tags := g.Var(&def.Mid.Leaf.Tags)
	if err := s.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var readers sync.WaitGroup
	done := make(chan struct{})
	for range 4 {
		readers.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				m := g.Section(def.Mid)
				l := m.Section(def.Mid.Leaf)
				if l != g.Section(def.Mid.Leaf) {
					t.Error("two groups for a section")
					return
				}
				snap := s.Snapshot()
				all, mv, lv := g.In(snap), m.In(snap), l.In(snap)
				if mv.X != all.Mid.X || mv.Leaf.Y != all.Mid.Leaf.Y || lv.Y != all.Mid.Leaf.Y || !slices.Equal(lv.Tags, all.Mid.Leaf.Tags) {
					t.Errorf("section %d %d %d, tree %d %d", mv.X, mv.Leaf.Y, lv.Y, all.Mid.X, all.Mid.Leaf.Y)
					return
				}
				for _, v := range []mid{m.Load(), mv} {
					if v.X != v.Leaf.Y {
						t.Errorf("inconsistent section: %d %d", v.X, v.Leaf.Y)
						return
					}
					v.Leaf.Y++
					if len(v.Leaf.Tags) > 0 {
						v.Leaf.Tags[0] = "changed by a reader"
					}
				}
				if v := l.Load(); len(v.Tags) > 0 {
					v.Tags[0] = "changed by a reader"
				}
			}
		})
	}
	var writers sync.WaitGroup
	writers.Go(func() {
		for i := 1; i <= 100; i++ {
			replaceFile(t, path, fmt.Sprintf("g: {w: %d, mid: {x: %d, leaf: {y: %d}}}\n", i, i, i))
			if err := s.Reload(t.Context()); err != nil {
				t.Error(err)
				return
			}
		}
	})
	writers.Go(func() {
		for i := range 200 {
			if err := tags.Override(context.Background(), []string{fmt.Sprint(i)}, "admin"); err != nil {
				t.Error(err)
				return
			}
		}
	})
	writers.Wait()
	close(done)
	readers.Wait()
	if v := g.Section(def.Mid.Leaf).Load(); v.Y != 100 || !slices.Equal(v.Tags, []string{"199"}) {
		t.Errorf("leaf %+v after the updates", v)
	}
}

// TestGroupSectionAllocs checks that a read of the group of a section
// allocates what a read of the section does in the whole tree: its
// struct and its sections at once, and the copies of its lists that are
// not nil, and that Section itself allocates nothing once the group of
// the section is made.
func TestGroupSectionAllocs(t *testing.T) {
	// Not parallel: AllocsPerRun counts the allocations of the whole process.
	if raceEnabled {
		t.Skip("-race allocates")
	}
	s, g, def := newBigGroup(t)
	m1, leaf := g.Section(def.M1), g.Section(def.M2.B)
	for _, tt := range []struct {
		name string
		read func()
		want float64
	}{
		{"Load of a section with sections", func() { _ = m1.Load() }, 2},
		{"In of a section with sections", func() { _ = m1.In(s.Snapshot()) }, 2},
		{"Load of a leaf", func() { _ = leaf.Load() }, 0},
		{"Section", func() { _ = g.Section(def.M2.B) }, 0},
	} {
		if n := testing.AllocsPerRun(100, tt.read); n != tt.want {
			t.Errorf("%s allocates %v times, want %v", tt.name, n, tt.want)
		}
	}
}

// BenchmarkGroupSection reads sections of the tree of 135 settings of
// newBigGroup: one of 18 settings with two sections, and one of 7, with
// Load, and after each update of one of its vars, beside the whole tree.
func BenchmarkGroupSection(b *testing.B) {
	_, g, def := newBigGroup(b)
	for _, tt := range []struct {
		name string
		load func()
	}{
		{"Tree", func() { _ = g.Load() }},
		{"Mid", func() { _ = g.Section(def.M1).Load() }},
		{"Leaf", func() { _ = g.Section(def.M1.A).Load() }},
	} {
		b.Run(tt.name+"/Load", func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				tt.load()
			}
		})
		b.Run(tt.name+"/LoadAfterUpdate", func(b *testing.B) {
			b.ReportAllocs()
			v := g.Var(&def.M1.A.Port)
			for i := range b.N {
				if err := v.Override(context.Background(), i, "bench"); err != nil {
					b.Fatal(err)
				}
				tt.load()
			}
		})
	}
}
