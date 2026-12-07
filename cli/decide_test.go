package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/internal/mailbox"
)

// Inside an agent session (JACKSTAY_AGENT=1) approve and reject refuse,
// exit 3, and send nothing.
func TestDecisionRefusedInAgentSession(t *testing.T) {
	home := newHome(t)
	env, _, _ := testEnv(t, home, t.TempDir())
	env.Getenv = func(k string) string {
		if k == "JACKSTAY_AGENT" {
			return "1"
		}
		return ""
	}
	for _, args := range [][]string{{"approve", "approve.1"}, {"reject", "approve.1", "--comment", "no"}} {
		r := cliRun(t, env, args...)
		if r.code != 3 || !strings.Contains(r.errOut, "agent session") {
			t.Fatalf("%v: %+v", args, r)
		}
	}
	if names, _ := mailbox.Inbox(home).List(); len(names) != 0 {
		t.Fatalf("sent %v", names)
	}
	if _, err := os.Stat(filepath.Join(home, "daemon.lock")); err == nil {
		if held, _, _ := journal.ProbeLock(home); held {
			t.Fatal("a refused decision started the daemon")
		}
	}
}

// approve reads the gate's digest from the journal and sends it as seen;
// the run completes. Usage errors and unknown gates are reported.
func TestApproveAndReject(t *testing.T) {
	f := newFixture(t, false)
	g := waitGate(t, f.home, f.run)
	if r := cliRun(t, f.env, "reject", g.ID); r.code != 2 || !strings.Contains(r.errOut, "--comment") {
		t.Fatalf("reject without a comment: %+v", r)
	}
	if r := cliRun(t, f.env, "approve"); r.code != 2 {
		t.Fatalf("approve with no gate: %+v", r)
	}
	if r := cliRun(t, f.env, "approve", "nope.1"); r.code != 1 || !strings.Contains(r.errOut, "no open gate") {
		t.Fatalf("approve of an unknown gate: %+v", r)
	}
	// The daemon was stopped by the fixture: approve starts one.
	r := cliRun(t, f.env, "approve", g.ID, "--comment", "looks good")
	if r.code != 0 || !strings.Contains(r.out, "approved "+g.ID) {
		t.Fatalf("approve: %+v", r)
	}
	waitStatus(t, f.home, f.run, engine.StatusCompleted)
	s := state(t, f.home, f.run)
	got := s.Gates[g.ID]
	if got.Choice != "approve" || got.Seen != g.Subject.Digest || got.Comment != "looks good" {
		t.Fatalf("gate %+v", got)
	}
	// The gate is no longer open: nothing is sent, and the message says
	// what closed it rather than that it does not exist.
	if r := cliRun(t, f.env, "approve", g.ID, "--run", f.run); r.code != 1 ||
		!strings.Contains(r.errOut, "no longer open") || !strings.Contains(r.errOut, "decided (approve)") {
		t.Fatalf("second approve: %+v", r)
	}
	// Without --run only unsealed runs are read. The ledger's run.sealed
	// follows the run's own run.completed, so wait for it: until then the
	// run is still read, and the message above is the right one.
	eventually(t, 30*time.Second, "run "+f.run+" sealed in the ledger", func() bool {
		l, err := readLedger(f.home)
		if err != nil {
			return false
		}
		lr, err := l.resolve(f.run)
		return err == nil && lr.Sealed
	})
	if r := cliRun(t, f.env, "approve", g.ID); r.code != 1 || !strings.Contains(r.errOut, "no open gate") {
		t.Fatalf("second approve without --run: %+v", r)
	}
}

