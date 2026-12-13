// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2020 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

package yamltext

import (
	"errors"
	"io"
	"unicode/utf8"
	"unsafe"
)

// Errors reported by AppendUnquote.
var (
	errUnquoteBefore     = errors.New("unexpected content before the scalar")
	errUnquoteAfter      = errors.New("unexpected content after the scalar")
	errUnquoteProperties = errors.New("cannot unquote a scalar with a tag or anchor")
	errUnquoteBlock      = errors.New("cannot unquote a block scalar")
	errUnquoteNotScalar  = errors.New("cannot unquote a node that is not a scalar")
)

// AppendQuote appends src to dst as a YAML double-quoted scalar
// (section 7.3.1) and returns the extended buffer.
//
// The output is always a single line. These are written as escape
// sequences (5.7 c-ns-esc-char), in short forms such as \n, \t, \0, \e,
// \N, \L and \P where possible: double quotes, backslashes, line breaks,
// tabs, and every character that is not printable (5.1 c-printable) or
// that may be mistaken for a line break (U+0085, U+2028 and U+2029) or a
// byte order mark. All other characters, including non-ASCII ones, are
// written as is.
//
// Invalid UTF-8 bytes are replaced with the Unicode replacement character,
// U+FFFD, and a [*SyntacticError] is reported after the entire quoted
// scalar has been appended. Its ByteOffset is the offset within src of the
// first invalid byte, and it wraps an error describing the invalid UTF-8.
// No other error is possible.
//
// The dst must not overlap with the src.
func AppendQuote[Bytes ~[]byte | ~string](dst []byte, src Bytes) ([]byte, error) {
	s := asString(src)
	dst = appendDoubleQuoted(dst, s)
	if !utf8.ValidString(s) {
		return dst, newSyntacticError(int64(firstInvalidUTF8(s)), 0, 0, "", errInvalidUTF8)
	}
	return dst, nil
}

// AppendUnquote appends the content of src, which must be exactly one YAML
// flow scalar, to dst and returns the extended buffer.
//
// The scalar may be double-quoted (7.3.1), single-quoted (7.3.2) or plain
// (7.3.3), and may span multiple lines. Its content is obtained exactly as
// by a [Decoder]: escape sequences are processed and line folding is
// applied (6.5). The content of a plain scalar is appended as written,
// whatever kind it resolves to, so "null" appends "null" and "0x10"
// appends "0x10".
//
// The src must contain nothing but the scalar: no leading or trailing
// white space or line breaks, no comments, document markers, directives or
// byte order mark, and no tag or anchor. A collection, a block scalar, an
// alias or any trailing content is reported as an error.
//
// Invalid UTF-8 bytes within the scalar are replaced with the Unicode
// replacement character, U+FFFD, and a [*SyntacticError] is reported after
// the content has been appended, with the ByteOffset of the first invalid
// byte in src. Any other error is also a [*SyntacticError], and dst is then
// returned unchanged.
//
// The dst must not overlap with the src.
func AppendUnquote[Bytes ~[]byte | ~string](dst []byte, src Bytes) ([]byte, error) {
	b := asBytes(src)
	valid := utf8.Valid(b)
	var d *Decoder
	if valid {
		d = getBufferedDecoder(b)
	} else {
		d = getBufferedDecoder(b, AllowInvalidUTF8(true))
	}
	defer putBufferedDecoder(d)

	tok, err := d.ReadToken()
	if err != nil {
		if err == io.EOF {
			err = newSyntacticError(0, 0, 0, "", io.ErrUnexpectedEOF)
		}
		return dst, err
	}
	offset, line, column := d.lastTokenPosition()
	switch {
	case offset != 0:
		err = errUnquoteBefore
	case tok.kind == KindBeginMapping || tok.kind == KindBeginSequence || tok.kind == KindAlias:
		err = errUnquoteNotScalar
	case tok.tag != "" || tok.anchor != "":
		err = errUnquoteProperties
	case tok.style == StyleLiteral || tok.style == StyleFolded:
		err = errUnquoteBlock
	case d.InputOffset() != int64(len(b)):
		offset, line, column = d.InputOffset(), 0, 0
		err = errUnquoteAfter
	}
	if err != nil {
		return dst, newSyntacticError(offset, line, column, "", err)
	}
	if !valid {
		dst = appendValidUTF8(dst, tok.str)
		return dst, newSyntacticError(int64(firstInvalidUTF8(unsafeString(b))), 0, 0, "", errInvalidUTF8)
	}
	return append(dst, tok.str...), nil
}

// AppendFormat formats the YAML stream in src, which must contain one or
// more documents, according to the provided encoder options and appends
// the result to dst. Each document is re-encoded as by [Value.Format].
// Every document after the first starts with "---". Comments, directives
// and document end markers ("...") are not kept.
//
// The options also configure the decoding of src, so for example
// [AllowDuplicateKeys] permits duplicate keys.
//
// For a single document, the result is identical to that of
// [Value.Format]: single-line output has no final line break, and
// multi-line output ends with one.
//
// The dst and src may overlap. If an error is reported, then the entirety
// of src is appended to dst. A src without any documents is reported as an
// error.
func AppendFormat[Bytes ~[]byte | ~string](dst []byte, src Bytes, opts ...Options) ([]byte, error) {
	b := asBytes(src)
	d := getBufferedDecoder(b, opts...)
	defer putBufferedDecoder(d)
	e := getBufferedEncoder(opts...)
	defer putBufferedEncoder(e)
	if err := e.s.copyTokens(d, copyStream); err != nil {
		return append(dst, b...), err
	}
	return append(dst, trimValue(e.bytes())...), nil
}

// firstInvalidUTF8 returns the index of the first invalid UTF-8 byte in s,
// or len(s) if s is valid.
func firstInvalidUTF8(s string) int {
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			return i
		}
		i += size
	}
	return len(s)
}

// asString returns the content of b as a string without copying. The
// result must not be retained beyond the lifetime of b's contents. A string
// is two words and a slice three, so the size of b tells which the type
// argument is.
func asString[Bytes ~[]byte | ~string](b Bytes) string {
	if unsafe.Sizeof(b) == unsafe.Sizeof("") {
		return *(*string)(unsafe.Pointer(&b))
	}
	return unsafeString(*(*[]byte)(unsafe.Pointer(&b)))
}

// asBytes returns the content of b as a byte slice without copying.
// The result must not be modified, nor retained beyond the lifetime of b's
// contents.
func asBytes[Bytes ~[]byte | ~string](b Bytes) []byte {
	if unsafe.Sizeof(b) == unsafe.Sizeof("") {
		s := *(*string)(unsafe.Pointer(&b))
		return unsafe.Slice(unsafe.StringData(s), len(s))
	}
	return *(*[]byte)(unsafe.Pointer(&b))
}
