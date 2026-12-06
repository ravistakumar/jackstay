package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/journal"
)

// fileBytes returns the bytes of the file at p, or nil.
func fileBytes(p string) []byte {
	b, _ := os.ReadFile(p)
	return b
}

// clean on a completed run: --dry-run says what it would do and changes
// nothing; clean removes the worktree and the run's refs and keeps the
// unmerged branch; --force deletes the branch too; again, there is nothing
// to clean. The journal and the ledger are never touched.
func TestCleanCompletedRun(t *testing.T) {
	f := newFixture(t, true)
	s := state(t, f.home, f.run)
	wt, branch := s.Worktree, s.Created.Branch
	gitT(t, f.repo, "update-ref", "refs/jackstay/"+f.run+"/failed/build.1.1", s.Head)
	journalBefore, ledgerBefore := fileBytes(runPath(f.home, f.run)), fileBytes(filepath.Join(f.home, "ledger.log"))

	r := cliRun(t, f.env, "clean", "--dry-run", f.run)
	if r.code != ExitOK {
		t.Fatalf("clean --dry-run: %+v", r)
	}
	for _, want := range []string{
		"would remove the worktree " + wt,
		"would delete 1 ref under refs/jackstay/" + f.run + "/",
		"would keep the branch " + branch + ": it is not merged into " + f.repo + "'s HEAD (--force deletes it)",
	} {
		if !strings.Contains(r.out, want) {
			t.Errorf("dry run does not say %q:\n%s", want, r.out)
		}
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("--dry-run removed the worktree: %v", err)
	}

	r = cliRun(t, f.env, "clean", f.run)
	if r.code != ExitOK {
		t.Fatalf("clean: %+v", r)
	}
	for _, want := range []string{"removed the worktree " + wt, "deleted 1 ref under refs/jackstay/" + f.run + "/", "kept the branch " + branch} {
		if !strings.Contains(r.out, want) {
			t.Errorf("clean does not say %q:\n%s", want, r.out)
		}
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatalf("the worktree is still there: %v", err)
	}
	if out := gitT(t, f.repo, "for-each-ref", "refs/jackstay/"); out != "" {
		t.Fatalf("refs left: %s", out)
	}
	if out := gitT(t, f.repo, "branch", "--list", branch); out == "" {
		t.Fatal("the unmerged branch was deleted without --force")
	}
	if out := gitT(t, f.repo, "worktree", "list", "--porcelain"); strings.Contains(out, wt) {
		t.Fatalf("the registration is still there:\n%s", out)
	}

	r = cliRun(t, f.env, "clean", "--force", f.run)
	if r.code != ExitOK || !strings.Contains(r.out, "deleted the branch "+branch) {
		t.Fatalf("clean --force: %+v", r)
	}
	if out := gitT(t, f.repo, "branch", "--list", branch); out != "" {
		t.Fatalf("the branch is still there: %s", out)
	}
	r = cliRun(t, f.env, "clean", "--force", f.run)
	if r.code != ExitOK || !strings.Contains(r.out, "nothing to clean") {
		t.Fatalf("clean again: %+v", r)
	}
	if !bytes.Equal(fileBytes(runPath(f.home, f.run)), journalBefore) || !bytes.Equal(fileBytes(filepath.Join(f.home, "ledger.log")), ledgerBefore) {
		t.Fatal("clean changed the journal or the ledger")
	}
	if held := heldLock(f.home); held {
		t.Fatal("clean started the daemon")
	}
	// verify still passes: the run's commits are still in the repository.
	if r := cliRun(t, f.env, "verify", f.run); r.code != ExitOK {
		t.Fatalf("verify after clean: %+v", r)
	}
}

// A branch merged into the repository's HEAD is deleted without --force.
func TestCleanMergedBranch(t *testing.T) {
	f := newFixture(t, true)
	branch := state(t, f.home, f.run).Created.Branch
	gitT(t, f.repo, "merge", "-q", "--ff-only", branch)
	r := cliRun(t, f.env, "clean", f.run)
	if r.code != ExitOK || !strings.Contains(r.out, "deleted the branch "+branch) {
		t.Fatalf("clean: %+v", r)
	}
}

// A live run is refused by name; --all leaves it alone and cleans the rest.
func TestCleanRefusesALiveRun(t *testing.T) {
	f := newFixture(t, false) // waiting at its gate
	r := cliRun(t, f.env, "clean", f.run)
	if r.code != ExitRefused || !strings.Contains(r.errOut, f.run+" is running") {
		t.Fatalf("clean of a live run: %+v", r)
	}
	wt := state(t, f.home, f.run).Worktree
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("the live run's worktree: %v", err)
	}
	r = cliRun(t, f.env, "clean", "--all")
	if r.code != ExitOK || !strings.Contains(r.out, "skipped "+f.run+": it is running") {
		t.Fatalf("clean --all: %+v", r)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("clean --all removed a live run's worktree: %v", err)
	}
	if r := cliRun(t, f.env, "clean"); r.code != ExitUsage {
		t.Fatalf("clean with no run: %+v", r)
	}
}