// With the same gate open in two runs, a decision needs --run. reject
// sends the comment; the gate fails the run.
func TestReject(t *testing.T) {
	f := newFixture(t, false)
	g := waitGate(t, f.home, f.run)
	startDaemon(t, f.home)
	r := cliRun(t, f.env, "run", "--detach", "A second run")
	if r.code != 0 {
		t.Fatalf("%+v", r)
	}
	other := strings.Fields(r.out)[0]
	waitGate(t, f.home, other)
	if r := cliRun(t, f.env, "approve", g.ID); r.code != 2 || !strings.Contains(r.errOut, "--run") {
		t.Fatalf("ambiguous approve: %+v", r)
	}
	r = cliRun(t, f.env, "reject", g.ID, "--run", f.run, "--comment", "not like this")
	if r.code != 0 || !strings.Contains(r.out, "rejected "+g.ID) {
		t.Fatalf("reject: %+v", r)
	}
	waitStatus(t, f.home, f.run, engine.StatusFailed)
	if c := state(t, f.home, f.run).Gates[g.ID].Comment; c != "not like this" {
		t.Fatalf("comment %q", c)
	}
	// The failed run rests unsealed; a late decision is told what closed it.
	if r := cliRun(t, f.env, "approve", g.ID, "--run", f.run); r.code != 1 || !strings.Contains(r.errOut, "decided (reject)") {
		t.Fatalf("approve after reject: %+v", r)
	}
}

// wfRunOnce is one run-once command stage. Its first attempt waits long
// enough to be killed; any later one finishes at once.
const wfRunOnce = `{"version": 1, "stages": [
  {"id": "ship", "type": "command", "idempotent": false, "timeout": "10m",
   "run": ["if [ -e ran ]; then echo again; else : > ran; sleep 60; fi"]}
]}`

// lostRunOnce starts a run of wfRunOnce against a daemon in this process,
// kills the first attempt's shim and child, and waits for the ambiguity gate
// that opens. The daemon keeps running.
func lostRunOnce(t *testing.T) (*fixture, engine.Gate) {
	t.Helper()
	f := &fixture{home: newHome(t), repo: initRepo(t, wfRunOnce)}
	f.env, _, _ = testEnv(t, f.home, f.repo)
	f.d = startDaemon(t, f.home)
	r := cliRun(t, f.env, "run", "--detach", "Ship it")
	if r.code != 0 {
		t.Fatalf("run: %+v", r)
	}
	f.run = strings.Fields(r.out)[0]
	att := filepath.Join(f.home, "runs", f.run, "attempts", "ship.1.1")
	eventually(t, 30*time.Second, "the child to start", func() bool {
		_, err := os.Stat(filepath.Join(att, "child.json"))
		return err == nil
	})
	// Killed before it made "ran", the rerun would wait a minute too.
	ran := filepath.Join(state(t, f.home, f.run).Worktree, "ran")
	eventually(t, 30*time.Second, "the child to make "+ran, func() bool {
		_, err := os.Stat(ran)
		return err == nil
	})
	killAttempts(f.home)
	// The gate opens once the supervisor has seen shim.lock and then
	// child.lock free and the engine has journaled attempt.lost: no timer
	// stands in the way (a run-once command is never re-run after a
	// backoff), only polls of 20ms and killAttempts' own wait of up to 10s
	// per lock. Unloaded that is about a second. Under a loaded parallel
	// make check the 30s of waitGate ran out (once in ten isolated runs on
	// a busy machine), so this waits for three times that: past it,
	// something is wrong, not slow.
	g := waitGateFor(t, f.home, f.run, 90*time.Second)
	if g.Kind != engine.GateAmbiguous {
		t.Fatalf("gate %+v", g)
	}
	return f, g
}

