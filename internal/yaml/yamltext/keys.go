// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"bytes"
	"hash/maphash"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"unsafe"
)

// keyStack tracks the canonical forms of the scalar keys of every open
// mapping to detect duplicate keys, which the YAML specification forbids.
// The Decoder and the Encoder share it.
//
// All canonical keys are stored back to back in one buffer, and each open
// mapping records where its keys begin. Small mappings are checked with a
// linear scan comparing lengths and then bytes. Large mappings lazily hash
// their keys and build an open addressing hash table of key indexes. Only
// the innermost mapping receives keys, so the hash tables of all open
// mappings are also stored back to back in one slice, and steady-state use
// does not allocate.
type keyStack struct {
	buf    []byte     // canonical keys of all open mappings, back to back
	ends   []int      // end offset of each key in buf
	table  []int32    // hash tables of large open mappings, back to back
	levels []keyLevel // one entry per open mapping

	// hashes holds the hash of each key of a large mapping, at the index
	// of the key in ends; the entries of other keys are stale. Truncating
	// ends may leave it longer, in which case insert and rehash trim it.
	hashes []uint32
}

// keyMark records the state of a keyStack, to which truncate returns.
type keyMark struct {
	levels int // number of open mappings
	keys   int // number of keys of all open mappings
}

type keyLevel struct {
	firstKey   int // index into ends of the first key of this mapping
	tableStart int // offset into table of the hash table of this mapping
	tableSize  int // size of the hash table (a power of two), or zero if none
}

// largeMapping is the number of keys after which a hash table is used.
const largeMapping = 16

// keySeed randomizes hashing to defeat inputs crafted to collide.
var keySeed = maphash.MakeSeed()

// push starts tracking a new mapping.
func (s *keyStack) push() {
	s.levels = append(s.levels, keyLevel{firstKey: len(s.ends), tableStart: len(s.table)})
}

// pop stops tracking the innermost mapping.
func (s *keyStack) pop() {
	lv := s.levels[len(s.levels)-1]
	s.levels = s.levels[:len(s.levels)-1]
	s.ends = s.ends[:lv.firstKey]
	s.hashes = s.hashes[:min(len(s.hashes), lv.firstKey)]
	s.buf = s.buf[:s.keyStart(lv.firstKey)]
	s.table = s.table[:lv.tableStart]
}

// mark records the current state, to which truncate returns.
func (s *keyStack) mark() keyMark {
	return keyMark{levels: len(s.levels), keys: len(s.ends)}
}

// canTruncate reports whether truncate can return to m: the mappings open
// at m are still open, and no key recorded at m has been removed.
func (s *keyStack) canTruncate(m keyMark) bool {
	return len(s.levels) >= m.levels && len(s.ends) >= m.keys
}

// truncate returns to the state recorded by m, which canTruncate must
// accept: mappings pushed since m are popped, and keys added since m to
// the innermost remaining mapping are removed.
func (s *keyStack) truncate(m keyMark) {
	for len(s.levels) > m.levels {
		s.pop()
	}
	if len(s.ends) == m.keys {
		return
	}
	s.ends = s.ends[:m.keys]
	s.buf = s.buf[:s.keyStart(m.keys)]
	if lv := &s.levels[len(s.levels)-1]; lv.tableSize != 0 {
		// The table indexes removed keys: rebuild it with the size that
		// insert reaches for the remaining keys.
		if size := tableSize(m.keys - lv.firstKey); size != 0 {
			s.rehash(lv, size)
		} else {
			s.table = s.table[:lv.tableStart]
			lv.tableSize = 0
		}
	}
}

// tableSize returns the size of the hash table of a mapping with n keys, or
// zero if it has none. insert creates the table once n reaches
// largeMapping, then doubles it to keep the load factor at most one half.
func tableSize(n int) int {
	if n < largeMapping {
		return 0
	}
	size := 4 * largeMapping
	for 2*n > size {
		size *= 2
	}
	return size
}

// reset removes all mappings while retaining allocated memory.
func (s *keyStack) reset() {
	s.buf = s.buf[:0]
	s.ends = s.ends[:0]
	s.hashes = s.hashes[:0]
	s.table = s.table[:0]
	s.levels = s.levels[:0]
}

// release releases the memory of s if it is too large to keep for reuse.
// The stack must be empty.
func (s *keyStack) release() {
	if cap(s.buf) > maxRetainedBufferSize {
		s.buf = nil
	}
	if cap(s.ends) > maxRetainedBufferSize/8 {
		s.ends = nil
	}
	if cap(s.hashes) > maxRetainedBufferSize/4 {
		s.hashes = nil
	}
	if cap(s.table) > maxRetainedBufferSize/4 {
		s.table = nil
	}
	if cap(s.levels) > maxRetainedBufferSize/int(unsafe.Sizeof(keyLevel{})) {
		s.levels = nil
	}
}

func (s *keyStack) keyStart(i int) int {
	if i == 0 {
		return 0
	}
	return s.ends[i-1]
}

func (s *keyStack) key(i int) []byte {
	return s.buf[s.keyStart(i):s.ends[i]]
}

// insert records a scalar key of the innermost mapping and reports whether
// it is unique within that mapping. The key is described by its resolved
// kind, its explicit tag (empty if none) and its textual content. Keys of
// different kinds or tags are never equal. Numbers are compared by value:
// 0x10 equals 16, but 16 does not equal 16.0 or !!float 16.
func (s *keyStack) insert(kind Kind, tag, text string) bool {
	return s.insertClass(kind, notNumber, tag, text)
}

