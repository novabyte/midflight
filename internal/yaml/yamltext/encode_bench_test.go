// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"io"
	"strconv"
	"testing"
)

// configTokens returns the tokens of a realistic configuration document
// with a few thousand tokens: a list of services, each with scalars of
// various kinds, nested mappings and sequences, and some text that needs
// quoting or a block scalar.
func configTokens() []Token {
	toks := []Token{BeginMapping, String("version"), String("3.8"), String("services"), BeginSequence}
	for i := range 100 {
		name := "service-" + strconv.Itoa(i)
		toks = append(toks,
			BeginMapping,
			String("name"), String(name),
			String("image"), String("registry.example.com/team/"+name+":1.2."+strconv.Itoa(i)),
			String("replicas"), Int(int64(i%5+1)),
			String("enabled"), Bool(i%3 != 0),
			String("cpu"), Float(0.25*float64(i%8+1)),
			String("command"), String("run --port=8080 --verbose"),
			String("description"), String("Handles requests: routing, retries & logging"),
			String("ports"), BeginSequence, Int(8080), Int(8443), Int(9090), EndSequence,
			String("env"), BeginMapping,
			String("LOG_LEVEL"), String("debug"),
			String("TIMEOUT"), String("30s"),
			String("RETRIES"), String("3"),
			String("EMPTY"), Null,
			EndMapping,
			String("labels"), BeginMapping.WithStyle(StyleFlow), String("tier"), String("backend"), String("team"), String("core"), EndMapping,
			String("script"), String("set -e\necho starting\nexec ./server\n"),
			EndMapping,
		)
	}
	return append(toks, EndSequence, EndMapping)
}

func benchmarkEncode(b *testing.B, opts ...Options) {
	toks := configTokens()
	var e Encoder
	e.reset(nil, nil, opts...)
	for _, tok := range toks {
		if err := e.WriteToken(tok); err != nil {
			b.Fatal(err)
		}
	}
	b.SetBytes(int64(len(e.bytes())))
	b.ReportAllocs()
	for b.Loop() {
		e.reset(e.bytes()[:0], nil, opts...)
		for _, tok := range toks {
			if err := e.WriteToken(tok); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*len(toks)), "ns/token")
}

func BenchmarkEncodeBlock(b *testing.B) { benchmarkEncode(b) }
func BenchmarkEncodeFlow(b *testing.B)  { benchmarkEncode(b, FlowStyle(true)) }

func BenchmarkEncodeBlockAllowDuplicateKeys(b *testing.B) {
	benchmarkEncode(b, AllowDuplicateKeys(true))
}

// BenchmarkEncodeStreaming measures writing the tokens of configTokens to an
// io.Writer.
func BenchmarkEncodeStreaming(b *testing.B) {
	toks := configTokens()
	e := NewEncoder(io.Discard)
	b.ReportAllocs()
	for b.Loop() {
		e.Reset(io.Discard)
		for _, tok := range toks {
			if err := e.WriteToken(tok); err != nil {
				b.Fatal(err)
			}
		}
	}
}

// BenchmarkEncodeScalars measures writing scalars that need each presentation
// style.
func BenchmarkEncodeScalars(b *testing.B) {
	for _, bb := range []struct {
		name string
		tok  Token
	}{
		{"Plain", String("hello world")},
		{"Quoted", String("needs: quoting")},
		{"Escaped", String("tab\there\x01")},
		{"Literal", String("line one\nline two\nline three\n")},
		{"Int", Int(1234567)},
		{"Float", Float(3.14159)},
	} {
		b.Run(bb.name, func(b *testing.B) {
			var e Encoder
			e.reset(nil, nil)
			e.WriteToken(BeginSequence)
			b.ReportAllocs()
			for b.Loop() {
				if len(e.s.buf) > 1<<16 {
					e.reset(e.bytes()[:0], nil)
					e.WriteToken(BeginSequence)
				}
				if err := e.WriteToken(bb.tok); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
