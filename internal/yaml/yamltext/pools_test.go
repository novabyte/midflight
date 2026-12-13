// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"bytes"
	"io"
	"strconv"
	"strings"
	"testing"
	"unsafe"
)

// TestBufferStats checks when bufferStats keeps or drops a buffer.
func TestBufferStats(t *testing.T) {
	var st bufferStats
	// Small buffers are always kept.
	for range 10 {
		if !st.keep(0, smallBufferSize) {
			t.Fatal("small buffer was dropped")
		}
	}
	// Large, well utilized buffers are kept.
	for range 10 {
		if !st.keep(1<<20/4, 1<<20) {
			t.Fatal("well utilized buffer was dropped")
		}
	}
	// Large, under-utilized buffers are dropped after maxStrikes+1 uses.
	for i := range maxStrikes {
		if !st.keep(100, 1<<20) {
			t.Fatalf("buffer dropped after %d strikes", i+1)
		}
	}
	if st.keep(100, 1<<20) {
		t.Fatal("under-utilized buffer was kept")
	}
	if got := st.newSize(); got != 128 {
		t.Errorf("newSize = %d, want 128", got)
	}
	// A well utilized use resets the strikes.
	st.keep(100, 1<<20)
	st.keep(1<<20, 1<<20)
	for range maxStrikes {
		if !st.keep(100, 1<<20) {
			t.Fatal("strikes were not reset")
		}
	}
}

// TestPooledEncoderRetainsLargeBuffer checks that a pooled buffered encoder
// keeps its large output buffer, so writing the same output again does not
// allocate.
func TestPooledEncoderRetainsLargeBuffer(t *testing.T) {
	if raceEnabled {
		t.Skip("sync.Pool drops items randomly under the race detector")
	}
	item := String(strings.Repeat("x", 30))
	write := func() {
		e := getBufferedEncoder()
		e.WriteToken(BeginSequence)
		for range 5000 {
			e.WriteToken(item)
		}
		e.WriteToken(EndSequence)
		putBufferedEncoder(e)
	}
	write()
	if allocs := testing.AllocsPerRun(10, write); allocs > 0 {
		t.Errorf("writing a large output with a pooled encoder allocated %v times, want 0", allocs)
	}
}

// TestPooledStreamingEncoderBytesBuffer checks that pooling a streaming encoder
// drops its bytes.Buffer after flushing the output to it.
func TestPooledStreamingEncoderBytesBuffer(t *testing.T) {
	var bb bytes.Buffer
	e := getStreamingEncoder(&bb)
	e.WriteToken(String("a"))
	putStreamingEncoder(e)
	if e.s.wr != nil || e.s.buf != nil {
		t.Error("pooled encoder retains the bytes.Buffer")
	}
	if bb.String() != "a\n" {
		t.Errorf("output = %q", bb.String())
	}
}

