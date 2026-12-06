package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravistakumar/jackstay/engine"
)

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
