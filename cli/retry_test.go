package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/daemon"
	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/gitws"
	"github.com/ravistakumar/jackstay/internal/journal"
)

// The wait before an agent stage's next attempt reads as what will happen,
// when, and why.
func TestRetryLine(t *testing.T) {
	now := time.Date(2030, 1, 2, 15, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		r    retryJSON
		want string
	}{
		{retryJSON{Mode: engine.RetryResume, At: now.Add(58 * time.Second), Count: 2, Max: 3, Class: "transient", Reason: "exit status 1"},
			"resuming in 58s (2/3): transient, exit status 1"},
		{retryJSON{Mode: engine.RetryResume, At: now.Add(10 * time.Second), Count: 1, Max: 3, Class: "resume_unavailable", Reason: "the agent could not resume its session", Fresh: true},
			"starting a fresh session in 10s (1/3): resume_unavailable, the agent could not resume its session"},
		{retryJSON{Mode: engine.RetryResume, At: now.Add(-time.Second), Count: 3, Max: 3, Class: "lost", Reason: "the agent was lost: gone"},
			"resuming now (3/3): lost, the agent was lost: gone"},
		{retryJSON{Mode: engine.RetryNudge, At: now, Count: 1, Class: engine.ClassNoComplete, Reason: "the agent stopped without calling jackstay_complete"},
			"nudging the agent now: the agent stopped without calling jackstay_complete"},
		{retryJSON{Mode: engine.RetryLimit, At: now.Add(90 * time.Minute), Count: 1, Class: "limit", Reason: "the usage limit was reached"},
			"waiting for the usage limit until 2030-01-02T16:30:00Z (in 1h30m0s): the usage limit was reached"},
	} {
		if got := tc.r.line(now); got != tc.want {
			t.Errorf("line(%+v)\n got %q\nwant %q", tc.r, got, tc.want)
		}
	}
}

// status shows the wait under the stage, and in the run list; --json has
// it as retry. Once the next attempt is requested there is no wait.
func TestStatusShowsRetry(t *testing.T) {
	at := time.Now().Add(time.Minute).UTC()
	s := engine.RunState{Status: engine.StatusRunning, Visit: 1, Attempts: map[string]engine.Attempt{
		"implement.1.a1": {ID: "implement.1.a1", Stage: "implement", Visit: 1, N: 1, Status: engine.AttemptStatusExited, Code: 1,
			Retry: &engine.AttemptRetryScheduled{Mode: engine.RetryResume, At: at, Count: 1, Class: "exit", Reason: "exit status 1"}},
	}}
	v := &runView{State: s}
	v.Records = []journal.Record{{Type: engine.EventStageEntered, Stage: "implement", Visit: 1, Data: []byte(`{"kind":"agent"}`)}}
	got := stages(v, nil)
	if len(got) != 1 || got[0].Retry == nil || got[0].Retry.Max != engine.MaxAgentResumes || !got[0].Retry.At.Equal(at) {
		t.Fatalf("stages = %+v", got)
	}
	if r := retryOf(s, "implement", 1); r == nil || r.Count != 1 {
		t.Fatalf("retryOf = %+v", r)
	}
	var out strings.Builder
	c := &cmd{env: Env{Stdout: &out}}
	c.printRun(statusJSON{Stages: got})
	if !strings.Contains(out.String(), "   resuming in ") || !strings.Contains(out.String(), "(1/3): exit, exit status 1") {
		t.Fatalf("printRun:\n%s", out.String())
	}

	s.Attempts["implement.1.a2"] = engine.Attempt{ID: "implement.1.a2", Stage: "implement", Visit: 1, N: 2, Status: engine.AttemptStatusRequested}
	if r := retryOf(s, "implement", 1); r != nil {
		t.Fatalf("retryOf after the next attempt = %+v", r)
	}
	delete(s.Attempts, "implement.1.a2")
	s.Status = engine.StatusFailed
	if r := retryOf(s, "implement", 1); r != nil {
		t.Fatalf("retryOf of a failed run = %+v", r)
	}
}

// attach prints the wait when it is scheduled, with how long it is.
func TestDescribeRetry(t *testing.T) {
	ts := time.Date(2030, 1, 2, 15, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ data, want string }{
		{`{"mode":"resume","at":"2030-01-02T15:00:10Z","count":1,"class":"exit","reason":"killed by signal KILL"}`,
			"attempt implement.1.a1 ended (exit: killed by signal KILL); resuming in 10s (1/3)"},
		{`{"mode":"resume","at":"2030-01-02T15:01:00Z","count":2,"class":"resume_unavailable","reason":"no session","fresh":true}`,
			"attempt implement.1.a1 ended (resume_unavailable: no session); starting a fresh session in 1m0s (2/3)"},
		{`{"mode":"nudge","at":"2030-01-02T15:00:00Z","count":1,"class":"no_complete","reason":"the agent stopped without calling jackstay_complete"}`,
			"attempt implement.1.a1 ended (no_complete: the agent stopped without calling jackstay_complete); nudging the agent now"},
		{`{"mode":"limit","at":"2030-01-02T15:15:00Z","count":1,"class":"limit","reason":"the usage limit was reached"}`,
			"attempt implement.1.a1 ended (limit: the usage limit was reached); waiting for the usage limit until 2030-01-02T15:15:00Z (in 15m0s)"},
	} {
		r := journal.Record{Type: engine.EventAttemptRetryScheduled, TS: ts, Stage: "implement", Visit: 1, Attempt: 1, Data: []byte(tc.data)}
		if got := describe(r); got != tc.want {
			t.Errorf("describe\n got %q\nwant %q", got, tc.want)
		}
	}
}

