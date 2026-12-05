package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackstay-run/jackstay/engine"
	"github.com/jackstay-run/jackstay/internal/journal"
	"github.com/jackstay-run/jackstay/internal/mailbox"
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
	// The gate is no longer open: nothing is sent.
	if r := cliRun(t, f.env, "approve", g.ID, "--run", f.run); r.code != 1 || !strings.Contains(r.errOut, "no open gate") {
		t.Fatalf("second approve: %+v", r)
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
}
