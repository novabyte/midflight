// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// scaleSizes are the Set sizes, in vars, of the benchmarks that show how
// the cost of an update grows with the size of its Set.
var scaleSizes = []int{100, 10_000}

// newScaleSet returns an initialized Set of n Dynamic int vars, "v0" to
// "v<n-1>". If check is not nil, it adds checks to the Set before Init.
func newScaleSet(b *testing.B, n int, check func(*Set, []*Var[int])) (*Set, []*Var[int]) {
	b.Helper()
	s := New(WithLogger(discard))
	vars := make([]*Var[int], n)
	for i := range vars {
		vars[i] = s.Define(fmt.Sprintf("v%d", i), 0, "", Dynamic())
	}
	if check != nil {
		check(s, vars)
	}
	if err := s.Init(b.Context()); err != nil {
		b.Fatal(err)
	}
	return s, vars
}

// BenchmarkOverrideSnapshot measures an Override of one var followed by a
// Snapshot and a read of the var in it, as a program that reads through
// Snapshot or Group.Load does. Before, the first Snapshot after an update
// copied the state of every var.
func BenchmarkOverrideSnapshot(b *testing.B) {
	for _, n := range scaleSizes {
		b.Run(fmt.Sprintf("vars=%d", n), func(b *testing.B) {
			s, vars := newScaleSet(b, n, nil)
			v := vars[n/2]
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				i++
				if err := v.Override(b.Context(), i, "admin"); err != nil {
					b.Fatal(err)
				}
				if v.In(s.Snapshot()) != i {
					b.Fatal("the Snapshot misses the override")
				}
			}
			if err := s.Sync(context.Background()); err != nil {
				b.Fatal(err)
			}
		})
	}
}

// BenchmarkOverrideCheck measures an Override of one var of a Set with one
// Set check that reads v0. Sub-benchmark "other" overrides another var, so
// the check does not run; "read" overrides v0, so it runs. Before, every
// update ran every check on a copy of the states of all the vars.
func BenchmarkOverrideCheck(b *testing.B) {
	for _, n := range scaleSizes {
		for _, which := range []string{"other", "read"} {
			b.Run(fmt.Sprintf("vars=%d/%s", n, which), func(b *testing.B) {
				s, vars := newScaleSet(b, n, func(s *Set, vars []*Var[int]) {
					s.Check(func(snap *Snapshot) error {
						if vars[0].In(snap) < 0 {
							return fmt.Errorf("v0 is negative")
						}
						return nil
					})
				})
				v := vars[n-1]
				if which == "read" {
					v = vars[0]
				}
				b.ReportAllocs()
				i := 0
				for b.Loop() {
					i++
					if err := v.Override(b.Context(), i, "admin"); err != nil {
						b.Fatal(err)
					}
				}
				if err := s.Sync(context.Background()); err != nil {
					b.Fatal(err)
				}
			})
		}
	}
}

// BenchmarkOverrideReaders measures Overrides of one var while other
// goroutines, one per two processors, read through Snapshot as fast as they
// can. It reports the 99th percentile Override time as p99-ns. Before, the
// readers took the Set lock to rebuild the Snapshot after every update, and
// the Override waited for them.
func BenchmarkOverrideReaders(b *testing.B) {
	for _, n := range scaleSizes {
		b.Run(fmt.Sprintf("vars=%d", n), func(b *testing.B) {
			s, vars := newScaleSet(b, n, nil)
			v := vars[n/2]
			var stop atomic.Bool
			var wg sync.WaitGroup
			for range max(1, runtime.GOMAXPROCS(0)/2) {
				wg.Go(func() {
					for !stop.Load() {
						_ = vars[0].In(s.Snapshot())
					}
				})
			}
			var times []time.Duration
			i := 0
			for b.Loop() {
				i++
				start := time.Now()
				if err := v.Override(b.Context(), i, "admin"); err != nil {
					b.Fatal(err)
				}
				times = append(times, time.Since(start))
			}
			stop.Store(true)
			wg.Wait()
			slices.Sort(times)
			b.ReportMetric(float64(times[len(times)*99/100]), "p99-ns")
			if err := s.Sync(context.Background()); err != nil {
				b.Fatal(err)
			}
		})
	}
}
