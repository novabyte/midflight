// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext_test

import (
	"fmt"
	"log"
	"os"
	"strconv"

	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// AppendQuote writes any string as a double-quoted scalar on a single line.
func ExampleAppendQuote() {
	b, err := yamltext.AppendQuote(nil, "say \"hi\"\n\ttab\u2028and more")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(string(b))

	// Invalid UTF-8 is replaced, and reported after the fact.
	b, err = yamltext.AppendQuote(nil, "bad \xff byte")
	fmt.Println(string(b))
	fmt.Println(err)

	// Output:
	// "say \"hi\"\n\ttab\Land more"
	// "bad � byte"
	// yaml: offset 4: invalid UTF-8 within string
}

// AppendUnquote returns the content of any flow scalar, applying escapes
// and line folding.
func ExampleAppendUnquote() {
	for _, in := range []string{
		`"double\tquoted \u263A"`,
		`'single ''quoted'''`,
		"plain\n  multi-line\n\n  scalar",
		"0x10",
		"key: value",
		"|\n  block\n",
		"text # comment",
	} {
		b, err := yamltext.AppendUnquote(nil, in)
		if err != nil {
			fmt.Println("error:", err)
			continue
		}
		fmt.Printf("%q\n", b)
	}

	// Output:
	// "double\tquoted ☺"
	// "single 'quoted'"
	// "plain multi-line\nscalar"
	// "0x10"
	// error: yaml: line 1, column 1: cannot unquote a node that is not a scalar
	// error: yaml: line 1, column 1: cannot unquote a block scalar
	// error: yaml: offset 4: unexpected content after the scalar
}

// AppendFormat re-encodes a stream of documents with the given options.
func ExampleAppendFormat() {
	const in = `# settings
{name: demo, ports: [80, 443]}
---
- 'single'
- |
  literal
`
	b, err := yamltext.AppendFormat(nil, in)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Print(string(b))
	fmt.Println("=====")

	b, err = yamltext.AppendFormat(nil, in, yamltext.FlowStyle(true))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Print(string(b))

	// Output:
	// name: demo
	// ports:
	//   - 80
	//   - 443
	// ---
	// - 'single'
	// - |
	//   literal
	// =====
	// {name: demo, ports: [80, 443]}
	// --- ['single', "literal\n"]
}

// AvailableBuffer provides scratch space to format a raw value that is
// then written with WriteValue, re-encoded for its position in the output.
func ExampleEncoder_AvailableBuffer() {
	e := yamltext.NewEncoder(os.Stdout)
	if err := e.WriteToken(yamltext.BeginMapping); err != nil {
		log.Fatal(err)
	}
	for i, name := range []string{"first", "second: value"} {
		if err := e.WriteToken(yamltext.String(name)); err != nil {
			log.Fatal(err)
		}
		b := e.AvailableBuffer()
		b = append(b, '[')
		b = strconv.AppendInt(b, int64(i), 10)
		b = append(b, ", "...)
		b, _ = yamltext.AppendQuote(b, name)
		b = append(b, ']')
		if err := e.WriteValue(b); err != nil {
			log.Fatal(err)
		}
	}
	if err := e.WriteToken(yamltext.EndMapping); err != nil {
		log.Fatal(err)
	}

	// Output:
	// first:
	//   - 0
	//   - "first"
	// "second: value":
	//   - 1
	//   - "second: value"
}

// WithIndent and IndentlessSequences control how block collections are
// indented.
func ExampleIndentlessSequences() {
	const in = `{spec: {containers: [{name: app, args: [--port, 80]}]}}`
	for _, opts := range [][]yamltext.Options{
		nil,
		{yamltext.IndentlessSequences(true)},
		{yamltext.WithIndent(4), yamltext.IndentlessSequences(true)},
	} {
		b, err := yamltext.AppendFormat(nil, in, opts...)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Print(string(b))
		fmt.Println("=====")
	}

	// Output:
	// spec:
	//   containers:
	//     - name: app
	//       args:
	//         - --port
	//         - 80
	// =====
	// spec:
	//   containers:
	//   - name: app
	//     args:
	//     - --port
	//     - 80
	// =====
	// spec:
	//     containers:
	//     - name: app
	//       args:
	//       - --port
	//       - 80
	// =====
}
