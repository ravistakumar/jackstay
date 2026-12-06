package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/internal/mailbox"
)

// A daemon killed after journaling a command's outcome (inbox.after_append)
// or after writing its reply (inbox.after_reply) leaves the command in the
// inbox; the next daemon answers it from the journal: one outcome, a reply,
// the file gone. TestCrash/inbox_redelivery in design appendix L.
func TestCrashInboxRedelivery(t *testing.T) {
	for _, fp := range []string{mailbox.InboxAfterAppend.Name(), mailbox.InboxAfterReply.Name()} {
		t.Run(fp+"/create", func(t *testing.T) {
			home := newHome(t, true)
			repo, _ := initRepo(t)
			c := sendCreate(t, home, repo, "gate", wfGateOnly, testVars(nil), nil)
			crashOnce(t, home, fp)
			r := waitReplyFresh(t, home, c.ID)
			if !r.OK {
				t.Fatalf("reply %+v", r.Error)
			}
			run, _ := engine.RunIDFor(c.ID)
			created := 0
			for _, rec := range ledgerRecords(t, home, journal.TypeRunCreated) {
				if rec.Cause == "cmd:"+c.ID {
					created++
				}
			}
			if created != 1 {
				t.Fatalf("%d ledger run.created for the command, want 1", created)
			}
			if recs := runRecords(t, home, run); len(recs) == 0 || recs[0].Cause != "cmd:"+c.ID {
				t.Fatalf("run journal %v", recs)
			}
			eventually(t, 5*time.Second, "an empty inbox", func() bool { return len(inboxNames(t, home)) == 0 })
		})
		t.Run(fp+"/ledger", func(t *testing.T) {
			home := newHome(t, true)
			c := send(t, home, engine.CmdRunCancel, "run_01JABCDEFGHJKMNPQRSTVWXYZ0", engine.CancelArgs{})
			crashOnce(t, home, fp)
			r := waitReplyFresh(t, home, c.ID)
			if r.OK || r.Error == nil || r.Error.Code != "not_found" {
				t.Fatalf("reply %+v %+v", r, r.Error)
			}
			n := 0
			for _, rec := range ledgerRecords(t, home, engine.EventCommandRejected) {
				if rec.Cause == "cmd:"+c.ID {
					n++
				}
			}
			if n != 1 {
				t.Fatalf("%d ledger outcomes for the command, want 1", n)
			}
			eventually(t, 5*time.Second, "an empty inbox", func() bool { return len(inboxNames(t, home)) == 0 })
		})
	}
}

// crashOnce runs a daemon that is killed at failpoint fp, checks it died
// there with the command still in the inbox, and starts a fresh daemon.
func crashOnce(t *testing.T, home, fp string) {
	t.Helper()
	log := filepath.Join(home, "fp.log")
	s := startSub(t, home, "JACKSTAY_FAILPOINT="+fp, "JACKSTAY_FAILPOINT_LOG="+log)
	s.waitExit(t, 20*time.Second)
	if ws, ok := s.state().Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("the daemon was not killed at %s: %v; log:\n%s", fp, s.state(), daemonLog(home))
	}
	if b, _ := os.ReadFile(log); !strings.Contains(string(b), fp) {
		t.Fatalf("failpoint %s not hit; hits:\n%s", fp, b)
	}
	if len(inboxNames(t, home)) != 1 {
		t.Fatalf("inbox %v after the crash, want the command", inboxNames(t, home))
	}
	// A reply written before the crash must not satisfy the check below.
	files, _ := filepath.Glob(filepath.Join(home, "replies", "cmd_*.json"))
	for _, f := range files {
		os.Remove(f)
	}
	startSub(t, home)
}

// waitReplyFresh waits for a reply written by the restarted daemon.
func waitReplyFresh(t *testing.T, home, cmdID string) mailbox.Reply {
	t.Helper()
	return waitReply(t, home, cmdID, 20*time.Second)
}

