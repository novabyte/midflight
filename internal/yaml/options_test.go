// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yaml

import (
	"errors"
	"testing"

	"github.com/novabyte/midflight/internal/yaml/internal/yamlopts"
	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// TestOptions checks that JoinOptions keeps the last setting, that
// GetOption reports values and presence, including for DefaultOptions, and
// that a MarshalToFunc sees the options through its Encoder.
func TestOptions(t *testing.T) {
	opts := JoinOptions(Deterministic(true), RejectUnknownKeys(true), Deterministic(false), yamltext.WithIndent(4))
	if v, ok := GetOption(opts, Deterministic); v || !ok {
		t.Errorf("Deterministic = %v, %v; want false, true", v, ok)
	}
	if v, ok := GetOption(opts, RejectUnknownKeys); !v || !ok {
		t.Errorf("RejectUnknownKeys = %v, %v; want true, true", v, ok)
	}
	if v, ok := GetOption(opts, FormatNilMapAsNull); v || ok {
		t.Errorf("FormatNilMapAsNull = %v, %v; want false, false", v, ok)
	}
	if v, ok := GetOption(Deterministic(true), Deterministic); !v || !ok {
		t.Errorf("GetOption on a single option = %v, %v", v, ok)
	}

	m := MarshalFunc(func(int) ([]byte, error) { return nil, nil })
	u := UnmarshalFunc(func([]byte, *int) error { return nil })
	opts = JoinOptions(WithMarshalers(m), WithUnmarshalers(u))
	if v, ok := GetOption(opts, WithMarshalers); v != m || !ok {
		t.Errorf("WithMarshalers = %v, %v", v, ok)
	}
	if v, ok := GetOption(opts, WithUnmarshalers); v != u || !ok {
		t.Errorf("WithUnmarshalers = %v, %v", v, ok)
	}
	report := func(error) {}
	opts = JoinOptions(ReportUnknownKeys(report))
	if v, ok := GetOption(opts, ReportUnknownKeys); v == nil || !ok {
		t.Errorf("ReportUnknownKeys = %v, %v", v != nil, ok)
	}
	if v, ok := GetOption(JoinOptions(opts, ReportUnknownKeys(nil)), ReportUnknownKeys); v != nil || !ok {
		t.Errorf("ReportUnknownKeys(nil) = %v, %v", v != nil, ok)
	}
	if v, ok := GetOption(Deterministic(true), ReportUnknownKeys); v != nil || ok {
		t.Errorf("absent ReportUnknownKeys = %v, %v", v != nil, ok)
	}
	if v, ok := GetOption(Deterministic(true), WithMarshalers); v != nil || ok {
		t.Errorf("absent WithMarshalers = %v, %v", v, ok)
	}

	def := DefaultOptions()
	for _, setter := range []func(bool) Options{Deterministic, FormatNilMapAsNull, FormatNilSliceAsNull, OmitZeroStructFields, MatchCaseInsensitiveKeys, RejectUnknownKeys, yamltext.AllowDuplicateKeys, yamltext.FlowStyle} {
		if v, ok := GetOption(def, setter); v || !ok {
			t.Errorf("default option %v = %v, %v; want false, true", setter(true), v, ok)
		}
	}
	if v, ok := GetOption(def, yamltext.ExpandAliases); !v || !ok {
		t.Errorf("default ExpandAliases = %v, %v; want true, true", v, ok)
	}
	if s := def.(*yamlopts.Struct); s.IndentOrDefault() != yamlopts.DefaultIndent || s.DepthLimitOrDefault() != yamlopts.DefaultDepthLimit {
		t.Errorf("default indent = %d, depth limit = %d", s.Indent, s.DepthLimit)
	}

	// Options are visible to methods through the coder.
	var seen bool
	m2 := MarshalToFunc(func(enc *yamltext.Encoder, v int) error {
		seen, _ = GetOption(enc.Options(), Deterministic)
		return errors.ErrUnsupported
	})
	if _, err := Marshal(1, WithMarshalers(m2), Deterministic(true)); err != nil || !seen {
		t.Errorf("option not visible to MarshalToFunc: %v, %v", seen, err)
	}
}
