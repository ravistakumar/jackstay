package daemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// A test binary started with a first argument that is neither a command
// TestMain dispatches nor a test flag refuses to run the tests: run again
// as the tests, it could start itself again, without end.
func TestUnknownArgvIsRefused(t *testing.T) {
	for _, c := range []struct {
		args []string
		want bool
	}{
		{[]string{"daemon.test"}, false},
		{[]string{"daemon.test", "-test.run=TestX"}, false},
		{[]string{"daemon.test", "-test.v", "bogus"}, false},
		{[]string{"daemon.test", "bogus"}, true},
		{[]string{"daemon.test", "--version"}, false},
		{[]string{"daemon.test", "claude"}, true},
	} {
		if got := unknownArgv(c.args); got != c.want {
			t.Errorf("unknownArgv(%q) = %v, want %v", c.args, got, c.want)
		}
	}
}

// The test binary started as something TestMain does not know, without the
// marker (as an agent's stand-in started from a run would be), exits 2 at
// once instead of running the tests.
func TestUnknownArgvExits2(t *testing.T) {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, envTestMain+"=") {
			env = append(env, kv)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, testExe(t), "bogus")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 2 {
		t.Fatalf("exit %v, want 2: %s", err, out)
	}
	if !strings.Contains(string(out), `not running the tests for the argument "bogus"`) {
		t.Fatalf("output %q", out)
	}
}
