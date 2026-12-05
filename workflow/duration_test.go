package workflow

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

func TestDurationMarshalsAsAString(t *testing.T) {
	for _, tc := range []struct {
		d    Duration
		want string
	}{
		{Duration(45 * time.Minute), `"45m0s"`},
		{Duration(24 * time.Hour), `"24h0m0s"`},
		{Duration(1500 * time.Millisecond), `"1.5s"`},
		{Duration(time.Nanosecond), `"1ns"`},
	} {
		got, err := json.Marshal(tc.d)
		if err != nil {
			t.Fatalf("Marshal(%d): %v", tc.d, err)
		}
		if string(got) != tc.want {
			t.Errorf("Marshal(%d) = %s, want %s", tc.d, got, tc.want)
		}
	}
}

func TestDurationUnmarshalAcceptsGoSyntax(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want time.Duration
	}{
		{`"45m"`, 45 * time.Minute},
		{`"10m"`, 10 * time.Minute},
		{`"24h"`, 24 * time.Hour},
		{`"1h30m"`, 90 * time.Minute},
		{`"1.5s"`, 1500 * time.Millisecond},
		{`"90s"`, 90 * time.Second},
		{`"1ns"`, time.Nanosecond},
		{`"45m0s"`, 45 * time.Minute},
	} {
		var d Duration
		if err := json.Unmarshal([]byte(tc.in), &d); err != nil {
			t.Errorf("Unmarshal(%s): %v", tc.in, err)
			continue
		}
		if time.Duration(d) != tc.want {
			t.Errorf("Unmarshal(%s) = %v, want %v", tc.in, time.Duration(d), tc.want)
		}
	}
}

func TestDurationUnmarshalRejects(t *testing.T) {
	for _, in := range []string{
		`"0s"`, `"0"`, `"-5m"`, // not greater than zero
		`"abc"`, `""`, `"45"`, `"1 h"`, // not Go duration syntax
		`45`, `true`, `[]`, `{}`, `1.5`, // not a string
	} {
		d := Duration(7)
		err := json.Unmarshal([]byte(in), &d)
		if err == nil {
			t.Errorf("Unmarshal(%s) = %v, want an error", in, time.Duration(d))
			continue
		}
		if !strings.Contains(err.Error(), "workflow:") {
			t.Errorf("Unmarshal(%s) error %q does not name the package", in, err)
		}
		if d != 7 {
			t.Errorf("Unmarshal(%s) changed the value to %v on error", in, time.Duration(d))
		}
	}
}

func TestDurationNullLeavesTheValueAlone(t *testing.T) {
	d := Duration(time.Minute)
	if err := json.Unmarshal([]byte(`null`), &d); err != nil {
		t.Fatalf("Unmarshal(null): %v", err)
	}
	if d != Duration(time.Minute) {
		t.Errorf("null changed the value to %v", time.Duration(d))
	}
}

func TestDurationRoundTrip(t *testing.T) {
	for _, want := range []Duration{
		1, Duration(time.Millisecond), Duration(1500 * time.Millisecond),
		Duration(45 * time.Minute), Duration(25*time.Hour + 3*time.Second + 4),
		Duration(math.MaxInt64),
	} {
		b, err := json.Marshal(want)
		if err != nil {
			t.Fatalf("Marshal(%d): %v", want, err)
		}
		var got Duration
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatalf("Unmarshal(%s): %v", b, err)
		}
		if got != want {
			t.Errorf("round trip of %d via %s = %d", want, b, got)
		}
	}
}

func TestDurationString(t *testing.T) {
	if got := Duration(90 * time.Minute).String(); got != "1h30m0s" {
		t.Errorf("String() = %q, want 1h30m0s", got)
	}
}