// A lost run-once stage opens an ambiguity gate. approve cannot answer it
// and says what can; attach without a terminal prints that command; decide
// sends one of the gate's own options, and the run converges.
func TestDecideAmbiguousGate(t *testing.T) {
	f, g := lostRunOnce(t)
	want := "jackstay decide " + g.ID + " succeeded|failed|rerun"
	if r := cliRun(t, f.env, "approve", g.ID); r.code != 2 || !strings.Contains(r.errOut, want) {
		t.Fatalf("approve of an ambiguity gate: %+v", r)
	}
	if r := cliRun(t, f.env, "attach", f.run); r.code != 0 || !strings.Contains(r.out, "gate "+g.ID+" open: "+want) {
		t.Fatalf("attach: %+v", r)
	}
	if r := cliRun(t, f.env, "decide", g.ID, "approve"); r.code != 2 || !strings.Contains(r.errOut, "succeeded, failed or rerun") {
		t.Fatalf("decide with a choice the gate does not offer: %+v", r)
	}
	if r := cliRun(t, f.env, "decide", g.ID); r.code != 2 {
		t.Fatalf("decide with no choice: %+v", r)
	}
	r := cliRun(t, f.env, "decide", g.ID, "rerun")
	if r.code != 0 || !strings.Contains(r.out, "decided "+g.ID+": rerun") {
		t.Fatalf("decide: %+v", r)
	}
	waitStatus(t, f.home, f.run, engine.StatusCompleted)
	s := state(t, f.home, f.run)
	if got := s.Gates[g.ID]; got.Choice != engine.ChoiceRerun || got.Seen != g.Subject.Digest {
		t.Fatalf("gate %+v", got)
	}
	if a, ok := s.LatestAttempt("ship", 1); !ok || a.N != 2 || a.Status != engine.AttemptStatusExited || a.Code != 0 {
		t.Fatalf("latest attempt %+v", a)
	}
}

// On a terminal, attach offers an ambiguity gate's own options.
func TestAttachPromptsAmbiguousGate(t *testing.T) {
	f, g := lostRunOnce(t)
	term := &fakeTerm{answers: []string{"a", "rerun"}}
	env := f.env
	env.Term = term
	r := cliRun(t, env, "attach", f.run)
	if r.code != 0 {
		t.Fatalf("%+v", r)
	}
	if len(term.prompts) != 2 || !strings.Contains(term.prompts[0], "succeeded, failed, rerun") {
		t.Fatalf("prompts %q", term.prompts)
	}
	for _, want := range []string{"was lost", "answer succeeded, failed, rerun or d", "decided " + g.ID + ": rerun", "run completed"} {
		if !strings.Contains(r.out, want) {
			t.Fatalf("no %q in\n%s", want, r.out)
		}
	}
}

// An approval is bound to the head the gate showed: a commit made on the
// run branch behind the harness's back after the gate opened is not
// carried on silently. The approval is recorded, then its check fails the
// run as workspace_diverged, and the branch stays where the stranger left it.
func TestApproveRefusedAfterBranchMoved(t *testing.T) {
	f := newFixture(t, false)
	g := waitGate(t, f.home, f.run)
	s := state(t, f.home, f.run)
	if err := os.WriteFile(filepath.Join(s.Worktree, "sneaky.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, s.Worktree, "add", "-A")
	gitT(t, s.Worktree, "commit", "-q", "-m", "not approved")
	moved := gitT(t, s.Worktree, "rev-parse", "HEAD")
	if r := cliRun(t, f.env, "approve", g.ID); r.code != 0 {
		t.Fatalf("approve: %+v", r)
	}
	waitStatus(t, f.home, f.run, engine.StatusFailed)
	s = state(t, f.home, f.run)
	if !strings.Contains(s.Reason, "workspace_diverged") || !strings.Contains(s.Reason, "moved") {
		t.Fatalf("reason %q", s.Reason)
	}
	if s.Head == moved {
		t.Fatal("the run took the unapproved commit as its head")
	}
	if tip := gitT(t, f.repo, "rev-parse", "refs/heads/"+s.Created.Branch); tip != moved {
		t.Fatalf("branch at %s, want it left at %s", tip, moved)
	}
}

// status shows an open ambiguity gate on its stage, with the command that
// answers it, and says the run waits for a person.
func TestStatusShowsAmbiguousGate(t *testing.T) {
	f, g := lostRunOnce(t)
	r := cliRun(t, f.env, "status", f.run)
	if r.code != 0 || !strings.Contains(r.out, "⏸ ship.1") || !strings.Contains(r.out, "jackstay decide "+g.ID+" succeeded|failed|rerun") ||
		!strings.Contains(r.out, "waiting on "+g.ID) {
		t.Fatalf("status: %+v", r)
	}
}
