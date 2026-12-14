// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
)

// A Group reads the vars bound to the fields of a struct of type T as one
// value of type T. [Set.Bind] makes it, and [Group.Section] the group of
// one of its sections. Each setting of the struct, at any
// depth of its sections, is a var of its own, with its key, environment
// variable, flag, checks and options, while the package that owns T needs
// no dependency on midflight (see "Config structs" in the package docs).
//
// A Group is safe for concurrent use.
type Group[T any] struct {
	set    *Set
	prefix string
	name   string // how errors name the group (see loadName)
	def    T      // with the fields that are not bound
	clone  func(T) T
	fields []boundField
	// ptrs are the sections of T that are pointers, each after the
	// section that holds it, so that build allocates the outer ones
	// first. arena is nil if there are none, and otherwise a struct type
	// whose field 0 is a T and field i the struct of ptrs[i-1], the
	// holder i (see boundField), so that a struct of the group and its
	// sections take one allocation (see build and treeCopy).
	ptrs  []ptrSection
	arena reflect.Type
	// tree copies the structs of the group for readers, as clone, if the
	// group has pointer sections and T is not given to WithClone (see
	// copyTree).
	tree *treeCopy
	// addrs are the exported fields of *def that Bind met, at any depth,
	// so that Var and Ref find the field given to them.
	addrs  []fieldAddr
	secret *base // the var of the first secret field, if any
	// bind is the Bind that made the group, shared with the groups of its
	// sections, and at the section of bind that the group reads, or nil
	// for the struct given to Bind (see Section).
	bind *binding
	at   *sectionAddr
	// built is the struct that In built last for the current Snapshot of
	// the Set. In copies it while that snapshot is current, or while the
	// states of the group's vars in it stay the same.
	built atomic.Pointer[groupValue]
}

// A groupValue is the struct of a Group built from the values of its vars
// in snap (see Group.build). value is a *T for a Group[T]; a type of its
// own for each T would make programs larger. It never changes once
// stored and is never given to a reader: In returns copies.
type groupValue struct {
	snap  *Snapshot
	value any
}

// A boundField is a field of the struct of a Group, at any depth, and its
// var.
type boundField struct {
	// holder is the struct that holds the field: 0 for the struct of the
	// group, i+1 for the struct of Group.ptrs[i].
	holder int
	index  []int                                   // of the field in its holder, through the plain sections between them
	v      entry                                   // the var of the field
	read   func(dst reflect.Value, snap *Snapshot) // sets dst, the field, to the value in snap, not copied
	tagged bool                                    // bound from its usage tag (see tagField)
}

// A ptrSection is a section of a Group that is a pointer to a struct.
// Group.build points it to a new copy of def in each struct it builds, so
// that the structs of a group share no section with each other or with
// Group.def.
type ptrSection struct {
	holder int           // the struct that holds the pointer (see boundField.holder)
	index  []int         // of the pointer in its holder
	typ    reflect.Type  // of the struct
	def    reflect.Value // the struct in Group.def, or its zero value if the pointer is nil there
}

// A fieldAddr is an exported field of the struct given to Bind that Bind
// met, at any depth, for Group.Var, Group.Ref and Group.Section.
type fieldAddr struct {
	ptr    reflect.Value // pointer to the field in the struct given to Bind
	path   string        // its Go path, such as Socket.Port
	field  int           // index in Group.fields, or -1 if the field is not a var
	not    string        // why the field is not a var, such as "a section"
	holder int           // where the field is (see boundField)
	index  []int
}

// A binding is what Group.Section needs of a Bind, which the groups of
// its sections share: the tree of the struct given to Bind, whose holders
// and indexes are those of the group of Bind (see boundField).
type binding struct {
	call     string        // such as Bind("db"), for panics
	def      reflect.Value // the def of the group of Bind
	fields   []boundField
	ptrs     []ptrSection
	plains   []sectionAt
	addrs    []fieldAddr
	sections []*sectionAddr
}

// A sectionAddr is a section of a Bind, at any depth, which Group.Section
// reads as a group of its own. Its struct is at index in the struct
// holder (see boundField), or, for a section that is a pointer, is the
// holder, with a nil index.
type sectionAddr struct {
	id     fieldID // of its struct in the struct given to Bind, once Bind set its nil section pointers
	key    string  // its key, that of the struct that holds it if it is inlined
	path   string  // its Go path, such as Social.Steam
	holder int
	index  []int
	group  atomic.Value // its *Group[S], once Section made it
}

// A GroupField is an argument of [Set.Bind]: a struct field that is a var,
// with its usage and options, made by [Field], or a field that is not a
// var, made by [Skip].
type GroupField struct {
	kind  fieldKind
	ptr   reflect.Value // pointer to the field in the struct given to Bind
	usage string        // given to Field; "" for the text of the usage tag
	bad   string        // why an option does not apply to the field, for Bind's panic
	// bind makes the var of the field for register (see Set.newVar), and
	// the function that reads its value into the field of a struct.
	// section is the key of the field's section (the prefix at the top
	// level), which old keys are relative to.
	bind func(s *Set, section, key, usage string) (definition, func(dst reflect.Value, snap *Snapshot))
}

// A fieldKind tells what a GroupField is. The zero value is a GroupField
// not made by this package.
type fieldKind uint8

const (
	_            fieldKind = iota
	fieldVar               // Field
	fieldSkipped           // Skip
)

// usageTag is the struct tag that holds the usage of a field's var (see
// Set.Bind).
const usageTag = "usage"

