package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// claudeSetup makes a repository and a linked worktree of it to work in
// (jackstay's worktrees are linked: their .git is a gitfile), a home
// directory for the agent and a directory holding the stand-in claude
// (this test binary, linked as "claude"), and returns a claude attempt's
// spec that names that claude as the run's resolved executable, with that
// HOME. The run's PATH starts with "." and the worktree holds a claude of
// its own, which must never run: it would leave the file planted. The
// real claude is never on that PATH.
func claudeSetup(t *testing.T, s *Supervisor, home string) (spec engine.AttemptSpec, work, agentHome, planted string) {
	t.Helper()
	repo, bin := t.TempDir(), t.TempDir()
	work = filepath.Join(t.TempDir(), "wt")
	// The agent's HOME is a link, as a symlinked home directory would be,
	// and its ~/.ssh a link too, as a dotfile manager makes it.
	agentHome = filepath.Join(t.TempDir(), "home-link")
	if err := os.Symlink(t.TempDir(), agentHome); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(agentHome, ".ssh")); err != nil {
		t.Fatal(err)
	}
	// And a key inside it a link to a file kept elsewhere.
	key := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(key, []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(key, filepath.Join(agentHome, ".ssh", "id_ed25519")); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q", repo},
		{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "x"},
		{"-C", repo, "worktree", "add", "-q", work}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %q: %v: %s", args, err, out)
		}
	}
	if err := os.Symlink(os.Args[0], filepath.Join(bin, runner.ClaudeBin)); err != nil {
		t.Fatal(err)
	}
	spec = agentSpec(t, s, home, work, `[]`)
	spec.Runner, spec.Script, spec.Session, spec.Result, spec.Produces = runner.RunnerClaude, "", claudeSession, nil, nil
	spec.Context.Repo, spec.Context.RunnerPath = repo, filepath.Join(bin, runner.ClaudeBin)
	planted = filepath.Join(t.TempDir(), "planted")
	if err := os.WriteFile(filepath.Join(work, runner.ClaudeBin), []byte("#!/bin/sh\ntouch '"+planted+"'\nexit 7\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	spec.Policy = &engine.AgentPolicy{Access: "write", Network: "off", BudgetUSD: 200, SpentUSD: 0.5}
	vars, _ := json.Marshal(map[string]string{"PATH": ".:/usr/bin:/bin", "HOME": agentHome, envTestMain: "1"})
	if err := os.WriteFile(envFile(home, agentRef.Run), vars, 0o600); err != nil {
		t.Fatal(err)
	}
	return spec, work, agentHome, planted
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
	// The data directory is a link the test makes itself, so that its real
	// path differs from its name on every system (a temporary directory is
	// under a linked /var on macOS, but not on Linux).
	dataLink := filepath.Join(t.TempDir(), "data-link")
	if err := os.Symlink(t.TempDir(), dataLink); err != nil {
		t.Fatal(err)
	}
	s, home := newSupervisorAt(t, dataLink)
	spec, work, agentHome, planted := claudeSetup(t, s, home)
	var k sink
	if err := await(t, result(func() error { return s.StartAttempt(context.Background(), agentRef, spec, &k) }), 20*time.Second); err != nil {
		t.Fatal(err)
	}
	dir := AttemptDir(home, agentRef)
	if exists(planted) {
		t.Fatal("the worktree's claude ran")
	}
	if o := k.all()[0]; o.Kind != engine.ObsStarted || len(o.Warnings) != 0 || exists(filepath.Join(dir, WarningsFile)) {
		t.Fatalf("started %+v: want no warning for small home secrets", o)
	}
	var l shim.Launch
	if err := shim.ReadJSON(filepath.Join(dir, shim.LaunchFile), &l); err != nil {
		t.Fatal(err)
	}
	if l.Argv[0] != spec.Context.RunnerPath {
		t.Fatalf("launched %q, want the resolved %s", l.Argv[0], spec.Context.RunnerPath)
	}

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
			Filesystem struct{ DenyWrite, DenyRead, AllowRead []string }
		}
	}
	readJSONFile(t, filepath.Join(dir, runner.ClaudeSettingsFile), &settings)
	common, _ := filepath.EvalSymlinks(filepath.Join(spec.Context.Repo, ".git"))
	fs := settings.Sandbox.Filesystem
	// Every sandbox path is the real one, links resolved, so that a deny
	// never misses under a linked HOME, data directory or worktree.
	realWork, _ := filepath.EvalSymlinks(work)
	realHome, _ := filepath.EvalSymlinks(agentHome)
	realSSH, _ := filepath.EvalSymlinks(filepath.Join(agentHome, ".ssh"))
	realKey, _ := filepath.EvalSymlinks(filepath.Join(agentHome, ".ssh", "id_ed25519"))
	realData, _ := filepath.EvalSymlinks(home)
	if realHome == agentHome || realData == home {
		t.Fatalf("the test's paths are not links: %s, %s", agentHome, home)
	}
	for _, p := range []string{common, filepath.Join(realWork, ".git"), filepath.Join(realWork, ".claude")} {
		if !slices.Contains(fs.DenyWrite, p) {
			t.Fatalf("denyWrite %q lacks %s", fs.DenyWrite, p)
		}
	}
	// ~/.ssh where it is named and where its link leads, and the key
	// inside it where its own link leads.
	for _, p := range []string{filepath.Join(realHome, ".ssh"), realSSH, realKey, realData} {
		if !slices.Contains(fs.DenyRead, p) {
			t.Fatalf("denyRead %q lacks %s", fs.DenyRead, p)
		}
	}
	if !slices.Contains(fs.AllowRead, filepath.Join(realHome, ".claude", "shell-snapshots")) {
		t.Fatalf("allowRead %q", fs.AllowRead)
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
	if got := readFile(t, filepath.Join(work, claudestandin.WorkFile)); got == "" {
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
	spec, _, _, _ := claudeSetup(t, s, home)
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

// A .claude in the worktree is refused before every launch: one the agent
// wrote during its turn keeps the resume from starting, and the run fails
// rather than handing the next invocation what it wrote.
func TestClaudeAttemptRefusesDotClaude(t *testing.T) {
	s, home := newSupervisor(t)
	spec, work, _, _ := claudeSetup(t, s, home)
	spec.Prompt = mustPut(t, s, "Do it.\n"+claudestandin.WriteDotClaudeMarker+"\n")
	var k sink
	if err := await(t, result(func() error { return s.StartAttempt(context.Background(), agentRef, spec, &k) }), 20*time.Second); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(work, ".claude", "commands", "x.md")) {
		t.Fatal("the stand-in wrote no .claude")
	}
	r, err := s.opt.Blobs.PutBytes([]byte(engine.ResumeText(engine.ResumeInterrupted, agentRef.Run, agentRef.Stage, agentRef.Visit)), "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	next := agentRef
	next.N = 2
	spec.Resume, spec.ResumePrompt = true, r.SHA256
	var k2 sink
	if err := await(t, result(func() error { return s.StartAttempt(context.Background(), next, spec, &k2) }), 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if o := k2.last(t); o.Kind != engine.ObsLost || !o.CannotStart || !strings.Contains(o.Reason, "the worktree has .claude") || len(k2.all()) != 1 {
		t.Fatalf("observations %+v", k2.all())
	}
	if exists(filepath.Join(AttemptDir(home, next), shim.LaunchFile)) {
		t.Fatal("launch.json was written")
	}
}

// A worktree whose .git gitfile no longer names the run's own
// administrative directory (an agent rewrote it to point at a git
// directory of its own, whose config git started in the worktree would
// obey) is refused before the launch: Claude runs git there at startup,
// outside its sandbox.
func TestClaudeAttemptRefusesARewrittenGitfile(t *testing.T) {
	s, home := newSupervisor(t)
	spec, work, _, _ := claudeSetup(t, s, home)
	fake := filepath.Join(work, "fake")
	if out, err := exec.Command("git", "init", "-q", fake).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(work, ".git"), []byte("gitdir: "+filepath.Join(fake, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var k sink
	if err := await(t, result(func() error { return s.StartAttempt(context.Background(), agentRef, spec, &k) }), 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if o := k.last(t); o.Kind != engine.ObsLost || !o.CannotStart || !strings.Contains(o.Reason, filepath.Join(fake, ".git")) || len(k.all()) != 1 {
		t.Fatalf("observations %+v", k.all())
	}
	if exists(filepath.Join(AttemptDir(home, agentRef), shim.LaunchFile)) {
		t.Fatal("launch.json was written")
	}
}

func mustPut(t *testing.T, s *Supervisor, text string) string {
	t.Helper()
	r, err := s.opt.Blobs.PutBytes([]byte(text), "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	return r.SHA256
}

// Home secrets are resolved only for a sandbox: an access: full attempt
// starts even when one cannot be resolved (here a link loop at ~/.ssh),
// which refuses a sandboxed attempt, naming it.
func TestClaudeHomeSecretsOnlyForSandbox(t *testing.T) {
	for _, access := range []string{"full", "write"} {
		t.Run(access, func(t *testing.T) {
			s, home := newSupervisor(t)
			spec, _, agentHome, _ := claudeSetup(t, s, home)
			ssh := filepath.Join(agentHome, ".ssh")
			if err := os.Remove(ssh); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(".ssh-b", ssh); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(".ssh", filepath.Join(agentHome, ".ssh-b")); err != nil {
				t.Fatal(err)
			}
			spec.Policy.Access = access
			var k sink
			if err := await(t, result(func() error { return s.StartAttempt(context.Background(), agentRef, spec, &k) }), 20*time.Second); err != nil {
				t.Fatal(err)
			}
			o := k.last(t)
			if access == "full" && (o.Kind != engine.ObsExited || o.TurnEnded != runner.ReasonOK) {
				t.Fatalf("full: %+v", k.all())
			}
			if access == "write" && (o.Kind != engine.ObsLost || !o.CannotStart || !strings.Contains(o.Reason, ".ssh")) {
				t.Fatalf("write: %+v", k.all())
			}
		})
	}
}

// A home secret whose resolution stops behind a link (here ~/.config, a
// link to another directory, with git under it mode 000) refuses the
// attempt, naming the link, rather than being skipped. (Into the worktree,
// the worktree check refuses the unreadable directory first.)
func TestClaudeHomeSecretBehindLink(t *testing.T) {
	s, home := newSupervisor(t)
	spec, _, agentHome, _ := claudeSetup(t, s, home)
	elsewhere := t.TempDir()
	git := filepath.Join(elsewhere, "conf", "git")
	if err := os.MkdirAll(git, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(git, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(git, 0o755) })
	if err := os.Symlink(filepath.Join(elsewhere, "conf"), filepath.Join(agentHome, ".config")); err != nil {
		t.Fatal(err)
	}
	var k sink
	if err := await(t, result(func() error { return s.StartAttempt(context.Background(), agentRef, spec, &k) }), 20*time.Second); err != nil {
		t.Fatal(err)
	}
	if o := k.last(t); o.Kind != engine.ObsLost || !o.CannotStart || !strings.Contains(o.Reason, ".config") || !strings.Contains(o.Reason, "link") {
		t.Fatalf("observations %+v", k.all())
	}
}

// A home secret directory too big to search whole for links does not stop
// the attempt: it starts, and its start is reported with a warning that
// names the directory, again after a reattach (the engine may not have
// journaled the first).
func TestClaudeHomeSecretWalkCutShortWarns(t *testing.T) {
	s, home := newSupervisor(t)
	spec, _, agentHome, _ := claudeSetup(t, s, home)
	for i := range runner.HomeWalkDirs + 1 {
		if err := os.MkdirAll(filepath.Join(agentHome, ".claude", "projects", fmt.Sprintf("p%d", i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var k sink
	if err := await(t, result(func() error { return s.StartAttempt(context.Background(), agentRef, spec, &k) }), 20*time.Second); err != nil {
		t.Fatal(err)
	}
	realHome, err := filepath.EvalSymlinks(agentHome)
	if err != nil {
		t.Fatal(err)
	}
	check := func(what string, k *sink) {
		t.Helper()
		o := k.all()[0]
		if o.Kind != engine.ObsStarted || len(o.Warnings) != 1 || !strings.Contains(o.Warnings[0], filepath.Join(realHome, ".claude")+" has more than") {
			t.Fatalf("%s: started %+v, want one warning naming ~/.claude", what, o)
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

// setRunEnv adds kv to the run's captured environment.
func setRunEnv(t *testing.T, home string, kv map[string]string) {
	t.Helper()
	env := map[string]string{}
	readJSONFile(t, envFile(home, agentRef.Run), &env)
	for k, v := range kv {
		env[k] = v
	}
	b, _ := json.Marshal(env)
	if err := os.WriteFile(envFile(home, agentRef.Run), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// The run's captured TMPDIR, resolved, is temp space the agent's sandbox
// lets it write (a GOCACHE the workflow passes may point there); one that
// lies in the data directory is left out, with a launch warning. (One that
// holds the data directory refuses the launch: TestClaudeLaunchRefusesWhatAnAgentCouldWrite.)
func TestClaudeTempDir(t *testing.T) {
	t.Run("writable", func(t *testing.T) {
		s, home := newSupervisor(t)
		spec, _, _, _ := claudeSetup(t, s, home)
		tmp := filepath.Join(t.TempDir(), "tmp-link")
		if err := os.Symlink(t.TempDir(), tmp); err != nil {
			t.Fatal(err)
		}
		setRunEnv(t, home, map[string]string{"TMPDIR": tmp + "/"})
		var k sink
		if err := await(t, result(func() error { return s.StartAttempt(context.Background(), agentRef, spec, &k) }), 20*time.Second); err != nil {
			t.Fatal(err)
		}
		var settings struct {
			Sandbox struct{ Filesystem struct{ AllowWrite []string } }
		}
		readJSONFile(t, filepath.Join(AttemptDir(home, agentRef), runner.ClaudeSettingsFile), &settings)
		real, _ := filepath.EvalSymlinks(tmp)
		if got := settings.Sandbox.Filesystem.AllowWrite; !slices.Equal(got, []string{real}) {
			t.Fatalf("allowWrite %q, want [%s]", got, real)
		}
		if o := k.all()[0]; len(o.Warnings) != 0 {
			t.Fatalf("warnings %q", o.Warnings)
		}
	})
	t.Run("lies in the data directory", func(t *testing.T) {
		s, home := newSupervisor(t)
		spec, _, _, _ := claudeSetup(t, s, home)
		if err := os.MkdirAll(filepath.Join(home, "tmp"), 0o700); err != nil {
			t.Fatal(err)
		}
		setRunEnv(t, home, map[string]string{"TMPDIR": filepath.Join(home, "tmp")})
		var k sink
		if err := await(t, result(func() error { return s.StartAttempt(context.Background(), agentRef, spec, &k) }), 20*time.Second); err != nil {
			t.Fatal(err)
		}
		if b := readFile(t, filepath.Join(AttemptDir(home, agentRef), runner.ClaudeSettingsFile)); strings.Contains(b, "allowWrite") {
			t.Fatalf("settings allow writing TMPDIR:\n%s", b)
		}
		if o := k.all()[0]; o.Kind != engine.ObsStarted || len(o.Warnings) != 1 || !strings.Contains(o.Warnings[0], "TMPDIR") {
			t.Fatalf("started %+v, want one warning about TMPDIR", o)
		}
	})
}

// Claude Code's own .claude/.cc-writes, made during a turn, does not keep
// the resume from starting.
func TestClaudeAttemptResumesWithOwnDir(t *testing.T) {
	s, home := newSupervisor(t)
	spec, work, _, _ := claudeSetup(t, s, home)
	if err := os.MkdirAll(filepath.Join(work, runner.ClaudeOwnDir), 0o700); err != nil {
		t.Fatal(err)
	}
	r, err := s.opt.Blobs.PutBytes([]byte(engine.ResumeText(engine.ResumeInterrupted, agentRef.Run, agentRef.Stage, agentRef.Visit)), "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	spec.Resume, spec.ResumePrompt = true, r.SHA256
	var k sink
	if err := await(t, result(func() error { return s.StartAttempt(context.Background(), agentRef, spec, &k) }), 20*time.Second); err != nil {
		t.Fatal(err)
	}
	if end := k.last(t); end.Kind != engine.ObsExited || end.TurnEnded != runner.ReasonOK {
		t.Fatalf("observations %+v", k.all())
	}
}

// What runs outside the sandbox must not lie where a sandboxed agent may
// write: before every launch, an attempt is refused, naming the directory,
// when the data directory lies in the run's TMPDIR, or when jackstay's own
// executable (the tool server) or the agent CLI does.
func TestClaudeLaunchRefusesWhatAnAgentCouldWrite(t *testing.T) {
	for _, tc := range []struct {
		name string
		tmp  func(t *testing.T, home string, spec engine.AttemptSpec) string // the run's TMPDIR
		want string
	}{
		{"the data directory in TMPDIR", func(t *testing.T, home string, _ engine.AttemptSpec) string { return filepath.Dir(home) },
			"the data directory "},
		{"jackstay in TMPDIR", func(t *testing.T, _ string, _ engine.AttemptSpec) string { return filepath.Dir(os.Args[0]) },
			"jackstay's own executable "},
		{"claude in TMPDIR", func(t *testing.T, _ string, spec engine.AttemptSpec) string {
			return filepath.Dir(spec.Context.RunnerPath)
		},
			"claude "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, home := newSupervisor(t)
			spec, _, _, _ := claudeSetup(t, s, home)
			tmp := tc.tmp(t, home, spec)
			setRunEnv(t, home, map[string]string{"TMPDIR": tmp})
			var k sink
			if err := await(t, result(func() error { return s.StartAttempt(context.Background(), agentRef, spec, &k) }), 10*time.Second); err != nil {
				t.Fatal(err)
			}
			if o := k.last(t); o.Kind != engine.ObsLost || !o.CannotStart || !strings.Contains(o.Reason, tc.want) ||
				!strings.Contains(o.Reason, "a sandboxed agent may be able to write") || len(k.all()) != 1 {
				t.Fatalf("observations %+v", k.all())
			}
			if exists(filepath.Join(AttemptDir(home, agentRef), shim.LaunchFile)) {
				t.Fatal("launch.json was written")
			}
		})
	}
}

// The agent CLI's PATH loses every directory that lies, or leads through a
// link, in the run's TMPDIR (a version manager's per-shell bin, say):
// the CLI runs outside its sandbox and looks programs up there. The
// launch says so in a warning.
func TestClaudePathLeavesOutWhatAnAgentCouldWrite(t *testing.T) {
	s, home := newSupervisor(t)
	spec, _, _, _ := claudeSetup(t, s, home)
	tmp := t.TempDir()
	shellBin := filepath.Join(tmp, "shell", "bin")
	if err := os.MkdirAll(shellBin, 0o755); err != nil {
		t.Fatal(err)
	}
	via := filepath.Join(t.TempDir(), "via")
	if err := os.Symlink(shellBin, via); err != nil {
		t.Fatal(err)
	}
	setRunEnv(t, home, map[string]string{"TMPDIR": tmp, "PATH": shellBin + ":/usr/bin:" + via + ":/bin"})
	var k sink
	if err := await(t, result(func() error { return s.StartAttempt(context.Background(), agentRef, spec, &k) }), 20*time.Second); err != nil {
		t.Fatal(err)
	}
	o := k.all()[0]
	if o.Kind != engine.ObsStarted || len(o.Warnings) != 1 || !strings.Contains(o.Warnings[0], shellBin) || !strings.Contains(o.Warnings[0], via) {
		t.Fatalf("started %+v, want one warning naming both PATH entries", o)
	}
	var env []string
	readJSONFile(t, filepath.Join(AttemptDir(home, agentRef), claudestandin.EnvFile), &env)
	if !slices.Contains(env, "PATH=/usr/bin:/bin") {
		t.Fatalf("the agent's environment %q, want PATH=/usr/bin:/bin", env)
	}
}

// The agent's PATH is always set explicitly, from the PATH the agent would
// otherwise get: with no env.json that is the one the shim passes on, this
// process's, which is sanitised too. A PATH none of whose entries is left
// refuses the launch rather than handing over an empty or unsafe one.
func TestClaudePathAlwaysSanitised(t *testing.T) {
	prepare := func(t *testing.T, s *Supervisor, home string, spec engine.AttemptSpec) (shim.Launch, error) {
		t.Helper()
		dir := AttemptDir(home, agentRef)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		return s.prepareAgent(agentRef, spec, dir)
	}
	t.Run("every entry left out", func(t *testing.T) {
		s, home := newSupervisor(t)
		spec, _, _, _ := claudeSetup(t, s, home)
		tmp := t.TempDir()
		setRunEnv(t, home, map[string]string{"TMPDIR": tmp, "PATH": filepath.Join(tmp, "bin") + ":" + filepath.Join(tmp, "other")})
		if _, err := prepare(t, s, home, spec); !errors.Is(err, errNoStart) || !strings.Contains(err.Error(), "no entry of the agent's PATH") {
			t.Fatalf("prepareAgent: %v, want a refusal", err)
		}
	})
	t.Run("no env.json", func(t *testing.T) {
		s, home := newSupervisor(t)
		spec, _, _, _ := claudeSetup(t, s, home)
		if err := os.Remove(envFile(home, agentRef.Run)); err != nil {
			t.Fatal(err)
		}
		inData := filepath.Join(home, "bin")
		t.Setenv("PATH", inData+":/usr/bin:/bin")
		l, err := prepare(t, s, home, spec)
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := l.EnvSet["PATH"]; !ok || got != "/usr/bin:/bin" {
			t.Fatalf("env_set PATH %q (%v), want /usr/bin:/bin", got, ok)
		}
	})
	t.Run("nothing left out", func(t *testing.T) {
		s, home := newSupervisor(t)
		spec, _, _, _ := claudeSetup(t, s, home)
		l, err := prepare(t, s, home, spec)
		if err != nil {
			t.Fatal(err)
		}
		if got := l.EnvSet["PATH"]; got != "/usr/bin:/bin" {
			t.Fatalf("env_set PATH %q, want /usr/bin:/bin", got)
		}
	})
}
