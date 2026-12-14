// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package midflight

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/novabyte/midflight/internal/yaml"
	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// KeyValues is a set of KEY=VALUE pairs, such as the environment that a
// program passes to the code it runs. Unlike other lists, its pairs merge
// by key across the sources and the occurrences of a flag, as a map does
// (see "Sources and precedence" in the package docs).
//
// A pair splits at its first "=": "C=x=y" gives C the value "x=y". A pair
// without "=" is an error, and so is a key that is empty or holds "=",
// also in the default or an override. In a file, the value is a list of
// pairs or a mapping of strings, in which a null deletes the pair of its
// key:
//
//	runtime:
//	  env:
//	    - API_URL=https://example.com
//	    - FEATURE_FLAGS=store,events
//	  # or: env: {API_URL: "https://example.com", FEATURE_FLAGS: "store,events"}
//
// Values may hold commas, so the text of an environment variable, a flag
// or [Tx.Patch] is one pair taken as it is, unless it starts with "[" (a
// YAML list of pairs) or is null or ~, which sets nothing:
//
//	myapp -runtime.env API_URL=https://example.com -runtime.env FEATURE_FLAGS=store,events
//	MYAPP_RUNTIME_ENV='[A=1, B=2]' myapp
//
// A null for the whole var, or for a field of a struct var, keeps the
// pairs below, as for any var (see "Sources and precedence" in the
// package docs). The text of a KeyValues is a flow list of its pairs
// sorted by key, such as [A=9, B=3, C=x=y], or null for nil.
type KeyValues map[string]string

var keyValuesType = reflect.TypeFor[KeyValues]()

// MarshalYAML returns kv as a YAML flow list of its pairs sorted by key,
// such as [A=1, B=x=y], or null if kv is nil (see Info.Text). It returns
// an error if a key is empty or holds "=", as the text would not read
// back as kv.
func (kv KeyValues) MarshalYAML() ([]byte, error) {
	if kv == nil {
		return []byte("null"), nil
	}
	if err := checkPairs(kv); err != nil {
		return nil, err
	}
	pairs := make([]string, 0, len(kv))
	for _, k := range slices.Sorted(maps.Keys(kv)) {
		pairs = append(pairs, k+"="+kv[k])
	}
	return yaml.Marshal(pairs, yamltext.FlowStyle(true))
}

// UnmarshalYAML adds the pairs of data to kv, so that a value read onto
// the value of the sources below merges with it by key. data is a YAML
// list of KEY=VALUE strings or a mapping of strings, or null, which sets
// kv to nil (a Set gives it no null: see "Sources and precedence" in the
// package docs). UnmarshalYAML changes nothing if data is invalid.
func (kv *KeyValues) UnmarshalYAML(data []byte) error {
	dec := yamltext.NewDecoder(bytes.NewReader(data))
	tok, err := dec.ReadToken()
	if err != nil {
		return err
	}
	var add KeyValues
	var del []string
	switch tok.Kind() {
	case yamltext.KindNull:
		*kv = nil
		return nil
	case yamltext.KindBeginSequence:
		add, err = readPairList(dec)
	case yamltext.KindBeginMapping:
		add, del, err = readPairMapping(dec)
	default:
		err = errors.New("key-value pairs must be a list of KEY=VALUE strings or a mapping, e.g. [A=1, B=2]")
	}
	if err != nil {
		return err
	}
	for _, k := range del {
		delete(*kv, k)
	}
	*kv = mergePairs(*kv, add)
	return nil
}

// readPairList reads a YAML list of KEY=VALUE strings from dec, from past
// its start to its end. The last value of a key wins.
func readPairList(dec *yamltext.Decoder) (KeyValues, error) {
	add := make(KeyValues)
	for i := 1; dec.PeekKind() != yamltext.KindEndSequence; i++ {
		tok, err := dec.ReadToken()
		if err != nil {
			return nil, err
		}
		if tok.Kind() != yamltext.KindString {
			return nil, fmt.Errorf("item %d of the list is not a KEY=VALUE string", i)
		}
		k, v, err := splitPair(tok.String())
		if err != nil {
			return nil, fmt.Errorf("item %d of the list: %w", i, err)
		}
		add[k] = v
	}
	_, err := dec.ReadToken()
	return add, err
}

