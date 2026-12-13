// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yaml

import (
	"bytes"
	"strconv"
	"testing"
	"time"
)

// benchConfig is a typical config struct, the target of benchConfigYAML.
type benchConfig struct {
	Name     string            `yaml:"name"`
	Version  int               `yaml:"version"`
	Enabled  bool              `yaml:"enabled"`
	Timeout  time.Duration     `yaml:"timeout"`
	Ratio    float64           `yaml:"ratio"`
	Tags     []string          `yaml:"tags"`
	Labels   map[string]string `yaml:"labels"`
	Database benchDatabase     `yaml:"database"`
	Servers  []benchServer     `yaml:"servers"`
}

type benchDatabase struct {
	Driver   string `yaml:"driver"`
	DSN      string `yaml:"dsn"`
	MaxConns int    `yaml:"max_conns"`
	Replicas []struct {
		Host string `yaml:"host"`
		Port int    `yaml:"port"`
	} `yaml:"replicas"`
}

type benchServer struct {
	Host    string   `yaml:"host"`
	Port    uint16   `yaml:"port"`
	TLS     bool     `yaml:"tls,omitzero"`
	Weight  *float64 `yaml:"weight,omitzero"`
	Aliases []string `yaml:"aliases,omitempty"`
}

var benchConfigYAML = []byte(`name: production-gateway
version: 42
enabled: true
timeout: 1m30s
ratio: 0.75
tags: [edge, public, "v2"]
labels:
  team: platform
  region: eu-west-1
  tier: frontend
database:
  driver: postgres
  dsn: "postgres://user:pass@db.internal:5432/app?sslmode=require"
  max_conns: 64
  replicas:
    - host: replica-1.internal
      port: 5432
    - host: replica-2.internal
      port: 5432
servers:
  - host: 10.0.0.1
    port: 8080
    tls: true
    weight: 1.5
    aliases: [a.example.com, b.example.com]
  - host: 10.0.0.2
    port: 8081
  - host: 10.0.0.3
    port: 8082
    tls: true
  - host: 10.0.0.4
    port: 8083
    aliases:
      - c.example.com
`)

// BenchmarkUnmarshalConfig measures Unmarshal of a typical config file into a struct.
func BenchmarkUnmarshalConfig(b *testing.B) {
	b.ReportAllocs()
	b.SetBytes(int64(len(benchConfigYAML)))
	for b.Loop() {
		var cfg benchConfig
		if err := Unmarshal(benchConfigYAML, &cfg); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkMarshalConfig measures Marshal of a typical config struct.
func BenchmarkMarshalConfig(b *testing.B) {
	var cfg benchConfig
	if err := Unmarshal(benchConfigYAML, &cfg); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Marshal(&cfg); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkUnmarshalAny measures Unmarshal of a typical config file into an any.
func BenchmarkUnmarshalAny(b *testing.B) {
	b.ReportAllocs()
	b.SetBytes(int64(len(benchConfigYAML)))
	for b.Loop() {
		var v any
		if err := Unmarshal(benchConfigYAML, &v); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkMarshalAny measures Marshal of a typical config held in an any.
func BenchmarkMarshalAny(b *testing.B) {
	var v any
	if err := Unmarshal(benchConfigYAML, &v); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Marshal(v); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkMarshalAnyDeterministic measures Marshal of a typical config held in an
// any, with sorted map keys.
func BenchmarkMarshalAnyDeterministic(b *testing.B) {
	var v any
	if err := Unmarshal(benchConfigYAML, &v); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Marshal(v, Deterministic(true)); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkUnmarshalReadConfig measures UnmarshalRead of a typical config file
// into a struct.
func BenchmarkUnmarshalReadConfig(b *testing.B) {
	b.ReportAllocs()
	b.SetBytes(int64(len(benchConfigYAML)))
	for b.Loop() {
		var cfg benchConfig
		if err := UnmarshalRead(bytes.NewReader(benchConfigYAML), &cfg); err != nil {
			b.Fatal(err)
		}
	}
}

// benchOmitEmpty has omitempty fields whose emptiness can only be decided
// by marshaling them: pointers to structs, interfaces and types with
// methods.
type benchOmitEmpty struct {
	Name    string           `yaml:"name"`
	TLS     *benchTLS        `yaml:"tls,omitempty"`
	Proxy   *benchTLS        `yaml:"proxy,omitempty"`
	Extra   any              `yaml:"extra,omitempty"`
	Text    textString       `yaml:"text,omitempty"`
	Labels  *map[string]int  `yaml:"labels,omitempty"`
	Servers []benchOmitInner `yaml:"servers"`
}

type benchTLS struct {
	Cert string   `yaml:"cert,omitempty"`
	Key  string   `yaml:"key,omitempty"`
	CAs  []string `yaml:"cas,omitempty"`
}

type benchOmitInner struct {
	Host string    `yaml:"host"`
	TLS  *benchTLS `yaml:"tls,omitempty"`
	Meta any       `yaml:"meta,omitempty"`
}

// BenchmarkMarshalOmitEmpty measures Marshal of omitempty fields whose
// emptiness needs marshaling.
func BenchmarkMarshalOmitEmpty(b *testing.B) {
	v := benchOmitEmpty{
		Name:   "svc",
		TLS:    &benchTLS{Cert: "c.pem", Key: "k.pem", CAs: []string{"ca1", "ca2"}},
		Proxy:  &benchTLS{}, // empty: omitted
		Extra:  map[string]any{},
		Labels: new(map[string]int),
	}
	for i := range 8 {
		s := benchOmitInner{Host: "h" + strconv.Itoa(i)}
		if i%2 == 0 {
			s.TLS = &benchTLS{} // empty: omitted
			s.Meta = map[string]any{"zone": "a"}
		} else {
			s.TLS = &benchTLS{Cert: "x.pem"}
		}
		v.Servers = append(v.Servers, s)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Marshal(&v); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkUnmarshalAnyUnusedAnchor measures Unmarshal into an any of a
// 2 MB mapping with an anchor that is never aliased.
func BenchmarkUnmarshalAnyUnusedAnchor(b *testing.B) {
	var in bytes.Buffer
	in.WriteString("root: &r\n")
	for i := 0; in.Len() < 2<<20; i++ {
		in.WriteString("  key_" + strconv.Itoa(i) + ": {name: value, list: [a, b, " + strconv.Itoa(i) + "]}\n")
	}
	b.ReportAllocs()
	b.SetBytes(int64(in.Len()))
	for b.Loop() {
		var v any
		if err := Unmarshal(in.Bytes(), &v); err != nil {
			b.Fatal(err)
		}
	}
}
