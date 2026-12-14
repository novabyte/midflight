// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"encoding"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/novabyte/midflight/internal/yaml"
	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

var textUnmarshalerType = reflect.TypeFor[encoding.TextUnmarshaler]()

// isText reports whether a value of type T is read from text as it is,
// rather than as YAML: a string or an encoding.TextUnmarshaler, also
// behind pointers or in a Redacted.
func isText[T any]() bool { return isTextType(reflect.TypeFor[T]()) }

// isTextType is isText for the type t.
func isTextType(t reflect.Type) bool {
	t = unwrapType(t)
	return t.Kind() == reflect.String || reflect.PointerTo(t).Implements(textUnmarshalerType)
}

// unmarshalText reads text, such as an environment variable or a flag,
// onto the value that ptr points to (see Var.start). If isText, the text
// is the value, and empty text is nil for a pointer type. Otherwise the
// text is YAML, such as 8080, true, 5s or [a, b], and must not be empty:
// nothing, only comments, or an empty document. Nor may it hold a merge
// key (see isMergeKey).
func unmarshalText(text string, ptr any, isText bool, opts yaml.Options) error {
	if isText {
		if text == "" && plainType(reflect.TypeOf(ptr).Elem()).Kind() == reflect.Pointer {
			return nil
		}
		b, err := yamltext.AppendQuote(nil, text)
		if err != nil {
			return err
		}
		return yaml.Unmarshal(b, ptr, opts)
	}
	if tok, err := yamltext.NewDecoder(strings.NewReader(text)).PeekToken(); err == io.EOF || err == nil && isEmptyNode(tok) {
		return errors.New("empty value")
	}
	if strings.Contains(text, "<<") {
		for range mergeKeys(strings.NewReader(text)) {
			return errMergeKeyText
		}
	}
	if err := yaml.Unmarshal([]byte(text), ptr, opts); err != nil {
		if se, ok := errors.AsType[*yaml.SemanticError](err); ok {
			plain := *se
			if plain.Line == 1 && !strings.ContainsAny(text, "\r\n") {
				// The position within a single line of text is noise.
				plain.ByteOffset, plain.Line, plain.Column = 0, 0, 0
			}
			fixSemanticError(&plain)
			err = &plain
		}
		if hint := yamlHint(err); hint != "" {
			err = fmt.Errorf("%w (%s)", err, hint)
		}
		return err
	}
	return nil
}

// errDurationUnit replaces the advice of package yaml for a number given
// to a time.Duration, which names a struct tag option that a var cannot
// use.
var errDurationUnit = errors.New("use a unit, e.g. 5s")

// fixSemanticError replaces the parts of se, a copy of an error of package
// yaml, that do not apply to vars.
func fixSemanticError(se *yaml.SemanticError) {
	if se.Err != nil && strings.Contains(se.Err.Error(), "format:sec") {
		se.Err = errDurationUnit
	}
}

// yamlHint returns a hint for a mistake that YAML 1.2 users often make,
// or "": a number or boolean for a string (quote it), yes, no, on, off, y
// or n for a boolean (YAML 1.2 reads them as strings), or a value of the
// wrong kind for a list, mapping or struct (the syntax to use).
func yamlHint(err error) string {
	se, ok := errors.AsType[*yaml.SemanticError](err)
	if !ok || se.GoType == nil {
		return ""
	}
	t := unwrapType(se.GoType)
	switch k := se.YAMLKind; {
	case t.Kind() == reflect.String && (k == yamltext.KindNumber || k == yamltext.KindTrue || k == yamltext.KindFalse):
		return "quote it if it is text"
	case t.Kind() == reflect.Bool && k == yamltext.KindString:
		switch strings.ToLower(strings.Trim(string(se.YAMLValue), `"`)) {
		case "yes", "no", "on", "off", "y", "n":
			return "use true or false"
		}
	case se.Err == nil && k != 0:
		hint, list := syntaxHintType(t)
		if hint != "" && (list && k != yamltext.KindBeginSequence || !list && k != yamltext.KindBeginMapping) {
			return hint
		}
	}
	return ""
}

// The errors of a merge key (see isMergeKey), in a file and in text. They
// replace the error of an unknown key "<<", or the "<<" entry of a map,
// that would leave out the merged keys.
var (
	errMergeKey     = errors.New("merge keys (<<) are not YAML 1.2; repeat the keys, or split the config into several files")
	errMergeKeyText = errors.New("merge keys (<<) are not YAML 1.2; repeat the keys")
)

// isMergeKey reports whether tok, a mapping key, is a merge key of YAML
// 1.1: a plain << that is untagged or tagged !!merge. YAML 1.2 reads it
// as the string "<<", as it does a quoted '<<'.
func isMergeKey(tok yamltext.Token) bool {
	tag := tok.Tag()
	return tok.Kind() == yamltext.KindString && tok.Style() == yamltext.StylePlain &&
		(tag == "" || tag == "tag:yaml.org,2002:merge") && tok.String() == "<<"
}

// mergeKeys returns the positions of the merge keys (see isMergeKey) of
// the YAML read from r. It does not expand aliases, so a merge key in an
// anchored node is found once, where it is written, and allows duplicate
// keys, so that two merge keys of a mapping are both found. It stops at
// the first other error, which the caller reports when it reads the YAML.
func mergeKeys(r io.Reader) iter.Seq[yamltext.Position] {
	return func(yield func(yamltext.Position) bool) {
		dec := yamltext.NewDecoder(r, yamltext.ExpandAliases(false), yamltext.AllowDuplicateKeys(true))
		for {
			kind, n := dec.StackIndex(dec.StackDepth())
			tok, err := dec.ReadToken()
			if err != nil {
				return
			}
			if kind == yamltext.KindBeginMapping && n%2 == 0 && isMergeKey(tok) && !yield(dec.TokenPosition()) {
				return
			}
		}
	}
}