// Field returns the GroupField of the struct field that ptr points to, for
// [Set.Bind]. ptr may point into a section, such as &def.Socket.Port. The
// field's var has the given usage and options, and the field's value as
// its default:
//
//	midflight.Field(&def.Timeout, "request timeout", midflight.Positive(), midflight.Dynamic())
//
// An empty usage takes the text of the field's usage tag, so that a field
// bound from its tag can get options without repeating its usage. The
// options must apply to the field's type, as in [Set.Define]; Bind panics
// otherwise. The old keys of [Alias] are relative to the field's section,
// as its key is. With [Required], the field's value in the struct given
// to Bind is only what reads before Init return, and no check runs on
// it.
//
// A section given with Field is one var: its value merges across the
// sources as a struct var of [Set.Define] does, and the options apply to
// the whole struct.
//
// Field panics if ptr is nil.
func Field[F any](ptr *F, usage string, opts ...VarOption) GroupField {
	if ptr == nil {
		panic("midflight: Field called with a nil pointer")
	}
	o, bad := resolveOptions[F](opts)
	return GroupField{kind: fieldVar, ptr: reflect.ValueOf(ptr), usage: usage, bad: bad, bind: func(s *Set, section, key, usage string) (definition, func(reflect.Value, *Snapshot)) {
		o := o
		if section != "" && len(o.aliases) > 0 { // old keys are relative to the section, as keys are
			olds := o.aliases
			o.aliases = make([]string, len(olds))
			for i, old := range olds {
				o.aliases[i] = section + "." + old
			}
		}
		v, d := s.newVar(key, *ptr, usage, o, nil)
		return d, func(dst reflect.Value, snap *Snapshot) {
			*dst.Addr().Interface().(*F) = v.in(snap)
		}
	}}
}

// tagField returns the GroupField of fv, an exported field of the struct
// given to Bind that Bind binds from its usage tag: a var of the field's
// type with no options. No type parameter can name a type found by
// reflection, so the var is a Var[any] whose values have the field's type
// (see Var.typ), unless that type is any.
func tagField(fv reflect.Value) GroupField {
	return GroupField{kind: fieldVar, ptr: fv.Addr(), bind: func(s *Set, _, key, usage string) (definition, func(reflect.Value, *Snapshot)) {
		typ := fv.Type()
		if typ == reflect.TypeFor[any]() {
			typ = nil
		}
		v, d := s.newVar(key, fv.Interface(), usage, varOptions[any]{}, typ)
		return d, func(dst reflect.Value, snap *Snapshot) {
			if x := reflect.ValueOf(v.in(snap)); x.IsValid() {
				dst.Set(x)
			} else {
				dst.SetZero()
			}
		}
	}}
}

// Skip returns the GroupField of a struct field that is not a setting, for
// [Set.Bind]. ptr points to the field, at any depth, which is not a var
// and keeps its value in the struct given to Bind:
//
//	midflight.Skip(&def.Clock),           // set by the program
//	midflight.Skip(&def.Socket.TLSCerts), // loaded from other settings
//
// A section given with Skip is not a var, nor are its fields. Bind
// requires Skip for every exported field that is not given with [Field],
// is not a section, has no usage tag and whose yaml tag is not "-". A
// field with either tag may be given with Skip too.
//
// Skip panics if ptr is nil.
func Skip[F any](ptr *F) GroupField {
	if ptr == nil {
		panic("midflight: Skip called with a nil pointer")
	}
	return GroupField{kind: fieldSkipped, ptr: reflect.ValueOf(ptr)}
}

// Bind defines a var for each setting of the struct that def points to,
// at any depth, and returns the [Group] that reads them (see "Config
// structs" in the package docs).
//
// A field whose type is a struct, or a pointer to one, is a section: Bind
// binds its fields by the same rules, under the section's key. The
// section's usage tag is its heading in the help (see
// [Set.PrintDefaults]). A struct that reads itself, by implementing
// [encoding.TextUnmarshaler] or a YAML unmarshaler (as [time.Time] does),
// a [Redacted], and a struct copied whole, by a function of [WithClone]
// or a Clone method (see "Reading values" in the package docs), are not
// sections; neither are maps, slices, arrays, interfaces and other
// pointers. A section given with [Field] is one var, and one given with
// [Skip] keeps its value in def.
//
// Any other field is a setting if it is given with Field, or if it has a
// usage tag, such as `usage:"query timeout"`, and is not given with Skip.
// A field bound from its tag has the tag's text as its usage and no
// options; [Group.Ref] reads it. Every other exported field must be given
// with Skip unless its yaml tag is "-". Unexported fields are never vars.
//
// An embedded struct, or pointer to one, without a name in its yaml tag
// is inlined, as package yaml reads it: its fields are bound as fields of
// the struct that embeds it, under the same key. So are the exported
// fields of an embedded struct of an unexported type, and a section with
// the yaml option inline. An embedded field with a yaml name is a section
// of that name.
//
// The key of a field's var is the prefix, the names of its sections and
// its name, separated by dots: the name in its yaml tag, or its Go name
// converted by the key naming of s (see [WithKeyNaming]). An empty prefix
// puts the vars at the top level. The value of a field in *def is the
// default of its var; fields that are not vars keep their value in def.
// The fields of a nil section pointer of *def have their zero values as
// defaults, and Bind sets the pointer to a new zero struct, so that Ref
// and [Group.Var] can point into it. Struct and map vars merge across the
// sources as such vars of [Set.Define] do. Each read of the group returns
// a new struct with new sections (see [Group.Load]).
//
// Bind checks every field before it defines any var or flag, so a
// recovered panic leaves s unchanged. It panics, naming fields by their
// Go path, such as Socket.Port, if:
//   - T is not a struct, def is nil or prefix is not a valid key;
//   - a GroupField was not made by Field or Skip, does not point to an
//     exported field of *def or of its sections, or is given twice;
//   - the key name of a section, or of a field given with Field or bound
//     from its tag, is not valid, or the yaml tag of a field given with
//     Field is "-";
//   - a section holds its own type, directly or through other sections,
//     and is not given with Field or Skip;
//   - two section pointers of *def point to the same struct, or an
//     embedded field of an unexported type is a pointer to a section;
//   - two fields have the same key (the panic names both);
//   - an option given to Field does not apply to the type of its field;
//   - an exported field is neither a setting nor a section, is not given
//     with Skip, and its yaml tag is not "-" (the panic names the fields);
//   - [Set.Define] would panic for a field, such as for a default that
//     fails a check, or a key, environment variable or flag that conflicts
//     with another var.
func (s *Set) Bind[T any](prefix string, def *T, fields ...GroupField) *Group[T] {
	t := reflect.TypeFor[T]()
	switch {
	case t.Kind() != reflect.Struct:
		panic(fmt.Sprintf("midflight: Bind(%q) called with a %v, not a struct", prefix, t))
	case def == nil:
		panic(fmt.Sprintf("midflight: Bind(%q) called with a nil struct", prefix))
	case prefix != "" && validKey(prefix) != nil:
		panic(fmt.Sprintf("midflight: Bind: invalid key prefix %q", prefix))
	}
	call := fmt.Sprintf("Bind(%q)", prefix)
	s.checkClone(call, t) // the struct, all its fields included
	g := &Group[T]{set: s, prefix: prefix, clone: cloneFunc[T](s.funcs)}
	g.def = g.copy(*def)
	// Check every field before defining any var.
	b := &binder{s: s, call: call, fields: fields, given: make(map[fieldID][]int, len(fields)), found: make([]string, len(fields)),
		types: []reflect.Type{t}, pointers: map[fieldID]string{}}
	for i, f := range fields {
		if f.kind != fieldVar && f.kind != fieldSkipped {
			panic(fmt.Sprintf("midflight: %s called with a GroupField not made by Field or Skip", call))
		}
		id := fieldID{f.ptr.Pointer(), f.ptr.Type().Elem()}
		b.given[id] = append(b.given[id], i)
	}
	b.walk(reflect.ValueOf(def).Elem(), 0, nil, prefix, "")
	if slices.Contains(b.found, "") {
		panic(fmt.Sprintf("midflight: %s: a Field or Skip does not point to a field of the struct or of its sections", call))
	}
	switch len(b.missing) {
	case 0:
	case 1:
		panic(fmt.Sprintf("midflight: %s: the field %s has no usage tag: give it with Field, or with Skip if it is not a setting",
			call, b.missing[0]))
	default:
		panic(fmt.Sprintf("midflight: %s: the fields %s have no usage tag: give them with Field, or with Skip if they are not settings",
			call, strings.Join(b.missing, ", ")))
	}
	keys := make(map[string]string, len(b.vars)) // the Go paths of the fields, by key
	for _, f := range b.vars {
		if other, ok := keys[f.key]; ok {
			panic(fmt.Sprintf("midflight: %s: fields %s and %s both have the key %q", call, other, f.path, f.key))
		}
		keys[f.key] = f.path
	}
	// Make every var, which checks its default, then add them all to s,
	// or none if one conflicts with another var.
	defs := make([]definition, len(b.vars))
	g.fields = make([]boundField, len(b.vars))
	for i, f := range b.vars {
		d, read := f.field.bind(s, f.section, f.key, f.usage)
		defs[i] = d
		g.fields[i] = boundField{holder: f.holder, index: f.index, v: d.e, read: read, tagged: f.tagged}
		if c := d.e.common(); c.secret && g.secret == nil {
			g.secret = c
		}
	}
	g.ptrs, g.addrs = b.ptrs, b.addrs
	g.sectionDefaults()
	g.bind = &binding{call: call, def: reflect.ValueOf(&g.def).Elem(), fields: g.fields, ptrs: g.ptrs, plains: b.plains,
		addrs: g.addrs, sections: b.views}
	if len(g.ptrs) > 0 {
		arena := []reflect.StructField{{Name: "S0", Type: t}}
		for i, p := range g.ptrs {
			arena = append(arena, reflect.StructField{Name: fmt.Sprintf("S%d", i+1), Type: p.typ})
		}
		g.arena = reflect.StructOf(arena)
		if _, ok := s.funcs.orNone().clones[t]; !ok {
			g.tree = newTreeCopy(s.funcs.orNone(), t, g.arena, g.ptrs, b.plains)
			g.clone = g.copyTree
		}
	}
	g.name = loadName(prefix, slices.Collect(maps.Keys(keys)))
	if prefix != "" {
		b.sections = append([]helpSection{{key: prefix}}, b.sections...)
	}
	s.register(call, b.sections, defs...)
	for _, a := range b.allocs { // nothing can fail any more
		a.field.Set(a.ptr)
	}
	return g
}

