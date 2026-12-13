// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"errors"
	"testing"
)

// TestDecoderTokenErrors checks the positioned errors that the Decoder
// builds for the most recently read token and for the next token.
func TestDecoderTokenErrors(t *testing.T) {
	errTest := errors.New("test error")
	check := func(t *testing.T, err error, off int64, line, col int, ptr Pointer) {
		t.Helper()
		var se *SyntacticError
		if !errors.As(err, &se) || !errors.Is(err, errTest) && !errors.Is(err, errSkipEnd) {
			t.Fatalf("error = %v, want a SyntacticError", err)
		}
		if se.ByteOffset != off || se.Line != line || se.Column != col || se.YAMLPointer != ptr {
			t.Errorf("error at %d:%d:%d %q, want %d:%d:%d %q", se.ByteOffset, se.Line, se.Column, se.YAMLPointer, off, line, col, ptr)
		}
	}

	d := new(Decoder)
	d.reset([]byte("a: [1, 2]\n"), nil)
	for range 4 { // {, a, [, 1
		if _, err := d.ReadToken(); err != nil {
			t.Fatal(err)
		}
	}
	check(t, d.lastTokenError(errTest), 4, 1, 5, "/a/0")
	if k := d.PeekKind(); k != KindNumber {
		t.Fatalf("PeekKind = %v, want %v", k, KindNumber)
	}
	check(t, d.nextTokenError(errTest), 7, 1, 8, "/a/0")
	if _, err := d.ReadToken(); err != nil {
		t.Fatal(err)
	}
	if k := d.PeekKind(); k != KindEndSequence {
		t.Fatalf("PeekKind = %v, want %v", k, KindEndSequence)
	}
	check(t, d.nextTokenError(errTest), 8, 1, 9, "/a/1")
	check(t, d.SkipValue(), 8, 1, 9, "/a/1")

	// Without a peeked token, the next token is peeked.
	d.reset([]byte("[1]\n"), nil)
	if _, err := d.ReadToken(); err != nil {
		t.Fatal(err)
	}
	check(t, d.nextTokenError(errTest), 1, 1, 2, "")
}

// TestParserInvalidState checks that the parser panics in a state that
// does not exist instead of parsing on in some other state.
func TestParserInvalidState(t *testing.T) {
	d := new(Decoder)
	d.reset([]byte("[a]\n"), nil)
	p := &d.s.p
	p.frames[len(p.frames)-1].state = psFlowMapNext + 1
	defer func() {
		if recover() == nil {
			t.Error("no panic for an invalid parser state")
		}
	}()
	d.ReadToken()
}
