// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2023 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

package yamltext

import (
	"github.com/novabyte/midflight/internal/yaml/internal/yamlflags"
	"github.com/novabyte/midflight/internal/yaml/internal/yamlopts"
)

// Options configures [NewEncoder], [Encoder.Reset], [NewDecoder], and
// [Decoder.Reset] with specific features. Each function takes in a
// variadic list of options, where properties set in latter options
// override the value of previously set properties.
//
// There is a single Options type, which is used with both encoding and
// decoding. Some options affect both operations, while others only affect
// one operation. Options of the yaml package may also be passed to this
// package. They do not change encoding or decoding, but the Encoder or
// Decoder keeps them, and yaml's MarshalEncode and UnmarshalDecode apply
// them, below the options passed to those calls.
//
// Options that do not affect a particular operation are ignored.
type Options = yamlopts.Options

// AllowDuplicateKeys specifies that YAML mappings may contain duplicate
// keys. Disabling the duplicate key check may provide performance benefits,
// but breaks compliance with the YAML specification, which requires keys
// to be unique. Only scalar keys are checked for duplicates.
//
// This affects either encoding or decoding.
func AllowDuplicateKeys(v bool) Options {
	if v {
		return yamlflags.AllowDuplicateKeys | 1
	}
	return yamlflags.AllowDuplicateKeys
}

// AllowInvalidUTF8 specifies that YAML scalars may contain invalid UTF-8,
// which will be mangled as the Unicode replacement character, U+FFFD. This
// causes the Encoder or Decoder to break compliance with the YAML
// specification.
//
// This affects either encoding or decoding.
func AllowInvalidUTF8(v bool) Options {
	if v {
		return yamlflags.AllowInvalidUTF8 | 1
	}
	return yamlflags.AllowInvalidUTF8
}

// ExpandAliases specifies that the Decoder replaces each alias with a copy
// of the tokens of the node that it refers to, so [KindAlias] tokens are
// never reported. Replayed tokens carry no anchors. It is enabled by
// default; when disabled, aliases are reported as [KindAlias] tokens.
//
// These are errors:
//   - an alias to an enclosing node (a recursive structure);
//   - an expansion that grows out of proportion to the size of the input,
//     as in "billion laughs" attacks (it matches [ErrAliasLimit]).
//
// The budget relative to the input grows with the input read, so a large
// input (comments included) allows a large expansion. Whatever the input,
// the aliases of a document replay at most 1<<20 (1,048,576) tokens,
// however short, and [WithAliasLimit] can also cap the bytes they produce
// in each document. Exceeding either also matches [ErrAliasLimit].
//
// This only affects decoding.
func ExpandAliases(v bool) Options {
	if v {
		return yamlflags.ExpandAliases | 1
	}
	return yamlflags.ExpandAliases
}

// FlowStyle specifies that the Encoder writes collections in flow style
// (such as {a: [1, 2]}) instead of block style, unless a token outside any
// flow collection requests [StyleBlock]. Otherwise, block style is used
// unless a token requests [StyleFlow].
//
// This only affects encoding.
func FlowStyle(v bool) Options {
	if v {
		return yamlflags.FlowStyle | 1
	}
	return yamlflags.FlowStyle
}

// WithIndent specifies the number of spaces by which nested block
// collections are indented, from 1 to 16. A value of zero or less selects
// the default of two spaces, and a value above 16 is treated as 16. YAML
// does not permit tabs for indentation.
//
// This only affects encoding.
func WithIndent(n int) Options {
	if n <= 0 {
		n = yamlopts.DefaultIndent
	}
	return yamlopts.Indent(min(n, yamlopts.MaxIndent))
}

// IndentlessSequences specifies that the Encoder writes a block sequence
// that is the value of a block mapping entry with its "- " entries at the
// indentation of the key, as in:
//
//	key:
//	- a
//	- b
//
// which is the style used by Kubernetes, for example. Otherwise the
// entries are indented as for any other nested block collection. Sequences
// nested directly within sequences are unaffected.
//
// This only affects encoding.
func IndentlessSequences(v bool) Options {
	if v {
		return yamlflags.IndentlessSequences | 1
	}
	return yamlflags.IndentlessSequences
}

// WithByteLimit sets a limit on the number of bytes of input or output of
// each document in a stream. The count starts afresh with every document.
// A limit of zero or less means no limit, which is the default. Exceeding
// the limit is an error that matches [ErrByteLimit].
//
// When decoding, a document is counted from its "---" marker or, without
// one, from the end of the previous document. UTF-16 and UTF-32 input read
// from an io.Reader is converted to UTF-8 in full, so the limit applies to
// the whole of it, as if it were one document.
//
// This affects either encoding or decoding.
func WithByteLimit(n int64) Options {
	return yamlopts.ByteLimit(max(n, 0))
}

// WithDepthLimit sets a limit on the maximum nesting depth of collections.
// A limit of zero or less means no limit. The default limit is 10000.
// Exceeding the limit is an error that matches [ErrDepthLimit].
//
// This affects either encoding or decoding.
func WithDepthLimit(n int) Options {
	return yamlopts.DepthLimit(max(n, 0))
}

// WithAliasLimit sets a limit on the number of bytes of text that alias
// expansion (see [ExpandAliases]) produces in each document. It bounds the
// time and memory that aliases may cost whatever the size of the input.
// The count starts afresh with every document. A limit of zero or less
// means no limit, which is the default. The limits of ExpandAliases apply
// too: the budget relative to the size of the input, and the cap of 1<<20
// tokens replayed in each document.
//
// Every token replayed for an alias counts the length of its content plus
// one byte. It counts again when replayed within an anchored collection,
// whose recording copies it. Collection start and end tokens have no
// content.
//
// Exceeding the limit is an error that matches [ErrAliasLimit], located at
// the alias being expanded.
//
// This only affects decoding.
func WithAliasLimit(n int64) Options {
	return yamlopts.AliasLimit(max(n, 0))
}
