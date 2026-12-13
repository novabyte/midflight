// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"slices"
	"testing"
)

// TestPointer checks the escaping, validity, Contains, Parent and token methods
// of Pointer.
func TestPointer(t *testing.T) {
	p := Pointer("").AppendToken("a/b").AppendToken("~c").AppendToken("0")
	if p != "/a~1b/~0c/0" {
		t.Fatalf("AppendToken = %q", p)
	}
	if !p.IsValid() || Pointer("a").IsValid() || Pointer("/~2").IsValid() {
		t.Errorf("IsValid mismatch")
	}
	if got := p.LastToken(); got != "0" {
		t.Errorf("LastToken = %q", got)
	}
	if got := p.Parent(); got != "/a~1b/~0c" {
		t.Errorf("Parent = %q", got)
	}
	if got := slices.Collect(p.Tokens()); !slices.Equal(got, []string{"a/b", "~c", "0"}) {
		t.Errorf("Tokens = %q", got)
	}
	if !Pointer("/a").Contains("/a/b") || Pointer("/a").Contains("/ab") {
		t.Errorf("Contains mismatch")
	}
}

// TestPointerUnescapeAllocs checks that LastToken unescapes reference tokens
// and does not allocate.
func TestPointerUnescapeAllocs(t *testing.T) {
	skipAllocsUnderRace(t)
	for in, want := range map[Pointer]string{
		"/a~1b~0c": "a/b~c", "/~01": "~1", "/~10": "/0", "/~": "~", "/a~2~": "a~2~", "/~~1": "~/", "/x/~0~1~": "~/~",
	} {
		if got := in.LastToken(); got != want {
			t.Errorf("Pointer(%q).LastToken() = %q, want %q", in, got, want)
		}
	}
	p := Pointer("/a~1b~0c")
	if n := testing.AllocsPerRun(100, func() { p.LastToken() }); n > 1 {
		t.Errorf("LastToken allocates %v times, want at most 1", n)
	}
}
