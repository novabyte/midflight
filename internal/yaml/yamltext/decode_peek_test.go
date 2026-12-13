// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/novabyte/midflight/internal/yaml/internal/yamltest"
)

// sameToken reports whether two tokens have the same kind, style, tag,
// anchor, text and number class.
func sameToken(a, b Token) bool {
	return a.Kind() == b.Kind() && a.Style() == b.Style() && a.Tag() == b.Tag() &&
		a.Anchor() == b.Anchor() && a.String() == b.String() && a.IsInt() == b.IsInt()
}

// peekRead reads all tokens of d, peeking at each one before reading it,
// and checks that PeekToken agrees with PeekKind, PeekPosition and the
// following ReadToken, and that its text stays valid across other peek
// calls. It returns the tokens rendered by tokenString.
func peekRead(t *testing.T, d *Decoder) (string, error) {
	t.Helper()
	var out []string
	for {
		kind := d.PeekKind()
		peeked, perr := d.PeekToken()
		text := peeked.String()
		pos := d.PeekPosition()
		again, aerr := d.PeekToken()
		if d.PeekKind() != kind {
			t.Fatalf("PeekKind changed after PeekToken")
		}
		tok, err := d.ReadToken()
		if perr != aerr || (perr != nil && err != perr) {
			t.Fatalf("errors: PeekToken = %v, again = %v, ReadToken = %v", perr, aerr, err)
		}
		if err != nil && err != io.EOF {
			// Errors found when committing a token (e.g. duplicate keys)
			// are reported by the read, then by every call.
			if _, err2 := d.PeekToken(); err2 != err {
				t.Fatalf("PeekToken after error %v = %v", err, err2)
			}
			kind = KindInvalid
		}
		if err != nil {
			if kind != KindInvalid {
				t.Errorf("PeekKind = %v before error %v, want KindInvalid", kind, err)
			}
			if err == io.EOF {
				err = nil
			}
			return strings.Join(out, " "), err
		}
		if peeked.Kind() != kind {
			t.Errorf("PeekToken kind = %v, PeekKind = %v", peeked.Kind(), kind)
		}
		if peeked.String() != text {
			t.Errorf("text of the peeked token changed from %q to %q by other peek calls", text, peeked.String())
		}
		if !sameToken(peeked, tok) || !sameToken(again, tok) {
			t.Errorf("PeekToken = %s, again %s, ReadToken = %s", tokenString(peeked), tokenString(again), tokenString(tok))
		}
		if got := d.TokenPosition(); got != pos {
			t.Errorf("TokenPosition = %v, PeekPosition before = %v", got, pos)
		}
		out = append(out, tokenString(tok))
	}
}

// TestDecoderPeekToken checks that peeking at each token before reading it
// gives the same tokens as reading alone, with and without alias expansion.
func TestDecoderPeekToken(t *testing.T) {
	in := "%TAG !e! tag:example.com,2000:\n--- !e!cfg\nport: 8080\nratio: !!float 1\nhex: 0x1F\nenv: !env HOME\n" +
		"list: [&a 'x', *a, \"y\\n\"]\nblock: |\n  text\n...\n--- second\n"
	want := new(Decoder)
	want.reset([]byte(in), nil)
	wantTokens, err := readAllTokens(want)
	if err != nil {
		t.Fatal(err)
	}
	for _, expand := range []bool{true, false} {
		opts := []Options{ExpandAliases(expand)}
		d := new(Decoder)
		d.reset([]byte(in), nil, opts...)
		got, err := peekRead(t, d)
		if err != nil {
			t.Fatal(err)
		}
		if expand && got != wantTokens {
			t.Errorf("tokens mismatch:\ngot:  %s\nwant: %s", got, wantTokens)
		}
		r := NewDecoder(iotest.OneByteReader(strings.NewReader(in)), opts...)
		if got2, err := peekRead(t, r); err != nil || got2 != got {
			t.Errorf("reader input: %s, %v\nwant: %s", got2, err, got)
		}
	}
}

