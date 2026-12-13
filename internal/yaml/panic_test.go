// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yaml

import (
	"bytes"
	"errors"
	"io"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// Tests of panics in user code (methods, functions, readers) that unwind
// through package yaml: the pools, the coders of the caller, and the memory
// that the panic value may hold.

// catchPanic calls f and returns the value of its panic, or nil.
func catchPanic(f func()) (r any) {
	defer func() { r = recover() }()
	f()
	return nil
}

// errBoom is the value of the deliberate panics that hold no input.
var errBoom = errors.New("boom")

// panicText is a text type whose methods panic on text starting with
// "boom": UnmarshalText with the bytes it was given, and MarshalText with
// errBoom.
type panicText struct{ S string }

func (p *panicText) UnmarshalText(b []byte) error {
	if bytes.HasPrefix(b, []byte("boom")) {
		panic(b)
	}
	p.S = string(b)
	return nil
}

func (p panicText) MarshalText() ([]byte, error) {
	if strings.HasPrefix(p.S, "boom") {
		panic(errBoom)
	}
	return []byte(p.S), nil
}

// panicYAML panics with the bytes given to UnmarshalYAML if they contain
// "boom".
type panicYAML struct{ V string }

func (p *panicYAML) UnmarshalYAML(b []byte) error {
	if bytes.Contains(b, []byte("boom")) {
		panic(b)
	}
	p.V = string(b)
	return nil
}

// panicValue panics with a Value read from the Decoder if it contains
// "boom".
type panicValue struct{ V string }

func (p *panicValue) UnmarshalYAMLFrom(dec *yamltext.Decoder) error {
	v, err := dec.ReadValue()
	if err != nil {
		return err
	}
	if bytes.Contains(v, []byte("boom")) {
		panic([]byte(v))
	}
	p.V = string(v)
	return nil
}

// panicBuffer panics with the buffer of Encoder.AvailableBuffer.
type panicBuffer struct{ S string }

func (p panicBuffer) MarshalYAMLTo(enc *yamltext.Encoder) error {
	b := append(enc.AvailableBuffer(), p.S...)
	if strings.HasPrefix(p.S, "boom") {
		panic(b)
	}
	return enc.WriteValue(b)
}

// TestCallerEncoderIndirect checks that a panic below a pointer to a pointer
// or to an interface does not leave the export.EncoderIndirect counter of
// the caller's Encoder raised, which would turn on cycle detection for
// every later MarshalEncode.
func TestCallerEncoderIndirect(t *testing.T) {
	var out bytes.Buffer
	enc := yamltext.NewEncoder(&out)
	pp := addr(&panicText{"boom"})
	var x any = panicText{"boom"}
	px := &x
	for _, in := range []any{&pp, &px} {
		for range 3 {
			if r := catchPanic(func() { MarshalEncode(enc, in) }); r != errBoom {
				t.Fatalf("%T: recovered %v, want %v", in, r, errBoom)
			}
			if n := *export.EncoderIndirect(enc); n != 0 {
				t.Fatalf("%T: indirect count after a panic = %d, want 0", in, n)
			}
		}
	}
}

// TestPanicValueRetention checks that later calls never rewrite the bytes
// that user code receives and panics with, because the coders that lent
// them are not reused.
func TestPanicValueRetention(t *testing.T) {
	// Garbage collection empties the pools, which are per P. Without either,
	// a later call would get the coder that lent the bytes.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	type aliased struct {
		A string
		B panicText
	}
	type aliasedString struct{ A, B string }
	stringFunc := WithUnmarshalers(UnmarshalFunc(func(b []byte, s *string) error {
		if bytes.Contains(b, []byte("boom")) {
			panic(b)
		}
		*s = string(b)
		return nil
	}))
	for _, tt := range []struct {
		name    string
		panicIn string // input whose unmarshaling panics with the bytes
		laterIn string // input of the same shape, unmarshaled afterwards
		read    bool   // with UnmarshalRead
		target  func() any
		opts    []Options
	}{
		// The value of ReadValue.
		{name: "UnmarshalYAML", panicIn: "a: {x: boom, y: \"aaaaaaaaaaaa\"}\n", laterIn: "a: {x: zzzz, y: \"SECRET-OTHER\"}\n",
			target: func() any { return new(map[string]panicYAML) }},
		{name: "UnmarshalYAMLFrom", panicIn: "a: [boom, aaaaaaaaaaaa]\n", laterIn: "a: [zzzz, SECRET-OTHER]\n",
			target: func() any { return new(map[string]panicValue) }},
		{name: "UnmarshalFunc", panicIn: "a: \"boom aaaaaaaaaaaa\"\n", laterIn: "a: \"zzzz SECRET-OTHER\"\n",
			target: func() any { return new(map[string]string) }, opts: []Options{stringFunc}},
		// The value of ReadValue in a temporary Decoder (a scalar into any).
		{name: "UnmarshalFunc/Any", panicIn: "a: \"boom aaaaaaaaaaaa\"\n", laterIn: "a: \"zzzz SECRET-OTHER\"\n",
			target: func() any { return new(any) }, opts: []Options{stringFunc}},
		// The text of a token in the scratch buffer of the parser.
		{name: "UnmarshalText/Escaped", panicIn: "a: \"boom\\taaaaaaaaaa\"\n", laterIn: "a: \"OTHER\\tSECRET-B\"\n",
			target: func() any { return new(map[string]panicText) }},
		{name: "UnmarshalText/Folded", panicIn: "a: >\n  boom\n  aaaaaaaaaa\n", laterIn: "a: >\n  OTHE\n  SECRET-B00\n",
			target: func() any { return new(map[string]panicText) }},
		// The text of a token in the buffer of reader input.
		{name: "UnmarshalText/Reader", panicIn: "a: boom-aaaaaaaaaa\n", laterIn: "a: zzzz-SECRET-OTH\n", read: true,
			target: func() any { return new(map[string]panicText) }},
		// The text of a token replayed from an alias.
		{name: "UnmarshalText/Alias", panicIn: "A: &x boom-aaaaaaaaaa\nB: *x\n", laterIn: "A: &x zzzz-SECRET-OTH\nB: *x\n",
			target: func() any { return new(aliased) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			unmarshal := func(in string, out any) error {
				if tt.read {
					return UnmarshalRead(strings.NewReader(in), out, tt.opts...)
				}
				return Unmarshal([]byte(in), out, tt.opts...)
			}
			r := catchPanic(func() { unmarshal(tt.panicIn, tt.target()) })
			b, ok := r.([]byte)
			if !ok {
				t.Fatalf("recovered %T %v, want the bytes given to user code", r, r)
			}
			want := string(b)
			for range 10 {
				var a any
				unmarshal(tt.laterIn, &a)
				var s aliasedString
				unmarshal(tt.laterIn, &s)
				unmarshal(tt.laterIn, tt.target())
			}
			if string(b) != want {
				t.Errorf("panic value changed by later calls:\n got %q\nwant %q", b, want)
			}
		})
	}

	t.Run("UnmarshalDecode", func(t *testing.T) {
		// A Decoder of the caller is reset and used again.
		type target struct {
			A panicYAML
			B panicText
		}
		dec := yamltext.NewDecoder(strings.NewReader(""))
		for _, in := range []string{
			"A: {x: boom, y: \"aaaaaaaaaaaa\"}\n",
			"B: \"boom\\taaaaaaaaaa\"\n",
			"B: boom-aaaaaaaaaa\n",
		} {
			dec.Reset(strings.NewReader(in))
			r := catchPanic(func() { UnmarshalDecode(dec, new(target)) })
			b, ok := r.([]byte)
			if !ok {
				t.Fatalf("%q: recovered %T %v, want the bytes given to user code", in, r, r)
			}
			want := string(b)
			for range 3 {
				dec.Reset(strings.NewReader("A: {x: zzzz, y: \"SECRET-OTHER\"}\nB: \"OTHER\\tSECRET-B\"\nC: zzzz-SECRET-OTH\n"))
				var v struct {
					A panicYAML
					B panicText
					C string
				}
				if err := UnmarshalDecode(dec, &v); err != nil {
					t.Fatal(err)
				}
			}
			if string(b) != want {
				t.Errorf("%q: panic value changed by later calls:\n got %q\nwant %q", in, b, want)
			}
		}
	})

	t.Run("AvailableBuffer", func(t *testing.T) {
		enc := yamltext.NewEncoder(io.Discard)
		for _, marshal := range []func(any) error{
			func(in any) error { _, err := Marshal(in); return err },
			func(in any) error { return MarshalWrite(io.Discard, in) },
			func(in any) error { enc.Reset(io.Discard); return MarshalEncode(enc, in) },
		} {
			r := catchPanic(func() { marshal([]panicBuffer{{"boom-aaaaaaaaaa"}}) })
			b, ok := r.([]byte)
			if !ok {
				t.Fatalf("recovered %T %v, want the buffer given to user code", r, r)
			}
			want := string(b)
			for range 10 {
				marshal([]panicBuffer{{"zzzz-SECRET-OTH"}})
			}
			if string(b) != want {
				t.Errorf("panic value changed by later calls:\n got %q\nwant %q", b, want)
			}
		}
	})
}

