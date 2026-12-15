// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2023 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

// Package yamltext implements syntactic processing of YAML as specified by
// YAML Ain't Markup Language revision 1.2.2 (2021-10-01). YAML is
// identified by the "application/yaml" media type (RFC 9512).
//
// This package mirrors the design of encoding/json/jsontext. A streaming
// [Decoder] reads a YAML stream as a sequence of [Token] and [Value] items,
// and a streaming [Encoder] writes them. It knows nothing of Go types; see
// the yaml package for that.
//
// # Data model
//
// A YAML stream is a sequence of documents, each with exactly one root
// node. Each document reads as one top-level value, so a multi-document
// stream reads like a stream of concatenated JSON values. Directives and
// document markers ("---" and "...") are handled internally and are not
// reported as tokens. A document may have at most 64 %TAG directives; more
// are a syntax error. An empty document reads as a null scalar.
//
// Nodes are reported as tokens whatever their presentation:
//   - A scalar is a single token whose [Kind] is resolved with the YAML 1.2
//     core schema (null, false, true, number or string). [ResolveKind]
//     applies the same rule to other text, and [Scalar] builds a token of
//     the resolved kind.
//   - A mapping is a [KindBeginMapping] token, then alternating key and
//     value nodes, then a [KindEndMapping] token. Keys may be any node,
//     including collections.
//   - A sequence is a [KindBeginSequence] token, then its entries, then a
//     [KindEndSequence] token.
//   - An alias is a [KindAlias] token, unless the Decoder expands aliases
//     ([ExpandAliases], the default).
//
// Tags, anchors and presentation styles are attached to tokens; see
// [Token.Tag], [Token.Anchor] and [Token.Style]. Comments are discarded.
//
// # Terminology
//
// This package uses the terms "encode" and "decode" for syntactic
// functionality that is concerned with processing YAML based on its grammar,
// and uses the terms "marshal" and "unmarshal" for semantic functionality
// that determines the meaning of YAML values as Go values and vice-versa.
//
// # Errors
//
// Syntactic errors are reported as a [*SyntacticError]. It records the byte
// offset, the 1-based line and column, and the location within the YAML
// value as a [Pointer]. Its message starts with "yaml: " and the position,
// and ends with the pointer:
//
//	yaml: line 3, column 1: invalid indentation or unexpected content (at "/a")
//
// Input that ends in the middle of a construct gives an error that matches
// [io.ErrUnexpectedEOF]. Exceeding a limit gives one that matches
// [ErrDepthLimit], [ErrByteLimit] or [ErrAliasLimit]. To report errors
// found at a higher level, [Decoder.TokenPosition], [Decoder.PeekPosition]
// and [Decoder.StackPosition] give the [Position] of tokens being decoded.
package yamltext
