// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

//go:build race

package midflight

// raceEnabled reports whether the test binary is built with -race. The race
// instrumentation allocates and makes sync.Pool drop items at random.
const raceEnabled = true