// TestCallerDecoderAfterPanic checks that a caller's Decoder through which a
// panic unwound reports an error on every read until it is reset, instead
// of going on from an unknown position (e.g. in a mapping whose duplicate
// keys package yaml was checking).
func TestCallerDecoderAfterPanic(t *testing.T) {
	dec := yamltext.NewDecoder(strings.NewReader("a: {k: v, x: boom, k: dup}\nb: 2\n"))
	dec.ReadToken() // {
	dec.ReadToken() // a
	if r := catchPanic(func() {
		var v map[string]panicText
		UnmarshalDecode(dec, &v)
	}); r == nil {
		t.Fatal("no panic")
	}
	for range 2 {
		if k := dec.PeekKind(); k != yamltext.KindInvalid {
			t.Errorf("PeekKind after a panic = %v, want KindInvalid", k)
		}
		if tok, err := dec.ReadToken(); err == nil || err == io.EOF {
			t.Errorf("ReadToken after a panic = %v, %v; want an error", tok, err)
		}
		var a any
		if err := UnmarshalDecode(dec, &a); err == nil || err == io.EOF {
			t.Errorf("UnmarshalDecode after a panic = %v; want an error", err)
		}
	}
	// The options are restored, so that Reset is allowed.
	dec.Reset(strings.NewReader("a: {k: v, k: dup}\n"))
	var m map[string]map[string]panicText
	if err := UnmarshalDecode(dec, &m); !errors.Is(err, yamltext.ErrDuplicateKey) {
		t.Errorf("UnmarshalDecode after Reset = %v, want a duplicate key error", err)
	}

	// A reader that panics.
	dec.Reset(io.MultiReader(strings.NewReader("a: [1, 2,\n"), panicReader{}))
	if r := catchPanic(func() {
		var a any
		UnmarshalDecode(dec, &a)
	}); r != errBoom {
		t.Fatalf("recovered %v, want %v", r, errBoom)
	}
	if _, err := dec.ReadToken(); err == nil || err == io.EOF {
		t.Errorf("ReadToken after a panic of the reader = %v; want an error", err)
	}
	dec.Reset(strings.NewReader("a: [1, 2]\n"))
	var a any
	if err := UnmarshalDecode(dec, &a); err != nil {
		t.Errorf("UnmarshalDecode after Reset: %v", err)
	}
}

