// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
)

// A Group reads the vars bound to the fields of a struct of type T as one
// value of type T. [Set.Bind] makes it. Each field is a var of its own,
// with its key, environment variable, flag, checks and options, while the
// package that owns T needs no dependency on midflight (see "Config
// structs" in the package docs).
//
// A Group is safe for concurrent use.
type Group[T any] struct {
	set    *Set
	prefix string
	name   string        // how errors name the group (see loadName)
	origin reflect.Value // the pointer given to Bind, to find the fields given to Var
	def    T             // with the fields that are not bound
	clone  func(T) T
	fields []boundField
	secret *base // the var of the first secret field, if any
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

// A boundField is a field of the struct of a Group and its var.
type boundField struct {
	index  int                                     // of the field in the struct
	v      entry                                   // the var of the field
	read   func(dst reflect.Value, snap *Snapshot) // sets dst, the field, to the value in snap, not copied
	tagged bool                                    // bound from its usage tag (see tagField)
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
	bind func(s *Set, prefix, key, usage string) (definition, func(dst reflect.Value, snap *Snapshot))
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
// [Set.Bind]. Its var has the given usage and options, and the field's
// value as its default:
//
//	midflight.Field(&def.Timeout, "request timeout", midflight.Positive(), midflight.Dynamic())
//
// An empty usage takes the text of the field's usage tag, so that a field
// bound from its tag can get options without repeating its usage. The
// options must apply to the field's type, as in [Set.Define]; Bind panics
// otherwise. With [Required], the field's value in the struct given to
// Bind is only what reads before Init return, and no check runs on it.
//
// Field panics if ptr is nil.
func Field[F any](ptr *F, usage string, opts ...VarOption) GroupField {
	if ptr == nil {
		panic("midflight: Field called with a nil pointer")
	}
	o, bad := resolveOptions[F](opts)
	return GroupField{kind: fieldVar, ptr: reflect.ValueOf(ptr), usage: usage, bad: bad, bind: func(s *Set, prefix, key, usage string) (definition, func(reflect.Value, *Snapshot)) {
		o := o
		if prefix != "" && len(o.aliases) > 0 { // old keys are relative to the prefix, as keys are
			olds := o.aliases
			o.aliases = make([]string, len(olds))
			for i, old := range olds {
				o.aliases[i] = prefix + "." + old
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
// [Set.Bind]. ptr points to the field, which is not a var and keeps its
// value in the struct given to Bind:
//
//	midflight.Skip(&def.Clock), // set by the program
//
// Bind requires Skip for every exported field that is not given with
// [Field], has no usage tag and whose yaml tag is not "-". A field with
// either tag may be given with Skip too.
//
// Skip panics if ptr is nil.
func Skip[F any](ptr *F) GroupField {
	if ptr == nil {
		panic("midflight: Skip called with a nil pointer")
	}
	return GroupField{kind: fieldSkipped, ptr: reflect.ValueOf(ptr)}
}

// Bind defines a var for each setting of the struct that def points to,
// and returns the [Group] that reads them (see "Config structs" in the
// package docs).
//
// A field is a setting if it is given with [Field], or if it has a usage
// tag, such as `usage:"query timeout"`, and is not given with [Skip]. A
// field bound from its tag has the tag's text as its usage and no options.
// Every other exported field, an embedded struct of an exported type
// included, must be given with Skip unless its yaml tag is "-".
// Unexported fields are never vars.
//
// The key of a field's var is the prefix, a dot and the field's name: the
// name in its yaml tag, or its Go name converted by the key naming of s
// (see [WithKeyNaming]). An empty prefix puts the vars at the top level.
// The value of a field in *def is the default of its var; fields that are
// not vars keep their value in def. A field that is a struct is one var,
// whatever the tags of its own fields. Struct and map fields merge across
// the sources as such vars of [Set.Define] do.
//
// Bind checks every field before it defines any var or flag, so a
// recovered panic leaves s unchanged. It panics if:
//   - T is not a struct, def is nil or prefix is not a valid key;
//   - a GroupField was not made by Field or Skip, does not point to an
//     exported field of *def, or is given twice;
//   - the key name of a field given with Field or bound from its tag is
//     not valid, or the yaml tag of a field given with Field is "-";
//   - two fields have the same key (the panic names both);
//   - an option given to Field does not apply to the type of its field;
//   - an exported field is neither a setting nor given with Skip, and its
//     yaml tag is not "-" (the panic names the fields);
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
	s.checkClone(fmt.Sprintf("Bind(%q)", prefix), t) // the struct, all its fields included
	g := &Group[T]{set: s, prefix: prefix, origin: reflect.ValueOf(def), clone: cloneFunc[T](s.funcs)}
	g.def = g.copy(*def)
	rv := reflect.ValueOf(def).Elem()
	// Check every field before defining any var.
	type given struct {
		field  GroupField
		index  int
		key    string
		usage  string
		tagged bool
	}
	var (
		vars    []given
		indexes []int // of the fields given, with Field or Skip
	)
	keyOf := func(sf reflect.StructField) string {
		name := s.fieldName(sf)
		if name == "" || strings.Contains(name, ".") || validKey(name) != nil {
			panic(fmt.Sprintf("midflight: Bind(%q): field %s has the invalid key name %q", prefix, sf.Name, name))
		}
		if prefix != "" {
			return prefix + "." + name
		}
		return name
	}
	for _, f := range fields {
		if f.kind != fieldVar && f.kind != fieldSkipped {
			panic(fmt.Sprintf("midflight: Bind(%q) called with a GroupField not made by Field or Skip", prefix))
		}
		index := -1
		for i := range t.NumField() {
			if fv := rv.Field(i); fv.Type() == f.ptr.Type().Elem() && fv.Addr().Pointer() == f.ptr.Pointer() {
				index = i
				break
			}
		}
		if index < 0 {
			panic(fmt.Sprintf("midflight: Bind(%q): a Field or Skip does not point to a field of the struct", prefix))
		}
		sf := t.Field(index)
		if !sf.IsExported() {
			panic(fmt.Sprintf("midflight: Bind(%q): field %s is not exported", prefix, sf.Name))
		}
		if slices.Contains(indexes, index) {
			panic(fmt.Sprintf("midflight: Bind(%q): field %s given twice", prefix, sf.Name))
		}
		indexes = append(indexes, index)
		if f.kind == fieldSkipped {
			continue
		}
		if f.bad != "" {
			panic(fmt.Sprintf("midflight: Bind(%q): field %s: %s", prefix, sf.Name, f.bad))
		}
		usage := f.usage
		if usage == "" {
			usage = sf.Tag.Get(usageTag)
		}
		vars = append(vars, given{f, index, keyOf(sf), usage, false})
	}
	var missing []string
	for i := range t.NumField() {
		sf := t.Field(i)
		if !sf.IsExported() || slices.Contains(indexes, i) {
			continue
		}
		if name, _, _ := strings.Cut(sf.Tag.Get("yaml"), ","); name == "-" { // names no key: never a var
			continue
		}
		usage, ok := sf.Tag.Lookup(usageTag)
		if !ok {
			missing = append(missing, sf.Name)
			continue
		}
		vars = append(vars, given{tagField(rv.Field(i)), i, keyOf(sf), usage, true})
	}
	switch len(missing) {
	case 0:
	case 1:
		panic(fmt.Sprintf("midflight: Bind(%q): the field %s has no usage tag: give it with Field, or with Skip if it is not a setting",
			prefix, missing[0]))
	default:
		panic(fmt.Sprintf("midflight: Bind(%q): the fields %s have no usage tag: give them with Field, or with Skip if they are not settings",
			prefix, strings.Join(missing, ", ")))
	}
	for i, f := range vars {
		if j := slices.IndexFunc(vars[:i], func(o given) bool { return o.key == f.key }); j >= 0 {
			a, b := t.Field(vars[j].index).Name, t.Field(f.index).Name
			if vars[j].index > f.index {
				a, b = b, a
			}
			panic(fmt.Sprintf("midflight: Bind(%q): fields %s and %s both have the key %q", prefix, a, b, f.key))
		}
	}
	// Make every var, which checks its default, then add them all to s,
	// or none if one conflicts with another var.
	defs := make([]definition, len(vars))
	keys := make([]string, len(vars))
	for i, f := range vars {
		d, read := f.field.bind(s, prefix, f.key, f.usage)
		defs[i], keys[i] = d, f.key
		g.fields = append(g.fields, boundField{index: f.index, v: d.e, read: read, tagged: f.tagged})
		if b := d.e.common(); b.secret && g.secret == nil {
			g.secret = b
		}
	}
	s.register(fmt.Sprintf("Bind(%q)", prefix), defs...)
	g.name = loadName(prefix, keys)
	return g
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

// Load returns the current values of the group's vars as a T, read from
// one [Snapshot]. Its slices, maps and pointers are copies that the caller
// may modify. A check of the Set must not call Load (see "Checks" in the
// package docs). Before Init, Load returns the defaults (see "Before
// Init").
func (g *Group[T]) Load() T {
	check := false // the call is made by a check of the Set at startup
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
// or its keys if the prefix is empty, and name the group's vars set by a
// source other than their default. They are replaced if a field is
// secret; to check only some fields, use [Group.Var] and [Set.Check].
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
// those of Check if the group has no prefix.
func loadName(prefix string, keys []string) string {
	if prefix != "" {
		return fmt.Sprintf("the group %s", prefix)
	}
	return fmt.Sprintf("the group of %s", strings.Join(slices.Sorted(slices.Values(keys)), ", "))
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
	if s.early && !g.set.inStartupCheck() {
		g.readBefore()
	}
	return g.copy(*v)
}

// readBefore records the reads of g's vars in a snapshot taken before the
// first successful read of the sources as reads before it (see
// Var.readEarly), except for vars whose sources have been read since.
// Load and In call it for every such read, reads of the kept struct
// included, but never from a check of the Set (see Set.inStartupCheck).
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
// kept.
func (g *Group[T]) build(s *Snapshot) *T {
	b := g.built.Load()
	keep := s.reads == nil && s == g.set.snap.Load()
	if keep && b != nil && g.sameStates(b.snap, s) {
		g.built.Store(&groupValue{snap: s, value: b.value})
		return b.value.(*T)
	}
	v := g.def // the struct is never given to a reader: In copies it
	rv := reflect.ValueOf(&v).Elem()
	for _, f := range g.fields {
		f.read(rv.Field(f.index), s)
	}
	if keep {
		g.built.Store(&groupValue{snap: s, value: &v})
	}
	return &v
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
// given to Bind, so a program can read, observe or override that field
// alone. A check of the Set that compares some fields reads their vars
// with In, so that its error names only them and is not redacted for
// another secret field:
//
//	idle, life := authCfg.Var(&def.IdleTimeout), authCfg.Var(&def.Lifetime)
//	cfg.Check(func(s *midflight.Snapshot) error {
//		if idle.In(s) > life.In(s) {
//			return errors.New("auth.idle_timeout exceeds auth.lifetime")
//		}
//		return nil
//	})
//
// Var panics if field does not point to a field given to Bind with
// [Field]. A field bound from its usage tag has no *Var[F], unless its
// type is any.
func (g *Group[T]) Var[F any](field *F) *Var[F] {
	if field != nil {
		p, rv := reflect.ValueOf(field).Pointer(), g.origin.Elem()
		for _, f := range g.fields {
			if fv := rv.Field(f.index); fv.Type() == reflect.TypeFor[F]() && fv.Addr().Pointer() == p {
				if v, ok := f.v.(*Var[F]); ok {
					return v
				}
				panic(fmt.Sprintf("midflight: Group.Var: the field %s was bound from its usage tag; give it with Field(&def.%[1]s, \"\") to get its var",
					rv.Type().Field(f.index).Name))
			}
		}
	}
	panic(fmt.Sprintf("midflight: Group.Var: the pointer of type %v is not a field given with Field to Bind(%q)", reflect.TypeFor[*F](), g.prefix))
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