// readPairMapping reads a YAML mapping of strings from dec, from past its
// start to its end. It returns the pairs to add, and the keys whose value
// is an explicit null, whose pairs it deletes. A key with nothing after it
// changes nothing.
func readPairMapping(dec *yamltext.Decoder) (add KeyValues, del []string, err error) {
	add = make(KeyValues)
	for dec.PeekKind() != yamltext.KindEndMapping {
		key, err := dec.ReadToken()
		if err != nil {
			return nil, nil, err
		}
		if key.Kind() != yamltext.KindString {
			return nil, nil, errors.New("a key of the mapping is not a string")
		}
		k := key.String()
		val, err := dec.ReadToken()
		if err != nil {
			return nil, nil, err
		}
		if val.Kind() != yamltext.KindString && val.Kind() != yamltext.KindNull {
			return nil, nil, fmt.Errorf("the value of %s is not a string (quote it if it is text)", quote(k))
		}
		if err := checkPairKey(k); err != nil {
			return nil, nil, err
		}
		switch {
		case val.Kind() == yamltext.KindString:
			add[k] = val.String()
		case !isEmptyNode(val):
			del = append(del, k)
		}
	}
	_, err = dec.ReadToken()
	return add, del, err
}

// mergePairs returns kv with the pairs of add, whose values win. It
// writes kv in place, unless kv is nil.
func mergePairs(kv, add KeyValues) KeyValues {
	if kv == nil {
		return add
	}
	maps.Copy(kv, add)
	return kv
}

// splitPair returns the key and value of pair, KEY=VALUE: the text
// before its first "=", which must not be empty, and all the text after.
func splitPair(pair string) (key, value string, err error) {
	key, value, found := strings.Cut(pair, "=")
	switch {
	case !found:
		return "", "", fmt.Errorf("%s is not a KEY=VALUE pair", quote(pair))
	case key == "":
		return "", "", fmt.Errorf("the pair %s has an empty key", quote(pair))
	}
	return key, value, nil
}

// checkPairKey returns an error if k cannot be the key of a pair: if it
// is empty or holds "=".
func checkPairKey(k string) error {
	switch {
	case k == "":
		return errors.New("a key-value pair has an empty key")
	case strings.Contains(k, "="):
		return fmt.Errorf("the key %s holds \"=\"", quote(k))
	}
	return nil
}

// checkPairs returns an error if a key of kv cannot be the key of a pair
// (see checkPairKey), the first of them in key order.
func checkPairs(kv KeyValues) error {
	for _, k := range slices.Sorted(maps.Keys(kv)) {
		if err := checkPairKey(k); err != nil {
			return err
		}
	}
	return nil
}

// pairsCheck is the check that a var of type KeyValues runs before those
// of its options. It also applies to a Var[any] bound to a field of that
// type (see Var.typ) and to a Redacted of one. The keys must be valid (see
// checkPairKey), so that the text of the var reads back as the same value.
func pairsCheck[T any](v T) error {
	kv, _ := reveal(v).(KeyValues)
	return checkPairs(kv)
}

// isListText reports whether text, after spaces and tabs, starts with
// "[", as a YAML list does.
func isListText(text string) bool { return strings.HasPrefix(strings.TrimLeft(text, " \t"), "[") }

// addPair returns kv with the pair of text, one KEY=VALUE pair taken as
// it is, for the text of a var of type KeyValues (see Var.readPairs). It
// writes kv in place, unless kv is nil. The YAML null, which only the
// replace of Tx.Apply gives (see base.nullText), gives nil.
func addPair(kv KeyValues, text string) (KeyValues, error) {
	if isNull(text) {
		return nil, nil
	}
	if _, err := yamltext.AppendQuote(nil, text); err != nil { // as for the text of a string
		return kv, err
	}
	k, v, err := splitPair(text)
	if err != nil {
		return kv, fmt.Errorf("%w (a pair is KEY=VALUE; several are [A=1, B=2])", err)
	}
	if kv == nil {
		kv = make(KeyValues, 1)
	}
	kv[k] = v
	return kv, nil
}
