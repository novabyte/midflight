// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yaml

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// The types in this file are only used by TestConcurrentArshal so that
// their arshalers and struct field metadata are first built concurrently.

type concLevel int

func (l concLevel) MarshalYAMLTo(enc *yamltext.Encoder) error {
	return enc.WriteToken(yamltext.String("level-" + strconv.Itoa(int(l))))
}

func (l *concLevel) UnmarshalYAMLFrom(dec *yamltext.Decoder) error {
	tok, err := dec.ReadToken()
	if err != nil {
		return err
	}
	n, err := strconv.Atoi(strings.TrimPrefix(tok.String(), "level-"))
	*l = concLevel(n)
	return err
}

// concNote is reached through an omitempty pointer field, whose emptiness
// check is shared by all goroutines through the struct field metadata.
type concNote struct {
	Text string `yaml:"text"`
}

type concBase struct {
	ID      int       `yaml:"id"`
	Created time.Time `yaml:"created"`
}

type concNode struct {
	concBase
	Name     string            `yaml:"name"`
	Level    concLevel         `yaml:"level"`
	Addr     netip.Addr        `yaml:"addr"`
	Timeout  time.Duration     `yaml:"timeout"`
	Blob     []byte            `yaml:"blob"`
	Ports    map[int]string    `yaml:"ports"`
	Labels   map[string]any    `yaml:"labels"`
	Weights  []float64         `yaml:"weights,omitempty,flow"`
	Children []*concNode       `yaml:"children,omitempty"`
	Note     *concNote         `yaml:"note,omitempty"`
	Extra    map[string]string `yaml:",unknown"`

	// MaxRetries has no explicit name, so that KeyNaming applies.
	MaxRetries int
}

func newConcNode(id, depth int) *concNode {
	n := &concNode{
		concBase: concBase{ID: id, Created: time.Date(2026, 12, 9, 10, 0, id%60, 0, time.UTC)},
		Name:     "node \"" + strconv.Itoa(id) + "\": true",
		Level:    concLevel(id % 7),
		Addr:     netip.AddrFrom4([4]byte{10, 0, byte(id >> 8), byte(id)}),
		Timeout:  time.Duration(id) * time.Second,
		Blob:     []byte(strings.Repeat("x", id%5)),
		Ports:    map[int]string{80: "http", 443 + id: "https"},
		Labels:   map[string]any{"env": "prod", "replicas": int64(id), "ratio": 0.5, "on": true, "nil": nil},
		Weights:  []float64{1, 2.5},
		Extra:    map[string]string{"x-note": "line 1\nline 2\n"},
		Note:     &concNote{Text: "n" + strconv.Itoa(id)},

		MaxRetries: id % 3,
	}
	for i := range depth {
		n.Children = append(n.Children, newConcNode(id*10+i, depth-1))
	}
	return n
}

