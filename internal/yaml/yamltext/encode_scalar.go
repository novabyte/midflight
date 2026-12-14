// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"strings"
	"unicode/utf8"

	"github.com/novabyte/midflight/internal/yaml/internal/yamlflags"
)

// maxImplicitKey is the maximum length of an implicit key in characters.
// An implicit key, with its properties and the separation before ":", is
// one line of at most 1024 characters ([154] ns-s-implicit-yaml-key and
// [155] c-s-implicit-json-key).
const maxImplicitKey = 1024

// keyTooLong reports whether text followed by extra ASCII characters is too
// long for an implicit key. Characters are counted as the Decoder does.
func keyTooLong(text string, extra int) bool {
	return len(text)+extra > maxImplicitKey &&
		utf8.RuneCountInString(text)+extra > maxImplicitKey
}

// writeScalar writes a scalar node.
func (s *encoderState) writeScalar(t *Token) error {
	p := &s.frames[len(s.frames)-1]
	if err := checkProps(t); err != nil {
		return err
	}
	text, f := s.scalarText(t)
	unique := s.keyUnique
	if f&sfInvalidUTF8 != 0 {
		unique = false // distinct strings may become equal once fixed
		if !s.Flags.Get(yamlflags.AllowInvalidUTF8) {
			return errInvalidUTF8
		}
		s.fixBuf = appendValidUTF8(s.fixBuf[:0], text)
		text = unsafeString(s.fixBuf)
		f = analyzeScalar(text)
	}

	isKey := p.kind == KindBeginMapping && p.length%2 == 0
	explicit := false
	ctx := s.context(p, false)
	if isKey && !p.flow && (t.style == StyleLiteral || t.style == StyleFolded) {
		// A key that requests a block scalar uses the explicit "? " form.
		// Other multi-line keys are double-quoted implicit keys unless
		// they are too long.
		ectx := s.context(p, true)
		style, _, err := s.chooseStyle(t, text, f, ectx)
		if err != nil {
			return err
		}
		if style == StyleLiteral || style == StyleFolded {
			explicit, ctx = true, ectx
		}
	} else if isKey && keyTooLong(text, 0) {
		explicit, ctx = true, s.context(p, true)
	}
	style, out, err := s.chooseStyle(t, text, f, ctx)
	if err != nil {
		return err
	}

	mark, sep, saved := len(s.buf), s.sep, *p
	s.writePrefix(p, explicit)
	start := len(s.buf)
	s.writeScalarNode(t, out, style, ctx.n)
	spaceBeforeColon := out == "" && (t.tag != "" || t.anchor != "")
	sepLen := 0
	if spaceBeforeColon {
		sepLen = 1 // the separation before ":" counts towards the limit
	}
	if isKey && !explicit && keyTooLong(unsafeString(s.buf[start:]), sepLen) {
		// Too long for an implicit key; rewrite it as an explicit key.
		s.buf, s.sep, *p = s.buf[:mark], sep, saved
		ctx = s.context(p, true)
		if style, out, err = s.chooseStyle(t, text, f, ctx); err != nil {
			return err
		}
		s.writePrefix(p, true)
		s.writeScalarNode(t, out, style, ctx.n)
	}

	if isKey {
		s.setName(p, text)
		if !unique && !s.Flags.Get(yamlflags.AllowDuplicateKeys) {
			s.checkKey = true
			s.keyKind, s.keyTag, s.keyText = t.kind, t.tag, text
		}
	}
	s.empty = emptyScalar(t, style, out)
	s.nodeDone(spaceBeforeColon)
	return nil
}

// writeKey writes name as a string key of the innermost mapping (see
// export.WriteKey). A plain key of a block mapping is written directly: as
// writeToken would, but with no analysis or snapshot, since only the byte
// limit and the duplicate key check can fail.
func (e *Encoder) writeKey(name string, unique, plain bool) error {
	s := &e.s
	n := len(s.frames)
	if n < 2 || s.frames[n-1].kind != KindBeginMapping || s.frames[n-1].flow ||
		s.frames[n-1].length%2 != 0 || !(plain || plainKey(name)) {
		s.keyUnique = unique
		err := e.WriteToken(String(name))
		s.keyUnique = false
		return err
	}
	p := &s.frames[n-1]
	mark, sep := len(s.buf), s.sep
	s.startLine(p) // as writePrefix does for an implicit block key
	s.buf = append(s.buf, name...)
	s.buf = append(s.buf, ':') // as nodeDone does
	if s.Flags.Has(yamlflags.ByteLimit) && s.ByteLimit > 0 && s.offset()-s.docStart > s.ByteLimit {
		s.buf, s.sep = s.buf[:mark], sep
		return s.newError(errOutputLimit)
	}
	if !unique && !s.Flags.Get(yamlflags.AllowDuplicateKeys) && !s.keys.insert(KindString, "", name) {
		s.buf, s.sep = s.buf[:mark], sep
		return s.duplicateKeyError(name)
	}
	s.names = append(s.names[:p.nameStart], name...)
	s.sep = true
	s.empty = false
	p.length++
	return s.maybeFlush()
}

