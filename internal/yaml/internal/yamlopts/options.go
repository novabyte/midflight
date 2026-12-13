// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2023 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

// Package yamlopts implements the Options type shared by the yaml and
// yamltext packages.
package yamlopts

import (
	"math"

	"github.com/novabyte/midflight/internal/yaml/internal"
	"github.com/novabyte/midflight/internal/yaml/internal/yamlflags"
)

// Options is the interface implemented by all option types. The
// [internal.NotForPublicUse] parameter seals it.
type Options interface {
	// YAMLOptions is exported so that the yaml packages can implement
	// Options.
	YAMLOptions(internal.NotForPublicUse)
}

// Struct holds all options in a single struct. Unspecified options hold
// their zero value.
type Struct struct {
	Flags yamlflags.Flags

	CoderValues
	ArshalValues
}

// CoderValues are the non-boolean options used by the yamltext package.
type CoderValues struct {
	Indent     int   // yamlflags.Indent
	ByteLimit  int64 // yamlflags.ByteLimit
	DepthLimit int   // yamlflags.DepthLimit
	AliasLimit int64 // yamlflags.AliasLimit
}

// ArshalValues are the non-boolean options used by the yaml package.
type ArshalValues struct {
	// Marshalers and Unmarshalers hold a *yaml.Marshalers and a
	// *yaml.Unmarshalers as any, so that this package does not depend on
	// package yaml and reflect.
	Marshalers   any // yamlflags.Marshalers
	Unmarshalers any // yamlflags.Unmarshalers

	Format string // valid if yamlflags.FormatTag is set

	// KeyNaming holds the value of a yaml.Naming, which is declared in
	// package yaml and joined through JoinUnknownOption.
	KeyNaming int // yamlflags.KeyNaming

	// ReportUnknownKeys holds the func(error) of yaml.ReportUnknownKeys,
	// stored as any for the same reason as Marshalers.
	ReportUnknownKeys any // yamlflags.ReportUnknownKeys
}

// Default values for non-boolean options that are not specified.
const (
	DefaultIndent     = 2
	DefaultDepthLimit = 10000
)

// MaxIndent is the largest indent; larger values are clamped to it.
const MaxIndent = 16

// DefaultOptions are the options in effect when none are specified.
var DefaultOptions = Struct{
	Flags: yamlflags.Flags{
		Presence: uint64(yamlflags.DefaultTrueFlags),
		Values:   uint64(yamlflags.DefaultTrueFlags),
	},
}

// YAMLOptions marks *Struct as an option type.
func (*Struct) YAMLOptions(internal.NotForPublicUse) {}

// Indent is the option type for yamltext.WithIndent.
type Indent int

// ByteLimit is the option type for yamltext.WithByteLimit.
type ByteLimit int64

// DepthLimit is the option type for yamltext.WithDepthLimit.
type DepthLimit int

// AliasLimit is the option type for yamltext.WithAliasLimit.
type AliasLimit int64

// YAMLOptions marks the types above as option types.
func (Indent) YAMLOptions(internal.NotForPublicUse)     {}
func (ByteLimit) YAMLOptions(internal.NotForPublicUse)  {}
func (DepthLimit) YAMLOptions(internal.NotForPublicUse) {}
func (AliasLimit) YAMLOptions(internal.NotForPublicUse) {}

// GetUnknownOption looks up the option types declared in package yaml
// (e.g. *yaml.Marshalers). Package yaml sets it in its init.
var GetUnknownOption = func(Struct, Options) (any, bool) { panic("yaml: unknown option") }

// GetOption returns the value of the option set by setter and whether it
// was explicitly specified in opts.
func GetOption[T any](opts Options, setter func(T) Options) (T, bool) {
	structOpts, ok := opts.(*Struct)
	if !ok {
		var s Struct
		s.Join(opts)
		structOpts = &s
	}

	var zero T
	switch opt := setter(zero).(type) {
	case yamlflags.Bools:
		return any(structOpts.Flags.Get(opt)).(T), structOpts.Flags.Has(opt)
	case Indent:
		if !structOpts.Flags.Has(yamlflags.Indent) {
			return zero, false
		}
		return any(structOpts.Indent).(T), true
	case ByteLimit:
		if !structOpts.Flags.Has(yamlflags.ByteLimit) {
			return zero, false
		}
		return any(structOpts.ByteLimit).(T), true
	case DepthLimit:
		if !structOpts.Flags.Has(yamlflags.DepthLimit) {
			return zero, false
		}
		return any(structOpts.DepthLimit).(T), true
	case AliasLimit:
		if !structOpts.Flags.Has(yamlflags.AliasLimit) {
			return zero, false
		}
		return any(structOpts.AliasLimit).(T), true
	default:
		v, ok := GetUnknownOption(*structOpts, opt)
		return v.(T), ok
	}
}

