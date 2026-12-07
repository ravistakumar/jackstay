package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravistakumar/jackstay/internal/shim"
)

// wfImplement is an agent stage that writes hello.txt, then a command that
// checks it.
const wfImplement = `{"version": 1,
  "env": {"pass": ["JACKSTAY_E2E_MAIN"]},
  "agents": {"bot": {"runner": "fake", "scripts": "fake"}},
  "stages": [
    {"id": "implement", "type": "agent", "agent": "bot", "access": "write", "prompt": "builtin:implement"},
    {"id": "verify", "type": "command", "run": ["grep -qx hello hello.txt"], "timeout": "10m"}
]}`

// startRun runs `jackstay run` in repo and returns the run.
func startRun(t *testing.T, home, repo string) string {
	t.Helper()
	code, out, errOut := jackstay(t, home, repo, nil, "run", "Add hello.txt")
	if code != 0 || !strings.HasPrefix(out, "run_") {
		t.Fatalf("run: %d %q %q", code, out, errOut)
	}
	return strings.Fields(out)[0]
}

// launchArgv returns the argv of attempt n of visit 1 of stage.
func launchArgv(t *testing.T, home, run, stage string, n int) []string {
	t.Helper()
	var l shim.Launch
	dir := filepath.Join(home, "runs", run, "attempts", fmt.Sprintf("%s.1.%d", stage, n))
	if err := shim.ReadJSON(filepath.Join(dir, shim.LaunchFile), &l); err != nil {
		t.Fatal(err)
	}
	return l.Argv
}

// flagValue is the value after flag in argv, or "".
func flagValue(argv []string, flag string) string {
	if i := slices.Index(argv, flag); i >= 0 && i+1 < len(argv) {
		return argv[i+1]
	}
	return ""
}

// finish checks that the run's branch holds hello.txt in one harness
// commit, that verify passes, and stops the daemon.
func finish(t *testing.T, home, repo, run, status string) {
	t.Helper()
	var branch string
	for _, l := range strings.Split(status, "\n") {
		if f := strings.Fields(l); len(f) == 2 && f[0] == "branch" {
			branch = f[1]
		}
	}
	if got := gitT(t, repo, "show", branch+":hello.txt"); got != "hello" {
		t.Fatalf("hello.txt on %s: %q", branch, got)
	}
	if n := gitT(t, repo, "rev-list", "--count", "main.."+branch); n != "1" {
		t.Fatalf("%s harness commits on %s, want 1", n, branch)
	}
	if code, out, errOut := jackstay(t, home, repo, nil, "verify", run); code != 0 || !strings.Contains(out, run+" ok") {
		t.Fatalf("verify: %d %q %q", code, out, errOut)
	}
	if code, out, _ := jackstay(t, home, repo, nil, "down"); code != 0 || !strings.Contains(out, "stopped") {
		t.Fatalf("down: %d %q", code, out)
	}
}

// An agent that crashes on its first attempt is resumed, after a wait that
// status shows, in the same session (--resume), and completes: the run
// completes with one harness commit.
//
// The wait is an hour, so that status is sure to show it however slowly
// the test gets to look; a daemon started with its clock past it then
// resumes the agent.
func TestEndToEndAgentResumesAfterCrash(t *testing.T) {
	home, repo := agentRepo(t, wfImplement, map[string]string{
		"implement.1.1.json": `[{"write_file": {"path": "hello.txt", "content": "hel"}}, {"crash": true}]`,
		"implement.1.2.json": `[{"write_file": {"path": "hello.txt", "content": "hello\n"}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "added hello.txt"}}}]`,
	})
	code, out, errOut := jackstay(t, home, repo, []string{envFirstResume + "=1h"}, "run", "Add hello.txt")
	if code != 0 || !strings.HasPrefix(out, "run_") {
		t.Fatalf("run: %d %q %q", code, out, errOut)
	}
	run := strings.Fields(out)[0]
	waiting := waitRun(t, home, repo, run, "resuming in")
	if !strings.Contains(waiting, "(1/3)") || !strings.Contains(waiting, "signal") {
		t.Fatalf("status while waiting:\n%s", waiting)
	}
	if code, out, _ := jackstay(t, home, repo, nil, "down"); code != 0 || !strings.Contains(out, "stopped") {
		t.Fatalf("down: %d %q", code, out)
	}
	if code, out, errOut := jackstay(t, home, repo, []string{envClock + "=61m"}, "up"); code != 0 || !strings.Contains(out, "started") {
		t.Fatalf("up: %d %q %q", code, out, errOut)
	}
	status := waitRun(t, home, repo, run, "status completed")

	a1, a2 := launchArgv(t, home, run, "implement", 1), launchArgv(t, home, run, "implement", 2)
	if s := flagValue(a1, "--session"); s == "" || flagValue(a2, "--resume") != s || slices.Contains(a2, "--session") {
		t.Fatalf("a1 argv %q, a2 argv %q", a1, a2)
	}
	_, log, _ := jackstay(t, home, repo, nil, "log", run)
	for _, want := range []string{"attempt.retry_scheduled implement.1.a1", "attempt.session_bound implement.1.a2"} {
		if !strings.Contains(log, want) {
			t.Fatalf("the journal has no %q:\n%s", want, log)
		}
	}
	finish(t, home, repo, run, status)
}

// An agent that stops without calling jackstay_complete is nudged in its
// session with the reminder, and then completes.
func TestEndToEndAgentNudged(t *testing.T) {
	home, repo := agentRepo(t, wfImplement, map[string]string{
		"implement.1.1.json": `[{"write_file": {"path": "hello.txt", "content": "hello\n"}}]`,
		"implement.1.2.json": `[{"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "done now"}}}]`,
	})
	run := startRun(t, home, repo)
	status := waitRun(t, home, repo, run, "status completed")
	prompt, err := os.ReadFile(filepath.Join(home, "runs", run, "attempts", "implement.1.2", "prompt.md"))
	if err != nil || !strings.Contains(string(prompt), "You stopped without calling jackstay_complete") {
		t.Fatalf("the nudge's prompt.md: %q %v", prompt, err)
	}
	finish(t, home, repo, run, status)
}

// Three transient failures are resumed; the fourth fails the run, which
// rests with a reason naming the attempts; jackstay retry starts a new
// visit, which completes.
func TestEndToEndAgentFailuresThenRetry(t *testing.T) {
	transient := `[{"emit": {"kind": "turn_ended", "reason": "transient", "text": "overloaded"}}, {"exit": 1}]`
	home, repo := agentRepo(t, wfImplement, map[string]string{
		"implement.1.json": transient,
		"implement.2.json": `[{"write_file": {"path": "hello.txt", "content": "hello\n"}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "added hello.txt"}}}]`,
	})
	run := startRun(t, home, repo)
	failed := waitRun(t, home, repo, run, "status failed")
	for _, want := range []string{"resumes are used up", "implement.1.a1", "implement.1.a4", "jackstay retry"} {
		if !strings.Contains(failed, want) {
			t.Fatalf("status lacks %q:\n%s", want, failed)
		}
	}
	if code, out, errOut := jackstay(t, home, repo, nil, "retry", run); code != 0 {
		t.Fatalf("retry: %d %q %q", code, out, errOut)
	}
	status := waitRun(t, home, repo, run, "status completed")
	finish(t, home, repo, run, status)
}
