// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/novabyte/midflight/internal/yaml"
)

// flagValue is the [flag.Value] of a var (see WithFlags). Setting it sets
// the SourceFlag layer of the var, which Init applies. Once the sources
// have been read, setting it is an error. The flag of a list may be
// repeated (see repeats): each occurrence adds its items to those before,
// one item unless it is a YAML list (see Var.parseList). An occurrence
// whose text is null (see base.nullText) sets nothing: it adds no item,
// and for another var it removes the value of the occurrences before.
// The flag of an old key of the var (see Alias) sets the same layer and
// records its use for Status.DeprecatedKeys.
type flagValue[T any] struct {
	f          *Var[T]
	alias      string // the old key named by the flag, or "" for the key of f
	*flagState        // shared by the flags of f
}

// flagState is the state shared by the flags of a var: the flag of its
// key and those of its old keys.
type flagState struct {
	mu    sync.Mutex  // held by Set, so that an occurrence sees those before
	given atomic.Bool // Set has staged a value (see shown)
}

// String returns the value of the flag as text, as Info.Text does: the
// value given to the flag until the sources are read (see shown), then
// the current value. For a zero flagValue, which the flag package uses to
// hide zero defaults in its help, and for a secret var, it returns the
// text of the zero value.
func (v *flagValue[T]) String() string {
	if v == nil || v.f == nil || v.f.secret {
		var zero T
		return formatText(zero, isText[T](), yamlOptions(yaml.SnakeCase, false, 0))
	}
	return formatText(v.shown(), v.f.isText, v.f.set.yamlOptions())
}

// shown returns the value that String and Get show, not copied. Before
// the first successful read, it is the staged flag layer, so a parsed
// flag shows what was given (as flag.Visit expects). Otherwise it is the
// current value.
func (v *flagValue[T]) shown() T {
	s := v.f.set
	if !v.given.Load() { // nothing staged; also, Set.register defines the flag with s.mu held
		return v.f.loadState().value
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if l := v.f.layers.at(SourceFlag); l.ok && !s.status.loaded {
		return l.value
	}
	return v.f.loadState().value
}

// Set implements flag.Value: it reads text (see parseGiven) and stages
// it in the flag layer for Init, or a flag layer with no value if text is
// null and the var is not a list. Once the sources have been read, it
// returns an error. Set.mu must not be held.
func (v *flagValue[T]) Set(text string) error {
	origin := "-" + v.f.key
	if v.alias != "" {
		origin = "-" + v.alias
	}
	if refused, err := v.f.set.refused(v.f, SourceFlag, staged{ok: true, origin: origin}); refused {
		return err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	null := v.f.nullText(text)
	texts := []string{text}
	if v.f.repeat {
		v.f.set.mu.Lock()
		l := v.f.textLayer(SourceFlag)
		v.f.set.mu.Unlock()
		switch {
		case null: // adds no item, and keeps those before
			v.recordAlias()
			return nil
		case l.ok:
			texts = append(slices.Clip(l.texts), text)
		}
	}
	st := staged{origin: origin} // no value, if null
	if !null {
		x, err := v.f.parseGiven(texts, true)
		if err != nil {
			if p, ok := err.(*PanicError); ok {
				err = newErrorMsg(v.f.key, SourceFlag, origin, p, p.Error())
			}
			v.f.set.metricRejected(v.f.key, SourceFlag, rejectReason(err), err)
			return err
		}
		st = staged{ok: true, value: x, origin: origin, texts: texts}
	}
	if err := v.f.set.set(context.Background(), v.f, SourceFlag, st); err != nil { // flag.Value.Set takes no context
		return err
	}
	v.given.Store(true)
	v.recordAlias()
	return nil
}

// recordAlias records the use of the old key of v, if its flag is that of
// an old key (see Alias). Set.mu must not be held.
func (v *flagValue[T]) recordAlias() {
	if v.alias != "" {
		s := v.f.set
		s.mu.Lock()
		s.aliasFlags = append(s.aliasFlags, flagAliasUse(v.alias, v.f.key))
		s.mu.Unlock()
	}
}

// parseGiven reads a value of v from texts: the occurrences of its flag,
// if flag, or the text given to Tx.Patch. Unless v merges, it checks the
// value. The value of a var that merges builds on the sources below it,
// which are not read yet, so Init reads it again onto them and checks it
// (see Set.derive).
func (v *Var[T]) parseGiven(texts []string, flag bool) (any, error) {
	value, err := v.unmarshal(texts, staged{}, flag)
	if err != nil {
		return nil, err
	}
	if !v.merge {
		if err := v.check(value); err != nil {
			return nil, err
		}
	}
	return value, nil
}

// errFlagAfterLoad is the error of a flag set once the sources have been
// read.
var errFlagAfterLoad = errors.New("flags are read once, by Init; use Override to change a value at runtime")

// Get implements [flag.Getter]. It returns a copy (see Var) of the value
// that String shows, or the zero value if the var is secret.
func (v *flagValue[T]) Get() any {
	if v.f.secret {
		var zero T
		return zero
	}
	return v.f.copy(v.shown())
}

// IsBoolFlag lets the flag of a bool var, or of a Redacted[bool], be
// given without a value (-debug).
func (v *flagValue[T]) IsBoolFlag() bool {
	if v != nil && v.f != nil {
		return plainType(v.f.valueType()).Kind() == reflect.Bool
	}
	return plainType(reflect.TypeFor[T]()).Kind() == reflect.Bool
}
