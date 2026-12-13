// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltest

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// SuiteTag is the release of the yaml-test-suite data used by the tests.
	SuiteTag = "data-2022-01-17"

	// suiteURL is the archive of the SuiteTag release.
	suiteURL = "https://github.com/yaml/yaml-test-suite/archive/refs/tags/" + SuiteTag + ".tar.gz"

	// suiteDigest is the contentDigest of the extracted SuiteTag release.
	// It covers the extracted files, not the archive, so that it does not
	// depend on how the archive is compressed.
	suiteDigest = "1165b6bb618ad1a66c32e635a3d3e8af531514611cab3e550531897eec517c22"

	// DirEnv names an environment variable that may point at a copy of the
	// suite data (a checkout of the "data" branch at SuiteTag). Nothing is
	// then downloaded or cached.
	DirEnv = "YAML_TEST_SUITE_DIR"

	// RequireEnv names an environment variable that, if not empty, turns a
	// failure to download the suite into a test failure instead of a skip.
	// CI sets it.
	RequireEnv = "YAML_TEST_SUITE_REQUIRED"

	// completeMarker is written into a cache directory, with the
	// suiteDigest, once it holds a verified copy of the suite.
	completeMarker = ".complete"

	// Limits that protect against a corrupt or malicious archive.
	maxFileSize  = 1 << 20
	maxTotalSize = 64 << 20
)

// testCaseDir matches the top-level test case directories of the suite.
// Other top-level directories ("name" and "tags") only hold symbolic links.
var testCaseDir = regexp.MustCompile(`^[0-9A-Z]{4}$`)

// errUnavailable marks a failure to download the suite, as opposed to a
// corrupt download or a misconfigured local copy.
var errUnavailable = errors.New("the yaml-test-suite could not be downloaded")

// Settings that tests of this package override.
var (
	fetchAttempts = 3
	fetchBackoff  = time.Second
	fetchTimeout  = 2 * time.Minute
)

// suiteDir returns the directory holding the suite data. It uses DirEnv if
// set, and otherwise a cache directory that is populated on first use.
func suiteDir() (string, error) {
	if dir := os.Getenv(DirEnv); dir != "" {
		if _, err := os.Stat(filepath.Join(dir, "229Q", "in.yaml")); err != nil {
			return "", fmt.Errorf("%s=%s does not look like the yaml-test-suite data: %w", DirEnv, dir, err)
		}
		return dir, nil
	}
	root, err := os.UserCacheDir()
	if err != nil {
		root = os.TempDir()
	}
	root = filepath.Join(root, "midflight", "yaml-test-suite")
	return ensure(root, SuiteTag, suiteDigest, httpFetch(suiteURL))
}

// ensure returns root/tag, after downloading and extracting the suite with
// fetch unless that directory holds a verified copy with the digest.
// Downloads go to a temporary directory, renamed into place once verified,
// so concurrent test processes never see a partial copy.
func ensure(root, tag, digest string, fetch func(context.Context) (io.ReadCloser, error)) (string, error) {
	dir := filepath.Join(root, tag)
	if isComplete(dir, digest) {
		return dir, nil
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(root, "."+tag+".download-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)

	for attempt := 1; ; attempt++ {
		err = download(tmp, fetch)
		if err == nil || attempt == fetchAttempts {
			break
		}
		time.Sleep(time.Duration(attempt) * fetchBackoff)
	}
	if err != nil {
		return "", fmt.Errorf("%w (or set %s to a local copy): %w", errUnavailable, DirEnv, err)
	}
	got, err := contentDigest(tmp)
	if err != nil {
		return "", err
	}
	if got != digest {
		return "", fmt.Errorf("yaml-test-suite %s has digest %s, want %s", tag, got, digest)
	}
	if err := os.WriteFile(filepath.Join(tmp, completeMarker), []byte(digest), 0o644); err != nil {
		return "", err
	}

	if err := os.Rename(tmp, dir); err != nil {
		if isComplete(dir, digest) {
			return dir, nil // another process got there first
		}
		// A stale or incomplete copy is in the way.
		if err := os.RemoveAll(dir); err != nil {
			return "", err
		}
		if err := os.Rename(tmp, dir); err != nil && !isComplete(dir, digest) {
			return "", err
		}
	}
	return dir, nil
}

// download fetches the archive into the empty directory dst, after removing
// any partial contents of a previous attempt.
func download(dst string, fetch func(context.Context) (io.ReadCloser, error)) error {
	entries, err := os.ReadDir(dst)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dst, e.Name())); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
	defer cancel()
	rc, err := fetch(ctx)
	if err != nil {
		return err
	}
	defer rc.Close()
	return extract(dst, rc)
}

// isComplete reports whether dir holds a verified copy with the digest.
func isComplete(dir, digest string) bool {
	b, err := os.ReadFile(filepath.Join(dir, completeMarker))
	return err == nil && string(b) == digest
}

// httpFetch returns a fetch function that downloads url.
func httpFetch(url string) func(context.Context) (io.ReadCloser, error) {
	return func(ctx context.Context) (io.ReadCloser, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
		}
		return resp.Body, nil
	}
}

// extract extracts the regular files of the test case directories from the
// gzipped tar archive r into dst, without the archive's top-level
// directory. Symbolic links and other entries are skipped, and an entry
// that escapes dst is an error.
func extract(dst string, r io.Reader) error {
	zr, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	tr := tar.NewReader(zr)
	var total int64
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := path.Clean(hdr.Name)
		_, rel, ok := strings.Cut(name, "/")
		if !ok || hdr.Typeflag != tar.TypeReg {
			continue
		}
		if !filepath.IsLocal(rel) || !filepath.IsLocal(name) {
			return fmt.Errorf("archive entry %q escapes the destination", hdr.Name)
		}
		if top, _, _ := strings.Cut(rel, "/"); !testCaseDir.MatchString(top) {
			continue
		}
		if hdr.Size > maxFileSize {
			return fmt.Errorf("archive entry %q is too large (%d bytes)", hdr.Name, hdr.Size)
		}
		if total += hdr.Size; total > maxTotalSize {
			return errors.New("archive is too large")
		}
		target := filepath.Join(dst, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, io.LimitReader(tr, hdr.Size))
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
}

// contentDigest returns a SHA-256 digest of the relative paths and contents
// of all regular files under dir except the completeMarker, in lexical order.
func contentDigest(dir string) (string, error) {
	h := sha256.New()
	err := fs.WalkDir(os.DirFS(dir), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() || p == completeMarker {
			return err
		}
		b, err := fs.ReadFile(os.DirFS(dir), p)
		if err != nil {
			return err
		}
		io.WriteString(h, p+"\x00"+strconv.Itoa(len(b))+"\x00")
		h.Write(b)
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
