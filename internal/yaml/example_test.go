// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yaml_test

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"time"

	"github.com/novabyte/midflight/internal/yaml"
	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// Config is a typical application configuration.
type Config struct {
	Name     string            `yaml:"name"`
	Listen   string            `yaml:"listen"`
	Timeout  time.Duration     `yaml:"timeout"`
	Debug    bool              `yaml:"debug,omitzero"`
	Backends []Backend         `yaml:"backends"`
	Labels   map[string]string `yaml:"labels,omitempty"`
}

type Backend struct {
	Host   string `yaml:"host"`
	Port   int    `yaml:"port"`
	Weight *int   `yaml:"weight,omitzero"`
}

// This example unmarshals a configuration file into a Go struct and
// marshals it back.
func Example_config() {
	const input = `
# Service configuration.
name: gateway
listen: ":8080"
timeout: 2m30s
backends:
  - host: 10.0.0.1
    port: 9000
  - {host: 10.0.0.2, port: 9001, weight: 3}
`
	var cfg Config
	if err := yaml.Unmarshal([]byte(input), &cfg); err != nil {
		log.Fatal(err)
	}
	fmt.Println(cfg.Name, cfg.Listen, cfg.Timeout, len(cfg.Backends), *cfg.Backends[1].Weight)

	cfg.Labels = map[string]string{"tier": "edge", "region": "eu"}
	out, err := yaml.Marshal(&cfg, yaml.Deterministic(true))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Print(string(out))

	// Output:
	// gateway :8080 2m30s 2 3
	// name: gateway
	// listen: :8080
	// timeout: 2m30s
	// backends:
	//   - host: 10.0.0.1
	//     port: 9000
	//   - host: 10.0.0.2
	//     port: 9001
	//     weight: 3
	// labels:
	//   region: eu
	//   tier: edge
}

// This example demonstrates struct tag options.
func Example_structTags() {
	type Options struct {
		// The key is renamed and the field is omitted if zero.
		Retries int `yaml:"retries,omitzero"`
		// Omitted if it would marshal as null, "", {} or [].
		Tags []string `yaml:"tags,omitempty"`
		// Matched case-insensitively, ignoring '-' and '_'.
		MaxConns int `yaml:"max_conns,nocase"`
		// Marshaled as a number of seconds.
		Interval time.Duration `yaml:"interval,format:sec"`
		// Marshaled as a date.
		Since time.Time `yaml:"since,format:DateOnly"`
		// Never marshaled or unmarshaled.
		Password string `yaml:"-"`
		// Collects all unknown keys.
		Extra map[string]any `yaml:",unknown"`
	}

	var opts Options
	input := "MAX-CONNS: 10\ninterval: 1.5\nsince: 2024-05-01\ncolor: blue\n"
	if err := yaml.Unmarshal([]byte(input), &opts); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%d %v %s %q %v\n", opts.MaxConns, opts.Interval, opts.Since.Format(time.DateOnly), opts.Password, opts.Extra)

	out, err := yaml.Marshal(opts)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Print(string(out))

	// Unknown keys can also be rejected.
	err = yaml.Unmarshal([]byte("max_conns: 1\nmax_con: 2\n"), &struct {
		MaxConns int `yaml:"max_conns"`
	}{}, yaml.RejectUnknownKeys(true))
	fmt.Println(errors.Is(err, yaml.ErrUnknownKey), err)

	// Output:
	// 10 1.5s 2024-05-01 "" map[color:blue]
	// max_conns: 10
	// interval: 1.5
	// since: 2024-05-01
	// color: blue
	// true yaml: line 2, column 1: cannot unmarshal YAML string into Go struct { MaxConns int "yaml:\"max_conns\"" }: unknown mapping key "max_con" (at "/max_con")
}

// Point implements MarshalerTo and UnmarshalerFrom to marshal itself as a
// compact flow sequence.
type Point struct{ X, Y int }

