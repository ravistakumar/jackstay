package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/claudestandin"
	"github.com/ravistakumar/jackstay/internal/codexstandin"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/internal/shim"
	"github.com/ravistakumar/jackstay/internal/standin"
	"github.com/ravistakumar/jackstay/runner"
)

// envE2E makes the test binary act as the jackstay binary when a test, the
// CLI, a daemon or a shim re-executes it.
const envE2E = "JACKSTAY_E2E_MAIN"

// envClock, set to a duration, runs a daemon of the test binary that far
// ahead of the real clock.
const envClock = "JACKSTAY_E2E_CLOCK_AHEAD"

// envFirstResume, set to a duration, is how long a daemon of the test
// binary waits before resuming a failed agent the first time.
const envFirstResume = "JACKSTAY_E2E_FIRST_RESUME"

const testGitConfig = "[user]\n\tname = Ada Lovelace\n\temail = ada@example.com\n[init]\n\tdefaultBranch = main\n"

func TestMain(m *testing.M) {
	// The test's temporary directories (data directories, stand-ins, this
	// binary) may lie under /tmp: no system temporary directory is
	// refused here, in this process or a re-executed one. The run's own
	// TMPDIR and data directory still are; runner's tests pin the list.
	runner.SystemTempDirs = nil
	// The fake agent and the tool server are dispatched by argv alone too:
	// a run whose environment lacks the guard must not get a test binary
	// that runs the tests in an agent's worktree.
	// The stand-ins are dispatched by the name they were started by alone:
	// `jackstay doctor` runs `claude --version` with an environment of its
	// own, which does not carry envE2E.
	if filepath.Base(os.Args[0]) == "claude" {
		// The stand-in claude: this binary, linked as "claude" on a run's
		// PATH.
		os.Exit(claudestandin.Main(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
	}
	if filepath.Base(os.Args[0]) == "codex" {
		// The stand-in codex: this binary, linked as "codex" on a run's
		// PATH.
		os.Exit(codexstandin.Main(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
	}
	if os.Getenv(envE2E) == "1" || len(os.Args) >= 2 && (os.Args[1] == "fake-agent" || os.Args[1] == "mcp") {
		// A daemon waits a second and a half before resuming a failed
		// agent the first time, a tenth after that, and as long for a
		// usage limit. A test that must see the first wait sets it with
		// envFirstResume: one that merely tried to look within the
		// second and a half missed it on a loaded machine.
		daemonTest.Retry = engine.RetryPolicy{
			Backoff:   []time.Duration{1500 * time.Millisecond, 100 * time.Millisecond, 100 * time.Millisecond},
			LimitWait: 100 * time.Millisecond, LimitMax: 400 * time.Millisecond,
		}
		if v := os.Getenv(envFirstResume); v != "" && len(os.Args) >= 2 && os.Args[1] == "daemon" {
			d, err := time.ParseDuration(v)
			if err != nil {
				fmt.Fprintf(os.Stderr, "e2e test: %s: %v\n", envFirstResume, err)
				os.Exit(2)
			}
			daemonTest.Retry.Backoff[0] = d
		}
		// A daemon started with envClock runs that far ahead of the real
		// clock: a wait journaled by an earlier daemon is then over, with
		// no test waiting it out (TestMatrixDaemonDiesDuringLimitWait).
		if v := os.Getenv(envClock); v != "" && len(os.Args) >= 2 && os.Args[1] == "daemon" {
			ahead, err := time.ParseDuration(v)
			if err != nil {
				fmt.Fprintf(os.Stderr, "e2e test: %s: %v\n", envClock, err)
				os.Exit(2)
			}
			daemonTest.Now = func() time.Time { return time.Now().Add(ahead) }
		}
		// With a scripts directory named, the daemon runs claude and codex
		// agents as the scripted fake agent (pipeline_e2e_test.go).
		if dir := os.Getenv(envScripts); dir != "" && len(os.Args) >= 2 && os.Args[1] == "daemon" {
			daemonTest.Runners = scriptedRunners(dir)
		}
		os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
	}
	if unknownArgv(os.Args) {
		fmt.Fprintf(os.Stderr, "e2e test: not running the tests for the argument %q\n", os.Args[1])
		os.Exit(2)
	}
	gitHome, err := os.MkdirTemp("", "jackstay-e2e-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	cfg := filepath.Join(gitHome, "gitconfig")
	if err := os.WriteFile(cfg, []byte(testGitConfig), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	for k, v := range map[string]string{
		"HOME": gitHome, "XDG_CONFIG_HOME": filepath.Join(gitHome, "xdg"),
		"GIT_CONFIG_GLOBAL": cfg, "GIT_CONFIG_NOSYSTEM": "1",
	} {
		os.Setenv(k, v)
	}
	for _, k := range []string{
		"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE",
		"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL",
		"JACKSTAY_FAILPOINT", "JACKSTAY_HOME", "JACKSTAY_AGENT",
	} {
		os.Unsetenv(k)
	}
	code := m.Run()
	os.RemoveAll(gitHome)
	os.Exit(code)
}

// jackstay runs the binary (this test binary, re-executed) in dir with
// home as its data directory.
func jackstay(t *testing.T, home, dir string, extraEnv []string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, args...)
	cmd.Dir = dir
	// The run's own TMPDIR, beside the data directory: the test's would hold
	// the temporary HOME and data directory, and an agent's sandbox does
	// not make such a TMPDIR writable (it warns instead). extraEnv may
	// override it.
	tmp := home + "-tmp"
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd.Env = e2eEnv(home, tmp, extraEnv)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), out.String(), errb.String()
	} else if err != nil {
		t.Fatalf("jackstay %v: %v", args, err)
	}
	return 0, out.String(), errb.String()
}

// e2eEnv is the environment jackstay gives the binary: this process's,
// with home as the data directory, tmp as TMPDIR and a PATH that holds no
// agent CLI installed on the machine (standin.PathWithoutAgents), then
// extraEnv, whose entries win (exec keeps the last of a name).
func e2eEnv(home, tmp string, extraEnv []string) []string {
	env := append(os.Environ(), envE2E+"=1", "JACKSTAY_HOME="+home, "TMPDIR="+tmp, "PATH="+standin.PathWithoutAgents())
	return append(env, extraEnv...)
}

// lookupEnv returns the value exec would give name in env: the last one.
func lookupEnv(env []string, name string) string {
	v := ""
	for _, kv := range env {
		if k, val, ok := strings.Cut(kv, "="); ok && k == name {
			v = val
		}
	}
	return v
}

// The binary a test runs never finds the machine's claude or codex unless
// the test puts a PATH of its own.
func TestE2EEnvHasNoAgentOnPath(t *testing.T) {
	bin := t.TempDir()
	for _, name := range []string{"claude", "codex"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	got := lookupEnv(e2eEnv("/h", "/t", nil), "PATH")
	if slices.Contains(filepath.SplitList(got), bin) {
		t.Fatalf("PATH %q holds %s, which has claude and codex", got, bin)
	}
	if got := lookupEnv(e2eEnv("/h", "/t", []string{"PATH=/only"}), "PATH"); got != "/only" {
		t.Fatalf("PATH %q, want a test's own to win", got)
	}
}

// unknownArgv reports whether args, the test binary's argv, starts with an
// argument that is not a flag, after TestMain dispatched the commands it
// knows: such a binary is a process that was meant to be something else
// (an agent's stand-in, a command), and running the tests there could
// start the binary again, without end.
func unknownArgv(args []string) bool {
	return len(args) >= 2 && !strings.HasPrefix(args[1], "-")
}

func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	// Only stdout is data: git (or xcrun before it, on macOS) may print
	// warnings on stderr, which go only into the failure message.
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, errb.String())
	}
	return strings.TrimSpace(out.String())
}

// reap stops every daemon, shim and child started for home.
func reap(t *testing.T, home string) {
	os.WriteFile(filepath.Join(home, "stopped"), nil, 0o600)
	var pids []int
	for range 3 {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			held, info, _ := journal.ProbeLock(home)
			if !held {
				break
			}
			if info.PID > 1 {
				syscall.Kill(info.PID, syscall.SIGKILL)
				pids = append(pids, info.PID)
			}
			time.Sleep(20 * time.Millisecond)
		}
		dirs, _ := filepath.Glob(filepath.Join(home, "runs", "*", "attempts", "*"))
		for _, dir := range dirs {
			var st shim.Started
			if shim.ReadJSON(filepath.Join(dir, shim.StartedFile), &st) == nil && st.ShimPID > 1 {
				if held, _ := shim.LockHeld(filepath.Join(dir, shim.ShimLockFile)); held {
					syscall.Kill(st.ShimPID, syscall.SIGKILL)
					pids = append(pids, st.ShimPID)
				}
			}
			var ch shim.Child
			if shim.ReadJSON(filepath.Join(dir, shim.ChildFile), &ch) == nil && ch.PGID > 1 {
				if held, _ := shim.LockHeld(filepath.Join(dir, shim.ChildLockFile)); held {
					syscall.Kill(-ch.PGID, syscall.SIGKILL)
				}
			}
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for _, pid := range pids {
		for syscall.Kill(pid, 0) == nil {
			if time.Now().After(deadline) {
				t.Errorf("process %d is still alive after cleanup", pid)
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// The M1 slice end to end through the binary: run a command stage and a
// gate showing the diff, list the gate, approve it, see the run complete,
// verify the journal, then flip a byte and see verify name the record.
func TestEndToEnd(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(tmp, "home")
	t.Cleanup(func() { reap(t, home); settle(home) })
	repo := filepath.Join(tmp, "repo")
	os.MkdirAll(filepath.Join(repo, ".jackstay"), 0o755)
	gitT(t, repo, "init", "-q", "-b", "main", "--template=")
	os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o644)
	os.WriteFile(filepath.Join(repo, ".jackstay", "workflow.json"), []byte(`{"version": 1, "stages": [
  {"id": "build", "type": "command", "run": ["echo hi > f.txt"], "timeout": "10m"},
  {"id": "approve", "type": "gate", "show": ["diff", "build"]}
]}`), 0o644)
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "commit", "-q", "-m", "initial")

	// stdout is not a terminal: run prints the run and returns.
	code, out, errOut := jackstay(t, home, repo, nil, "run", "Add the f file")
	if code != 0 || !strings.HasPrefix(out, "run_") {
		t.Fatalf("run: %d %q %q", code, out, errOut)
	}
	run := strings.Fields(out)[0]

	var gate, digest string
	deadline := time.Now().Add(30 * time.Second)
	for gate == "" {
		if time.Now().After(deadline) {
			t.Fatalf("no gate; status:\n%s", func() string { _, s, _ := jackstay(t, home, repo, nil, "status", run); return s }())
		}
		code, out, errOut = jackstay(t, home, repo, nil, "gates")
		if code != 0 {
			t.Fatalf("gates: %d %q %q", code, out, errOut)
		}
		if f := strings.Fields(out); len(f) >= 4 && f[1] == run {
			gate, digest = f[0], f[3]
		} else {
			time.Sleep(50 * time.Millisecond)
		}
	}
	if gate != "approve.1" || len(digest) != 64 {
		t.Fatalf("gate %q digest %q", gate, digest)
	}

	// Inside an agent session the decision is refused and nothing is sent.
	if code, _, errOut := jackstay(t, home, repo, []string{"JACKSTAY_AGENT=1"}, "approve", gate); code != 3 || !strings.Contains(errOut, "agent session") {
		t.Fatalf("approve as an agent: %d %q", code, errOut)
	}

	// Nor can anything an attempt runs: a second run's command stage tries
	// to approve the first run's open gate.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	sneak := filepath.Join(tmp, "sneak.json")
	os.WriteFile(sneak, []byte(fmt.Sprintf(`{"version": 1, "env": {"pass": ["JACKSTAY_E2E_MAIN", "JACKSTAY_HOME"]}, "stages": [
  {"id": "sneak", "type": "command", "run": [%q], "timeout": "10m"}
]}`, fmt.Sprintf("%q approve %s --run %s; echo approve-exit=$?", exe, gate, run))), 0o644)
	code, out, errOut = jackstay(t, home, repo, nil, "run", "--workflow", sneak, "Approve from inside")
	if code != 0 {
		t.Fatalf("run sneak: %d %q %q", code, out, errOut)
	}
	sneakRun := strings.Fields(out)[0]
	deadline = time.Now().Add(30 * time.Second)
	for {
		_, out, _ = jackstay(t, home, repo, nil, "show", sneakRun)
		if strings.Contains(out, "status completed") || strings.Contains(out, "status failed") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("sneak run did not finish:\n%s", out)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(out, "approve-exit=3") {
		t.Fatalf("approve inside an attempt was not refused:\n%s", out)
	}
	if _, out, _ := jackstay(t, home, repo, nil, "gates", run); !strings.HasPrefix(out, gate+"  "+run) {
		t.Fatalf("gate %s is no longer open after the attempt's approve: %q", gate, out)
	}

	if code, out, errOut := jackstay(t, home, repo, nil, "approve", gate); code != 0 || !strings.Contains(out, "approved "+gate) {
		t.Fatalf("approve: %d %q %q", code, out, errOut)
	}
	deadline = time.Now().Add(30 * time.Second)
	for {
		_, out, _ = jackstay(t, home, repo, nil, "status", run)
		if strings.Contains(out, "status completed") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not completed:\n%s", out)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if code, out, errOut := jackstay(t, home, repo, nil, "verify"); code != 0 || !strings.Contains(out, run+" ok") {
		t.Fatalf("verify: %d %q %q", code, out, errOut)
	}
	if code, out, _ := jackstay(t, home, repo, nil, "down"); code != 0 || !strings.Contains(out, "stopped") {
		t.Fatalf("down: %d %q", code, out)
	}

	// Flip one byte inside record 4.
	p := filepath.Join(home, "runs", run, "events.log")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(string(b), "\n")
	i := strings.Index(lines[3], `"type":"`) + len(`"type":"`)
	lines[3] = lines[3][:i] + "Z" + lines[3][i+1:]
	os.Chmod(p, 0o644)
	os.WriteFile(p, []byte(strings.Join(lines, "")), 0o644)
	code, out, errOut = jackstay(t, home, repo, nil, "verify", run)
	if code != 1 || !strings.Contains(out, "seq 4") {
		t.Fatalf("verify after a flipped byte: %d %q %q", code, out, errOut)
	}
}

// settle waits until nothing under home has changed for a quarter of a
// second, for at most ten. A git that a killed daemon started (`worktree
// add`, in a process group of its own) runs on to its end by design, and
// the TempDir cleanup must not race it: it fails on a directory that git
// fills while it is being removed.
func settle(home string) {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var latest time.Time
		filepath.Walk(home, func(_ string, fi os.FileInfo, err error) error {
			if err == nil && fi.ModTime().After(latest) {
				latest = fi.ModTime()
			}
			return nil
		})
		if time.Since(latest) >= 250*time.Millisecond {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// agentRepo returns a repository whose .jackstay holds workflow wf and the
// fake agent's scripts, by name under .jackstay/fake, and the data
// directory for it, reaped at cleanup.
func agentRepo(t *testing.T, wf string, scripts map[string]string) (home, repo string) {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home = filepath.Join(tmp, "home")
	t.Cleanup(func() { reap(t, home); settle(home) })
	repo = filepath.Join(tmp, "repo")
	os.MkdirAll(filepath.Join(repo, ".jackstay", "fake"), 0o755)
	gitT(t, repo, "init", "-q", "-b", "main", "--template=")
	os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o644)
	os.WriteFile(filepath.Join(repo, ".jackstay", "workflow.json"), []byte(wf), 0o644)
	for name, s := range scripts {
		os.WriteFile(filepath.Join(repo, ".jackstay", "fake", name), []byte(s), 0o644)
	}
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "commit", "-q", "-m", "initial")
	return home, repo
}

// waitRun polls `jackstay status run` until its output holds want.
func waitRun(t *testing.T, home, repo, run, want string) string {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		_, out, _ := jackstay(t, home, repo, nil, "status", run)
		if strings.Contains(out, want) {
			return out
		}
		if time.Now().After(deadline) {
			_, show, _ := jackstay(t, home, repo, nil, "show", run)
			t.Fatalf("run %s never showed %q:\n%s", run, want, show)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The fake agent's scripts of the agent end-to-end tests. The fake agent
// and the tool server it starts are this test binary, so the workflow
// passes JACKSTAY_E2E_MAIN to the run's processes.
const (
	agentSpecScript = `[
  {"tool": {"name": "jackstay_note", "args": {"text": "read the README"}}},
  {"tool": {"name": "jackstay_artifact_write", "args": {"name": "spec", "content": "# Spec\n\nAdd hello.txt saying hello.\n"}}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "wrote the spec"}}}
]`
	agentImplementScript = `[
  {"write_file": {"path": "hello.txt", "content": "hello\n"}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "added hello.txt"}}}
]`
	agentFailScript = `[
  {"tool": {"name": "jackstay_complete", "args": {"status": "failed", "summary": "cannot do it"}}}
]`
)

// Agent stages end to end through the binary and a real daemon: a fake
// agent writes a spec, a gate shows it and is approved with the CLI, a
// second fake agent changes a file, and a command stage checks it. The run
// completes, its branch has the harness commit with the agent's file, and
// verify passes.
func TestEndToEndAgentStages(t *testing.T) {
	home, repo := agentRepo(t, `{"version": 1,
  "env": {"pass": ["JACKSTAY_E2E_MAIN"]},
  "agents": {"bot": {"runner": "fake", "scripts": "fake"}},
  "stages": [
    {"id": "spec", "type": "agent", "agent": "bot", "access": "read", "prompt": "builtin:spec", "produces": ["spec"]},
    {"id": "approve-spec", "type": "gate", "show": ["spec"]},
    {"id": "implement", "type": "agent", "agent": "bot", "access": "write", "prompt": "builtin:implement", "needs": ["spec"]},
    {"id": "verify", "type": "command", "run": ["grep -qx hello hello.txt"], "timeout": "10m"}
]}`, map[string]string{"spec.json": agentSpecScript, "implement.json": agentImplementScript})

	code, out, errOut := jackstay(t, home, repo, nil, "run", "Add hello.txt")
	if code != 0 || !strings.HasPrefix(out, "run_") {
		t.Fatalf("run: %d %q %q", code, out, errOut)
	}
	run := strings.Fields(out)[0]
	waitRun(t, home, repo, run, "waiting on approve-spec.1")

	_, out, _ = jackstay(t, home, repo, nil, "show", run)
	if !strings.Contains(out, "artifact spec (") || !strings.Contains(out, "  | Add hello.txt saying hello.") {
		t.Fatalf("show does not show the spec:\n%s", out)
	}
	if code, out, errOut := jackstay(t, home, repo, nil, "approve", "approve-spec.1", "--run", run); code != 0 || !strings.Contains(out, "approved approve-spec.1") {
		t.Fatalf("approve: %d %q %q", code, out, errOut)
	}
	status := waitRun(t, home, repo, run, "status completed")

	var branch string
	for _, l := range strings.Split(status, "\n") {
		if f := strings.Fields(l); len(f) == 2 && f[0] == "branch" {
			branch = f[1]
		}
	}
	if branch == "" {
		t.Fatalf("no branch in status:\n%s", status)
	}
	if got := gitT(t, repo, "show", branch+":hello.txt"); got != "hello" {
		t.Fatalf("hello.txt on %s: %q", branch, got)
	}
	if files := gitT(t, repo, "diff", "--name-only", "main", branch); files != "hello.txt" {
		t.Fatalf("the branch changes %q, want hello.txt alone", files)
	}
	if code, out, errOut := jackstay(t, home, repo, nil, "verify"); code != 0 || !strings.Contains(out, run+" ok") {
		t.Fatalf("verify: %d %q %q", code, out, errOut)
	}
	_, log, _ := jackstay(t, home, repo, nil, "log", run)
	for _, want := range []string{"attempt.session_bound spec.1.a1", "attempt.tool_answered spec.1.a1", "note.added",
		"artifact.recorded", "attempt.completed implement.1.a1", "stage.succeeded verify.1"} {
		if !strings.Contains(log, want) {
			t.Errorf("the journal has no %q:\n%s", want, log)
		}
	}
	if code, out, _ := jackstay(t, home, repo, nil, "down"); code != 0 || !strings.Contains(out, "stopped") {
		t.Fatalf("down: %d %q", code, out)
	}
}

// An agent that completes failed sends the run back along on_fail, once,
// and then fails it.
func TestEndToEndAgentFails(t *testing.T) {
	home, repo := agentRepo(t, `{"version": 1,
  "env": {"pass": ["JACKSTAY_E2E_MAIN"]},
  "agents": {"bot": {"runner": "fake", "scripts": "fake"}},
  "stages": [
    {"id": "spec", "type": "agent", "agent": "bot", "access": "read", "prompt": "builtin:spec", "produces": ["spec"]},
    {"id": "implement", "type": "agent", "agent": "bot", "access": "write", "prompt": "builtin:implement", "needs": ["spec"], "on_fail": "spec", "max_loops": 1}
]}`, map[string]string{"spec.json": agentSpecScript, "implement.json": agentFailScript})

	code, out, errOut := jackstay(t, home, repo, nil, "run", "Add hello.txt")
	if code != 0 || !strings.HasPrefix(out, "run_") {
		t.Fatalf("run: %d %q %q", code, out, errOut)
	}
	run := strings.Fields(out)[0]
	waitRun(t, home, repo, run, "status failed")
	_, log, _ := jackstay(t, home, repo, nil, "log", run)
	for _, want := range []string{"stage.failed implement.1", "stage.entered spec.2", "stage.failed implement.2", "run.failed"} {
		if !strings.Contains(log, want) {
			t.Errorf("the journal has no %q:\n%s", want, log)
		}
	}
	if !strings.Contains(log, "agent_failed") {
		t.Errorf("no failure of class agent_failed:\n%s", log)
	}
	if code, out, errOut := jackstay(t, home, repo, nil, "verify", run); code != 0 || !strings.Contains(out, run+" ok") {
		t.Fatalf("verify: %d %q %q", code, out, errOut)
	}
	if code, out, _ := jackstay(t, home, repo, nil, "down"); code != 0 || !strings.Contains(out, "stopped") {
		t.Fatalf("down: %d %q", code, out)
	}
}
