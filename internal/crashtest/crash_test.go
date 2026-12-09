package crashtest

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/daemon"
	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/failpoint"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/internal/shim"
	"github.com/ravistakumar/jackstay/internal/standin"
)

// crashPoint is how TestCrash exercises one failpoint.
type crashPoint struct {
	// spec is the JACKSTAY_FAILPOINT value the first daemon starts with.
	spec string
	// inShim marks a point hit in the shim rather than the daemon: the
	// daemon lives on, and only the first shim keeps the failpoint.
	inShim bool
	// agent runs agentWorkflow, with its agent stage ask, instead of
	// fixtureWorkflow.
	agent bool
	// lost names the stages whose attempt may be lost once (see expect).
	lost map[string]bool
	// check, if set, makes extra assertions once the run converged.
	check func(w *world, run string)
	// custom, if set, runs instead of crashAt: for a point hit by a CLI
	// command rather than the daemon or a shim. It returns the hits the
	// failpoint log recorded.
	custom func(t *testing.T, name, spec string) []string
}

// crashPoints says, for every registered failpoint, which hit kills and how.
// The hit counts follow the order of a clean run of the fixture workflow,
// which is (journal appends numbered):
//
//	1 ledger daemon.started   2 ledger run.created   3 run genesis
//	4 effect.requested run.worktree   5 effect.succeeded run.worktree
//	6 stage.entered build   7 attempt.requested   8 attempt.started
//	9 attempt.exited   10 effect.requested build.1.commit
//	11 effect.succeeded build.1.commit   12 stage.succeeded   ...
//	17 gate.decided   18 ledger run.anchored   19 effect.requested approve.1.check
//	...   30 ledger run.sealed
//
// The commands are the run.create (inbox and reply hit 1) and the approval
// (hit 2); the effects are the worktree, build's commit, the gate material,
// the approval's gate check and ship's commit (effect hit 2 is build's
// commit).
var crashPoints = map[string]crashPoint{
	// The outcome of build's commit is never written; the next daemon
	// re-requests the commit and reconciles it.
	"journal.append.before_write": {spec: "journal.append.before_write@11"},
	// attempt.exited is half written: the next daemon cuts the torn line
	// (ledger run.repaired) and ingests exit.json again.
	"journal.append.torn": {spec: "journal.append.torn@9:torn", check: wantRepaired},
	// attempt.started is written but not fsynced (the page cache keeps it
	// across a process kill): it replays.
	"journal.append.before_sync": {spec: "journal.append.before_sync@8"},
	// gate.decided is durable but the approval is neither anchored nor
	// answered: the approval is redelivered and answered from the journal.
	"journal.append.after_sync": {spec: "journal.append.after_sync@17"},
	// The approval's outcome is journaled, no reply, the file still in the
	// inbox: redelivered, answered from the journal.
	"inbox.after_append": {spec: "inbox.after_append@2"},
	// The run.create's reply is written, the file still in the inbox.
	"inbox.after_reply": {spec: "inbox.after_reply@1"},
	// The approval's reply is staged but never published; the sweeper
	// clears the staged file and the redelivery writes the reply.
	"mailbox.publish.before_link": {spec: "mailbox.publish.before_link@2"},
	// The run.create's reply is renamed into place but its directory not
	// fsynced; the file is still in the inbox.
	"mailbox.publish.after_link": {spec: "mailbox.publish.after_link@1"},
	// The ledger has run.created but the run has no journal: the next
	// daemon writes the genesis from the ledger record.
	"run.create.after_ledger": {spec: "run.create.after_ledger@1"},
	// The run journal is sealed, the ledger has no run.sealed: recovery
	// seals.
	"run.seal.before_ledger": {spec: "run.seal.before_ledger@1"},
	// Build's commit is about to be made: the next daemon reconciles (not
	// done) and commits.
	"effect.before_do": {spec: "effect.before_do@2"},
	// Build's commit is made, its outcome not returned: the next daemon
	// reconciles it, one commit.
	"effect.after_do": {spec: "effect.after_do@2"},
	// The first shim (build's) dies right after starting its child, which
	// runs to the end on its own. The daemon finds the claim with no lock
	// and no exit.json, waits for child.lock, journals attempt.lost and
	// re-runs the command (design D: commands are repeatable), so build.txt
	// has two lines.
	"attempt.spawn.after_fork": {spec: "attempt.spawn.after_fork@1", inShim: true,
		lost: map[string]bool{"build": true}, check: wantLost},

	// The agent rows run agentWorkflow, whose ask stage is the fake agent.
	//
	// A kill during an agent turn: the daemon dies as soon as ask's first
	// attempt is journaled started (build's is hit 1). The agent goes on
	// without it: its first tool call is spooled and waits for an answer,
	// which the next daemon gives after it reattaches. Nothing re-runs.
	"attempt.started.journaled": {spec: "attempt.started.journaled@2", agent: true, check: wantAgent},
	// The agent's first tool call is journaled, its answer not decided or
	// written: the next daemon decides it from the journal and writes
	// in/<n>.json; the call is journaled once.
	"attempt.tool_requested.journaled": {spec: "attempt.tool_requested.journaled@1", agent: true, check: wantAgent},
	// The attempt is journaled parked on its question: the next daemon
	// keeps the gate open (it does not open it again), and the answer
	// resumes the session.
	"attempt.parked.journaled": {spec: "attempt.parked.journaled@1", agent: true, check: wantAgent},

	// `jackstay clean --force` dies after removing the worktree and the
	// run's refs, before the branch: the next clean deletes the branch.
	"clean.before_branch_delete": {spec: "clean.before_branch_delete@1", custom: crashClean},
	// The daemon dies after rewriting a sealed run's output files with its
	// env.secret values replaced, before removing env.json: the next daemon
	// scrubs again and removes it, and no file holds the value.
	"env.remove.after_scrub": {spec: "env.remove.after_scrub@1", custom: crashEnvRemove},
}

