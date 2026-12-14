// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2023 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

package yaml

import (
	"fmt"
	"strconv"

	"github.com/novabyte/midflight/internal/yaml/internal"
	"github.com/novabyte/midflight/internal/yaml/internal/yamlflags"
	"github.com/novabyte/midflight/internal/yaml/internal/yamlopts"
)

// Options configure [Marshal], [MarshalWrite], [MarshalEncode],
// [Unmarshal], [UnmarshalRead] and [UnmarshalDecode]. Every function
// accepts a variadic list of options; when the same property is set more
// than once, the last setting wins.
//
// Options is the same type as [yamltext.Options], so options of the
// syntactic layer (e.g. [yamltext.WithIndent] or [yamltext.FlowStyle]) may
// be passed to the functions of this package and vice versa. Options that
// do not apply to an operation are ignored.
//
// A value of Options holds one or more properties. Constructors such as
// [Deterministic] return a single property, [JoinOptions] merges several
// values into one, and [GetOption] retrieves a property:
//
//	opts := yaml.JoinOptions(yaml.Deterministic(true), yamltext.FlowStyle(true))
//	v, ok := yaml.GetOption(opts, yaml.Deterministic) // true, true
type Options = yamlopts.Options

// JoinOptions coalesces the provided list of options into a single Options.
// Properties set in later options override the value of previously set
// properties.
func JoinOptions(srcs ...Options) Options {
	var dst yamlopts.Struct
	dst.Join(srcs...)
	return &dst
}

// GetOption returns the value of the property set by setter in opts and
// reports whether it was explicitly specified. [MarshalerTo] and
// [UnmarshalerFrom] methods and [MarshalToFunc] and [UnmarshalFromFunc]
// functions typically use it to inspect the options of the coder (see
// [yamltext.Encoder.Options]), and can then usually ignore the second
// result.
func GetOption[T any](opts Options, setter func(T) Options) (T, bool) {
	return yamlopts.GetOption(opts, setter)
}

// DefaultOptions returns the full set of options that define the default
// behavior of this package and of yamltext. Every boolean option is
// present with its default value, as are the default indent, depth limit
// and key naming ([GoName]).
func DefaultOptions() Options {
	booleans := uint64(yamlflags.AllFlags &^ yamlflags.NonBooleanFlags &^ yamlflags.WithinMarshalCall)
	return &yamlopts.Struct{
		Flags: yamlflags.Flags{
			Presence: booleans | uint64(yamlflags.Indent|yamlflags.DepthLimit|yamlflags.KeyNaming),
			Values:   uint64(yamlflags.DefaultTrueFlags),
		},
		CoderValues: yamlopts.CoderValues{
			Indent:     yamlopts.DefaultIndent,
			DepthLimit: yamlopts.DefaultDepthLimit,
		},
	}
}

// Deterministic specifies that the same input value will be serialized as
// the exact same output bytes. Different processes of the same program
// will serialize equal values to the same bytes, but different versions of
// the same program are not guaranteed to produce the exact same bytes.
//
// Map entries are sorted by key: integer and float keys by numeric value,
// boolean keys with false first, and all other keys by the lexicographic
// order of their text.
//
// This only affects marshaling and is ignored when unmarshaling.
func Deterministic(v bool) Options {
	if v {
		return yamlflags.Deterministic | 1
	}
	return yamlflags.Deterministic
}

// FormatNilMapAsNull specifies that a nil Go map should marshal as a YAML
// null instead of the default representation as an empty mapping. Map
// fields marked with `format:emitempty` still marshal as an empty mapping.
//
// This only affects marshaling and is ignored when unmarshaling.
func FormatNilMapAsNull(v bool) Options {
	if v {
		return yamlflags.FormatNilMapAsNull | 1
	}
	return yamlflags.FormatNilMapAsNull
}

// FormatNilSliceAsNull specifies that a nil Go slice should marshal as a
// YAML null instead of the default representation as an empty sequence
// (or an empty binary string for []byte). Slice fields marked with
// `format:emitempty` still marshal as an empty sequence.
//
// This only affects marshaling and is ignored when unmarshaling.
func FormatNilSliceAsNull(v bool) Options {
	if v {
		return yamlflags.FormatNilSliceAsNull | 1
	}
	return yamlflags.FormatNilSliceAsNull
}