// A worktree whose registration was rewritten is reported and left alone;
// --force removes it.
func TestCleanTamperedRegistration(t *testing.T) {
	f := newFixture(t, true)
	wt := state(t, f.home, f.run).Worktree
	gitfile := strings.TrimPrefix(strings.TrimSpace(string(fileBytes(filepath.Join(wt, ".git")))), "gitdir: ")
	if err := os.WriteFile(filepath.Join(gitfile, "gitdir"), []byte(filepath.Join(t.TempDir(), "elsewhere", ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := cliRun(t, f.env, "clean", f.run)
	if r.code != ExitError || !strings.Contains(r.errOut, "is still there") || !strings.Contains(r.errOut, "--force") {
		t.Fatalf("clean of a tampered worktree: %+v", r)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("the tampered worktree was removed without --force: %v", err)
	}
	r = cliRun(t, f.env, "clean", "--force", f.run)
	if r.code != ExitOK {
		t.Fatalf("clean --force: %+v", r)
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatalf("the worktree is still there: %v", err)
	}
}

// heldLock reports whether a daemon holds home's lock.
func heldLock(home string) bool {
	held, _, _ := journal.ProbeLock(home)
	return held
}

// Once clean deleted an unmerged branch and git collected its commits,
// verify reports them as not checked, cleaned, rather than tampered with.
// While the branch exists a missing commit is still a failure.
func TestVerifyAfterCleanAndGC(t *testing.T) {
	f := newFixture(t, true)
	branch := state(t, f.home, f.run).Created.Branch
	if r := cliRun(t, f.env, "clean", "--force", f.run); r.code != ExitOK {
		t.Fatalf("clean: %+v", r)
	}
	gitT(t, f.repo, "reflog", "expire", "--expire=now", "--all")
	gitT(t, f.repo, "gc", "-q", "--prune=now")
	r := cliRun(t, f.env, "verify", f.run)
	if r.code != ExitOK || !strings.Contains(r.out+r.errOut, "not checked: the branch "+branch+" is gone") {
		t.Fatalf("verify after clean and gc: %+v", r)
	}
	// The same missing commit with the branch back (at the base) fails.
	gitT(t, f.repo, "branch", branch, state(t, f.home, f.run).BaseCommit)
	if r := cliRun(t, f.env, "verify", f.run); r.code == ExitOK {
		t.Fatalf("verify with the branch there and a commit missing: %+v", r)
	}
}

// wfFail is one command stage that fails, after leaving a file behind.
const wfFail = `{"version": 1, "stages": [
  {"id": "build", "type": "command", "run": ["echo half > half.txt", "exit 3"], "timeout": "10m"}
]}`

// failedRun makes a run of wfFail through a daemon in this process and
// waits for it to fail; the daemon is stopped before it returns.
func failedRun(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{home: newHome(t), repo: initRepo(t, wfFail)}
	f.env, _, _ = testEnv(t, f.home, f.repo)
	f.d = startDaemon(t, f.home)
	r := cliRun(t, f.env, "run", "--detach", "fail")
	if r.code != 0 {
		t.Fatalf("run: %+v", r)
	}
	f.run = strings.Fields(r.out)[0]
	waitStatus(t, f.home, f.run, engine.StatusFailed)
	f.d.stop(t)
	return f
}

// holdChildLock takes the child.lock of attempt att of f's run, as a
// straggler would hold it, until the test ends.
func holdChildLock(t *testing.T, f *fixture, att string) string {
	t.Helper()
	p := filepath.Join(f.home, "runs", f.run, "attempts", att, "child.lock")
	fd, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fd.Close() })
	if err := syscall.Flock(int(fd.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	return p
}

// A failed run is cleaned, unless a process it started still holds a
// child.lock: then it is refused, with the lsof that finds the process.
func TestCleanFailedRun(t *testing.T) {
	f := failedRun(t)
	lock := holdChildLock(t, f, "build.1.1")
	r := cliRun(t, f.env, "clean", f.run)
	if r.code != ExitRefused || !strings.Contains(r.errOut, "still holds "+lock) || !strings.Contains(r.errOut, "lsof") {
		t.Fatalf("clean beside a straggler: %+v", r)
	}
	os.Remove(lock) // a new file: the old one stays locked, unlinked
	if r := cliRun(t, f.env, "clean", f.run); r.code != ExitOK || !strings.Contains(r.out, "removed the worktree") {
		t.Fatalf("clean: %+v", r)
	}
}
