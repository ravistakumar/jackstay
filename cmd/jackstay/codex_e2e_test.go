package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravistakumar/jackstay/internal/codexstandin"
	"github.com/ravistakumar/jackstay/internal/shim"
	"github.com/ravistakumar/jackstay/internal/standin"
)

// wfCodex is an agent stage run by the Codex CLI (the stand-in), then a
// command that checks the file the stand-in writes. The stage has a
// budget, which Codex cannot enforce. The agent names a model and an
// effort.
const wfCodex = `{"version": 1,
  "env": {"pass": ["JACKSTAY_E2E_MAIN"]},
  "agents": {"bot": {"runner": "codex", "model": "gpt-5.1-codex-mini", "effort": "low"}},
  "stages": [
    {"id": "implement", "type": "agent", "agent": "bot", "access": "write", "prompt": "prompts/implement.md", "budget_usd": 2.5},
    {"id": "verify", "type": "command", "run": ["test -s ` + codexstandin.WorkFile + `"], "timeout": "10m"}
]}`

// codexBin returns a directory holding the stand-in codex: this test
// binary, installed as "codex" (resolved, as the run launches it).
func codexBin(t *testing.T) string {
	t.Helper()
	bin, err := standin.Install(t.TempDir(), "codex")
	if err != nil {
		t.Fatal(err)
	}
	return bin
}

// codexRepo is agentRepo with wfCodex and its prompt committed.
func codexRepo(t *testing.T, prompt string) (home, repo string) {
	t.Helper()
	home, repo = agentRepo(t, wfCodex, nil)
	os.MkdirAll(filepath.Join(repo, ".jackstay", "prompts"), 0o755)
	os.WriteFile(filepath.Join(repo, ".jackstay", "prompts", "implement.md"), []byte(prompt), 0o644)
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "commit", "-q", "-m", "prompt")
	return home, repo
}

// A run whose agent is Codex, end to end through the binary, a real
// daemon, the shim and the stand-in codex found on the PATH jackstay run
// captured: the stage completes through the tool server, the command
// stage passes and the run's branch has the agent's file in one harness
// commit. The stage's budget is not enforced, and the attempt's start
// says so, in the journal and in `jackstay show`; its tokens are counted.
// No CODEX_*, OPENAI_*, CLAUDE_* or ANTHROPIC_* variable of the shell
// that ran jackstay reaches the agent, which runs with a temporary HOME.
func TestEndToEndCodexCompletes(t *testing.T) {
	home, repo := codexRepo(t, "Add the file.\n")
	planted := filepath.Join(t.TempDir(), "planted")
	os.WriteFile(filepath.Join(repo, "codex"), []byte("#!/bin/sh\ntouch '"+planted+"'\nexit 7\n"), 0o755)
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "commit", "-q", "-m", "a codex in the repository")

	bin, userHome := codexBin(t), t.TempDir()
	env := []string{"PATH=.::" + bin + ":/usr/bin:/bin", "HOME=" + userHome,
		"OPENAI_API_KEY=planted", "CODEX_HOME=planted", "CODEX_API_KEY=planted", "ANTHROPIC_API_KEY=planted", "CLAUDE_CODE_ENTRYPOINT=planted"}
	code, out, errOut := jackstay(t, home, repo, env, "run", "Add the file")
	if code != 0 || !strings.HasPrefix(out, "run_") {
		t.Fatalf("run: %d %q %q", code, out, errOut)
	}
	run := strings.Fields(out)[0]
	status := waitRun(t, home, repo, run, "status completed")
	if exists(planted) {
		t.Fatal("the worktree's codex ran")
	}
	argv := launchArgv(t, home, run, "implement", 1)
	if argv[0] != filepath.Join(bin, "codex") || argv[1] != "exec" || slices.Contains(argv, "resume") || argv[len(argv)-1] != "-" {
		t.Fatalf("argv %q", argv)
	}
	journal, err := os.ReadFile(filepath.Join(home, "runs", run, "events.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"runners":{"bot":"codex"}`,
		`"runner_paths":{"codex":"` + filepath.Join(bin, "codex") + `"}`,
		`"warnings":["budget_usd 2.5 is not enforced for this stage: codex reports no cost`,
	} {
		if !strings.Contains(string(journal), want) {
			t.Errorf("the journal does not have %s", want)
		}
	}
	var childEnv []string
	if err := json.Unmarshal([]byte(attemptFile(t, home, run, "implement.1.1", codexstandin.EnvFile)), &childEnv); err != nil {
		t.Fatal(err)
	}
	for _, kv := range childEnv {
		for _, p := range []string{"CODEX", "OPENAI", "CLAUDE", "ANTHROPIC"} {
			if strings.HasPrefix(kv, p) {
				t.Errorf("the agent saw %s", kv)
			}
		}
	}
	if !slices.Contains(childEnv, "HOME="+userHome) {
		t.Errorf("the agent's HOME is not the temporary one: %q", childEnv)
	}
	_, show, _ := jackstay(t, home, repo, nil, "show", run)
	if !strings.Contains(show, "\n  warning: budget_usd 2.5 is not enforced for this stage") {
		t.Errorf("show prints no budget warning:\n%s", show)
	}
	_, log, _ := jackstay(t, home, repo, nil, "log", run)
	for _, want := range []string{"attempt.session_bound implement.1.a1", "attempt.completed implement.1.a1", "stage.succeeded verify.1"} {
		if !strings.Contains(log, want) {
			t.Errorf("the journal has no %q:\n%s", want, log)
		}
	}
	// 100 fresh, 5 read from the cache and 1 written to it; 20 out; no
	// cost.
	if !strings.Contains(string(journal), `"input_tokens":106`) || !strings.Contains(string(journal), `"output_tokens":20`) {
		t.Errorf("the journal does not count the agent's tokens:\n%s", log)
	}
	codexBranch(t, repo, status)
	if code, out, _ := jackstay(t, home, repo, nil, "down"); code != 0 || !strings.Contains(out, "stopped") {
		t.Fatalf("down: %d %q", code, out)
	}
}