// plainKey reports whether name can be written as a plain implicit key in
// block context that resolves to a string, and is not the merge key of
// YAML 1.1 (see mergeKey). Such a key is written as is.
func plainKey(name string) bool {
	f := analyzeScalar(name)
	return len(name) <= maxImplicitKey && f&sfInvalidUTF8 == 0 &&
		plainKeyOK(f, false) && resolvePlain(name) == KindString && name != mergeKey
}

// mergeKey is the text of a merge key of YAML 1.1. YAML 1.2 reads a plain
// << key as a string, but a YAML 1.1 reader takes it for a merge key (and
// package midflight refuses it), so the Encoder quotes an untagged string
// key << unless its token requests the plain style.
const mergeKey = "<<"

// emptyScalar reports whether a scalar written with the given style and
// output text is an empty value, as the omitempty option of package yaml
// defines it:
//   - a scalar without content (written as nothing or as an empty quoted
//     scalar), whatever its properties;
//   - a null written as null, Null, NULL or ~, untagged or tagged !!null.
//
// Block scalars are never empty, since analyzeBlock requires a line with
// visible content.
func emptyScalar(t *Token, style Style, out string) bool {
	if out == "" {
		return true
	}
	if style == StylePlain {
		switch out {
		case "null", "Null", "NULL", "~":
			return t.tag == "" || t.tag == TagNull
		}
	}
	return false
}

// scalarText returns the text of a scalar token and its analysis. The text
// may refer to an internal buffer.
func (s *encoderState) scalarText(t *Token) (string, scalarFlags) {
	switch t.repr {
	case reprString, reprBorrowed:
		return t.str, analyzeScalar(t.str)
	case reprInt, reprUint, reprFloat, reprFloat32:
		// Formatted numbers consist of digits, signs, "." and "e",
		// or are one of .inf, -.inf and .nan, all of which are plain.
		s.textBuf = t.appendText(s.textBuf[:0])
		return unsafeString(s.textBuf), 0
	}
	switch t.kind {
	case KindNull:
		return "null", 0
	case KindTrue:
		return "true", 0
	case KindFalse:
		return "false", 0
	}
	return "", sfNotPlain
}

// chooseStyle selects the presentation of a scalar with the given text and
// analysis flags in context ctx. It returns the style and the text to
// write, which differs from text only if an empty null scalar must be
// written as "null". A plain style with empty output denotes an empty
// node.
func (s *encoderState) chooseStyle(t *Token, text string, f scalarFlags, ctx nodeContext) (Style, string, error) {
	tagged := t.tag != ""
	if tagged {
		// The tag decides the kind, as for the Decoder (10.3.2).
		if kind, _, ok := resolveTagged(t.tag, text); !ok || kind != t.kind {
			return 0, "", errTagKindMismatch
		}
	}
	req := t.style
	stringLike := t.kind == KindString || tagged

	if text == "" {
		emptyOK := ctx.emptyOK
		if tagged || t.anchor != "" {
			emptyOK = ctx.emptyPropsOK
		}
		switch {
		case tagged && (req == StyleSingleQuoted || req == StyleDoubleQuoted):
			return req, text, nil
		case t.kind == KindNull && emptyOK:
			return StylePlain, "", nil
		case t.kind == KindNull:
			return StylePlain, "null", nil
		case t.kind == KindString && tagged && req == StylePlain && emptyOK:
			return StylePlain, "", nil
		case t.kind == KindString && req == StyleSingleQuoted:
			return StyleSingleQuoted, text, nil
		case stringLike:
			return StyleDoubleQuoted, text, nil
		}
		return 0, "", errKindNotResolving
	}

	// Block scalars are not permitted within flow collections or implicit
	// keys, and are avoided at the top level in flow style so that such
	// documents fit on one line.
	blockOK := !ctx.flow && !ctx.key && f&sfEscape == 0 &&
		!(ctx.n < 0 && s.Flags.Get(yamlflags.FlowStyle))

	plain := plainOK(f, ctx.flow) || (ctx.key && plainKeyOK(f, ctx.flow))
	switch req {
	case StylePlain:
		if plain && (tagged || resolvePlain(text) == t.kind) {
			return StylePlain, text, nil
		}
	case StyleSingleQuoted:
		if stringLike && singleQuotedOK(f) {
			return StyleSingleQuoted, text, nil
		}
	case StyleDoubleQuoted:
		if stringLike {
			return StyleDoubleQuoted, text, nil
		}
	case StyleLiteral, StyleFolded:
		if stringLike && blockOK {
			if info := analyzeBlock(text); info.ok && (!info.indicator || ctx.n >= 0) {
				if req == StyleFolded && !info.trailingWhite {
					return StyleFolded, text, nil
				}
				return StyleLiteral, text, nil
			}
		}
	}

	if !stringLike {
		// Untagged null, boolean and number scalars must be plain to
		// resolve to their kind (10.3.2).
		if plain && resolvePlain(text) == t.kind {
			return StylePlain, text, nil
		}
		return 0, "", errKindNotResolving
	}
	if req == StyleSingleQuoted || req == StyleDoubleQuoted {
		return StyleDoubleQuoted, text, nil // keep the text quoted
	}
	if f&sfMultiline != 0 && blockOK {
		// A literal block scalar is not chosen for lines that end with
		// white space, which editors tend to strip.
		if info := analyzeBlock(text); info.ok && !info.trailingWhite && (!info.indicator || ctx.n >= 0) {
			return StyleLiteral, text, nil
		}
	}
	if plain && (tagged || resolvePlain(text) == KindString && !(ctx.key && text == mergeKey)) {
		return StylePlain, text, nil
	}
	if f&sfBackslashOrQuote != 0 && singleQuotedOK(f) {
		// Single quotes need no escapes for these characters (7.3.2).
		return StyleSingleQuoted, text, nil
	}
	return StyleDoubleQuoted, text, nil
}

