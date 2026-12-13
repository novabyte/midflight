// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yaml

import (
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/novabyte/midflight/internal/yaml/yamltext"
)

// TestErrorLayout checks the messages of syntactic and semantic errors
// from Marshal and Unmarshal: position first, pointer last.
func TestErrorLayout(t *testing.T) {
	type port struct{ Port int }
	type server struct{ Server port }
	tests := []struct {
		name string
		err  func() error
		want string
	}{{
		name: "SyntaxWithLine",
		err:  func() error { return Unmarshal([]byte("a: [1\n"), new(any)) },
		want: `yaml: line 2, column 1: unexpected end of input in flow collection (at "/a/1")`,
	}, {
		name: "SemanticWithPointer",
		err:  func() error { return Unmarshal([]byte("Server:\n  Port: eighty\n"), new(server)) },
		want: `yaml: line 2, column 9: cannot unmarshal YAML string "eighty" into Go int (at "/Server/Port")`,
	}, {
		name: "SemanticWithoutPointer",
		err:  func() error { return Unmarshal([]byte("eighty"), new(int)) },
		want: `yaml: line 1, column 1: cannot unmarshal YAML string "eighty" into Go int`,
	}, {
		name: "MarshalNoPosition",
		err:  func() error { _, err := Marshal(make(chan int)); return err },
		want: `yaml: cannot marshal from Go chan int`,
	}, {
		name: "MarshalOffset",
		err:  func() error { _, err := Marshal(map[string]any{"a": make(chan int)}); return err },
		want: `yaml: offset 2: cannot marshal from Go chan int (at "/a")`,
	}, {
		name: "MarshalWrappedSyntax",
		err:  func() error { _, err := Marshal(map[string]any{"a": "\xff"}); return err },
		want: `yaml: offset 2: cannot marshal from Go string: invalid UTF-8 within string (at "/a")`,
	}, {
		name: "UnknownKey",
		err: func() error {
			return Unmarshal([]byte("Server:\n  Port: 1\n  Host: x\n"), new(server), RejectUnknownKeys(true))
		},
		want: `yaml: line 3, column 3: cannot unmarshal YAML string into Go yaml.port: unknown mapping key "Host" (at "/Server/Host")`,
	}, {
		name: "AmbiguousKey",
		err: func() error {
			var v struct {
				FooBar  int `yaml:",nocase"`
				Foo_Bar int `yaml:",nocase"`
			}
			return Unmarshal([]byte("a: 1\nfoobar: 2\n"), &v)
		},
		want: `yaml: line 2, column 1: cannot unmarshal YAML string into Go struct { FooBar int "yaml:\",nocase\""; Foo_Bar int "yaml:\",nocase\"" }: ambiguous mapping key "foobar" (at "/foobar")`,
	}, {
		name: "DurationHint",
		err: func() error {
			var v struct{ Timeout time.Duration }
			return Unmarshal([]byte("Timeout: 30\n"), &v)
		},
		want: `yaml: line 1, column 10: cannot unmarshal YAML number 30 into Go time.Duration: want a duration such as 5s, or use format:sec (at "/Timeout")`,
	}, {
		name: "DurationHintUnits",
		err: func() error {
			var v struct {
				Timeout time.Duration `yaml:",format:units"`
			}
			return Unmarshal([]byte("Timeout: 1.5\n"), &v)
		},
		want: `yaml: line 1, column 10: cannot unmarshal YAML number 1.5 into Go time.Duration: want a duration such as 5s, or use format:sec (at "/Timeout")`,
	}, {
		name: "NotInteger",
		err:  func() error { return Unmarshal([]byte("Server: {Port: 1.5}"), new(server)) },
		want: `yaml: line 1, column 16: cannot unmarshal YAML number 1.5 into Go int: number is not an integer (at "/Server/Port")`,
	}, {
		name: "OutOfRange",
		err:  func() error { return Unmarshal([]byte("- -1\n"), new([]uint)) },
		want: `yaml: line 1, column 3: cannot unmarshal YAML number -1 into Go uint: value out of range (at "/0")`,
	}, {
		name: "UnexpectedEOFInValue",
		err:  func() error { return Unmarshal([]byte("a: \"abc"), new(map[string]string)) },
		want: `yaml: line 1, column 8: unexpected end of input in double-quoted scalar (at "/a")`,
	}, {
		name: "ByteLimit",
		err:  func() error { return Unmarshal([]byte("a: 12345678\n"), new(any), yamltext.WithByteLimit(5)) },
		want: `yaml: line 1, column 6: input exceeds the configured byte limit`,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := fmt.Sprint(tt.err()); got != tt.want {
				t.Errorf("error:\ngot  %s\nwant %s", got, tt.want)
			}
		})
	}
}

