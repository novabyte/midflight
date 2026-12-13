// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import "testing"

// TestAnalyzeScalar checks whether analyzeScalar allows plain style in block
// and flow context and single-quoted style.
func TestAnalyzeScalar(t *testing.T) {
	tests := []struct {
		in        string
		plain     bool // plain in block context
		plainFlow bool // plain in flow context
		single    bool
	}{
		{"a", true, true, true},
		{"a b", true, true, true},
		{"", false, false, true},
		{"a,b", true, false, true},
		{"a:b", true, true, true},
		{"a: b", false, false, true},
		{"a:", false, false, true},
		{"a#b", true, true, true},
		{"a #b", false, false, true},
		{"a\t#b", false, false, true},
		{"#a", false, false, true},
		{"-", false, false, true},
		{"-a", true, true, true},
		{"- a", false, false, true},
		{"?", false, false, true},
		{"?a", true, true, true},
		{":a", true, true, true},
		{"-\ta", false, false, true},
		{" a", false, false, true},
		{"a ", false, false, true},
		{"a\tb", true, true, true},
		{"a\nb", false, false, false},
		{"a\rb", false, false, false},
		{"a\x00", false, false, false},
		{"\u00e9", true, true, true},
		{"\u0085", false, false, false},
		{"\u2028", false, false, false},
		{"\ufeff", false, false, false},
		{"\xff", false, false, false},
		{"---", false, false, true},
		{"--- a", false, false, true},
		{"---a", true, true, true},
		{"...", false, false, true},
		{"....", true, true, true},
		{"[a]", false, false, true},
		{"a]", true, false, true},
	}
	for _, tt := range tests {
		f := analyzeScalar(tt.in)
		if got := plainOK(f, false); got != tt.plain {
			t.Errorf("plainOK(%q, block) = %v, want %v", tt.in, got, tt.plain)
		}
		if got := plainOK(f, true); got != tt.plainFlow {
			t.Errorf("plainOK(%q, flow) = %v, want %v", tt.in, got, tt.plainFlow)
		}
		if got := singleQuotedOK(f); got != tt.single {
			t.Errorf("singleQuotedOK(%q) = %v, want %v", tt.in, got, tt.single)
		}
	}
}

// TestAnalyzeScalarBackslashOrQuote checks that analyzeScalar flags backslashes
// and double quotes.
func TestAnalyzeScalarBackslashOrQuote(t *testing.T) {
	for _, tt := range []struct {
		in   string
		want bool
	}{
		{`a`, false}, {`a'b`, false}, {`a\b`, true}, {`a"b`, true}, {`"`, true}, {"é\\", true},
	} {
		if got := analyzeScalar(tt.in)&sfBackslashOrQuote != 0; got != tt.want {
			t.Errorf("analyzeScalar(%q) backslash or quote = %v, want %v", tt.in, got, tt.want)
		}
	}
}

// TestAnalyzeBlock checks the blockInfo that analyzeBlock reports.
func TestAnalyzeBlock(t *testing.T) {
	tests := []struct {
		in   string
		want blockInfo
	}{
		{"a", blockInfo{ok: true}},
		{"a\nb\n", blockInfo{ok: true, trailingBreak: 1}},
		{"a\n\n\n", blockInfo{ok: true, trailingBreak: 3}},
		{"\n\n", blockInfo{trailingBreak: 2}},
		{"", blockInfo{}},
		{"\n a", blockInfo{ok: true, indicator: true}},
		{"\ta", blockInfo{ok: true}},
		{"a \nb", blockInfo{ok: true, trailingWhite: true}},
		{"a\nb\t\n", blockInfo{ok: true, trailingWhite: true, trailingBreak: 1}},
		{"a\n \nb", blockInfo{}},
		{"a\n\t\n", blockInfo{trailingBreak: 1}},
	}
	for _, tt := range tests {
		if got := analyzeBlock(tt.in); got != tt.want {
			t.Errorf("analyzeBlock(%q) = %+v, want %+v", tt.in, got, tt.want)
		}
	}
}

// TestAppendTag checks the shorthand, escaped and verbatim forms that appendTag
// writes.
func TestAppendTag(t *testing.T) {
	for tag, want := range map[string]string{
		"!":                         "!",
		"!foo":                      "!foo",
		"!foo/bar%":                 "!foo/bar%25",
		"!<x>":                      "!%3Cx%3E",
		TagStr:                      "!!str",
		"tag:yaml.org,2002:x,y":     "!!x%2Cy",
		"tag:yaml.org,2002:é":       "!!%C3%A9",
		"tag:yaml.org,2002:":        "!<tag:yaml.org,2002:>",
		"tag:example.com,2000:a":    "!<tag:example.com,2000:a>",
		"tag:example.com,2000:a%20": "!<tag:example.com,2000:a%20>",
		"!!x":                       "!%21x",
	} {
		if got := string(appendTag(nil, tag)); got != want {
			t.Errorf("appendTag(%q) = %q, want %q", tag, got, want)
		}
	}
}

// TestValidAnchor checks which anchor names validAnchor accepts.
func TestValidAnchor(t *testing.T) {
	for name, want := range map[string]bool{
		"a": true, "a:b": true, "é": true, "*a": true,
		"\u0085": true, "a\u2028": true, "a\u2029": true,
		"": false, "a b": false, "a,b": false, "a]": false, "a{": false, "\x01": false, "\xff": false,
		"\x7f": false, "a\u0080": false, "a\ufeff": false, "a\ufffe": false,
	} {
		if got := validAnchor(name); got != want {
			t.Errorf("validAnchor(%q) = %v, want %v", name, got, want)
		}
	}
}

// TestValidAnchorMatchesDecoder checks that the Encoder accepts exactly the
// anchor names that the Decoder accepts, so that anything decoded can be
// written back.
func TestValidAnchorMatchesDecoder(t *testing.T) {
	runes := []rune{0x10000, 0x1F600, 0x10FFFF}
	for r := rune(0); r < 0x10000; r++ {
		runes = append(runes, r)
	}
	for _, r := range runes {
		name := "a" + string(r)
		d := new(Decoder)
		d.reset([]byte("&"+name+" x\n"), nil)
		tok, err := d.ReadToken()
		decoded := err == nil && tok.Anchor() == name
		if got := validAnchor(name); got != decoded {
			t.Errorf("validAnchor(%q) = %v, but the Decoder accepts it: %v (error %v)", name, got, decoded, err)
		}
	}
}

// TestValidTag checks which tags validTag accepts.
func TestValidTag(t *testing.T) {
	for tag, want := range map[string]bool{
		"!": true, "!a b": true, "tag:yaml.org,2002:a b": true, "tag:x.org,2000:a": true, "tag:x,2000:%41": true,
		"tag:x,2000:a b": false, "tag:x,2000:<a>": false, "tag:x,2000:%4": false, "tag:x,2000:é": false,
		"!é": true, "!\u0085": true, "tag:yaml.org,2002:é": true,
		"!\xff": false, "!a\x01": false, "!a\nb": false, "!a\tb": false, "!\ufeff": false, "!\u2028": true,
		"tag:yaml.org,2002:\x01": false, "tag:yaml.org,2002:\xc3": false,
		// A verbatim global tag must start with a URI scheme.
		"foo": false, "1a:b": false, ":a": false, "-a:b": false, "a%3Ab": false,
		"x:": true, "a+b.c-1:d": true, "urn:x": true, "tag:yaml.org,2002:": true,
	} {
		if got := validTag(tag); got != want {
			t.Errorf("validTag(%q) = %v, want %v", tag, got, want)
		}
	}
}
