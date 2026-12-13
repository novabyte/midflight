// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yamltext

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/novabyte/midflight/internal/yaml/internal/yamltest"
)

// suiteExceptions lists yaml-test-suite cases that cannot pass,
// with the reason.
var suiteExceptions = map[string]string{}

// suiteErrorEventExceptions lists error cases whose expected events (those
// emitted before the error) do not correspond to their input, so that only
// the failure is checked.
var suiteErrorEventExceptions = map[string]string{
	"Y79Y/006": "expected events are those of Y79Y/004",
	"Y79Y/007": "expected events are those of Y79Y/004",
	"Y79Y/008": "expected events are those of Y79Y/004",
	"Y79Y/009": "expected events are those of Y79Y/004",
}

// suiteOptions are the options used to decode the yaml-test-suite.
// Duplicate keys are allowed because some cases have several empty keys,
// which are not distinguished by the suite as it tests parsing only.
var suiteOptions = []Options{ExpandAliases(false), AllowDuplicateKeys(true)}

// appendSuiteEvent appends the event in the format of the yaml-test-suite
// "test.event" files.
func appendSuiteEvent(b []byte, ev *event) []byte {
	props := func(b []byte) []byte {
		if ev.anchor != "" {
			b = append(b, " &"...)
			b = append(b, ev.anchor...)
		}
		if ev.tag != "" {
			b = append(b, " <"...)
			b = append(b, ev.tag...)
			b = append(b, '>')
		}
		return b
	}
	switch ev.typ {
	case evDocStart:
		b = append(b, "+DOC"...)
		if ev.explicit {
			b = append(b, " ---"...)
		}
	case evDocEnd:
		b = append(b, "-DOC"...)
		if ev.explicit {
			b = append(b, " ..."...)
		}
	case evMapStart:
		b = append(b, "+MAP"...)
		if ev.style == StyleFlow {
			b = append(b, " {}"...)
		}
		b = props(b)
	case evSeqStart:
		b = append(b, "+SEQ"...)
		if ev.style == StyleFlow {
			b = append(b, " []"...)
		}
		b = props(b)
	case evMapEnd:
		b = append(b, "-MAP"...)
	case evSeqEnd:
		b = append(b, "-SEQ"...)
	case evAlias:
		b = append(b, "=ALI *"...)
		b = append(b, ev.value...)
	case evScalar:
		b = append(b, "=VAL"...)
		b = props(b)
		b = append(b, ' ')
		switch ev.style {
		case StylePlain:
			b = append(b, ':')
		case StyleSingleQuoted:
			b = append(b, '\'')
		case StyleDoubleQuoted:
			b = append(b, '"')
		case StyleLiteral:
			b = append(b, '|')
		case StyleFolded:
			b = append(b, '>')
		}
		for _, c := range ev.value {
			switch c {
			case '\\':
				b = append(b, `\\`...)
			case '\n':
				b = append(b, `\n`...)
			case '\t':
				b = append(b, `\t`...)
			case '\b':
				b = append(b, `\b`...)
			case '\r':
				b = append(b, `\r`...)
			default:
				b = append(b, c)
			}
		}
	}
	return b
}

// suiteEvents decodes a stream and returns its events in the format of the
// yaml-test-suite, including the events read before any error.
func suiteEvents(d *Decoder) ([]string, error) {
	events := []string{"+STR"}
	for {
		ev, err := d.s.readEvent()
		if err == io.EOF {
			return append(events, "-STR"), nil
		}
		if err != nil {
			return events, err
		}
		events = append(events, string(appendSuiteEvent(nil, ev)))
	}
}

