package crashtest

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
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/daemon"
	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/internal/mailbox"
	"github.com/ravistakumar/jackstay/internal/shim"
	"github.com/ravistakumar/jackstay/internal/standin"
)

// fixtureWorkflow is the brief's workflow: build appends a line to
// build.txt each time it runs, the gate shows the diff and build's result,
// ship appends a line to ship.txt.
const fixtureWorkflow = `{"version": 1, "stages": [
  {"id": "build", "type": "command", "run": ["echo x >> build.txt"], "timeout": "10m"},
  {"id": "approve", "type": "gate", "show": ["diff", "build"]},
  {"id": "ship", "type": "command", "run": ["echo s >> ship.txt"], "timeout": "10m"}
]}`

// agentWorkflow is fixtureWorkflow with an agent stage, ask, between build
// and the gate: the fake agent (agentScripts) notes something, writes the
// notes artifact, asks a question and ends its turn, so the stage parks on
// the question; the answer resumes it, and the second attempt completes.
// The stage only reads, so it makes no commit of its own.
const agentWorkflow = `{"version": 1,
  "agents": {"bot": {"runner": "fake", "scripts": "fake"}},
  "stages": [
  {"id": "build", "type": "command", "run": ["echo x >> build.txt"], "timeout": "10m"},
  {"id": "ask", "type": "agent", "agent": "bot", "access": "read", "prompt": "builtin:spec", "produces": ["notes"], "timeout": "10m"},
  {"id": "approve", "type": "gate", "show": ["diff", "build", "notes"]},
  {"id": "ship", "type": "command", "run": ["echo s >> ship.txt"], "timeout": "10m"}
]}`

// agentScripts are the fake agent's scripts for agentWorkflow's ask stage,
// as the run carries them.
var agentScripts = map[string][]byte{
	"fake/ask.1.1.json": []byte(`[
  {"tool": {"name": "jackstay_note", "args": {"text": "reading the README"}}},
  {"tool": {"name": "jackstay_artifact_write", "args": {"name": "notes", "content": "the README says hello\n"}}},
  {"tool": {"name": "jackstay_ask_human", "args": {"question": "Ship it?", "wait_seconds": 0}}}
]`),
	"fake/ask.1.2.json": []byte(`[
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "noted"}}}
]`),
}

// answer is what the driver answers every question with.
const answer = "yes"

// driveTimeout bounds how long a run may take to converge. A lost attempt
// is re-run only after a 10s backoff, so it is generous.
const driveTimeout = 60 * time.Second

// world is one data directory and one repository, and every process the
// test started for them.
type world struct {
	t          *testing.T
	home, repo string
	exe        string

	mu    sync.Mutex
	procs []*proc // daemons the test started itself
}

// proc is a daemon process the test started.
type proc struct {
	cmd  *exec.Cmd
	done chan struct{} // closed once it has exited and been reaped
}

// exited reports whether the process has ended.
func (p *proc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// killedBySIGKILL reports whether the process ended by SIGKILL. Only call it
// once exited is true.
func (p *proc) killedBySIGKILL() bool {
	ws, ok := p.cmd.ProcessState.Sys().(syscall.WaitStatus)
	return ok && ws.Signaled() && ws.Signal() == syscall.SIGKILL
}

// newWorld makes a data directory with the `stopped` marker (no shim starts
// a daemon by itself: the test decides when one runs) and a repository with
// one commit. Every process is reaped when the test ends.
func newWorld(t *testing.T) *world {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, home: filepath.Join(tmp, "home"), repo: filepath.Join(tmp, "repo"), exe: exe}
	if err := os.MkdirAll(w.home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.home, "stopped"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.reap(); settle(w.home) })
	if err := os.MkdirAll(w.repo, 0o755); err != nil {
		t.Fatal(err)
	}
	w.git("init", "-q", "-b", "main", "--template=")
	if err := os.WriteFile(filepath.Join(w.repo, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.git("add", "-A")
	w.git("commit", "-q", "-m", "initial")
	return w
}

// git runs git in the repository and returns its trimmed output.
func (w *world) git(args ...string) string {
	w.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = w.repo
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		w.t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, errb.String())
	}
	return strings.TrimSpace(out.String())
}

