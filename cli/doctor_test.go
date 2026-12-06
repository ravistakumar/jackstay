package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/internal/standin"
)

// agentStandIn writes a script called name in bin that records its
// arguments and its stdin beside itself and prints out.
func agentStandIn(t *testing.T, bin, name, out string) {
	t.Helper()
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" >> " + filepath.Join(bin, name+".args") + "\n" +
		"cat >> " + filepath.Join(bin, name+".stdin") + "\n" +
		"printf '" + out + "'\n"
	if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// doctorEnv is testEnv with PATH holding bin first (then a PATH with no
// agent CLI of the machine's) and HOME a new empty directory.
func doctorEnv(t *testing.T, home, dir, bin string) Env {
	t.Helper()
	env, _, _ := testEnv(t, home, dir)
	userHome := t.TempDir()
	vars := map[string]string{"PATH": bin + string(os.PathListSeparator) + standin.PathWithoutAgents(), "HOME": userHome}
	env.Getenv = func(k string) string { return vars[k] }
	env.Environ = func() []string { return environOf(vars) }
	env.Version = "v9.9.9-test"
	return env
}

// lineOf returns the line of doctor's text output that names name, or "".
func lineOf(out, name string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, name) && !strings.HasPrefix(l, "      fix:") {
			return l
		}
	}
	return ""
}

// doctor reports git, jackstay, the data dir and each agent CLI; it runs
// each agent CLI with --version alone (no prompt, no session), starts no
// daemon, and fails on nothing here.
func TestDoctor(t *testing.T) {
	home := newHome(t)
	bin := t.TempDir()
	agentStandIn(t, bin, "claude", `2.1.330 (Claude Code)\n`)
	agentStandIn(t, bin, "codex", `codex-cli 0.150.2\n`)
	env := doctorEnv(t, home, t.TempDir(), bin)
	r := cliRun(t, env, "doctor")
	if r.code != ExitOK {
		t.Fatalf("doctor: exit %d\n%s%s", r.code, r.out, r.errOut)
	}
	for _, want := range []struct{ name, status, text string }{
		{"jackstay", "ok", "v9.9.9-test"},
		{"git", "ok", "2.40 or later"},
		{"data dir", "ok", home},
		{"daemon", "ok", "not running"},
		{"claude", "ok", "2.1.330, in the tested range 2.1.x (tested with 2.1.326)"},
		{"codex", "warn", "0.150.2, outside the tested range 0.167.x (tested with 0.167.0)"},
		{"logins", "info", "not checked"},
	} {
		l := lineOf(r.out, " "+want.name+" ")
		if !strings.HasPrefix(l, want.status) || !strings.Contains(l, want.text) {
			t.Errorf("want a %s line for %s with %q, got %q\n%s", want.status, want.name, want.text, l, r.out)
		}
	}
	if l := lineOf(r.out, "temp"); !strings.HasPrefix(l, "warn") {
		t.Errorf("a data dir in the temp directory is not warned of: %q\n%s", l, r.out)
	}
	for _, name := range []string{"claude", "codex"} {
		args, _ := os.ReadFile(filepath.Join(bin, name+".args"))
		if string(args) != "--version\n" {
			t.Errorf("%s was run with %q, want --version alone", name, args)
		}
		if in, _ := os.ReadFile(filepath.Join(bin, name+".stdin")); len(in) != 0 {
			t.Errorf("%s was given a prompt: %q", name, in)
		}
	}
	if held, _, _ := journal.ProbeLock(home); held {
		t.Fatal("doctor started the daemon")
	}
	if _, err := os.Stat(filepath.Join(home, "inbox")); err == nil {
		t.Fatal("doctor sent a command")
	}

	r = cliRun(t, env, "doctor", "--json")
	if r.code != ExitOK {
		t.Fatalf("doctor --json: exit %d\n%s%s", r.code, r.out, r.errOut)
	}
	var checks []doctorCheck
	decodeJSON(t, r.out, &checks)
	found := false
	for _, c := range checks {
		if c.Name == "codex" {
			found = true
			if c.Status != "warn" || c.Version != "0.150.2" || c.Path != filepath.Join(bin, "codex") || c.Fix == "" {
				t.Fatalf("codex check %+v", c)
			}
		}
	}
	if !found {
		t.Fatalf("no codex check in %s", r.out)
	}
}

