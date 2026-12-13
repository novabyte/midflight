// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// archiveFile is an entry of a test archive.
type archiveFile struct {
	hdr  tar.Header
	body string
}

// testArchive returns a gzipped tar archive shaped like the suite release:
// everything below a top-level directory.
func testArchive(t *testing.T, files ...archiveFile) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, f := range files {
		hdr := f.hdr
		if hdr.Typeflag == 0 {
			hdr.Typeflag = tar.TypeReg
		}
		if hdr.Typeflag == tar.TypeReg {
			hdr.Size = int64(len(f.body))
		}
		hdr.Mode = 0o644
		if err := tw.WriteHeader(&hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tw, f.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func file(name, body string) archiveFile {
	return archiveFile{hdr: tar.Header{Name: name}, body: body}
}

// validArchive is a small suite with two cases plus entries to be skipped.
func validArchive(t *testing.T) []byte {
	return testArchive(t,
		archiveFile{hdr: tar.Header{Name: "suite/", Typeflag: tar.TypeDir}},
		file("suite/229Q/===", "Mapping\n"),
		file("suite/229Q/in.yaml", "a: 1\n"),
		file("suite/229Q/test.event", "+STR\n-STR\n"),
		file("suite/AB12/00/===", "Bad\n"),
		file("suite/AB12/00/in.yaml", "[\n"),
		file("suite/AB12/00/test.event", "+STR\n"),
		file("suite/AB12/00/error", ""),
		file("suite/ReadMe.md", "not a test case\n"),
		archiveFile{hdr: tar.Header{Name: "suite/tags/x/229Q", Typeflag: tar.TypeSymlink, Linkname: "../../229Q"}},
	)
}

// archiveDigest returns the contentDigest of an extracted archive.
func archiveDigest(t *testing.T, archive []byte) string {
	t.Helper()
	dir := t.TempDir()
	if err := extract(dir, bytes.NewReader(archive)); err != nil {
		t.Fatal(err)
	}
	digest, err := contentDigest(dir)
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

// archiveServer serves archive and counts the requests. The first failures
// requests fail with a server error.
func archiveServer(t *testing.T, archive []byte, failures int) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) <= int64(failures) {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Write(archive)
	}))
	t.Cleanup(srv.Close)
	return srv, &requests
}

// fastRetries removes the backoff between download attempts for the rest of
// the test.
func fastRetries(t *testing.T) {
	old := fetchBackoff
	fetchBackoff = 0
	t.Cleanup(func() { fetchBackoff = old })
}

// TestEnsureDownloadsOnce checks that ensure downloads the suite once,
// extracts only the test case files, and leaves nothing else in the cache
// root.
func TestEnsureDownloadsOnce(t *testing.T) {
	archive := validArchive(t)
	digest := archiveDigest(t, archive)
	srv, requests := archiveServer(t, archive, 0)
	root := t.TempDir()

	for range 3 {
		dir, err := ensure(root, "v1", digest, httpFetch(srv.URL))
		if err != nil {
			t.Fatal(err)
		}
		if dir != filepath.Join(root, "v1") {
			t.Fatalf("dir = %q", dir)
		}
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("downloaded %d times, want 1", n)
	}

	cases, err := readCases(os.DirFS(filepath.Join(root, "v1")))
	if err != nil {
		t.Fatal(err)
	}
	if len(cases) != 2 || cases[0].ID != "229Q" || cases[1].ID != "AB12/00" || !cases[1].Error || cases[0].Name != "Mapping" {
		t.Errorf("cases = %+v", cases)
	}
	for _, skipped := range []string{"ReadMe.md", "tags"} {
		if _, err := os.Lstat(filepath.Join(root, "v1", skipped)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s was extracted (err %v)", skipped, err)
		}
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != 1 {
		t.Errorf("root holds %d entries, want only the suite directory", len(entries))
	}
}

// TestEnsureRetries checks that ensure retries transient download failures,
// and that persistent ones give an error that mentions DirEnv.
func TestEnsureRetries(t *testing.T) {
	fastRetries(t)
	archive := validArchive(t)
	digest := archiveDigest(t, archive)

	srv, requests := archiveServer(t, archive, fetchAttempts-1)
	if _, err := ensure(t.TempDir(), "v1", digest, httpFetch(srv.URL)); err != nil {
		t.Fatalf("ensure after %d transient failures: %v", fetchAttempts-1, err)
	}
	if n := requests.Load(); n != int64(fetchAttempts) {
		t.Errorf("requests = %d, want %d", n, fetchAttempts)
	}

	srv, _ = archiveServer(t, archive, fetchAttempts)
	_, err := ensure(t.TempDir(), "v1", digest, httpFetch(srv.URL))
	if err == nil || !strings.Contains(err.Error(), DirEnv) {
		t.Errorf("ensure with persistent failures: error %v, want one mentioning %s", err, DirEnv)
	}
}

// TestEnsureDigestMismatch checks that a copy with the wrong digest is
// rejected and removed, and is downloaded again on the next call.
func TestEnsureDigestMismatch(t *testing.T) {
	archive := validArchive(t)
	digest := archiveDigest(t, archive)
	srv, requests := archiveServer(t, archive, 0)
	root := t.TempDir()

	if _, err := ensure(root, "v1", "0000", httpFetch(srv.URL)); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("ensure with a wrong digest: error %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "v1")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unverified copy left in place (err %v)", err)
	}
	if _, err := ensure(root, "v1", digest, httpFetch(srv.URL)); err != nil {
		t.Fatal(err)
	}
	if n := requests.Load(); n != 2 {
		t.Errorf("requests = %d, want 2", n)
	}
}