// TestSemanticErrorLayout checks the message of SemanticError for each
// combination of its fields, including a wrapped SyntacticError and a long
// pointer.
func TestSemanticErrorLayout(t *testing.T) {
	syn := func(off int64, line, col int, ptr yamltext.Pointer) *yamltext.SyntacticError {
		return &yamltext.SyntacticError{ByteOffset: off, Line: line, Column: col, YAMLPointer: ptr, Err: errors.New("bad syntax")}
	}
	intType := reflect.TypeFor[int]()
	long := yamltext.Pointer(strings.Repeat("/abcdefghij", 20))
	tests := []struct {
		name string
		err  *SemanticError
		want string
	}{{
		name: "Empty",
		err:  &SemanticError{},
		want: `yaml: cannot handle`,
	}, {
		name: "Unmarshal",
		err:  &SemanticError{action: "unmarshal", GoType: intType, YAMLKind: yamltext.KindTrue, Line: 2, Column: 3, ByteOffset: 9, YAMLPointer: "/a"},
		want: `yaml: line 2, column 3: cannot unmarshal YAML boolean into Go int (at "/a")`,
	}, {
		name: "OffsetOnly",
		err:  &SemanticError{action: "marshal", GoType: intType, ByteOffset: 9, Err: errors.New("oops")},
		want: `yaml: offset 9: cannot marshal from Go int: oops`,
	}, {
		name: "PointerOnly",
		err:  &SemanticError{action: "marshal", GoType: intType, YAMLPointer: "/a/0", Err: errors.New("oops")},
		want: `yaml: cannot marshal from Go int: oops (at "/a/0")`,
	}, {
		name: "Value",
		err:  &SemanticError{action: "unmarshal", GoType: intType, YAMLKind: yamltext.KindString, YAMLValue: yamltext.Value(`"x y"`), Line: 1, Column: 1},
		want: `yaml: line 1, column 1: cannot unmarshal YAML string "x y" into Go int`,
	}, {
		name: "LongValue",
		err:  &SemanticError{action: "unmarshal", GoType: intType, YAMLKind: yamltext.KindString, YAMLValue: yamltext.Value(`"` + strings.Repeat("x", 98) + `"`), Line: 1, Column: 1},
		want: `yaml: line 1, column 1: cannot unmarshal YAML string into Go int`,
	}, {
		name: "LongPointer",
		err:  &SemanticError{action: "unmarshal", GoType: intType, Line: 1, Column: 1, YAMLPointer: long},
		want: `yaml: line 1, column 1: cannot unmarshal into Go int (at "/abcdefghij/abcdefghij/abcdefghij/abcdefghij/…/abcdefghij/abcdefghij/abcdefghij/abcdefghij")`,
	}, {
		name: "WrappedSyntaxWithLine",
		err:  &SemanticError{action: "unmarshal", GoType: intType, Line: 1, Column: 1, YAMLPointer: "/a", Err: syn(20, 3, 4, "/a/b")},
		want: `yaml: line 3, column 4: cannot unmarshal into Go int: bad syntax (at "/a/b")`,
	}, {
		name: "WrappedSyntaxWithoutLine",
		err:  &SemanticError{action: "unmarshal", GoType: intType, Line: 1, Column: 1, YAMLPointer: "/a", Err: syn(20, 0, 0, "/a/b")},
		want: `yaml: line 1, column 1: cannot unmarshal into Go int: bad syntax (at "/a/b")`,
	}, {
		name: "WrappedSyntaxOffsets",
		err:  &SemanticError{action: "marshal", GoType: intType, ByteOffset: 5, YAMLPointer: "/a", Err: syn(7, 0, 0, "/a")},
		want: `yaml: offset 7: cannot marshal from Go int: bad syntax (at "/a")`,
	}, {
		name: "WrappedSyntaxNoOffset",
		err:  &SemanticError{action: "marshal", GoType: intType, ByteOffset: 5, YAMLPointer: "/a", Err: syn(0, 0, 0, "")},
		want: `yaml: offset 5: cannot marshal from Go int: bad syntax (at "/a")`,
	}, {
		name: "WrappedSyntaxUnrelatedPointer",
		err:  &SemanticError{action: "unmarshal", GoType: intType, Line: 1, Column: 1, YAMLPointer: "/a", Err: syn(0, 0, 0, "/x")},
		want: `yaml: line 1, column 1: cannot unmarshal into Go int: bad syntax (at "/a")`,
	}, {
		name: "WrappedSyntaxNilErr",
		err:  &SemanticError{action: "unmarshal", GoType: intType, Err: &yamltext.SyntacticError{Line: 2, Column: 1}},
		want: `yaml: line 2, column 1: cannot unmarshal into Go int: syntax error`,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.err.Error(); got != tt.want {
				t.Errorf("Error():\ngot  %s\nwant %s", got, tt.want)
			}
		})
	}
}