// syntaxHint returns the hint that the help of a var of type T shows
// after its usage, or "": the YAML syntax of lists and mappings and, for
// the flag of a list or a KeyValues, that the flag may be repeated (see
// repeats).
func syntaxHint[T any](flag bool) string { return syntaxHintFor(reflect.TypeFor[T](), flag) }

// syntaxHintFor is syntaxHint for a var of type t.
func syntaxHintFor(t reflect.Type, flag bool) string {
	hint, _ := syntaxHintType(t)
	if t = plainType(t); flag && (repeats(t) || t == keyValuesType) {
		hint += "; repeat the flag to add items"
	}
	return hint
}

// syntaxHintType returns the YAML syntax of a list, mapping or struct
// value of type t, and whether it is a list, or "" for other types, such
// as those read from text or with their own YAML methods.
func syntaxHintType(t reflect.Type) (hint string, list bool) {
	t = unwrapType(t)
	if t == keyValuesType {
		return "KEY=VALUE, or a YAML list of pairs, e.g. [A=1, B=2]", true
	}
	if hasMethods(t) {
		return "", false
	}
	switch t.Kind() {
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() != reflect.Uint8 { // bytes are base64 text
			return "YAML list, e.g. [a, b]", true
		}
	case reflect.Map:
		return "YAML mapping, e.g. {a: 1, b: 2}", false
	case reflect.Struct:
		return "YAML mapping of fields, e.g. {name: value}", false
	}
	return "", false
}

var (
	yamlUnmarshalerType     = reflect.TypeFor[yaml.Unmarshaler]()
	yamlUnmarshalerFromType = reflect.TypeFor[yaml.UnmarshalerFrom]()
)

// hasMethods reports whether values of type t are read with their own
// methods: UnmarshalText or the YAML methods.
func hasMethods(t reflect.Type) bool {
	p := reflect.PointerTo(t)
	return p.Implements(textUnmarshalerType) || p.Implements(yamlUnmarshalerType) || p.Implements(yamlUnmarshalerFromType)
}

// leadingZerosUnmarshaler rejects integers with leading zeros, such as
// 0644, for numbers and `any` values. YAML 1.2 reads them as decimal, but
// they are often meant as octal file modes (0o644).
var leadingZerosUnmarshaler = yaml.UnmarshalFromFunc(func(dec *yamltext.Decoder, v any) error {
	if dec.PeekKind() != yamltext.KindNumber {
		return errors.ErrUnsupported
	}
	t := reflect.TypeOf(v).Elem()
	switch t.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Interface:
		if hasMethods(t) {
			return errors.ErrUnsupported
		}
	default:
		return errors.ErrUnsupported
	}
	tok, err := dec.PeekToken()
	if err != nil || !tok.IsInt() {
		return errors.ErrUnsupported
	}
	if text := tok.String(); leadingZeros(text) != "" {
		return &yaml.SemanticError{YAMLKind: yamltext.KindNumber, YAMLValue: yamltext.Value(truncate(text)), GoType: t,
			Err: errors.New(leadingZeros(text))}
	}
	return errors.ErrUnsupported
})

// leadingZeros returns the error message for text, a YAML integer, if it
// is written with leading zeros (such as 0644 or -007), or "".
func leadingZeros(text string) string {
	sign, digits := "", text
	if digits != "" && (digits[0] == '-' || digits[0] == '+') {
		sign, digits = digits[:1], digits[1:]
	}
	if len(digits) < 2 || digits[0] != '0' || digits[1] < '0' || digits[1] > '9' {
		return ""
	}
	if sign == "+" {
		sign = ""
	}
	digits = truncate(strings.TrimLeft(digits, "0"))
	if digits == "" {
		digits = "0"
	}
	if strings.ContainsAny(digits, "89") {
		return fmt.Sprintf("leading zeros: use %s%s", sign, digits)
	}
	return fmt.Sprintf("leading zeros: use %s0o%s for octal or %s%s", sign, digits, sign, digits)
}

// isBoolType reports whether a value of type t is a bool read from text
// with boolText: a bool type, also behind pointers or in a Redacted, that
// is not read with its own methods (see hasMethods).
func isBoolType(t reflect.Type) bool {
	t = unwrapType(t)
	return t.Kind() == reflect.Bool && !hasMethods(t)
}

// boolText returns text, the text of a bool (see isBoolType) from a
// source other than the files, with the forms of strconv.ParseBool that
// YAML does not read as a bool (1, 0, t, f, T and F) written as true or
// false, so that a flag such as -debug=1 works. Spaces and line breaks
// around them are ignored, as YAML ignores them. Any other text is
// returned as it is.
func boolText(text string) string {
	if b, err := strconv.ParseBool(strings.Trim(text, " \t\r\n")); err == nil {
		return strconv.FormatBool(b)
	}
	return text
}

// isSimpleList reports whether t is a list of simple values (numbers,
// booleans, strings and text types), which the text of the environment
// and of patches may write as items separated by commas, and a flag as
// one item (see Var.parseList).
func isSimpleList(t reflect.Type) bool {
	if t.Kind() != reflect.Slice || hasMethods(t) {
		return false
	}
	switch e := t.Elem(); e.Kind() {
	case reflect.Bool, reflect.String,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64:
		return true
	case reflect.Uint8: // a list of bytes is base64 text
		return false
	default:
		return isTextType(e) && e.Kind() != reflect.Pointer
	}
}

// repeats reports whether t is a list whose flag may be repeated, each
// occurrence adding its items: a slice that is not of bytes (base64 text)
// and is not read with its own methods.
func repeats(t reflect.Type) bool {
	return t.Kind() == reflect.Slice && t.Elem().Kind() != reflect.Uint8 && !hasMethods(t)
}

