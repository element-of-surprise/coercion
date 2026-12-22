package isoduration

import (
	"errors"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/go-json-experiment/json"
)

func TestDurationLegacyJSON(t *testing.T) {
	tests := []struct {
		duration time.Duration
		wire     string
	}{
		{0, `"PT0S"`},
		{25*time.Hour + 2*time.Minute, `"PT25H2M"`},
		{1500 * time.Millisecond, `"PT1.5S"`},
		{-time.Nanosecond, `"-PT0.000000001S"`},
		{math.MaxInt64, `"PT2562047H47M16.854775807S"`},
		{math.MinInt64, `"-PT2562047H47M16.854775808S"`},
	}
	for _, tt := range tests {
		data, err := json.Marshal(Duration(tt.duration))
		if err != nil || string(data) != tt.wire {
			t.Errorf("Marshal(%v) = %s, %v; want %s", tt.duration, data, err, tt.wire)
		}
		var got Duration
		err = json.Unmarshal([]byte(tt.wire), &got)
		if err != nil || time.Duration(got) != tt.duration {
			t.Errorf("Unmarshal(%s) = %v, %v; want %v", tt.wire, time.Duration(got), err, tt.duration)
		}
	}
}

func TestDurationLegacyInput(t *testing.T) {
	for _, tt := range []struct {
		wire string
		want time.Duration
	}{
		{`"+pt01h2,5m"`, time.Hour + 150*time.Second},
		{`"PT1.0000000019S"`, time.Second + time.Nanosecond},
		{`"PT0.00000000001H"`, 36 * time.Nanosecond},
		{`null`, 0},
	} {
		got := Duration(time.Minute)
		if err := json.Unmarshal([]byte(tt.wire), &got); err != nil || time.Duration(got) != tt.want {
			t.Errorf("Unmarshal(%s) = %v, %v; want %v", tt.wire, time.Duration(got), err, tt.want)
		}
	}
	for _, tt := range []struct {
		wire string
		err  error
	}{
		{`"P1D"`, strconv.ErrSyntax},
		{`"PT1.5M1S"`, strconv.ErrSyntax},
		{`"PT1S1M"`, strconv.ErrSyntax},
		{`"PT.2S"`, strconv.ErrSyntax},
		{`"PT2562047H47M16.854775808S"`, strconv.ErrRange},
		{`"-PT2562047H47M16.854775809S"`, strconv.ErrRange},
	} {
		got := Duration(time.Hour)
		if err := json.Unmarshal([]byte(tt.wire), &got); !errors.Is(err, tt.err) || got != Duration(time.Hour) {
			t.Errorf("Unmarshal(%s) = %v, %v; want unchanged value and %v", tt.wire, time.Duration(got), err, tt.err)
		}
	}
}
