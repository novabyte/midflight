// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unsafe"
)

// TestWriteKey checks that keys written by writeKey, directly or through
// WriteToken, produce the same output, pointers and errors as WriteToken.
func TestWriteKey(t *testing.T) {
	names := []string{
		"a", "foo_bar", "foo bar", "1", "0x10", "true", "null", "~", "", "-", "?", ":", "-a", "a:b", "a: b",
		"a:", "#x", "x #y", "x#y", "a b ", " a", "a\nb", "a\tb", "é", "a\u2028", "a\xff", "- x", "? x",
		"{a}", "[a]", "a,b", "!a", "&a", "*a", "'a'", `"a"`, "---", "--- x", "...", "%a", "@a", "`a",
		"<<", "<<<", "<",
		strings.Repeat("k", maxImplicitKey), strings.Repeat("k", maxImplicitKey+1),
		strings.Repeat("é", maxImplicitKey/2+1),
	}
	prefixes := map[string][]Token{
		"Root":     {BeginMapping},
		"Nested":   {BeginMapping, String("p"), BeginMapping},
		"Sequence": {BeginSequence, BeginMapping},
		"Second":   {BeginMapping, String("z"), Null},
		"Flow":     {BeginMapping, String("p"), BeginMapping.WithStyle(StyleFlow)},
		"Explicit": {BeginMapping, BeginSequence, EndSequence, Int(1)},
	}
	optionSets := [][]Options{
		nil,
		{FlowStyle(true)},
		{WithIndent(4), IndentlessSequences(true)},
		{AllowInvalidUTF8(true)},
		{AllowDuplicateKeys(true)},
	}
	for pname, prefix := range prefixes {
		for i, opts := range optionSets {
			for _, name := range names {
				for _, unique := range []bool{false, true} {
					label := fmt.Sprintf("%s/%d/%q/unique=%v", pname, i, name, unique)
					var want, got bytes.Buffer
					ew, eg := NewEncoder(&want, opts...), NewEncoder(&got, opts...)
					for _, tok := range prefix {
						ew.WriteToken(tok)
						eg.WriteToken(tok)
					}
					plain := plainKey(name)
					errw := ew.WriteToken(String(name))
					errg := eg.writeKey(name, unique, plain)
					if fmt.Sprint(errg) != fmt.Sprint(errw) {
						t.Errorf("%s: writeKey error = %v, want %v", label, errg, errw)
						continue
					}
					if eg.StackPointer() != ew.StackPointer() || eg.OutputOffset() != ew.OutputOffset() {
						t.Errorf("%s: StackPointer, OutputOffset = %q, %d; want %q, %d",
							label, eg.StackPointer(), eg.OutputOffset(), ew.StackPointer(), ew.OutputOffset())
					}
					if errw != nil {
						continue
					}
					ew.WriteToken(Int(1))
					eg.WriteToken(Int(1))
					if !unique {
						// A second equal key is a duplicate.
						errw = ew.WriteToken(String(name))
						errg = eg.writeKey(name, false, plain)
						if fmt.Sprint(errg) != fmt.Sprint(errw) {
							t.Errorf("%s: second writeKey error = %v, want %v", label, errg, errw)
							continue
						}
						if errw == nil {
							ew.WriteToken(Int(2))
							eg.WriteToken(Int(2))
						}
					}
					for range prefix {
						kind, _ := ew.StackIndex(ew.StackDepth())
						ew.WriteToken(Token{kind: kind + 2})
						eg.WriteToken(Token{kind: kind + 2})
					}
					if got.String() != want.String() {
						t.Errorf("%s:\n got %q\nwant %q", label, got.String(), want.String())
					}
				}
			}
		}
	}
}

