package workflow

import (
	"encoding/json"
	"testing"
)

func TestParseUSD(t *testing.T) {
	for _, tc := range []struct {
		in    string
		cents USD
	}{
		{"5", 500},
		{"0.5", 50},
		{"0.50", 50},
		{"0.05", 5},
		{"0.01", 1},
		{"12.34", 1234},
		{"10000", 1000000},
		{"10000.00", 1000000},
	} {
		got, err := parseUSD(tc.in)
		if err != nil || got != tc.cents {
			t.Errorf("parseUSD(%q) = %d, %v, want %d cents", tc.in, got, err, tc.cents)
		}
	}
	for _, in := range []string{
		"0", "0.00", "-1", "+1", "1e2", "1E2", "0.001", "10001", "10000.01", ".5", "5.", "",
		"five", " 5", "5 ", "1,5", "99999999999999999999999", "0x10", "Inf", "NaN",
	} {
		if got, err := parseUSD(in); err == nil {
			t.Errorf("parseUSD(%q) = %d, want an error", in, got)
		}
	}
}

// An amount marshals to the shortest JSON number that says it exactly and
// reads back to the same amount.
func TestUSDJSON(t *testing.T) {
	for _, tc := range []struct {
		cents USD
		json  string
	}{
		{500, "5"},
		{50, "0.5"},
		{5, "0.05"},
		{1, "0.01"},
		{1234, "12.34"},
		{1230, "12.3"},
		{1000000, "10000"},
	} {
		b, err := json.Marshal(tc.cents)
		if err != nil || string(b) != tc.json {
			t.Errorf("Marshal(%d cents) = %s, %v, want %s", tc.cents, b, err, tc.json)
			continue
		}
		var back USD
		if err := json.Unmarshal(b, &back); err != nil || back != tc.cents {
			t.Errorf("Unmarshal(%s) = %d, %v, want %d", b, back, err, tc.cents)
		}
		if s := tc.cents.String(); s != tc.json {
			t.Errorf("String(%d cents) = %q, want %q", tc.cents, s, tc.json)
		}
	}
	// Only amounts a workflow may hold are written or read.
	for _, bad := range []USD{0, -1, 1000001} {
		if b, err := json.Marshal(bad); err == nil {
			t.Errorf("Marshal(%d cents) = %s, want an error", bad, b)
		}
	}
	for _, bad := range []string{`"5"`, `0`, `-1`, `1e2`, `0.001`, `10001`, `true`} {
		var u USD
		if err := json.Unmarshal([]byte(bad), &u); err == nil {
			t.Errorf("Unmarshal(%s) = %d, want an error", bad, u)
		}
	}
}