// wantAgent checks agentWorkflow's ask stage ran as the script says, once:
// two attempts (the turn that asked, and the resume the answer started),
// neither lost; each tool call journaled once and answered at most once;
// one question
// gate, one park; the notes artifact recorded.
func wantAgent(w *world, run string) {
	w.t.Helper()
	recs := w.records(run)
	count := map[string]int{}
	for _, r := range recs {
		if r.Stage != "ask" {
			continue
		}
		key := r.Type
		switch r.Type {
		case engine.EventAttemptToolRequested, engine.EventAttemptToolAnswered:
			var d struct {
				OutSeq uint64 `json:"out_seq"`
			}
			json.Unmarshal(r.Data, &d)
			key = fmt.Sprintf("%s a%d/%d", r.Type, r.Attempt, d.OutSeq)
		}
		count[key]++
	}
	for key, want := range map[string]int{
		engine.EventAttemptRequested: 2, engine.EventAttemptStarted: 2, engine.EventAttemptLost: 0,
		engine.EventAttemptParked: 1, engine.EventGateOpened: 1, engine.EventArtifactRecorded: 1,
		engine.EventAttemptToolRequested + " a1/1": 1, engine.EventAttemptToolAnswered + " a1/1": 1,
		engine.EventAttemptToolRequested + " a1/2": 1, engine.EventAttemptToolAnswered + " a1/2": 1,
		// The question is asked with no wait: the turn ends unanswered, and
		// the answer reaches the resumed session in its prompt.
		engine.EventAttemptToolRequested + " a1/3": 1, engine.EventAttemptToolAnswered + " a1/3": 0,
		engine.EventAttemptToolRequested + " a2/1": 1, engine.EventAttemptToolAnswered + " a2/1": 1,
	} {
		if count[key] != want {
			w.t.Errorf("ask has %d %s, want %d (all: %v)\n%s", count[key], key, want, count, w.diag(run))
		}
	}
	if a := w.fold(recs).Attempts["ask.1.a2"]; a.Completion == nil {
		w.t.Errorf("ask.1.a2 did not complete: %+v", a)
	}
}