// TestPlainKey checks that a name accepted by plainKey is written as a
// plain implicit key.
func TestPlainKey(t *testing.T) {
	for _, name := range []string{"a", "foo bar", "-a", "a:b", "x#y", "é", "-", "?", ":", "a:"} {
		if !plainKey(name) {
			t.Errorf("plainKey(%q) = false", name)
		}
		var buf bytes.Buffer
		e := NewEncoder(&buf)
		e.WriteToken(BeginMapping)
		e.WriteToken(String(name))
		e.WriteToken(Int(1))
		e.WriteToken(EndMapping)
		if want := name + ": 1\n"; buf.String() != want {
			t.Errorf("WriteToken(%q) wrote %q, want %q", name, buf.String(), want)
		}
	}
	for _, name := range []string{"", "1", "true", "null", "~", "a: b", "#x", "x #y", " a", "a ", "a\nb", "a\xff", "'a'", "---",
		strings.Repeat("k", maxImplicitKey+1)} {
		if plainKey(name) {
			t.Errorf("plainKey(%q) = true", name)
		}
	}
}

// TestWriteKeyLimit checks that the output limit applies to keys written
// directly, leaving the state unchanged.
func TestWriteKeyLimit(t *testing.T) {
	for limit := int64(1); limit < 20; limit++ {
		var want, got bytes.Buffer
		ew, eg := NewEncoder(&want, WithByteLimit(limit)), NewEncoder(&got, WithByteLimit(limit))
		for _, e := range []*Encoder{ew, eg} {
			e.WriteToken(BeginMapping)
			e.WriteToken(String("a"))
			e.WriteToken(Null)
		}
		errw := ew.WriteToken(String("abcdef"))
		errg := eg.writeKey("abcdef", true, true)
		if fmt.Sprint(errg) != fmt.Sprint(errw) {
			t.Errorf("limit %d: writeKey error = %v, want %v", limit, errg, errw)
		}
		if errg != nil && !errors.Is(errg, ErrByteLimit) {
			t.Errorf("limit %d: writeKey error = %v, want ErrByteLimit", limit, errg)
		}
		if eg.OutputOffset() != ew.OutputOffset() || eg.StackPointer() != ew.StackPointer() {
			t.Errorf("limit %d: state differs after writeKey", limit)
		}
		for _, e := range []*Encoder{ew, eg} {
			e.WriteToken(Null)
			e.WriteToken(EndMapping)
		}
		if got.String() != want.String() {
			t.Errorf("limit %d: got %q, want %q", limit, got.String(), want.String())
		}
	}
}

// TestWriteKeyRollback checks that rolling back an entry whose key was
// written as unique produces the same output and state as never having
// written it, and that the key may be written again.
func TestWriteKeyRollback(t *testing.T) {
	for _, flow := range []bool{false, true} {
		for _, n := range []int{0, 1, 20} {
			for _, plain := range []bool{false, true} {
				var want, got bytes.Buffer
				opts := []Options{FlowStyle(flow)}
				ew, eg := NewEncoder(&want, opts...), NewEncoder(&got, opts...)
				for _, e := range []*Encoder{ew, eg} {
					e.WriteToken(BeginSequence)
					e.WriteToken(BeginMapping)
					for i := range n {
						e.writeKey(fmt.Sprint("k", i), true, plain)
						e.WriteToken(Int(int64(i)))
					}
				}
				c, err := eg.checkpoint()
				if err != nil || !c.valid {
					t.Fatalf("checkpoint = %v, %v", c.valid, err)
				}
				eg.writeKey("dropped", true, plain)
				eg.WriteToken(BeginMapping)
				eg.writeKey("x", true, plain)
				eg.WriteToken(Null)
				eg.WriteToken(EndMapping)
				if !eg.rollback(&c) {
					t.Fatal("rollback failed")
				}
				if eg.StackPointer() != ew.StackPointer() {
					t.Errorf("StackPointer = %q, want %q", eg.StackPointer(), ew.StackPointer())
				}
				for _, e := range []*Encoder{ew, eg} {
					if err := e.writeKey("dropped", false, plain); err != nil {
						t.Fatalf("writeKey after rollback: %v", err)
					}
					e.WriteToken(String("again"))
					e.WriteToken(EndMapping)
					e.WriteToken(EndSequence)
				}
				if got.String() != want.String() {
					t.Errorf("flow=%v n=%d plain=%v:\n got %q\nwant %q", flow, n, plain, got.String(), want.String())
				}
			}
		}
	}
}