// TestSemanticErrorValue checks which values YAMLValue records and how it
// writes them, and that marshal errors have none.
func TestSemanticErrorValue(t *testing.T) {
	type cfg struct {
		Port int
		Name string
		On   bool
		Data []byte
		Rate float32
		Text testText
		Any  any
	}
	long := strings.Repeat("x", 120)
	tests := []struct {
		in        string
		value     string // the expected YAMLValue; "" if unset
		printed   bool
		wantInErr string
	}{
		{in: "Port: eighty", value: `"eighty"`, printed: true},
		{in: "Port: 'eighty'", value: `"eighty"`, printed: true},
		{in: "Port: !!str 80", value: `"80"`, printed: true},
		{in: "Port: ! 80", value: `"80"`, printed: true},
		{in: "Port: !custom eighty", value: `!custom "eighty"`, printed: true},
		{in: "Port: &a eighty", value: `"eighty"`, printed: true},
		{in: "Port: |\n  two\n  lines\n", value: `"two\nlines\n"`, printed: true},
		{in: "Port: 1.5", value: `1.5`, printed: true},
		{in: "Port: 0x1p3", value: `"0x1p3"`, printed: true},
		{in: "Port: !!float 2", value: `!!float 2`, printed: true},
		{in: "Port: 99999999999999999999", value: `99999999999999999999`, printed: true},
		{in: "Port: " + long, value: `"` + long + `"`, printed: false},
		{in: "Name: 0o17", value: `0o17`, printed: true},
		{in: "Name: true"},
		{in: "Port: [1]"},
		{in: "Port: {a: 1}"},
		{in: "On: yes", value: `"yes"`, printed: true},
		{in: "Data: '%%%'", value: `"%%%"`, printed: true},
		{in: "Rate: 1e100", value: `1e100`, printed: true},
		{in: "Text: 5", value: `5`, printed: true},
		{in: "Text: bad", value: `"bad"`, printed: true},
		{in: "Any: !!binary '%%%'", value: `!!binary "%%%"`, printed: true},
		{in: "Unknown: 1", wantInErr: "unknown mapping key"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			err := Unmarshal([]byte(tt.in), new(cfg), RejectUnknownKeys(true))
			serr, ok := errors.AsType[*SemanticError](err)
			if !ok {
				t.Fatalf("error = %v, want a *SemanticError", err)
			}
			if string(serr.YAMLValue) != tt.value {
				t.Errorf("YAMLValue = %q, want %q", serr.YAMLValue, tt.value)
			}
			if tt.value != "" && !serr.YAMLValue.IsValid() {
				t.Errorf("YAMLValue %q is not a valid value", serr.YAMLValue)
			}
			if printed := tt.value != "" && strings.Contains(err.Error(), " "+tt.value+" into Go "); printed != tt.printed {
				t.Errorf("error = %v, printed value = %v, want %v", err, printed, tt.printed)
			}
			if !strings.Contains(err.Error(), tt.wantInErr) {
				t.Errorf("error = %v, want it to contain %q", err, tt.wantInErr)
			}
		})
	}

	// Marshal errors never have a value.
	_, err := Marshal(struct{ A string }{"\xff"})
	if serr, ok := errors.AsType[*SemanticError](err); !ok || serr.YAMLValue != nil {
		t.Errorf("Marshal error = %#v, want a *SemanticError without YAMLValue", err)
	}
}