// TestCoderBufferCaps checks that coders reset for reuse, as when put back
// into a pool, release scratch buffers larger than maxRetainedBufferSize
// and keep smaller ones.
func TestCoderBufferCaps(t *testing.T) {
	const large = maxRetainedBufferSize + 1
	big := func() []byte { return make([]byte, 0, large) }

	var e Encoder
	e.reset(nil, nil)
	e.WriteToken(BeginMapping)
	for i := range 10000 {
		e.WriteToken(String("key" + strconv.Itoa(i)).WithAnchor("a" + strconv.Itoa(i)))
		e.WriteToken(Null)
	}
	e.WriteToken(String(strings.Repeat("k", large)))
	for range 2000 {
		e.WriteToken(BeginSequence)
	}
	e.s.valSave, e.s.textBuf, e.s.fixBuf = big(), big(), big()
	e.reset(nil, nil)
	s := &e.s
	for name, c := range map[string]int{
		"names": cap(s.names), "valSave": cap(s.valSave), "textBuf": cap(s.textBuf), "fixBuf": cap(s.fixBuf),
		"keys.buf": cap(s.keys.buf), "keys.ends": 8 * cap(s.keys.ends), "keys.hashes": 4 * cap(s.keys.hashes),
		"keys.table": 4 * cap(s.keys.table), "frames": cap(s.frames) * int(unsafe.Sizeof(encFrame{})),
		"anchors.buf": cap(s.anchors.buf), "anchors.ends": 8 * cap(s.anchors.ends), "anchors.table": 4 * cap(s.anchors.table),
	} {
		if c > maxRetainedBufferSize {
			t.Errorf("Encoder retains %s of %d bytes", name, c)
		}
	}

	// Small buffers are kept.
	e.WriteToken(BeginMapping)
	e.WriteToken(String("k"))
	e.WriteToken(Int(1))
	e.WriteToken(EndMapping)
	names, frames := cap(s.names), cap(s.frames)
	e.reset(nil, nil)
	if cap(s.names) != names || cap(s.frames) != frames || names == 0 {
		t.Errorf("Encoder released small buffers")
	}

	var d Decoder
	var in strings.Builder
	in.WriteString("%TAG !e! tag:e.com,2000:\n---\nx: &r0 [1]\nbig: &r\n")
	for i := range 10000 {
		in.WriteString("  k" + strconv.Itoa(i) + ": [*r0, !e!x " + strings.Repeat("v", 10) + "]\n")
	}
	in.WriteString("y: *r\n")
	in.WriteString("deep: " + strings.Repeat("[", 3000) + strings.Repeat("]", 3000) + "\n")
	d.reset([]byte(in.String()), nil, WithDepthLimit(10000))
	if _, err := readAllTokens(&d); err != nil {
		t.Fatal(err)
	}
	d.s.p.scratch, d.s.p.fixBuf, d.s.p.tagBuf = big(), big(), big()
	d.reset(nil, nil)
	ds := &d.s
	for name, c := range map[string]int{
		"names": cap(ds.names), "tokens": cap(ds.tokens) * int(unsafe.Sizeof(stackEntry{})),
		"keys.buf": cap(ds.keys.buf), "keys.ends": 8 * cap(ds.keys.ends), "keys.table": 4 * cap(ds.keys.table),
		"arena": cap(ds.arena) * int(unsafe.Sizeof(arenaToken{})), "arenaBuf": cap(ds.arenaBuf),
		"aliasRefs": 8 * cap(ds.aliasRefs), "lazy": cap(ds.lazy) * int(unsafe.Sizeof(lazyAnchor{})),
		"frames": cap(ds.p.frames) * int(unsafe.Sizeof(frame{})), "scratch": cap(ds.p.scratch),
		"fixBuf": cap(ds.p.fixBuf), "tagBuf": cap(ds.p.tagBuf),
	} {
		if c > maxRetainedBufferSize {
			t.Errorf("Decoder retains %s of %d bytes", name, c)
		}
	}
}

// catchPanic calls f and returns the value of its panic, or nil.
func catchPanic(f func()) (r any) {
	defer func() { r = recover() }()
	f()
	return nil
}

// panicWriter is an io.Writer that panics with the bytes it is given.
type panicWriter struct{}

func (panicWriter) Write(b []byte) (int, error) { panic(b) }

// panicReader is an io.Reader that returns first, then panics with the
// slice it is given, holding text.
type panicReader struct {
	first, text string
	calls       int
}

func (r *panicReader) Read(p []byte) (int, error) {
	r.calls++
	if r.calls == 1 {
		return copy(p, r.first), nil
	}
	panic(p[:copy(p, r.text)])
}

// TestWriterPanicBuffer checks that the output buffer that a writer
// panicked with is never written again by the Encoder once reset: a
// panic value may hold it.
func TestWriterPanicBuffer(t *testing.T) {
	e := NewEncoder(panicWriter{})
	r := catchPanic(func() { e.WriteToken(String("boom-aaaaaaaaaa")) })
	b, ok := r.([]byte)
	if !ok {
		t.Fatalf("recovered %T %v, want the bytes given to the writer", r, r)
	}
	want := string(b)
	for range 3 {
		e.Reset(struct{ io.Writer }{io.Discard})
		if err := e.WriteToken(String("zzzz-SECRET-OTH")); err != nil {
			t.Fatal(err)
		}
	}
	if string(b) != want {
		t.Errorf("panic value changed by later writes:\n got %q\nwant %q", b, want)
	}
}

// TestReaderPanicBuffer checks that the input buffer that a reader
// panicked with is never written again by the Decoder, once reset or used
// again: a panic value may hold it.
func TestReaderPanicBuffer(t *testing.T) {
	d := NewDecoder(&panicReader{first: "a: [\n", text: "boom-aaaaaaaaaa"})
	r := catchPanic(func() {
		for {
			if _, err := d.ReadToken(); err != nil {
				return
			}
		}
	})
	b, ok := r.([]byte)
	if !ok {
		t.Fatalf("recovered %T %v, want the bytes given to the reader", r, r)
	}
	want := string(b)
	d.ReadToken() // used again without Reset
	for range 3 {
		d.Reset(strings.NewReader("a: [\n  zzzz-SECRET-OTH]\n"))
		for {
			if _, err := d.ReadToken(); err != nil {
				if err != io.EOF {
					t.Fatal(err)
				}
				break
			}
		}
	}
	if string(b) != want {
		t.Errorf("panic value changed by later reads:\n got %q\nwant %q", b, want)
	}
}