// A fieldID identifies a field of the struct given to Bind, at any depth,
// by its address and type: the first field of a struct has the address of
// the struct.
type fieldID struct {
	addr uintptr
	typ  reflect.Type
}

// A binder walks the struct given to Set.Bind and its sections, and
// collects what Bind needs, without changing anything. Its panics name
// call.
type binder struct {
	s        *Set
	call     string
	fields   []GroupField
	given    map[fieldID][]int // the indexes in fields, by the field they point to
	found    []string          // the Go path of the field of each of fields, "" if not met
	vars     []boundVar
	sections []helpSection  // the keys of the sections and their usage, for help
	views    []*sectionAddr // the sections, for Group.Section
	ptrs     []ptrSection   // without their def, which Group.sectionDefaults sets
	plains   []sectionAt    // the sections that are not pointers, inlined ones included
	addrs    []fieldAddr
	allocs   []allocation
	missing  []string           // the Go paths of the fields that are not settings, nor given with Skip
	types    []reflect.Type     // the struct types being walked, outermost first, to find cycles
	pointers map[fieldID]string // the Go paths of the section pointers met, by the struct they point to
}

// A boundVar is a field that Bind makes a var for.
type boundVar struct {
	field   GroupField
	key     string
	section string // the key of the section of the field: the prefix at the top level
	usage   string
	path    string // the Go path of the field, such as Socket.Port
	holder  int    // see boundField
	index   []int
	tagged  bool
}

// A sectionAt is where a section is: in the struct holder (see
// boundField), at index.
type sectionAt struct {
	holder int
	index  []int
}

// A helpSection is a section of a Bind, with its usage tag, which
// Set.PrintDefaults shows as its heading.
type helpSection struct {
	key, usage string
}

// An allocation is a nil section pointer of the struct given to Bind and
// the new zero struct that Bind sets it to once nothing can fail.
type allocation struct {
	field, ptr reflect.Value
}