// TestCallerEncoderAfterPanic checks that a caller's Encoder through which
// a panic unwound works again once it is reset.
func TestCallerEncoderAfterPanic(t *testing.T) {
	type entry struct {
		X string    `yaml:"x"`
		T panicText `yaml:"t,omitempty"`
		Y string    `yaml:"y"`
	}
	var out bytes.Buffer
	enc := yamltext.NewEncoder(&out)
	if r := catchPanic(func() { MarshalEncode(enc, entry{X: "x", T: panicText{"boom"}, Y: "y"}) }); r != errBoom {
		t.Fatalf("recovered %v, want %v", r, errBoom)
	}
	out.Reset()
	enc.Reset(&out)
	if err := MarshalEncode(enc, entry{X: "x", Y: "y"}); err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), "x: x\ny: y\n"; got != want {
		t.Errorf("output after Reset = %q, want %q", got, want)
	}
}

// TestPoolsAfterPanic checks that the entry points give the same results
// before and after panics in user code at various depths.
func TestPoolsAfterPanic(t *testing.T) {
	type inner struct {
		C panicText
		D string
		E []string
	}
	type outer struct {
		A int
		B inner
		L [][]panicText
	}
	ins := []string{
		"A: 1\nB: {C: x, D: \"y\\tz\", E: [p, q]}\nL: [[u], [v, w]]\n",
		"A: 2\nB: &b {C: k, D: k, E: [k, k, k]}\nL: []\n",
		"A: 1\nA: 2\n",
		"A: [1, 2\n",
	}
	vals := []any{
		outer{A: 1, B: inner{C: panicText{"x"}, D: "y", E: []string{"p", "q"}}, L: [][]panicText{{{"u"}}, {{"v"}, {"w"}}}},
		map[string]any{"b": 1, "a": []any{"x", map[string]any{"k": "v"}}, "c": nil},
	}
	results := func() []string {
		var res []string
		add := func(v any, err error) {
			if err != nil {
				res = append(res, "error: "+err.Error())
			} else {
				b, _ := Marshal(v, Deterministic(true))
				res = append(res, string(b))
			}
		}
		for _, in := range ins {
			var o outer
			add(o, Unmarshal([]byte(in), &o))
			var o2 outer
			add(o2, UnmarshalRead(strings.NewReader(in), &o2))
			var a any
			add(a, Unmarshal([]byte(in), &a))
		}
		for _, v := range vals {
			b, err := Marshal(v, Deterministic(true))
			add(string(b), err)
			var out bytes.Buffer
			add(out.String(), MarshalWrite(&out, v, Deterministic(true)))
		}
		return res
	}
	want := results()
	panics := []func(){
		func() {
			var o outer
			Unmarshal([]byte("A: 1\nB: {D: d, E: [x], C: boom}\nL: []\n"), &o)
		},
		func() {
			var o outer
			UnmarshalRead(strings.NewReader("A: 1\nL: [[u], [v, boom, w]]\n"), &o)
		},
		func() {
			var v struct{ A, B, C map[string]panicText }
			Unmarshal([]byte("A: &x {k: v, n: m}\nB: *x\nC: {n: boom}\n"), &v)
		},
		func() { Marshal(outer{L: [][]panicText{{{"a"}}, {{"b"}, {"boom"}}}}) },
		func() { MarshalWrite(io.Discard, map[string]any{"a": 1, "b": panicText{"boom"}}, Deterministic(true)) },
		func() {
			var a any
			UnmarshalRead(io.MultiReader(strings.NewReader("a: {b: [1, 2,\n"), panicReader{}), &a)
		},
	}
	for i := range 5 {
		for _, f := range panics {
			if catchPanic(f) == nil {
				t.Fatal("no panic")
			}
		}
		got := results()
		for j := range want {
			if got[j] != want[j] {
				t.Fatalf("round %d, result %d after panics:\n got %q\nwant %q", i, j, got[j], want[j])
			}
		}
	}
}