// The headline: the daemon is SIGKILLed while a step runs. The child goes
// on; a new daemon reattaches; the run completes; the step ran once.
// TestCrash/kill_during_step in design appendix L.
func TestCrashKillDuringStep(t *testing.T) {
	home := newHome(t, true) // stopped: this test restarts the daemon itself
	repo, _ := initRepo(t)
	d := startSub(t, home)
	waitLock(t, home, 10*time.Second)
	gate := gatedStep(t)
	c := sendCreate(t, home, repo, "count", gate.cmd, testVars(nil), nil)
	run, _ := engine.RunIDFor(c.ID)
	gate.waitWaiting(t)
	eventually(t, 20*time.Second, "attempt.started", func() bool {
		return hasType(runRecords(t, home, run), engine.EventAttemptStarted)
	})
	// The step is under way and cannot finish before the gate opens.
	if _, err := os.Stat(filepath.Join(home, "worktrees", run, "count.txt")); !os.IsNotExist(err) {
		t.Fatalf("count.txt before the kill: %v", err)
	}
	if err := d.proc.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	d.waitExit(t, 5*time.Second)
	if held, _, _ := journal.ProbeLock(home); held {
		t.Fatal("the lock is held after the kill")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	started, err := Ensure(ctx, testExe(t), home)
	if err != nil || !started {
		t.Fatalf("Ensure = %v, %v; log:\n%s", started, err, daemonLog(home))
	}
	gate.open(t)
	eventually(t, 30*time.Second, "the run to complete", func() bool {
		return runState(t, home, run).Status == engine.StatusCompleted
	})
	checkRanOnce(t, home, run)
	if !hasType(runRecords(t, home, run), engine.EventRunRecovered) {
		t.Fatal("no run.recovered")
	}
}

// checkRanOnce checks count.txt has one line and the journal one
// attempt.started for the stage's first attempt.
func checkRanOnce(t *testing.T, home, run string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(home, "worktrees", run, "count.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "done\n" {
		t.Fatalf("count.txt = %q, want one line", b)
	}
	n := 0
	for _, r := range runRecords(t, home, run) {
		if r.Type == engine.EventAttemptStarted {
			if r.Stage != "work" || r.Visit != 1 || r.Attempt != 1 {
				t.Fatalf("attempt.started for %s.%d.a%d", r.Stage, r.Visit, r.Attempt)
			}
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d attempt.started, want 1", n)
	}
}

// Self-healing: with no `stopped` marker, the shim notices the killed
// daemon and starts a new one, which finishes the run. This waits on the
// shim's own lock check (every 3s), so it takes up to about 15s.
func TestShimRestartsKilledDaemon(t *testing.T) {
	if testing.Short() {
		t.Skip("waits on the shim's self-heal (up to ~15s)")
	}
	home := newHome(t, false)
	repo, _ := initRepo(t)
	d := startSub(t, home)
	waitLock(t, home, 10*time.Second)
	gate := gatedStep(t)
	c := sendCreate(t, home, repo, "count", gate.cmd, testVars(nil), nil)
	run, _ := engine.RunIDFor(c.ID)
	gate.waitWaiting(t)
	eventually(t, 20*time.Second, "the attempt to start", func() bool {
		return hasType(runRecords(t, home, run), engine.EventAttemptStarted)
	})
	if err := d.proc.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	d.waitExit(t, 5*time.Second)
	eventually(t, 15*time.Second, "the shim to start a new daemon", func() bool {
		held, info, _ := journal.ProbeLock(home)
		return held && info.Ready && info.PID != d.proc.Pid
	})
	gate.open(t)
	eventually(t, 30*time.Second, "the run to complete", func() bool {
		return runState(t, home, run).Status == engine.StatusCompleted
	})
	checkRanOnce(t, home, run)
}

// stepGate is a command step that says it is running, then waits for a
// marker file before it appends to count.txt, so a test controls when the
// step can end.
type stepGate struct {
	cmd           string
	waiting, goOn string
}

func gatedStep(t *testing.T) stepGate {
	dir := t.TempDir()
	g := stepGate{waiting: filepath.Join(dir, "waiting"), goOn: filepath.Join(dir, "go")}
	g.cmd = wfCommand("touch '" + g.waiting + "'; while [ ! -e '" + g.goOn + "' ]; do sleep 0.05; done; echo done >> count.txt")
	return g
}

// waitWaiting waits until the step is running and waiting for the gate.
func (g stepGate) waitWaiting(t *testing.T) {
	t.Helper()
	eventually(t, 20*time.Second, "the step to be waiting", func() bool {
		_, err := os.Stat(g.waiting)
		return err == nil
	})
}

// open lets the step finish.
func (g stepGate) open(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(g.goOn, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}