// startDaemon starts `jackstay daemon` for the world with extra environment,
// as daemon.Spawn would (own session, cwd /, output appended to
// daemon.log), and returns without waiting for it.
func (w *world) startDaemon(extra ...string) *proc {
	w.t.Helper()
	logf, err := os.OpenFile(filepath.Join(w.home, daemon.LogFile), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		w.t.Fatal(err)
	}
	defer logf.Close()
	cmd := exec.Command(w.exe, "daemon")
	cmd.Dir = "/"
	cmd.Env = append(append(os.Environ(), extra...), "JACKSTAY_HOME="+w.home)
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		w.t.Fatal(err)
	}
	p := &proc{cmd: cmd, done: make(chan struct{})}
	go func() {
		cmd.Wait()
		close(p.done)
	}()
	w.mu.Lock()
	w.procs = append(w.procs, p)
	w.mu.Unlock()
	return p
}

// waitStarted waits until a daemon has finished starting, or p has exited.
// Holding the lock is not enough: the lock is taken before recovery.
func (w *world) waitStarted(p *proc) {
	w.t.Helper()
	w.eventually(20*time.Second, "the daemon to finish starting or exit", func() bool {
		if p.exited() {
			return true
		}
		held, info, err := journal.ProbeLock(w.home)
		return err == nil && held && info.Ready
	})
}

// lockHeld reports whether a daemon holds the world's lock.
func (w *world) lockHeld() bool {
	held, _, err := journal.ProbeLock(w.home)
	return err == nil && held
}

// ensure starts a daemon without any failpoint if none holds the lock, as
// the CLI does, and waits for it to hold the lock.
func (w *world) ensure() {
	w.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := daemon.Ensure(ctx, w.exe, w.home); err != nil {
		w.t.Fatalf("restarting the daemon: %v\n%s", err, w.diag(""))
	}
}

// killDaemon SIGKILLs the daemon named by daemon.lock, if one holds it, and
// waits until the lock is free. It reports whether it killed one.
func (w *world) killDaemon() bool {
	w.t.Helper()
	// A daemon that has just taken the lock (one a shim started, say) has
	// not written its pid yet: give it a moment to.
	var held bool
	var info journal.LockInfo
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var err error
		held, info, err = journal.ProbeLock(w.home)
		if err != nil || !held || info.PID > 1 || time.Now().After(deadline) {
			break
		}
	}
	if !held || info.PID <= 1 {
		return false
	}
	syscall.Kill(info.PID, syscall.SIGKILL)
	w.eventually(10*time.Second, "the killed daemon's lock to be free", func() bool { return !w.lockHeld() })
	return true
}

// sendCreate sends a run.create for the fixture workflow and returns the
// command and its run.
func (w *world) sendCreate(intent string) (mailbox.Command, string) {
	w.t.Helper()
	return w.sendCreateWorkflow(intent, fixtureWorkflow, nil)
}

// sendCreateWorkflow sends a run.create for the workflow wf, which carries
// files (agent scripts, by their path under .jackstay/).
func (w *world) sendCreateWorkflow(intent, wf string, files map[string][]byte) (mailbox.Command, string) {
	w.t.Helper()
	args := daemon.CreateArgs{Repo: w.repo, Intent: intent, Workflow: []byte(wf), Files: files,
		Env: daemon.CreateEnv{Vars: map[string]string{"PATH": standin.PathWithoutAgents()}}}
	c := w.send(engine.CmdRunCreate, "", args)
	run, err := engine.RunIDFor(c.ID)
	if err != nil {
		w.t.Fatal(err)
	}
	return c, run
}

// send publishes a command, valid for an hour, into the inbox.
func (w *world) send(typ, run string, args any) mailbox.Command {
	w.t.Helper()
	c, err := mailbox.NewCommand(typ, run, args, time.Hour)
	if err != nil {
		w.t.Fatal(err)
	}
	c.Via = "crashtest"
	if err := mailbox.Send(w.home, c); err != nil {
		w.t.Fatal(err)
	}
	return c
}

// driver drives runs to completion: it approves each open gate once, with
// the digest its journal records (answering a question with answer, once
// the attempt that asked is parked on it), and
// restarts the daemon (without any
// failpoint) whenever none holds the lock.
type driver struct {
	w    *world
	cmds map[string][]string // run -> the IDs of the commands sent for it
	// approved holds run + "/" + gate for each gate approved.
	approved map[string]bool
	// agent makes create use agentWorkflow instead of fixtureWorkflow.
	agent bool
	// beforeRestart, if set, is called before each restart.
	beforeRestart func()
	restarts      int
}

