// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2020 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

package yaml

import (
	"errors"
	"math"
	"math/bits"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/novabyte/midflight/internal/yaml/internal/yamlopts"
	"github.com/novabyte/midflight/internal/yaml/yamltext"
	"unsafe"
)

// errDurationNumber reports a YAML number other than the integer 0
// unmarshaled into a time.Duration whose format expects a string such as
// "5s".
var errDurationNumber = errors.New("want a duration such as 5s, or use format:sec")

var (
	timeDurationType = reflect.TypeFor[time.Duration]()
	timeTimeType     = reflect.TypeFor[time.Time]()
)

func makeTimeArshaler(fncs *arshaler, t reflect.Type) *arshaler {
	// Ideally, time types would implement MarshalerTo and UnmarshalerFrom,
	// but package time cannot depend on yamltext.
	switch t {
	case timeDurationType:
		fncs.nonDefault = true
		fncs.marshal = func(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct) error {
			var m durationArshaler
			if format, ok := fieldFormat(mo); ok && !m.initFormat(format) {
				return newInvalidFormatError(enc, t, mo)
			}
			td, _ := reflect.TypeAssert[time.Duration](va.Value)
			if m.unit == 0 {
				return enc.WriteToken(yamltext.String(td.String()))
			}
			neg, abs := td < 0, uint64(td)
			if neg {
				abs = -abs
			}
			return writeDecimal(enc, t, neg, abs/m.unit, abs%m.unit, m.unit)
		}
		fncs.unmarshal = func(dec *yamltext.Decoder, va addressableValue, uo *yamlopts.Struct) error {
			var u durationArshaler
			if format, ok := fieldFormat(uo); ok && !u.initFormat(format) {
				return newInvalidFormatError(dec, t, uo)
			}
			td, _ := reflect.TypeAssert[*time.Duration](va.Addr())
			tok, err := dec.ReadToken()
			if err != nil {
				return err
			}
			switch k := tok.Kind(); {
			case k == yamltext.KindNull:
				if !isEmptyNode(tok) {
					*td = 0
				}
				return nil
			case k == yamltext.KindString && u.unit == 0:
				s, _ := export.TokenText(tok)
				d, err := time.ParseDuration(s)
				if err != nil {
					// The error keeps its argument, which is borrowed.
					_, err = time.ParseDuration(strings.Clone(s))
					return newUnmarshalErrorAfterWithValue(dec, t, tok, shortenError(err))
				}
				*td = d
				return nil
			case k == yamltext.KindNumber && u.unit != 0:
				neg, whole, frac, err := parseDecimal(tok, u.unit)
				if err != nil {
					return newUnmarshalErrorAfterWithValue(dec, t, tok, err)
				}
				hi, lo := bits.Mul64(whole, u.unit)
				sum, carry := bits.Add64(lo, frac, 0)
				if hi > 0 || carry > 0 || sum > math.MaxInt64+uint64(boolToInt(neg)) {
					return newUnmarshalErrorAfterWithValue(dec, t, tok, strconv.ErrRange)
				}
				d := time.Duration(sum)
				if neg {
					d = -d
				}
				*td = d
				return nil
			case k == yamltext.KindNumber:
				// The integer 0 needs no unit, as for time.ParseDuration,
				// but only written exactly so (not 00, -0, 0x0 or 0.0).
				if s, _ := export.TokenText(tok); s == "0" && tok.IsInt() {
					*td = 0
					return nil
				}
				return newUnmarshalErrorAfterWithValue(dec, t, tok, errDurationNumber)
			default:
				return newUnmarshalErrorAfterWithValue(dec, t, tok, nil)
			}
		}
	case timeTimeType:
		fncs.nonDefault = true
		fncs.marshal = func(enc *yamltext.Encoder, va addressableValue, mo *yamlopts.Struct) error {
			var m timeArshaler
			if format, ok := fieldFormat(mo); ok && !m.initFormat(format) {
				return newInvalidFormatError(enc, t, mo)
			}
			tt, _ := reflect.TypeAssert[time.Time](va.Value)
			if m.unit != 0 {
				sec, nsec := tt.Unix(), uint64(tt.Nanosecond())
				neg := sec < 0
				if neg && nsec > 0 {
					sec++
					nsec = 1e9 - nsec
				}
				abs := uint64(sec)
				if neg {
					abs = -abs
				}
				perSec := 1e9 / m.unit
				hi, lo := bits.Mul64(abs, perSec)
				whole, carry := bits.Add64(lo, nsec/m.unit, 0)
				if hi > 0 || carry > 0 {
					return newMarshalErrorBefore(enc, t, strconv.ErrRange)
				}
				return writeDecimal(enc, t, neg, whole, nsec%m.unit, m.unit)
			}
			bp := scratchPool.get(0)
			defer scratchPool.put(bp)
			b, err := m.appendFormat(*bp, tt)
			*bp = b
			if err != nil {
				return newMarshalErrorBefore(enc, t, err)
			}
			// The Encoder copies the text of a token, so it may borrow b.
			return enc.WriteToken(yamltext.String(unsafe.String(unsafe.SliceData(b), len(b))))
		}
		fncs.unmarshal = func(dec *yamltext.Decoder, va addressableValue, uo *yamlopts.Struct) error {
			var u timeArshaler
			if format, ok := fieldFormat(uo); ok && !u.initFormat(format) {
				return newInvalidFormatError(dec, t, uo)
			}
			tt, _ := reflect.TypeAssert[*time.Time](va.Addr())
			tok, err := dec.ReadToken()
			if err != nil {
				return err
			}
			switch k := tok.Kind(); {
			case k == yamltext.KindNull:
				if !isEmptyNode(tok) {
					*tt = time.Time{}
				}
				return nil
			case k == yamltext.KindString && u.unit == 0:
				s, _ := export.TokenText(tok)
				v, err := u.parse(s)
				if err != nil {
					return newUnmarshalErrorAfterWithValue(dec, t, tok, shortenError(err))
				}
				*tt = v
				return nil
			case k == yamltext.KindNumber && u.unit != 0:
				neg, whole, frac, err := parseDecimal(tok, u.unit)
				if err != nil {
					return newUnmarshalErrorAfterWithValue(dec, t, tok, err)
				}
				perSec := 1e9 / u.unit
				sec, nsec := whole/perSec, (whole%perSec)*u.unit+frac
				if sec > math.MaxInt64 {
					return newUnmarshalErrorAfterWithValue(dec, t, tok, strconv.ErrRange)
				}
				if neg {
					*tt = time.Unix(-int64(sec), -int64(nsec)).UTC()
				} else {
					*tt = time.Unix(int64(sec), int64(nsec)).UTC()
				}
				return nil
			default:
				return newUnmarshalErrorAfterWithValue(dec, t, tok, nil)
			}
		}
	}
	return fncs
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// durationArshaler implements the `format` tag options of time.Duration.
type durationArshaler struct {
	// unit is the number of nanoseconds per unit of a numeric
	// representation, or zero for the string one.
	unit uint64
}

func (a *durationArshaler) initFormat(format string) bool {
	switch format {
	case "units":
		a.unit = 0
	case "sec":
		a.unit = 1e9
	case "milli":
		a.unit = 1e6
	case "micro":
		a.unit = 1e3
	case "nano":
		a.unit = 1
	default:
		return false
	}
	return true
}

// timeArshaler implements the `format` tag options of time.Time.
type timeArshaler struct {
	// unit is the number of nanoseconds per unit of a numeric
	// representation since the Unix epoch, or zero for a string.
	unit uint64
	// layout is the layout of the string representation, or empty for RFC
	// 3339 with optional fractional seconds.
	layout string
}

func (a *timeArshaler) initFormat(format string) bool {
	// Formats that do not start with a letter are custom layouts.
	if c := format[0]; !('a' <= c && c <= 'z') && !('A' <= c && c <= 'Z') {
		a.layout = format
		return true
	}
	switch format {
	case "ANSIC":
		a.layout = time.ANSIC
	case "UnixDate":
		a.layout = time.UnixDate
	case "RubyDate":
		a.layout = time.RubyDate
	case "RFC822":
		a.layout = time.RFC822
	case "RFC822Z":
		a.layout = time.RFC822Z
	case "RFC850":
		a.layout = time.RFC850
	case "RFC1123":
		a.layout = time.RFC1123
	case "RFC1123Z":
		a.layout = time.RFC1123Z
	case "RFC3339":
		a.layout = time.RFC3339
	case "RFC3339Nano":
		a.layout = "" // the default
	case "Kitchen":
		a.layout = time.Kitchen
	case "Stamp":
		a.layout = time.Stamp
	case "StampMilli":
		a.layout = time.StampMilli
	case "StampMicro":
		a.layout = time.StampMicro
	case "StampNano":
		a.layout = time.StampNano
	case "DateTime":
		a.layout = time.DateTime
	case "DateOnly":
		a.layout = time.DateOnly
	case "TimeOnly":
		a.layout = time.TimeOnly
	case "unix":
		a.unit = 1e9
	case "unixmilli":
		a.unit = 1e6
	case "unixmicro":
		a.unit = 1e3
	case "unixnano":
		a.unit = 1
	default:
		// Reject an unknown name that looks like an identifier: it is more
		// likely a typo of a named layout than a custom layout.
		if strings.TrimFunc(format, isLetterOrDigit) == "" {
			return false
		}
		a.layout = format
	}
	return true
}

var errTimeYearRange = errors.New("year outside of range [0,9999]")

func (a *timeArshaler) appendFormat(b []byte, t time.Time) ([]byte, error) {
	switch a.layout {
	case "", time.RFC3339:
		if y := t.Year(); y < 0 || y > 9999 {
			return b, errTimeYearRange
		}
		if a.layout == "" {
			return t.AppendFormat(b, time.RFC3339Nano), nil
		}
	}
	return t.AppendFormat(b, a.layout), nil
}

func (a *timeArshaler) parse(s string) (time.Time, error) {
	if a.layout == "" {
		// RFC 3339 parsing accepts optional fractional seconds.
		return time.Parse(time.RFC3339, s)
	}
	return time.Parse(a.layout, s)
}

// writeDecimal writes the number ±(whole + frac/unit) where unit is a
// power of ten, as an integer if frac is zero and a float otherwise.
func writeDecimal(enc *yamltext.Encoder, t reflect.Type, neg bool, whole, frac, unit uint64) error {
	if frac == 0 {
		if !neg {
			return enc.WriteToken(yamltext.Uint(whole))
		}
		if whole <= 1<<63 {
			return enc.WriteToken(yamltext.Int(int64(-whole)))
		}
		return newMarshalErrorBefore(enc, t, strconv.ErrRange)
	}
	var arr [48]byte
	b := arr[:0]
	if neg {
		b = append(b, '-')
	}
	b = strconv.AppendUint(b, whole, 10)
	b = append(b, '.')
	for u := unit / 10; u > 0; u /= 10 {
		b = append(b, byte('0'+frac/u%10))
	}
	for b[len(b)-1] == '0' {
		b = b[:len(b)-1]
	}
	return enc.WriteValue(yamltext.Value(b))
}

// parseDecimal parses a YAML number as ±(whole + frac/unit), where unit is
// a power of ten. Integers may use any core schema notation, while floats
// must be plain decimals without an exponent. Fractional digits beyond the
// precision of unit are truncated.
func parseDecimal(tok yamltext.Token, unit uint64) (neg bool, whole, frac uint64, err error) {
	if tok.IsInt() {
		if n, err := tok.Int(); err == nil {
			if n < 0 {
				return true, -uint64(n), 0, nil
			}
			return false, uint64(n), 0, nil
		}
		n, err := tok.Uint()
		if err != nil {
			return false, 0, 0, numberError(err)
		}
		return false, n, 0, nil
	}
	s, ok := export.TokenText(tok)
	if !ok {
		s = tok.String()
	}
	switch {
	case strings.HasPrefix(s, "-"):
		neg, s = true, s[1:]
	case strings.HasPrefix(s, "+"):
		s = s[1:]
	}
	wholeStr, fracStr, _ := strings.Cut(s, ".")
	if wholeStr == "" && fracStr == "" || strings.TrimLeft(wholeStr, "0123456789") != "" || strings.TrimLeft(fracStr, "0123456789") != "" {
		return false, 0, 0, strconv.ErrSyntax
	}
	if wholeStr != "" {
		whole, err = strconv.ParseUint(wholeStr, 10, 64)
		if err != nil {
			return false, 0, 0, strconv.ErrRange
		}
	}
	for u := unit / 10; u > 0; u /= 10 {
		if len(fracStr) > 0 {
			frac += uint64(fracStr[0]-'0') * u
			fracStr = fracStr[1:]
		}
	}
	return neg, whole, frac, nil
}