// isNull reports whether text is a YAML null and nothing else: null,
// Null, NULL, ~ or a node tagged !!null, with or without spaces, comments
// and document markers. Read from the environment, a flag or Tx.Patch,
// such text sets nothing (see base.nullText). Elsewhere, as in the replace
// of Tx.Apply, it is no list rather than a list of one item, and a nil
// KeyValues. Empty text, or only comments, is no null (see unmarshalText).
func isNull(text string) bool {
	if !strings.ContainsAny(text, "nN~!") { // every null holds one, in a word or a tag
		return false
	}
	dec := yamltext.NewDecoder(strings.NewReader(text))
	tok, err := dec.ReadToken()
	if err != nil || tok.Kind() != yamltext.KindNull || isEmptyNode(tok) {
		return false
	}
	_, err = dec.ReadToken()
	return err == io.EOF
}

// nullText reports whether text, given to the var b by the environment,
// a flag or Tx.Patch, sets nothing: it is a YAML null (see isNull), and b
// is not read from text as it is, as a string var takes "null" as it is
// (see isText). The source then gives b no value, and the one below
// applies (see "Sources and precedence" in the package docs).
func (b *base) nullText(text string) bool { return !b.isText && isNull(text) }

// parseList reads a list of simple values of type T (see isSimpleList)
// from text as items separated by commas, or as a single item if one (the
// text of a flag). Each item, trimmed of spaces, is read as the text of
// one value (see unmarshalText). An empty item is an error. If brackets,
// so is an item that starts with "[" but holds no "]", or that holds a
// quote: it comes from a YAML list with a typo rather than from a value
// such as an IPv6 address with a port.
func parseList[T any](text string, opts yaml.Options, brackets, one bool) (T, error) {
	var v T
	rv, err := parseItems(text, reflect.TypeFor[T](), opts, brackets, one)
	if err != nil {
		return v, err
	}
	reflect.ValueOf(&v).Elem().Set(rv)
	return v, nil
}

// parseItems is parseList for a list of type t, or a Redacted of one.
func parseItems(text string, t reflect.Type, opts yaml.Options, brackets, one bool) (reflect.Value, error) {
	if e := redactedElem(t); e != nil {
		rv, err := parseItems(text, e, opts, brackets, one)
		if err != nil {
			return rv, err
		}
		return reflect.ValueOf(redactValue(t, rv)), nil
	}
	items := []string{text}
	if !one {
		items = strings.Split(text, ",")
	}
	rv := reflect.MakeSlice(t, len(items), len(items))
	elemText := isTextType(t.Elem())
	for i, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			return reflect.Value{}, fmt.Errorf("item %d of the list is empty", i+1)
		}
		if brackets && (strings.HasPrefix(item, "[") && !strings.Contains(item, "]") || strings.ContainsAny(item, `"'`)) {
			return reflect.Value{}, fmt.Errorf("item %d of the list looks like part of a YAML list", i+1)
		}
		if err := unmarshalText(item, rv.Index(i).Addr().Interface(), elemText, opts); err != nil {
			return reflect.Value{}, fmt.Errorf("item %d of the list: %w", i+1, err)
		}
	}
	return rv, nil
}

// syntaxError returns the error of text if it is not valid YAML, or nil.
// Unlike an error of unmarshaling, it does not depend on the type of the
// value: unmarshaling [::1]:7970 into a list of addresses fails on the
// item ::1 before the syntax error that follows the list.
func syntaxError(text string) error {
	dec := yamltext.NewDecoder(strings.NewReader(text), yamltext.ExpandAliases(false))
	for {
		_, err := dec.ReadToken()
		if _, syntax := errors.AsType[*yamltext.SyntacticError](err); syntax {
			return err
		}
		if err != nil {
			return nil
		}
	}
}

// appendItems returns the list v followed by the items of more, for the
// occurrences of a repeated flag (see repeats). For Redacted values, it
// appends the lists they hold. The result is nil only if both are, so
// that [] gives the empty list. An occurrence that is null gives no list,
// as the flag leaves it out (see flagValue.Set).
func appendItems[T any](v, more T) T {
	a, b := reflect.ValueOf(reveal(v)), reflect.ValueOf(reveal(more))
	items := reflect.AppendSlice(a, b)
	if items.IsNil() && !b.IsNil() {
		items = reflect.MakeSlice(a.Type(), 0, 0)
	}
	var out T
	reflect.ValueOf(&out).Elem().Set(reflect.ValueOf(redactLike(v, items.Interface())))
	return out
}

// valueFuncs holds the functions of WithClone and WithEqual of a Set, by
// the type of the values they take, and the copyFuncs made with them (see
// copyFuncOf). New sets the functions, which never change afterwards. The
// caches are safe for concurrent use. A nil *valueFuncs stands for
// noFuncs, which the Sets without such functions share, so that the
// copyFunc of a type is made once for all of them.
type valueFuncs struct {
	clones     map[reflect.Type]cloneFn
	equals     map[reflect.Type]equalFn
	copyFuncs  sync.Map // reflect.Type -> copyFunc: nil for a type that needs no copy
	equalReach sync.Map // reflect.Type -> bool (see reachesEqual)
}

// noFuncs is the valueFuncs of the Sets given no WithClone or WithEqual.
var noFuncs valueFuncs

// orNone returns r, or noFuncs if r is nil.
func (r *valueFuncs) orNone() *valueFuncs {
	if r == nil {
		return &noFuncs
	}
	return r
}

// A cloneFn is a function given with WithClone[T].
type cloneFn struct {
	fn   any      // the func(T) T given
	call copyFunc // calls fn on a value of type T (see registeredCopyFunc)
}

// An equalFn is a function given with WithEqual[T].
type equalFn struct {
	fn      any                           // the func(a, b T) bool given
	call    func(a, b reflect.Value) bool // calls fn on two values of type T, neither nil
	nilable bool                          // T may be nil (see canBeNil)
}

// compare reports whether a and b, values of the type of e, are equal. If
// either is nil, they are equal only if both are. Otherwise the function
// of e decides.
func (e equalFn) compare(a, b reflect.Value) bool {
	if e.nilable && (a.IsNil() || b.IsNil()) {
		return a.IsNil() && b.IsNil()
	}
	return e.call(a, b)
}

