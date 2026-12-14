// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package midflight

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// openFile opens a file for reading with O_NONBLOCK, so that it never
// waits for a writer if the path names a named pipe. readPath checks the
// file once it is open, as the path may name a pipe by then, and rejects
// it unless it reads pipes (see readOnce).
func openFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}

// blockingReads clears the O_NONBLOCK of f, a file read once (see
// readOnce) that openFile or waitWriter opened, so that its reads wait for
// data: a read of a pipe in non-blocking mode fails while its writer has
// not written, as the runtime does not poll every kind of file (not named
// pipes on macOS). A pipe whose writer has closed it is then read to its
// end.
func blockingReads(f *os.File) error {
	c, err := f.SyscallConn()
	if err != nil {
		return err
	}
	if cerr := c.Control(func(fd uintptr) { err = syscall.SetNonblock(int(fd), false) }); cerr != nil {
		return cerr
	}
	return err
}

// probeSize is the most that waitWriter reads of a pipe to find whether
// it has a writer.
const probeSize = 512

// waitWriter returns the file to read for f, a file read once (see
// readOnce) that openFile opened at path, and what it has read of it
// already, which comes first.
//
//   - For a file that is not a pipe, or a pipe with data or a writer, it
//     returns f.
//   - A pipe with no data and no writer is at its end, and empty, unless
//     path names it in the file system (see named): no writer has opened
//     that named pipe yet. waitWriter then opens it again in blocking
//     mode, which waits until a writer opens it, as a program that reads
//     it would, and closes f once that open returns. The new file must be
//     the same pipe.
//
// If ctx is done before a writer opens the named pipe, waitWriter makes
// the open return (see unblockOpen) and returns ctx.Err(): the pipe is not
// read, and no goroutine stays in the open. It closes f whenever it
// returns another file or an error.
//
// A writer that opens the pipe after the probe and closes it before the
// open waits for a writer (the time of a few system calls) leaves its
// data in the pipe, and the open waits for another writer.
func waitWriter(ctx context.Context, f *os.File, path string) (*os.File, []byte, error) {
	info, err := f.Stat()
	if err != nil || info.Mode()&fs.ModeNamedPipe == 0 {
		return f, nil, nil // the read reports the error
	}
	head, eof := probe(f)
	if !eof || !named(path, info) {
		return f, head, nil
	}
	// f stays open until the open returns, so that a writer that opens
	// the pipe meanwhile finds a reader and keeps its data in the pipe.
	defer f.Close()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	opened := make(chan struct{}) // closed once the open returns
	unblocked := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(unblocked)
		unblockOpen(path, info, opened)
	})
	r, err := os.OpenFile(path, os.O_RDONLY, 0)
	close(opened)
	if !stop() {
		<-unblocked // no goroutine of the read outlives it
	}
	switch {
	case err != nil:
		return nil, nil, pathError(path, err)
	case ctx.Err() != nil: // unblockOpen opened the pipe, or a writer did too late
		r.Close()
		return nil, nil, ctx.Err()
	}
	if now, err := r.Stat(); err != nil || !os.SameFile(now, info) {
		r.Close()
		return nil, nil, newError("", SourceFile, path, errors.New("file changed while being read"))
	}
	return r, nil, nil
}

// probe reads what f, a pipe opened in non-blocking mode, holds, at most
// probeSize bytes, without waiting, also not in the runtime's poller. It
// reports eof if the pipe has no data and no writer.
func probe(f *os.File) (head []byte, eof bool) {
	c, err := f.SyscallConn()
	if err != nil {
		return nil, false
	}
	buf := make([]byte, probeSize)
	n := 0
	if cerr := c.Read(func(fd uintptr) bool {
		for {
			if n, err = syscall.Read(int(fd), buf); err != syscall.EINTR {
				return true // whatever the outcome: never wait
			}
		}
	}); cerr != nil || err != nil { // EAGAIN: a writer, no data yet
		return nil, false
	}
	return buf[:n], n == 0
}

// named reports whether path names the named pipe of info in the file
// system. A path that reaches a pipe through a link that names no file,
// as /dev/fd/N and /dev/stdin do for an anonymous pipe on Linux, does
// not: the pipe has had its writer, and an open of the link in blocking
// mode would wait for another. Where /dev/fd/N is the program's own
// descriptor, as on macOS, its open returns at once either way.
func named(path string, info os.FileInfo) bool {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	ri, err := os.Stat(real)
	return err == nil && os.SameFile(ri, info)
}

// unblockOpen makes another goroutine's open of the named pipe of info at
// path, for reading in blocking mode, return: it opens the pipe for
// writing without waiting, and closes it at once, which wakes the open as
// a writer that closed the pipe would. It tries again every millisecond,
// as the open may not be waiting yet, until opened is closed. It gives up
// if path no longer names that pipe, so that it never opens another file
// for writing, or if the program may not open the pipe for writing: the
// open then waits until a writer opens the pipe, as a read that hangs does
// (see fileRead).
func unblockOpen(path string, info os.FileInfo, opened <-chan struct{}) {
	t := time.NewTicker(time.Millisecond)
	defer t.Stop()
	for {
		if now, err := os.Stat(path); err != nil || !os.SameFile(now, info) {
			return
		}
		w, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		switch {
		case err == nil:
			w.Close()
		case !errors.Is(err, syscall.ENXIO): // ENXIO: no reader waits yet
			return
		}
		select {
		case <-opened:
			return
		case <-t.C:
		}
	}
}
