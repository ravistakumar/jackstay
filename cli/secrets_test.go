package cli

import "testing"

func TestShortSecrets(t *testing.T) {
	for _, tc := range []struct {
		vars  map[string]string
		names []string
		want  string
	}{
		{map[string]string{"TOKEN": "long-enough-value"}, []string{"TOKEN"}, ""},
		{map[string]string{"PIN": "1234", "TOKEN": "long-enough-value"}, []string{"TOKEN", "PIN", "UNSET"},
			"env.secret PIN: under 8 bytes, so not masked in what the run records"},
		{map[string]string{"A": "x", "B": "y"}, []string{"B", "A"},
			"env.secret A, B: under 8 bytes, so not masked in what the run records"},
	} {
		if got := shortSecrets(tc.vars, tc.names); got != tc.want {
			t.Errorf("shortSecrets(%v, %v) = %q, want %q", tc.vars, tc.names, got, tc.want)
		}
	}
}