// codexBranch checks that the run's branch has the stand-in's file in one
// harness commit.
func codexBranch(t *testing.T, repo, status string) {
	t.Helper()
	var branch string
	for _, l := range strings.Split(status, "\n") {
		if f := strings.Fields(l); len(f) == 2 && f[0] == "branch" {
			branch = f[1]
		}
	}
	if files := gitT(t, repo, "diff", "--name-only", "main", branch); files != codexstandin.WorkFile {
		t.Fatalf("the branch changes %q", files)
	}
	if n := gitT(t, repo, "rev-list", "--count", "main.."+branch); n != "1" {
		t.Fatalf("%s harness commits on %s, want 1", n, branch)
	}
}

// A codex turn that crashes after its thread started is resumed: the
// second attempt runs `codex exec -C <worktree> resume ... <thread> -`
// with the thread the first one reported, and completes the stage. Both
// turns get the agent's -m and -c model_reasoning_effort.
func TestEndToEndCodexResumesAfterCrash(t *testing.T) {
	home, repo := codexRepo(t, "Add the file.\n"+codexstandin.CrashMarker+"\n")
	bin := codexBin(t)
	env := []string{"PATH=" + bin + ":/usr/bin:/bin", "HOME=" + t.TempDir()}
	code, out, errOut := jackstay(t, home, repo, env, "run", "Add the file")
	if code != 0 || !strings.HasPrefix(out, "run_") {
		t.Fatalf("run: %d %q %q", code, out, errOut)
	}
	run := strings.Fields(out)[0]
	status := waitRun(t, home, repo, run, "status completed")

	// The thread is the one the first turn's stream named.
	var first struct {
		Type   string `json:"type"`
		Thread string `json:"thread_id"`
	}
	line, _, _ := strings.Cut(attemptFile(t, home, run, "implement.1.1", shim.StdoutFile), "\n")
	if err := json.Unmarshal([]byte(line), &first); err != nil || first.Type != "thread.started" || first.Thread == "" {
		t.Fatalf("the first turn's stream starts %q (%v)", line, err)
	}
	a1, a2 := launchArgv(t, home, run, "implement", 1), launchArgv(t, home, run, "implement", 2)
	if slices.Contains(a1, "resume") || slices.Contains(a1, first.Thread) {
		t.Fatalf("a1 argv %q", a1)
	}
	n := len(a2)
	if a2[0] != filepath.Join(bin, "codex") || a2[1] != "exec" || a2[2] != "-C" || a2[4] != "resume" || a2[n-2] != first.Thread || a2[n-1] != "-" {
		t.Fatalf("a2 argv %q, want exec -C <worktree> resume ... %s -", a2, first.Thread)
	}
	for _, a := range [][]string{a1, a2} {
		if flagValue(a, "-m") != "gpt-5.1-codex-mini" || !slices.Contains(a, `model_reasoning_effort="low"`) {
			t.Fatalf("argv %q: want -m gpt-5.1-codex-mini -c model_reasoning_effort=\"low\"", a)
		}
	}
	_, log, _ := jackstay(t, home, repo, nil, "log", run)
	for _, want := range []string{"attempt.session_bound implement.1.a1", "attempt.retry_scheduled implement.1.a1",
		"attempt.completed implement.1.a2", "stage.succeeded verify.1"} {
		if !strings.Contains(log, want) {
			t.Errorf("the journal has no %q:\n%s", want, log)
		}
	}
	if !strings.Contains(log, `"native_session":"`+first.Thread+`"`) && !strings.Contains(log, first.Thread) {
		t.Errorf("the journal does not name the thread %s:\n%s", first.Thread, log)
	}
	codexBranch(t, repo, status)
	if code, out, _ := jackstay(t, home, repo, nil, "down"); code != 0 || !strings.Contains(out, "stopped") {
		t.Fatalf("down: %d %q", code, out)
	}
}

