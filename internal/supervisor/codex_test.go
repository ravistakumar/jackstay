package supervisor

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/codexstandin"
	"github.com/ravistakumar/jackstay/internal/shim"
	"github.com/ravistakumar/jackstay/runner"
)

const codexThread = "019a0000-0000-7000-8000-000000000001"

// codexSetup is claudeSetup for a codex attempt: the stand-in codex (this
// test binary, linked as "codex") is the run's resolved executable, the
// attempt has no session yet (Codex names its own thread), and the
// worktree holds a codex of its own, which must never run.
func codexSetup(t *testing.T, s *Supervisor, home string) (spec engine.AttemptSpec, work, agentHome, planted string) {
	t.Helper()
	spec, work, agentHome, _ = claudeSetup(t, s, home)
	bin := t.TempDir()
	if err := os.Symlink(os.Args[0], filepath.Join(bin, runner.CodexBin)); err != nil {
		t.Fatal(err)
	}
	spec.Runner, spec.Session, spec.Context.RunnerPath = runner.RunnerCodex, "", filepath.Join(bin, runner.CodexBin)
	planted = filepath.Join(t.TempDir(), "planted")
	if err := os.WriteFile(filepath.Join(work, runner.CodexBin), []byte("#!/bin/sh\ntouch '"+planted+"'\nexit 7\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	spec.Policy = &engine.AgentPolicy{Access: "write", Network: "off"}
	return spec, work, agentHome, planted
}

// codexArgv is what the stand-in was started with.
func codexArgv(t *testing.T, dir string) []string {
	t.Helper()
	var argv []string
	readJSONFile(t, filepath.Join(dir, codexstandin.ArgvFile), &argv)
	return argv
}

// A codex attempt goes through the real supervisor and shim: a new thread
// (no resume), in the worktree, under a permissions profile that denies
// the agent's home secrets and the data directory by their real paths and
// keeps the repository's git directory read-only; the stand-in completes
// the stage through the tool server the command line names; the thread it
// reports is bound; its tokens are counted; and none of jackstay's own
// CODEX_*, OPENAI_*, CLAUDE_* or ANTHROPIC_* variables reach it.
func TestCodexAttemptRuns(t *testing.T) {
	for _, k := range []string{"OPENAI_API_KEY", "CODEX_HOME", "CODEX_API_KEY", "ANTHROPIC_API_KEY", "CLAUDE_CODE_ENTRYPOINT"} {
		t.Setenv(k, "planted")
	}
	dataLink := filepath.Join(t.TempDir(), "data-link")
	if err := os.Symlink(t.TempDir(), dataLink); err != nil {
		t.Fatal(err)
	}
	s, home := newSupervisorAt(t, dataLink)
	spec, work, agentHome, planted := codexSetup(t, s, home)
	var k sink
	if err := await(t, result(func() error { return s.StartAttempt(context.Background(), agentRef, spec, &k) }), 20*time.Second); err != nil {
		t.Fatal(err)
	}
	dir := AttemptDir(home, agentRef)
	stderr := readFile(t, filepath.Join(dir, shim.StderrFile))
	if exists(planted) {
		t.Fatal("the worktree's codex ran")
	}
	if o := k.all()[0]; o.Kind != engine.ObsStarted || len(o.Warnings) != 0 {
		t.Fatalf("started %+v: want no warning", o)
	}
	argv := codexArgv(t, dir)
	realWork, _ := filepath.EvalSymlinks(work)
	if argv[0] != "codex" || argv[1] != "exec" || slices.Contains(argv, "resume") || argv[len(argv)-1] != "-" {
		t.Fatalf("argv %q; stderr %s", argv, stderr)
	}
	if i := slices.Index(argv, "-C"); i < 0 || argv[i+1] != realWork {
		t.Fatalf("argv %q: want -C %s", argv, realWork)
	}
	if slices.Contains(argv, "-s") {
		t.Fatalf("argv %q: -s would put the legacy sandbox in place of the profile", argv)
	}
	var table string
	for _, a := range argv {
		if v, ok := strings.CutPrefix(a, "permissions.jackstay.filesystem="); ok {
			table = v
		}
	}
	common, _ := filepath.EvalSymlinks(filepath.Join(spec.Context.Repo, ".git"))
	realHome, _ := filepath.EvalSymlinks(agentHome)
	realSSH, _ := filepath.EvalSymlinks(filepath.Join(agentHome, ".ssh"))
	realKey, _ := filepath.EvalSymlinks(filepath.Join(agentHome, ".ssh", "id_ed25519"))
	realData, _ := filepath.EvalSymlinks(home)
	if realHome == agentHome || realData == home {
		t.Fatalf("the test's paths are not links: %s, %s", agentHome, home)
	}
	for p, access := range map[string]string{
		common: "read", filepath.Join(realWork, ".git"): "read", filepath.Join(realWork, ".codex"): "read",
		filepath.Join(realHome, ".ssh"): "deny", realSSH: "deny", realKey: "deny", realData: "deny",
		filepath.Join(realHome, ".codex"): "deny", filepath.Join(realHome, ".claude"): "deny",
	} {
		if !strings.Contains(table, `"`+p+`"="`+access+`"`) {
			t.Errorf("the filesystem table lacks %s = %s:\n%s", p, access, table)
		}
	}

	// Nothing under ~/.claude is given back: Codex reads no shell snapshot
	// from there.
	if strings.Contains(table, "shell-snapshots") {
		t.Errorf("the filesystem table names shell-snapshots:\n%s", table)
	}

	var env []string
	readJSONFile(t, filepath.Join(dir, codexstandin.EnvFile), &env)
	for _, kv := range env {
		for _, p := range []string{"CODEX", "OPENAI", "CLAUDE", "ANTHROPIC"} {
			if strings.HasPrefix(kv, p) {
				t.Errorf("the agent saw %s", kv)
			}
		}
	}
	if !slices.Contains(env, "HOME="+agentHome) {
		t.Fatalf("env %q", env)
	}
	if got := readFile(t, filepath.Join(work, codexstandin.WorkFile)); got == "" {
		t.Fatal("the stand-in wrote nothing")
	}
	if o := k.all()[1]; o.Kind != engine.ObsSessionBound || !regexp.MustCompile(`^[0-9a-f-]{36}$`).MatchString(o.Session) {
		t.Fatalf("observations %+v; stderr %s", k.all(), stderr)
	}
	if tools := k.tools(); len(tools) != 1 || tools[0].Tool != "jackstay_complete" {
		t.Fatalf("tool observations %+v; stderr %s", tools, stderr)
	}
	end := k.last(t)
	if end.Kind != engine.ObsExited || end.Code != 0 || end.TurnEnded != runner.ReasonOK ||
		end.Usage.InputTokens != 106 || end.Usage.OutputTokens != 20 || end.Usage.CostUSD != 0 {
		t.Fatalf("exit %+v", end)
	}
}

// A resumed codex attempt continues the bound thread: `exec -C <worktree>
// resume ... <thread> -`.
func TestCodexAttemptResumes(t *testing.T) {
	s, home := newSupervisor(t)
	spec, work, _, _ := codexSetup(t, s, home)
	spec.Session, spec.Resume = codexThread, true
	spec.ResumePrompt = mustPut(t, s, engine.ResumeText(engine.ResumeInterrupted, agentRef.Run, agentRef.Stage, agentRef.Visit))
	var k sink
	if err := await(t, result(func() error { return s.StartAttempt(context.Background(), agentRef, spec, &k) }), 20*time.Second); err != nil {
		t.Fatal(err)
	}
	dir := AttemptDir(home, agentRef)
	argv := codexArgv(t, dir)
	realWork, _ := filepath.EvalSymlinks(work)
	n := len(argv)
	if !slices.Equal(argv[:4], []string{"codex", "exec", "-C", realWork}) || argv[4] != "resume" || argv[n-2] != codexThread || argv[n-1] != "-" {
		t.Fatalf("argv %q", argv)
	}
	if end := k.last(t); end.TurnEnded != runner.ReasonOK {
		t.Fatalf("exit %+v; stderr %s", end, readFile(t, filepath.Join(dir, shim.StderrFile)))
	}
	// The thread was bound before this turn: the stream's is the same one.
	if o := k.all()[1]; o.Kind != engine.ObsSessionBound || o.Session != codexThread {
		t.Fatalf("observations %+v", k.all())
	}
}

// Codex says a thread it does not have on stderr alone, and exits 1 with
// nothing on stdout: the turn's end is read from the end of stderr.log,
// and read the same by a later daemon.
func TestCodexResumeUnknownThread(t *testing.T) {
	s, home := newSupervisor(t)
	spec, _, _, _ := codexSetup(t, s, home)
	spec.Session, spec.Resume = codexstandin.UnknownThread, true
	spec.ResumePrompt = mustPut(t, s, engine.ResumeText(engine.ResumeInterrupted, agentRef.Run, agentRef.Stage, agentRef.Visit))
	var k sink
	if err := await(t, result(func() error { return s.StartAttempt(context.Background(), agentRef, spec, &k) }), 20*time.Second); err != nil {
		t.Fatal(err)
	}
	if end := k.last(t); end.Kind != engine.ObsExited || end.Code != 1 || end.TurnEnded != runner.ReasonResumeUnavailable {
		t.Fatalf("exit %+v; stderr %s", end, readFile(t, filepath.Join(AttemptDir(home, agentRef), shim.StderrFile)))
	}
	var k2 sink
	if err := await(t, result(func() error { return s.Reattach(context.Background(), agentRef, spec, engine.Cursor{}, &k2) }), 20*time.Second); err != nil {
		t.Fatal(err)
	}
	if end := k2.last(t); end.Kind != engine.ObsExited || end.TurnEnded != runner.ReasonResumeUnavailable {
		t.Fatalf("after a reattach: %+v", end)
	}
}

// The end of stderr.log is read only from a regular file, and only its
// last runner.MaxExitStderr bytes.
func TestStderrTail(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, shim.StderrFile)
	if got := stderrTail(dir, nil); got != "" {
		t.Fatalf("no file: %q", got)
	}
	if err := os.WriteFile(name, []byte(strings.Repeat("a", runner.MaxExitStderr)+"the end\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := stderrTail(dir, nil); len(got) != runner.MaxExitStderr || !strings.HasSuffix(got, "the end\n") {
		t.Fatalf("tail of %d bytes ending %q", len(got), got[len(got)-10:])
	}
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("no rollout found for thread id x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, name); err != nil {
		t.Fatal(err)
	}
	if got := stderrTail(dir, nil); got != "" {
		t.Fatalf("read through a link: %q", got)
	}
}

// A .codex or .agents in the worktree is refused before every launch.
func TestCodexAttemptRefusesRepoConfig(t *testing.T) {
	s, home := newSupervisor(t)
	spec, work, _, _ := codexSetup(t, s, home)
	if err := os.MkdirAll(filepath.Join(work, "pkg", ".agents", "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	var k sink
	if err := await(t, result(func() error { return s.StartAttempt(context.Background(), agentRef, spec, &k) }), 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if o := k.last(t); o.Kind != engine.ObsLost || !o.CannotStart || !strings.Contains(o.Reason, "the worktree has "+filepath.Join("pkg", ".agents")) || len(k.all()) != 1 {
		t.Fatalf("observations %+v", k.all())
	}
	if exists(filepath.Join(AttemptDir(home, agentRef), shim.LaunchFile)) {
		t.Fatal("launch.json was written")
	}
}

// Codex reports no cost and takes no cap: a stage with a budget runs, its
// budget unenforced, and its start says so, again after a reattach. A
// runner that caps itself (Claude) gets no such warning.
func TestBudgetUnenforcedWarns(t *testing.T) {
	s, home := newSupervisor(t)
	spec, _, _, _ := codexSetup(t, s, home)
	spec.Policy.BudgetUSD = 5
	var k sink
	if err := await(t, result(func() error { return s.StartAttempt(context.Background(), agentRef, spec, &k) }), 20*time.Second); err != nil {
		t.Fatal(err)
	}
	check := func(what string, k *sink) {
		t.Helper()
		o := k.all()[0]
		if o.Kind != engine.ObsStarted || len(o.Warnings) != 1 || !strings.Contains(o.Warnings[0], "budget_usd") || !strings.Contains(o.Warnings[0], "not enforced") {
			t.Fatalf("%s: started %+v, want one warning that the budget is not enforced", what, o)
		}
	}
	check("start", &k)
	if end := k.last(t); end.Kind != engine.ObsExited || end.TurnEnded != runner.ReasonOK {
		t.Fatalf("the attempt did not run: %+v", k.all())
	}
	var k2 sink
	if err := await(t, result(func() error { return s.Reattach(context.Background(), agentRef, spec, engine.Cursor{}, &k2) }), 20*time.Second); err != nil {
		t.Fatal(err)
	}
	check("reattach", &k2)
}
