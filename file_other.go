// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package midflight

import (
	"context"
	"os"
)

// openFile opens a file for reading.
func openFile(path string) (*os.File, error) { return os.Open(path) }

// blockingReads does nothing: openFile opens files in blocking mode.
func blockingReads(*os.File) error { return nil }

// waitWriter returns f: openFile opens files in blocking mode, so the
// open of a pipe has waited for its writer.
func waitWriter(_ context.Context, f *os.File, _ string) (*os.File, []byte, error) {
	return f, nil, nil
}