func (w *world) driver() *driver {
	return &driver{w: w, cmds: map[string][]string{}, approved: map[string]bool{}}
}

// create sends a run.create and remembers its command.
func (d *driver) create(intent string) string {
	wf, files := fixtureWorkflow, map[string][]byte(nil)
	if d.agent {
		wf, files = agentWorkflow, agentScripts
	}
	c, run := d.w.sendCreateWorkflow(intent, wf, files)
	d.cmds[run] = append(d.cmds[run], c.ID)
	return run
}

// step does one round of driving and reports whether every run is sealed.
func (d *driver) step(restart bool) bool {
	w := d.w
	if restart && !w.lockHeld() {
		if d.beforeRestart != nil {
			d.beforeRestart()
		}
		w.ensure()
		d.restarts++
	}
	all := true
	for run := range d.cmds {
		if w.sealed(run) {
			continue
		}
		all = false
		s := w.state(run)
		for id, g := range s.Gates {
			if g.Status != engine.GateStatusOpen || d.approved[run+"/"+id] {
				continue
			}
			choice := engine.ChoiceApprove
			if g.Kind == engine.GateQuestion {
				// Answered only once the attempt that asked is parked on
				// it, so the turn always ends unanswered and parks, however
				// slow the machine: an answer that reached the asking turn
				// would leave no attempt.parked to crash at.
				if s.Attempts[engine.AttemptID(g.Stage, g.Visit, g.Attempt)].Gate != id {
					continue
				}
				choice = answer
			}
			c := w.send(engine.CmdGateDecide, run, engine.GateDecideArgs{Gate: id, Choice: choice, Seen: g.Subject.Digest})
			d.cmds[run] = append(d.cmds[run], c.ID)
			d.approved[run+"/"+id] = true
		}
	}
	return all
}

