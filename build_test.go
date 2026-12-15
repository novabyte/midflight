// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A source is a parsed non-test Go file of the module.
type source struct {
	path string
	file *ast.File
}

// sources parses every non-test Go file of the module, the YAML layer
// included, with its comments.
func sources(t *testing.T) (*token.FileSet, []source) {
	t.Helper()
	fset := token.NewFileSet()
	var files []source
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && path != "." && (strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata"):
			return filepath.SkipDir
		case d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go"):
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		files = append(files, source{path, f})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 50 {
		t.Fatalf("only %d files read", len(files))
	}
	return fset, files
}

// TestMethodLookups checks that no code of the module, including the YAML
// layer, looks up a method by index or by a non-constant name. Such a
// lookup makes the linker keep every exported method of every reachable
// type, which made programs megabytes larger (crypto/x509, reached through
// tls.Certificate). A constant name keeps only the methods of that name.
func TestMethodLookups(t *testing.T) {
	t.Parallel()
	fset, files := sources(t)
	for _, src := range files {
		ast.Inspect(src.file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch sel.Sel.Name {
			case "Method":
				t.Errorf("%s: a method looked up by index", fset.Position(call.Pos()))
			case "MethodByName":
				if lit, ok := call.Args[0].(*ast.BasicLit); !ok || lit.Kind != token.STRING {
					t.Errorf("%s: a method looked up by a name that is not a constant", fset.Position(call.Pos()))
				}
			}
			return true
		})
	}
}

// TestBannedConstructs checks that no code of the module, including the
// YAML layer, uses the constructs that made Midflight detect misuse or
// guard the program against itself, which idiomatic Go leaves to the
// caller (see "Errors and panics" in the package docs):
//   - recover, other than in catch, which recovers the panics of the
//     program's code on the delivery goroutine and in the reloads of Watch
//     and Signal;
//   - stack walks and function names: runtime.Stack, Caller, Callers,
//     CallersFrames and FuncForPC, and runtime/debug.Stack and PrintStack
//     other than in catch, which gives a PanicError its stack;
//   - package syscall other than for signals, such as non-blocking opens:
//     files are read with a plain os.Open;
//   - platform-specific files: build constraints, or file names that
//     build on some systems or architectures only;
//   - go:linkname directives, and package unsafe in the root package (the
//     YAML layer keeps the uses it takes from encoding/json/v2).
//
// An exception needs the maintainer's approval, and goes in allowed.
func TestBannedConstructs(t *testing.T) {
	t.Parallel()
	// allowed holds the exceptions, as "file:function:construct", each
	// of which must be found.
	allowed := map[string]bool{
		"errors.go:catch:recover":     false,
		"errors.go:catch:debug.Stack": false,
	}
	// platforms are two builds that differ in system and architecture, so
	// that a file that builds on some systems or architectures only is
	// left out of at least one of them.
	var platforms []build.Context
	for _, p := range [][2]string{{"linux", "amd64"}, {"windows", "arm64"}} {
		ctxt := build.Default
		ctxt.GOOS, ctxt.GOARCH = p[0], p[1]
		platforms = append(platforms, ctxt)
	}
	fset, files := sources(t)
	for _, src := range files {
		// ban reports a construct at pos, unless allowed lists it for fn.
		ban := func(pos token.Pos, fn, construct, why string) {
			key := src.path + ":" + fn + ":" + construct
			if _, ok := allowed[key]; ok {
				allowed[key] = true
				return
			}
			t.Errorf("%s: %s: %s", fset.Position(pos), construct, why)
		}

		for _, ctxt := range platforms {
			if ok, err := ctxt.MatchFile(filepath.Dir(src.path), filepath.Base(src.path)); err != nil {
				t.Fatal(err)
			} else if !ok {
				t.Errorf("%s: not built for %s/%s: no platform-specific files outside tests", src.path, ctxt.GOOS, ctxt.GOARCH)
			}
		}
		for _, group := range src.file.Comments {
			for _, c := range group.List {
				switch {
				case strings.HasPrefix(c.Text, "//go:build"), strings.HasPrefix(c.Text, "// +build"):
					ban(c.Pos(), "", "build constraint", "no platform-specific files outside tests")
				case strings.HasPrefix(c.Text, "//go:linkname"):
					ban(c.Pos(), "", "go:linkname", "it couples the module to the internals of other packages")
				}
			}
		}

		imports := map[string]string{} // the import path of each package name
		for _, imp := range src.file.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			name := path.Base(p)
			if imp.Name != nil {
				name = imp.Name.Name
			}
			imports[name] = p
			if p == "unsafe" && filepath.Dir(src.path) == "." {
				ban(imp.Pos(), "", "unsafe", "not in the root package")
			}
		}

		for _, decl := range src.file.Decls {
			fn := ""
			if d, ok := decl.(*ast.FuncDecl); ok {
				fn = d.Name.Name
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CallExpr:
					if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "recover" {
						ban(n.Pos(), fn, "recover", "Midflight recovers only on its delivery goroutine and in the reloads of Watch and Signal, through catch")
					}
				case *ast.SelectorExpr:
					x, ok := n.X.(*ast.Ident)
					if !ok {
						return true
					}
					construct := x.Name + "." + n.Sel.Name
					switch imports[x.Name] {
					case "runtime":
						switch n.Sel.Name {
						case "Stack", "Caller", "Callers", "CallersFrames", "FuncForPC":
							ban(n.Pos(), fn, construct, "document misuse instead of detecting it from the stack")
						}
					case "runtime/debug":
						switch n.Sel.Name {
						case "Stack", "PrintStack":
							ban(n.Pos(), fn, construct, "only catch takes the stack of a panic")
						}
					case "syscall":
						if !strings.HasPrefix(n.Sel.Name, "SIG") {
							ban(n.Pos(), fn, construct, "only signal constants: files are read with a plain os.Open")
						}
					}
				}
				return true
			})
		}
	}
	for key, found := range allowed {
		if !found {
			t.Errorf("the exception %s was not found: remove it from allowed", key)
		}
	}
}