// TestTrustKeys checks the hooks that let the caller detect the duplicate
// keys of a mapping in place of the Decoder.
func TestTrustKeys(t *testing.T) {
	var ex export
	newDecoder := func(in string, opts ...Options) *Decoder {
		return NewDecoder(strings.NewReader(in), opts...)
	}
	// errorOf returns the error that an ordinary Decoder reports for in.
	errorOf := func(in string) error { return readAll(newDecoder(in)) }

	t.Run("NotApplicable", func(t *testing.T) {
		d := newDecoder("{a: {b: 1}}", AllowDuplicateKeys(true))
		d.ReadToken()
		if ex.TrustKeys(d) {
			t.Error("TrustKeys with AllowDuplicateKeys = true")
		}
		d = newDecoder("{a: {b: 1}}")
		if ex.TrustKeys(d) {
			t.Error("TrustKeys before any token = true")
		}
		d.ReadToken()
		d.ReadToken()
		if ex.TrustKeys(d) {
			t.Error("TrustKeys after a key = true")
		}
		d = newDecoder("[[]]")
		d.ReadToken()
		if ex.TrustKeys(d) {
			t.Error("TrustKeys after a sequence start = true")
		}
		if ex.TrustKeys(new(Decoder)) {
			t.Error("TrustKeys on a zero Decoder = true")
		}
	})

	t.Run("Trusted", func(t *testing.T) {
		d := newDecoder("{a: 1, a: 2, n: {b: 1, b: 2}}")
		d.ReadToken()
		if !ex.TrustKeys(d) {
			t.Fatal("TrustKeys = false")
		}
		// Duplicates are left to the caller, except in nested mappings.
		if err, want := readAll(d), errorOf("{a: 1, x: 2, n: {b: 1, b: 2}}"); err.Error() != want.Error() {
			t.Errorf("error = %v, want %v", err, want)
		}
		// The parent of a trusted mapping still checks its keys.
		d = newDecoder("{m: {a: 1, a: 2}, m: 3}")
		d.ReadToken()
		d.ReadToken()
		d.ReadToken()
		if !ex.TrustKeys(d) {
			t.Fatal("TrustKeys = false")
		}
		if err, want := readAll(d), errorOf("{m: {a: 1, b: 2}, m: 3}"); err.Error() != want.Error() {
			t.Errorf("error = %v, want %v", err, want)
		}
	})

	t.Run("CheckKey", func(t *testing.T) {
		for _, in := range []string{
			"{x: 1, !t x: 2, a: 3, !t x: 4}",
			"x: 1\n!t x: 2\na: 3\n!t x: 4\n",
			"&k !t x: 1\na: 2\n*k : 3\n",
			"{0x10: 1, a: 2, 16: 3}",
		} {
			want := errorOf(in)
			d := newDecoder(in)
			d.ReadToken()
			if !ex.TrustKeys(d) {
				t.Fatal("TrustKeys = false")
			}
			var err error
			for err == nil {
				var tok Token
				if tok, err = d.ReadToken(); err != nil {
					break
				}
				if tok.Kind() == KindEndMapping {
					break
				}
				if text, _ := tok.text(); text != "a" { // "a" is left to the caller
					err = ex.CheckKey(d, tok)
				}
				if err == nil {
					err = d.SkipValue()
				}
			}
			var se, sw *SyntacticError
			if !errors.As(err, &se) || !errors.As(want, &sw) || !sameSyntacticError(se, sw) {
				t.Errorf("%q: CheckKey error = %#v, want %#v", in, err, want)
			}
			if _, err2 := d.ReadToken(); err2 != err {
				t.Errorf("%q: error after CheckKey = %v, want it sticky", in, err2)
			}
		}
	})

	t.Run("DuplicateKeyError", func(t *testing.T) {
		in := "a: 1\nb: {c: 2}\na: 3\n"
		want := errorOf(in)
		d := newDecoder(in)
		d.ReadToken()
		ex.TrustKeys(d)
		for range 7 {
			d.ReadToken()
		}
		tok, err := d.ReadToken()
		if err != nil || tok.String() != "a" {
			t.Fatalf("ReadToken = %v, %v", tok, err)
		}
		err = ex.DuplicateKeyError(d, tok)
		var se, sw *SyntacticError
		if !errors.As(err, &se) || !errors.As(want, &sw) || !sameSyntacticError(se, sw) {
			t.Errorf("DuplicateKeyError = %#v, want %#v", err, want)
		}
		if _, err2 := d.ReadToken(); err2 != err {
			t.Errorf("error after DuplicateKeyError = %v, want it sticky", err2)
		}
	})
}

