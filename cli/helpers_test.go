package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/daemon"
	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/internal/shim"
	"github.com/ravistakumar/jackstay/internal/standin"
	"github.com/ravistakumar/jackstay/mcp"
	"github.com/ravistakumar/jackstay/runner"
)

// envTestMain makes the test binary act as `jackstay daemon` or `jackstay
// shim` when a test, the CLI or a daemon re-executes it.
const envTestMain = "JACKSTAY_CLI_TEST_MAIN"

const testGitConfig = "[user]\n\tname = Ada Lovelace\n\temail = ada@example.com\n[init]\n\tdefaultBranch = main\n"

func TestMain(m *testing.M) {
	// The test's temporary directories (data directories, stand-ins, this
	// binary) may lie under /tmp: no system temporary directory is
	// refused here, in this process or a re-executed one. The run's own
	// TMPDIR and data directory still are; runner's tests pin the list.
	runner.SystemTempDirs = nil
	// The fake agent and the tool server are dispatched by argv alone: a
	// run whose environment lacks the guard must not get a test binary
	// that runs the tests in an agent's worktree.
	if len(os.Args) >= 2 && (os.Args[1] == "fake-agent" || os.Args[1] == "mcp") {
		os.Setenv(envTestMain, "1")
	}
	if os.Getenv(envTestMain) == "1" && len(os.Args) >= 2 {
		switch os.Args[1] {
		case "shim":
			if len(os.Args) != 3 {
				os.Exit(2)
			}
			os.Exit(shim.Run(os.Args[2]))
		case "daemon":
			os.Exit(daemon.Main("test", os.Stderr, daemon.Options{}))
		case "setsid":
			// A descendant that leaves the child's process group (and
			// session) and keeps the descriptors it inherited, child.lock
			// among them: what `setsid server &` does.
			if len(os.Args) != 3 {
				os.Exit(2)
			}
			if _, err := syscall.Setsid(); err != nil {
				os.Exit(3)
			}
			syscall.Exec("/bin/sh", []string{"sh", "-c", os.Args[2]}, os.Environ())
			os.Exit(4)
		case "fake-agent":
			// The fake agent of an agent stage, and the tool server its
			// tool steps start (the test binary is its os.Executable).
			os.Exit(runner.FakeMain(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
		case "mcp":
			os.Exit(mcp.Main(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
		case "spool":
			// What an agent's tool server does for a state-changing call:
			// spool a request in the attempt directory os.Args[2] as
			// out/<os.Args[3]>.
			if len(os.Args) != 4 {
				os.Exit(2)
			}
			os.Exit(spoolMain(os.Args[2], os.Args[3]))
		}
		os.Exit(2)
	}
	gitHome, err := os.MkdirTemp("", "cli-test-")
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
		"HOME":                gitHome,
		"XDG_CONFIG_HOME":     filepath.Join(gitHome, "xdg"),
		"GIT_CONFIG_GLOBAL":   cfg,
		"GIT_CONFIG_NOSYSTEM": "1",
		envTestMain:           "1",
	} {
		os.Setenv(k, v)
	}
	for _, k := range []string{
		"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE",
		"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_AUTHOR_DATE",
		"GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "GIT_COMMITTER_DATE",
		"JACKSTAY_FAILPOINT", "JACKSTAY_FAILPOINT_LOG", "JACKSTAY_HOME", "JACKSTAY_AGENT",
	} {
		os.Unsetenv(k)
	}
	code := m.Run()
	os.RemoveAll(gitHome)
	os.Exit(code)
}

// wfBuildGate is a command stage that writes a file, then a gate showing
// the diff.
const wfBuildGate = `{"version": 1, "env": {"pass": ["EXTRA"], "secret": ["TOKEN"]}, "stages": [
  {"id": "build", "type": "command", "run": ["echo hi > f.txt", "echo built"], "timeout": "10m"},
  {"id": "approve", "type": "gate", "show": ["diff", "build"]}
]}`

// wfBuildGateYAML is wfBuildGate written as YAML.
const wfBuildGateYAML = `version: 1
env:
  pass: [EXTRA]
  secret: [TOKEN]
stages:
  - id: build
    type: command
    run:
      - echo hi > f.txt
      - echo built
    timeout: 10m
  - id: approve
    type: gate
    show: [diff, build]
`

// newHome returns a fresh data directory. Every daemon, shim and child
// started for it is reaped when the test ends.
func newHome(t *testing.T) string {
	t.Helper()
	return newHomeNamed(t, "jackstay")
}

// newHomeNamed is newHome with the data directory called name.
func newHomeNamed(t *testing.T, name string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(dir, name)
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reap(t, home); settle(home) })
	return home
}

// reap stops everything started for home: it writes `stopped` so no shim
// restarts a daemon, kills the daemon holding the lock (again, while a new
// one appears), then every shim and child group whose lock is held, and
// checks that they are gone.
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
			if info.PID > 1 && info.PID != os.Getpid() {
				syscall.Kill(info.PID, syscall.SIGKILL)
				pids = append(pids, info.PID)
			}
			time.Sleep(20 * time.Millisecond)
		}
		pids = append(pids, killAttempts(home)...)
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

