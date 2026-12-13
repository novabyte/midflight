// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltest

import (
	"sync/atomic"
	"testing"
)

// RunParallel runs fn for every case accepted by filter (all cases if
// filter is nil) as a parallel subtest of t named after the case ID. fn may
// call t.Skip to exclude a case.
//
// Parallel subtests start only once the calling test function returns, so
// RunParallel logs a summary prefixed by label from a cleanup of t, after
// every subtest has finished. Callers that keep their own counters must
// update them atomically and report them from a cleanup registered after
// calling RunParallel.
func RunParallel(t *testing.T, label string, filter func(Case) bool, fn func(t *testing.T, c Case)) {
	t.Helper()
	var passedValid, passedError, failed, skipped atomic.Int64
	for _, c := range Cases(t) {
		if filter != nil && !filter(c) {
			continue
		}
		t.Run(c.ID, func(t *testing.T) {
			t.Parallel()
			defer func() {
				switch {
				case t.Skipped():
					skipped.Add(1)
				case t.Failed():
					failed.Add(1)
				case c.Error:
					passedError.Add(1)
				default:
					passedValid.Add(1)
				}
			}()
			fn(t, c)
		})
	}
	t.Cleanup(func() {
		t.Logf("%s: %d valid cases passed, %d error cases passed, %d failed, %d skipped",
			label, passedValid.Load(), passedError.Load(), failed.Load(), skipped.Load())
	})
}
