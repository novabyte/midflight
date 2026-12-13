// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamlflags

import "testing"

// TestFlags checks that Set, Get, Has, Join and Clear honor the value in bit
// 0 and the presence of each flag, and that coder and arshal flags do not
// overlap.
func TestFlags(t *testing.T) {
	var fs Flags
	fs.Set(AllowDuplicateKeys | ExpandAliases | 1)
	if !fs.Get(AllowDuplicateKeys) || !fs.Has(ExpandAliases) {
		t.Fatalf("Set(true) did not set flags: %+v", fs)
	}
	fs.Set(ExpandAliases)
	if fs.Get(ExpandAliases) || !fs.Has(ExpandAliases) || !fs.Get(AllowDuplicateKeys) {
		t.Fatalf("Set(false) did not clear only the requested flag: %+v", fs)
	}

	var other Flags
	other.Set(ExpandAliases | 1)
	other.Set(AllowDuplicateKeys)
	fs.Join(other)
	if !fs.Get(ExpandAliases) || fs.Get(AllowDuplicateKeys) {
		t.Fatalf("Join did not prefer src: %+v", fs)
	}

	fs.Clear(ExpandAliases)
	if fs.Has(ExpandAliases) || fs.Get(ExpandAliases) {
		t.Fatalf("Clear did not remove flag: %+v", fs)
	}
	if AllCoderFlags&AllArshalFlags != 0 {
		t.Fatalf("coder and arshal flags overlap")
	}
}