// jackstay retry --fresh keeps what the failed attempt left under
// refs/jackstay/<run>/failed/<attempt>, resets the worktree, and runs the
// stage again from its start.
func TestRetryFresh(t *testing.T) {
	f := failedRun(t)
	s := state(t, f.home, f.run)
	if _, err := os.Stat(filepath.Join(s.Worktree, "half.txt")); err != nil {
		t.Fatalf("the failed attempt left no half.txt: %v", err)
	}
	f.d = startDaemon(t, f.home)
	r := cliRun(t, f.env, "retry", "--fresh", f.run)
	if r.code != ExitOK || !strings.Contains(r.out, "retried "+f.run+" (fresh)") {
		t.Fatalf("retry --fresh: %+v", r)
	}
	eventually(t, 20e9, "build.2 to fail", func() bool {
		s := state(t, f.home, f.run)
		return s.Status == engine.StatusFailed && s.Visits["build"] == 2
	})
	s = state(t, f.home, f.run)
	if s.From == nil || !s.From.Fresh || !strings.Contains(s.From.Failure, "build") {
		t.Fatalf("from %+v", s.From)
	}
	ref := "refs/jackstay/" + f.run + "/failed/build.1.a1"
	if s.From.Snapshot != ref {
		t.Fatalf("snapshot %q, want %q", s.From.Snapshot, ref)
	}
	if got := gitT(t, f.repo, "show", ref+":half.txt"); got != "half" {
		t.Fatalf("the snapshot's half.txt = %q", got)
	}
	// attach shows the fresh retry.
	if r := cliRun(t, f.env, "attach", f.run); !strings.Contains(r.out, "run retried fresh") {
		t.Fatalf("attach: %+v", r)
	}
	// An unknown stage is refused by the engine's check.
	if r := cliRun(t, f.env, "retry", "--fresh", f.run, "nope"); r.code == ExitOK {
		t.Fatalf("retry --fresh of an unknown stage: %+v", r)
	}
}

// A retry, plain or fresh, is refused while a process the failed run
// started still holds a child.lock: it could still change the worktree.
func TestRetryRefusedBesideAStraggler(t *testing.T) {
	f := failedRun(t)
	lock := holdChildLock(t, f, "build.1.1")
	f.d = startDaemon(t, f.home)
	for _, args := range [][]string{{"retry", f.run}, {"retry", "--fresh", f.run}} {
		r := cliRun(t, f.env, args...)
		if r.code == ExitOK || !strings.Contains(r.errOut, lock) || !strings.Contains(r.errOut, "lsof") {
			t.Fatalf("%v beside a straggler: %+v", args, r)
		}
	}
	if st := state(t, f.home, f.run).Status; st != engine.StatusFailed {
		t.Fatalf("status %s after the refusals", st)
	}
	os.Remove(lock)
	if r := cliRun(t, f.env, "retry", f.run); r.code != ExitOK {
		t.Fatalf("retry once the lock is free: %+v", r)
	}
}

// A run that was cleaned has no worktree: a retry is refused, naming clean,
// rather than entering a stage on a removed worktree.
func TestRetryRefusedAfterClean(t *testing.T) {
	f := failedRun(t)
	if r := cliRun(t, f.env, "clean", f.run); r.code != ExitOK {
		t.Fatalf("clean: %+v", r)
	}
	f.d = startDaemon(t, f.home)
	for _, args := range [][]string{{"retry", f.run}, {"retry", "--fresh", f.run}} {
		r := cliRun(t, f.env, args...)
		if r.code == ExitOK || !strings.Contains(r.errOut, "jackstay clean") {
			t.Fatalf("%v after clean: %+v", args, r)
		}
	}
	if st := state(t, f.home, f.run).Status; st != engine.StatusFailed {
		t.Fatalf("status %s after the refusals", st)
	}
}

// The retry is decided under the repository's lock, the one clean holds
// while it checks and removes: a retry sent while clean holds it waits for
// it, so the two never interleave.
func TestRetryWaitsForTheRepositoryLock(t *testing.T) {
	f := failedRun(t)
	unlock, err := gitws.LockRepo(t.Context(), daemon.LocksDir(f.home), f.repo)
	if err != nil {
		t.Fatal(err)
	}
	f.d = startDaemon(t, f.home)
	done := make(chan result, 1)
	go func() { done <- cliRun(t, f.env, "retry", f.run) }()
	time.Sleep(1500 * time.Millisecond)
	if s := state(t, f.home, f.run); s.RetriedSeq != 0 || s.Visits["build"] != 1 {
		unlock()
		t.Fatalf("the retry went ahead while the repository was locked: %s, visits %v", s.Status, s.Visits)
	}
	unlock()
	select {
	case r := <-done:
		if r.code != ExitOK {
			t.Fatalf("retry once the lock is free: %+v", r)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("retry did not finish once the lock was free")
	}
}
