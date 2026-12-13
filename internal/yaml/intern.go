// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yaml

import (
	"strings"

	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// stringCache is a small direct-mapped cache of short strings. It avoids
// allocating a Go string for every occurrence of a repeated mapping key or
// short value unmarshaled into an any, a map with string keys or a Go
// string. Caches are pooled with their contents, so unmarshaling documents
// with the same keys again allocates few strings. One goroutine at a time
// uses a cache.
type stringCache [256]string // 256 * 16 bytes = 4 KiB

// maxInternLen is the length of the longest string interned. Longer
// strings are rarely repeated and costly to compare.
const maxInternLen = 16

// make returns a string equal to s that the caller may keep. s may be
// borrowed memory (e.g. from export.TokenText). make returns the cached
// string equal to s if any, and otherwise caches a copy. A nil cache always
// copies.
func (c *stringCache) make(s string) string {
	if c == nil || len(s) == 0 || len(s) > maxInternLen {
		return strings.Clone(s) // s may be borrowed
	}
	h := uint32(len(s))
	for i := 0; i < len(s); i++ {
		h = h*31 + uint32(s[i])
	}
	h ^= h >> 16
	h ^= h >> 8
	e := &c[h&uint32(len(c)-1)]
	if *e == s {
		return *e
	}
	v := strings.Clone(s)
	*e = v
	return v
}

// decoderStringCache returns the string cache held by dec, or nil. A pooled
// Decoder keeps its cache (see keepStringCache), and a Decoder of the
// caller holds one during the outermost unmarshalDecode call.
func decoderStringCache(dec *yamltext.Decoder) *stringCache {
	sc, _ := export.DecoderCache(dec).(*stringCache)
	return sc
}

// keepStringCache gives dec, a pooled Decoder, a string cache that stays
// with it while it is pooled, so that unmarshalDecode need not get one.
func keepStringCache(dec *yamltext.Decoder) {
	if export.DecoderCache(dec) == nil {
		export.SetDecoderCache(dec, stringCachePool.get())
	}
}
