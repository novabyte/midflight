// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yaml

import (
	"reflect"
	"testing"
)

// TestSlicePoolRetention checks that put clears and keeps a slice of at
// most maxRetainedBufferSize bytes, and drops a larger one.
func TestSlicePoolRetention(t *testing.T) {
	var p slicePool[string]
	s := p.get(3)
	if len(*s) != 3 {
		t.Fatalf("len = %d, want 3", len(*s))
	}
	copy(*s, []string{"a", "b", "c"})
	p.put(s)
	if len(*s) != 0 || cap(*s) < 3 {
		t.Errorf("small slice not retained: len %d, cap %d", len(*s), cap(*s))
	}
	if got := (*s)[:3]; got[0] != "" || got[1] != "" || got[2] != "" {
		t.Errorf("retained slice not cleared: %q", got)
	}

	n := maxRetainedBufferSize/16 + 1 // a string header is 16 bytes
	s = p.get(n)
	p.put(s)
	if *s != nil {
		t.Errorf("slice of %d strings retained, want it released", n)
	}

	var b slicePool[byte]
	bp := b.get(0)
	*bp = append(*bp, make([]byte, maxRetainedBufferSize)...)
	b.put(bp)
	if cap(*bp) < maxRetainedBufferSize {
		t.Errorf("buffer of %d bytes released, want it retained", maxRetainedBufferSize)
	}
	*bp = append(*bp, make([]byte, maxRetainedBufferSize+1)...)
	b.put(bp)
	if *bp != nil {
		t.Errorf("buffer of %d bytes retained, want it released", maxRetainedBufferSize+1)
	}
}

// TestTypePool checks that a type has one pool, whose temporaries and
// slices are settable and are zeroed when put back, and that a slice over
// maxRetainedBufferSize bytes is dropped.
func TestTypePool(t *testing.T) {
	p := lookupTypePool(reflect.TypeFor[*int]())
	if p2 := lookupTypePool(reflect.TypeFor[*int]()); p2 != p {
		t.Error("lookupTypePool returned different pools for the same type")
	}

	v := p.getTemp()
	if v.Type() != reflect.TypeFor[*int]() || !v.IsNil() || !v.CanSet() {
		t.Fatalf("getTemp = %v of type %v, want a settable nil *int", v.Value, v.Type())
	}
	v.Set(reflect.ValueOf(new(int)))
	p.putTemp(v)
	if !v.IsNil() {
		t.Error("putTemp did not zero the temporary")
	}

	s := p.getSlice(4)
	if s.Len() != 4 || s.Type() != reflect.TypeFor[[]*int]() {
		t.Fatalf("getSlice(4) = %v of type %v", s.Value, s.Type())
	}
	s.Index(3).Set(reflect.ValueOf(new(int)))
	p.putSlice(s)
	if s.Len() != 0 || s.Cap() < 4 || !s.Slice(0, 4).Index(3).IsNil() {
		t.Error("putSlice did not keep and clear the slice")
	}

	n := maxRetainedBufferSize/int(p.typ.Size()) + 1
	s = p.getSlice(n)
	p.putSlice(s)
	if s.Cap() != 0 {
		t.Errorf("slice of %d pointers retained, want it released", n)
	}
}