// panicReader is an io.Reader that panics with errBoom.
type panicReader struct{}

func (panicReader) Read([]byte) (int, error) { panic(errBoom) }

// panicRecv has pointer-receiver methods that panic with their receiver
// when its text starts with "boom".
type panicRecv struct{ S string }

func (p *panicRecv) MarshalYAMLTo(enc *yamltext.Encoder) error {
	if strings.HasPrefix(p.S, "boom") {
		panic(p)
	}
	return enc.WriteToken(yamltext.String(p.S))
}

func (p *panicRecv) UnmarshalYAMLFrom(dec *yamltext.Decoder) error {
	tok, err := dec.ReadToken()
	if err != nil {
		return err
	}
	p.S = tok.String()
	if strings.HasPrefix(p.S, "boom") {
		panic(p)
	}
	return nil
}

// panicKey is panicRecv for map keys, through the text methods.
type panicKey struct{ S string }

func (k *panicKey) MarshalText() ([]byte, error) {
	if strings.HasPrefix(k.S, "boom") {
		panic(k)
	}
	return []byte(k.S), nil
}

func (k *panicKey) UnmarshalText(b []byte) error {
	k.S = string(b)
	if strings.HasPrefix(k.S, "boom") {
		panic(k)
	}
	return nil
}

// TestPanicReceiverRetention checks that a temporary (for a map key or
// value, a value in an interface, or a non-pointer input) is not reused
// after a method given its address panics, since the panic value may hold
// that address.
func TestPanicReceiverRetention(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(-1)) // see TestPanicValueRetention
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	type inline struct {
		Rest map[string]panicRecv `yaml:",inline"`
	}
	type inlineKeys struct {
		A    int
		Rest map[string]panicRecv `yaml:",inline"`
	}
	det := Deterministic(true)
	for _, tt := range []struct {
		name string
		run  func(s string) // marshals or unmarshals a value holding s
	}{
		{name: "Marshal/NonPointer", run: func(s string) { Marshal(panicRecv{s}) }},
		{name: "Marshal/MapValue", run: func(s string) { Marshal(map[string]panicRecv{"a": {s}}) }},
		{name: "Marshal/MapValueSorted", run: func(s string) {
			Marshal(map[string]panicRecv{"a": {"x"}, "b": {s}}, det)
		}},
		{name: "Marshal/MapValueSortedByValue", run: func(s string) {
			Marshal(map[int]panicRecv{1: {"x"}, 2: {s}}, det)
		}},
		{name: "Marshal/MapKey", run: func(s string) { Marshal(map[panicKey]int{{s}: 1}) }},
		{name: "Marshal/MapKeySorted", run: func(s string) {
			Marshal(map[panicKey]int{{"a"}: 1, {s}: 2}, det)
		}},
		{name: "Marshal/Interface", run: func(s string) { Marshal([]any{panicRecv{s}}) }},
		{name: "Marshal/Inline", run: func(s string) { Marshal(inline{map[string]panicRecv{"a": {s}}}) }},
		{name: "Marshal/InlineSorted", run: func(s string) {
			Marshal(inlineKeys{1, map[string]panicRecv{"a": {"x"}, "b": {s}}}, det)
		}},
		{name: "MarshalWrite/NonPointer", run: func(s string) { MarshalWrite(io.Discard, panicRecv{s}) }},
		{name: "Unmarshal/MapValue", run: func(s string) {
			Unmarshal([]byte("a: "+s+"\n"), new(map[string]panicRecv))
		}},
		{name: "Unmarshal/MapKey", run: func(s string) {
			Unmarshal([]byte(s+": 1\n"), new(map[panicKey]int))
		}},
		{name: "Unmarshal/Inline", run: func(s string) {
			Unmarshal([]byte("a: "+s+"\n"), new(inline))
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := catchPanic(func() { tt.run("boom-aaaaaaaaaa") })
			var text func() string
			switch p := r.(type) {
			case *panicRecv:
				text = func() string { return p.S }
			case *panicKey:
				text = func() string { return p.S }
			default:
				t.Fatalf("recovered %T %v, want the receiver", r, r)
			}
			// Returning the temporary to its pool would zero it at once, and
			// later calls would write other values into it.
			const want = "boom-aaaaaaaaaa"
			if got := text(); got != want {
				t.Errorf("receiver held by the panic value changed by the unwinding: %q, want %q", got, want)
			}
			for range 10 {
				tt.run("zzzz-SECRET-OTH")
			}
			if got := text(); got != want {
				t.Errorf("receiver held by the panic value changed by later calls: %q, want %q", got, want)
			}
		})
	}
}

