// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yaml

import "testing"

// TestFoldName checks that names fold equally regardless of case,
// underscores, dashes and Unicode case variants, and distinct names do not.
func TestFoldName(t *testing.T) {
	for _, tt := range []struct{ a, b string }{
		{"FooBar", "foo_bar"},
		{"foo-bar", "FOOBAR"},
		{"Kelvin", "\u212aelvin"}, // Kelvin sign folds to K
		{"straße", "STRAẞE"},
	} {
		fa, fb := string(appendFoldedName(nil, tt.a)), string(appendFoldedName(nil, tt.b))
		if fa != fb {
			t.Errorf("fold(%q) = %q, fold(%q) = %q", tt.a, fa, tt.b, fb)
		}
	}
	if string(appendFoldedName(nil, "ab")) == string(appendFoldedName(nil, "ba")) {
		t.Error("distinct names fold equally")
	}
}