// finish drives until every run is sealed.
func (d *driver) finish() {
	d.w.t.Helper()
	deadline := time.Now().Add(driveTimeout)
	for !d.step(true) {
		if time.Now().After(deadline) {
			var runs []string
			for run := range d.cmds {
				runs = append(runs, run)
			}
			d.w.t.Fatalf("runs did not converge within %s\n%s", driveTimeout, d.w.diag(runs...))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// expect is what a converged run must show beyond the common checks.
type expect struct {
	// lost names the stages allowed attempt.lost records, at most one
	// each: an attempt whose shim was killed is lost, and its command
	// (already started) runs again. Every other stage must have none.
	lost map[string]bool
}

// converged checks that run converged, with the commands in cmds.
func (w *world) converged(run string, cmds []string, ex expect) {
	t := w.t
	t.Helper()
	recs := w.records(run)
	s := w.fold(recs)
	if s.Status != engine.StatusCompleted {
		t.Fatalf("run %s is %s, want completed\n%s", run, s.Status, w.diag(run))
	}
	if n := w.countLedger(journal.TypeRunSealed, run); n != 1 {
		t.Fatalf("%d ledger run.sealed for %s, want 1\n%s", n, run, w.diag(run))
	}

	// Each command stage's command ran once, plus once more for each of its
	// attempts that was lost after its child had started.
	for stage, file := range map[string]string{"build": "build.txt", "ship": "ship.txt"} {
		lost := 0
		for _, r := range recs {
			if r.Type == engine.EventAttemptLost && r.Stage == stage {
				lost++
			}
		}
		allowed := 0
		if ex.lost[stage] {
			allowed = 1
		}
		if lost > allowed {
			t.Errorf("stage %s has %d attempt.lost records, want at most %d\n%s", stage, lost, allowed, w.diag(run))
		}
		b, err := os.ReadFile(filepath.Join(s.Worktree, file))
		if err != nil {
			t.Fatalf("%s: %v\n%s", file, err, w.diag(run))
		}
		if got := strings.Count(string(b), "\n"); got != 1+lost {
			t.Errorf("%s has %d lines, want %d (%d lost attempts)\n%s", file, got, 1+lost, lost, w.diag(run))
		}
	}

	// One harness commit per commit effect that made one.
	want := map[string]bool{}
	for id, e := range s.Effects {
		if e.Spec.Kind == engine.EffectCommit && e.Status == engine.EffectStatusSucceeded && !e.Result.Empty {
			want[id] = true
		}
	}
	if len(want) != 2 {
		t.Errorf("%d commit effects made a commit, want 2 (build and ship): %v", len(want), want)
	}
	got := map[string]int{}
	out := w.git("log", "--format=%(trailers:key=Jackstay-Effect,valueonly,separator=)", s.Created.BaseCommit+"..refs/heads/"+s.Created.Branch)
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			got[line]++
		}
	}
	for id := range want {
		if got[id] != 1 {
			t.Errorf("%d commits carry Jackstay-Effect %s, want 1 (all: %v)", got[id], id, got)
		}
	}
	for id, n := range got {
		if !want[id] {
			t.Errorf("%d commits carry Jackstay-Effect %s, which no succeeded commit effect names", n, id)
		}
	}

	// Exactly one outcome per command, in the ledger and the run's journal
	// together. The run's genesis repeats the ledger's run.created and is
	// not counted.
	outcomes := map[string]int{}
	w.readLedger(func(r journal.Record) {
		outcomes[r.Cause]++
	})
	for _, r := range recs {
		if r.Seq > 1 {
			outcomes[r.Cause]++
		}
	}
	for _, id := range cmds {
		if n := outcomes["cmd:"+id]; n != 1 {
			t.Errorf("command %s has %d outcomes, want 1\n%s", id, n, w.diag(run))
		}
	}

	w.eventually(10*time.Second, "an empty inbox/new", func() bool { return len(w.inbox()) == 0 })

	if code, out, errOut := w.jackstay("verify", run); code != 0 || strings.Contains(out, "FAIL") {
		t.Errorf("jackstay verify %s: exit %d\n%s%s", run, code, out, errOut)
	}
}

// jackstay runs the CLI (this test binary) with the world's data directory.
func (w *world) jackstay(args ...string) (code int, stdout, stderr string) {
	w.t.Helper()
	return w.jackstayEnv(nil, args...)
}

// jackstayEnv is jackstay with extra environment. A CLI killed by a signal
// gives code -1.
func (w *world) jackstayEnv(extra []string, args ...string) (code int, stdout, stderr string) {
	w.t.Helper()
	cmd := exec.Command(w.exe, args...)
	cmd.Dir = w.repo
	cmd.Env = append(append(os.Environ(), extra...), "JACKSTAY_HOME="+w.home)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), out.String(), errb.String()
	} else if err != nil {
		w.t.Fatalf("jackstay %v: %v", args, err)
	}
	return 0, out.String(), errb.String()
}

// inbox lists inbox/new.
func (w *world) inbox() []string {
	names, err := mailbox.Inbox(w.home).List()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.t.Fatal(err)
	}
	return names
}

