// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2020 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

package yamltext

import (
	"bytes"
	"io"
	"math/bits"
	"sync"
)

// Pools of encoders and decoders that the yaml package uses through
// export.go. Buffered coders work on in-memory byte slices, streaming
// coders on an io.Reader or io.Writer.

// maxRetainedBufferSize is the largest scratch buffer kept in a pool.
// Larger buffers are released so as not to pin much memory.
const maxRetainedBufferSize = 64 << 10

var (
	// Buffered encoders own their output buffer, which can grow as large as
	// the largest output. It is retained according to bufferStats.
	bufferedEncoderPool = sync.Pool{New: func() any { return new(Encoder) }}

	// Streaming encoders only buffer output before flushing it to the
	// writer, so large buffers are not expected and not retained.
	streamingEncoderPool = sync.Pool{New: func() any { return new(Encoder) }}

	// Encoders for a *bytes.Buffer write into its memory directly and
	// release it when pooled, so they are kept apart from streaming
	// encoders, which keep their own buffer.
	bytesBufferEncoderPool = sync.Pool{New: func() any { return new(Encoder) }}

	bufferedDecoderPool  = sync.Pool{New: func() any { return new(Decoder) }}
	streamingDecoderPool = sync.Pool{New: func() any { return new(Decoder) }}
)

// bufferStats tracks how well a pooled output buffer is used, so buffers of
// any size are reused while well used, but a long run of small outputs
// does not keep a large buffer alive.
//
// A buffer up to smallBufferSize is always kept. A larger buffer is kept
// while its output fills at least a quarter of it; after maxStrikes
// consecutive outputs below that, it is dropped. The worst case use of a
// kept large buffer is therefore 25% / (1 + maxStrikes) = 5%.
type bufferStats struct {
	strikes int // consecutive under-utilized outputs
	lastLen int // output length when the buffer was dropped, to size the next
}

const (
	smallBufferSize = 4 << 10
	maxStrikes      = 4
)

// keep records the use of a buffer of capacity c holding n bytes of output
// and reports whether to keep the buffer.
func (st *bufferStats) keep(n, c int) bool {
	switch {
	case c <= smallBufferSize || n >= c/4:
		st.strikes = 0
		return true
	case st.strikes < maxStrikes:
		st.strikes++
		return true
	default:
		st.strikes = 0
		st.lastLen = n
		return false
	}
}

// newSize returns the capacity of a new buffer, rounded up to a power of
// two (which matches the size classes of the allocator) and at least 64.
func (st *bufferStats) newSize() int {
	return 1 << bits.Len(uint(st.lastLen|63))
}

func getBufferedEncoder(opts ...Options) *Encoder {
	e := bufferedEncoderPool.Get().(*Encoder)
	b := e.bytes()
	if b == nil {
		b = make([]byte, 0, e.s.bufStats.newSize())
	}
	e.reset(b[:0], nil, opts...)
	return e
}

func putBufferedEncoder(e *Encoder) {
	b := e.bytes()
	if !e.s.bufStats.keep(len(b), cap(b)) {
		b = nil
	}
	e.reset(b[:0], nil)
	bufferedEncoderPool.Put(e)
}

func getStreamingEncoder(w io.Writer, opts ...Options) *Encoder {
	pool := &streamingEncoderPool
	if _, ok := w.(*bytes.Buffer); ok {
		pool = &bytesBufferEncoderPool
	}
	e := pool.Get().(*Encoder)
	e.reset(nil, w, opts...)
	return e
}

func putStreamingEncoder(e *Encoder) {
	pool := &streamingEncoderPool
	if _, ok := e.s.wr.(*bytes.Buffer); ok {
		pool = &bytesBufferEncoderPool
	}
	e.reset(nil, nil) // releases the writer and any aliased memory
	pool.Put(e)
}

func getBufferedDecoder(b []byte, opts ...Options) *Decoder {
	d := bufferedDecoderPool.Get().(*Decoder)
	d.reset(b, nil, opts...)
	return d
}

func putBufferedDecoder(d *Decoder) {
	d.reset(nil, nil)
	if cap(d.valueBuf) > maxRetainedBufferSize {
		d.valueBuf = nil
	}
	bufferedDecoderPool.Put(d)
}

func getStreamingDecoder(r io.Reader, opts ...Options) *Decoder {
	if _, ok := r.(*bytes.Buffer); ok {
		d := new(Decoder)
		d.reset(nil, r, opts...)
		return d
	}
	d := streamingDecoderPool.Get().(*Decoder)
	d.reset(nil, r, opts...)
	return d
}

func putStreamingDecoder(d *Decoder) {
	d.reset(nil, nil)
	if cap(d.valueBuf) > maxRetainedBufferSize {
		d.valueBuf = nil
	}
	streamingDecoderPool.Put(d)
}