// A line that fails makes doctor exit 1: here an agent CLI whose version
// cannot be read, and a data dir that is a file.
func TestDoctorFails(t *testing.T) {
	bin := t.TempDir()
	agentStandIn(t, bin, "claude", `oops\n`)
	home := filepath.Join(t.TempDir(), "notadir")
	if err := os.WriteFile(home, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	env := doctorEnv(t, home, t.TempDir(), bin)
	r := cliRun(t, env, "doctor")
	if r.code != ExitError {
		t.Fatalf("doctor: exit %d, want 1\n%s", r.code, r.out)
	}
	if l := lineOf(r.out, " claude "); !strings.HasPrefix(l, "fail") {
		t.Fatalf("claude line %q\n%s", l, r.out)
	}
	if l := lineOf(r.out, " data dir "); !strings.HasPrefix(l, "fail") {
		t.Fatalf("data dir line %q\n%s", l, r.out)
	}
	if l := lineOf(r.out, " codex "); !strings.HasPrefix(l, "warn") || !strings.Contains(l, "not installed") {
		t.Fatalf("codex line %q\n%s", l, r.out)
	}
}

// A daemon.err left by a failed start is shown; `stopped` is said.
func TestDoctorDaemonErr(t *testing.T) {
	home := newHome(t)
	os.WriteFile(filepath.Join(home, "daemon.err"), []byte("daemon: the ledger is \x1b[31mbroken\n"), 0o600)
	os.WriteFile(filepath.Join(home, StoppedFile), nil, 0o600)
	env := doctorEnv(t, home, t.TempDir(), t.TempDir())
	var r result
	for _, tty := range []bool{true, false} {
		env.TTY = tty
		r = cliRun(t, env, "doctor")
		l := lineOf(r.out, "daemon.err")
		if !strings.HasPrefix(l, "warn") || !strings.Contains(l, `the ledger is \x1b[31mbroken`) {
			t.Fatalf("tty %v: daemon.err line %q\n%s", tty, l, r.out)
		}
	}
	if !strings.Contains(r.out, "jackstay down") {
		t.Fatalf("stopped not said:\n%s", r.out)
	}
	// --json carries the text through the same filter: a reader that
	// decodes the JSON and prints it gets no escape sequence either.
	r = cliRun(t, env, "doctor", "--json")
	var checks []doctorCheck
	decodeJSON(t, r.out, &checks)
	for _, k := range checks {
		if strings.ContainsRune(k.Detail+k.Fix+k.Path+k.Version, 0x1b) {
			t.Fatalf("--json passes an escape through: %+v", k)
		}
	}
	if !strings.Contains(r.out, `the ledger is \\x1b[31mbroken`) {
		t.Fatalf("--json does not show the escape made visible:\n%s", r.out)
	}
}

// In a repository: the workflow is read and checked, each agent's runner
// is installed or falls back, and the committed tree is checked as an
// agent stage's worktree would be (an untracked .codex is not in a run's
// worktree; a committed .claude is). Claude reading no CLAUDE.md is said.
func TestDoctorRepo(t *testing.T) {
	home := newHome(t)
	bin := t.TempDir()
	agentStandIn(t, bin, "claude", `2.1.326 (Claude Code)\n`)
	wf := `{"version": 1, "agents": {"builder": {"runner": "claude"}, "reviewer": {"runner": "codex", "fallback": "claude"}},
 "stages": [
  {"id": "spec", "type": "agent", "access": "read", "prompt": "prompts/spec.md"},
  {"id": "review", "type": "agent", "agent": "reviewer", "access": "read", "prompt": "prompts/spec.md"}
 ], "defaults": {"agent": "builder"}}`
	repo := initRepo(t, wf)
	os.MkdirAll(filepath.Join(repo, ".jackstay", "prompts"), 0o755)
	os.WriteFile(filepath.Join(repo, ".jackstay", "prompts", "spec.md"), []byte("write the spec\n"), 0o644)
	os.WriteFile(filepath.Join(repo, "CLAUDE.md"), []byte("be nice\n"), 0o644)
	os.MkdirAll(filepath.Join(repo, ".codex"), 0o755)
	os.WriteFile(filepath.Join(repo, ".codex", "config.toml"), nil, 0o644)
	env := doctorEnv(t, home, repo, bin)
	r := cliRun(t, env, "doctor")
	if r.code != ExitOK {
		t.Fatalf("doctor: exit %d\n%s", r.code, r.out)
	}
	for _, want := range []struct{ name, status, text string }{
		{"workflow", "ok", "workflow.json: 2 stages"},
		{"agent builder", "ok", "claude"},
		{"agent reviewer", "warn", "falls back to claude"},
		{"worktree (claude)", "ok", "checked again"},
		{"CLAUDE.md", "info", "not read"},
	} {
		l := lineOf(r.out, " "+want.name+" ")
		if !strings.HasPrefix(l, want.status) || !strings.Contains(l, want.text) {
			t.Errorf("want a %s line for %s with %q, got %q\n%s", want.status, want.name, want.text, l, r.out)
		}
	}

	os.MkdirAll(filepath.Join(repo, "docs", ".claude"), 0o755)
	os.WriteFile(filepath.Join(repo, "docs", ".claude", "settings.json"), []byte("{}"), 0o644)
	gitT(t, repo, "add", "docs")
	gitT(t, repo, "commit", "-q", "-m", "settings")
	r = cliRun(t, env, "doctor")
	if r.code != ExitError {
		t.Fatalf("doctor with a committed .claude: exit %d\n%s", r.code, r.out)
	}
	if l := lineOf(r.out, " worktree (claude) "); !strings.HasPrefix(l, "fail") || !strings.Contains(l, filepath.Join("docs", ".claude")) {
		t.Fatalf("worktree line %q\n%s", l, r.out)
	}
}

// With no workflow file doctor says which built-in checks a run would use,
// or that none were detected (a run would refuse: fail).
func TestDoctorNoWorkflow(t *testing.T) {
	home := newHome(t)
	repo := initRepo(t, "")
	env := doctorEnv(t, home, repo, t.TempDir())
	r := cliRun(t, env, "doctor")
	if l := lineOf(r.out, " workflow "); r.code != ExitError || !strings.HasPrefix(l, "fail") || !strings.Contains(l, "no checks detected") {
		t.Fatalf("exit %d, workflow line %q\n%s", r.code, l, r.out)
	}
	os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module x\n"), 0o644)
	r = cliRun(t, env, "doctor")
	if l := lineOf(r.out, " workflow "); !strings.HasPrefix(l, "ok") || !strings.Contains(l, "none: the built-in default, with the checks detected (go): go build ./..., go test ./...") {
		t.Fatalf("workflow line %q\n%s", l, r.out)
	}
}

// A home secret directory past the walk bound is warned of ahead of a run.
func TestDoctorHomeWalkCutShort(t *testing.T) {
	home := newHome(t)
	env := doctorEnv(t, home, t.TempDir(), t.TempDir())
	userHome := env.Getenv("HOME")
	for i := range 4100 {
		if err := os.MkdirAll(filepath.Join(userHome, ".ssh", "d", fmt.Sprint(i)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	r := cliRun(t, env, "doctor")
	if l := lineOf(r.out, "stopped early"); !strings.HasPrefix(l, "warn") || !strings.Contains(l, ".ssh") {
		t.Fatalf("no cut-short warning: %q\n%s", l, r.out)
	}
}

// An agent CLI that an agent could replace (here, kept in the TMPDIR the
// run would capture) fails doctor, as jackstay run refuses it.
func TestDoctorAgentInTempDir(t *testing.T) {
	home := newHome(t)
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	agentStandIn(t, bin, "claude", `2.1.326 (Claude Code)\n`)
	env := doctorEnv(t, home, t.TempDir(), bin)
	get := env.Getenv
	env.Getenv = func(k string) string {
		if k == "TMPDIR" {
			return tmp
		}
		return get(k)
	}
	r := cliRun(t, env, "doctor")
	if l := lineOf(r.out, " claude "); r.code != ExitError || !strings.HasPrefix(l, "fail") || !strings.Contains(l, "lies in "+tmp) {
		t.Fatalf("doctor: exit %d, claude line %q\n%s", r.code, l, r.out)
	}
}