func sameSyntacticError(x, y *SyntacticError) bool {
	return x.ByteOffset == y.ByteOffset && x.Line == y.Line && x.Column == y.Column &&
		x.YAMLPointer == y.YAMLPointer && x.Error() == y.Error() && errors.Is(x, ErrDuplicateKey) == errors.Is(y, ErrDuplicateKey)
}

// TestEncoderIndirect checks that the counter behind export.EncoderIndirect
// starts at zero and is cleared when the Encoder is reset.
func TestEncoderIndirect(t *testing.T) {
	e := NewEncoder(new(bytes.Buffer))
	n := (export{}).EncoderIndirect(e)
	if *n != 0 {
		t.Fatalf("new Encoder: count = %d, want 0", *n)
	}
	*n = 5
	e.Reset(new(bytes.Buffer))
	if *n != 0 {
		t.Errorf("after Reset: count = %d, want 0", *n)
	}
}

// TestAbandonDecoder checks that an abandoned Decoder never writes again the
// memory it lent: the parser's scratch, the reader input, the alias arena and
// the ReadValue buffer. Every read fails until the Decoder is reset.
func TestAbandonDecoder(t *testing.T) {
	read := func(d *Decoder) (lent [][]byte) {
		t.Helper()
		for range 8 { // up to the value of d
			tok, err := d.ReadToken()
			if err != nil {
				t.Fatal(err)
			}
			if s, ok := tok.text(); ok && len(s) > 0 {
				lent = append(lent, unsafe.Slice(unsafe.StringData(s), len(s)))
			}
		}
		v, err := d.ReadValue()
		if err != nil {
			t.Fatal(err)
		}
		return append(lent, v)
	}
	d := NewDecoder(strings.NewReader("a: &x \"esc\\taped\"\nb: *x\nc: plain-text\nd: [vv, ww]\n"))
	lent := read(d)
	var want []string
	for _, b := range lent {
		want = append(want, string(b))
	}
	(export{}).AbandonDecoder(d)
	for range 2 {
		if _, err := d.ReadToken(); err != errAbandoned {
			t.Errorf("ReadToken after abandon: %v, want %v", err, errAbandoned)
		}
		if k := d.PeekKind(); k != KindInvalid {
			t.Errorf("PeekKind after abandon = %v, want KindInvalid", k)
		}
		if _, err := d.ReadValue(); err != errAbandoned {
			t.Errorf("ReadValue after abandon: %v, want %v", err, errAbandoned)
		}
		if err := d.SkipValue(); err != errAbandoned {
			t.Errorf("SkipValue after abandon: %v, want %v", err, errAbandoned)
		}
		d.PeekPosition()
		d.TokenPosition()
		d.StackPointer()
	}
	for range 3 {
		d.Reset(strings.NewReader("a: &x \"ESC\\tAPED\"\nb: *x\nc: PLAIN-TEXT\nd: [VV, WW]\n"))
		read(d)
	}
	for i, b := range lent {
		if string(b) != want[i] {
			t.Errorf("memory lent before abandon changed: %q, want %q", b, want[i])
		}
	}
}