// TestEnsureReplacesStaleCopy checks that a cached copy with another digest
// is replaced by a verified one.
func TestEnsureReplacesStaleCopy(t *testing.T) {
	archive := validArchive(t)
	digest := archiveDigest(t, archive)
	srv, requests := archiveServer(t, archive, 0)
	root := t.TempDir()
	stale := filepath.Join(root, "v1")
	if err := os.MkdirAll(filepath.Join(stale, "OLD1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, completeMarker), []byte("other"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := ensure(root, "v1", digest, httpFetch(srv.URL)); err != nil {
		t.Fatal(err)
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("requests = %d, want 1", n)
	}
	if _, err := os.Stat(filepath.Join(stale, "OLD1")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale copy was not replaced (err %v)", err)
	}
	if !isComplete(stale, digest) {
		t.Errorf("replacement is not marked complete")
	}
}

// TestEnsureConcurrent checks that concurrent calls of ensure all succeed and
// leave a single verified copy.
func TestEnsureConcurrent(t *testing.T) {
	archive := validArchive(t)
	digest := archiveDigest(t, archive)
	srv, _ := archiveServer(t, archive, 0)
	root := t.TempDir()

	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Go(func() { _, errs[i] = ensure(root, "v1", digest, httpFetch(srv.URL)) })
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	if !isComplete(filepath.Join(root, "v1"), digest) {
		t.Errorf("suite is not marked complete")
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != 1 {
		t.Errorf("root holds %d entries, want only the suite directory", len(entries))
	}
}

// TestExtractRejectsUnsafeEntries checks that extract fails on entries that
// escape the destination, oversized files and input that is not gzip.
func TestExtractRejectsUnsafeEntries(t *testing.T) {
	tests := []struct {
		name    string
		archive []byte
	}{
		{"parent", testArchive(t, file("suite/../../evil", "x"))},
		{"absolute", testArchive(t, file("/suite/229Q/in.yaml", "x"))},
		{"large", testArchive(t, file("suite/229Q/in.yaml", strings.Repeat("x", maxFileSize+1)))},
		{"not gzip", []byte("plain text")},
	}
	for _, tt := range tests {
		dir := t.TempDir()
		if err := extract(dir, bytes.NewReader(tt.archive)); err == nil {
			t.Errorf("%s: extract succeeded, want error", tt.name)
		}
	}
}

// TestDirEnv checks that DirEnv is used only if it points at a directory
// holding 229Q/in.yaml.
func TestDirEnv(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(DirEnv, dir)
	if _, err := suiteDir(); err == nil {
		t.Errorf("suiteDir with an empty %s succeeded", DirEnv)
	}
	if err := os.MkdirAll(filepath.Join(dir, "229Q"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "229Q", "in.yaml"), []byte("a: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := suiteDir()
	if err != nil || got != dir {
		t.Errorf("suiteDir() = %q, %v; want %q", got, err, dir)
	}
}

// TestHTTPFetchStatus checks that a non-200 response is an error that shows
// the status.
func TestHTTPFetchStatus(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	if _, err := httpFetch(srv.URL)(context.Background()); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("httpFetch of a missing archive: error %v", err)
	}
}
