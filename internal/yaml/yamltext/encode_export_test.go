// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"bytes"
	"strconv"
	"testing"
)

// TestEncoderRollback checks that rolling back a mapping entry produces
// the same output and state as never having written it.
func TestEncoderRollback(t *testing.T) {
	values := map[string][]Token{
		"scalar":   {String("v")},
		"mapping":  {BeginMapping, String("a"), BeginSequence, Int(1), EndSequence, EndMapping},
		"empty":    {BeginMapping, EndMapping},
		"sequence": {BeginSequence, String("x"), EndSequence},
	}
	for _, flow := range []bool{false, true} {
		for _, n := range []int{0, 1, 15, 20, 32} { // entries before the rolled back one
			for name, val := range values {
				t.Run(strconv.FormatBool(flow)+"/"+strconv.Itoa(n)+"/"+name, func(t *testing.T) {
					opts := []Options{FlowStyle(flow)}
					var want, got bytes.Buffer
					ew, eg := NewEncoder(&want, opts...), NewEncoder(&got, opts...)
					write := func(e *Encoder, toks ...Token) {
						t.Helper()
						for _, tok := range toks {
							if err := e.WriteToken(tok); err != nil {
								t.Fatal(err)
							}
						}
					}
					for _, e := range []*Encoder{ew, eg} {
						write(e, BeginSequence, BeginMapping)
						for i := range n {
							write(e, String("k"+strconv.Itoa(i)), Int(int64(i)))
						}
					}

					c, err := eg.checkpoint()
					if err != nil || !c.valid {
						t.Fatalf("checkpoint = %v, %v", c.valid, err)
					}
					write(eg, String("dropped"))
					start := eg.OutputOffset()
					write(eg, val...)
					if eg.OutputOffset() == start {
						t.Fatal("the value wrote no output")
					}
					if !eg.rollback(&c) {
						t.Fatal("rollback failed")
					}
					if eg.StackPointer() != ew.StackPointer() {
						t.Errorf("StackPointer = %q, want %q", eg.StackPointer(), ew.StackPointer())
					}

					// Earlier keys are still tracked for duplicates.
					if n > 0 {
						if err := eg.WriteToken(String("k" + strconv.Itoa(n-1))); err == nil {
							t.Error("duplicate key after rollback was not detected")
						}
					}

					// The rolled back key may be written again.
					for _, e := range []*Encoder{ew, eg} {
						write(e, String("dropped"), String("again"), String("k0x"), Null, EndMapping, EndSequence)
					}
					if got.String() != want.String() {
						t.Errorf("got  %q\nwant %q", got.String(), want.String())
					}
				})
			}
		}
	}
}

// TestEncoderRollbackInvalid checks that a checkpoint not taken before a
// mapping key cannot be rolled back, and that a rollback fails once the nesting
// has changed.
func TestEncoderRollbackInvalid(t *testing.T) {
	e := NewEncoder(new(bytes.Buffer))
	if c, _ := e.checkpoint(); c.valid || e.rollback(&c) {
		t.Error("checkpoint at the top level must be invalid")
	}
	e.WriteToken(BeginMapping)
	e.WriteToken(String("a"))
	if c, _ := e.checkpoint(); c.valid {
		t.Error("checkpoint before a mapping value must be invalid")
	}
	e.WriteToken(Null)
	c, _ := e.checkpoint()
	e.WriteToken(String("b"))
	e.WriteToken(BeginSequence)
	if e.rollback(&c) {
		t.Error("rollback within a nested collection must fail")
	}
}