// The workflow `jackstay init` writes has a reviewer whose runner is codex
// with claude as fallback: a run uses codex for it when codex is on the
// PATH jackstay run captured, and claude when it is not. (The whole
// default pipeline with agents is another test's; this one reads what the
// run chose and cancels it.)
func TestEndToEndInitReviewerRunner(t *testing.T) {
	for _, tc := range []struct {
		name     string
		codex    bool
		reviewer string
	}{
		{"codex present", true, "codex"},
		{"codex absent", false, "claude"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			home, repo := filepath.Join(tmp, "home"), filepath.Join(tmp, "repo")
			t.Cleanup(func() { reap(t, home); settle(home) })
			os.MkdirAll(repo, 0o755)
			gitT(t, repo, "init", "-q", "-b", "main", "--template=")
			os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o644)
			gitT(t, repo, "add", "-A")
			gitT(t, repo, "commit", "-q", "-m", "initial")
			claude := claudeBin(t)
			path := claude + ":/usr/bin:/bin"
			paths := `"runner_paths":{"claude":"` + filepath.Join(claude, "claude") + `"}`
			if tc.codex {
				codex := codexBin(t)
				path = codex + ":" + path
				paths = `"runner_paths":{"claude":"` + filepath.Join(claude, "claude") + `","codex":"` + filepath.Join(codex, "codex") + `"}`
			}
			env := []string{"PATH=" + path, "HOME=" + t.TempDir()}
			if code, out, errOut := jackstay(t, home, repo, env, "init", "--check", "true"); code != 0 ||
				!strings.Contains(out, "The reviewer runs on Codex (codex) when codex is on your PATH, and on claude when it is not.") {
				t.Fatalf("init: %d %q %q", code, out, errOut)
			}
			gitT(t, repo, "add", "-A")
			gitT(t, repo, "commit", "-q", "-m", "jackstay init")
			code, out, errOut := jackstay(t, home, repo, env, "run", "Add the file")
			if code != 0 || !strings.HasPrefix(out, "run_") {
				t.Fatalf("run: %d %q %q", code, out, errOut)
			}
			run := strings.Fields(out)[0]
			journal, err := os.ReadFile(filepath.Join(home, "runs", run, "events.log"))
			if err != nil {
				t.Fatal(err)
			}
			created, _, _ := strings.Cut(string(journal), "\n")
			for _, want := range []string{`"runners":{"builder":"claude","reviewer":"` + tc.reviewer + `"}`, paths} {
				if !strings.Contains(created, want) {
					t.Errorf("run.created does not have %s:\n%s", want, created)
				}
			}
			if code, out, errOut := jackstay(t, home, repo, nil, "cancel", run); code != 0 {
				t.Fatalf("cancel: %d %q %q", code, out, errOut)
			}
			waitRun(t, home, repo, run, "status cancelled")
			if code, out, _ := jackstay(t, home, repo, nil, "down"); code != 0 || !strings.Contains(out, "stopped") {
				t.Fatalf("down: %d %q", code, out)
			}
		})
	}
}