// walk binds the fields of v, an addressable struct held by the struct
// holder of the group (see boundField) at index, whose fields have keys
// under key and Go paths under path ("" or ending in a dot). It panics
// for the errors that Bind reports first (see Set.Bind), and collects the
// fields that are not settings.
func (b *binder) walk(v reflect.Value, holder int, index []int, key, path string) {
	t := v.Type()
	for i := range t.NumField() {
		sf, fv := t.Field(i), v.Field(i)
		at, fpath := append(slices.Clip(index), i), path+sf.Name
		if ids := b.given[fieldID{fv.Addr().Pointer(), sf.Type}]; len(ids) > 0 {
			b.givenField(ids, sf, fv, holder, at, key, fpath)
			continue
		}
		name, opts, _ := strings.Cut(sf.Tag.Get("yaml"), ",")
		section := b.isSection(sf.Type)
		inline := section && (sf.Anonymous && name == "" || hasTagOption(opts, "inline"))
		switch {
		case !sf.IsExported():
			if !inline || !sf.Anonymous {
				continue // never a var
			}
			if sf.Type.Kind() == reflect.Pointer { // reflect cannot set the fields it points to
				panic(fmt.Sprintf("midflight: %s: the embedded field %s is a pointer to a struct of an unexported type: embed the struct, export its type, or tag the field yaml:\"-\"",
					b.call, fpath))
			}
			b.plains = append(b.plains, sectionAt{holder, at})
			b.walk(fv, holder, at, key, fpath+".") // its exported fields are promoted, as package yaml reads them
		case name == "-":
			b.addrs = append(b.addrs, fieldAddr{ptr: fv.Addr(), path: fpath, field: -1, not: `tagged yaml:"-"`, holder: holder, index: at})
		case section:
			b.section(sf, fv, holder, at, key, fpath, inline)
		default:
			usage, ok := sf.Tag.Lookup(usageTag)
			if !ok {
				b.missing = append(b.missing, fpath)
				continue
			}
			b.addVar(tagField(fv), sf, fv, holder, at, key, fpath, usage, true)
		}
	}
}

// givenField binds the field sf, of value fv, that the GroupFields of
// indexes ids point to (see walk).
func (b *binder) givenField(ids []int, sf reflect.StructField, fv reflect.Value, holder int, at []int, key, fpath string) {
	f := b.fields[ids[0]]
	switch {
	case len(ids) > 1:
		panic(fmt.Sprintf("midflight: %s: field %s given twice", b.call, fpath))
	case b.found[ids[0]] != "": // the struct holds the field twice
		panic(fmt.Sprintf("midflight: %s: fields %s and %s are the same field: give each section a struct of its own", b.call, b.found[ids[0]], fpath))
	case !sf.IsExported():
		panic(fmt.Sprintf("midflight: %s: field %s is not exported", b.call, fpath))
	}
	b.found[ids[0]] = fpath
	if f.kind == fieldSkipped {
		b.addrs = append(b.addrs, fieldAddr{ptr: fv.Addr(), path: fpath, field: -1, not: "given with Skip", holder: holder, index: at})
		return
	}
	if f.bad != "" {
		panic(fmt.Sprintf("midflight: %s: field %s: %s", b.call, fpath, f.bad))
	}
	usage := f.usage
	if usage == "" {
		usage = sf.Tag.Get(usageTag)
	}
	b.addVar(f, sf, fv, holder, at, key, fpath, usage, false)
}

// section walks the fields of the section sf, of value fv (see walk). A
// nil pointer is walked as a new zero struct, which Bind stores in it
// once nothing can fail.
func (b *binder) section(sf reflect.StructField, fv reflect.Value, holder int, at []int, key, fpath string, inline bool) {
	st := sf.Type
	if st.Kind() == reflect.Pointer {
		st = st.Elem()
	}
	if slices.Contains(b.types, st) {
		panic(fmt.Sprintf("midflight: %s: the section %s holds its own type %v: give it with Field or Skip, or tag it yaml:\"-\"",
			b.call, fpath, st))
	}
	b.types = append(b.types, st)
	defer func() { b.types = b.types[:len(b.types)-1] }()
	b.addrs = append(b.addrs, fieldAddr{ptr: fv.Addr(), path: fpath, field: -1, not: "a section", holder: holder, index: at})
	if !inline {
		key = b.key(sf, key, fpath)
		b.sections = append(b.sections, helpSection{key: key, usage: sf.Tag.Get(usageTag)})
	}
	if sf.Type.Kind() != reflect.Pointer {
		b.plains = append(b.plains, sectionAt{holder, at})
		b.views = append(b.views, &sectionAddr{id: fieldID{fv.Addr().Pointer(), st}, key: key, path: fpath, holder: holder, index: at})
		b.walk(fv, holder, at, key, fpath+".")
		return
	}
	p := fv
	if p.IsNil() {
		p = reflect.New(st)
		b.allocs = append(b.allocs, allocation{field: fv, ptr: p})
	}
	id := fieldID{p.Pointer(), st}
	if other, ok := b.pointers[id]; ok {
		panic(fmt.Sprintf("midflight: %s: fields %s and %s point to the same struct: give each section a struct of its own", b.call, other, fpath))
	}
	b.pointers[id] = fpath
	b.ptrs = append(b.ptrs, ptrSection{holder: holder, index: at, typ: st})
	b.views = append(b.views, &sectionAddr{id: id, key: key, path: fpath, holder: len(b.ptrs)})
	b.walk(p.Elem(), len(b.ptrs), nil, key, fpath+".")
}

// addVar adds the var of the field sf, of value fv, given as f, to those
// that Bind makes (see walk).
func (b *binder) addVar(f GroupField, sf reflect.StructField, fv reflect.Value, holder int, at []int, section, fpath, usage string, tagged bool) {
	b.vars = append(b.vars, boundVar{field: f, key: b.key(sf, section, fpath), section: section, usage: usage, path: fpath,
		holder: holder, index: at, tagged: tagged})
	b.addrs = append(b.addrs, fieldAddr{ptr: fv.Addr(), path: fpath, field: len(b.vars) - 1, holder: holder, index: at})
}

// key returns the key of the field sf, at the Go path fpath, in the
// section whose key is section. It panics if the field's key name is not
// valid.
func (b *binder) key(sf reflect.StructField, section, fpath string) string {
	name := b.s.fieldName(sf)
	if name == "" || strings.Contains(name, ".") || validKey(name) != nil {
		panic(fmt.Sprintf("midflight: %s: field %s has the invalid key name %q", b.call, fpath, name))
	}
	if section != "" {
		return section + "." + name
	}
	return name
}

// isSection reports whether a field of type t is a section of Bind: a
// struct or a pointer to one, unless the struct reads itself (see
// hasMethods), as time.Time does, is a Redacted (see plainType), or is
// copied whole, by a function of WithClone or, as *tls.Config, by a
// Clone method that copies its unexported fields (see cloneHazard).
func (b *binder) isSection(t reflect.Type) bool {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || hasMethods(t) || plainType(t) != t {
		return false
	}
	p := reflect.PointerTo(t)
	_, clone := b.s.funcs.orNone().clones[t]
	_, pclone := b.s.funcs.orNone().clones[p]
	return !clone && !pclone && !cloneHazard(t) && !cloneHazard(p)
}