// readLedger calls fn for each ledger record.
func (w *world) readLedger(fn func(journal.Record)) {
	w.t.Helper()
	_, err := journal.ReadFile(filepath.Join(w.home, "ledger.log"), journal.ZeroHash, func(r journal.Record) error {
		fn(r)
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.t.Fatalf("reading the ledger: %v", err)
	}
}

// runOf returns the run a ledger record's data names.
func runOf(r journal.Record) string {
	var d struct {
		Run string `json:"run"`
	}
	json.Unmarshal(r.Data, &d)
	return d.Run
}

// countLedger counts the ledger records of typ about run.
func (w *world) countLedger(typ, run string) int {
	n := 0
	w.readLedger(func(r journal.Record) {
		if r.Type == typ && runOf(r) == run {
			n++
		}
	})
	return n
}

// sealed reports whether the ledger records run's seal.
func (w *world) sealed(run string) bool { return w.countLedger(journal.TypeRunSealed, run) > 0 }

// records reads run's journal; nil before the ledger creates it.
func (w *world) records(run string) []journal.Record {
	w.t.Helper()
	var root string
	w.readLedger(func(r journal.Record) {
		if r.Type == journal.TypeRunCreated && runOf(r) == run {
			root = r.Hash
		}
	})
	if root == "" {
		return nil
	}
	var recs []journal.Record
	_, err := journal.ReadFile(filepath.Join(w.home, "runs", run, "events.log"), root, func(r journal.Record) error {
		recs = append(recs, r)
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.t.Fatalf("reading run %s: %v\n%s", run, err, w.diag(run))
	}
	return recs
}

// fold folds records into a run state.
func (w *world) fold(recs []journal.Record) engine.RunState {
	w.t.Helper()
	var s engine.RunState
	for _, r := range recs {
		n, err := engine.Evolve(s, r)
		if err != nil {
			w.t.Fatalf("folding at seq %d: %v", r.Seq, err)
		}
		s = n
	}
	return s
}

// state folds run's journal.
func (w *world) state(run string) engine.RunState { return w.fold(w.records(run)) }

// eventually polls cond until it holds or d passes.
func (w *world) eventually(d time.Duration, what string, cond func() bool) {
	w.t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			w.t.Fatalf("timed out after %s waiting for %s\n%s", d, what, w.diag(""))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// daemonLog returns daemon.log.
func (w *world) daemonLog() string {
	b, _ := os.ReadFile(filepath.Join(w.home, daemon.LogFile))
	return string(b)
}

// diag is the tail of daemon.log, the ledger's types and the tail of each
// named run's journal, for failure messages.
func (w *world) diag(runs ...string) string {
	var b strings.Builder
	log, _ := os.ReadFile(filepath.Join(w.home, daemon.LogFile))
	lines := strings.Split(strings.TrimRight(string(log), "\n"), "\n")
	if len(lines) > 40 {
		lines = lines[len(lines)-40:]
	}
	fmt.Fprintf(&b, "--- daemon.log (tail)\n%s\n--- ledger\n", strings.Join(lines, "\n"))
	journal.ReadFile(filepath.Join(w.home, "ledger.log"), journal.ZeroHash, func(r journal.Record) error {
		fmt.Fprintf(&b, "%d %s %s %s\n", r.Seq, r.Type, r.Cause, runOf(r))
		return nil
	})
	for _, run := range runs {
		if run == "" {
			continue
		}
		fmt.Fprintf(&b, "--- run %s (tail)\n", run)
		var recs []string
		var root string
		journal.ReadFile(filepath.Join(w.home, "ledger.log"), journal.ZeroHash, func(r journal.Record) error {
			if r.Type == journal.TypeRunCreated && runOf(r) == run {
				root = r.Hash
			}
			return nil
		})
		_, err := journal.ReadFile(filepath.Join(w.home, "runs", run, "events.log"), root, func(r journal.Record) error {
			recs = append(recs, fmt.Sprintf("%d %s stage=%s effect=%s cause=%s %.120s", r.Seq, r.Type, r.Stage, r.Effect, r.Cause, r.Data))
			return nil
		})
		if len(recs) > 30 {
			recs = recs[len(recs)-30:]
		}
		fmt.Fprintf(&b, "%s\n", strings.Join(recs, "\n"))
		if err != nil {
			fmt.Fprintf(&b, "(read error: %v)\n", err)
		}
	}
	fmt.Fprintf(&b, "--- inbox/new: %v\n", func() []string { n, _ := mailbox.Inbox(w.home).List(); return n }())
	return b.String()
}

// reap stops every daemon, shim and child started for the world: the
// daemons this test started, the daemon named by daemon.lock, each shim
// whose started.json names it while shim.lock is held, and each child's
// process group while child.lock is held. It then checks they are gone.
func (w *world) reap() {
	os.WriteFile(filepath.Join(w.home, "stopped"), nil, 0o600)
	var pids []int
	for range 3 {
		w.mu.Lock()
		for _, p := range w.procs {
			if !p.exited() {
				p.cmd.Process.Kill()
			}
		}
		w.mu.Unlock()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			held, info, _ := journal.ProbeLock(w.home)
			if !held {
				break
			}
			if info.PID > 1 {
				syscall.Kill(info.PID, syscall.SIGKILL)
				pids = append(pids, info.PID)
			}
			time.Sleep(20 * time.Millisecond)
		}
		dirs, _ := filepath.Glob(filepath.Join(w.home, "runs", "*", "attempts", "*"))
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
				w.t.Errorf("process %d is still alive after cleanup", pid)
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	w.mu.Lock()
	for _, p := range w.procs {
		select {
		case <-p.done:
		case <-time.After(5 * time.Second):
			w.t.Errorf("daemon %d this test started is still alive after cleanup", p.cmd.Process.Pid)
		}
	}
	w.mu.Unlock()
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
