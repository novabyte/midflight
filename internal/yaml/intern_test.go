// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yaml

import (
	"bytes"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"unsafe"

	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// TestStringCache checks that make copies borrowed input, interns repeated
// short strings, does not intern long ones, works on a nil cache, and stays
// correct when entries collide.
func TestStringCache(t *testing.T) {
	var c stringCache
	buf := []byte("hello")
	s1 := c.make(unsafe.String(&buf[0], len(buf)))
	buf[0] = 'j' // the cached string must not alias the input
	if s1 != "hello" {
		t.Fatalf("make = %q, want hello", s1)
	}
	s2 := c.make("hello")
	if unsafe.StringData(s1) != unsafe.StringData(s2) {
		t.Error("repeated string was not interned")
	}
	long := strings.Repeat("x", maxInternLen+1)
	if l1, l2 := c.make(long), c.make(long); l1 != long || unsafe.StringData(l1) == unsafe.StringData(l2) {
		t.Error("long strings must not be interned")
	}
	if got := c.make(""); got != "" {
		t.Errorf("make(\"\") = %q", got)
	}
	var nilCache *stringCache
	if got := nilCache.make("abc"); got != "abc" {
		t.Errorf("nil cache make = %q", got)
	}
	// Colliding strings replace each other but remain correct.
	for i := range 1000 {
		s := "k" + strings.Repeat("y", i%15)
		if got := c.make(s); got != s {
			t.Fatalf("make(%q) = %q", s, got)
		}
	}
}

// TestStringCacheAllocs checks that interning saves one allocation per
// short key and value unmarshaled into an any.
func TestStringCacheAllocs(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("allocation counts are not stable")
	}
	// The same document with strings short enough to be interned, and with
	// strings too long.
	short := strings.Repeat("- {name: a, value: b}\n", 3)
	r := strings.NewReplacer("name", "name_padded_to_17", "value", "value_padded_to_1", "a", "a_padded_to_17_xx", "b", "b_padded_to_17_xx")
	long := r.Replace(short)
	allocs := func(in string) float64 {
		var v any
		if err := Unmarshal([]byte(in), &v); err != nil {
			t.Fatal(err)
		}
		return testing.AllocsPerRun(100, func() {
			var v any
			Unmarshal([]byte(in), &v)
		})
	}
	shortAllocs, longAllocs := allocs(short), allocs(long)
	// 3 entries of 2 keys and 2 values each.
	if saved := longAllocs - shortAllocs; saved < 12 {
		t.Errorf("interning saved %v allocations (%v vs %v), want 12", saved, shortAllocs, longAllocs)
	}
}

// TestStringCacheConcurrent checks that concurrent Unmarshal calls, which
// share pooled caches, give correct results.
func TestStringCacheConcurrent(t *testing.T) {
	in := []byte(benchConfigYAML)
	var want any
	if err := Unmarshal(in, &want); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				var got any
				if err := Unmarshal(in, &got); err != nil || !equalValues(got, want) {
					t.Errorf("concurrent Unmarshal mismatch: %v", err)
					return
				}
			}
		})
	}
	wg.Wait()
}

// TestStringCacheStructAllocs checks that short strings decoded into
// struct fields and typed maps are interned, through a pooled Decoder and
// through a Decoder of the caller.
func TestStringCacheStructAllocs(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("allocation counts are not stable")
	}
	// Garbage collection empties the pools.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	type strings2 struct {
		A, B string
		M    map[string]string
	}
	type ints2 struct {
		A, B int
		M    map[string]int
	}
	// The maps are allocated in both cases.
	strIn := []byte("A: short\nB: \"quoted value\"\nM: {k: v}\n")
	intIn := []byte("A: 1\nB: 2\nM: {k: 1}\n")
	var s strings2
	var n ints2
	unmarshal := func(in []byte, out any) func() {
		return func() {
			if err := Unmarshal(in, out); err != nil {
				t.Fatal(err)
			}
		}
	}
	dec := yamltext.NewDecoder(bytes.NewReader(nil))
	unmarshalDecode := func(in []byte, out any) func() {
		r := bytes.NewReader(in)
		return func() {
			r.Reset(in)
			dec.Reset(r)
			if err := UnmarshalDecode(dec, out); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, f := range map[string]func([]byte, any) func(){"Unmarshal": unmarshal, "UnmarshalDecode": unmarshalDecode} {
		f(strIn, &s)()
		f(intIn, &n)()
		s.M, n.M = nil, nil
		strAllocs := testing.AllocsPerRun(100, func() { s.M = nil; f(strIn, &s)() })
		intAllocs := testing.AllocsPerRun(100, func() { n.M = nil; f(intIn, &n)() })
		if strAllocs != intAllocs {
			t.Errorf("%s: strings allocated %v times, integers %v", name, strAllocs, intAllocs)
		}
	}
}