// hasTagOption reports whether opts, the options of a struct tag after
// its name, include opt.
func hasTagOption(opts, opt string) bool {
	for o := range strings.SplitSeq(opts, ",") {
		if strings.TrimSpace(o) == opt {
			return true
		}
	}
	return false
}

// sectionDefaults sets the def of each section pointer of g to the struct
// it points to in g.def, or to the zero struct if g.def holds a nil
// pointer there, which build copies.
func (g *Group[T]) sectionDefaults() {
	holders := make([]reflect.Value, 1, 1+len(g.ptrs))
	holders[0] = reflect.ValueOf(&g.def).Elem()
	for i := range g.ptrs {
		p := &g.ptrs[i]
		if ptr := holders[p.holder].FieldByIndex(p.index); !ptr.IsNil() {
			p.def = ptr.Elem()
		} else {
			p.def = reflect.Zero(p.typ)
		}
		holders = append(holders, p.def)
	}
}

// fieldName returns the key name of the struct field sf: the name in its
// yaml tag, or the one derived from its Go name, or "" if the tag is "-".
func (s *Set) fieldName(sf reflect.StructField) string {
	tag, _, _ := strings.Cut(sf.Tag.Get("yaml"), ",")
	switch {
	case tag == "-":
		return ""
	case len(tag) >= 2 && tag[0] == '\'' && tag[len(tag)-1] == '\'':
		return tag[1 : len(tag)-1]
	case tag != "":
		return tag
	}
	return s.keyNaming().Name(sf.Name)
}

// copy returns a copy of v for a reader (see Var).
func (g *Group[T]) copy(v T) T {
	if g.clone == nil {
		return v
	}
	return g.clone(v)
}

// copyTree returns a copy of v made by g.tree, in a new arena: the clone
// of a group with pointer sections. The arena gets v by an assignment
// rather than reflect.Value.Set, so that v stays on the stack.
func (g *Group[T]) copyTree(v T) T {
	a := reflect.New(g.arena).Elem()
	c := a.Field(0).Addr().Interface().(*T)
	*c = v
	g.tree.copy(a, reflect.ValueOf(&v).Elem())
	return *c
}

// Load returns the current values of the group's vars as a T, read from
// one [Snapshot]. Its slices, maps and pointers, those of its sections
// included, are copies that the caller may modify. A check of the Set
// must not call Load: the call makes the update fail (see "Checks" in the
// package docs). Before Init, Load returns the defaults (see "Before
// Init").
func (g *Group[T]) Load() T {
	check := false // the call is made by a check of the Set
	if r := g.set.checking.Load(); r != nil {
		check = r.load(g.name, g.secret)
	}
	s := g.set.Snapshot()
	if s.early && !check {
		g.readBefore()
	}
	if b := g.built.Load(); b != nil && b.snap == s { // In, inlined
		return g.copy(*b.value.(*T))
	}
	return g.copy(*g.build(s))
}

// Check adds fn to the checks of the Set (see "Checks" in the package
// docs). fn gets the T that each update would give the group, so the
// package that owns T can check it, such as with a method expression:
//
//	dbCfg.Check(db.Config.Validate)
//
// The errors of fn start with the group's prefix ("midflight: db: ..."),
// or its top-level keys and sections if the prefix is empty, and name the
// group's vars set by a source other than their default. They are replaced
// if a field is secret. A check of the group of a section (see
// [Group.Section]) reads only that section: its errors start with the key
// of the section, and are replaced only if a field of the section is
// secret. To check fields of several sections, read them with [Group.Ref]
// in a check of [Set.Check].
//
// Check panics if Init has been called or fn is nil.
func (g *Group[T]) Check(fn func(T) error) {
	if fn == nil {
		panic("midflight: Group.Check called with a nil function")
	}
	name := g.prefix
	if name == "" {
		name = g.name
	}
	g.set.addCheck("Group.Check", setCheck{name: name, given: true, fn: func(snap *Snapshot) error {
		return fn(g.In(snap))
	}})
}

// loadName returns how errors name the group of the given prefix and the
// keys of its vars: the error of a check of the Set that calls Load, and
// those of Check if the group has no prefix. Without a prefix, it names
// the top-level keys and sections of the group, not every key in them.
func loadName(prefix string, keys []string) string {
	if prefix != "" {
		return fmt.Sprintf("the group %s", prefix)
	}
	var top []string
	for _, k := range keys {
		if k, _, _ = strings.Cut(k, "."); !slices.Contains(top, k) {
			top = append(top, k)
		}
	}
	slices.Sort(top)
	return fmt.Sprintf("the group of %s", strings.Join(top, ", "))
}

// In returns the values of the group's vars in the snapshot s as a T (see
// [Var.In]). It reads every var of the group (see "Checks" in the package
// docs). In panics if the vars are not in s.
func (g *Group[T]) In(s *Snapshot) T {
	var v *T
	if b := g.built.Load(); b != nil && b.snap == s {
		v = b.value.(*T)
	} else {
		v = g.build(s)
	}
	if s.early && !g.set.runsCheck() {
		g.readBefore()
	}
	return g.copy(*v)
}

// readBefore records the reads of g's vars in a snapshot taken before the
// first successful read of the sources as reads before it (see
// Var.readEarly), except for vars whose sources have been read since.
// Load and In call it for every such read, reads of the kept struct
// included, but never from a check of the Set (see Set.runsCheck).
func (g *Group[T]) readBefore() {
	for _, f := range g.fields {
		if r := f.v.readBefore(); !r.Load() && f.v.head(f.v.state()).early {
			r.Store(true) // once: a store on each read would make readers write a shared line
		}
	}
}