// canBeNil reports whether values of type t may be nil: pointers, slices,
// maps, channels, functions and interfaces.
func canBeNil(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Map, reflect.Chan, reflect.Func, reflect.Interface:
		return true
	}
	return false
}

// cloneFunc returns a function that copies a value of type T for a
// reader, or nil if T needs no copy (see needsCopy). Values of types given
// to WithClone (in r) are copied with their function, wherever they are;
// others through their exported structure, unexported fields being copied
// as they are. No method is called, and a nil value is its own copy. Flat
// slices and maps, structs and pointers to structs go through
// fastCloneFunc, which allocates only the copies of their lists; other
// types through the copyFunc of T.
func cloneFunc[T any](r *valueFuncs) func(T) T {
	r = r.orNone()
	t := reflect.TypeFor[T]()
	cp := r.copyFuncOf(t)
	if cp == nil {
		return nil
	}
	if fn := fastCloneFunc[T](r, t); fn != nil {
		return fn
	}
	pointers := hasPointers(t, map[reflect.Type]bool{})
	return func(v T) T {
		var seen map[uintptr]reflect.Value // only pointers need it
		if pointers {
			seen = make(map[uintptr]reflect.Value)
		}
		var c T
		reflect.ValueOf(&c).Elem().Set(cp(reflect.ValueOf(&v).Elem(), seen))
		return c
	}
}

// typedClone returns the clone of the Var[any] of a field bound from its
// usage tag, whose values have the type typ, not an interface (see
// Var.typ): it copies the typ that a value holds as cloneFunc would. It
// returns nil if typ needs no copy, so that Var.Load returns its values
// without copying or allocating.
func typedClone(r *valueFuncs, typ reflect.Type) func(any) any {
	r = r.orNone()
	cp := r.copyFuncOf(typ)
	if cp == nil {
		return nil
	}
	pointers := hasPointers(typ, map[reflect.Type]bool{})
	return func(v any) any {
		x := reflect.ValueOf(v)
		if !x.IsValid() {
			return v
		}
		var seen map[uintptr]reflect.Value // only pointers need it
		if pointers {
			seen = make(map[uintptr]reflect.Value)
		}
		return cp(x, seen).Interface()
	}
}

// fastCloneFunc returns the function of cloneFunc for T, of type t, or
// nil: the function of WithClone for T, flatClone for a flat slice or map,
// or a quick copy (see quickCopyOf). The closures of a quick copy only
// call the code of quickCopy, which does not depend on T, so that each
// type of var adds little to the size of programs.
func fastCloneFunc[T any](r *valueFuncs, t reflect.Type) func(T) T {
	if c, ok := r.clones[t]; ok {
		fn := c.fn.(func(T) T)
		if !canBeNil(t) {
			return fn
		}
		return func(v T) T {
			if reflect.ValueOf(&v).Elem().IsNil() {
				return v
			}
			return fn(v)
		}
	}
	if r.isFlat(t) {
		if fn := flatClone[T](t); fn != nil {
			return fn
		}
	}
	q := r.quickCopyOf(t)
	if q == nil {
		return nil
	}
	if q.kind == quickSlice || q.kind == quickStruct {
		return func(v T) T {
			c := v
			if q.copyInPlace(reflect.ValueOf(&c).Elem(), reflect.ValueOf(&v).Elem()) {
				c = copyOtherFields(c, q)
			}
			return c
		}
	}
	// A map or a pointer: reflect.ValueOf does not copy v to the heap.
	return func(v T) T {
		c, _ := q.copy(reflect.ValueOf(v)).Interface().(T)
		return c
	}
}

// flatClone returns a function that copies a flat slice or map of type t
// (see isFlat) without reflect, or nil: slices.Clone for a slice type in
// flatSliceClones, and maps.Clone for a map whose underlying type is in
// flatMapClones. A map of another (named) type is converted to that type
// and back.
func flatClone[T any](t reflect.Type) func(T) T {
	switch t.Kind() {
	case reflect.Slice:
		fn, _ := flatSliceClones[t].(func(T) T)
		return fn
	case reflect.Map:
		mt := reflect.MapOf(t.Key(), t.Elem())
		clone, ok := flatMapClones[mt]
		if !ok {
			return nil
		}
		if fn, ok := clone.typed.(func(T) T); ok {
			return fn
		}
		// A map is a pointer: passing it as an interface or a reflect.Value
		// does not allocate, and neither do the conversions.
		return func(v T) T {
			m := clone.boxed(reflect.ValueOf(v).Convert(mt).Interface())
			c, _ := reflect.ValueOf(m).Convert(t).Interface().(T)
			return c
		}
	}
	return nil
}

// flatSliceClones holds slices.Clone for the most common lists of values
// that need no copy, by type: the lists of a var read without reflect.
var flatSliceClones = map[reflect.Type]any{
	reflect.TypeFor[[]string]():        slices.Clone[[]string],
	reflect.TypeFor[[]int]():           slices.Clone[[]int],
	reflect.TypeFor[[]int64]():         slices.Clone[[]int64],
	reflect.TypeFor[[]uint]():          slices.Clone[[]uint],
	reflect.TypeFor[[]uint64]():        slices.Clone[[]uint64],
	reflect.TypeFor[[]float64]():       slices.Clone[[]float64],
	reflect.TypeFor[[]bool]():          slices.Clone[[]bool],
	reflect.TypeFor[[]time.Duration](): slices.Clone[[]time.Duration],
}

// A mapClone is maps.Clone for one type of map: typed takes and returns
// the map, boxed holds it in an interface.
type mapClone struct {
	typed any // func(M) M
	boxed func(any) any
}

// newMapClone returns the mapClone of the type M.
func newMapClone[M ~map[K]V, K comparable, V any]() mapClone {
	return mapClone{typed: maps.Clone[M], boxed: func(m any) any { return maps.Clone(m.(M)) }}
}

