// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package midflight

import (
	"os"
	"syscall"
)

// openFile opens a file for reading with O_NONBLOCK, so that it never
// waits for a writer if the path names a named pipe. readRegular checks
// the file before opening it, but the path may name a pipe by then;
// readRegular rejects it after the open, as not a regular file.
func openFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