// build returns the struct of g in the snapshot s, which In copies. For
// the current snapshot of the Set, it keeps the struct for later reads
// until an update changes the snapshot. A struct kept for an earlier
// snapshot is kept again if g's vars have the same states in s, since an
// update of other vars leaves it unchanged. A snapshot is never half an
// update, so neither is the struct. The snapshot of a check of the Set
// records the vars it reads, so its struct is built every time and never
// kept. Each section pointer of the struct points to a new copy of its
// def (see ptrSection).
func (g *Group[T]) build(s *Snapshot) *T {
	b := g.built.Load()
	keep := s.reads == nil && s == g.set.snap.Load()
	if keep && b != nil && g.sameStates(b.snap, s) {
		g.built.Store(&groupValue{snap: s, value: b.value})
		return b.value.(*T)
	}
	var v *T // the struct is never given to a reader: In copies it
	if g.arena == nil {
		v = new(T)
		*v = g.def
		root := reflect.ValueOf(v).Elem()
		for _, f := range g.fields {
			f.read(root.FieldByIndex(f.index), s)
		}
	} else {
		a := reflect.New(g.arena).Elem()
		a.Field(0).Set(reflect.ValueOf(&g.def).Elem())
		for i, p := range g.ptrs {
			n := a.Field(i + 1)
			n.Set(p.def)
			a.Field(p.holder).FieldByIndex(p.index).Set(n.Addr())
		}
		for _, f := range g.fields {
			f.read(a.Field(f.holder).FieldByIndex(f.index), s)
		}
		v = a.Field(0).Addr().Interface().(*T)
	}
	if keep {
		g.built.Store(&groupValue{snap: s, value: v})
	}
	return v
}

// A treeCopy copies the structs of a group with pointer sections for its
// readers, as cloneFunc would, but in one allocation for the struct and
// its sections (see Group.arena), and without the map of the pointers
// copied, which the sections, never shared (see ptrSection), do not need.
type treeCopy struct {
	arena    reflect.Type // see Group.arena
	ptrs     []ptrSection
	fields   [][]treeField // of each holder (see boundField), those that need a copy
	pointers bool          // a field of fields may hold pointers (see hasPointers)
}

// A treeField is a field of a holder of a group that needs a copy, with
// how to copy it (see fieldCopy).
type treeField struct {
	index []int
	fieldCopy
}

// newTreeCopy returns the treeCopy of a group of the struct type t, with
// the arena type arena, the pointer sections ptrs and the other sections
// plains, for the copies of r. The fields of plains are copied one by
// one, so that a pointer section in one is not copied twice.
func newTreeCopy(r *valueFuncs, t, arena reflect.Type, ptrs []ptrSection, plains []sectionAt) *treeCopy {
	tc := &treeCopy{arena: arena, ptrs: ptrs, fields: make([][]treeField, 1+len(ptrs))}
	visited := map[reflect.Type]bool{}
	var add func(holder int, t reflect.Type, index []int)
	add = func(holder int, t reflect.Type, index []int) {
		for i := range t.NumField() {
			sf, at := t.Field(i), append(slices.Clip(index), i)
			is := func(s sectionAt) bool { return s.holder == holder && slices.Equal(s.index, at) }
			switch {
			case slices.ContainsFunc(plains, is):
				add(holder, sf.Type, at)
			case !sf.IsExported() || slices.ContainsFunc(ptrs, func(p ptrSection) bool { return is(sectionAt{p.holder, p.index}) }):
			default:
				if fn := r.copyFuncOf(sf.Type); fn != nil {
					f := treeField{index: at, fieldCopy: fieldCopy{fn: fn}}
					if canBeNil(sf.Type) {
						f.nilable, f.flat = true, sf.Type.Kind() == reflect.Slice && r.isFlat(sf.Type)
					}
					tc.fields[holder] = append(tc.fields[holder], f)
					tc.pointers = tc.pointers || !f.flat && hasPointers(sf.Type, visited)
				}
			}
		}
	}
	add(0, t, nil)
	for i, p := range ptrs {
		add(i+1, p.typ, nil)
	}
	return tc
}

// copy makes field 0 of the arena a (see Group.arena), a copy of src,
// the struct of a group, share nothing with src: each pointer section
// points to a copy of its struct in a, and the fields that need a copy
// are copied. It reads src only to copy flat slices (see copyFields), so
// src does not escape.
func (tc *treeCopy) copy(a, src reflect.Value) {
	c := a.Field(0)
	var seen map[uintptr]reflect.Value
	tc.copyFields(c, src, tc.fields[0], &seen)
	for i, p := range tc.ptrs {
		ptr := a.Field(p.holder).FieldByIndex(p.index) // still the section of src, as its holder is a copy
		n, from := a.Field(i+1), ptr.Elem()
		n.Set(from)
		tc.copyFields(n, from, tc.fields[i+1], &seen)
		ptr.Set(n.Addr())
	}
}

// copyFields copies the fields of fields in c, a settable copy of the
// struct src, making the map seen when a copy needs it (see copyFunc).
// Only the flat slices are read from src, by copySlice, which lets it
// stay on the stack; the other fields are read from c, which holds the
// same values.
func (tc *treeCopy) copyFields(c, src reflect.Value, fields []treeField, seen *map[uintptr]reflect.Value) {
	for _, f := range fields {
		switch v := c.FieldByIndex(f.index); {
		case f.nilable && v.IsNil():
		case f.flat:
			copySlice(v, src.FieldByIndex(f.index))
		default:
			if *seen == nil && tc.pointers {
				*seen = make(map[uintptr]reflect.Value)
			}
			v.Set(f.fn(v, *seen))
		}
	}
}

// sameStates reports whether g's vars have the same states, so the same
// values, in the snapshots a and b of its Set.
func (g *Group[T]) sameStates(a, b *Snapshot) bool {
	for _, f := range g.fields {
		if i := f.v.common().index; a.state(i) != b.state(i) {
			return false
		}
	}
	return true
}

// Var returns the var of the field that field points to in the struct
// given to Bind, at any depth, so that a program can override or observe
// that field alone. The field must be given to Bind with [Field]: a field
// bound from its usage tag has no *Var[F], unless its type is any. To
// read a field, use [Group.Ref], which takes any field that is a var.
//
// Var panics if field does not point to a var of the group (see
// [Group.Ref]), or points to one bound from its tag.
func (g *Group[T]) Var[F any](field *F) *Var[F] {
	f, path := g.lookup("Group.Var", reflect.ValueOf(field), reflect.TypeFor[F]())
	if v, ok := g.fields[f].v.(*Var[F]); ok {
		return v
	}
	panic(fmt.Sprintf("midflight: Group.Var: the field %s was bound from its usage tag: read it with Group.Ref(&def.%[1]s), or give it with Field(&def.%[1]s, \"\") to get its var",
		path))
}

