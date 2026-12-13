// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yaml

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/novabyte/midflight/internal/yaml/internal/yamltest"
	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// suiteSkips lists yaml-test-suite cases that are excluded from the
// comparison with in.json, with the reason.
var suiteSkips = map[string]string{}

// TestSuiteJSON checks that every document of every valid yaml-test-suite
// case with a JSON equivalent unmarshals into an any equal to the JSON
// value. Cases with non-string mapping keys must fail with
// yamltext.ErrNonStringKey instead.
func TestSuiteJSON(t *testing.T) {
	var docs, nonStringKeys atomic.Int64
	hasJSON := func(c yamltest.Case) bool { return !c.Error && c.JSON != nil }
	yamltest.RunParallel(t, "compared with in.json", hasJSON, func(t *testing.T, c yamltest.Case) {
		if reason, ok := suiteSkips[c.ID]; ok {
			t.Skip(reason)
		}
		want, err := decodeJSONValues(c.JSON)
		if err != nil {
			t.Fatalf("invalid in.json: %v", err)
		}

		dec := yamltext.NewDecoder(bytes.NewReader(c.In))
		var got []any
		for {
			var v any
			err := UnmarshalDecode(dec, &v)
			if err == io.EOF {
				break
			}
			if err != nil {
				if errors.Is(err, yamltext.ErrNonStringKey) {
					if !hasNonStringKey(t, c.In) {
						t.Fatalf("unexpected ErrNonStringKey: %v\ninput:\n%s", err, c.In)
					}
					nonStringKeys.Add(1)
					return
				}
				t.Fatalf("UnmarshalDecode error: %v\ninput:\n%s", err, c.In)
			}
			got = append(got, v)
		}
		if hasNonStringKey(t, c.In) {
			t.Fatalf("expected ErrNonStringKey for input:\n%s", c.In)
		}
		if len(got) != len(want) {
			t.Fatalf("got %d documents, want %d\ngot:  %#v\nwant: %#v", len(got), len(want), got, want)
		}
		for i := range got {
			if !equalJSON(got[i], want[i]) {
				t.Errorf("document %d:\ngot  %#v\nwant %#v\ninput:\n%s", i, got[i], want[i], c.In)
			}
		}
		docs.Add(int64(len(got)))
	})
	t.Cleanup(func() {
		t.Logf("%d documents compared; %d cases with non-string keys correctly rejected", docs.Load(), nonStringKeys.Load())
	})
}

// decodeJSONValues decodes a stream of whitespace-separated JSON values.
func decodeJSONValues(b []byte) ([]any, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var vs []any
	for {
		var v any
		if err := d.Decode(&v); err == io.EOF {
			return vs, nil
		} else if err != nil {
			return nil, err
		}
		vs = append(vs, v)
	}
}

// hasNonStringKey reports whether the YAML stream has a mapping key that
// is not a string scalar.
func hasNonStringKey(t *testing.T, in []byte) bool {
	t.Helper()
	dec := yamltext.NewDecoder(bytes.NewReader(in))
	for {
		depth := dec.StackDepth()
		k, n := dec.StackIndex(depth)
		isKey := k == yamltext.KindBeginMapping && n%2 == 0
		tok, err := dec.ReadToken()
		if err == io.EOF {
			return false
		}
		if err != nil {
			t.Fatalf("ReadToken error: %v", err)
		}
		if isKey && tok.Kind() != yamltext.KindString && tok.Kind() != yamltext.KindEndMapping {
			return true
		}
	}
}

// equalJSON compares a value unmarshaled into an any with a JSON value
// decoded with json.Decoder.UseNumber.
func equalJSON(got, want any) bool {
	switch w := want.(type) {
	case nil:
		return got == nil
	case bool:
		return got == w
	case string:
		switch g := got.(type) {
		case string:
			return g == w
		case []byte:
			// A !!binary scalar in YAML is a base64 string in JSON.
			return base64.StdEncoding.EncodeToString(g) == strings.Join(strings.Fields(w), "")
		}
		return false
	case json.Number:
		switch g := got.(type) {
		case int64:
			n, err := strconv.ParseInt(w.String(), 10, 64)
			if err == nil {
				return n == g
			}
			f, err := w.Float64()
			return err == nil && f == float64(g)
		case uint64:
			n, err := strconv.ParseUint(w.String(), 10, 64)
			return err == nil && n == g
		case float64:
			f, err := w.Float64()
			return err == nil && (f == g || math.Abs(f-g) <= 1e-12*math.Abs(f))
		}
		return false
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			return false
		}
		for i := range w {
			if !equalJSON(g[i], w[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok || len(g) != len(w) {
			return false
		}
		for k, wv := range w {
			gv, ok := g[k]
			if !ok || !equalJSON(gv, wv) {
				return false
			}
		}
		return true
	}
	return false
}

// TestSuiteAny checks that every valid yaml-test-suite case unmarshals into
// an any, unless it has a mapping key that is not a string, which must fail
// with an error wrapping yamltext.ErrNonStringKey.
func TestSuiteAny(t *testing.T) {
	var rejected atomic.Int64
	valid := func(c yamltest.Case) bool { return !c.Error }
	yamltest.RunParallel(t, "unmarshaled into any", valid, func(t *testing.T, c yamltest.Case) {
		wantErr := hasNonStringKey(t, c.In)
		dec := yamltext.NewDecoder(bytes.NewReader(c.In))
		for {
			var v any
			err := UnmarshalDecode(dec, &v)
			if err == io.EOF {
				break
			}
			if err != nil {
				if wantErr && errors.Is(err, yamltext.ErrNonStringKey) {
					rejected.Add(1)
					return
				}
				t.Fatalf("UnmarshalDecode error: %v\ninput:\n%s", err, c.In)
			}
		}
		if wantErr {
			t.Fatalf("expected ErrNonStringKey for input:\n%s", c.In)
		}
	})
	t.Cleanup(func() {
		t.Logf("%d cases with non-string keys correctly rejected", rejected.Load())
	})
}