// wantRepaired checks the ledger records the repair of the run's torn tail.
func wantRepaired(w *world, run string) {
	w.t.Helper()
	if n := w.countLedger(journal.TypeRunRepaired, run); n != 1 {
		w.t.Errorf("%d ledger run.repaired for %s, want 1\n%s", n, run, w.diag(run))
	}
}

// wantLost checks build's first attempt was lost and its second exited.
func wantLost(w *world, run string) {
	w.t.Helper()
	s := w.state(run)
	a1, a2 := s.Attempts["build.1.a1"], s.Attempts["build.1.a2"]
	if a1.Status != engine.AttemptStatusLost || a2.Status != engine.AttemptStatusExited {
		w.t.Errorf("build.1.a1 is %s and build.1.a2 is %s, want lost and exited\n%s", a1.Status, a2.Status, w.diag(run))
	}
}

// TestCrash kills a real daemon (or shim) at every registered failpoint in
// turn, restarts it without the failpoint, and checks the run converges.
// It then checks every failpoint was hit by at least one subtest.
func TestCrash(t *testing.T) {
	if testing.Short() {
		t.Skip("the crash suite runs real processes; skipped with -short")
	}
	names := failpoint.Names()
	for _, n := range names {
		if _, ok := crashPoints[n]; !ok {
			t.Errorf("failpoint %s has no entry in crashPoints: say which hit to kill at", n)
		}
	}
	for n := range crashPoints {
		if !slices.Contains(names, n) {
			t.Errorf("crashPoints has %s, which no package declares", n)
		}
	}
	var ran atomic.Int64
	hits := make([][]string, len(names)) // the failpoint log of each subtest
	t.Run("points", func(t *testing.T) {
		for i, name := range names {
			pt, ok := crashPoints[name]
			if !ok {
				continue
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				ran.Add(1)
				if pt.custom != nil {
					hits[i] = pt.custom(t, name, pt.spec)
					return
				}
				hits[i] = crashAt(t, name, pt)
			})
		}
	})
	if t.Failed() || int(ran.Load()) != len(names) {
		return // a filtered or failed run proves nothing about coverage
	}
	hit := map[string]bool{}
	for _, h := range hits {
		for _, n := range h {
			hit[n] = true
		}
	}
	for _, n := range names {
		if !hit[n] {
			t.Errorf("failpoint %s was never hit by any subtest", n)
		}
	}
}