// insertClass is like insert for a key whose number class is known, or
// notNumber to derive it from the tag and text.
func (s *keyStack) insertClass(kind Kind, class numberClass, tag, text string) bool {
	if len(s.levels) == 0 {
		return true
	}
	start := len(s.buf)
	s.buf = appendCanonicalKey(s.buf, kind, class, tag, text)
	key := s.buf[start:]
	lv := &s.levels[len(s.levels)-1]

	if lv.tableSize == 0 {
		prev := s.keyStart(lv.firstKey)
		for _, end := range s.ends[lv.firstKey:] {
			if end-prev == len(key) && string(s.buf[prev:end]) == string(key) {
				s.buf = s.buf[:start]
				return false
			}
			prev = end
		}
		s.ends = append(s.ends, len(s.buf))
		if len(s.ends)-lv.firstKey >= largeMapping {
			s.rehash(lv, 4*largeMapping)
		}
		return true
	}

	h := hashKey(key)
	s.hashes = s.hashes[:len(s.ends)]
	table := s.table[lv.tableStart : lv.tableStart+lv.tableSize]
	mask := uint32(lv.tableSize - 1)
	for i := h & mask; ; i = (i + 1) & mask {
		slot := table[i]
		if slot == 0 {
			table[i] = int32(len(s.ends) - lv.firstKey + 1)
			s.ends = append(s.ends, len(s.buf))
			s.hashes = append(s.hashes, h)
			if n := len(s.ends) - lv.firstKey; 2*n > lv.tableSize {
				s.rehash(lv, 2*lv.tableSize)
			}
			return true
		}
		if k := lv.firstKey + int(slot) - 1; s.hashes[k] == h && bytes.Equal(s.key(k), key) {
			s.buf = s.buf[:start]
			return false
		}
	}
}

func hashKey(key []byte) uint32 {
	return uint32(maphash.Bytes(keySeed, key))
}

// rehash replaces the hash table of the innermost mapping lv with one of
// the given size (a power of two) holding all of its keys, hashing them
// first if lv was a small mapping. The table of lv is always the last in
// s.table, since deeper mappings have been popped.
func (s *keyStack) rehash(lv *keyLevel, size int) {
	if lv.tableSize == 0 {
		h := s.hashes[:min(len(s.hashes), lv.firstKey)]
		s.hashes = slices.Grow(h, len(s.ends)-len(h))[:lv.firstKey]
		for k := lv.firstKey; k < len(s.ends); k++ {
			s.hashes = append(s.hashes, hashKey(s.key(k)))
		}
	}
	s.table = append(s.table[:lv.tableStart], make([]int32, size)...)
	lv.tableSize = size
	table := s.table[lv.tableStart:]
	mask := uint32(size - 1)
	s.hashes = s.hashes[:len(s.ends)]
	for k := lv.firstKey; k < len(s.ends); k++ {
		i := s.hashes[k] & mask
		for table[i] != 0 {
			i = (i + 1) & mask
		}
		table[i] = int32(k - lv.firstKey + 1)
	}
}

// appendCanonicalKey appends a canonical encoding of a scalar key. The
// number class of a [KindNumber] key is derived from tag and text if it is
// notNumber.
func appendCanonicalKey(dst []byte, kind Kind, class numberClass, tag, text string) []byte {
	dst = append(dst, byte(kind))
	switch tag {
	case "", "!", TagStr, TagNull, TagBool, TagInt, TagFloat:
		// The tag is implied by the kind.
	default:
		dst = append(dst, tag...)
		dst = append(dst, 0)
	}
	switch kind {
	case KindNull, KindTrue, KindFalse:
		return dst
	case KindNumber:
		if class == notNumber {
			class = numberClassOf(tag, text)
		}
		switch {
		case class.isInt():
			neg, abs, ok := parseIntegral(text, class)
			if !ok {
				return appendBigInt(append(dst, 'i'), text, class)
			}
			if neg && abs != 0 {
				dst = append(dst, '-')
			}
			return strconv.AppendUint(append(dst, 'i'), abs, 10)
		case class.isFloat():
			if f, err := parseFloatClass(text, class); err == nil {
				if math.IsNaN(f) {
					return append(dst, "fnan"...)
				}
				return strconv.AppendUint(append(dst, 'f'), math.Float64bits(f), 16)
			}
		}
	}
	return append(dst, text...)
}

// maxBigIntDigits is the number of octal or hexadecimal digits up to which
// an integer key that overflows a uint64 is converted to decimal. The
// conversion takes time quadratic in the length.
const maxBigIntDigits = 1024

// appendBigInt appends a canonical encoding of an integer s of the given
// class that overflows a uint64: its decimal digits without leading zeros,
// preceded by '-' if negative. Octal and hexadecimal integers too long to
// be converted keep their base and lower case digits instead.
func appendBigInt(dst []byte, s string, class numberClass) []byte {
	if class == intDecimal {
		if s[0] == '-' {
			dst = append(dst, '-')
		}
		return append(dst, strings.TrimLeft(strings.TrimLeft(s, "+-"), "0")...)
	}
	base := 8
	if class == intHex {
		base = 16
	}
	digits := strings.TrimLeft(s[2:], "0")
	if len(digits) > maxBigIntDigits {
		dst = append(dst, s[1])
		for i := range len(digits) {
			dst = append(dst, digits[i]|0x20) // lower case
		}
		return dst
	}
	var n big.Int
	n.SetString(digits, base)
	return n.Append(dst, 10)
}