// killAttempts SIGKILLs each attempt's shim while shim.lock is held and its
// child group while child.lock is held, and returns the shim pids. It waits
// for a shim to be gone (its lock free) before killing the child: a signal
// is delivered asynchronously, and a shim still running when its child
// dies records the exit, which is a different case (an exit, not a loss).
func killAttempts(home string) []int {
	var pids []int
	dirs, _ := filepath.Glob(filepath.Join(home, "runs", "*", "attempts", "*"))
	for _, dir := range dirs {
		var st shim.Started
		if shim.ReadJSON(filepath.Join(dir, shim.StartedFile), &st) == nil && st.ShimPID > 1 {
			lock := filepath.Join(dir, shim.ShimLockFile)
			if held, _ := shim.LockHeld(lock); held {
				syscall.Kill(st.ShimPID, syscall.SIGKILL)
				pids = append(pids, st.ShimPID)
				for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
					if held, _ := shim.LockHeld(lock); !held {
						break
					}
				}
			}
		}
		var ch shim.Child
		if shim.ReadJSON(filepath.Join(dir, shim.ChildFile), &ch) == nil && ch.PGID > 1 {
			if held, _ := shim.LockHeld(filepath.Join(dir, shim.ChildLockFile)); held {
				syscall.Kill(-ch.PGID, syscall.SIGKILL)
			}
		}
	}
	return pids
}

// gitT runs git in dir and returns its trimmed stdout.
func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, errb.String())
	}
	return strings.TrimSpace(out.String())
}

// initRepo makes a repository with one commit and the workflow wf in
// .jackstay/workflow.json (not committed), and returns its root.
func initRepo(t *testing.T, wf string) string {
	t.Helper()
	return initRepoFile(t, "workflow.json", wf)
}

