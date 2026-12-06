package main

import "testing"

// A test binary started with a first argument that is neither a command
// TestMain dispatches nor a test flag refuses to run the tests: run again
// as the tests, it could start itself again, without end.
func TestUnknownArgvIsRefused(t *testing.T) {
	for _, c := range []struct {
		args []string
		want bool
	}{
		{[]string{"jackstay.test"}, false},
		{[]string{"jackstay.test", "-test.run=TestX"}, false},
		{[]string{"jackstay.test", "-test.v", "bogus"}, false},
		{[]string{"jackstay.test", "bogus"}, true},
		{[]string{"jackstay.test", "--version"}, false},
		{[]string{"jackstay.test", "claude"}, true},
	} {
		if got := unknownArgv(c.args); got != c.want {
			t.Errorf("unknownArgv(%q) = %v, want %v", c.args, got, c.want)
		}
	}
}