// crashAt runs one TestCrash subtest and returns the hits its failpoint log
// recorded, from every process that ran with it.
func crashAt(t *testing.T, name string, pt crashPoint) []string {
	w := newWorld(t)
	log := filepath.Join(t.TempDir(), "failpoints.log")
	env := []string{"JACKSTAY_FAILPOINT=" + pt.spec, "JACKSTAY_FAILPOINT_LOG=" + log}
	once := filepath.Join(w.home, "shim-failpoint-taken")
	if pt.inShim {
		env = append(env, envShimOnce+"="+once)
	}
	p := w.startDaemon(env...)
	w.waitStarted(p)

	d := w.driver()
	d.agent = pt.agent
	run := d.create("crash at " + name)
	fired := func() bool {
		if pt.inShim {
			// The shim logs the hit, then kills itself.
			b, _ := os.ReadFile(log)
			return slices.Contains(strings.Fields(string(b)), name)
		}
		return p.exited()
	}
	deadline := time.Now().Add(driveTimeout)
	for !fired() {
		if d.step(false) {
			t.Fatalf("the run was sealed and %s never fired\n%s", pt.spec, w.diag(run))
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not fire within %s\n%s", pt.spec, driveTimeout, w.diag(run))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !pt.inShim && !p.killedBySIGKILL() {
		t.Fatalf("the daemon ended with %v, want SIGKILL at %s\n%s", p.cmd.ProcessState, pt.spec, w.diag(run))
	}
	recs := w.records(run)
	if len(recs) > 0 {
		t.Logf("%s fired; the run journal ends at seq %d %s", pt.spec, recs[len(recs)-1].Seq, recs[len(recs)-1].Type)
	} else {
		t.Logf("%s fired before the run journal had a record", pt.spec)
	}
	b, _ := os.ReadFile(log)
	if !slices.Contains(strings.Fields(string(b)), name) {
		t.Fatalf("%s fired but is not in the failpoint log:\n%s", name, b)
	}

	d.finish()
	w.converged(run, d.cmds[run], expect{lost: pt.lost})
	if pt.check != nil {
		pt.check(w, run)
	}
	b, _ = os.ReadFile(log)
	return strings.Fields(string(b))
}

// crashClean completes a run, kills `jackstay clean --force` at spec, and
// checks the next clean finishes: the worktree and refs are gone after the
// kill, the branch only after the second clean.
func crashClean(t *testing.T, name, spec string) []string {
	w := newWorld(t)
	p := w.startDaemon()
	w.waitStarted(p)
	d := w.driver()
	run := d.create("crash at " + name)
	d.finish()
	s := w.state(run)
	branch := s.Created.Branch
	log := filepath.Join(t.TempDir(), "failpoints.log")
	code, out, errOut := w.jackstayEnv([]string{"JACKSTAY_FAILPOINT=" + spec, "JACKSTAY_FAILPOINT_LOG=" + log}, "clean", "--force", run)
	if code != -1 {
		t.Fatalf("jackstay clean exited %d, want killed at %s\n%s%s", code, spec, out, errOut)
	}
	if _, err := os.Lstat(s.Worktree); !os.IsNotExist(err) {
		t.Errorf("the worktree %s is still there after the kill (%v)", s.Worktree, err)
	}
	if refs := w.git("for-each-ref", "refs/jackstay/"+run+"/"); refs != "" {
		t.Errorf("refs left after the kill:\n%s", refs)
	}
	if w.git("branch", "--list", branch) == "" {
		t.Errorf("the branch %s is gone, but the kill came before it was deleted", branch)
	}
	code, out, errOut = w.jackstay("clean", "--force", run)
	if code != 0 {
		t.Fatalf("the second jackstay clean exited %d\n%s%s", code, out, errOut)
	}
	if !strings.Contains(out, "deleted the branch "+branch) {
		t.Errorf("the second clean did not delete the branch:\n%s", out)
	}
	if b := w.git("branch", "--list", branch); b != "" {
		t.Errorf("the branch %s is still there: %s", branch, b)
	}
	code, out, errOut = w.jackstay("verify", run)
	if code != 0 {
		t.Errorf("jackstay verify %s after clean: exit %d\n%s%s", run, code, out, errOut)
	}
	b, _ := os.ReadFile(log)
	return strings.Fields(string(b))
}

// secretWorkflow prints the value of its env.secret variable TOKEN to
// stdout and stderr.
const secretWorkflow = `{"version": 1, "env": {"secret": ["TOKEN"]}, "stages": [
  {"id": "build", "type": "command", "run": ["echo out $TOKEN; echo err $TOKEN >&2"], "timeout": "10m"}
]}`

// secretValue is TOKEN's value in crashEnvRemove.
const secretValue = "hunter2-crash-secret"

func crashEnvRemove(t *testing.T, name, spec string) []string {
	w := newWorld(t)
	log := filepath.Join(t.TempDir(), "failpoints.log")
	p := w.startDaemon("JACKSTAY_FAILPOINT="+spec, "JACKSTAY_FAILPOINT_LOG="+log)
	w.waitStarted(p)
	args := daemon.CreateArgs{Repo: w.repo, Intent: "crash at " + name, Workflow: []byte(secretWorkflow),
		Env: daemon.CreateEnv{Vars: map[string]string{"PATH": standin.PathWithoutAgents(), "TOKEN": secretValue},
			Secret: []string{"TOKEN"}}}
	c := w.send(engine.CmdRunCreate, "", args)
	run, err := engine.RunIDFor(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	w.eventually(driveTimeout, "the daemon killed at "+spec, p.exited)
	if !w.sealed(run) {
		t.Fatalf("the daemon died before %s was sealed\n%s", run, w.diag(run))
	}
	env := filepath.Join(w.home, "runs", run, daemon.EnvFile)
	if _, err := os.Stat(env); err != nil {
		t.Fatalf("env.json is gone, but the kill came before its removal: %v", err)
	}
	logs, _ := filepath.Glob(filepath.Join(w.home, "runs", run, "attempts", "*", "std*.log"))
	if len(logs) != 2 {
		t.Fatalf("attempt logs = %v", logs)
	}
	for _, l := range logs {
		if b, _ := os.ReadFile(l); !strings.Contains(string(b), "[env.secret TOKEN]") {
			t.Errorf("%s was not scrubbed before the kill: %q", l, b)
		}
	}
	w.waitStarted(w.startDaemon())
	w.eventually(driveTimeout, "env.json removed", func() bool {
		_, err := os.Stat(env)
		return os.IsNotExist(err)
	})
	filepath.WalkDir(w.home, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		if b, _ := os.ReadFile(path); strings.Contains(string(b), secretValue) {
			t.Errorf("%s holds the secret value", path)
		}
		return nil
	})
	if code, out, errOut := w.jackstay("verify", run); code != 0 {
		t.Errorf("jackstay verify %s: exit %d\n%s%s", run, code, out, errOut)
	}
	b, _ := os.ReadFile(log)
	return strings.Fields(string(b))
}

// A full disk fails the daemon closed: an append that gets ENOSPC makes it
// exit non-zero, the shim and its child keep running, and a new daemon
// converges with the command run once. TestAppendENOSPC in design
// appendix L.
func TestCrashENOSPC(t *testing.T) {
	if testing.Short() {
		t.Skip("the crash suite runs real processes; skipped with -short")
	}
	w := newWorld(t)
	gate := filepath.Join(t.TempDir(), "go")
	waiting := filepath.Join(filepath.Dir(gate), "waiting")
	// build waits for the test before it appends its line, so the shim and
	// child are provably alive while the daemon is gone.
	wf := gatedWorkflow(t, waiting, gate)
	// Hit 8 of journal.append.torn is the append of attempt.started.
	p := w.startDaemon("JACKSTAY_FAILPOINT=journal.append.torn@8:enospc")
	w.waitStarted(p)
	d := w.driver()
	c, run := w.sendCreateWorkflow("disk full", wf, nil)
	d.cmds[run] = []string{c.ID}

	w.eventually(driveTimeout, "the daemon to exit after ENOSPC", p.exited)
	if ws, ok := p.cmd.ProcessState.Sys().(syscall.WaitStatus); !ok || ws.Signaled() || ws.ExitStatus() == 0 {
		t.Fatalf("the daemon ended with %v, want a non-zero exit\n%s", p.cmd.ProcessState, w.diag(run))
	}
	if !strings.Contains(w.daemonLog(), "no space left on device") {
		t.Errorf("daemon.log does not name the full disk\n%s", w.diag(run))
	}
	// The shim and its child live on without the daemon.
	att := filepath.Join(w.home, "runs", run, "attempts", "build.1.1")
	w.eventually(10*time.Second, "the child to wait for the test", func() bool {
		_, err := os.Stat(waiting)
		return err == nil
	})
	if held, err := shim.LockHeld(filepath.Join(att, shim.ShimLockFile)); err != nil || !held {
		t.Fatalf("shim.lock held = %v, %v; want the shim alive\n%s", held, err, w.diag(run))
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	d.finish()
	w.converged(run, d.cmds[run], expect{})
}

// The CLI dies while publishing an approval: after link(), with the command
// in inbox/new and a second link in inbox/tmp, or before link(), with the
// command only in inbox/tmp. The daemon leaves a two-link file alone; the
// sweeper of the next daemon, once the staged file is a minute old,
// finishes the publish, and the approval is handled once.
// TestMailboxHalfPublished in design appendix L, through real processes.
func TestCrashHalfPublishedCommand(t *testing.T) {
	if testing.Short() {
		t.Skip("the crash suite runs real processes; skipped with -short")
	}
	for _, fp := range []string{"mailbox.publish.after_link", "mailbox.publish.before_link"} {
		t.Run(fp, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.waitStarted(w.startDaemon())
			d := w.driver()
			run := d.create("half-published approval")
			d.approved[run+"/approve.1"] = true // the CLI approves it
			w.eventually(driveTimeout, "the gate to open", func() bool {
				g, ok := w.state(run).Gates["approve.1"]
				return ok && g.Status == engine.GateStatusOpen
			})

			log := filepath.Join(t.TempDir(), "fp.log")
			code, out, errOut := w.jackstayEnv([]string{"JACKSTAY_FAILPOINT=" + fp, "JACKSTAY_FAILPOINT_LOG=" + log},
				"approve", "approve.1", "--run", run)
			if b, _ := os.ReadFile(log); code != -1 || !slices.Contains(strings.Fields(string(b)), fp) {
				t.Fatalf("approve was not killed at %s: exit %d %q %q; hits %q", fp, code, out, errOut, b)
			}
			staged, _ := filepath.Glob(filepath.Join(w.home, "inbox", "tmp", "cmd_*"))
			if len(staged) != 1 {
				t.Fatalf("inbox/tmp holds %v, want the staged approval", staged)
			}
			id, _, _ := strings.Cut(filepath.Base(staged[0]), ".json")
			wantNew := 0
			if fp == "mailbox.publish.after_link" {
				wantNew = 1
			}
			if names := w.inbox(); len(names) != wantNew {
				t.Fatalf("inbox/new holds %v, want %d file", names, wantNew)
			}
			// The running daemon reads inbox/new every 250ms. A file with two
			// links is not ready; a staged one is not its to publish yet.
			time.Sleep(time.Second)
			if g := w.state(run).Gates["approve.1"]; g.Status != engine.GateStatusOpen {
				t.Fatalf("the gate is %s before the publish was finished", g.Status)
			}

			// Age the staged file past the sweeper's minute and restart the
			// daemon, whose first sweep comes at start.
			old := time.Now().Add(-2 * time.Minute)
			if err := os.Chtimes(staged[0], old, old); err != nil {
				t.Fatal(err)
			}
			if !w.killDaemon() {
				t.Fatal("no daemon to kill")
			}
			d.cmds[run] = append(d.cmds[run], id)
			d.finish()
			w.converged(run, d.cmds[run], expect{})
			if left, _ := filepath.Glob(filepath.Join(w.home, "inbox", "tmp", "*")); len(left) != 0 {
				t.Errorf("inbox/tmp still holds %v", left)
			}
		})
	}
}

// gatedWorkflow is the fixture whose build waits, once it has started, for
// the file gate to exist; it touches waiting first.
func gatedWorkflow(t *testing.T, waiting, gate string) string {
	t.Helper()
	wf := strings.Replace(fixtureWorkflow, `"echo x >> build.txt"`,
		`"touch `+waiting+`; while [ ! -f `+gate+` ]; do sleep 0.05; done; echo x >> build.txt"`, 1)
	if wf == fixtureWorkflow {
		t.Fatal("workflow not rewritten")
	}
	return wf
}

// A ledger write that fails outside command handling also fails the daemon
// closed: the run.anchored after a gate decision, and the run.sealed of a
// completed run. The daemon exits 1 without daemon.stopped, another run's
// shim and child live on, and a new daemon converges both runs. Task 10
// review I-1.
func TestCrashLedgerWriteFailure(t *testing.T) {
	if testing.Short() {
		t.Skip("the crash suite runs real processes; skipped with -short")
	}
	// Hits of journal.append.torn: 1 daemon.started, 2-8 run B up to its
	// attempt.started (B then waits), then run A as in crashPoints shifted
	// by 7: 25 is A's run.anchored, 37 its run.sealed (after the approval
	// check's effect.requested and effect.succeeded).
	for _, tc := range []struct {
		name, spec string
		// landed checks the failure hit the ledger write meant.
		landed func(w *world, run string) bool
	}{
		{"anchor", "journal.append.torn@25:enospc", func(w *world, run string) bool {
			s := w.state(run)
			return s.Gates["approve.1"].Status == engine.GateStatusDecided && w.countLedger(journal.TypeRunAnchored, run) == 0
		}},
		{"seal", "journal.append.torn@37:enospc", func(w *world, run string) bool {
			return w.state(run).Status == engine.StatusCompleted && !w.sealed(run)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			dir := t.TempDir()
			waiting, gate := filepath.Join(dir, "waiting"), filepath.Join(dir, "go")
			p := w.startDaemon("JACKSTAY_FAILPOINT="+tc.spec, "JACKSTAY_FAILPOINT_LOG="+filepath.Join(dir, "fp.log"))
			w.waitStarted(p)
			d := w.driver()

			cb, runB := w.sendCreateWorkflow("waits", gatedWorkflow(t, waiting, gate), nil)
			d.cmds[runB] = []string{cb.ID}
			w.eventually(driveTimeout, "run B's child to wait", func() bool {
				_, err := os.Stat(waiting)
				return err == nil && len(w.records(runB)) >= 6
			})
			runA := d.create("ledger fails")

			deadline := time.Now().Add(driveTimeout)
			for !p.exited() {
				d.step(false)
				if time.Now().After(deadline) {
					t.Fatalf("the daemon is still running after %s\n%s", driveTimeout, w.diag(runA))
				}
				time.Sleep(10 * time.Millisecond)
			}
			if ws, ok := p.cmd.ProcessState.Sys().(syscall.WaitStatus); !ok || ws.Signaled() || ws.ExitStatus() != 1 {
				t.Fatalf("the daemon ended with %v, want exit status 1\n%s", p.cmd.ProcessState, w.diag(runA))
			}
			if !tc.landed(w, runA) {
				t.Fatalf("%s did not land on the %s ledger write\n%s", tc.spec, tc.name, w.diag(runA))
			}
			if log := w.daemonLog(); !strings.Contains(log, "failing closed") || !strings.Contains(log, "no space left on device") {
				t.Fatalf("daemon.log does not say it failed closed\n%s", w.diag(runA))
			}
			stopped := 0
			w.readLedger(func(r journal.Record) {
				if r.Type == journal.TypeDaemonStopped {
					stopped++
				}
			})
			if stopped != 0 {
				t.Fatalf("%d daemon.stopped in the ledger, want none\n%s", stopped, w.diag(runA))
			}
			att := filepath.Join(w.home, "runs", runB, "attempts", "build.1.1")
			if held, err := shim.LockHeld(filepath.Join(att, shim.ShimLockFile)); err != nil || !held {
				t.Fatalf("run B's shim.lock held = %v, %v; want its shim alive\n%s", held, err, w.diag(runB))
			}

			if err := os.WriteFile(gate, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			d.finish()
			w.converged(runA, d.cmds[runA], expect{})
			w.converged(runB, d.cmds[runB], expect{})
		})
	}
}

// A daemon killed during jackstay retry --fresh, once the snapshot is made
// but not journaled (effect.after_do of the snapshot), or once it is
// journaled and the reset is about to run (effect.before_do of the reset),
// loses nothing: the snapshot ref keeps the failed tree, the next daemon
// does what is not journaled as done, and the run converges with the tree
// reset (the failed attempt's file is in no commit).
func TestCrashRetryFresh(t *testing.T) {
	if testing.Short() {
		t.Skip("the crash suite runs real processes; skipped with -short")
	}
	for _, spec := range []string{"effect.after_do@1", "effect.before_do@2"} {
		t.Run(spec, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			mark := filepath.Join(t.TempDir(), "failed-once")
			wf := strings.Replace(fixtureWorkflow, `"echo x >> build.txt"`,
				`"if [ -f `+mark+` ]; then echo x >> build.txt; else touch `+mark+`; echo half > half.txt; exit 3; fi"`, 1)
			w.waitStarted(w.startDaemon())
			d := w.driver()
			c, run := w.sendCreateWorkflow("fresh retry", wf, nil)
			d.cmds[run] = []string{c.ID}
			w.eventually(driveTimeout, "the run to fail", func() bool { return w.state(run).Status == engine.StatusFailed })
			s := w.state(run)
			if _, err := os.Stat(filepath.Join(s.Worktree, "half.txt")); err != nil {
				t.Fatalf("the failed attempt left no half.txt: %v", err)
			}
			if !w.killDaemon() {
				t.Fatal("no daemon to kill")
			}

			log := filepath.Join(t.TempDir(), "failpoints.log")
			p := w.startDaemon("JACKSTAY_FAILPOINT="+spec, "JACKSTAY_FAILPOINT_LOG="+log)
			w.waitStarted(p)
			r := w.send(engine.CmdRunRetry, run, engine.RetryArgs{Fresh: true})
			d.cmds[run] = append(d.cmds[run], r.ID)
			w.eventually(driveTimeout, "the failpoint to fire", p.exited)
			if !p.killedBySIGKILL() {
				t.Fatalf("the daemon ended with %v, want SIGKILL at %s\n%s", p.cmd.ProcessState, spec, w.diag(run))
			}
			s = w.state(run)
			seq := s.RetriedSeq
			snap := s.Effects[engine.RetrySnapshotEffectID(seq)]
			ref := "refs/jackstay/" + run + "/failed/build.1.a1"
			if got := w.git("show", ref+":half.txt"); got != "half" {
				t.Fatalf("the snapshot's half.txt = %q", got)
			}
			if _, err := os.Stat(filepath.Join(s.Worktree, "half.txt")); err != nil {
				t.Fatalf("the worktree was reset before the kill: %v", err)
			}
			switch spec {
			case "effect.after_do@1":
				if snap.Status != engine.EffectStatusRequested {
					t.Fatalf("snapshot %s, want requested (its outcome lost)", snap.Status)
				}
			default:
				if e := s.Effects[engine.RetryResetEffectID(seq)]; snap.Status != engine.EffectStatusSucceeded || e.Status != engine.EffectStatusRequested {
					t.Fatalf("snapshot %s and reset %s, want succeeded and requested", snap.Status, e.Status)
				}
			}

			d.finish()
			w.converged(run, d.cmds[run], expect{})
			s = w.state(run)
			if s.Effects[engine.RetrySnapshotEffectID(seq)].Result.Ref != ref || s.Visits["build"] != 2 {
				t.Fatalf("after the retry: snapshot %+v, visits %v", s.Effects[engine.RetrySnapshotEffectID(seq)], s.Visits)
			}
			if _, err := os.Stat(filepath.Join(s.Worktree, "half.txt")); !os.IsNotExist(err) {
				t.Fatalf("half.txt after the reset: %v", err)
			}
			if out := w.git("log", "--format=%H", s.Created.BaseCommit+".."+s.Created.Branch, "--", "half.txt"); out != "" {
				t.Fatalf("half.txt was committed: %s", out)
			}
			if got := w.git("show", ref+":half.txt"); got != "half" {
				t.Fatalf("the snapshot's half.txt after the retry = %q", got)
			}
		})
	}
}