// initRepoFile is initRepo with the workflow in .jackstay/<name>.
func initRepoFile(t *testing.T, name, wf string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, dir, "init", "-q", "-b", "main", "--template=")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-q", "-m", "initial")
	if wf != "" {
		if err := os.MkdirAll(filepath.Join(dir, ".jackstay"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".jackstay", name), []byte(wf), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return gitT(t, dir, "rev-parse", "--show-toplevel")
}

// fakeTerm is a Terminal that answers from a script and records prompts.
type fakeTerm struct {
	mu      sync.Mutex
	answers []string
	prompts []string
}

func (f *fakeTerm) ReadLine(prompt string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prompts = append(f.prompts, prompt)
	if len(f.answers) == 0 {
		return "", fmt.Errorf("fakeTerm: no answer left for %q", prompt)
	}
	a := f.answers[0]
	f.answers = f.answers[1:]
	return a, nil
}

// testEnv is an Env for home and the directory dir, with outputs captured.
func testEnv(t *testing.T, home, dir string) (Env, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	vars := map[string]string{"PATH": standin.PathWithoutAgents(), "HOME": os.Getenv("HOME"), "EXTRA": "x1", "TOKEN": "s3cret-token", "OTHER": "no"}
	env := Env{
		Home: home, Exe: exe, Dir: dir, Stdout: &out, Stderr: &errb,
		Getenv:  func(k string) string { return vars[k] },
		Environ: func() []string { return environOf(vars) },
		Wait:    20 * time.Second, Poll: 20 * time.Millisecond,
	}
	return env, &out, &errb
}

func environOf(m map[string]string) []string {
	var out []string
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

// result is what one CLI invocation did.
type result struct {
	code        int
	out, errOut string
}

// cli runs the CLI with args in env (outputs are reset first).
func cliRun(t *testing.T, env Env, args ...string) result {
	t.Helper()
	out, errb := &bytes.Buffer{}, &bytes.Buffer{}
	env.Stdout, env.Stderr = out, errb
	code := Main(args, env)
	return result{code, out.String(), errb.String()}
}

// inProc is a daemon running in this process.
type inProc struct {
	cancel context.CancelFunc
	done   chan error
}

// startDaemon runs daemon.Run for home in a goroutine until stop or the
// end of the test.
func startDaemon(t *testing.T, home string, mods ...func(*daemon.Options)) *inProc {
	t.Helper()
	exe, _ := os.Executable()
	ctx, cancel := context.WithCancel(context.Background())
	p := &inProc{cancel: cancel, done: make(chan error, 1)}
	opt := daemon.Options{
		Home: home, Exe: exe, Version: "test", Poll: 20 * time.Millisecond,
		IdleAfter: time.Hour, NoSync: true, Logf: t.Logf,
	}
	for _, m := range mods {
		m(&opt)
	}
	go func() {
		p.done <- daemon.Run(ctx, opt)
	}()
	t.Cleanup(func() { p.stop(t) })
	eventually(t, 10*time.Second, "the daemon to finish starting", func() bool {
		held, info, _ := journal.ProbeLock(home)
		return held && info.Ready
	})
	return p
}

// stop stops the daemon and waits for it.
func (p *inProc) stop(t *testing.T) {
	p.cancel()
	select {
	case err := <-p.done:
		p.done <- err
	case <-time.After(30 * time.Second):
		t.Errorf("the daemon did not stop")
	}
}

// eventually polls cond until it is true or d passes.
func eventually(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", d, what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// state folds run's journal in home.
func state(t *testing.T, home, run string) engine.RunState {
	t.Helper()
	v, err := loadRun(home, run)
	if err != nil {
		t.Fatal(err)
	}
	return v.State
}

// waitGate waits until run has an open gate and returns it.
func waitGate(t *testing.T, home, run string) engine.Gate {
	t.Helper()
	return waitGateFor(t, home, run, 30*time.Second)
}

// waitGateFor is waitGate, waiting at most d.
func waitGateFor(t *testing.T, home, run string, d time.Duration) engine.Gate {
	t.Helper()
	var g engine.Gate
	eventually(t, d, "an open gate in "+run, func() bool {
		v, err := loadRun(home, run)
		if err != nil {
			return false
		}
		for _, x := range v.State.Gates {
			if x.Status == engine.GateStatusOpen {
				g = x
				return true
			}
		}
		return false
	})
	return g
}

// waitStatus waits until run's status is st.
func waitStatus(t *testing.T, home, run string, st engine.Status) {
	t.Helper()
	eventually(t, 30*time.Second, fmt.Sprintf("run %s %s", run, st), func() bool {
		v, err := loadRun(home, run)
		return err == nil && v.State.Status == st
	})
}

// fixture is a data directory with one run of wfBuildGate, made through a
// real daemon.
type fixture struct {
	home, repo, run string
	env             Env
	d               *inProc
}

// newFixture creates a run with `run --detach` against a daemon running in
// this process and waits for its gate. With approve it also approves the
// gate and waits for the run to complete. The daemon is stopped before it
// returns, so the journals are read with no daemon.
func newFixture(t *testing.T, approve bool) *fixture {
	t.Helper()
	return newFixtureWith(t, wfBuildGate, "Add the f file", approve)
}

// newFixtureWith is newFixture with workflow wf and the run's intent.
func newFixtureWith(t *testing.T, wf, intent string, approve bool) *fixture {
	t.Helper()
	f := &fixture{home: newHome(t), repo: initRepo(t, wf)}
	f.env, _, _ = testEnv(t, f.home, f.repo)
	f.d = startDaemon(t, f.home)
	r := cliRun(t, f.env, "run", "--detach", intent)
	if r.code != 0 {
		t.Fatalf("run: %+v", r)
	}
	f.run = strings.Fields(r.out)[0]
	g := waitGate(t, f.home, f.run)
	if approve {
		if r := cliRun(t, f.env, "approve", g.ID); r.code != 0 {
			t.Fatalf("approve: %+v", r)
		}
		waitStatus(t, f.home, f.run, engine.StatusCompleted)
	}
	f.d.stop(t)
	return f
}

// decodeJSON decodes s into v or fails.
func decodeJSON(t *testing.T, s string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(s), v); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, s)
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