// TestConcurrentArshal marshals and unmarshals the same types from many
// goroutines at once, starting from a cold arshaler cache, to detect data
// races (run with -race) and inconsistent results.
func TestConcurrentArshal(t *testing.T) {
	workers := max(4, runtime.GOMAXPROCS(0))
	const iterations = 50
	start := make(chan struct{})
	errs := make(chan error, workers)
	outputs := make([][]byte, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			<-start
			for i := range iterations {
				out, err := concurrentRound(w, i)
				if err != nil {
					errs <- fmt.Errorf("worker %d, iteration %d: %w", w, i, err)
					return
				}
				outputs[w] = out
			}
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	for w := range workers {
		if !bytes.Equal(outputs[w], outputs[0]) {
			t.Errorf("worker %d produced different output:\n%s\nworker 0:\n%s", w, outputs[w], outputs[0])
		}
	}
}

// concurrentRound exercises the main entry points of the package once.
func concurrentRound(worker, iter int) ([]byte, error) {
	want := newConcNode(1, 2)
	out, err := Marshal(want, Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("Marshal: %w", err)
	}

	// Round trip through the buffered and streaming entry points.
	var got concNode
	if err := Unmarshal(out, &got); err != nil {
		return nil, fmt.Errorf("Unmarshal: %w\n%s", err, out)
	}
	var buf bytes.Buffer
	if err := MarshalWrite(&buf, &got, Deterministic(true)); err != nil {
		return nil, fmt.Errorf("MarshalWrite: %w", err)
	}
	if !bytes.Equal(buf.Bytes(), out) {
		return nil, fmt.Errorf("round trip changed output:\n%s\nwant:\n%s", buf.Bytes(), out)
	}
	var viaReader concNode
	if err := UnmarshalRead(bytes.NewReader(out), &viaReader); err != nil {
		return nil, fmt.Errorf("UnmarshalRead: %w", err)
	}

	// Generic values. The integer keys of Ports cannot be represented in a
	// map[string]any, but the labels can.
	var anyVal any
	if err := Unmarshal(out, &anyVal); !errors.Is(err, yamltext.ErrNonStringKey) {
		return nil, fmt.Errorf("Unmarshal into any: got %v, want ErrNonStringKey", err)
	}
	labels, err := Marshal(want.Labels, Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("Marshal labels: %w", err)
	}
	anyVal = nil
	if err := Unmarshal(labels, &anyVal); err != nil {
		return nil, fmt.Errorf("Unmarshal labels into any: %w", err)
	}
	if b, err := Marshal(anyVal, Deterministic(true)); err != nil || !bytes.Equal(b, labels) {
		return nil, fmt.Errorf("Marshal any = %q, %v; want %q", b, err, labels)
	}

	// Errors are reported consistently.
	var strict struct {
		ID int `yaml:"id"`
	}
	if err := Unmarshal(out, &strict, RejectUnknownKeys(true)); !errors.Is(err, ErrUnknownKey) {
		return nil, fmt.Errorf("Unmarshal with unknown keys: got %v, want ErrUnknownKey", err)
	}

	// User functions are specific to the options they are passed with.
	prefix := "w" + strconv.Itoa(worker) + "-" + strconv.Itoa(iter) + "-"
	custom := WithMarshalers(MarshalToFunc(func(enc *yamltext.Encoder, l concLevel) error {
		return enc.WriteToken(yamltext.String(prefix + strconv.Itoa(int(l))))
	}))
	b, err := Marshal(concNode{Level: 3}, custom)
	if err != nil {
		return nil, fmt.Errorf("Marshal with MarshalToFunc: %w", err)
	}
	if !bytes.Contains(b, []byte("level: "+prefix+"3\n")) {
		return nil, fmt.Errorf("MarshalToFunc output not used:\n%s", b)
	}

	// Each key naming style has its own field metadata, built on first use.
	naming := Naming((worker + iter) % numNamings)
	named, err := Marshal(want, Deterministic(true), KeyNaming(naming))
	if err != nil {
		return nil, fmt.Errorf("Marshal with KeyNaming(%v): %w", naming, err)
	}
	var viaNaming concNode
	if err := Unmarshal(named, &viaNaming, KeyNaming(naming)); err != nil {
		return nil, fmt.Errorf("Unmarshal with KeyNaming(%v): %w\n%s", naming, err, named)
	}
	if b, err := Marshal(&viaNaming, Deterministic(true)); err != nil || !bytes.Equal(b, out) {
		return nil, fmt.Errorf("KeyNaming(%v) round trip = %q, %v; want %q", naming, b, err, out)
	}

	// Multi-document streams.
	enc := yamltext.NewEncoder(&buf)
	buf.Reset()
	for i := range 3 {
		if err := MarshalEncode(enc, map[string]int{"doc": i}); err != nil {
			return nil, fmt.Errorf("MarshalEncode: %w", err)
		}
	}
	dec := yamltext.NewDecoder(bytes.NewReader(buf.Bytes()))
	for i := 0; ; i++ {
		var m map[string]int
		err := UnmarshalDecode(dec, &m)
		if err == io.EOF {
			if i != 3 {
				return nil, fmt.Errorf("UnmarshalDecode read %d documents, want 3", i)
			}
			break
		}
		if err != nil || m["doc"] != i {
			return nil, fmt.Errorf("UnmarshalDecode document %d = %v, %v", i, m, err)
		}
	}
	var docs int
	for m, err := range Documents[map[string]int](yamltext.NewDecoder(bytes.NewReader(buf.Bytes()))) {
		if err != nil || m["doc"] != docs {
			return nil, fmt.Errorf("Documents document %d = %v, %v", docs, m, err)
		}
		docs++
	}
	if docs != 3 {
		return nil, fmt.Errorf("Documents read %d documents, want 3", docs)
	}
	return out, nil
}