// Ref returns the [Ref] that reads the var of the field that field points
// to in the struct given to Bind, at any depth. The field may be given to
// Bind with [Field] or bound from its usage tag. A check of the Set that
// compares some fields reads them with In, so that its error names only
// them and is not redacted for another secret field of the group:
//
//	ping, pong := server.Ref(&def.Socket.PingPeriodMs), server.Ref(&def.Socket.PongWaitMs)
//	cfg.Check(func(s *midflight.Snapshot) error {
//		if ping.In(s) >= pong.In(s) {
//			return errors.New("socket.ping_period_ms must be less than socket.pong_wait_ms")
//		}
//		return nil
//	})
//
// Ref panics if field does not point to a field of the struct that is a
// var: it is nil, a section, a field given with [Skip] or tagged
// yaml:"-", or a field of another struct.
func (g *Group[T]) Ref[F any](field *F) Ref[F] {
	f, _ := g.lookup("Group.Ref", reflect.ValueOf(field), reflect.TypeFor[F]())
	if v, ok := g.fields[f].v.(*Var[F]); ok {
		return Ref[F]{v: v}
	}
	return Ref[F]{tag: g.fields[f].v.(*Var[any])} // bound from its tag, with values of type F (see lookup)
}

// lookup returns the index in g.fields of the field that ptr, of type
// *typ, points to, and its Go path. It panics, naming method, if ptr is
// nil or does not point to a field of g that is a var of type typ.
func (g *Group[T]) lookup(method string, ptr reflect.Value, typ reflect.Type) (int, string) {
	if !ptr.IsNil() {
		p := ptr.Pointer()
		var other *fieldAddr // a var of another type at the same address
		for i := range g.addrs {
			switch a := &g.addrs[i]; {
			case a.ptr.Pointer() != p:
			case a.ptr.Type().Elem() != typ:
				if a.field >= 0 {
					other = a
				}
			case a.field >= 0:
				return a.field, a.path
			default:
				panic(fmt.Sprintf("midflight: %s: the field %s of %s is not a var: it is %s", method, a.path, g.of(), a.not))
			}
		}
		if other != nil { // a pointer into a var that is a struct, or of the wrong type
			panic(fmt.Sprintf("midflight: %s: the pointer of type %v is not a var of %s: it points to the var %s, of type %v, or into it",
				method, ptr.Type(), g.of(), other.path, other.ptr.Type().Elem()))
		}
	}
	panic(fmt.Sprintf("midflight: %s: the pointer of type %v is not a field of %s", method, ptr.Type(), g.whole()))
}

// of returns how panics name the struct of g after "of": Bind("db"), or
// the section Pool of Bind("db") for the group of a section.
func (g *Group[T]) of() string {
	if g.at == nil {
		return g.bind.call
	}
	return "the section " + g.at.path + " of " + g.bind.call
}

// whole returns how panics name the struct of g as a whole.
func (g *Group[T]) whole() string {
	if g.at == nil {
		return "the struct given to " + g.bind.call
	}
	return g.of()
}

// Section returns the [Group] that reads a section of g alone, at any
// depth. section points to the struct of the section in the struct given
// to Bind: &def.Logger for a section of type Logger, or def.Satori for a
// section of type *Satori, which Bind sets if it is nil:
//
//	satori := cfg.Section(def.Satori)   // a *Group[Satori]
//	satori.Check(Satori.Validate)       // "midflight: satori: ..."
//	timeout := satori.Ref(&def.Satori.Timeout)
//
// The group of a section defines nothing: it reads the vars that Bind made
// for the fields of the section, and its prefix is the key of the section
// (that of the struct that holds it, for an inlined section). It has
// every method of a Group, Section included. Its reads cost what the
// section holds, not what g holds. Its [Group.Check] reads only the
// section, so an update skips it unless a var of the section changes, and
// its errors start with the key of the section, name only the vars of the
// section, and are replaced only if a field of the section is secret. Use
// it for the rules of one section, and [Set.Check] with [Ref.In] for rules
// across sections (see "Checks" in the package docs).
//
// Section returns the same Group for a section on every call, also
// through the group of another section. It may be called after Init; the
// Check of the group it returns may not.
//
// Section panics if section does not point to the struct of a section of
// g: if it is nil, a field that is a var (a struct given with [Field]
// included), a section given with [Skip], a pointer to a section pointer
// (&def.Satori, for which Section(def.Satori) is meant), or a struct
// outside g.
func (g *Group[T]) Section[S any](section *S) *Group[S] {
	t := reflect.TypeFor[S]()
	if section == nil {
		panic(fmt.Sprintf("midflight: Group.Section called with a nil *%v", t))
	}
	id := fieldID{reflect.ValueOf(section).Pointer(), t}
	for _, sec := range g.bind.sections {
		switch {
		case sec.id != id:
		case g.at != nil && sec != g.at && !g.bind.within(g.at, sec.holder, sec.index):
			panic(fmt.Sprintf("midflight: Group.Section: the section %s of %s is not in %s", sec.path, g.bind.call, g.of()))
		default:
			return sectionGroup[S](g.set, g.bind, sec)
		}
	}
	for _, a := range g.addrs {
		switch {
		case a.ptr.Pointer() != id.addr || a.ptr.Type().Elem() != t:
		case a.field >= 0:
			panic(fmt.Sprintf("midflight: Group.Section: the field %s of %s is a var, not a section: read it with Group.Ref(&def.%[1]s)", a.path, g.of()))
		case a.not == "a section": // the pointer of a section: the sections that are structs matched above
			panic(fmt.Sprintf("midflight: Group.Section: the field %s of %s is a pointer to a section: write Group.Section(def.%[1]s)", a.path, g.of()))
		default:
			panic(fmt.Sprintf("midflight: Group.Section: the field %s of %s is not a section: it is %s", a.path, g.of(), a.not))
		}
	}
	panic(fmt.Sprintf("midflight: Group.Section: the pointer of type %v is not a section of %s", reflect.TypeFor[*S](), g.whole()))
}