// testText is a TextUnmarshaler that accepts only "ok".
type testText struct{}

func (*testText) UnmarshalText(b []byte) error {
	if string(b) != "ok" {
		return errors.New("not ok")
	}
	return nil
}

// TestUnexpectedEOF checks that input ending inside a construct is a
// SyntacticError matching io.ErrUnexpectedEOF, with a line, through every
// entry point, and that other syntax errors do not match it.
func TestUnexpectedEOF(t *testing.T) {
	inputs := []string{
		`a: "abc`,
		`a: 'abc`,
		"a: \"abc\n  def",
		`a: "abc\`,
		`[1, 2`,
		`{a: 1`,
		"- [a,\n  b",
	}
	for _, in := range inputs {
		check := func(name string, err error) {
			t.Helper()
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Errorf("%s(%q) error = %v, want io.ErrUnexpectedEOF", name, in, err)
			}
			if _, ok := errors.AsType[*yamltext.SyntacticError](err); !ok {
				t.Errorf("%s(%q) error = %v, want a *yamltext.SyntacticError", name, in, err)
			}
			if line, _, _, ok := Position(err); !ok || line == 0 {
				t.Errorf("%s(%q): Position(%v) = %d, %v, want a line", name, in, err, line, ok)
			}
		}
		check("Unmarshal", Unmarshal([]byte(in), new(any)))
		check("UnmarshalRead", UnmarshalRead(strings.NewReader(in), new(any)))
		check("UnmarshalRead/OneByte", UnmarshalRead(iotest.OneByteReader(strings.NewReader(in)), new(any)))
		check("UnmarshalDecode", UnmarshalDecode(yamltext.NewDecoder(strings.NewReader(in)), new(any)))
		if strings.HasPrefix(in, "a: ") {
			var v struct{ A string }
			check("Unmarshal/struct", Unmarshal([]byte(strings.Replace(in, "a", "A", 1)), &v))
		}
		for _, err := range Documents[any](yamltext.NewDecoder(strings.NewReader(in))) {
			check("Documents", err)
		}
	}

	// Other syntax errors do not match io.ErrUnexpectedEOF.
	if err := Unmarshal([]byte("a: b: c"), new(any)); err == nil || errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("Unmarshal error = %v, want an error other than io.ErrUnexpectedEOF", err)
	}
}

// TestLimitErrors checks that the depth, byte and alias limits are errors
// matching their sentinels when unmarshaling, and the depth and byte limits
// when marshaling.
func TestLimitErrors(t *testing.T) {
	billion := "a: &a [x, x, x, x, x, x, x, x, x, x]\n"
	for i, prev := 'b', 'a'; i <= 'j'; i, prev = i+1, i {
		billion += fmt.Sprintf("%c: &%c [*%c, *%c, *%c, *%c, *%c, *%c, *%c, *%c, *%c, *%c]\n", i, i, prev, prev, prev, prev, prev, prev, prev, prev, prev, prev)
	}
	tests := []struct {
		name string
		in   string
		opts []Options
		is   error
	}{
		{"Depth", "[[[1]]]", []Options{yamltext.WithDepthLimit(2)}, yamltext.ErrDepthLimit},
		{"DepthBlock", "a:\n  b:\n    c: 1\n", []Options{yamltext.WithDepthLimit(2)}, yamltext.ErrDepthLimit},
		{"Bytes", "a: " + strings.Repeat("x", 100) + "\n", []Options{yamltext.WithByteLimit(50)}, yamltext.ErrByteLimit},
		{"Alias", billion, nil, yamltext.ErrAliasLimit},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for name, err := range map[string]error{
				"Unmarshal":     Unmarshal([]byte(tt.in), new(any), tt.opts...),
				"UnmarshalRead": UnmarshalRead(iotest.HalfReader(strings.NewReader(tt.in)), new(any), tt.opts...),
			} {
				if !errors.Is(err, tt.is) {
					t.Errorf("%s error = %v, want %v", name, err, tt.is)
				}
			}
		})
	}

	nested := []any{[]any{[]any{1}}}
	if _, err := Marshal(nested, yamltext.WithDepthLimit(2)); !errors.Is(err, yamltext.ErrDepthLimit) {
		t.Errorf("Marshal error = %v, want %v", err, yamltext.ErrDepthLimit)
	}
	if err := MarshalWrite(io.Discard, nested, yamltext.WithDepthLimit(2)); !errors.Is(err, yamltext.ErrDepthLimit) {
		t.Errorf("MarshalWrite error = %v, want %v", err, yamltext.ErrDepthLimit)
	}
	if _, err := Marshal(strings.Repeat("x", 100), yamltext.WithByteLimit(50)); !errors.Is(err, yamltext.ErrByteLimit) {
		t.Errorf("Marshal error = %v, want %v", err, yamltext.ErrByteLimit)
	}
}

// TestPosition checks the line, column and pointer that Position returns
// for semantic, syntactic, wrapped and other errors.
func TestPosition(t *testing.T) {
	semantic := Unmarshal([]byte("a:\n  b: x\n"), new(map[string]map[string]int))
	syntactic := Unmarshal([]byte("a: [1\n"), new(any))
	_, marshal := Marshal(map[string]any{"a": make(chan int)})
	wrappedSyntax := &SemanticError{action: "unmarshal", Line: 1, Column: 1, YAMLPointer: "/a",
		Err: &yamltext.SyntacticError{Line: 4, Column: 2, YAMLPointer: "/a/b", Err: errors.New("bad")}}
	indirectSyntax := &SemanticError{action: "unmarshal", YAMLPointer: "/a",
		Err: fmt.Errorf("context: %w", &yamltext.SyntacticError{Line: 4, Column: 2, YAMLPointer: "/x", Err: errors.New("bad")})}

	tests := []struct {
		name         string
		err          error
		line, column int
		ptr          yamltext.Pointer
		ok           bool
	}{
		{"Semantic", semantic, 2, 6, "/a/b", true},
		{"SemanticWrapped", fmt.Errorf("loading config: %w", semantic), 2, 6, "/a/b", true},
		{"Syntactic", syntactic, 2, 1, "/a/1", true},
		{"SyntacticWrapped", fmt.Errorf("loading config: %w", syntactic), 2, 1, "/a/1", true},
		{"Marshal", marshal, 0, 0, "/a", true},
		{"WrappedSyntax", wrappedSyntax, 4, 2, "/a/b", true},
		{"IndirectSyntax", indirectSyntax, 4, 2, "/a", true},
		{"Joined", errors.Join(io.EOF, semantic), 2, 6, "/a/b", true},
		{"Other", io.ErrUnexpectedEOF, 0, 0, "", false},
		{"Nil", nil, 0, 0, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			line, column, ptr, ok := Position(tt.err)
			if line != tt.line || column != tt.column || ptr != tt.ptr || ok != tt.ok {
				t.Errorf("Position(%v) = %d, %d, %q, %v, want %d, %d, %q, %v",
					tt.err, line, column, ptr, ok, tt.line, tt.column, tt.ptr, tt.ok)
			}
		})
	}
}

// TestErrorInCopy checks that a syntax error reported for the standalone
// copy of a value given to an UnmarshalFunc is relocated to the value.
func TestErrorInCopy(t *testing.T) {
	type inner struct{ X int }
	fn := UnmarshalFunc(func(b []byte, v *inner) error {
		return Unmarshal(b, v, yamltext.WithDepthLimit(1))
	})
	var v struct{ A []inner }
	err := Unmarshal([]byte("A:\n  - X: 1\n  - {X: [1]}\n"), &v, WithUnmarshalers(fn))
	if !errors.Is(err, yamltext.ErrDepthLimit) {
		t.Fatalf("error = %v, want %v", err, yamltext.ErrDepthLimit)
	}
	want := `yaml: line 3, column 5: cannot unmarshal into Go *yaml.inner: exceeded max depth (at "/A/1/X")`
	if err.Error() != want {
		t.Errorf("error:\ngot  %v\nwant %v", err, want)
	}
	if line, col, ptr, _ := Position(err); line != 3 || col != 5 || ptr != "/A/1/X" {
		t.Errorf("Position = %d, %d, %q", line, col, ptr)
	}
}

// TestErrorOwnsText checks that an error does not keep text borrowed from
// the input, which Unmarshal does not copy and the caller may reuse.
func TestErrorOwnsText(t *testing.T) {
	in := []byte("X: 1 hour\n")
	var v struct{ X time.Duration }
	err := Unmarshal(in, &v)
	for i := range in {
		in[i] = 'z'
	}
	want := `yaml: line 1, column 4: cannot unmarshal YAML string "1 hour" into Go time.Duration: time: unknown unit " hour" in duration "1 hour" (at "/X")`
	if err == nil || err.Error() != want {
		t.Errorf("error:\ngot  %v\nwant %v", err, want)
	}
}

// TestErrorTextBounded checks that errors quoting long input text stay
// short: keys, values, alias names and the messages of errors from package
// time are quoted with their middle elided.
func TestErrorTextBounded(t *testing.T) {
	long := strings.Repeat("x", 1<<20)
	type config struct {
		Name    string
		Timeout time.Duration
		Start   time.Time
		FooBar  int `yaml:",nocase"`
		Foo_Bar int `yaml:",nocase"`
	}
	tests := []struct {
		name string
		in   string
		out  any
		opts []Options
		want string // a part of the message
	}{
		{"UnknownKey", "Name: a\n? " + long + "\n: 1\n", new(config), []Options{RejectUnknownKeys(true)}, `unknown mapping key "xxx`},
		{"UnknownKeyRTL", "Name: a\n? \"\\u202e" + long + "\"\n: 1\n", new(config), []Options{RejectUnknownKeys(true)}, `unknown mapping key "\u202exxx`},
		{"AmbiguousKey", "? foo" + strings.Repeat("_", 1<<20) + "bar\n: 1\n", new(config), nil, `ambiguous mapping key "foo___`},
		{"DuplicateKeyAny", "? " + long + "\n: 1\n? " + long + "\n: 2\n", new(any), nil, `duplicate mapping key "xxx`},
		{"DuplicateKeyMap", "? " + long + "\n: 1\n? " + long + "\n: 2\n", new(map[string]int), nil, `duplicate mapping key "xxx`},
		{"DuplicateKeyStruct", "? " + long + "\n: 1\n? " + long + "\n: 2\n", new(config), nil, `duplicate mapping key "xxx`},
		{"InvalidInt", "a: !!int " + long + "\n", new(any), nil, `invalid int value "xxx`},
		{"UndefinedAlias", "a: *" + long + "\n", new(any), nil, `undefined alias "xxx`},
		{"Duration", "Timeout: " + long + "\n", new(config), nil, `time: invalid duration "xxx`},
		{"DurationUnit", "Timeout: 1" + long + "\n", new(config), nil, `time: unknown unit "xxx`},
		{"Time", "Start: 2024-01-01T00:00:00Z" + long + "\n", new(config), nil, `parsing time "2024-01-01T00:00:00Zxxx`},
	}
	for _, tt := range tests {
		for name, unmarshal := range map[string]func() error{
			"Unmarshal":     func() error { return Unmarshal([]byte(tt.in), tt.out, tt.opts...) },
			"UnmarshalRead": func() error { return UnmarshalRead(strings.NewReader(tt.in), tt.out, tt.opts...) },
		} {
			err := unmarshal()
			if err == nil {
				t.Errorf("%s %s: no error", tt.name, name)
				continue
			}
			// About 300 bytes: the quoted text and the pointer, of about
			// 100 bytes each, and the rest of the message.
			if msg := err.Error(); len(msg) > 320 || !strings.Contains(msg, tt.want) || strings.ContainsRune(msg, '\u202e') {
				t.Errorf("%s %s: error message of %d bytes, want at most 320 containing %s:\n%.400s", tt.name, name, len(msg), tt.want, msg)
			}
		}
	}

	// The errors of package time still match their type.
	var v config
	err := Unmarshal([]byte("Start: "+long+"\n"), &v)
	if _, ok := errors.AsType[*time.ParseError](err); !ok || len(err.Error()) > 300 {
		t.Errorf("error = %.400v, want a short message wrapping a *time.ParseError", err)
	}
}

// TestSemanticErrorWithoutCause checks that a SemanticError of a kind
// mismatch has no underlying error, unwraps to nil, and has a message with
// no cause. TestErrorLayout checks the message of a marshal error without a
// cause (MarshalNoPosition).
func TestSemanticErrorWithoutCause(t *testing.T) {
	var serr *SemanticError
	err := Unmarshal([]byte("x"), new(int))
	if !errors.As(err, &serr) || serr.Err != nil || errors.Unwrap(err) != nil {
		t.Errorf("unexpected error: %#v", err)
	}
	if err.Error() != `yaml: line 1, column 1: cannot unmarshal YAML string "x" into Go int` {
		t.Errorf("Error() = %q", err.Error())
	}
}

// TestSemanticErrorMessage checks the message and fields of a SemanticError
// for a kind mismatch and for an unknown key.
func TestSemanticErrorMessage(t *testing.T) {
	var v struct {
		A struct {
			B int
		}
	}
	err := Unmarshal([]byte("A:\n  B: text\n"), &v)
	want := `yaml: line 2, column 6: cannot unmarshal YAML string "text" into Go int (at "/A/B")`
	if err == nil || err.Error() != want {
		t.Errorf("error = %v\nwant    %v", err, want)
	}
	var serr *SemanticError
	if !errors.As(err, &serr) {
		t.Fatalf("error %T is not a *SemanticError", err)
	}
	if serr.Line != 2 || serr.Column != 6 || serr.YAMLKind != yamltext.KindString || serr.GoType != reflect.TypeFor[int]() {
		t.Errorf("unexpected fields: %+v", serr)
	}

	err = Unmarshal([]byte("a: 1\nb: 2\n"), &struct {
		A int `yaml:"a"`
	}{}, RejectUnknownKeys(true))
	want = `yaml: line 2, column 1: cannot unmarshal YAML string into Go struct { A int "yaml:\"a\"" }: unknown mapping key "b" (at "/b")`
	if err == nil || err.Error() != want {
		t.Errorf("error = %v\nwant    %v", err, want)
	}
}

// TestWrapErrUnsupported checks that errors.ErrUnsupported, wrapped or not,
// is replaced by an error that does not match it, and other errors are kept.
func TestWrapErrUnsupported(t *testing.T) {
	if err := wrapErrUnsupported(errNotInteger, "M method"); err != errNotInteger {
		t.Errorf("wrapErrUnsupported(other) = %v", err)
	}
	for _, in := range []error{errors.ErrUnsupported, fmt.Errorf("x: %w", errors.ErrUnsupported)} {
		err := wrapErrUnsupported(in, "M method")
		if errors.Is(err, errors.ErrUnsupported) || err.Error() != "M method may not return errors.ErrUnsupported" {
			t.Errorf("wrapErrUnsupported(%v) = %v", in, err)
		}
	}
}
