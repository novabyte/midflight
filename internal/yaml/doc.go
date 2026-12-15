// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2020 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

// Package yaml implements semantic processing of YAML as specified by
// YAML Ain't Markup Language revision 1.2.2 (2021-10-01). Semantic
// processing converts between Go values and YAML documents, while the
// [yamltext] package implements syntactic processing (encoding and
// decoding tokens).
//
// This package mirrors the design of the Go standard library's
// encoding/json/v2 package: the same functions ([Marshal], [Unmarshal] and
// their streaming variants), the same [Options] model, the same struct tag
// options (under the "yaml" key), and the same customization points
// ([Marshaler], [MarshalerTo], [Unmarshaler], [UnmarshalerFrom],
// [MarshalFunc], [UnmarshalFromFunc], etc.).
//
// # Documents
//
// A YAML stream holds zero or more documents. [Marshal] and [MarshalWrite]
// write a single document. [Unmarshal] and [UnmarshalRead] accept a stream
// with at most one document; an empty stream (or one with only comments)
// leaves the output unchanged and reports no error. For multi-document
// streams, call [MarshalEncode] and [UnmarshalDecode] repeatedly with a
// [yamltext.Encoder] or [yamltext.Decoder]; UnmarshalDecode reports
// [io.EOF] when no documents remain. [Documents] iterates over the
// documents read by a [yamltext.Decoder].
//
// Only the YAML 1.2 core schema is supported. There are no YAML 1.1
// features: no merge keys ("<<"), no yes/no/on/off booleans (they are
// strings), no sexagesimal numbers and no implicit timestamps. Comments are
// discarded. The decoder expands aliases by default (see
// [yamltext.ExpandAliases]).
//
// # Terminology
//
// This package uses the terms "marshal" and "unmarshal" for semantic
// functionality that converts between Go values and YAML, and the terms
// "encode" and "decode" for the syntactic functionality of [yamltext].
//
// # Type mapping
//
// The default representation of Go types is summarized below. See
// [Marshal] and [Unmarshal] for the full rules.
//
//	Go type                         YAML representation
//	-------                         -------------------
//	bool                            true or false
//	string                          string
//	int, int8, ..., int64           integer (decimal; 0o and 0x accepted)
//	uint, uint8, ..., uintptr       integer (decimal; 0o and 0x accepted)
//	float32, float64                float or integer, including .inf and .nan
//	[]byte, [N]byte                 !!binary string (base64)
//	slice, array                    sequence
//	map                             mapping (keys must be scalars)
//	struct                          mapping
//	pointer                         null or the underlying value
//	interface                       null or the underlying value
//	time.Time                       string in RFC 3339 format
//	time.Duration                   string in time.Duration.String format
//	                                (the integer 0 is accepted as well)
//	yamltext.Value                  any node, verbatim
//	encoding.TextMarshaler          string
//	encoding.TextUnmarshaler        string, number or boolean, as text
//
// Kinds are matched strictly when unmarshaling: a YAML number cannot be
// unmarshaled into a Go string, nor a string into a Go int. An explicit
// YAML null ("null", "~" or a node tagged !!null) sets any Go value to its
// zero value, except that with [DeleteNullMapEntries] it deletes the entry
// of a Go map, and with [SkipNullFields] it leaves a struct field as it
// is.
//
// When unmarshaling into a nil any, the Go type is chosen according to the
// YAML node:
//
//	YAML node                       Go type in any
//	---------                       --------------
//	null                            nil
//	true, false                     bool
//	string                          string
//	string tagged !!binary          []byte
//	integer                         int64, or uint64 if above math.MaxInt64
//	float                           float64
//	mapping                         map[string]any
//	sequence                        []any
//
// A mapping with a key that is not a string cannot be unmarshaled into
// map[string]any; the error wraps [yamltext.ErrNonStringKey]. A mapping
// unmarshaled into an any that holds a map[string]any is merged into it.
// An any holding another of the types above is replaced, while an any
// holding a value of another type (such as a pointer to a struct) is
// unmarshaled into, as with a non-empty interface.
//
// Map keys are written with their natural kind, so an int key becomes a
// YAML integer. Keys must be YAML scalars. Marshaling a map reports a
// [SemanticError] if its key type, or the dynamic type of an interface
// key, is a slice, an array (other than a byte array), a map or a struct
// (other than time.Time or a type with marshal methods). When
// unmarshaling, keys that are YAML collections are rejected, and:
//   - a key of a Go string kind requires a YAML string;
//   - integer and float keys require YAML numbers;
//   - bool keys require YAML booleans;
//   - [encoding.TextUnmarshaler] keys accept YAML strings, numbers and
//     booleans, whose text is passed to UnmarshalText as for values (so a
//     key 0x10 is the text "0x10").
//
// Keys that are distinct in YAML but unmarshal to the same Go value are
// duplicates, reported with an error matching [yamltext.ErrDuplicateKey]
// unless [yamltext.AllowDuplicateKeys] is set: for example "a" and
// "!foo a" into a map[string]T, or 1 and 1.0 into a map[float64]T. This
// applies to maps, map[string]any, struct fields and the unknown field of
// a struct. AllowDuplicateKeys is a decode option: pass it to [Unmarshal]
// or [UnmarshalRead], or set it on the [yamltext.Decoder] given to
// [UnmarshalDecode], which ignores decode options passed to it.
//
// # Empty values
//
// An empty node, such as "key:" with nothing after it, an entry "- " with
// no value, or a document that is only "---" or comments, is a null
// without any text. When unmarshaling, it is treated as absent and leaves
// the Go value unchanged, so that defaults survive:
//
//	cfg := Config{Port: 8080}
//	yaml.Unmarshal([]byte("Port:\n"), &cfg) // cfg.Port is still 8080
//
// In collections:
//   - an empty mapping value stores the zero value in a Go map, unless the
//     key is already present;
//   - an empty sequence entry appends the zero value to a Go slice;
//   - an empty entry leaves a Go array element unchanged.
//
// A nil pointer, interface or map stays nil. Functions and methods such as
// [UnmarshalerFrom] still receive the empty node, except as a map entry
// with [DeleteNullMapEntries] or a struct field with [SkipNullFields].
//
// # YAML Representation of Go structs
//
// A Go struct is represented as a YAML mapping, where each exported field
// is an entry. Its key is, by default, the exact Go field name, or a name
// derived from it with the [KeyNaming] option (e.g. max_conns for MaxConns
// with [SnakeCase]). The "yaml" struct tag customizes a field. Its value is
// a comma-separated list: the key (empty to keep the default), then
// options:
//
//	type Config struct {
//		Name    string            `yaml:"name"`
//		Port    int               `yaml:"port,omitzero"`
//		Tags    []string          `yaml:"tags,omitempty"`
//		Timeout time.Duration     `yaml:"timeout,format:sec"`
//		Extra   map[string]any    `yaml:",unknown"`
//		Secret  string            `yaml:"-"`
//	}
//
// The key may be single-quoted (e.g. `yaml:"'a,b'"`) to include commas or
// quotes. The name "-" (without options) ignores the field; use
// `yaml:"'-'"` for a key named "-". The supported options are:
//
//   - omitzero: The field is omitted when marshaling if its value is the
//     zero Go value, or if it has an "IsZero() bool" method that reports
//     true. See also [OmitZeroStructFields].
//
//   - omitempty: The field is omitted when marshaling if its value would
//     be encoded as a YAML null, an empty string, an empty mapping or an
//     empty sequence. Unlike encoding/json v1, false and 0 are not empty.
//
//   - nocase (or case:ignore): The key is matched case-insensitively when
//     unmarshaling, also ignoring underscores and dashes (e.g. "fooBar"
//     and "FOO_BAR").
//
//   - strictcase (or case:strict): The key is always matched exactly, even
//     with [MatchCaseInsensitiveKeys].
//
//   - flow: A mapping or sequence value of the field is written in flow
//     style (e.g. "ports: [80, 443]"). It has no effect on scalars or when
//     unmarshaling.
//
//   - inline: The fields of the field, which must be a struct or a pointer
//     to a struct, are promoted into the enclosing mapping. Embedded struct
//     fields without an explicit name are inlined implicitly. On a map with
//     a string key or a [yamltext.Value], inline behaves like unknown.
//
//   - unknown: The field, which must be a map with a string key or a
//     [yamltext.Value] holding a mapping, collects the mapping entries that
//     match no other field when unmarshaling, and its entries are written
//     after the other fields when marshaling. Unmarshaling merges into
//     existing entries and later keys win: in a [yamltext.Value], an entry
//     whose key is present replaces its value in place, and new keys
//     follow in input order. A [yamltext.Value] is stored in compact flow
//     style and written in the style of the encoder. When marshaling, a key
//     that matches a field already written (with the case-insensitive rules
//     of [MatchCaseInsensitiveKeys] or nocase) is a duplicate.
//
//   - format: The field uses an alternative representation. It must be the
//     last option. The values are:
//     base64, base64url, base32, base32hex, base16 (or hex), and array
//     for []byte and [N]byte (only base64 is tagged !!binary);
//     emitnull and emitempty for slices and maps, which override
//     [FormatNilSliceAsNull] and [FormatNilMapAsNull];
//     units (the default), sec, milli, micro and nano for time.Duration,
//     where all but units produce a number;
//     and for time.Time: the name of a layout constant from package time
//     (e.g. RFC3339, RFC3339Nano, DateOnly, DateTime, Kitchen, RFC1123),
//     unix, unixmilli, unixmicro or unixnano for a number relative to the
//     Unix epoch (unmarshaled as a time in UTC, with any fraction kept to
//     the nanosecond), or a custom layout (e.g. `format:'2006-01-02'`).
//
// Any other option is an error, reported when the struct type is first
// used, so that typos (e.g. omitEmpty) and options of other libraries
// (e.g. string or embed) are not ignored silently.
//
// Fields of inlined structs follow the visibility rules of Go embedding:
// if several fields share a key, the shallowest one wins, then one with an
// explicit name, and otherwise all of them are ignored. Two fields of the
// same struct that share a key are an error.
//
// When unmarshaling, unknown keys are stored in the unknown field if there
// is one, and ignored otherwise. With [RejectUnknownKeys], they are an
// error wrapping [ErrUnknownKey]. A key that matches the same field twice
// (e.g. "name" and "Name" with case-insensitive matching) is a duplicate.
// Mapping keys of a struct must be YAML strings.
//
// # Comparison with encoding/json/v2
//
// The semantics follow json/v2 unless YAML requires otherwise:
//
//   - The struct tag key is "yaml". The default key of a field is its exact
//     Go name and matching is case-sensitive, as in json/v2, unless
//     [KeyNaming] selects another naming style. The json/v2 option embed is
//     spelled inline, and case:ignore and case:strict are also accepted as
//     nocase and strictcase. The json/v2 "unknown" fallback is the unknown
//     option. There is no string option, and there is a flow option.
//
//   - An empty node is absent when unmarshaling (see "Empty values"), while
//     JSON has no empty values.
//
//   - YAML has native integers, floats, NaN and infinities, so integers
//     and floats are never quoted and NaN and ±Inf marshal successfully.
//     Integers in a map key are written as YAML integers.
//
//   - []byte marshals as a !!binary string. time.Duration has a default
//     string representation, and unmarshals the integer 0 as well.
//
//   - [encoding.TextUnmarshaler] receives the text of a YAML number or
//     boolean as written (e.g. 1024, 0x10 or True), not only that of a
//     string, since YAML does not quote scalars that a type parses from
//     text.
//
//   - Values unmarshaled into a nil any use int64 and uint64 for integers
//     instead of float64.
//
//   - [Unmarshaler] and [UnmarshalFunc] receive the YAML node as a
//     standalone document in compact flow style, with aliases expanded.
//     [Marshaler] and [MarshalFunc] may return any single node in block or
//     flow style.
//
//   - As in json/v2, [MarshalToFunc], [UnmarshalFromFunc], [MarshalerTo]
//     and [UnmarshalerFrom] may fall through by returning
//     [errors.ErrUnsupported] without writing or reading anything, while
//     the other functions and methods must not return it.
//
//   - Errors are fatal: unmarshaling stops at the first error. A
//     [SemanticError] reports the line and column of the offending node.
//     An error returned by an [UnmarshalerFrom], [Unmarshaler],
//     [UnmarshalFromFunc] or [UnmarshalFunc] is located at the start of the
//     node passed to it, unless it is a [SemanticError] that already has a
//     position (e.g. from a nested call to [UnmarshalDecode]).
//
// # Errors
//
// Errors converting between Go values and YAML are a [*SemanticError], and
// syntax errors are a [*yamltext.SyntacticError]. Both locate the error
// with a [yamltext.Pointer] and, when unmarshaling, a line and column,
// which [Position] extracts from either. Their messages start with "yaml: "
// and share one layout, with the position first and the pointer last:
//
//	yaml: line 2, column 9: cannot unmarshal YAML string "eighty" into Go int (at "/server/port")
//	yaml: line 3, column 1: invalid indentation or unexpected content (at "/a")
//	yaml: cannot marshal from Go chan int (at "/a")
//
// Input that ends in the middle of a construct (e.g. an unterminated
// quoted scalar or flow collection) is a syntax error that matches
// [io.ErrUnexpectedEOF]. The limits of [yamltext.WithDepthLimit],
// [yamltext.WithByteLimit] and alias expansion (relative to the input, at
// most 1<<20 replayed tokens per document, and [yamltext.WithAliasLimit])
// are errors that match [yamltext.ErrDepthLimit], [yamltext.ErrByteLimit]
// and [yamltext.ErrAliasLimit]. Decode options such as these, passed to
// [Unmarshal] or [UnmarshalRead], configure the Decoder they create.
//
// Messages quote text from the input, such as keys, values, alias names
// and tag handles, escaped as by strconv.Quote and shortened to about 100
// bytes by eliding the middle with "…". So a long or malicious input cannot
// produce a long message or one with control or bidirectional characters.
// Errors returned by methods and functions such as UnmarshalText are
// reported as they are.
package yaml