// isPrefix reports whether a is a prefix of b.
func isPrefix(a, b []string) bool {
	if len(a) > len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestSuite checks the events of the Decoder against those of the
// yaml-test-suite, from a byte slice and a one-byte reader, and that invalid
// cases fail.
func TestSuite(t *testing.T) {
	yamltest.RunParallel(t, "yaml-test-suite", nil, func(t *testing.T, c yamltest.Case) {
		if reason, ok := suiteExceptions[c.ID]; ok {
			t.Skip(reason)
		}
		want := strings.Split(strings.TrimSuffix(c.Events, "\n"), "\n")
		readers := []struct {
			name string
			new  func() *Decoder
		}{
			{"bytes", func() *Decoder {
				d := new(Decoder)
				d.reset(c.In, nil, suiteOptions...)
				return d
			}},
			{"reader", func() *Decoder {
				return NewDecoder(iotest.OneByteReader(bytes.NewReader(c.In)), suiteOptions...)
			}},
		}
		for _, rd := range readers {
			got, err := suiteEvents(rd.new())
			switch {
			case c.Error && err == nil:
				t.Errorf("%s: %s: decoding succeeded, want error\ninput:\n%s\ngot:\n%s", rd.name, c.Name, c.In, strings.Join(got, "\n"))
			case c.Error:
				var se *SyntacticError
				if !errors.As(err, &se) {
					t.Errorf("%s: error is %T, want *SyntacticError: %v", rd.name, err, err)
				}
				// Some expected events of error cases omit the flow
				// style of collections.
				norm := func(events []string) []string {
					out := make([]string, len(events))
					for i, e := range events {
						out[i] = strings.Replace(strings.Replace(e, " []", "", 1), " {}", "", 1)
					}
					return out
				}
				_, skip := suiteErrorEventExceptions[c.ID]
				if g, w := norm(got), norm(want); !skip && !isPrefix(g, w) && !isPrefix(w, g) {
					t.Errorf("%s: events before the error do not match:\ngot:\n%s\nwant:\n%s\nerror: %v", rd.name, strings.Join(got, "\n"), strings.Join(want, "\n"), err)
				}
			case err != nil:
				t.Errorf("%s: %s: unexpected error: %v\ninput:\n%s\ngot:\n%s\nwant:\n%s", rd.name, c.Name, err, c.In, strings.Join(got, "\n"), strings.Join(want, "\n"))
			case strings.Join(got, "\n") != strings.Join(want, "\n"):
				t.Errorf("%s: %s: events mismatch\ninput:\n%s\ngot:\n%s\nwant:\n%s", rd.name, c.Name, c.In, strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		}
	})
}

// suiteJSONExceptions lists cases whose in.json cannot be compared with the
// default token stream, with the reason.
var suiteJSONExceptions = map[string]string{}

// tokenValue reads the next value from d as a JSON-like Go value.
func tokenValue(d *Decoder) (any, error) {
	tok, err := d.ReadToken()
	if err != nil {
		return nil, err
	}
	switch tok.Kind() {
	case KindNull:
		return nil, nil
	case KindTrue, KindFalse:
		return tok.Bool(), nil
	case KindNumber:
		return tok.Float()
	case KindString:
		return tok.String(), nil
	case KindBeginSequence:
		s := []any{}
		for d.PeekKind() != KindEndSequence {
			v, err := tokenValue(d)
			if err != nil {
				return nil, err
			}
			s = append(s, v)
		}
		_, err := d.ReadToken()
		return s, err
	case KindBeginMapping:
		m := map[string]any{}
		for d.PeekKind() != KindEndMapping {
			k, err := d.ReadToken()
			if err != nil {
				return nil, err
			}
			if !k.Kind().isScalar() {
				return nil, fmt.Errorf("non-scalar key %v", k.Kind())
			}
			name := k.String()
			v, err := tokenValue(d)
			if err != nil {
				return nil, err
			}
			m[name] = v
		}
		_, err := d.ReadToken()
		return m, err
	}
	return nil, fmt.Errorf("unexpected token %v", tok.Kind())
}

// TestSuiteJSON checks the values decoded from each case of the yaml-test-suite
// against its in.json.
func TestSuiteJSON(t *testing.T) {
	hasJSON := func(c yamltest.Case) bool { return c.JSON != nil && !c.Error }
	yamltest.RunParallel(t, "compared with in.json", hasJSON, func(t *testing.T, c yamltest.Case) {
		if reason, ok := suiteJSONExceptions[c.ID]; ok {
			t.Skip(reason)
		}
		var want []any
		jd := json.NewDecoder(bytes.NewReader(c.JSON))
		for {
			var v any
			if err := jd.Decode(&v); err == io.EOF {
				break
			} else if err != nil {
				t.Fatalf("invalid in.json: %v", err)
			}
			want = append(want, v)
		}
		var got []any
		d := new(Decoder)
		d.reset(c.In, nil)
		for {
			v, err := tokenValue(d)
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("%s: decoding error: %v\ninput:\n%s", c.Name, err, c.In)
			}
			got = append(got, v)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: value mismatch\ninput:\n%s\ngot:  %#v\nwant: %#v", c.Name, c.In, got, want)
		}
	})
}

// TestSuiteCRLF checks that every valid case gives the same events when its
// line breaks are CRLF or CR instead of LF.
func TestSuiteCRLF(t *testing.T) {
	lfOnly := func(c yamltest.Case) bool { return !c.Error && bytes.IndexByte(c.In, '\r') < 0 }
	yamltest.RunParallel(t, "CRLF and CR line breaks", lfOnly, func(t *testing.T, c yamltest.Case) {
		want := strings.Split(strings.TrimSuffix(c.Events, "\n"), "\n")
		for _, br := range []string{"\r\n", "\r"} {
			in := bytes.ReplaceAll(c.In, []byte("\n"), []byte(br))
			d := new(Decoder)
			d.reset(in, nil, suiteOptions...)
			got, err := suiteEvents(d)
			if err != nil || strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("%q line breaks: error %v\ngot:\n%s\nwant:\n%s", br, err, strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		}
	})
}