// flatMapClones holds maps.Clone for the common maps of strings to values
// that need no copy, by type. A map type with one of them as its
// underlying type, such as KeyValues, is copied with it too (see
// flatClone and flatMapCopy).
var flatMapClones = map[reflect.Type]mapClone{
	reflect.TypeFor[map[string]string]():        newMapClone[map[string]string](),
	reflect.TypeFor[map[string]int]():           newMapClone[map[string]int](),
	reflect.TypeFor[map[string]int32]():         newMapClone[map[string]int32](),
	reflect.TypeFor[map[string]int64]():         newMapClone[map[string]int64](),
	reflect.TypeFor[map[string]uint]():          newMapClone[map[string]uint](),
	reflect.TypeFor[map[string]uint32]():        newMapClone[map[string]uint32](),
	reflect.TypeFor[map[string]uint64]():        newMapClone[map[string]uint64](),
	reflect.TypeFor[map[string]float32]():       newMapClone[map[string]float32](),
	reflect.TypeFor[map[string]float64]():       newMapClone[map[string]float64](),
	reflect.TypeFor[map[string]bool]():          newMapClone[map[string]bool](),
	reflect.TypeFor[map[string]time.Duration](): newMapClone[map[string]time.Duration](),
}

// A quickCopy is how fastCloneFunc copies a flat slice (in place, with
// copySlice), a flat map (see flatMapCopy), or a struct or a pointer to
// one: as a whole, then its flat slices in place and its other non-nil
// fields that need a copy with their copyFunc (see fieldCopy).
type quickCopy struct {
	kind     quickKind
	elem     reflect.Type // quickPointer: the type of the struct
	fields   []fieldCopy  // quickStruct, quickPointer: of the struct
	pointers bool         // the struct may hold pointers (see hasPointers)
	mapCopy  copyFunc     // quickMap: see flatMapCopy
}

// A quickKind is the kind of a quickCopy.
type quickKind uint8

const (
	_ quickKind = iota
	quickSlice
	quickMap
	quickStruct
	quickPointer
)

// quickCopyOf returns the quickCopy of type t, or nil. t must be a flat
// slice or map, a struct or a pointer to a struct. Neither t nor that
// struct may be given to WithClone, have a Clone method (see cloneHazard)
// or be a Redacted, whose value is not in its exported fields.
func (r *valueFuncs) quickCopyOf(t reflect.Type) *quickCopy {
	if _, ok := r.clones[t]; ok || redactedElem(t) != nil || cloneHazard(t) {
		return nil
	}
	switch t.Kind() {
	case reflect.Slice:
		if r.isFlat(t) {
			return &quickCopy{kind: quickSlice}
		}
	case reflect.Map:
		if r.isFlat(t) {
			return &quickCopy{kind: quickMap, mapCopy: flatMapCopy(t)}
		}
	case reflect.Struct:
		return &quickCopy{kind: quickStruct, fields: r.copiedFields(t), pointers: hasPointers(t, map[reflect.Type]bool{})}
	case reflect.Pointer:
		e := t.Elem()
		if _, ok := r.clones[e]; ok || e.Kind() != reflect.Struct || redactedElem(e) != nil || cloneHazard(e) {
			return nil
		}
		return &quickCopy{kind: quickPointer, elem: e, fields: r.copiedFields(e), pointers: hasPointers(e, map[reflect.Type]bool{})}
	}
	return nil
}

// copyInPlace copies the parts of c, a settable copy of src (a flat slice
// or a struct), that it can copy without moving c to the heap: the slice,
// or the flat slices of the struct (see copySliceFields). It reports
// whether other fields of the struct need a copy, which copyOtherFields
// makes.
func (q *quickCopy) copyInPlace(c, src reflect.Value) (more bool) {
	if q.kind == quickSlice {
		copySlice(c, src)
		return false
	}
	return copySliceFields(c, src, q.fields)
}

// copy returns a copy of v, a flat map or a pointer to a struct, the
// kinds of quickCopy whose values reflect.ValueOf does not copy to the
// heap.
func (q *quickCopy) copy(v reflect.Value) reflect.Value {
	if v.IsNil() {
		return v
	}
	if q.kind == quickMap {
		return q.mapCopy(v, nil)
	}
	p := reflect.New(q.elem)
	c := p.Elem()
	c.Set(v.Elem())
	if copySliceFields(c, v.Elem(), q.fields) {
		var seen map[uintptr]reflect.Value
		if q.pointers {
			// The struct may hold the pointer copied.
			seen = map[uintptr]reflect.Value{v.Pointer(): p}
		}
		copyFields(c, q.fields, seen)
	}
	return p
}

// isFlat reports whether t is a flat slice or map: not given to
// WithClone, with elements that need no copy (see needsCopy), so that its
// copy is a new slice or map of the same elements. A Clone method of t is
// ignored: a slice or map type has no unexported fields, so cloneHazard
// does not report it.
func (r *valueFuncs) isFlat(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Slice, reflect.Map:
		_, registered := r.clones[t]
		return !registered && r.copyFuncOf(t.Elem()) == nil
	}
	return false
}

// copySlice sets c, a settable copy of src, a flat slice (see isFlat), to
// a copy of src that shares no element with it, as slices.Clone makes it:
// nil stays nil and empty stays empty. It takes one allocation, and its
// arguments do not escape, so that a copy of a value on the stack stays
// there.
func copySlice(c, src reflect.Value) {
	switch n := src.Len(); {
	case src.IsNil():
	case n == 0:
		c.SetCap(0) // no element is shared
	default:
		c.SetZero()
		c.Grow(n)
		c.SetLen(n)
		reflect.Copy(c, src)
	}
}

// flatMapCopy returns the copyFunc of t, a flat map (see isFlat): the
// maps.Clone of flatMapClones if the underlying type of t is one of
// theirs, and copyFlatMap otherwise.
func flatMapCopy(t reflect.Type) copyFunc {
	mt := reflect.MapOf(t.Key(), t.Elem())
	clone, ok := flatMapClones[mt]
	if !ok {
		return copyFlatMap
	}
	return func(v reflect.Value, _ map[uintptr]reflect.Value) reflect.Value {
		if v.IsNil() {
			return v
		}
		// Converting the value of Interface, which is not addressable,
		// does not allocate, where converting v may.
		m := reflect.ValueOf(v.Interface())
		if mt != t {
			m = m.Convert(mt)
		}
		c := reflect.ValueOf(clone.boxed(m.Interface()))
		if mt != t {
			c = c.Convert(t)
		}
		return c
	}
}

