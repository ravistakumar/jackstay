package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/internal/mailbox"
	"github.com/ravistakumar/jackstay/internal/shim"
	"github.com/ravistakumar/jackstay/internal/standin"
	"github.com/ravistakumar/jackstay/mcp"
	"github.com/ravistakumar/jackstay/runner"
)

// envTestMain makes the test binary act as `jackstay daemon` or `jackstay
// shim` when it is re-executed by a test, a shim or Spawn.
const envTestMain = "JACKSTAY_DAEMON_TEST_MAIN"

// envHoldLockFirst, set to a duration, makes a re-executed daemon hold
// daemon.lock that long before it starts for real: a stand-in for the window
// in which a real daemon holds the lock but has not yet read its ledger.
const envHoldLockFirst = "JACKSTAY_DAEMON_TEST_HOLD_LOCK"

func holdLockFor(home string, d time.Duration) {
	f, err := os.OpenFile(filepath.Join(home, "daemon.lock"), os.O_RDWR|os.O_CREATE|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX) != nil {
		return
	}
	time.Sleep(d)
	syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}

// pidDir is where every daemon process a test (or a test's shim) starts
// records its pid, so cleanup can reap it.
const pidDir = ".test-pids"

const testGitConfig = "[user]\n\tname = Ada Lovelace\n\temail = ada@example.com\n[init]\n\tdefaultBranch = main\n"