// OmitZeroStructFields specifies that a Go struct should marshal without
// the fields whose value is zero, as reported by an "IsZero() bool" method
// if present, and otherwise by comparison with the zero Go value. This is
// equivalent to the `omitzero` tag option on every field of the struct.
//
// This only affects marshaling and is ignored when unmarshaling.
func OmitZeroStructFields(v bool) Options {
	if v {
		return yamlflags.OmitZeroStructFields | 1
	}
	return yamlflags.OmitZeroStructFields
}

// MatchCaseInsensitiveKeys specifies that YAML mapping keys match Go struct
// field names case-insensitively, also ignoring underscores and dashes,
// unless the field has the `strictcase` (or `case:strict`) tag option.
// Fields with `nocase` (or `case:ignore`) always match case-insensitively.
// The name of a field is its explicit name or the name derived by
// [KeyNaming], so with [SnakeCase] a field MaxConns matches "max_conns",
// "maxConns" and "MAX-CONNS".
//
// When unmarshaling, it affects which field a key matches, and keys that
// match the same field are duplicates. When marshaling, it only affects
// conflict detection: a key of an inlined fallback (`inline` or `unknown`)
// field that matches a known field already written to the same mapping is
// an error matching [yamltext.ErrDuplicateKey], unless
// [yamltext.AllowDuplicateKeys] is set. Fields with `nocase` are checked
// even without this option.
func MatchCaseInsensitiveKeys(v bool) Options {
	if v {
		return yamlflags.MatchCaseInsensitiveKeys | 1
	}
	return yamlflags.MatchCaseInsensitiveKeys
}

// Naming selects how the name of a struct field without an explicit name
// in its `yaml` tag is derived from the Go field name. See [KeyNaming], and
// [Naming.Name] to derive a name outside of a struct.
type Naming uint8

// The naming styles of [KeyNaming], with the name each derives from the
// Go field name MaxConns.
const (
	GoName         Naming = iota // the exact Go name: MaxConns (the default)
	SnakeCase                    // lowercase words separated by underscores: max_conns
	KebabCase                    // lowercase words separated by dashes: max-conns
	LowerCamelCase               // words joined, all but the first capitalized: maxConns
	LowerCase                    // lowercase words joined together: maxconns
)

// numNamings is the number of Naming styles.
const numNamings = int(LowerCase) + 1

// String returns the name of the naming style, e.g. "SnakeCase".
func (n Naming) String() string {
	switch n {
	case GoName:
		return "GoName"
	case SnakeCase:
		return "SnakeCase"
	case KebabCase:
		return "KebabCase"
	case LowerCamelCase:
		return "LowerCamelCase"
	case LowerCase:
		return "LowerCase"
	}
	return "Naming(" + strconv.Itoa(int(n)) + ")"
}

// Name returns the YAML mapping key that the naming style n derives from
// the Go field name goName, as for a struct field without an explicit name
// in its yaml tag (see [KeyNaming]). An unknown Naming value is treated as
// GoName.
func (n Naming) Name(goName string) string {
	if int(n) >= numNamings {
		n = GoName
	}
	return deriveName(goName, n)
}

