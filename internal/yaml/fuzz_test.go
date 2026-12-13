// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yaml

import (
	"fmt"
	"testing"

	"github.com/novabyte/midflight/internal/yaml/internal/yamltest"
)

// FuzzUnmarshalAny checks that input that unmarshals into an any gives an
// equal value after marshaling and unmarshaling again, and that the
// semantic layer reports duplicate keys as the Decoder does.
func FuzzUnmarshalAny(f *testing.F) {
	for _, c := range yamltest.Cases(f) {
		f.Add(c.In)
	}
	f.Add(benchConfigYAML)
	f.Fuzz(func(t *testing.T, in []byte) {
		checkTrustedKeys(t, in)
		var v1 any
		if err := Unmarshal(in, &v1); err != nil {
			return
		}
		for _, opts := range [][]Options{nil, {Deterministic(true)}} {
			b, err := Marshal(v1, opts...)
			if err != nil {
				t.Fatalf("Marshal error: %v\nvalue: %#v", err, v1)
			}
			var v2 any
			if err := Unmarshal(b, &v2); err != nil {
				t.Fatalf("Unmarshal of marshaled output error: %v\ninput: %q\noutput: %q", err, in, b)
			}
			if !equalValues(v1, v2) {
				t.Fatalf("round trip mismatch:\ninput:  %q\noutput: %q\nv1: %#v\nv2: %#v", in, b, v1, v2)
			}
		}
	})
}

// fuzzStruct is a destination for FuzzUnmarshalAny named after keys that
// are common in the yaml-test-suite.
type fuzzStruct struct {
	A    any            `yaml:"a"`
	B    any            `yaml:"b,nocase"`
	Foo  any            `yaml:"foo"`
	Key  string         `yaml:"key"`
	Seq  []fuzzStruct   `yaml:"seq"`
	Rest map[string]any `yaml:",unknown"`
}

// checkTrustedKeys checks that unmarshaling in gives the same result and
// error whether the semantic layer or the Decoder detects duplicate keys
// (see TestTrustedKeys).
func checkTrustedKeys(t *testing.T, in []byte) {
	targets := []func() any{
		func() any { return new(any) },
		func() any { return new(fuzzStruct) },
		func() any { return new(map[string]string) },
	}
	for _, newTarget := range targets {
		var outs [2]any
		var errs [2]error
		for i, decoder := range []bool{false, true} {
			withDecoderKeys(decoder, func() {
				outs[i] = newTarget()
				errs[i] = Unmarshal(in, outs[i])
			})
		}
		if got, want := fmt.Sprintf("%T %v", errs[0], errs[0]), fmt.Sprintf("%T %v", errs[1], errs[1]); got != want {
			t.Fatalf("Unmarshal(%q) into %T:\n got error %s\nwant error %s", in, outs[0], got, want)
		}
		if !equalValues(outs[0], outs[1]) {
			t.Fatalf("Unmarshal(%q) into %T:\n got %#v\nwant %#v", in, outs[0], outs[0], outs[1])
		}
	}
}
