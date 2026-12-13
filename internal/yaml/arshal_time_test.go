// Copyright 2026 Chris Molozian, and Midflight Authors.
// SPDX-License-Identifier: Apache-2.0

package yaml

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestDurationZero checks that the integer 0, written exactly so, is a zero
// time.Duration without a numeric format, wherever the Duration is, while
// any other number is still rejected.
func TestDurationZero(t *testing.T) {
	type durations struct {
		Value   time.Duration
		Units   time.Duration `yaml:",format:units"`
		Pointer *time.Duration
		Slice   []time.Duration
		Map     map[string]time.Duration
	}
	for _, zero := range []string{"0", "!!int 0", "&z 0", "!!int '0'", `"0"`} {
		in := fmt.Sprintf("Value: %s\nUnits: %s\nPointer: %s\nSlice: [%s, 1s]\nMap: {a: %s}\n", zero, zero, zero, zero, zero)
		v := durations{Value: time.Minute, Units: time.Minute, Map: map[string]time.Duration{"a": time.Minute}}
		if err := Unmarshal([]byte(in), &v); err != nil {
			t.Errorf("%q: %v", zero, err)
			continue
		}
		if v.Value != 0 || v.Units != 0 || v.Pointer == nil || *v.Pointer != 0 ||
			fmt.Sprint(v.Slice) != "[0s 1s]" || fmt.Sprint(v.Map) != "map[a:0s]" {
			t.Errorf("%q: got %+v (pointer %v)", zero, v, v.Pointer)
		}
	}

	// With a numeric format, 0 was already a number of units.
	var sec struct {
		//lint:ignore ST1011 named after its format, which the input uses as the key
		Sec time.Duration `yaml:",format:sec"`
	}
	if err := Unmarshal([]byte("Sec: 0"), &sec); err != nil || sec.Sec != 0 {
		t.Errorf("format:sec = %v, %v", sec.Sec, err)
	}

	for _, num := range []string{"0.0", "-0", "+0", "00", "0o0", "0x0", "5", "!!float 0", "0e0"} {
		for _, in := range []string{"Value: " + num, "Pointer: " + num, "Slice: [" + num + "]", "Map: {a: " + num + "}"} {
			var v durations
			err := Unmarshal([]byte(in), &v)
			if err == nil {
				t.Errorf("%q: no error, got %+v", in, v)
				continue
			}
			const msg = "into Go time.Duration: want a duration such as 5s, or use format:sec"
			if got := err.Error(); !strings.Contains(got, msg) {
				t.Errorf("%q: error = %s, want one containing %q", in, got, msg)
			}
		}
	}
}

// TestTimeFormatNames checks that every named time.Time format round-trips
// through a struct field, and that an unknown name is rejected.
func TestTimeFormatNames(t *testing.T) {
	ts := time.Date(2021, 7, 8, 9, 10, 11, 123456789, time.UTC)
	for _, name := range []string{"ANSIC", "UnixDate", "RubyDate", "RFC822", "RFC822Z", "RFC850", "RFC1123", "RFC1123Z",
		"RFC3339", "RFC3339Nano", "Kitchen", "Stamp", "StampMilli", "StampMicro", "StampNano", "DateTime", "DateOnly", "TimeOnly",
		"unix", "unixmilli", "unixmicro", "unixnano", "2006-01-02T15", "Jan _2 2006"} {
		var a timeArshaler
		if !a.initFormat(name) {
			t.Errorf("initFormat(%q) = false", name)
			continue
		}
		// Round trip through a struct field with the format.
		typ := reflect.StructOf([]reflect.StructField{{Name: "T", Type: timeTimeType, Tag: reflect.StructTag(`yaml:",format:'` + name + `'"`)}})
		v := reflect.New(typ)
		v.Elem().Field(0).Set(reflect.ValueOf(ts))
		b, err := Marshal(v.Interface())
		if err != nil {
			t.Errorf("%s: Marshal error: %v", name, err)
			continue
		}
		v2 := reflect.New(typ)
		if err := Unmarshal(b, v2.Interface()); err != nil {
			t.Errorf("%s: Unmarshal(%q) error: %v", name, b, err)
			continue
		}
		// Numeric formats keep the full precision as a decimal fraction,
		// while layouts only keep what they can represent.
		want := ts
		if a.unit == 0 && a.layout != "" {
			want, _ = time.Parse(a.layout, ts.Format(a.layout))
		}
		if got := v2.Elem().Field(0).Interface().(time.Time); !got.Equal(want) {
			t.Errorf("%s: round trip of %q = %v, want %v", name, b, got, want)
		}
	}
	var a timeArshaler
	if a.initFormat("Bogus") {
		t.Error("initFormat(Bogus) = true")
	}
}

// TestUnmarshalUnixTimeUTC checks that numeric time formats unmarshal to a
// time in UTC with the full precision.
func TestUnmarshalUnixTimeUTC(t *testing.T) {
	var v structTimes
	in := "Unix: 1709989445.12\nUnixMilli: 1709989445120\nUnixMicro: -1\nUnixNano: 0x10\n"
	if err := Unmarshal([]byte(in), &v); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		got  time.Time
		want time.Time
	}{
		{v.Unix, time.Date(2024, 3, 9, 13, 4, 5, 120000000, time.UTC)},
		{v.UnixMilli, time.Date(2024, 3, 9, 13, 4, 5, 120000000, time.UTC)},
		{v.UnixMicro, time.Date(1969, 12, 31, 23, 59, 59, 999999000, time.UTC)},
		{v.UnixNano, time.Date(1970, 1, 1, 0, 0, 0, 16, time.UTC)},
	} {
		if tt.got != tt.want || tt.got.Location() != time.UTC {
			t.Errorf("got %v (%v), want %v in UTC", tt.got, tt.got.Location(), tt.want)
		}
	}
}