// sectionGroup returns the group of sec, a section of the Bind b of the
// Set s whose struct has the type S: the one made first, which sec keeps.
func sectionGroup[S any](s *Set, b *binding, sec *sectionAddr) *Group[S] {
	if g, ok := sec.group.Load().(*Group[S]); ok {
		return g
	}
	g := &Group[S]{set: s, prefix: sec.key, clone: cloneFunc[S](s.funcs), bind: b, at: sec}
	holder := b.def
	if sec.holder > 0 {
		holder = b.ptrs[sec.holder-1].def
	}
	if sec.index != nil {
		holder = holder.FieldByIndex(sec.index)
	}
	reflect.ValueOf(&g.def).Elem().Set(holder)
	holders := b.holders(sec)
	for _, p := range b.ptrs {
		if h, at, ok := rebase(holders, sec, p.holder, p.index); ok {
			g.ptrs = append(g.ptrs, ptrSection{holder: h, index: at, typ: p.typ, def: p.def})
		}
	}
	fields := make([]int, len(b.fields)) // the index of each field of b in g.fields
	var keys []string
	for i, f := range b.fields {
		h, at, ok := rebase(holders, sec, f.holder, f.index)
		if !ok {
			continue
		}
		fields[i] = len(g.fields)
		g.fields = append(g.fields, boundField{holder: h, index: at, v: f.v, read: f.read, tagged: f.tagged})
		c := f.v.common()
		keys = append(keys, c.key)
		if c.secret && g.secret == nil {
			g.secret = c
		}
	}
	for _, a := range b.addrs {
		if h, at, ok := rebase(holders, sec, a.holder, a.index); ok {
			if a.field >= 0 {
				a.field = fields[a.field]
			}
			a.holder, a.index = h, at
			g.addrs = append(g.addrs, a)
		}
	}
	if len(g.ptrs) > 0 {
		var plains []sectionAt
		for _, p := range b.plains {
			if h, at, ok := rebase(holders, sec, p.holder, p.index); ok {
				plains = append(plains, sectionAt{h, at})
			}
		}
		t := reflect.TypeFor[S]()
		arena := []reflect.StructField{{Name: "S0", Type: t}}
		for i, p := range g.ptrs {
			arena = append(arena, reflect.StructField{Name: fmt.Sprintf("S%d", i+1), Type: p.typ})
		}
		g.arena = reflect.StructOf(arena)
		g.tree = newTreeCopy(s.funcs.orNone(), t, g.arena, g.ptrs, plains)
		g.clone = g.copyTree
	}
	g.name = loadName(sec.key, keys)
	if !sec.group.CompareAndSwap(nil, g) { // made by another call meanwhile
		return sec.group.Load().(*Group[S])
	}
	return g
}

// holders maps the holders of b (see boundField) that are in the section
// sec to those of the group of sec: the struct of sec is its holder 0,
// and the pointer sections in it are its holders 1 and up, in the order
// of b.ptrs.
func (b *binding) holders(sec *sectionAddr) map[int]int {
	holders := map[int]int{sec.holder: 0}
	for i, p := range b.ptrs { // each after the section that holds it
		if _, _, ok := rebase(holders, sec, p.holder, p.index); ok {
			holders[i+1] = len(holders)
		}
	}
	return holders
}

// within reports whether the place at index in the struct holder of b
// (see boundField) is in the section sec, at any depth.
func (b *binding) within(sec *sectionAddr, holder int, index []int) bool {
	_, _, ok := rebase(b.holders(sec), sec, holder, index)
	return ok
}

// rebase returns the holder and index in the section sec of the place at
// index in the struct holder of its Bind, and whether that place is in
// the section, not the section itself. holders are those of
// binding.holders.
func rebase(holders map[int]int, sec *sectionAddr, holder int, index []int) (int, []int, bool) {
	h, ok := holders[holder]
	switch {
	case !ok:
		return 0, nil, false
	case holder != sec.holder:
		return h, index, true
	case len(index) <= len(sec.index) || !slices.Equal(index[:len(sec.index)], sec.index):
		return 0, nil, false
	}
	return 0, index[len(sec.index):], true
}

// Observe calls fn with the current value of the group before it returns,
// then each time an update changes one of the group's vars, until ctx is
// done or stop is called. It is [Set.Observe] for g, with fn reading the
// group with In: after the first call, fn runs on the Set's delivery
// goroutine and must return quickly (see "Observing changes" in the
// package docs).
//
// Observe panics if ctx or fn is nil.
func (g *Group[T]) Observe(ctx context.Context, fn func(T)) (stop func()) {
	if fn == nil {
		panic("midflight: Group.Observe called with a nil function")
	}
	return g.set.Observe(ctx, func(snap *Snapshot) { fn(g.In(snap)) }, g)
}

// observed implements Observable.
func (g *Group[T]) observed() (*Set, []int) {
	if g == nil {
		return nil, nil
	}
	indexes := make([]int, len(g.fields))
	for i, f := range g.fields {
		indexes[i] = f.v.common().index
	}
	return g.set, indexes
}

// A Ref reads the var of one field of a [Group], at any depth, as a value
// of the field's type F, whether the field was given to [Set.Bind] with
// [Field] or bound from its usage tag. [Group.Ref] makes it. Its methods
// are those of the field's [Var], with the same rules (see "Reading
// values" and "Checks" in the package docs). The methods of the zero Ref
// panic.
//
// A Ref is safe for concurrent use.
type Ref[F any] struct {
	v   *Var[F]   // the var of a field given with Field, or of a field of type any
	tag *Var[any] // or else the var of a field bound from its tag, whose values are Fs (see Var.typ)
}

// Load returns the current value of the field's var, as [Var.Load] does.
// A Set check must read with [Ref.In]: a call of Load from a check of the
// Set of the var makes the update fail.
func (r Ref[F]) Load() F {
	if r.tag == nil {
		return r.v.Load()
	}
	x, _ := r.tag.Load().(F)
	return x
}

// In returns the value of the field's var in the snapshot s, as [Var.In]
// does. In panics if the var is not in s.
func (r Ref[F]) In(s *Snapshot) F {
	if r.tag == nil {
		return r.v.In(s)
	}
	x, _ := r.tag.In(s).(F)
	return x
}

// Key returns the key of the field's var.
func (r Ref[F]) Key() string {
	if r.tag == nil {
		return r.v.Key()
	}
	return r.tag.Key()
}

// Info describes the field's var, as [Var.Info] does.
func (r Ref[F]) Info() Info {
	if r.tag == nil {
		return r.v.Info()
	}
	return r.tag.Info()
}