// copyFlatMap is the copyFunc of a flat map (see isFlat) whose type
// flatMapClones does not cover: a new map of the same entries, as
// maps.Clone makes it (nil stays nil). The keys and values go through two
// temporaries, so that the copy allocates the same, besides the map,
// whatever the number of entries.
func copyFlatMap(v reflect.Value, _ map[uintptr]reflect.Value) reflect.Value {
	if v.IsNil() {
		return v
	}
	t := v.Type()
	c := reflect.MakeMapWithSize(t, v.Len())
	key, elem := reflect.New(t.Key()).Elem(), reflect.New(t.Elem()).Elem()
	for it := v.MapRange(); it.Next(); {
		key.SetIterKey(it)
		elem.SetIterValue(it)
		c.SetMapIndex(key, elem)
	}
	return c
}

// A fieldCopy is an exported field of a struct type whose values need a
// copy (see needsCopy). A flat slice (see isFlat) is copied in place by
// copySlice, any other field by fn. A nilable field that is nil is
// skipped: its copy is nil, made without calling a function of WithClone.
type fieldCopy struct {
	index   int
	flat    bool
	nilable bool
	fn      copyFunc
}

// copiedFields returns the fields of the struct type t whose values need
// a copy.
func (r *valueFuncs) copiedFields(t reflect.Type) []fieldCopy {
	var fields []fieldCopy
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		if fn := r.copyFuncOf(f.Type); fn != nil {
			if canBeNil(f.Type) {
				flat := f.Type.Kind() == reflect.Slice && r.isFlat(f.Type)
				fields = append(fields, fieldCopy{index: i, flat: flat, nilable: true, fn: fn})
			} else {
				fields = append(fields, fieldCopy{index: i, fn: fn})
			}
		}
	}
	return fields
}

// copySliceFields copies in place the flat slices of fields in c, a
// settable copy of the struct src (see copySlice). It reports whether
// another field of fields needs its copy: one that is not nilable, or not
// nil.
func copySliceFields(c, src reflect.Value, fields []fieldCopy) (more bool) {
	for _, f := range fields {
		switch v := src.Field(f.index); {
		case f.nilable && v.IsNil():
		case f.flat:
			copySlice(c.Field(f.index), v)
		default:
			more = true
		}
	}
	return more
}

// copyOtherFields returns c, a struct of the quickCopy q whose flat
// slices are already copied, with its other fields copied too (see
// copyFields). It takes c by value, so that only the copies that call it
// move a struct to the heap.
func copyOtherFields[T any](c T, q *quickCopy) T {
	var seen map[uintptr]reflect.Value // only pointers need it
	if q.pointers {
		seen = make(map[uintptr]reflect.Value)
	}
	copyFields(reflect.ValueOf(&c).Elem(), q.fields, seen)
	return c
}

// copyFields replaces the fields of fields in c, a settable struct, with
// their copy made with seen (see copyFunc), except flat slices and nil
// values.
func copyFields(c reflect.Value, fields []fieldCopy, seen map[uintptr]reflect.Value) {
	for _, f := range fields {
		if v := c.Field(f.index); !f.flat && (!f.nilable || !v.IsNil()) {
			v.Set(f.fn(v, seen))
		}
	}
}

// needsCopy reports whether values of type t must be copied for a reader:
// if t is given to WithClone, or holds a slice, map, pointer or interface,
// directly, in its arrays or in the exported fields of its structs.
func (r *valueFuncs) needsCopy(t reflect.Type) bool { return r.copyFuncOf(t) != nil }

// hasPointers reports whether a copy of a value of type t may meet a
// pointer or an interface, so that it needs a map of the pointers copied
// (see copyFunc). For a Redacted, it looks at the value held. visited
// holds the types seen, for recursive types.
func hasPointers(t reflect.Type, visited map[reflect.Type]bool) bool {
	if visited[t] {
		return false
	}
	visited[t] = true
	if e := redactedElem(t); e != nil {
		return hasPointers(e, visited)
	}
	switch t.Kind() {
	case reflect.Pointer, reflect.Interface:
		return true
	case reflect.Slice, reflect.Array:
		return hasPointers(t.Elem(), visited)
	case reflect.Map:
		return hasPointers(t.Key(), visited) || hasPointers(t.Elem(), visited)
	case reflect.Struct:
		for i := range t.NumField() {
			if f := t.Field(i); f.IsExported() && hasPointers(f.Type, visited) {
				return true
			}
		}
	}
	return false
}

// A copyFunc returns a copy of v, a value of the type it was made for
// (see makeCopyFunc), that shares no pointer, slice or map that a reader,
// or package yaml unmarshaling into the copy, could write through. seen
// maps the pointers copied to their copies, so that a pointer met twice
// is copied once. seen may be nil if v holds no pointer or interface (see
// hasPointers).
type copyFunc func(v reflect.Value, seen map[uintptr]reflect.Value) reflect.Value

// copyFuncOf returns the copyFunc of type t made with the functions of r,
// or nil if values of type t need no copy. r.copyFuncs caches it, as the
// copy of an interface value calls copyFuncOf with the dynamic type of
// each value.
func (r *valueFuncs) copyFuncOf(t reflect.Type) copyFunc {
	if fn, ok := r.copyFuncs.Load(t); ok {
		return fn.(copyFunc)
	}
	fn := r.makeCopyFunc(t, map[reflect.Type]*copyEntry{})
	r.copyFuncs.Store(t, fn)
	return fn
}

// A copyEntry is the copyFunc of a type that makeCopyFunc is making, or
// has made if done.
type copyEntry struct {
	fn   copyFunc
	done bool
}

