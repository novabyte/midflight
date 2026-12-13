// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext_test

import (
	"fmt"
	"io"
	"log"
	"os"
	"strings"

	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// PeekToken lets a caller look at the tag of a value before deciding how
// to read it. Here, scalars tagged !env are replaced by the value of an
// environment variable.
func ExampleDecoder_PeekToken() {
	env := map[string]string{"HOME": "/home/gopher"}
	d := yamltext.NewDecoder(strings.NewReader("home: !env HOME\nport: 8080\n"))
	for {
		tok, err := d.PeekToken()
		if err == io.EOF {
			break
		}
		if err != nil {
			log.Fatal(err)
		}
		if tok.Tag() == "!env" {
			fmt.Printf("%s from the environment\n", env[tok.String()])
		}
		if _, err := d.ReadToken(); err != nil {
			log.Fatal(err)
		}
	}

	// Output:
	// /home/gopher from the environment
}

// The position methods report where tokens and the collections holding
// them start, for example to report errors found while interpreting the
// values.
func ExampleDecoder_TokenPosition() {
	in := `server:
  host: example.com
  ports: [80, eighty]
`
	d := yamltext.NewDecoder(strings.NewReader(in))
	for {
		tok, err := d.ReadToken()
		if err == io.EOF {
			break
		}
		if err != nil {
			log.Fatal(err)
		}
		if tok.Kind() == yamltext.KindString && tok.String() == "eighty" {
			fmt.Printf("%v: %s is not a number\n", d.TokenPosition(), d.StackPointer())
			for i := d.StackDepth(); i > 0; i-- {
				fmt.Printf("  in the collection starting at %v\n", d.StackPosition(i))
			}
		}
	}

	// Output:
	// 3:15: /server/ports/1 is not a number
	//   in the collection starting at 3:10
	//   in the collection starting at 2:3
	//   in the collection starting at 1:1
}

// Scalar gives text from outside YAML, such as an environment variable,
// the kind YAML would give it, so that it is written without quotes when
// possible and read back with the same kind.
func ExampleScalar() {
	e := yamltext.NewEncoder(os.Stdout)
	e.WriteToken(yamltext.BeginMapping)
	for _, kv := range [][2]string{
		{"port", "8080"},
		{"debug", "true"},
		{"name", "server"},
		{"ratio", "0.75"},
		{"empty", ""},
	} {
		e.WriteToken(yamltext.String(kv[0]))
		e.WriteToken(yamltext.Scalar(kv[1]))
	}
	e.WriteToken(yamltext.EndMapping)

	// Output:
	// port: 8080
	// debug: true
	// name: server
	// ratio: 0.75
	// empty:
}

func ExampleResolveKind() {
	for _, text := range []string{"8080", "0x1F", "1.5e3", ".inf", "true", "~", "", "yes", "1_000", "abc"} {
		fmt.Printf("%q: %v\n", text, yamltext.ResolveKind(text))
	}

	// Output:
	// "8080": number
	// "0x1F": number
	// "1.5e3": number
	// ".inf": number
	// "true": true
	// "~": null
	// "": null
	// "yes": string
	// "1_000": string
	// "abc": string
}

func ExampleToken_IsInt() {
	d := yamltext.NewDecoder(strings.NewReader("[1, 0x1F, 1.0, 1e3, !!float 1, !!int 0o17, '1']"))
	for {
		tok, err := d.ReadToken()
		if err == io.EOF {
			break
		}
		if err != nil {
			log.Fatal(err)
		}
		if k := tok.Kind(); k == yamltext.KindNumber || k == yamltext.KindString {
			fmt.Printf("%v %s: %v\n", tok.Kind(), tok.String(), tok.IsInt())
		}
	}

	// Output:
	// number 1: true
	// number 0x1F: true
	// number 1.0: false
	// number 1e3: false
	// number 1: false
	// number 0o17: true
	// string 1: false
}