// KeyNaming specifies how the YAML mapping key of a struct field without
// an explicit name in its `yaml` tag is derived from the Go field name. It
// applies when marshaling and when matching keys while unmarshaling.
// Explicit names always win, and [MatchCaseInsensitiveKeys] and the
// `nocase` tag option apply on top of the derived name. The default is
// [GoName], the exact Go name. An unknown Naming value is treated as
// GoName.
//
// The Go name is split into words:
//   - before an uppercase letter that follows a lowercase letter or a
//     digit, so a digit never starts a word;
//   - before the last uppercase letter of an uppercase run that is
//     followed by a lowercase letter;
//   - at underscores, which are dropped.
//
// A lowercase "s" right after an uppercase run, at the end of the name or
// before an uppercase letter or an underscore, stays with the run as a
// plural. For example:
//
//	Go name     SnakeCase   KebabCase   LowerCamelCase  LowerCase
//	MaxConns    max_conns   max-conns   maxConns        maxconns
//	HTTPPort    http_port   http-port   httpPort        httpport
//	UserID      user_id     user-id     userId          userid
//	UserIDs     user_ids    user-ids    userIds         userids
//	URLs        urls        urls        urls            urls
//	Port8080    port8080    port8080    port8080        port8080
//	TLS_Cert    tls_cert    tls-cert    tlsCert         tlscert
//
// Two fields of a struct with equal derived names conflict, as do fields
// with the same explicit name.
func KeyNaming(n Naming) Options {
	if int(n) >= numNamings {
		n = GoName
	}
	return keyNamingOption(n)
}

// RejectUnknownKeys specifies that unknown mapping keys should be rejected
// when unmarshaling a YAML mapping into a Go struct, even if there is a
// field to store unknown keys (see the `unknown` tag option). The error
// wraps [ErrUnknownKey]. By default, unknown keys are stored in the unknown
// field if present, and otherwise ignored.
//
// This only affects unmarshaling and is ignored when marshaling.
func RejectUnknownKeys(v bool) Options {
	if v {
		return yamlflags.RejectUnknownKeys | 1
	}
	return yamlflags.RejectUnknownKeys
}

// ReportUnknownKeys specifies a function that reports the unknown mapping
// keys rejected by [RejectUnknownKeys] instead of failing. For each one,
// unmarshaling calls fn with the error it would have returned (a
// [*SemanticError] wrapping [ErrUnknownKey], with the position of the
// key), skips the key and its value, and goes on. The error owns its text,
// but fn must not keep other memory lent by the Decoder.
//
// A nil fn, the default, makes unknown keys errors again. Without
// RejectUnknownKeys, fn is never called.
//
// This only affects unmarshaling and is ignored when marshaling.
func ReportUnknownKeys(fn func(error)) Options {
	return reportUnknownKeysOption(fn)
}

// DeleteNullMapEntries specifies that an explicit YAML null ("null", "~"
// or a node tagged !!null) as the value of a mapping entry unmarshaled into
// a Go map deletes the entry with that key (or does not add it) instead of
// storing the zero value. A mapping unmarshaled onto a map then patches it
// as a JSON merge patch (RFC 7386) does. An empty node ("key:" with
// nothing after it) leaves an existing entry as it is and adds no new one,
// so a map never holds a null read from YAML.
//
// It applies to every Go map at any depth, including in the elements of a
// sequence (which a sequence replaces whole), and to the map[string]any of
// an any. It applies whatever the type of the map values: functions and
// methods of pointer, interface and other value types do not receive the
// null. It does not apply to:
//   - a null that is the whole value of a map or of a struct field, which
//     still sets it to its zero value (see [SkipNullFields] for the
//     field);
//   - the unknown field of a struct (see the unknown tag option), which
//     keeps its null entries.
//
// This only affects unmarshaling and is ignored when marshaling.
func DeleteNullMapEntries(v bool) Options {
	if v {
		return yamlflags.DeleteNullMapEntries | 1
	}
	return yamlflags.DeleteNullMapEntries
}

// SkipNullFields specifies that an explicit YAML null ("null", "~" or a
// node tagged !!null) as the value of a mapping entry unmarshaled into a
// field of a Go struct leaves the field as it is, as an empty node does,
// instead of storing its zero value. A mapping unmarshaled onto a struct
// then changes only the fields it gives a value, so that a null in a
// layer of configuration keeps the value of the layer below.
//
// It applies to the fields of every struct at any depth, embedded fields
// included, whatever their type: functions and methods of the field's
// type receive neither the null nor an empty node, and no pointer to an
// embedded struct is allocated for them. A struct that starts from its
// zero value, such as the element of a sequence, keeps the zero value of
// the field. It does not apply to:
//   - a null that is the whole value unmarshaled, a map entry (see
//     [DeleteNullMapEntries]) or a sequence element, which still sets its
//     zero value;
//   - the unknown field of a struct (see the unknown tag option), which
//     keeps its null entries.
//
// This only affects unmarshaling and is ignored when marshaling.
func SkipNullFields(v bool) Options {
	if v {
		return yamlflags.SkipNullFields | 1
	}
	return yamlflags.SkipNullFields
}

