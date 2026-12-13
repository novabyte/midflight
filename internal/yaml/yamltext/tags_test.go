// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"strings"
	"testing"
)

// TestDecoderDecodedTags checks the validation of tag shorthands whose
// %-escapes are decoded: the result must be printable UTF-8, and a global
// tag must remain a valid URI, so that the Encoder can always write it back.
func TestDecoderDecodedTags(t *testing.T) {
	tests := []struct {
		in      string
		wantTag string // empty if an error is expected
	}{
		{"%TAG !e! tag:x.com,2000:\n--- !e!a%21 x", "tag:x.com,2000:a!"},
		{"!a%20b x", "!a b"},
		{"!!a%C3%A9 x", "tag:yaml.org,2002:aé"},
		{"%TAG !e! 0\n--- !e!%00", ""},
		{"%TAG !e! tag:x.com,2000:\n--- !e!a%7Bb x", ""},
		{"%TAG ! tag:x.com,2000:\n--- !a%20b x", ""},
		{"!a%00b x", ""},
		{"!a%FF x", ""},
		{"!a%7F x", ""},
	}
	for _, tt := range tests {
		d := new(Decoder)
		d.reset([]byte(tt.in), nil)
		tok, err := d.ReadToken()
		switch {
		case tt.wantTag == "" && (err == nil || !strings.Contains(err.Error(), "invalid tag")):
			t.Errorf("%q: got tag %q, error %v; want an invalid tag error", tt.in, tok.Tag(), err)
		case tt.wantTag != "" && (err != nil || tok.Tag() != tt.wantTag):
			t.Errorf("%q: got tag %q, error %v; want %q", tt.in, tok.Tag(), err, tt.wantTag)
		}
		if err != nil {
			continue
		}
		// The Encoder can write every accepted tag, and it reads back the same.
		var buf []byte
		e := new(Encoder)
		e.reset(buf, nil)
		if err := e.WriteToken(tok); err != nil {
			t.Errorf("%q: Encoder rejects tag %q: %v", tt.in, tok.Tag(), err)
			continue
		}
		d2 := new(Decoder)
		d2.reset(e.bytes(), nil)
		if tok2, err := d2.ReadToken(); err != nil || tok2.Tag() != tt.wantTag {
			t.Errorf("%q: re-decoded tag %q, error %v; want %q (output %q)", tt.in, tok2.Tag(), err, tt.wantTag, e.bytes())
		}
	}
}
