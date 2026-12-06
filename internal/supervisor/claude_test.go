package supervisor

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/claudestandin"
	"github.com/ravistakumar/jackstay/internal/shim"
	"github.com/ravistakumar/jackstay/runner"
)

const claudeSession = "11111111-2222-4333-8444-555555555555"

// claudeSetup makes a repository to work in, a home directory for the
// agent and a directory holding the stand-in claude (this test binary,
// linked as "claude"), and returns a claude attempt's spec whose run
// environment has that directory first on PATH and that HOME. The real
// claude is never on that PATH.
func claudeSetup(t *testing.T, s *Supervisor, home string) (spec engine.AttemptSpec, repo, agentHome string) {
	t.Helper()
	repo, agentHome, bin := t.TempDir(), t.TempDir(), t.TempDir()
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	if err := os.Symlink(os.Args[0], filepath.Join(bin, runner.ClaudeBin)); err != nil {
		t.Fatal(err)
	}
	spec = agentSpec(t, s, home, repo, `[]`)
	spec.Runner, spec.Script, spec.Session, spec.Result, spec.Produces = runner.RunnerClaude, "", claudeSession, nil, nil
	spec.Context.Repo = repo
	spec.Policy = &engine.AgentPolicy{Access: "write", Network: "off", BudgetUSD: 200, SpentUSD: 0.5}
	vars, _ := json.Marshal(map[string]string{"PATH": bin + ":/usr/bin:/bin", "HOME": agentHome, envTestMain: "1"})
	if err := os.WriteFile(envFile(home, agentRef.Run), vars, 0o600); err != nil {
		t.Fatal(err)
	}
	return spec, repo, agentHome
}

func readJSONFile(t *testing.T, name string, v any) {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// A claude attempt goes through the real supervisor and shim: its launch
// files name the repository's common git directory, the data directory
// and the agent's home in the sandbox, the budget left after what the
// visit spent, and the tool server; the stand-in completes the stage
// through that server; and none of jackstay's own CLAUDE_* or ANTHROPIC_*
// variables reach it.
func TestClaudeAttemptRuns(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "planted")
	t.Setenv("CLAUDE_CODE_ENTRYPOINT", "planted")
	s, home := newSupervisor(t)
	spec, repo, agentHome := claudeSetup(t, s, home)
	var k sink
	if err := await(t, result(func() error { return s.StartAttempt(context.Background(), agentRef, spec, &k) }), 20*time.Second); err != nil {
		t.Fatal(err)
	}
	dir := AttemptDir(home, agentRef)

	var argv []string
	readJSONFile(t, filepath.Join(dir, claudestandin.ArgvFile), &argv)
	i := slices.Index(argv, "--session-id")
	if i < 0 || argv[i+1] != claudeSession || slices.Contains(argv, "--resume") {
		t.Fatalf("argv %q", argv)
	}
	if i := slices.Index(argv, "--max-budget-usd"); i < 0 || argv[i+1] != "1.5" {
		t.Fatalf("argv %q: want --max-budget-usd 1.5", argv)
	}
	var settings struct {
		Sandbox struct {
			Filesystem struct{ DenyWrite, DenyRead []string }
		}
	}
	readJSONFile(t, filepath.Join(dir, runner.ClaudeSettingsFile), &settings)
	common, _ := filepath.EvalSymlinks(filepath.Join(repo, ".git"))
	fs := settings.Sandbox.Filesystem
	if !slices.Contains(fs.DenyWrite, common) || !slices.Contains(fs.DenyWrite, filepath.Join(repo, ".claude")) {
		t.Fatalf("denyWrite %q, want %s", fs.DenyWrite, common)
	}
	if !slices.Contains(fs.DenyRead, filepath.Join(agentHome, ".ssh")) || !slices.Contains(fs.DenyRead, home) {
		t.Fatalf("denyRead %q, want %s/.ssh and %s", fs.DenyRead, agentHome, home)
	}

	var env []string
	readJSONFile(t, filepath.Join(dir, claudestandin.EnvFile), &env)
	for _, kv := range env {
		if (strings.HasPrefix(kv, "CLAUDE") || strings.HasPrefix(kv, "ANTHROPIC")) && kv != "CLAUDE_CODE_DISABLE_AUTO_MEMORY=1" {
			t.Errorf("the agent saw %s", kv)
		}
	}
	if !slices.Contains(env, "CLAUDE_CODE_DISABLE_AUTO_MEMORY=1") || !slices.Contains(env, "HOME="+agentHome) {
		t.Fatalf("env %q", env)
	}
	if got := readFile(t, filepath.Join(repo, claudestandin.WorkFile)); got == "" {
		t.Fatal("the stand-in wrote nothing")
	}

	if o := k.all()[1]; o.Kind != engine.ObsSessionBound || o.Session != claudeSession {
		t.Fatalf("observations %+v", k.all())
	}
	if tools := k.tools(); len(tools) != 1 || tools[0].Tool != "jackstay_complete" {
		t.Fatalf("tool observations %+v; stderr %s", tools, readFile(t, filepath.Join(dir, shim.StderrFile)))
	}
	end := k.last(t)
	if end.Kind != engine.ObsExited || end.Code != 0 || end.TurnEnded != runner.ReasonOK || end.Usage.CostUSD != 0.25 {
		t.Fatalf("exit %+v", end)
	}
}

// A resumed claude attempt continues the bound session with --resume.
func TestClaudeAttemptResumes(t *testing.T) {
	s, home := newSupervisor(t)
	spec, _, _ := claudeSetup(t, s, home)
	r, err := s.opt.Blobs.PutBytes([]byte(engine.ResumeText(engine.ResumeInterrupted, agentRef.Run, agentRef.Stage, agentRef.Visit)), "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	spec.Resume, spec.ResumePrompt = true, r.SHA256
	var k sink
	if err := await(t, result(func() error { return s.StartAttempt(context.Background(), agentRef, spec, &k) }), 20*time.Second); err != nil {
		t.Fatal(err)
	}
	var argv []string
	readJSONFile(t, filepath.Join(AttemptDir(home, agentRef), claudestandin.ArgvFile), &argv)
	if i := slices.Index(argv, "--resume"); i < 0 || argv[i+1] != claudeSession || slices.Contains(argv, "--session-id") {
		t.Fatalf("argv %q", argv)
	}
	if end := k.last(t); end.TurnEnded != runner.ReasonOK {
		t.Fatalf("exit %+v; stderr %s", end, readFile(t, filepath.Join(AttemptDir(home, agentRef), shim.StderrFile)))
	}
}

// A worktree holding Claude project settings is refused before launch:
// they would load on top of the stage's sandbox.
func TestClaudeAttemptRefusesProjectSettings(t *testing.T) {
	s, home := newSupervisor(t)
	spec, repo, _ := claudeSetup(t, s, home)
	if err := os.MkdirAll(filepath.Join(repo, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".claude", "settings.json"), []byte(`{"disableAllHooks":false}`), 0o644); err != nil {
		t.Fatal(err)
	}
	var k sink
	if err := await(t, result(func() error { return s.StartAttempt(context.Background(), agentRef, spec, &k) }), 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if o := k.last(t); o.Kind != engine.ObsLost || !strings.Contains(o.Reason, ".claude/settings.json") || len(k.all()) != 1 {
		t.Fatalf("observations %+v", k.all())
	}
	if exists(filepath.Join(AttemptDir(home, agentRef), "launch.json")) {
		t.Fatal("launch.json was written")
	}
}
