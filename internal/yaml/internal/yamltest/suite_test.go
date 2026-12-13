// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltest

import "testing"

// TestCases checks that the real suite loads with at least 400 complete
// cases, including error cases and cases with JSON.
func TestCases(t *testing.T) {
	cases := Cases(t)
	t.Logf("yaml-test-suite %s in %s", SuiteTag, Dir(t))
	if len(cases) < 400 {
		t.Fatalf("len(Cases()) = %d, want at least 400", len(cases))
	}
	var numErr, numJSON int
	for _, c := range cases {
		if c.ID == "" || c.Name == "" || c.Events == "" {
			t.Errorf("case %q has missing ID, Name or Events", c.ID)
		}
		if c.Error {
			numErr++
		}
		if c.JSON != nil {
			numJSON++
		}
	}
	if numErr == 0 || numJSON == 0 {
		t.Errorf("found %d error cases and %d JSON cases, want both non-zero", numErr, numJSON)
	}
}
