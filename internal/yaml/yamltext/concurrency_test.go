// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"bytes"
	"fmt"
	"io"
	"runtime"
	"sync"
	"testing"

	"github.com/novabyte/midflight/internal/yaml/internal/yamltest"
)

// TestConcurrentCoders decodes and re-encodes the yaml-test-suite from many
// goroutines with the pooled coders that the yaml package uses. It detects data
// races (with -race) and state leaking between pooled coders.
func TestConcurrentCoders(t *testing.T) {
	type job struct {
		in        []byte
		want      []byte // block style re-encoding
		wantValue []byte // ReadValue of the first document
	}
	opts := []Options{AllowDuplicateKeys(true)}
	var jobs []job
	for _, c := range yamltest.Cases(t) {
		if c.Error {
			continue
		}
		want, err := reencode(c.In, opts...)
		if err != nil {
			t.Fatalf("%s: %v", c.ID, err)
		}
		d := getBufferedDecoder(c.In, opts...)
		v, err := d.ReadValue()
		if err != nil && err != io.EOF {
			t.Fatalf("%s: ReadValue: %v", c.ID, err)
		}
		jobs = append(jobs, job{in: c.In, want: want, wantValue: bytes.Clone(v)})
		putBufferedDecoder(d)
	}

	workers := max(4, runtime.GOMAXPROCS(0))
	start := make(chan struct{})
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			<-start
			for i := range 3 * len(jobs) {
				j := jobs[(w*7+i)%len(jobs)]
				got, err := reencode(j.in, opts...)
				if err != nil || !bytes.Equal(got, j.want) {
					errs <- fmt.Errorf("worker %d: re-encoding %q = %q, %v; want %q", w, j.in, got, err, j.want)
					return
				}
				d := getStreamingDecoder(bytes.NewReader(j.in), opts...)
				v, err := d.ReadValue()
				if (err != nil && err != io.EOF) || !bytes.Equal(v, j.wantValue) {
					errs <- fmt.Errorf("worker %d: ReadValue of %q = %q, %v; want %q", w, j.in, v, err, j.wantValue)
					return
				}
				putStreamingDecoder(d)
			}
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// reencode decodes every token of in with a pooled buffered decoder and
// writes it to a pooled buffered encoder, returning a copy of the output.
func reencode(in []byte, opts ...Options) ([]byte, error) {
	d := getBufferedDecoder(in, opts...)
	defer putBufferedDecoder(d)
	e := getBufferedEncoder(opts...)
	defer putBufferedEncoder(e)
	for {
		tok, err := d.ReadToken()
		if err == io.EOF {
			return bytes.Clone(e.bytes()), nil
		}
		if err != nil {
			return nil, err
		}
		if err := e.WriteToken(tok); err != nil {
			return nil, err
		}
	}
}

// skipAllocsUnderRace skips allocation tests when the race detector is
// enabled, since instrumented code allocates and sync.Pool randomly drops
// items under the race detector.
func skipAllocsUnderRace(t *testing.T) {
	t.Helper()
	if raceEnabled {
		t.Skip("allocation counts are not meaningful with the race detector")
	}
}