// WithMarshalers specifies a list of type-specific marshalers to use, which
// can override the default YAML serialization of Go values. See
// [MarshalFunc] and [MarshalToFunc].
//
// This only affects marshaling and is ignored when unmarshaling.
func WithMarshalers(v *Marshalers) Options {
	return (*marshalersOption)(v)
}

// WithUnmarshalers specifies a list of type-specific unmarshalers to use,
// which can override the default YAML deserialization of Go values. See
// [UnmarshalFunc] and [UnmarshalFromFunc].
//
// This only affects unmarshaling and is ignored when marshaling.
func WithUnmarshalers(v *Unmarshalers) Options {
	return (*unmarshalersOption)(v)
}

// These option types are declared here instead of in yamlopts, so that
// yamlopts does not depend on reflect. They reach yamlopts through the
// hooks set in init.
type (
	marshalersOption        Marshalers
	unmarshalersOption      Unmarshalers
	keyNamingOption         Naming
	reportUnknownKeysOption func(error)
)

func (*marshalersOption) YAMLOptions(internal.NotForPublicUse)       {}
func (*unmarshalersOption) YAMLOptions(internal.NotForPublicUse)     {}
func (keyNamingOption) YAMLOptions(internal.NotForPublicUse)         {}
func (reportUnknownKeysOption) YAMLOptions(internal.NotForPublicUse) {}

// keyNaming returns the KeyNaming option in effect in o. An out-of-range
// value, which only a corrupt option could hold, selects GoName.
func keyNaming(o *yamlopts.Struct) Naming {
	if n := uint(o.KeyNaming); n < uint(numNamings) {
		return Naming(n)
	}
	return GoName
}

// init sets the yamlopts hooks that get and join the option types declared
// above.
func init() {
	yamlopts.GetUnknownOption = func(src yamlopts.Struct, zero yamlopts.Options) (any, bool) {
		switch zero.(type) {
		case *marshalersOption:
			m, _ := src.Marshalers.(*Marshalers)
			return m, src.Flags.Has(yamlflags.Marshalers)
		case *unmarshalersOption:
			u, _ := src.Unmarshalers.(*Unmarshalers)
			return u, src.Flags.Has(yamlflags.Unmarshalers)
		case keyNamingOption:
			if !src.Flags.Has(yamlflags.KeyNaming) {
				return GoName, false
			}
			return keyNaming(&src), true
		case reportUnknownKeysOption:
			fn, _ := src.ReportUnknownKeys.(func(error))
			return fn, src.Flags.Has(yamlflags.ReportUnknownKeys)
		default:
			panic(fmt.Sprintf("yaml: unknown option %T", zero))
		}
	}
	yamlopts.JoinUnknownOption = func(dst yamlopts.Struct, src yamlopts.Options) yamlopts.Struct {
		switch src := src.(type) {
		case *marshalersOption:
			dst.Flags.Set(yamlflags.Marshalers | 1)
			dst.Marshalers = nil
			if src != nil {
				dst.Marshalers = (*Marshalers)(src)
			}
		case *unmarshalersOption:
			dst.Flags.Set(yamlflags.Unmarshalers | 1)
			dst.Unmarshalers = nil
			if src != nil {
				dst.Unmarshalers = (*Unmarshalers)(src)
			}
		case keyNamingOption:
			dst.Flags.Set(yamlflags.KeyNaming | 1)
			dst.KeyNaming = int(src)
		case reportUnknownKeysOption:
			dst.Flags.Set(yamlflags.ReportUnknownKeys | 1)
			dst.ReportUnknownKeys = nil
			if src != nil {
				dst.ReportUnknownKeys = (func(error))(src)
			}
		default:
			panic(fmt.Sprintf("yaml: unknown option %T", src))
		}
		return dst
	}
}