// panicWriter is an io.Writer that panics with the bytes it is given.
type panicWriter struct{}

func (panicWriter) Write(b []byte) (int, error) { panic(b) }

// TestPanicWriterRetention checks that neither the caller's Encoder, once
// reset, nor a pooled one writes again to the output buffer that a writer
// panicked with.
func TestPanicWriterRetention(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(-1)) // see TestPanicValueRetention
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	enc := yamltext.NewEncoder(io.Discard)
	for _, tt := range []struct {
		name string
		run  func(w io.Writer, s string)
	}{
		{"MarshalWrite", func(w io.Writer, s string) { MarshalWrite(w, []string{s}) }},
		{"MarshalEncode", func(w io.Writer, s string) { enc.Reset(w); MarshalEncode(enc, []string{s}) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := catchPanic(func() { tt.run(panicWriter{}, "boom-aaaaaaaaaa") })
			b, ok := r.([]byte)
			if !ok {
				t.Fatalf("recovered %T %v, want the bytes given to the writer", r, r)
			}
			want := string(b)
			for range 10 {
				tt.run(writerOnly{io.Discard}, "zzzz-SECRET-OTH")
			}
			if string(b) != want {
				t.Errorf("panic value changed by later calls:\n got %q\nwant %q", b, want)
			}
		})
	}
}
