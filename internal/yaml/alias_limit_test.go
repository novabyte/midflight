// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yaml

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// TestAliasLimitOption checks that yamltext.WithAliasLimit configures the
// Decoder that Unmarshal and UnmarshalRead create, and applies through
// UnmarshalDecode when it is set on the Decoder.
func TestAliasLimitOption(t *testing.T) {
	in := "a: &a [x, y]\nb: [*a, *a]\n" // 2 * (1 + 2 + 2 + 1) bytes of expansion
	want := map[string]any{"a": []any{"x", "y"}, "b": []any{[]any{"x", "y"}, []any{"x", "y"}}}
	unmarshals := map[string]func(limit int64) (any, error){
		"Unmarshal": func(limit int64) (any, error) {
			var v any
			err := Unmarshal([]byte(in), &v, yamltext.WithAliasLimit(limit))
			return v, err
		},
		"UnmarshalRead": func(limit int64) (any, error) {
			var v any
			err := UnmarshalRead(iotest.HalfReader(strings.NewReader(in)), &v, yamltext.WithAliasLimit(limit))
			return v, err
		},
		"UnmarshalDecode": func(limit int64) (any, error) {
			var v any
			err := UnmarshalDecode(yamltext.NewDecoder(strings.NewReader(in), yamltext.WithAliasLimit(limit)), &v)
			return v, err
		},
	}
	for name, unmarshal := range unmarshals {
		if v, err := unmarshal(12); err != nil || fmt.Sprint(v) != fmt.Sprint(want) {
			t.Errorf("%s with a limit of 12 = %v, %v; want %v", name, v, err, want)
		}
		_, err := unmarshal(11)
		if wantErr := `yaml: line 2, column 9: alias expansion exceeds the limit (at "/b/1/2")`; !errors.Is(err, yamltext.ErrAliasLimit) || err.Error() != wantErr {
			t.Errorf("%s with a limit of 11: error = %v, want %s", name, err, wantErr)
		}
	}
	if v, ok := GetOption(JoinOptions(yamltext.WithAliasLimit(7), Deterministic(true)), yamltext.WithAliasLimit); v != 7 || !ok {
		t.Errorf("GetOption(WithAliasLimit) = %d, %v; want 7, true", v, ok)
	}
}

// TestAliasLimitPadded checks that an alias expansion that a large comment
// keeps within the budget relative to the input, but over
// yamltext.WithAliasLimit, fails quickly and with memory bounded by the
// limit when unmarshaled into an any.
func TestAliasLimitPadded(t *testing.T) {
	var b strings.Builder
	for b.Len() < 1<<20 {
		b.WriteString("# " + strings.Repeat("padding ", 15) + "\n")
	}
	b.WriteString("config:\n  a: &a [lol, lol, lol, lol, lol, lol, lol, lol, lol, lol]\n")
	for c := 'b'; c <= 'j'; c++ {
		ref := strings.TrimSuffix(strings.Repeat(fmt.Sprintf("*%c, ", c-1), 10), ", ")
		fmt.Fprintf(&b, "  %c: &%c [%s]\n", c, c, ref)
	}
	in := []byte(b.String())
	// Reader input records anchored nodes as they are read, which copies
	// the tokens replayed within them, so it allocates more.
	for mode, maxAlloc := range map[string]uint64{"Unmarshal": 64 << 20, "UnmarshalRead": 96 << 20} {
		t.Run(mode, func(t *testing.T) {
			r := strings.NewReader(string(in))
			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			start := time.Now()
			var v any
			var err error
			if mode == "Unmarshal" {
				err = Unmarshal(in, &v, yamltext.WithAliasLimit(4<<20))
			} else {
				err = UnmarshalRead(r, &v, yamltext.WithAliasLimit(4<<20))
			}
			elapsed := time.Since(start)
			runtime.ReadMemStats(&after)
			if !errors.Is(err, yamltext.ErrAliasLimit) {
				t.Fatalf("error = %v, want %v", err, yamltext.ErrAliasLimit)
			}
			if raceEnabled {
				return // allocations and timings are not meaningful
			}
			alloc := after.TotalAlloc - before.TotalAlloc
			t.Logf("allocated %d KiB in %v", alloc>>10, elapsed)
			if alloc > maxAlloc {
				t.Errorf("allocated %d MiB, want at most %d MiB", alloc>>20, maxAlloc>>20)
			}
			if elapsed > 5*time.Second {
				t.Errorf("took %v, want a quick failure", elapsed)
			}
		})
	}
}

// TestAliasLimitTokens checks that unmarshaling into an any an input whose
// aliases replay millions of short tokens fails at the cap of replayed
// tokens of yamltext, with memory bounded by it. A large comment keeps the
// expansion within the budget relative to the input, and the short tokens
// within the alias limit that the root package sets for a 4 MiB file
// (16 MiB). Before, the expansion stopped only at that limit, after about
// 8 million tokens and hundreds of MiB of slices, maps and interface values.
func TestAliasLimitTokens(t *testing.T) {
	pad := strings.Repeat("# "+strings.Repeat("padding ", 15)+"\n", (1<<20)/128)
	inputs := map[string]string{
		"scalars":  pad + "a: &a [" + strings.Repeat("x, ", 999) + "x]\nb: [" + strings.Repeat("*a, ", 9999) + "*a]\n",
		"mappings": pad + "a: &a [" + strings.Repeat("{}, ", 999) + "{}]\nb: [" + strings.Repeat("*a, ", 9999) + "*a]\n",
	}
	for name, in := range inputs {
		for _, mode := range []string{"Unmarshal", "UnmarshalRead"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				runtime.GC()
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				start := time.Now()
				var v any
				var err error
				if mode == "Unmarshal" {
					err = Unmarshal([]byte(in), &v, yamltext.WithAliasLimit(16<<20))
				} else {
					err = UnmarshalRead(strings.NewReader(in), &v, yamltext.WithAliasLimit(16<<20))
				}
				elapsed := time.Since(start)
				runtime.ReadMemStats(&after)
				if !errors.Is(err, yamltext.ErrAliasLimit) {
					t.Fatalf("error = %v, want %v", err, yamltext.ErrAliasLimit)
				}
				if raceEnabled || testing.Short() {
					return // allocations are not meaningful
				}
				alloc := after.TotalAlloc - before.TotalAlloc
				t.Logf("allocated %d KiB in %v", alloc>>10, elapsed)
				if alloc > 200<<20 {
					t.Errorf("allocated %d MiB, want at most 200 MiB", alloc>>20)
				}
			})
		}
	}
}