func (p Point) MarshalYAMLTo(enc *yamltext.Encoder) error {
	for _, tok := range []yamltext.Token{
		yamltext.BeginSequence.WithStyle(yamltext.StyleFlow),
		yamltext.Int(int64(p.X)),
		yamltext.Int(int64(p.Y)),
		yamltext.EndSequence,
	} {
		if err := enc.WriteToken(tok); err != nil {
			return err
		}
	}
	return nil
}

func (p *Point) UnmarshalYAMLFrom(dec *yamltext.Decoder) error {
	var xy []int
	if err := yaml.UnmarshalDecode(dec, &xy); err != nil {
		return err
	}
	if len(xy) != 2 {
		return fmt.Errorf("point must have 2 coordinates, got %d", len(xy))
	}
	p.X, p.Y = xy[0], xy[1]
	return nil
}

// This example demonstrates a type with custom marshal and unmarshal methods.
func Example_marshalerTo() {
	shape := map[string][]Point{"triangle": {{0, 0}, {4, 0}, {0, 3}}}
	out, err := yaml.Marshal(shape)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Print(string(out))

	var got map[string][]Point
	if err := yaml.Unmarshal(out, &got); err != nil {
		log.Fatal(err)
	}
	fmt.Println(got)

	err = yaml.Unmarshal([]byte("triangle: [[1, 2, 3]]"), &got)
	fmt.Println(err)

	// Output:
	// triangle:
	//   - [0, 0]
	//   - [4, 0]
	//   - [0, 3]
	// map[triangle:[{0 0} {4 0} {0 3}]]
	// yaml: line 1, column 12: cannot unmarshal into Go yaml_test.Point: point must have 2 coordinates, got 3 (at "/triangle/0")
}

// This example decodes a multi-document stream one document at a time.
func ExampleUnmarshalDecode() {
	const stream = `
kind: user
name: alice
---
kind: user
name: bob
---
kind: group
members: [alice, bob]
`
	dec := yamltext.NewDecoder(strings.NewReader(stream))
	for {
		var doc map[string]any
		err := yaml.UnmarshalDecode(dec, &doc)
		if err == io.EOF {
			break
		}
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(doc["kind"], doc["name"], doc["members"])
	}

	// Output:
	// user alice <nil>
	// user bob <nil>
	// group <nil> [alice bob]
}

// This example writes a multi-document stream.
func ExampleMarshalEncode() {
	enc := yamltext.NewEncoder(os.Stdout)
	for _, v := range []any{
		map[string]int{"a": 1},
		[]string{"x", "y"},
	} {
		if err := yaml.MarshalEncode(enc, v); err != nil {
			log.Fatal(err)
		}
	}

	// Output:
	// a: 1
	// ---
	// - x
	// - y
}

// This example overrides the representation of a type with
// type-specific functions.
func ExampleWithMarshalers() {
	// Marshal booleans as "on" and "off" strings, which are plain strings
	// under the YAML 1.2 core schema.
	m := yaml.MarshalToFunc(func(enc *yamltext.Encoder, b bool) error {
		if b {
			return enc.WriteToken(yamltext.String("on"))
		}
		return enc.WriteToken(yamltext.String("off"))
	})
	out, err := yaml.Marshal(map[string]bool{"lights": true}, yaml.WithMarshalers(m))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Print(string(out))

	// Output:
	// lights: on
}

// This example shows how errors report the location of the problem.
func ExampleSemanticError() {
	var v struct {
		Servers []struct {
			Port uint16 `yaml:"port"`
		} `yaml:"servers"`
	}
	err := yaml.Unmarshal([]byte("servers:\n  - port: 80\n  - port: 70000\n"), &v)
	var serr *yaml.SemanticError
	if errors.As(err, &serr) {
		fmt.Println(serr.YAMLPointer, serr.Line, serr.Column)
	}
	fmt.Println(err)

	// Output:
	// /servers/1/port 3 11
	// yaml: line 3, column 11: cannot unmarshal YAML number 70000 into Go uint16: value out of range (at "/servers/1/port")
}

