// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

// Package yamltest provides access to the official YAML test suite
// (https://github.com/yaml/yaml-test-suite, MIT licensed) at the release
// tagged [SuiteTag].
//
// The suite is not stored in this repository. On first use it is downloaded
// into the user cache directory (e.g.
// ~/Library/Caches/midflight/yaml-test-suite on macOS or
// ~/.cache/midflight/yaml-test-suite on Linux), verified against a pinned
// content digest, and reused by later test runs without network access.
// Set the [DirEnv] environment variable to use a local copy instead (a
// checkout of the suite's "data" branch at [SuiteTag]). Without network
// access, the tests that need the suite are skipped silently, unless
// [RequireEnv] is set, as it is in CI.
//
// Each test case directory contains:
//
//	===         the human-readable name of the test
//	in.yaml     the YAML input
//	test.event  the expected parse events (see [Case.Events])
//	in.json     the JSON equivalent of the input (optional; may hold
//	            multiple whitespace-separated JSON values for multi-document
//	            streams)
//	out.yaml    a canonical re-emission of the input (optional)
//	emit.yaml   an alternative emitter output (optional)
//	error       present when the input must be rejected
//
// Test cases with multiple variants live in numbered subdirectories
// (for example "DK95/03"); their ID includes the subdirectory.
package yamltest

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"
)

// Case is a single test case from the YAML test suite.
type Case struct {
	// ID is the test identifier, e.g. "229Q" or "DK95/03".
	ID string
	// Name is the human-readable description of the test.
	Name string
	// In is the YAML input.
	In []byte
	// Events is the expected event stream in the test suite format,
	// one event per line. For error cases it holds the events that a
	// conforming parser emits before the error is detected.
	//
	// The format of each line is:
	//
	//	+STR / -STR           stream start / end
	//	+DOC [---]            document start (explicit when "---" is present)
	//	-DOC [...]            document end (explicit when "..." is present)
	//	+MAP [{}] [&a] [<t>]  mapping start ({} for flow style)
	//	-MAP                  mapping end
	//	+SEQ [[]] [&a] [<t>]  sequence start ([] for flow style)
	//	-SEQ                  sequence end
	//	=VAL [&a] [<t>] Sv    scalar where S is the style (":" plain,
	//	                      "'" single quoted, '"' double quoted,
	//	                      "|" literal, ">" folded) and v is the value
	//	=ALI *a               alias
	//
	// Anchors are written as &name and tags in their fully resolved form
	// within angle brackets, e.g. <tag:yaml.org,2002:str>.
	// Within scalar values, backslash, newline, tab, backspace and
	// carriage return are escaped as \\, \n, \t, \b and \r respectively.
	Events string
	// JSON is the JSON equivalent of the input, or nil if not provided.
	JSON []byte
	// Out is the canonical re-emission of the input, or nil if not provided.
	Out []byte
	// Emit is an alternative emitter output, or nil if not provided.
	Emit []byte
	// Error reports whether the input must be rejected by a parser.
	Error bool
}

// suite is the loaded test suite.
type suite struct {
	dir   string
	cases []Case
}

var loadSuite = sync.OnceValues(func() (suite, error) {
	dir, err := suiteDir()
	if err != nil {
		return suite{}, err
	}
	cases, err := readCases(os.DirFS(dir))
	return suite{dir: dir, cases: cases}, err
})

// readCases reads all test cases from the suite data in fsys.
func readCases(fsys fs.FS) ([]Case, error) {
	var cases []Case
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || d.Name() != "in.yaml" {
			return nil
		}
		dir := path.Dir(p)
		read := func(name string) []byte {
			b, err := fs.ReadFile(fsys, path.Join(dir, name))
			if err != nil {
				return nil
			}
			return b
		}
		_, errErr := fs.Stat(fsys, path.Join(dir, "error"))
		cases = append(cases, Case{
			ID:     dir,
			Name:   strings.TrimSpace(string(read("==="))),
			In:     read("in.yaml"),
			Events: string(read("test.event")),
			JSON:   read("in.json"),
			Out:    read("out.yaml"),
			Emit:   read("emit.yaml"),
			Error:  errErr == nil,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(cases, func(a, b Case) int { return strings.Compare(a.ID, b.ID) })
	return cases, nil
}

// Cases returns all test cases sorted by ID, downloading the suite on first
// use if no verified copy is available locally. If the suite cannot be
// downloaded, the test is skipped unless [RequireEnv] is set. Any other
// failure to load it is fatal through tb. The returned slice and its
// contents must not be modified.
func Cases(tb testing.TB) []Case {
	tb.Helper()
	return load(tb).cases
}

// Dir returns the directory holding the suite data, downloading it on first
// use like [Cases].
func Dir(tb testing.TB) string {
	tb.Helper()
	return load(tb).dir
}

// load returns the suite, skipping or failing the test as described for
// [Cases] if it cannot be loaded.
func load(tb testing.TB) suite {
	tb.Helper()
	s, err := loadSuite()
	if errors.Is(err, errUnavailable) && os.Getenv(RequireEnv) == "" {
		tb.Skipf("yamltest: %v (set %s=1 to make this an error)", err, RequireEnv)
	}
	if err != nil {
		tb.Fatalf("yamltest: %v", err)
	}
	return s
}
