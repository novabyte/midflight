// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2021 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

package yaml

import (
	"cmp"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// isZeroer is implemented by types that report whether they are zero, for
// the `omitzero` tag option.
type isZeroer interface {
	IsZero() bool
}

var isZeroerType = reflect.TypeFor[isZeroer]()

// structFields is the cached metadata of the YAML representation of a struct.
type structFields struct {
	flattened       []structField // listed in depth-first ordering
	byActualName    map[string]*structField
	byFoldedName    map[string][]*structField
	inlinedFallback *structField // field collecting unknown keys, if any
	hasFolded       bool         // whether any field may match case-insensitively
}

// lookupByFoldedName returns the fields whose folded name matches the
// folded form of name, in breadth-first order.
func (fs *structFields) lookupByFoldedName(name string) []*structField {
	var arr [32]byte
	return fs.byFoldedName[string(appendFoldedName(arr[:0], name))]
}

// structField is a field of the YAML representation of a struct.
type structField struct {
	id      int   // unique numeric ID in breadth-first ordering
	index0  int   // first index into the struct (see reflect.Type.FieldByIndex)
	index   []int // remaining indexes, nil for a field of the struct itself
	typ     reflect.Type
	fncs    *arshaler
	isZero  func(addressableValue) bool
	isEmpty func(addressableValue) (empty, known bool)
	// plainKey reports whether the name can be written as a plain block
	// key without analysis (see export.PlainKey).
	plainKey bool
	fieldOptions
}

//lint:ignore ST1005 "Go" is a proper noun, as in the other Go struct messages
var errNoExportedFields = errors.New("Go struct has no exported fields")

// makeStructFields computes the fields of root with a breadth-first search
// over inlined structs. Conflicting names are resolved with the dominance
// rules of Go embedding: the shallowest field wins, then a field with an
// explicit name, and otherwise all conflicting fields are dropped. Fields
// without an explicit name are named with the naming style.
func makeStructFields(root reflect.Type, naming Naming) (fs structFields, serr *SemanticError) {
	addErr := func(t reflect.Type, format string, args ...any) {
		if serr == nil {
			serr = &SemanticError{GoType: t, Err: fmt.Errorf(format, args...)}
		}
	}

	type queueEntry struct {
		typ           reflect.Type
		index         []int
		visitChildren bool // whether to recursively visit inlined structs
	}
	queue := []queueEntry{{root, nil, true}}
	seen := map[reflect.Type]bool{root: true}

	var allFields, fallbacks []structField
	for len(queue) > 0 {
		qe := queue[0]
		queue = queue[1:]

		t := qe.typ
		fallbackIndex := -1            // index of the last fallback field in t
		namesIndex := map[string]int{} // index of each field name in t
		var hasAnyTag, hasAnyField bool
		for i := range t.NumField() {
			sf := t.Field(i)
			_, hasTag := sf.Tag.Lookup("yaml")
			hasAnyTag = hasAnyTag || hasTag
			opts, ignored, err := parseFieldOptions(sf, naming)
			if err != nil && serr == nil {
				serr = &SemanticError{GoType: t, Err: err}
			}
			if ignored {
				continue
			}
			hasAnyField = true

			f := structField{
				index:        append(slices.Clip(qe.index), i),
				typ:          sf.Type,
				fieldOptions: opts,
			}
			tf := indirectType(f.typ)
			if sf.Anonymous && !f.hasName && !f.unknown && tf.Kind() == reflect.Struct {
				f.inline = true // implied by Go embedding without an explicit name
			}
			if sf.Anonymous && !f.hasName && !f.inline && !f.unknown {
				addErr(t, "embedded Go struct field %s of non-struct type must be explicitly given a YAML name", sf.Name)
			}

			switch {
			case f.inline || f.unknown:
				if f.omitzero || f.omitempty || f.flow || f.format != "" || f.casing != 0 || (f.inline && f.unknown) {
					addErr(t, "Go struct field %s cannot have any options other than `inline` or `unknown` specified", sf.Name)
				}
				if implementsAny(tf, allMethodTypes...) && tf != valueType {
					addErr(t, "inlined Go struct field %s of type %s must not implement marshal or unmarshal methods", sf.Name, tf)
					continue
				}
				if tf.Kind() == reflect.Struct && f.inline {
					if qe.visitChildren {
						queue = append(queue, queueEntry{tf, f.index, !seen[tf]})
					}
					seen[tf] = true
					continue
				}
				if !sf.IsExported() {
					addErr(t, "inlined Go struct field %s is not exported", sf.Name)
					continue
				}
				switch {
				case tf == valueType:
					f.fncs = nil // handled specially in arshal_inlined.go
				case tf.Kind() == reflect.Map && tf.Key().Kind() == reflect.String:
					if implementsAny(tf.Key(), allMethodTypes...) {
						addErr(t, "inlined map field %s of type %s must have a string key that does not implement marshal or unmarshal methods", sf.Name, tf)
						continue
					}
					f.fncs = lookupArshaler(tf.Elem())
				default:
					addErr(t, "inlined Go struct field %s of type %s must be a Go struct, a Go map of string key, or yamltext.Value", sf.Name, tf)
					continue
				}
				if fallbackIndex >= 0 {
					addErr(t, "inlined Go struct fields %s and %s cannot both be a Go map or yamltext.Value", t.Field(fallbackIndex).Name, sf.Name)
				}
				fallbackIndex = i
				fallbacks = append(fallbacks, f)
				continue
			}

			// A normal field, which maps to a single YAML mapping entry.
			if !sf.IsExported() {
				// Only an embedded non-struct type, reported above.
				continue
			}
			f.isZero = makeIsZero(sf.Type)
			f.isEmpty = makeIsEmpty(sf.Type)

			if j, ok := namesIndex[f.name]; ok {
				addErr(t, "Go struct fields %s and %s conflict over YAML mapping key %q", t.Field(j).Name, sf.Name, f.name)
			}
			namesIndex[f.name] = i

			f.id = len(allFields)
			f.fncs = lookupArshaler(sf.Type)
			allFields = append(allFields, f)
		}

		// Refuse a struct with fields but no yaml tags, none of whose
		// fields are serializable. This catches mistakes such as marshaling
		// a type with only unexported fields (e.g. an error from
		// errors.New).
		if t.NumField() > 0 && !hasAnyTag && !hasAnyField {
			if serr == nil {
				serr = &SemanticError{GoType: t, Err: errNoExportedFields}
			}
		}
	}

	// Select the dominant field for each name: sort by name, then by depth,
	// then fields with an explicit name first.
	slices.SortStableFunc(allFields, func(x, y structField) int {
		return cmp.Or(
			strings.Compare(x.name, y.name),
			cmp.Compare(len(x.index), len(y.index)),
			compareBool(!x.hasName, !y.hasName))
	})
	flattened := allFields[:0]
	for len(allFields) > 0 {
		n := 1 // number of fields with the same name
		for n < len(allFields) && allFields[n-1].name == allFields[n].name {
			n++
		}
		if n == 1 || len(allFields[0].index) != len(allFields[1].index) || allFields[0].hasName != allFields[1].hasName {
			flattened = append(flattened, allFields[0])
		}
		allFields = allFields[n:]
	}

	// Renumber the IDs in breadth-first order so that they are small, then
	// order the fields depth-first, the order in which they are marshaled.
	slices.SortFunc(flattened, func(x, y structField) int { return cmp.Compare(x.id, y.id) })
	for i := range flattened {
		flattened[i].id = i
	}
	slices.SortFunc(flattened, func(x, y structField) int { return slices.Compare(x.index, y.index) })

	fs = structFields{
		flattened:    flattened,
		byActualName: make(map[string]*structField, len(flattened)),
		byFoldedName: make(map[string][]*structField, len(flattened)),
	}
	for i := range fs.flattened {
		f := &fs.flattened[i]
		folded := string(appendFoldedName(nil, f.name))
		fs.byActualName[f.name] = f
		fs.byFoldedName[folded] = append(fs.byFoldedName[folded], f)
		f.plainKey = export.PlainKey(f.name)
		if f.casing != caseStrict {
			fs.hasFolded = true
		}
	}
	for _, fields := range fs.byFoldedName {
		// Conflicting case-insensitive matches are resolved in breadth-first
		// order.
		slices.SortFunc(fields, func(x, y *structField) int { return cmp.Compare(x.id, y.id) })
	}
	if n := len(fallbacks); n == 1 || (n > 1 && len(fallbacks[0].index) != len(fallbacks[1].index)) {
		fs.inlinedFallback = &fallbacks[0]
	}

	// Split each index into its first element and the rest, to avoid a
	// slice access for the common case of a direct field.
	split := func(f *structField) {
		f.index0 = f.index[0]
		f.index = f.index[1:]
		if len(f.index) == 0 {
			f.index = nil
		}
	}
	for i := range fs.flattened {
		split(&fs.flattened[i])
	}
	if fs.inlinedFallback != nil {
		split(fs.inlinedFallback)
	}
	return fs, serr
}

// makeIsZero returns a function that reports whether a value of type t is
// zero according to its IsZero method, or nil if t has no such method.
func makeIsZero(t reflect.Type) func(addressableValue) bool {
	switch {
	case t.Kind() == reflect.Interface && t.Implements(isZeroerType):
		return func(va addressableValue) bool {
			// Avoid a panic calling IsZero on a nil interface or on one
			// holding a nil pointer.
			return va.IsNil() || (va.Elem().Kind() == reflect.Pointer && va.Elem().IsNil()) || va.Interface().(isZeroer).IsZero()
		}
	case t.Kind() == reflect.Pointer && t.Implements(isZeroerType):
		return func(va addressableValue) bool {
			return va.IsNil() || va.Interface().(isZeroer).IsZero()
		}
	case t.Implements(isZeroerType):
		return func(va addressableValue) bool {
			if va.CanAddr() {
				// A pointer is stored in an interface without allocating.
				return va.Addr().Interface().(isZeroer).IsZero()
			}
			return va.Interface().(isZeroer).IsZero()
		}
	case reflect.PointerTo(t).Implements(isZeroerType):
		return func(va addressableValue) bool { return va.Addr().Interface().(isZeroer).IsZero() }
	}
	return nil
}

// makeIsEmpty returns a function that reports whether a value of type t
// marshals as an empty YAML value (null, "", {} or []), without marshaling
// it. known is false if that cannot be determined without marshaling (e.g.
// for types with marshal methods).
//
// The function is shared through the arshaler cache, so it is built
// eagerly and never mutated afterwards.
func makeIsEmpty(t reflect.Type) func(addressableValue) (empty, known bool) {
	return makeIsEmptyVisiting(t, nil)
}

// makeIsEmptyVisiting implements makeIsEmpty. visiting holds the pointer
// types being visited, so that a recursive pointer type (type P *P) gives
// an unknown result instead of recursing forever.
func makeIsEmptyVisiting(t reflect.Type, visiting []reflect.Type) func(addressableValue) (empty, known bool) {
	if implementsAny(t, allMarshalerTypes...) || t == timeTimeType || t == timeDurationType || t == valueType ||
		badMethodError(t, true) != nil { // marshaling reports an error
		return nil
	}
	switch t.Kind() {
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64:
		return func(addressableValue) (bool, bool) { return false, true }
	case reflect.String, reflect.Map, reflect.Slice, reflect.Array:
		return func(va addressableValue) (bool, bool) { return va.Len() == 0, true }
	case reflect.Pointer:
		var elem func(addressableValue) (bool, bool)
		if !slices.Contains(visiting, t) {
			elem = makeIsEmptyVisiting(t.Elem(), append(visiting, t))
		}
		return func(va addressableValue) (bool, bool) {
			if va.IsNil() {
				return true, true
			}
			if elem == nil {
				return false, false
			}
			return elem(addressableValue{va.Elem()}) // dereferenced pointer is always addressable
		}
	case reflect.Interface:
		return func(va addressableValue) (bool, bool) { return va.IsNil(), va.IsNil() }
	}
	return nil
}

// indirectType unwraps one level of pointer indirection, as Go allows
// embedding T or *T but not **T or P (a named pointer).
func indirectType(t reflect.Type) reflect.Type {
	if t.Kind() == reflect.Pointer && t.Name() == "" {
		t = t.Elem()
	}
	return t
}

// matchFoldedName reports whether a key whose folded form equals the folded
// name of f matches f under the current options and tag options.
func (f *structField) matchFoldedName(caseInsensitive bool) bool {
	return f.casing == caseIgnore || (caseInsensitive && f.casing != caseStrict)
}

const (
	caseIgnore = 1 // `nocase`
	caseStrict = 2 // `strictcase`
)

// fieldOptions are the options of a struct field parsed from its tag.
type fieldOptions struct {
	name      string
	hasName   bool
	casing    int8 // either 0, caseIgnore, or caseStrict
	inline    bool
	unknown   bool
	omitzero  bool
	omitempty bool
	flow      bool
	format    string
}

// parseFieldOptions parses the `yaml` tag of a struct field. The tag is a
// comma-separated list: the key name, then the options. The name may be
// empty to derive it from the Go field name with naming, or single-quoted
// to include special characters. Unknown options are errors.
func parseFieldOptions(sf reflect.StructField, naming Naming) (out fieldOptions, ignored bool, err error) {
	tag, hasTag := sf.Tag.Lookup("yaml")
	setErr := func(format string, args ...any) {
		if err == nil {
			err = fmt.Errorf(format, args...)
		}
	}

	if tag == "-" {
		return fieldOptions{}, true, nil
	}

	// Unexported fields cannot be accessed through reflection, but an
	// embedded struct may promote exported fields.
	if !sf.IsExported() && !sf.Anonymous {
		if hasTag {
			setErr("unexported Go struct field %s cannot have non-ignored `yaml:%q` tag", sf.Name, tag)
		}
		return fieldOptions{}, true, err
	}

	// Parse the name.
	out.name = naming.Name(sf.Name)
	if len(tag) > 0 && tag[0] != ',' {
		var name string
		var n int
		if tag[0] == '\'' {
			var err2 error
			name, n, err2 = consumeQuoted(tag)
			if err2 != nil {
				setErr("Go struct field %s has malformed `yaml` tag: %v", sf.Name, err2)
				n = len(tag)
				if i := strings.IndexByte(tag, ','); i >= 0 {
					n = i
				}
				name = ""
			}
		} else {
			n = strings.IndexByte(tag, ',')
			if n < 0 {
				n = len(tag)
			}
			name = tag[:n]
		}
		if !utf8.ValidString(name) {
			setErr("Go struct field %s has YAML mapping key %q with invalid UTF-8", sf.Name, name)
			name = strings.ToValidUTF8(name, string(utf8.RuneError))
		}
		if name != "" || n > 0 && tag[0] == '\'' {
			out.hasName = true
			out.name = name
		}
		tag = tag[n:]
	}

	// Parse the options.
	seen := map[string]bool{}
	for len(tag) > 0 {
		if tag[0] != ',' {
			setErr("Go struct field %s has malformed `yaml` tag: invalid character %q before next option (expecting ',')", sf.Name, tag[0])
			break
		}
		tag = tag[1:]
		if len(tag) == 0 {
			setErr("Go struct field %s has malformed `yaml` tag: invalid trailing ',' character", sf.Name)
			break
		}
		n := len(tag) - len(strings.TrimLeftFunc(tag, isLetterOrDigit))
		opt := tag[:n]
		tag = tag[n:]
		if opt == "" {
			setErr("Go struct field %s has malformed `yaml` tag: invalid character at start of option (expecting Unicode letter)", sf.Name)
			if i := strings.IndexByte(tag, ','); i >= 0 {
				tag = tag[i:]
			} else {
				tag = ""
			}
			continue
		}
		if out.format != "" {
			setErr("Go struct field %s has `format` tag option that was not specified last", sf.Name)
		}
		switch opt {
		case "omitzero":
			out.omitzero = true
		case "omitempty":
			out.omitempty = true
		case "inline":
			out.inline = true
		case "unknown":
			out.unknown = true
		case "nocase":
			out.casing |= caseIgnore
		case "strictcase":
			out.casing |= caseStrict
		case "case":
			// json/v2 spelling of nocase and strictcase.
			if !strings.HasPrefix(tag, ":") {
				setErr("Go struct field %s is missing value for `case` tag option; specify `case:ignore` or `case:strict` instead", sf.Name)
				break
			}
			tag = tag[1:]
			n := len(tag) - len(strings.TrimLeftFunc(tag, isLetterOrDigit))
			value := tag[:n]
			tag = tag[n:]
			switch value {
			case "ignore":
				out.casing |= caseIgnore
			case "strict":
				out.casing |= caseStrict
			default:
				setErr("Go struct field %s has unknown `case:%s` tag value", sf.Name, value)
			}
		case "flow":
			out.flow = true
		case "format":
			if !strings.HasPrefix(tag, ":") {
				setErr("Go struct field %s is missing value for `format` tag option", sf.Name)
				break
			}
			tag = tag[1:]
			var value string
			if strings.HasPrefix(tag, "'") {
				var err2 error
				var n int
				value, n, err2 = consumeQuoted(tag)
				if err2 != nil {
					setErr("Go struct field %s has malformed value for `format` tag option: %v", sf.Name, err2)
					tag = ""
					break
				}
				tag = tag[n:]
			} else {
				n := len(tag) - len(strings.TrimLeftFunc(tag, isLetterOrDigit))
				value, tag = tag[:n], tag[n:]
			}
			if value == "" {
				setErr("Go struct field %s cannot have empty value for `format` tag option", sf.Name)
				break
			}
			out.format = value
		default:
			// Suggest the supported option that an unknown one resembles
			// (such as "omitEmpty" or "omit_empty") or replaces.
			norm := strings.ReplaceAll(strings.ToLower(opt), "_", "")
			switch norm {
			case "omitzero", "omitempty", "inline", "unknown", "nocase", "strictcase", "case", "flow", "format":
				setErr("Go struct field %s has invalid appearance of `%s` tag option; specify `%s` instead", sf.Name, opt, norm)
			case "embed":
				setErr("Go struct field %s has unknown `%s` tag option; specify `inline` instead", sf.Name, opt)
			case "string":
				setErr("Go struct field %s has unsupported `%s` tag option; numbers and booleans are not quoted", sf.Name, opt)
			default:
				setErr("Go struct field %s has unknown `%s` tag option", sf.Name, opt)
			}
		}
		switch {
		case out.casing == caseIgnore|caseStrict:
			setErr("Go struct field %s cannot have both `nocase` and `strictcase` (or `case:ignore` and `case:strict`) tag options", sf.Name)
		case seen[opt]:
			setErr("Go struct field %s has duplicate appearance of `%s` tag option", sf.Name, opt)
		}
		seen[opt] = true
	}
	return out, false, err
}

// deriveName returns the YAML name of a field named goName without an
// explicit name, according to the naming style (see [KeyNaming]), which
// must be valid. It implements [Naming.Name].
func deriveName(goName string, naming Naming) string {
	if naming == GoName {
		return goName
	}
	words := splitWords(goName)
	if len(words) == 0 {
		return goName
	}
	var sb strings.Builder
	for i, w := range words {
		switch naming {
		case SnakeCase, KebabCase:
			if i > 0 {
				sb.WriteByte("_-"[naming-SnakeCase])
			}
			sb.WriteString(strings.ToLower(w))
		case LowerCamelCase:
			if i == 0 {
				sb.WriteString(strings.ToLower(w))
				break
			}
			r, n := utf8.DecodeRuneInString(w)
			sb.WriteRune(unicode.ToUpper(r))
			sb.WriteString(strings.ToLower(w[n:]))
		default: // LowerCase
			sb.WriteString(strings.ToLower(w))
		}
	}
	return sb.String()
}

// splitWords splits a Go identifier into words with the rules of
// [KeyNaming]. For example, "Port8080" is one word, and "URLs" and
// "UserIDs" split as "URLs" and "User", "IDs".
func splitWords(name string) []string {
	var words []string
	start := -1 // start of the current word, or -1 if none
	var prev rune
	for i, r := range name {
		if r == '_' {
			if start >= 0 {
				words = append(words, name[start:i])
				start = -1
			}
			continue
		}
		if start >= 0 && unicode.IsUpper(r) {
			switch {
			case unicode.IsLower(prev) || unicode.IsDigit(prev):
				words = append(words, name[start:i])
				start = i
			case unicode.IsUpper(prev):
				_, size := utf8.DecodeRuneInString(name[i:])
				if next, n := utf8.DecodeRuneInString(name[i+size:]); unicode.IsLower(next) && !pluralSuffix(name[i+size:], n) {
					words = append(words, name[start:i])
					start = i
				}
			}
		}
		if start < 0 {
			start = i
		}
		prev = r
	}
	if start >= 0 {
		words = append(words, name[start:])
	}
	return words
}

// pluralSuffix reports whether s, which starts with a lowercase letter of
// n bytes, starts with an "s" that ends a word (at the end of s or before
// an uppercase letter or an underscore).
func pluralSuffix(s string, n int) bool {
	if s[0] != 's' {
		return false
	}
	if len(s) == n {
		return true
	}
	r, _ := utf8.DecodeRuneInString(s[n:])
	return r == '_' || unicode.IsUpper(r)
}

// consumeQuoted consumes a single-quoted string at the start of in, where
// a backslash escapes the following character as in a Go string literal.
// It returns the unquoted string and the number of bytes consumed.
func consumeQuoted(in string) (string, int, error) {
	var sb strings.Builder
	sb.WriteByte('"')
	for i := 1; i < len(in); i++ {
		switch c := in[i]; c {
		case '\\':
			if i+1 < len(in) && in[i+1] == '\'' {
				sb.WriteByte('\'')
				i++
				continue
			}
			sb.WriteByte(c)
			if i+1 < len(in) {
				i++
				sb.WriteByte(in[i])
			}
		case '"':
			sb.WriteString(`\"`)
		case '\'':
			sb.WriteByte('"')
			s, err := strconv.Unquote(sb.String())
			if err != nil {
				return "", 0, fmt.Errorf("invalid single-quoted string: %s", in[:i+1])
			}
			return s, i + 1, nil
		default:
			sb.WriteByte(c)
		}
	}
	return "", 0, fmt.Errorf("single-quoted string not terminated: %s", in)
}

// isLetterOrDigit reports whether r may appear in a tag option name.
func isLetterOrDigit(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r)
}

// compareBool orders false before true.
func compareBool(x, y bool) int {
	switch {
	case !x && y:
		return -1
	case x && !y:
		return +1
	}
	return 0
}