// TestDecoderPeekTokenErrors checks that errors reported by PeekToken are
// sticky and reported again by every later call.
func TestDecoderPeekTokenErrors(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		opts    []Options
		read    int  // tokens read before the error
		atRead  bool // whether the error is found by reading the token
		wantErr string
	}{
		{name: "Syntax", in: "a: [b, c", read: 5, wantErr: "end of input"},
		{name: "Duplicate", in: "{a: 1, a: 2}", read: 3, atRead: true, wantErr: "duplicate"},
		{name: "Tag", in: "- !!int x", read: 1, wantErr: "invalid int value"},
		{name: "Depth", in: "[[[x]]]", opts: []Options{WithDepthLimit(2)}, read: 2, atRead: true, wantErr: "exceeded max depth"},
		{name: "UndefinedAlias", in: "[*a]", read: 1, wantErr: "undefined alias"},
		{name: "ByteLimit", in: "[a, bbbbbbbbbb]", opts: []Options{WithByteLimit(8)}, read: 0, wantErr: "byte limit"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := NewDecoder(strings.NewReader(tt.in), tt.opts...)
			for i := range tt.read {
				if _, err := d.ReadToken(); err != nil {
					t.Fatalf("token %d: %v", i, err)
				}
			}
			_, err := d.PeekToken()
			if tt.atRead {
				// The token itself is valid: its context makes reading it
				// fail, like PeekKind followed by ReadToken.
				if err != nil {
					t.Fatalf("PeekToken error = %v, want nil", err)
				}
				_, err = d.ReadToken()
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want %q", err, tt.wantErr)
			}
			if _, err2 := d.PeekToken(); err2 != err {
				t.Errorf("second PeekToken error = %v, want %v", err2, err)
			}
			if k := d.PeekKind(); k != KindInvalid {
				t.Errorf("PeekKind = %v, want KindInvalid", k)
			}
			if p := d.PeekPosition(); p != (Position{}) {
				t.Errorf("PeekPosition = %v, want the zero Position", p)
			}
			if _, err2 := d.ReadToken(); err2 != err {
				t.Errorf("ReadToken error = %v, want %v", err2, err)
			}
			if err2 := d.SkipValue(); err2 != err {
				t.Errorf("SkipValue error = %v, want %v", err2, err)
			}
		})
	}
}

// TestDecoderPeekTokenEOF checks that PeekToken reports an empty document as an
// empty null and keeps reporting io.EOF at the end.
func TestDecoderPeekTokenEOF(t *testing.T) {
	d := NewDecoder(strings.NewReader("--- # empty\n"))
	tok, err := d.PeekToken()
	if err != nil || tok.Kind() != KindNull || tok.String() != "" {
		t.Fatalf("PeekToken = %s, %v, want an empty null", tokenString(tok), err)
	}
	if _, err := d.ReadToken(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if tok, err := d.PeekToken(); err != io.EOF || tok.Kind() != KindInvalid {
			t.Fatalf("PeekToken at the end = %s, %v, want io.EOF", tokenString(tok), err)
		}
	}
	if _, err := d.ReadToken(); err != io.EOF {
		t.Fatalf("ReadToken at the end = %v, want io.EOF", err)
	}
	var zero Decoder
	if _, err := zero.PeekToken(); err != io.EOF {
		t.Errorf("PeekToken of a zero Decoder = %v, want io.EOF", err)
	}
}

// TestDecoderPeekTokenSuite peeks at every token of the yaml-test-suite
// before reading it (see peekRead).
func TestDecoderPeekTokenSuite(t *testing.T) {
	yamltest.RunParallel(t, "PeekToken", nil, func(t *testing.T, c yamltest.Case) {
		for _, expand := range []bool{false, true} {
			opts := []Options{ExpandAliases(expand), AllowDuplicateKeys(true)}
			want := new(Decoder)
			want.reset(c.In, nil, opts...)
			wantTokens, wantErr := readAllTokens(want)
			d := new(Decoder)
			d.reset(c.In, nil, opts...)
			got, err := peekRead(t, d)
			if got != wantTokens || (err == nil) != (wantErr == nil) {
				t.Errorf("expand=%v: got %s (%v)\nwant %s (%v)", expand, got, err, wantTokens, wantErr)
			}
			r := NewDecoder(iotest.OneByteReader(bytes.NewReader(c.In)), opts...)
			if got2, err2 := peekRead(t, r); got2 != got || (err2 == nil) != (err == nil) {
				t.Errorf("expand=%v: reader input got %s (%v)\nwant %s (%v)", expand, got2, err2, got, err)
			}
		}
	})
}

// TestDecoderPeekTokenAllocs checks that peeking at each token does not
// allocate once warmed up.
func TestDecoderPeekTokenAllocs(t *testing.T) {
	skipAllocsUnderRace(t)
	in := []byte(`defaults: &defaults
  timeout: 30
  ratio: !!float 1
services:
  - name: "frontend"
    <<: *defaults
    ports: [80, 443]
    labels: {tier: web, team: 'platform'}
    script: |
      exec server --port=8080
...
--- second document
`)
	d := new(Decoder)
	read := func() {
		d.reset(in, nil)
		for {
			if _, err := d.PeekToken(); err != nil {
				if err != io.EOF {
					t.Fatal(err)
				}
				return
			}
			_ = d.PeekPosition()
			if _, err := d.ReadToken(); err != nil {
				t.Fatal(err)
			}
			_ = d.TokenPosition()
			_ = d.StackPosition(d.StackDepth())
		}
	}
	read()
	if n := testing.AllocsPerRun(100, read); n != 0 {
		t.Errorf("AllocsPerRun = %v, want 0", n)
	}
}
