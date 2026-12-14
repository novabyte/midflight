// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2023 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

// Package yamlflags implements the boolean options shared by the yaml and
// yamltext packages as a compact bit set.
//
// Every boolean option is a single bit. Bit 0 of a [Bools] value carries
// the value when setting an option, so "AllowDuplicateKeys | 1" sets the
// option to true, and "AllowDuplicateKeys" alone (the same as
// "AllowDuplicateKeys | 0") sets it to false.
package yamlflags

import "github.com/novabyte/midflight/internal/yaml/internal"

// Bools is a set of zero or more boolean options, with a value in bit 0.
// It implements the Options interface.
type Bools uint64

// YAMLOptions marks Bools as an option type.
func (Bools) YAMLOptions(internal.NotForPublicUse) {}

const (
	// AllFlags is the set of all flags.
	AllFlags = AllCoderFlags | AllArshalFlags

	// AllCoderFlags is the set of flags used by the yamltext package.
	AllCoderFlags = (maxCoderFlag - 1) - initFlag
	// AllArshalFlags is the set of flags used by the yaml package.
	AllArshalFlags = (maxArshalFlag - 1) - (maxCoderFlag - 1)

	// NonBooleanFlags is the set of flags whose value is stored in the
	// options struct rather than in the bit set. A new non-boolean option
	// also needs a field in yamlopts.CoderValues or ArshalValues and copy
	// logic in yamlopts.Struct.Join.
	NonBooleanFlags = 0 |
		Indent |
		ByteLimit |
		DepthLimit |
		AliasLimit |
		Marshalers |
		Unmarshalers |
		FormatTag |
		KeyNaming |
		ReportUnknownKeys

	// DefaultTrueFlags is the set of boolean flags that default to true.
	DefaultTrueFlags = ExpandAliases
)

// Coder flags, used by the yamltext package.
const (
	initFlag            Bools = 1 << iota // reserved for the boolean value
	AllowDuplicateKeys                    // encode or decode
	AllowInvalidUTF8                      // encode or decode
	ExpandAliases                         // decode only
	WithinMarshalCall                     // encode or decode; internal to yaml.Marshal and yaml.Unmarshal
	FlowStyle                             // encode only
	IndentlessSequences                   // encode only
	Indent                                // encode only; non-boolean flag
	ByteLimit                             // encode or decode; non-boolean flag
	DepthLimit                            // encode or decode; non-boolean flag
	AliasLimit                            // decode only; non-boolean flag

	maxCoderFlag
)

// Arshal flags, used by the yaml package.
const (
	_ Bools = (maxCoderFlag >> 1) << iota

	Deterministic            // marshal only
	FormatNilMapAsNull       // marshal only
	FormatNilSliceAsNull     // marshal only
	OmitZeroStructFields     // marshal only
	MatchCaseInsensitiveKeys // marshal or unmarshal
	RejectUnknownKeys        // unmarshal only
	Marshalers               // marshal only; non-boolean flag
	Unmarshalers             // unmarshal only; non-boolean flag
	FormatTag                // marshal or unmarshal; non-boolean flag
	KeyNaming                // marshal or unmarshal; non-boolean flag
	ReportUnknownKeys        // unmarshal only; non-boolean flag
	DeleteNullMapEntries     // unmarshal only
	SkipNullFields           // unmarshal only

	maxArshalFlag
)

// Flags is a set of boolean flags. Presence records which flags were
// specified, and Values their boolean values. A flag in Values is only
// meaningful if the same flag is in Presence.
type Flags struct{ Presence, Values uint64 }

// Join merges src into fs, with flags present in src taking precedence.
func (fs *Flags) Join(src Flags) {
	fs.Presence |= src.Presence
	fs.Values &^= src.Presence
	fs.Values |= src.Values
}

// Set sets all flags in f to the boolean value in bit 0 of f.
func (fs *Flags) Set(f Bools) {
	id := uint64(f) &^ 1
	fs.Presence |= id
	fs.Values &^= id
	fs.Values |= uint64(f&1) * id
}

// Get reports whether any flag in f is set to true.
func (fs Flags) Get(f Bools) bool {
	return fs.Values&uint64(f) != 0
}

// Has reports whether any flag in f has been specified.
func (fs Flags) Has(f Bools) bool {
	return fs.Presence&uint64(f) != 0
}

// Clear removes all flags in f, making them unspecified.
func (fs *Flags) Clear(f Bools) {
	fs.Presence &^= uint64(f)
	fs.Values &^= uint64(f)
}