// JoinUnknownOption joins the option types declared in package yaml (e.g.
// *yaml.Marshalers). Package yaml sets it in its init.
var JoinUnknownOption = func(Struct, Options) Struct { panic("yaml: unknown option") }

// Join merges srcs into dst, with later options taking precedence.
func (dst *Struct) Join(srcs ...Options) {
	for _, src := range srcs {
		switch src := src.(type) {
		case nil:
			continue
		case yamlflags.Bools:
			dst.Flags.Set(src)
		case Indent:
			dst.Flags.Set(yamlflags.Indent | 1)
			dst.Indent = int(src)
		case ByteLimit:
			dst.Flags.Set(yamlflags.ByteLimit | 1)
			dst.ByteLimit = int64(src)
		case DepthLimit:
			dst.Flags.Set(yamlflags.DepthLimit | 1)
			dst.DepthLimit = int(src)
		case AliasLimit:
			dst.Flags.Set(yamlflags.AliasLimit | 1)
			dst.AliasLimit = int64(src)
		case *Struct:
			dst.Flags.Join(src.Flags)
			if src.Flags.Has(yamlflags.NonBooleanFlags) {
				if src.Flags.Has(yamlflags.Indent) {
					dst.Indent = src.Indent
				}
				if src.Flags.Has(yamlflags.ByteLimit) {
					dst.ByteLimit = src.ByteLimit
				}
				if src.Flags.Has(yamlflags.DepthLimit) {
					dst.DepthLimit = src.DepthLimit
				}
				if src.Flags.Has(yamlflags.AliasLimit) {
					dst.AliasLimit = src.AliasLimit
				}
				if src.Flags.Has(yamlflags.Marshalers) {
					dst.Marshalers = src.Marshalers
				}
				if src.Flags.Has(yamlflags.Unmarshalers) {
					dst.Unmarshalers = src.Unmarshalers
				}
				if src.Flags.Has(yamlflags.FormatTag) {
					dst.Format = src.Format
				}
				if src.Flags.Has(yamlflags.KeyNaming) {
					dst.KeyNaming = src.KeyNaming
				}
				if src.Flags.Has(yamlflags.ReportUnknownKeys) {
					dst.ReportUnknownKeys = src.ReportUnknownKeys
				}
			}
		default:
			*dst = JoinUnknownOption(*dst, src)
		}
	}
}

// JoinWithoutCoderOptions is like Join but ignores options that only
// affect the yamltext Encoder or Decoder.
func (dst *Struct) JoinWithoutCoderOptions(srcs ...Options) {
	coderFlags := dst.Flags
	coderValues := dst.CoderValues
	dst.Join(srcs...)
	dst.Flags.Presence &^= uint64(yamlflags.AllCoderFlags)
	dst.Flags.Values &^= uint64(yamlflags.AllCoderFlags)
	dst.Flags.Presence |= coderFlags.Presence & uint64(yamlflags.AllCoderFlags)
	dst.Flags.Values |= coderFlags.Values & uint64(yamlflags.AllCoderFlags)
	dst.CoderValues = coderValues
}

// IndentOrDefault returns the configured number of spaces of indentation,
// clamped to MaxIndent, or the default if none or an indent of zero or
// less was specified.
func (dst *Struct) IndentOrDefault() int {
	if dst.Flags.Has(yamlflags.Indent) && dst.Indent > 0 {
		return min(dst.Indent, MaxIndent)
	}
	return DefaultIndent
}

// DepthLimitOrDefault returns the configured depth limit or the default.
// An explicit limit of zero or less means no limit and returns math.MaxInt.
func (dst *Struct) DepthLimitOrDefault() int {
	if dst.Flags.Has(yamlflags.DepthLimit) {
		if dst.DepthLimit <= 0 {
			return math.MaxInt
		}
		return dst.DepthLimit
	}
	return DefaultDepthLimit
}