// makeCopyFunc returns the copyFunc of type t, or nil if values of type t
// need no copy. building holds the types whose copyFunc is being made, or
// has been, by the same call of copyFuncOf.
func (r *valueFuncs) makeCopyFunc(t reflect.Type, building map[reflect.Type]*copyEntry) copyFunc {
	if e, ok := building[t]; ok {
		if e.done {
			return e.fn
		}
		// t holds itself, through a pointer, slice or map, so it needs a
		// copy, whose function is not made yet.
		return func(v reflect.Value, seen map[uintptr]reflect.Value) reflect.Value { return e.fn(v, seen) }
	}
	e := new(copyEntry)
	building[t] = e
	e.fn = r.makeCopyFuncOf(t, building)
	e.done = true
	return e.fn
}

// makeCopyFuncOf makes the copyFunc of t for makeCopyFunc. A type given
// to WithClone is copied with its function. The copy of a type with a
// Clone method and unexported fields panics (see cloneHazard). A Redacted
// is copied with the copyFunc of its value if that value needs a copy;
// otherwise its copies may share it, as it never changes.
func (r *valueFuncs) makeCopyFuncOf(t reflect.Type, building map[reflect.Type]*copyEntry) copyFunc {
	if c, ok := r.clones[t]; ok {
		return registeredCopyFunc(t, c.call)
	}
	if cloneHazard(t) {
		// Only the dynamic type of an interface value gets here: Define
		// and Bind refuse the others (see Set.checkClone).
		return func(v reflect.Value, _ map[uintptr]reflect.Value) reflect.Value {
			if canBeNil(t) && v.IsNil() {
				return v
			}
			panic("midflight: " + cloneAdvice(t))
		}
	}
	if e := redactedElem(t); e != nil {
		elem := r.makeCopyFunc(e, building)
		if elem == nil {
			return nil
		}
		return func(v reflect.Value, seen map[uintptr]reflect.Value) reflect.Value {
			red, _ := asRedacted(v.Interface())
			return reflect.ValueOf(red.copyWith(elem, seen))
		}
	}
	switch t.Kind() {
	case reflect.Pointer:
		var elem copyFunc
		var fields []fieldFunc // of a struct copied in place
		_, registered := r.clones[t.Elem()]
		if t.Elem().Kind() == reflect.Struct && !registered && !cloneHazard(t.Elem()) && redactedElem(t.Elem()) == nil {
			fields = r.structFuncs(t.Elem(), building)
		} else {
			elem = r.makeCopyFunc(t.Elem(), building)
		}
		return func(v reflect.Value, seen map[uintptr]reflect.Value) reflect.Value {
			if v.IsNil() {
				return v
			}
			if c, ok := seen[v.Pointer()]; ok {
				return c
			}
			c := reflect.New(t.Elem())
			seen[v.Pointer()] = c
			if elem == nil {
				c.Elem().Set(v.Elem())
				copyStructFields(c.Elem(), v.Elem(), fields, seen)
			} else {
				c.Elem().Set(elem(v.Elem(), seen))
			}
			return c
		}
	case reflect.Struct:
		fields := r.structFuncs(t, building)
		if fields == nil {
			return nil
		}
		return func(v reflect.Value, seen map[uintptr]reflect.Value) reflect.Value {
			c := reflect.New(t).Elem()
			c.Set(v)
			copyStructFields(c, v, fields, seen)
			return c
		}
	case reflect.Slice:
		elem := r.makeCopyFunc(t.Elem(), building)
		return func(v reflect.Value, seen map[uintptr]reflect.Value) reflect.Value {
			if v.IsNil() {
				return v
			}
			c := reflect.MakeSlice(t, v.Len(), v.Len())
			if elem == nil {
				reflect.Copy(c, v)
				return c
			}
			for i := range v.Len() {
				c.Index(i).Set(elem(v.Index(i), seen))
			}
			return c
		}
	case reflect.Array:
		elem := r.makeCopyFunc(t.Elem(), building)
		if elem == nil || t.Len() == 0 {
			return nil
		}
		return func(v reflect.Value, seen map[uintptr]reflect.Value) reflect.Value {
			c := reflect.New(t).Elem()
			for i := range v.Len() {
				c.Index(i).Set(elem(v.Index(i), seen))
			}
			return c
		}
	case reflect.Map:
		elem := r.makeCopyFunc(t.Elem(), building)
		if elem == nil {
			return flatMapCopy(t)
		}
		return func(v reflect.Value, seen map[uintptr]reflect.Value) reflect.Value {
			if v.IsNil() {
				return v
			}
			c := reflect.MakeMapWithSize(t, v.Len())
			for it := v.MapRange(); it.Next(); {
				c.SetMapIndex(it.Key(), elem(it.Value(), seen))
			}
			return c
		}
	case reflect.Interface:
		return func(v reflect.Value, seen map[uintptr]reflect.Value) reflect.Value {
			if v.IsNil() {
				return v
			}
			elem := r.copyFuncOf(v.Elem().Type())
			if elem == nil {
				return v
			}
			c := reflect.New(t).Elem()
			c.Set(elem(v.Elem(), seen))
			return c
		}
	}
	return nil
}

// A fieldFunc is an exported field of a struct type whose values need a
// copy, with its copyFunc.
type fieldFunc struct {
	index int
	fn    copyFunc
}

// structFuncs returns the fields of the struct type t whose values need
// a copy, for makeCopyFunc.
func (r *valueFuncs) structFuncs(t reflect.Type, building map[reflect.Type]*copyEntry) []fieldFunc {
	var fields []fieldFunc
	for i := range t.NumField() {
		if f := t.Field(i); f.IsExported() {
			if fn := r.makeCopyFunc(f.Type, building); fn != nil {
				fields = append(fields, fieldFunc{i, fn})
			}
		}
	}
	return fields
}

