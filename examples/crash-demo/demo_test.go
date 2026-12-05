package crashdemo

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestCrashDemo runs run.sh with sh, as a person would, and checks that it
// succeeds and says what it is meant to show. The script builds jackstay
// with go, so the test needs go and git on PATH. Its temporary directory
// goes under the test's own, through TMPDIR, and the script removes it.
func TestCrashDemo(t *testing.T) {
	if testing.Short() {
		t.Skip("the crash demo builds jackstay and runs real processes; skipped with -short")
	}
	for _, tool := range []string{"sh", "git", "go"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not on PATH", tool)
		}
	}
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "run.sh")
	cmd.Env = demoEnv(tmp)
	// On a timeout, an interrupt lets the script's trap stop the daemon and
	// remove its directory.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 30 * time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run.sh failed: %v\n%s", err, out)
	}

	text := string(out)
	for _, want := range []string{
		"== kill -9 the daemon ==",
		"is alive: build is still running",
		"approved approve.1",
		"status completed",
		"build.txt has 1 line(s)",
		" run.recovered ",
		"anchors, sealed",
		"FAIL runs/run_",
		"record seq 3 is bad: hash mismatch",
		"exit status 1",
		"== done ==",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the output lacks %q", want)
		}
	}
	if t.Failed() {
		t.Logf("output:\n%s", out)
	}
	if left, _ := filepath.Glob(filepath.Join(tmp, "jackstay-crash-demo.*")); len(left) > 0 {
		t.Errorf("run.sh left %v behind", left)
	}
}

// demoEnv is this process's environment for the script, with TMPDIR set to
// tmp and the variables that would change what jackstay does removed.
func demoEnv(tmp string) []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "TMPDIR", "JACKSTAY_HOME", "JACKSTAY_AGENT", "JACKSTAY_FAILPOINT", "JACKSTAY_FAILPOINT_LOG":
			continue
		}
		env = append(env, kv)
	}
	return append(env, "TMPDIR="+tmp)
}
