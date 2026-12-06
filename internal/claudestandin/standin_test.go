package claudestandin

import (
	"bytes"
	"testing"
)

// --version answers as Claude Code does, with no attempt directory and no
// tool server: jackstay doctor runs it to read the version.
func TestVersion(t *testing.T) {
	t.Setenv("JACKSTAY_ATTEMPT_DIR", "")
	var out, errb bytes.Buffer
	if code := Main([]string{"--version"}, nil, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if got, want := out.String(), Version+" (Claude Code)\n"; got != want {
		t.Fatalf("printed %q, want %q", got, want)
	}
}
