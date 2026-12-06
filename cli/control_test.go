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

// up starts the daemon and clears the markers; down writes `stopped`,
// stops it and waits for the lock. status works with no daemon, and
// approve after down starts one again.
func TestUpDownAndApproveAfterDown(t *testing.T) {
	f := newFixture(t, false)
	g := waitGate(t, f.home, f.run)
	os.WriteFile(filepath.Join(f.home, "daemon.err"), []byte("old failure"), 0o600)
	os.WriteFile(filepath.Join(f.home, "stopped"), nil, 0o600)
	r := cliRun(t, f.env, "up")
	if r.code != 0 || !strings.Contains(r.out, "daemon running") {
		t.Fatalf("up: %+v", r)
	}
	for _, m := range []string{"stopped", "daemon.err"} {
		if _, err := os.Stat(filepath.Join(f.home, m)); err == nil {
			t.Fatalf("up left %s", m)
		}
	}
	if held, _, _ := journal.ProbeLock(f.home); !held {
		t.Fatal("up: no daemon")
	}
	if r := cliRun(t, f.env, "up"); r.code != 0 || !strings.Contains(r.out, "already running") {
		t.Fatalf("up again: %+v", r)
	}

	r = cliRun(t, f.env, "down")
	if r.code != 0 || !strings.Contains(r.out, "daemon stopped") {
		t.Fatalf("down: %+v", r)
	}
	if held, _, _ := journal.ProbeLock(f.home); held {
		t.Fatal("down: the daemon still holds the lock")
	}
	if _, err := os.Stat(filepath.Join(f.home, "stopped")); err != nil {
		t.Fatalf("down wrote no stopped marker: %v", err)
	}
	if names, _ := mailbox.Inbox(f.home).List(); len(names) != 0 {
		t.Fatalf("down left %v in the inbox", names)
	}
	if r := cliRun(t, f.env, "down"); r.code != 0 || !strings.Contains(r.out, "not running") {
		t.Fatalf("down again: %+v", r)
	}

	if r := cliRun(t, f.env, "status"); r.code != 0 || !strings.Contains(r.out, f.run) {
		t.Fatalf("status after down: %+v", r)
	}
	if r := cliRun(t, f.env, "approve", g.ID); r.code != 0 {
		t.Fatalf("approve after down: %+v", r)
	}
	if held, _, _ := journal.ProbeLock(f.home); !held {
		t.Fatal("approve after down started no daemon")
	}
	if _, err := os.Stat(filepath.Join(f.home, "stopped")); err == nil {
		t.Fatal("approve left the stopped marker")
	}
	waitStatus(t, f.home, f.run, engine.StatusCompleted)

	// A command the engine refuses exits 3: the run is over.
	if r := cliRun(t, f.env, "cancel", f.run); r.code != 3 || !strings.Contains(r.errOut, "run_sealed") {
		t.Fatalf("cancel of a completed run: %+v", r)
	}
	cliRun(t, f.env, "down")
}

// reject fails the run; retry re-enters a stage; cancel ends the run.
func TestCancelAndRetry(t *testing.T) {
	f := newFixture(t, false)
	g := waitGate(t, f.home, f.run)
	startDaemon(t, f.home)
	if r := cliRun(t, f.env, "retry", f.run); r.code != 3 || !strings.Contains(r.errOut, "illegal") {
		t.Fatalf("retry of a running run: %+v", r)
	}
	if r := cliRun(t, f.env, "reject", g.ID, "--comment", "no"); r.code != 0 {
		t.Fatalf("%+v", r)
	}
	waitStatus(t, f.home, f.run, engine.StatusFailed)
	r := cliRun(t, f.env, "retry", f.run, "--stage", "build")
	if r.code != 0 || !strings.Contains(r.out, "retried "+f.run) {
		t.Fatalf("retry: %+v", r)
	}
	g2 := waitGate(t, f.home, f.run)
	if g2.ID == g.ID {
		t.Fatalf("the same gate %s after a retry", g2.ID)
	}
	r = cliRun(t, f.env, "cancel", f.run, "--reason", "enough")
	if r.code != 0 || !strings.Contains(r.out, "cancel requested") {
		t.Fatalf("cancel: %+v", r)
	}
	waitStatus(t, f.home, f.run, engine.StatusCancelled)
	if r := cliRun(t, f.env, "status", f.run); r.code != 0 || strings.Contains(r.out, "▶") || strings.Contains(r.out, " active ") {
		t.Fatalf("status of a cancelled run shows an active stage: %+v", r)
	}
	// A refusal reads as a sentence, with its code last: no engine-internal
	// error chain.
	r = cliRun(t, f.env, "retry", f.run)
	if r.code != 3 || strings.Contains(r.errOut, "engine:") || !strings.Contains(r.errOut, "jackstay retry: refused: ") || !strings.HasSuffix(strings.TrimSpace(r.errOut), "(run_sealed)") {
		t.Fatalf("retry of a cancelled run: %+v", r)
	}
	if r := cliRun(t, f.env, "cancel"); r.code != 2 {
		t.Fatalf("cancel with no run: %+v", r)
	}
}

// With no daemon able to start, a command stays queued and the CLI says so.
func TestQueuedWhenNoDaemonStarts(t *testing.T) {
	home := newHome(t)
	env, _, _ := testEnv(t, home, t.TempDir())
	env.Exe = "/bin/true"
	r := cliRun(t, env, "cancel", "run_01abc")
	if r.code != 1 || !strings.Contains(r.errOut, "queued") {
		t.Fatalf("%+v", r)
	}
	if names, _ := mailbox.Inbox(home).List(); len(names) != 1 {
		t.Fatalf("inbox %v", names)
	}
}

// A reply that does not come in time leaves the command queued: exit 0
// with a note.
func TestReplyTimeoutIsNotAnError(t *testing.T) {
	home := newHome(t)
	env, _, _ := testEnv(t, home, t.TempDir())
	// Stand in for a daemon that has started (it holds the lock and says
	// it is ready) and never answers.
	dir, err := journal.OpenDir(home, journal.DirOptions{Version: "test", NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close(true)
	if err := dir.MarkReady(); err != nil {
		t.Fatal(err)
	}
	env.Wait = 300 * time.Millisecond
	r := cliRun(t, env, "cancel", "run_01abc")
	if r.code != 0 || !strings.Contains(r.errOut, "queued") {
		t.Fatalf("%+v", r)
	}
}
