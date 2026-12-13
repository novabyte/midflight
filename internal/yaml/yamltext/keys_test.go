// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"slices"
	"strconv"
	"testing"
)

// TestKeyStack checks which scalar keys keyStack reports as duplicates, by
// kind, tag and canonical value.
func TestKeyStack(t *testing.T) {
	var s keyStack
	s.push()
	if !s.insert(KindString, "", "a") || !s.insert(KindNumber, "", "16") || !s.insert(KindNull, "", "~") {
		t.Fatal("unique keys reported as duplicates")
	}
	for _, k := range []struct {
		kind      Kind
		tag, text string
	}{
		{KindString, "", "a"},
		{KindString, TagStr, "a"},
		{KindNumber, "", "0x10"},
		{KindNumber, "", "+16"},
		{KindNull, "", "null"},
	} {
		if s.insert(k.kind, k.tag, k.text) {
			t.Errorf("insert(%v, %q, %q) not reported as duplicate", k.kind, k.tag, k.text)
		}
	}
	if !s.insert(KindNumber, "", "16.0") || !s.insert(KindString, "", "16") || !s.insert(KindString, "!foo", "a") {
		t.Error("distinct keys reported as duplicates")
	}

	// A nested mapping has its own namespace.
	s.push()
	if !s.insert(KindString, "", "a") {
		t.Error("nested key reported as duplicate of outer key")
	}
	s.pop()
	if s.insert(KindString, "", "a") {
		t.Error("outer namespace lost after pop")
	}

	// Large mappings switch to a hash set.
	s.push()
	for i := range 100 {
		if !s.insert(KindString, "", strconv.Itoa(i)) {
			t.Fatalf("key %d reported as duplicate", i)
		}
	}
	for i := range 100 {
		if s.insert(KindString, "", strconv.Itoa(i)) {
			t.Fatalf("key %d not reported as duplicate", i)
		}
	}
	s.pop()
	s.pop()
	if len(s.buf) != 0 || len(s.ends) != 0 {
		t.Errorf("stack not empty after popping all levels")
	}
}

// TestKeyStackAllocs checks that checking the keys of small mappings does not
// allocate once warmed up.
func TestKeyStackAllocs(t *testing.T) {
	skipAllocsUnderRace(t)
	var s keyStack
	keys := []string{"alpha", "beta", "gamma", "delta"}
	run := func() {
		s.push()
		for _, k := range keys {
			s.insert(KindString, "", k)
		}
		s.pop()
	}
	run()
	if allocs := testing.AllocsPerRun(100, run); allocs > 0 {
		t.Errorf("allocs = %v, want 0", allocs)
	}
}

// TestKeyStackNestedLarge checks duplicate detection in large mappings nested
// in a large mapping.
func TestKeyStackNestedLarge(t *testing.T) {
	var s keyStack
	s.push()
	for i := range 40 {
		if !s.insert(KindString, "", "outer"+strconv.Itoa(i)) {
			t.Fatalf("outer key %d reported as duplicate", i)
		}
		s.push()
		for j := range 1000 {
			if !s.insert(KindNumber, "", strconv.Itoa(j)) {
				t.Fatalf("inner key %d reported as duplicate", j)
			}
		}
		if s.insert(KindNumber, "", "0x10") || s.insert(KindNumber, "", "999") {
			t.Fatal("inner duplicate not detected")
		}
		s.pop()
	}
	for i := range 40 {
		if s.insert(KindString, "", "outer"+strconv.Itoa(i)) {
			t.Fatalf("outer key %d not reported as duplicate after nested mappings", i)
		}
	}
	s.pop()
	if len(s.buf) != 0 || len(s.ends) != 0 || len(s.table) != 0 {
		t.Errorf("stack not empty after popping all levels")
	}
}

// TestKeyStackLargeAllocs checks that checking the keys of large nested
// mappings does not allocate once warmed up.
func TestKeyStackLargeAllocs(t *testing.T) {
	skipAllocsUnderRace(t)
	var s keyStack
	keys := make([]string, 200)
	for i := range keys {
		keys[i] = "key" + strconv.Itoa(i)
	}
	run := func() {
		s.push()
		for _, k := range keys {
			s.insert(KindString, "", k)
			s.push()
			s.insert(KindString, "", k)
			s.pop()
		}
		s.pop()
	}
	run()
	if allocs := testing.AllocsPerRun(100, run); allocs > 0 {
		t.Errorf("allocs = %v, want 0", allocs)
	}
}

// largeHashes returns the hashes of the keys of the large mappings of s,
// the only ones kept up to date.
func largeHashes(s *keyStack) []uint32 {
	var h []uint32
	for i, lv := range s.levels {
		if lv.tableSize == 0 {
			continue
		}
		end := len(s.ends)
		if i+1 < len(s.levels) {
			end = s.levels[i+1].firstKey
		}
		h = append(h, s.hashes[lv.firstKey:end]...)
	}
	return h
}

