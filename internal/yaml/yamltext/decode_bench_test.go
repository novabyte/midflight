// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"bytes"
	"fmt"
	"io"
	"testing"
)

// benchConfig returns a configuration-style YAML document of roughly n
// bytes, mixing block and flow collections, all scalar styles, comments,
// tags, anchors and aliases.
func benchConfig(n int) []byte {
	var b bytes.Buffer
	b.WriteString("# Generated configuration for benchmarks.\n")
	b.WriteString("version: 3\n")
	b.WriteString("defaults: &defaults\n  timeout: 30s\n  retries: 5\n  verbose: false\n")
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "service_%d:\n", i)
		b.WriteString("  <<: *defaults\n")
		fmt.Fprintf(&b, "  name: \"service-%d\"\n", i)
		fmt.Fprintf(&b, "  image: registry.example.com/team/service-%d:v1.%d.%d\n", i, i%10, i%7)
		fmt.Fprintf(&b, "  replicas: %d # scaled by the autoscaler\n", i%5+1)
		fmt.Fprintf(&b, "  cpu: %d.%d\n", i%4, i%10)
		b.WriteString("  enabled: true\n")
		b.WriteString("  ports: [80, 443, 8080]\n")
		b.WriteString("  labels: {tier: backend, team: 'platform', cost-center: null}\n")
		b.WriteString("  env:\n")
		for j := range 4 {
			fmt.Fprintf(&b, "    - name: VAR_%d\n      value: !!str %d\n", j, i*j)
		}
		b.WriteString("  command:\n    - /bin/server\n    - --listen=:8080\n    - --log-level=info\n")
		b.WriteString("  description: >\n    A folded description of the service\n    that spans several lines.\n")
		b.WriteString("  script: |\n    set -e\n    echo starting\n    exec server\n")
	}
	return b.Bytes()
}

// benchJSON returns a compact JSON document of roughly n bytes: an array
// of objects holding arrays of objects, as JSON APIs return them.
func benchJSON(n int) []byte {
	var b bytes.Buffer
	b.WriteString(`{"items":[`)
	for i := 0; b.Len() < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"id":%d,"name":"item-%d","tags":["alpha","b\"c"],"routes":[{"path":"/v%d/items","methods":["GET","PUT"]},{"path":"/health","weight":0.5}],"enabled":true}`, i, i, i%3)
	}
	b.WriteString("]}\n")
	return b.Bytes()
}

func benchmarkReadToken(b *testing.B, in []byte, newReader func([]byte) io.Reader) {
	d := new(Decoder)
	b.ReportAllocs()
	b.SetBytes(int64(len(in)))
	for b.Loop() {
		if newReader != nil {
			d.Reset(newReader(in))
		} else {
			d.reset(in, nil)
		}
		for {
			if _, err := d.ReadToken(); err != nil {
				if err != io.EOF {
					b.Fatal(err)
				}
				break
			}
		}
	}
}

// BenchmarkDecoderReadToken measures ReadToken on a configuration document from
// a byte slice and a reader, on JSON input, and without alias expansion.
func BenchmarkDecoderReadToken(b *testing.B) {
	in := benchConfig(32 << 10)
	b.Run("Bytes", func(b *testing.B) { benchmarkReadToken(b, in, nil) })
	b.Run("Reader", func(b *testing.B) {
		benchmarkReadToken(b, in, func(in []byte) io.Reader { return struct{ io.Reader }{bytes.NewReader(in)} })
	})
	b.Run("JSON", func(b *testing.B) { benchmarkReadToken(b, benchJSON(32<<10), nil) })
	b.Run("BytesNoExpand", func(b *testing.B) {
		d := new(Decoder)
		b.ReportAllocs()
		b.SetBytes(int64(len(in)))
		for b.Loop() {
			d.reset(in, nil, ExpandAliases(false), AllowDuplicateKeys(true))
			for {
				if _, err := d.ReadToken(); err != nil {
					break
				}
			}
		}
	})
}

// BenchmarkDecoderPeekToken measures PeekToken followed by ReadToken.
func BenchmarkDecoderPeekToken(b *testing.B) {
	in := benchConfig(32 << 10)
	d := new(Decoder)
	b.ReportAllocs()
	b.SetBytes(int64(len(in)))
	for b.Loop() {
		d.reset(in, nil)
		for {
			if _, err := d.PeekToken(); err != nil {
				if err != io.EOF {
					b.Fatal(err)
				}
				break
			}
			if _, err := d.ReadToken(); err != nil {
				b.Fatal(err)
			}
		}
	}
}

// anchoredMapping returns a document holding a block mapping of about n
// bytes anchored as &r, followed by an alias to it if used is set.
func anchoredMapping(n int, used bool) []byte {
	var b bytes.Buffer
	b.WriteString("root: &r\n")
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "  key_%d: {name: \"value %d\", list: [a, b, %d]}\n", i, i, i)
	}
	if used {
		b.WriteString("copy: *r\n")
	}
	return b.Bytes()
}

// BenchmarkDecoderAnchor reads a 2 MB anchored mapping that is either
// never aliased or aliased once.
func BenchmarkDecoderAnchor(b *testing.B) {
	for _, used := range []bool{false, true} {
		in := anchoredMapping(2<<20, used)
		name := "Unused"
		if used {
			name = "Used"
		}
		b.Run(name+"/Bytes", func(b *testing.B) { benchmarkReadToken(b, in, nil) })
		b.Run(name+"/Reader", func(b *testing.B) {
			benchmarkReadToken(b, in, func(in []byte) io.Reader { return struct{ io.Reader }{bytes.NewReader(in)} })
		})
	}
}
