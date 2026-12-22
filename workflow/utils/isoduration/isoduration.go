// Package isoduration encodes time.Duration as ISO 8601 text using hours, minutes, and seconds.
package isoduration

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Duration is a time.Duration that encodes as an ISO 8601 string such as "PT1H30M".
// It preserves the wire format of the former json:",format:iso8601" tag.
type Duration time.Duration

// MarshalText encodes d using hours, minutes, and seconds, omitting zero components unless d is zero.
func (d Duration) MarshalText() ([]byte, error) {
	var out []byte
	n := uint64(d)
	if d < 0 {
		out = append(out, '-')
		n = -n
	}
	out = append(out, "PT"...)
	hours, rest := n/uint64(time.Hour), n%uint64(time.Hour)
	minutes, rest := rest/uint64(time.Minute), rest%uint64(time.Minute)
	seconds, frac := rest/uint64(time.Second), rest%uint64(time.Second)
	if hours != 0 {
		out = append(strconv.AppendUint(out, hours, 10), 'H')
	}
	if minutes != 0 {
		out = append(strconv.AppendUint(out, minutes, 10), 'M')
	}
	if seconds != 0 || frac != 0 || n == 0 {
		out = strconv.AppendUint(out, seconds, 10)
		if frac != 0 {
			out = bytes.TrimRight(fmt.Appendf(out, ".%09d", frac), "0")
		}
		out = append(out, 'S')
	}
	return out, nil
}

// UnmarshalText decodes a signed ISO 8601 duration. Calendar units (days and larger) are not supported.
func (d *Duration) UnmarshalText(text []byte) error {
	n, err := parse(string(text))
	if err != nil {
		return fmt.Errorf("invalid ISO 8601 duration %q: %w", text, err)
	}
	*d = n
	return nil
}

func parse(s string) (Duration, error) {
	neg := strings.HasPrefix(s, "-")
	limit := uint64(math.MaxInt64)
	if neg || strings.HasPrefix(s, "+") {
		s = s[1:]
		if neg {
			limit++
		}
	}
	if len(s) < 3 || (s[0] != 'P' && s[0] != 'p') || (s[1] != 'T' && s[1] != 't') {
		return 0, strconv.ErrSyntax
	}
	s = s[2:]
	var total uint64
	for _, unit := range [...]struct {
		suffix string
		nanos  uint64
	}{
		{"Hh", uint64(time.Hour)},
		{"Mm", uint64(time.Minute)},
		{"Ss", uint64(time.Second)},
	} {
		i := strings.IndexAny(s, unit.suffix)
		if i < 0 {
			continue
		}
		part := s[:i]
		s = s[i+1:]
		j := strings.IndexAny(part, ".,")
		var fraction uint64
		if j >= 0 {
			if len(s) != 0 {
				return 0, strconv.ErrSyntax
			}
			var err error
			fraction, err = parseFraction(part[j+1:], unit.nanos)
			if err != nil {
				return 0, err
			}
			part = part[:j]
		}
		whole, err := strconv.ParseUint(part, 10, 64)
		if errors.Is(err, strconv.ErrRange) {
			return 0, strconv.ErrRange
		}
		if err != nil {
			return 0, strconv.ErrSyntax
		}
		if whole > (limit-total)/unit.nanos {
			return 0, strconv.ErrRange
		}
		total += whole * unit.nanos
		if fraction > limit-total {
			return 0, strconv.ErrRange
		}
		total += fraction
	}
	if len(s) != 0 {
		return 0, strconv.ErrSyntax
	}
	if neg {
		return -Duration(total), nil
	}
	return Duration(total), nil
}

func parseFraction(s string, unit uint64) (uint64, error) {
	if len(s) == 0 || strings.Trim(s, "0123456789") != "" {
		return 0, strconv.ErrSyntax
	}
	// Match the old parser: truncate fractional seconds to nanoseconds, but round fractional minutes and hours.
	if unit == uint64(time.Second) {
		var n uint64
		for i := range 9 {
			n *= 10
			if i < len(s) {
				n += uint64(s[i] - '0')
			}
		}
		return n, nil
	}
	f, err := strconv.ParseFloat("0."+s, 64)
	return uint64(math.Round(f * float64(unit))), err
}