// copyStructFields replaces the fields of fields in c, a settable copy of
// the struct v, with copies of those of v.
func copyStructFields(c, v reflect.Value, fields []fieldFunc, seen map[uintptr]reflect.Value) {
	for _, f := range fields {
		c.Field(f.index).Set(f.fn(v.Field(f.index), seen))
	}
}

// registeredCopyFunc returns the copyFunc of t that calls call, the
// function given to WithClone for t. A nil value is its own copy, and a
// pointer met twice is copied once, as other pointers are.
func registeredCopyFunc(t reflect.Type, call copyFunc) copyFunc {
	switch {
	case t.Kind() == reflect.Pointer:
		return func(v reflect.Value, seen map[uintptr]reflect.Value) reflect.Value {
			if v.IsNil() {
				return v
			}
			if c, ok := seen[v.Pointer()]; ok {
				return c
			}
			c := call(v, nil)
			seen[v.Pointer()] = c
			return c
		}
	case canBeNil(t):
		return func(v reflect.Value, _ map[uintptr]reflect.Value) reflect.Value {
			if v.IsNil() {
				return v
			}
			return call(v, nil)
		}
	}
	return call
}

// cloneHazard reports whether t has a method Clone() t in its method set,
// as *tls.Config does, and unexported fields (its own or, for a pointer,
// those of the struct it points to). Such a type copies its unexported
// state with Clone, which the package never calls by itself: any other
// copy would share that state or duplicate its locks. Define and Bind
// refuse it unless it is given to WithClone (see Set.checkClone).
//
// The method is looked up by a constant name only: TestMethodLookups
// fails on any other MethodByName or Method(i) call, which would make the
// linker keep every exported method.
func cloneHazard(t reflect.Type) bool {
	if t.Kind() == reflect.Interface {
		return false
	}
	m, ok := t.MethodByName("Clone")
	if !ok || m.Type.NumIn() != 1 || m.Type.NumOut() != 1 || m.Type.Out(0) != t {
		return false
	}
	s := t
	if s.Kind() == reflect.Pointer {
		s = s.Elem()
	}
	if s.Kind() != reflect.Struct {
		return false
	}
	for i := range s.NumField() {
		if !s.Field(i).IsExported() {
			return true
		}
	}
	return false
}

// cloneAdvice returns the panic message for t, a type that cloneHazard
// reports and that is not given to WithClone, with the code to write.
func cloneAdvice(t reflect.Type) string {
	return fmt.Sprintf("%v has a Clone method and unexported fields; register it with "+
		"midflight.WithClone(func(c %[1]v) %[1]v { return c.Clone() }) in New", t)
}

// unclonable returns a type that cloneHazard reports and that is not
// given to WithClone, found where a copy of a value of type t reaches, or
// nil. It does not look inside types given to WithClone, nor at the
// dynamic types of interfaces, which the copy checks (see
// makeCopyFuncOf). visited holds the types seen.
func (r *valueFuncs) unclonable(t reflect.Type, visited map[reflect.Type]bool) reflect.Type {
	if visited[t] {
		return nil
	}
	visited[t] = true
	if _, ok := r.clones[t]; ok {
		return nil
	}
	if cloneHazard(t) {
		return t
	}
	if e := redactedElem(t); e != nil {
		return r.unclonable(e, visited)
	}
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
		return r.unclonable(t.Elem(), visited)
	case reflect.Struct:
		for i := range t.NumField() {
			if f := t.Field(i); f.IsExported() {
				if h := r.unclonable(f.Type, visited); h != nil {
					return h
				}
			}
		}
	}
	return nil
}

// checkClone panics, naming call, such as `Define("tls")`, and showing
// the code to write, if a var of type t holds a type with a Clone method
// and unexported fields not given to WithClone (see
// valueFuncs.unclonable). It changes nothing, so Define and Bind call it
// before they change anything.
func (s *Set) checkClone(call string, t reflect.Type) {
	if h := s.funcs.orNone().unclonable(t, map[reflect.Type]bool{}); h != nil {
		panic("midflight: " + call + ": " + cloneAdvice(h))
	}
}

// merges reports whether each source of a var of type t builds on the
// value of the sources below it: true for a struct or a map, or a pointer
// to or a Redacted of one, unless it is read from text as it is. Package
// yaml merges into the value it is given at every depth (see Var.start).
// Other values, lists included, replace the value below.
func merges(t reflect.Type) bool {
	text := isTextType(t)
	t = unwrapType(t)
	return (t.Kind() == reflect.Struct || t.Kind() == reflect.Map) && !text
}

// formatText returns v as text that unmarshalText reads back, with the
// entries of maps sorted by key, so that the text of a value never
// changes.
func formatText[T any](v T, isText bool, opts yaml.Options) string {
	// Nil slices and maps are null, which reads back as nil (in a
	// replace of Tx.Apply; other sources read it as no value); [] or {}
	// would read back empty and count as a change.
	b, err := yaml.Marshal(v, opts, yamltext.FlowStyle(true), yaml.Deterministic(true),
		yaml.FormatNilSliceAsNull(true), yaml.FormatNilMapAsNull(true))
	if err != nil {
		return fmt.Sprint(v)
	}
	if isText {
		var s string
		if yaml.Unmarshal(b, &s) == nil {
			return s
		}
	}
	return strings.TrimSuffix(string(b), "\n")
}

// redact returns err, or an error without the value if the var is
// secret: YAML errors quote the value they could not unmarshal.
func (b *base) redact(err error) error {
	if !b.secret {
		return err
	}
	if line, column, _, ok := yaml.Position(err); ok && line > 0 {
		return fmt.Errorf("yaml: line %d, column %d: invalid value for %s (redacted)", line, column, b.key)
	}
	return fmt.Errorf("invalid value for %s (redacted)", b.key)
}

// isEmptyNode reports whether tok is an empty node, such as the value of
// "key:" with nothing after it, which provides no value.
func isEmptyNode(tok yamltext.Token) bool {
	return tok.Kind() == yamltext.KindNull && tok.Tag() == "" && tok.String() == ""
}