// This example extracts the location of an error, whether it is a syntax
// error or a semantic one, to point at the offending line of a file.
func ExamplePosition() {
	var cfg struct {
		Timeout time.Duration `yaml:"timeout"`
		Hosts   []string      `yaml:"hosts"`
	}
	for _, in := range []string{
		"timeout: 30\n",
		"hosts: [a, b\n",
	} {
		err := yaml.Unmarshal([]byte(in), &cfg)
		if line, column, ptr, ok := yaml.Position(err); ok {
			fmt.Printf("config.yaml:%d:%d: %s: %v\n", line, column, ptr, errors.Is(err, io.ErrUnexpectedEOF))
		}
		fmt.Println(err)
	}

	// Output:
	// config.yaml:1:10: /timeout: false
	// yaml: line 1, column 10: cannot unmarshal YAML number 30 into Go time.Duration: want a duration such as 5s, or use format:sec (at "/timeout")
	// config.yaml:2:1: /hosts/2: true
	// yaml: line 2, column 1: unexpected end of input in flow collection (at "/hosts/2")
}

// This example derives the keys of struct fields from their Go names.
func ExampleKeyNaming() {
	type Server struct {
		MaxConns int
		HTTPPort int
		UserID   string
		TLSCert  string `yaml:"tls_certificate"` // explicit names win
	}
	out, err := yaml.Marshal(Server{100, 8080, "admin", "cert.pem"}, yaml.KeyNaming(yaml.SnakeCase))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Print(string(out))

	// MatchCaseInsensitiveKeys applies on top of the derived names.
	var s Server
	err = yaml.Unmarshal([]byte("max-conns: 5\nHTTP_PORT: 80\n"), &s,
		yaml.KeyNaming(yaml.SnakeCase), yaml.MatchCaseInsensitiveKeys(true))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(s.MaxConns, s.HTTPPort)

	// Output:
	// max_conns: 100
	// http_port: 8080
	// user_id: admin
	// tls_certificate: cert.pem
	// 5 80
}

// This example iterates over the documents of a stream. Documents without
// content are skipped.
func ExampleDocuments() {
	const stream = `
name: alice
---
# disabled for now
---
name: bob
`
	type User struct {
		Name string `yaml:"name"`
	}
	dec := yamltext.NewDecoder(strings.NewReader(stream))
	for user, err := range yaml.Documents[User](dec) {
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(user.Name)
	}

	// Output:
	// alice
	// bob
}

// This example accepts a plain number of seconds for a time.Duration and
// falls through to the default representation for anything else.
func ExampleUnmarshalFromFunc() {
	seconds := yaml.UnmarshalFromFunc(func(dec *yamltext.Decoder, d *time.Duration) error {
		if dec.PeekKind() != yamltext.KindNumber {
			return errors.ErrUnsupported // use the next function or the default
		}
		tok, err := dec.ReadToken()
		if err != nil {
			return err
		}
		secs, err := tok.Float()
		if err != nil {
			return err
		}
		*d = time.Duration(secs * float64(time.Second))
		return nil
	})
	var timeouts map[string]time.Duration
	err := yaml.Unmarshal([]byte("read: 1.5\nwrite: 2m\n"), &timeouts, yaml.WithUnmarshalers(seconds))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(timeouts["read"], timeouts["write"])

	// Output:
	// 1.5s 2m0s
}

// This example shows that an empty value keeps the existing value, which
// is typically a default, while an explicit null clears it.
func Example_emptyValues() {
	cfg := struct {
		Port int    `yaml:"port"`
		Host string `yaml:"host"`
	}{Port: 8080, Host: "localhost"}
	input := "port: # keep the default\nhost: null\n"
	if err := yaml.Unmarshal([]byte(input), &cfg); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%d %q\n", cfg.Port, cfg.Host)

	// Output:
	// 8080 ""
}