func TestMain(m *testing.M) {
	// The test's temporary directories (data directories, stand-ins, this
	// binary) may lie under /tmp: no system temporary directory is
	// refused here, in this process or a re-executed one. The run's own
	// TMPDIR and data directory still are; runner's tests pin the list.
	runner.SystemTempDirs = nil
	// Every process Spawn starts, here or in a re-executed child, records
	// its pid under its home.
	onSpawn = recordPID
	// The fake agent and the tool server it starts are reached by their
	// first argument alone: a run's processes get the run's environment,
	// which does not carry envTestMain.
	if len(os.Args) >= 2 && os.Args[1] == "fake-agent" {
		os.Exit(runner.FakeMain(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	if len(os.Args) >= 2 && os.Args[1] == "mcp" {
		os.Exit(mcp.Main(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	if os.Getenv(envTestMain) == "1" && len(os.Args) >= 2 {
		switch os.Args[1] {
		case "shim":
			if len(os.Args) != 3 {
				os.Exit(2)
			}
			// A shim restarts the daemon through Spawn, which records the
			// pid where the test's cleanup finds it.
			shim.StartDaemon = func(home string) error {
				exe, err := os.Executable()
				if err != nil {
					return err
				}
				return Spawn(exe, home)
			}
			os.Exit(shim.Run(os.Args[2]))
		case "daemon":
			if d, err := time.ParseDuration(os.Getenv(envHoldLockFirst)); err == nil {
				holdLockFor(os.Getenv("JACKSTAY_HOME"), d)
			}
			os.Exit(Main("test", os.Stderr, Options{}))
		}
		// The test binary itself, run again with the marker inherited: a
		// fuzz worker, say. Anything else is a mistake.
		if !strings.HasPrefix(os.Args[1], "-test.") {
			os.Exit(2)
		}
	}
	if unknownArgv(os.Args) {
		fmt.Fprintf(os.Stderr, "daemon test: not running the tests for the argument %q\n", os.Args[1])
		os.Exit(2)
	}
	gitHome, err := os.MkdirTemp("", "daemon-test-")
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
		"JACKSTAY_FAILPOINT", "JACKSTAY_FAILPOINT_LOG", "JACKSTAY_HOME",
	} {
		os.Unsetenv(k)
	}
	code := m.Run()
	os.RemoveAll(gitHome)
	os.Exit(code)
}

// unknownArgv reports whether args, the test binary's argv, starts with an
// argument that is not a flag, after TestMain dispatched the commands it
// knows: such a binary is a process that was meant to be something else
// (an agent's stand-in, a command), and running the tests there could
// start the binary again, without end.
func unknownArgv(args []string) bool {
	return len(args) >= 2 && !strings.HasPrefix(args[1], "-")
}

// recordPID writes p's pid into home/.test-pids.
func recordPID(home string, p *os.Process) {
	dir := filepath.Join(home, pidDir)
	os.MkdirAll(dir, 0o700)
	os.WriteFile(filepath.Join(dir, strconv.Itoa(p.Pid)), nil, 0o600)
}

// testExe is the test binary, which acts as jackstay daemon and shim.
func testExe(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

// newHome returns a fresh data directory whose every process is reaped when
// the test ends. stopped writes the `stopped` marker, so no shim restarts a
// daemon by itself.
func newHome(t *testing.T, stopped bool) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home = filepath.Join(home, "jackstay")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if stopped {
		if err := os.WriteFile(filepath.Join(home, "stopped"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	addHome(t, home)
	t.Cleanup(func() {
		reap(t, home)
		checkGone(t, home)
		settle(home)
	})
	return home
}

// testHomes records the data directories each test made, so that a cleanup
// that does not know them (initRepo's) can stop their daemons.
var testHomes = struct {
	sync.Mutex
	m map[*testing.T][]string
}{m: map[*testing.T][]string{}}

func addHome(t *testing.T, home string) {
	testHomes.Lock()
	defer testHomes.Unlock()
	testHomes.m[t] = append(testHomes.m[t], home)
	t.Cleanup(func() {
		testHomes.Lock()
		defer testHomes.Unlock()
		delete(testHomes.m, t)
	})
}

func homesOf(t *testing.T) []string {
	testHomes.Lock()
	defer testHomes.Unlock()
	return slices.Clone(testHomes.m[t])
}

// reap kills every daemon recorded under home, then every shim and child
// group whose lock shows it is still alive.
func reap(t *testing.T, home string) {
	// Daemons first, so none starts new shims; a shim may start a daemon
	// while we look, so go round until nothing is left.
	for range 3 {
		ents, _ := os.ReadDir(filepath.Join(home, pidDir))
		for _, e := range ents {
			pid, err := strconv.Atoi(e.Name())
			if err == nil && pid > 1 {
				syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		killAttempts(home)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if held, _, _ := journal.ProbeLock(home); !held {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// checkGone fails the test if a process recorded under home is still alive
// a few seconds after reap.
func checkGone(t *testing.T, home string) {
	var pids []int
	ents, _ := os.ReadDir(filepath.Join(home, pidDir))
	for _, e := range ents {
		if pid, err := strconv.Atoi(e.Name()); err == nil && pid > 1 {
			pids = append(pids, pid)
		}
	}
	dirs, _ := filepath.Glob(filepath.Join(home, "runs", "*", "attempts", "*"))
	for _, dir := range dirs {
		var st shim.Started
		if shim.ReadJSON(filepath.Join(dir, shim.StartedFile), &st) == nil && st.ShimPID > 1 {
			pids = append(pids, st.ShimPID)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for _, pid := range pids {
		// A process that is gone gives ESRCH; EPERM would be someone
		// else's process that took the number.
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
// child group while child.lock is held.
func killAttempts(home string) {
	dirs, _ := filepath.Glob(filepath.Join(home, "runs", "*", "attempts", "*"))
	for _, dir := range dirs {
		var st shim.Started
		if shim.ReadJSON(filepath.Join(dir, shim.StartedFile), &st) == nil && st.ShimPID > 1 {
			if held, _ := shim.LockHeld(filepath.Join(dir, shim.ShimLockFile)); held {
				syscall.Kill(st.ShimPID, syscall.SIGKILL)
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

// initRepo makes a repository with one commit and returns its root and HEAD.
func initRepo(t *testing.T) (repo, base string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Cleanups run last-registered first, so this one runs before the
	// repository's TempDir is removed, and possibly before newHome's reap:
	// stop the test's daemons first, then wait for a git they left (an add
	// runs on to its end) to stop writing into the repository's .git.
	t.Cleanup(func() {
		for _, home := range homesOf(t) {
			reap(t, home)
		}
		settle(dir)
	})
	gitT(t, dir, "init", "-q", "-b", "main", "--template=")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-q", "-m", "initial")
	return gitT(t, dir, "rev-parse", "--show-toplevel"), gitT(t, dir, "rev-parse", "HEAD")
}

// Workflows the tests run.
const (
	// wfBuildGate is the brief's end-to-end workflow.
	wfBuildGate = `{"version": 1, "stages": [
  {"id": "build", "type": "command", "run": ["echo hi > f.txt"], "timeout": "10m"},
  {"id": "approve", "type": "gate", "show": ["diff"]}
]}`
	// wfGateOnly starts no process at all.
	wfGateOnly = `{"version": 1, "stages": [
  {"id": "approve", "type": "gate", "show": ["diff"]}
]}`
)

// wfCommand is a one-stage workflow running cmd.
func wfCommand(cmd string) string {
	b, _ := json.Marshal(cmd)
	return `{"version": 1, "stages": [{"id": "work", "type": "command", "run": [` + string(b) + `], "timeout": "10m"}]}`
}

// testVars is the environment a test's run is created with.
func testVars(extra map[string]string) map[string]string {
	v := map[string]string{"PATH": standin.PathWithoutAgents()}
	for k, x := range extra {
		v[k] = x
	}
	return v
}

// sendCreate sends a run.create and returns the command.
func sendCreate(t *testing.T, home, repo, intent, wf string, vars map[string]string, secret []string) mailbox.Command {
	t.Helper()
	args := CreateArgs{Repo: repo, Intent: intent, Workflow: []byte(wf), Env: CreateEnv{Vars: vars, Secret: secret}}
	return send(t, home, engine.CmdRunCreate, "", args)
}

// send sends a command of typ with args, valid for an hour.
func send(t *testing.T, home, typ, run string, args any) mailbox.Command {
	t.Helper()
	c, err := mailbox.NewCommand(typ, run, args, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := mailbox.Send(home, c); err != nil {
		t.Fatal(err)
	}
	return c
}

// waitReply waits for the reply to cmdID.
func waitReply(t *testing.T, home, cmdID string, d time.Duration) mailbox.Reply {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	r, err := mailbox.WaitReply(ctx, home, cmdID, 20*time.Millisecond)
	if err != nil {
		t.Fatalf("waiting for the reply to %s: %v", cmdID, err)
	}
	return r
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

// runRoot returns the root of run's chain from the ledger, and false if the
// ledger has not created it.
func runRoot(t *testing.T, home, run string) (string, bool) {
	t.Helper()
	var root string
	_, err := journal.ReadFile(filepath.Join(home, "ledger.log"), journal.ZeroHash, func(r journal.Record) error {
		if r.Type != journal.TypeRunCreated {
			return nil
		}
		var d struct {
			Run string `json:"run"`
		}
		if json.Unmarshal(r.Data, &d) == nil && d.Run == run {
			root = r.Hash
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("reading the ledger: %v", err)
	}
	return root, root != ""
}

// runRecords reads run's journal; nil if it does not exist yet.
func runRecords(t *testing.T, home, run string) []journal.Record {
	t.Helper()
	root, ok := runRoot(t, home, run)
	if !ok {
		return nil
	}
	var recs []journal.Record
	_, err := journal.ReadFile(filepath.Join(home, "runs", run, "events.log"), root, func(r journal.Record) error {
		recs = append(recs, r)
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("reading run %s: %v", run, err)
	}
	return recs
}

// runState folds run's journal.
func runState(t *testing.T, home, run string) engine.RunState {
	t.Helper()
	var s engine.RunState
	for _, r := range runRecords(t, home, run) {
		n, err := engine.Evolve(s, r)
		if err != nil {
			t.Fatalf("folding run %s at seq %d: %v", run, r.Seq, err)
		}
		s = n
	}
	return s
}

// ledgerTypes lists the types of the ledger's records.
func ledgerTypes(t *testing.T, home string) []string {
	t.Helper()
	var types []string
	if _, err := journal.ReadFile(filepath.Join(home, "ledger.log"), journal.ZeroHash, func(r journal.Record) error {
		types = append(types, r.Type)
		return nil
	}); err != nil {
		t.Fatalf("reading the ledger: %v", err)
	}
	return types
}

// ledgerRecords returns the ledger records of typ.
func ledgerRecords(t *testing.T, home, typ string) []journal.Record {
	t.Helper()
	var recs []journal.Record
	if _, err := journal.ReadFile(filepath.Join(home, "ledger.log"), journal.ZeroHash, func(r journal.Record) error {
		if r.Type == typ {
			recs = append(recs, r)
		}
		return nil
	}); err != nil {
		t.Fatalf("reading the ledger: %v", err)
	}
	return recs
}

// openGate waits until the run has an open gate and returns it.
func openGate(t *testing.T, home, run string, d time.Duration) engine.Gate {
	t.Helper()
	var g engine.Gate
	eventually(t, d, "an open gate in "+run, func() bool {
		for _, x := range runState(t, home, run).Gates {
			if x.Status == engine.GateStatusOpen {
				g = x
				return true
			}
		}
		return false
	})
	return g
}

// inboxNames lists inbox/new.
func inboxNames(t *testing.T, home string) []string {
	t.Helper()
	names, err := mailbox.Inbox(home).List()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return names
}

// triesWithin returns how many tries the inbox's backoff (retryMin, then
// doubling to retryMax) allows within d, the first try at once: the most a
// test may count over d, however the polls fell.
func triesWithin(d time.Duration) int {
	n, at, delay := 1, time.Duration(0), time.Duration(0)
	for {
		delay = nextDelay(delay)
		if at += delay; at > d {
			return n
		}
		n++
	}
}

// logBuf is a Logf that keeps every line.
type logBuf struct {
	mu    sync.Mutex
	lines []string
}

func (l *logBuf) Logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logBuf) count(sub string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, s := range l.lines {
		if strings.Contains(s, sub) {
			n++
		}
	}
	return n
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// inProc runs a daemon in this process until the test ends or it returns.
type inProc struct {
	cancel context.CancelFunc
	done   chan error
	log    *logBuf
}

// startInProc runs Run for home in a goroutine with test settings.
func startInProc(t *testing.T, home string, tweak func(*Options)) *inProc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	p := &inProc{cancel: cancel, done: make(chan error, 1), log: &logBuf{}}
	opt := Options{
		Home: home, Exe: testExe(t), Version: "test",
		Poll: 20 * time.Millisecond, IdleAfter: time.Hour, NoSync: true,
		Logf: p.log.Logf,
	}
	if tweak != nil {
		tweak(&opt)
	}
	go func() { p.done <- Run(ctx, opt) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-p.done:
		case <-time.After(30 * time.Second):
			t.Errorf("the daemon did not stop")
		}
	})
	eventually(t, 10*time.Second, "the daemon to finish starting", func() bool {
		select {
		case err := <-p.done:
			p.done <- err
			return true
		default:
		}
		return daemonReady(home)
	})
	return p
}

// wait waits for Run to return.
func (p *inProc) wait(t *testing.T, d time.Duration) error {
	t.Helper()
	select {
	case err := <-p.done:
		p.done <- err
		return err
	case <-time.After(d):
		t.Fatalf("the daemon is still running after %s; log:\n%s", d, p.log)
		return nil
	}
}

// subDaemon is a `jackstay daemon` process a test started.
type subDaemon struct{ *process }

// startSub starts `jackstay daemon` for home with extra environment.
func startSub(t *testing.T, home string, extra ...string) *subDaemon {
	t.Helper()
	p, err := spawn(testExe(t), home, extra)
	if err != nil {
		t.Fatal(err)
	}
	return &subDaemon{p}
}

// waitExit waits for the process to end.
func (s *subDaemon) waitExit(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case <-s.done:
	case <-time.After(d):
		t.Fatalf("daemon pid %d still running after %s", s.proc.Pid, d)
	}
}

// state is how the process ended, or nil while it runs.
func (s *subDaemon) state() *os.ProcessState {
	select {
	case <-s.done:
		return s.ps
	default:
		return nil
	}
}

// resend publishes c again, as a crash before its unlink would leave it.
// It first waits for the first delivery to leave the inbox: the daemon
// writes the reply before it unlinks the command, so a test that resends as
// soon as it sees the reply would race that unlink (mailbox.ErrExists).
func resend(t *testing.T, home string, c mailbox.Command) {
	t.Helper()
	eventually(t, 10*time.Second, "the first delivery to leave the inbox", func() bool {
		return !slices.ContainsFunc(inboxNames(t, home), func(n string) bool { return strings.HasPrefix(n, c.ID) })
	})
	if err := mailbox.Send(home, c); err != nil {
		t.Fatal(err)
	}
}

// waitLock waits until a daemon holds home's lock and has finished
// starting. Holding the lock alone is not enough: the lock is taken before
// recovery, and a start can still fail after it.
func waitLock(t *testing.T, home string, d time.Duration) {
	t.Helper()
	eventually(t, d, "the daemon to finish starting", func() bool { return daemonReady(home) })
}

// daemonReady reports whether a daemon holds home's lock and has finished
// starting.
func daemonReady(home string) bool {
	held, info, err := journal.ProbeLock(home)
	return err == nil && held && info.Ready
}

// daemonLog returns home/daemon.log, for failure messages.
func daemonLog(home string) string {
	b, _ := os.ReadFile(filepath.Join(home, "daemon.log"))
	return string(b)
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