// TestKeyStackSmallAndLarge checks duplicate detection in mappings around
// largeMapping keys, nested in small and large mappings, as they grow and are
// truncated back. Keys of small mappings are not hashed.
func TestKeyStackSmallAndLarge(t *testing.T) {
	key := func(i int) string { return "k" + strconv.Itoa(i) }
	check := func(s *keyStack, name string, n int) {
		t.Helper()
		for i := range n {
			if s.insert(KindString, "", key(i)) {
				t.Errorf("%s: key %d of %d not reported as duplicate", name, i, n)
			}
		}
		// Same length and same bytes in another kind are distinct.
		if n > 0 && !s.insert(KindNumber, "", "1"+strconv.Itoa(n)) {
			t.Errorf("%s: number key reported as duplicate", name)
		}
		s.truncate(keyMark{levels: len(s.levels), keys: len(s.ends) - min(n, 1)})
		if !s.insert(KindString, "", key(n)) {
			t.Errorf("%s: new key %d reported as duplicate", name, n)
		}
		s.truncate(keyMark{levels: len(s.levels), keys: len(s.ends) - 1})
	}
	for _, outer := range []int{0, 3, largeMapping - 1, largeMapping, 40} {
		for _, n := range []int{0, 1, largeMapping - 1, largeMapping, largeMapping + 1, 2 * largeMapping, 100} {
			var s keyStack
			s.push()
			for i := range outer {
				s.insert(KindString, "", "outer"+strconv.Itoa(i))
			}
			outerHashed := len(s.hashes)
			s.push()
			for i := range n {
				if !s.insert(KindString, "", key(i)) {
					t.Fatalf("%d/%d: key %d reported as duplicate", outer, n, i)
				}
			}
			name := strconv.Itoa(outer) + "/" + strconv.Itoa(n)
			if n < largeMapping && len(s.hashes) > outerHashed {
				t.Errorf("%s: keys of a small mapping hashed: %d hashes", name, len(s.hashes))
			}
			if got, want := s.levels[1].tableSize, tableSize(n); got != want {
				t.Errorf("%s: table size %d, want %d", name, got, want)
			}
			check(&s, name, n)

			// Truncate back below largeMapping, then grow again.
			for _, keep := range []int{n, largeMapping, largeMapping - 1, 1, 0} {
				if keep > n {
					continue
				}
				m := keyMark{levels: 2, keys: s.levels[1].firstKey + keep}
				s.truncate(m)
				if got, want := s.levels[1].tableSize, tableSize(keep); got != want {
					t.Errorf("%s: after truncate to %d keys: table size %d, want %d", name, keep, got, want)
				}
				check(&s, name+" truncated", keep)
				for i := keep; i < n+largeMapping; i++ {
					if !s.insert(KindString, "", key(i)) {
						t.Fatalf("%s: regrown key %d reported as duplicate", name, i)
					}
				}
				check(&s, name+" regrown", n+largeMapping)
				s.truncate(keyMark{levels: 2, keys: s.levels[1].firstKey + n})
			}
			s.pop()
			for i := range outer {
				if s.insert(KindString, "", "outer"+strconv.Itoa(i)) {
					t.Errorf("%s: outer key %d lost", name, i)
				}
			}
			if !s.insert(KindString, "", key(0)) {
				t.Errorf("%s: inner key leaked into the outer mapping", name)
			}
		}
	}
}

// TestKeyStackTruncate checks that truncating to a mark gives the same
// state as never having made the changes since.
func TestKeyStackTruncate(t *testing.T) {
	insert := func(s *keyStack, from, to int) {
		for i := from; i < to; i++ {
			if !s.insert(KindString, "", "k"+strconv.Itoa(i)) {
				t.Fatalf("key %d reported as duplicate", i)
			}
		}
	}
	for _, before := range []int{0, 1, 15, 16, 17, 32, 33, 100} {
		for _, after := range []int{0, 1, 2, 16, 40, 200} {
			var got, want keyStack
			for _, s := range []*keyStack{&got, &want} {
				s.push()
				insert(s, 0, 3)
				s.push()
				insert(s, 0, before)
			}
			m := got.mark()
			insert(&got, before, before+after)
			got.push()
			insert(&got, 0, 20)
			if !got.canTruncate(m) {
				t.Fatalf("%d+%d: canTruncate = false", before, after)
			}
			got.truncate(m)
			if !slices.Equal(got.buf, want.buf) || !slices.Equal(got.ends, want.ends) ||
				!slices.Equal(got.table, want.table) || !slices.Equal(got.levels, want.levels) ||
				!slices.Equal(largeHashes(&got), largeHashes(&want)) {
				t.Errorf("%d+%d: truncated state differs:\ngot  %+v\nwant %+v", before, after, got, want)
			}
			// The keys of the mark are still tracked, and later ones are not.
			if before > 0 && got.insert(KindString, "", "k0") {
				t.Errorf("%d+%d: key before the mark not detected as duplicate", before, after)
			}
			if !got.insert(KindString, "", "k"+strconv.Itoa(before)) {
				t.Errorf("%d+%d: key after the mark reported as duplicate", before, after)
			}
		}
	}
}