// writeScalarNode writes the properties and content of a scalar node
// whose indentation is n.
func (s *encoderState) writeScalarNode(t *Token, text string, style Style, n int) {
	s.writeProps(t)
	if text == "" && style == StylePlain {
		return // an empty node
	}
	s.writeSep()
	switch style {
	case StylePlain:
		s.buf = append(s.buf, text...)
	case StyleSingleQuoted:
		s.buf = appendSingleQuoted(s.buf, text)
	case StyleDoubleQuoted:
		s.buf = appendDoubleQuoted(s.buf, text)
	default:
		s.writeBlockScalar(style, text, n)
	}
}

// writeBlockScalar writes text as a literal or folded block scalar for a
// node with indentation n, which must have been validated by analyzeBlock.
//
// The content is indented by the configured indent relative to n
// (8.1.1.1). At the top level, where n is -1, the content is still
// indented, so no content line can be mistaken for a document marker. The
// final line break is not written: the next line of output provides it,
// and the chomping indicator (8.1.1.2) says whether it is content.
func (s *encoderState) writeBlockScalar(style Style, text string, n int) {
	info := analyzeBlock(text)
	m := s.IndentOrDefault()
	if n < 0 {
		m++
	}
	m = min(m, 9)
	col := n + m

	if style == StyleFolded {
		s.buf = append(s.buf, '>')
	} else {
		s.buf = append(s.buf, '|')
	}
	if info.indicator {
		s.buf = append(s.buf, byte('0'+m))
	}
	switch info.trailingBreak {
	case 0:
		s.buf = append(s.buf, '-') // strip
	case 1:
		// clip
	default:
		s.buf = append(s.buf, '+') // keep
	}

	body := text[:len(text)-info.trailingBreak]
	if style == StyleFolded {
		s.writeFoldedLines(body, col)
	} else {
		s.writeLiteralLines(body, col)
	}
	for i := 1; i < info.trailingBreak; i++ {
		s.buf = append(s.buf, '\n')
	}
}

// writeLiteralLines writes the lines of body for a literal block scalar,
// indenting non-empty lines to col (8.1.2).
func (s *encoderState) writeLiteralLines(body string, col int) {
	for {
		line, rest, more := strings.Cut(body, "\n")
		s.buf = append(s.buf, '\n')
		if line != "" {
			s.buf = appendSpaces(s.buf, col)
			s.buf = append(s.buf, line...)
		}
		if !more {
			return
		}
		body = rest
	}
}

// writeFoldedLines writes the lines of body for a folded block scalar
// (8.1.3). A single line break between two lines that do not start with
// white space folds into a space, so such a break is written with an extra
// empty line (6.5 b-l-trimmed). Breaks next to "more indented" lines are
// kept as is.
func (s *encoderState) writeFoldedLines(body string, col int) {
	empties := 0
	seen, prevSpaced := false, false
	for more := true; more; {
		var line string
		line, body, more = strings.Cut(body, "\n")
		if line == "" {
			empties++
			continue
		}
		spaced := line[0] == ' ' || line[0] == '\t'
		if seen && !prevSpaced && !spaced {
			empties++
		}
		for ; empties > 0; empties-- {
			s.buf = append(s.buf, '\n')
		}
		s.buf = append(s.buf, '\n')
		s.buf = appendSpaces(s.buf, col)
		s.buf = append(s.buf, line...)
		seen, prevSpaced = true, spaced
	}
}
