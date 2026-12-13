// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yaml

import (
	"reflect"
	"sync"
	"unsafe"
)

// Package yaml reuses scratch memory across calls with the pools in this
// file, so that a steady-state Marshal allocates nothing but its result.
// Package yamltext pools the encoders and decoders (obtained through
// export) under its own rules for their buffers.
//
// All pools follow the same rules:
//   - A value is reset when it is returned to its pool, so that it does not
//     keep the memory it refers to alive, and it must not be used after.
//   - A value is returned only on a clean exit. Callers set a done flag
//     after the calls that use the value, and the deferred put checks it,
//     so a panic leaves the value to the garbage collector: the panic
//     value may hold memory that the value lent (e.g. the address of a
//     temporary given to a method). Coders are likewise abandoned with
//     export.AbandonEncoder and export.AbandonDecoder after a panic.
//   - A slice whose backing array is larger than maxRetainedBufferSize
//     bytes is dropped, as in package yamltext.
//   - Garbage collection empties a sync.Pool, so allocation tests that
//     rely on pooling disable it.

// maxRetainedBufferSize is the size in bytes of the largest backing array
// of a slice kept in a pool.
const maxRetainedBufferSize = 64 << 10

// retainSlice reports whether a slice with capacity c of elements of the
// given size may be kept in a pool.
func retainSlice(c int, size uintptr) bool {
	return uintptr(c)*size <= maxRetainedBufferSize
}

// pool is a pool of values of type T, which are zero when first allocated.
type pool[T any] struct{ p sync.Pool }

// get returns a value from the pool, or a new zero value.
func (p *pool[T]) get() *T {
	if v, _ := p.p.Get().(*T); v != nil {
		return v
	}
	return new(T)
}

// put returns v, which the caller has reset, to the pool.
func (p *pool[T]) put(v *T) { p.p.Put(v) }

// slicePool is a pool of slices of E, held by pointer so that putting one
// back does not allocate.
type slicePool[E any] struct{ pool[[]E] }

// get returns a pointer to a slice of length n with unspecified contents.
func (p *slicePool[E]) get(n int) *[]E {
	s := p.pool.get()
	if cap(*s) < n {
		*s = make([]E, n)
	}
	*s = (*s)[:n]
	return s
}

// put zeroes the elements of *s and returns it to the pool.
func (p *slicePool[E]) put(s *[]E) {
	var e E
	if retainSlice(cap(*s), unsafe.Sizeof(e)) {
		clear(*s)
		*s = (*s)[:0]
	} else {
		*s = nil
	}
	p.pool.put(s)
}

var (
	// scratchPool holds byte buffers for temporary use within a call.
	// Callers append to (*b)[:0] and store the result back in *b before
	// returning it, so that the pool keeps the grown buffer.
	scratchPool slicePool[byte]

	// stringsPool and namedIndexPool hold the keys of a map while they are
	// sorted for deterministic output.
	stringsPool    slicePool[string]
	namedIndexPool slicePool[namedIndex]

	// stringCachePool holds string caches, whose contents are kept on
	// purpose so that the same keys are interned across calls (see
	// intern.go).
	stringCachePool pool[stringCache]

	// inlinedValuesPool holds the unknown entries collected for a
	// yamltext.Value inlined fallback field (see putInlinedValues).
	inlinedValuesPool pool[inlinedValues]
)

// Marshaling and unmarshaling need addressable temporaries, e.g. to hold
// each key and value of a Go map while it is processed (map entries are not
// addressable), and slices of them to sort map entries. Allocating them for
// every map would dominate the allocations of marshaling typed values, so
// they are pooled per Go type.

// typePools holds the typePool of each type.
var typePools sync.Map // map[reflect.Type]*typePool

// typePool pools addressable temporaries of one Go type and addressable
// slices with elements of that type.
type typePool struct {
	typ       reflect.Type
	sliceType reflect.Type // []typ
	temps     sync.Pool    // of *addressableValue of type typ
	slices    sync.Pool    // of *addressableValue of type []typ
}

// lookupTypePool returns the pools of temporaries of type t.
func lookupTypePool(t reflect.Type) *typePool {
	if p, ok := typePools.Load(t); ok {
		return p.(*typePool)
	}
	p, _ := typePools.LoadOrStore(t, &typePool{typ: t, sliceType: reflect.SliceOf(t)})
	return p.(*typePool)
}

// getTemp returns an addressable zero value of the type of the pool.
func (p *typePool) getTemp() *addressableValue {
	if v, _ := p.temps.Get().(*addressableValue); v != nil {
		return v
	}
	v := newAddressableValue(p.typ)
	return &v
}

// putTemp zeroes v and returns it to the pool.
//
// A temporary holds a value that is not addressable in the caller's data
// (a map key or value, a value in an interface, a non-pointer input), so
// that methods with pointer receivers can be called on it. A panic value
// may hold such a receiver, so callers must follow the done-flag rule
// above for putTemp and putSlice.
func (p *typePool) putTemp(v *addressableValue) {
	v.SetZero()
	p.temps.Put(v)
}

// getSlice returns an addressable slice of length n with zero elements.
// Unlike reflect.Value.Slice, changing the length of an addressable slice
// does not allocate.
func (p *typePool) getSlice(n int) *addressableValue {
	v, _ := p.slices.Get().(*addressableValue)
	if v == nil {
		nv := newAddressableValue(p.sliceType)
		v = &nv
	}
	if v.Cap() < n {
		v.Set(reflect.MakeSlice(p.sliceType, n, max(n, 8)))
	}
	v.SetLen(n)
	return v
}

// putSlice zeroes the elements of v and returns it to the pool.
func (p *typePool) putSlice(v *addressableValue) {
	if retainSlice(v.Cap(), p.typ.Size()) {
		v.Clear()
		v.SetLen(0)
	} else {
		v.SetZero()
	}
	p.slices.Put(v)
}
