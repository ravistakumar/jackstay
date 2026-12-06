package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravistakumar/jackstay/internal/claudestandin"
)

// wfClaude is an agent stage run by Claude Code (the stand-in), whose
// prompt makes its first turn crash, then a command that checks the file
// the stand-in writes.
const wfClaude = `{"version": 1,
  "env": {"pass": ["JACKSTAY_E2E_MAIN"]},
  "agents": {"bot": {"runner": "claude"}},
  "stages": [
    {"id": "implement", "type": "agent", "agent": "bot", "access": "write", "prompt": "prompts/implement.md"},
    {"id": "verify", "type": "command", "run": ["test -s ` + claudestandin.WorkFile + `"], "timeout": "10m"}
]}`

// claudeBin returns a directory holding the stand-in claude: this test
// binary, linked as "claude".
func claudeBin(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.Symlink(exe, filepath.Join(bin, "claude")); err != nil {
		t.Fatal(err)
	}
	return bin
}

// A run whose agent is Claude Code, end to end through the binary, a real
// daemon, the shim and the stand-in claude found on the PATH jackstay run
// captured: the first turn crashes after binding its session, the second
// resumes that session with --resume and completes through the tool
// server, the command stage passes and the run's branch has the agent's
// file in one harness commit. No CLAUDE_* or ANTHROPIC_* variable of the
// shell that ran jackstay reaches the agent.
func TestEndToEndClaudeResumesAfterCrash(t *testing.T) {
	home, repo := agentRepo(t, wfClaude, nil)
	os.MkdirAll(filepath.Join(repo, ".jackstay", "prompts"), 0o755)
	os.WriteFile(filepath.Join(repo, ".jackstay", "prompts", "implement.md"),
		[]byte("Add the file.\n"+claudestandin.CrashMarker+"\n"), 0o644)
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "commit", "-q", "-m", "prompt")

	env := []string{"PATH=" + claudeBin(t) + ":/usr/bin:/bin", "ANTHROPIC_API_KEY=planted", "CLAUDE_CODE_ENTRYPOINT=planted"}
	code, out, errOut := jackstay(t, home, repo, env, "run", "Add the file")
	if code != 0 || !strings.HasPrefix(out, "run_") {
		t.Fatalf("run: %d %q %q", code, out, errOut)
	}
	run := strings.Fields(out)[0]
	status := waitRun(t, home, repo, run, "status completed")

	a1, a2 := launchArgv(t, home, run, "implement", 1), launchArgv(t, home, run, "implement", 2)
	s := flagValue(a1, "--session-id")
	if a1[0] != "claude" || s == "" || flagValue(a2, "--resume") != s || slices.Contains(a2, "--session-id") {
		t.Fatalf("a1 argv %q, a2 argv %q", a1, a2)
	}
	var childEnv []string
	if err := json.Unmarshal([]byte(attemptFile(t, home, run, "implement.1.2", claudestandin.EnvFile)), &childEnv); err != nil {
		t.Fatal(err)
	}
	for _, kv := range childEnv {
		if (strings.HasPrefix(kv, "CLAUDE") || strings.HasPrefix(kv, "ANTHROPIC")) && kv != "CLAUDE_CODE_DISABLE_AUTO_MEMORY=1" {
			t.Errorf("the agent saw %s", kv)
		}
	}
	_, log, _ := jackstay(t, home, repo, nil, "log", run)
	for _, want := range []string{"attempt.session_bound implement.1.a1", "attempt.retry_scheduled implement.1.a1",
		"attempt.completed implement.1.a2", "stage.succeeded verify.1"} {
		if !strings.Contains(log, want) {
			t.Errorf("the journal has no %q:\n%s", want, log)
		}
	}
	var branch string
	for _, l := range strings.Split(status, "\n") {
		if f := strings.Fields(l); len(f) == 2 && f[0] == "branch" {
			branch = f[1]
		}
	}
	if files := gitT(t, repo, "diff", "--name-only", "main", branch); files != claudestandin.WorkFile {
		t.Fatalf("the branch changes %q", files)
	}
	if n := gitT(t, repo, "rev-list", "--count", "main.."+branch); n != "1" {
		t.Fatalf("%s harness commits on %s, want 1", n, branch)
	}
	if code, out, _ := jackstay(t, home, repo, nil, "down"); code != 0 || !strings.Contains(out, "stopped") {
		t.Fatalf("down: %d %q", code, out)
	}
}
