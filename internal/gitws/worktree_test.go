package gitws

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSlug(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"Add rate limiting to POST /login", "add-rate-limiting-to-post-login"},
		{"  Fix: the bug!!  ", "fix-the-bug"},
		{"ALREADY-slug_ish.v2", "already-slug-ish-v2"},
		{"---", "run"},
		{"", "run"},
		{"   ", "run"},
		{"日本語", "run"},
		{"café au lait", "caf-au-lait"},
		{strings.Repeat("a", 60), strings.Repeat("a", 40)},
		// Cutting at 40 must not leave a trailing dash.
		{strings.Repeat("a", 39) + " tail", strings.Repeat("a", 39)},
		{strings.Repeat("word ", 20), "word-word-word-word-word-word-word-word"},
	} {
		got := Slug(tc.in)
		if got != tc.want {
			t.Errorf("Slug(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if len(got) > 40 || strings.HasPrefix(got, "-") || strings.HasSuffix(got, "-") {
			t.Errorf("Slug(%q) = %q breaks the format", tc.in, got)
		}
	}
}

func TestSamePath(t *testing.T) {
	dir := t.TempDir()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if !samePath(dir, real) || !samePath(link, real) || !samePath(link+"/", real) {
		t.Error("symlinked spellings of one directory must compare equal")
	}
	// A path that does not exist yet still compares through its parent.
	if !samePath(filepath.Join(link, "new"), filepath.Join(real, "new")) {
		t.Error("missing leaf under a symlink must compare equal")
	}
	if samePath(filepath.Join(real, "a"), filepath.Join(real, "b")) {
		t.Error("different paths compared equal")
	}
}

func TestEnsureWorktreeCreates(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	base := gitT(t, repo, "rev-parse", "HEAD")
	wt := Worktree{Path: filepath.Join(t.TempDir(), "run_01"), Branch: "jackstay/add-thing-ab12", Base: base}

	head, reconciled, err := EnsureWorktree(t.Context(), repo, wt)
	if err != nil {
		t.Fatal(err)
	}
	if reconciled {
		t.Error("first call reported reconciled")
	}
	if head != base {
		t.Errorf("head = %s, want base %s", head, base)
	}
	if got := gitT(t, wt.Path, "rev-parse", "--abbrev-ref", "HEAD"); got != wt.Branch {
		t.Errorf("worktree is on %q, want %q", got, wt.Branch)
	}
	if got := gitT(t, wt.Path, "rev-parse", "HEAD"); got != base {
		t.Errorf("worktree HEAD = %s, want %s", got, base)
	}
	if b, err := os.ReadFile(filepath.Join(wt.Path, "a.txt")); err != nil || string(b) != "one\ntwo\nthree\n" {
		t.Errorf("worktree is missing the checked-out files: %v %q", err, b)
	}
	// --no-track: the branch has no upstream.
	if out := gitT(t, repo, "for-each-ref", "--format=%(upstream)", "refs/heads/"+wt.Branch); out != "" {
		t.Errorf("branch tracks %s", out)
	}
}

func TestEnsureWorktreeIdempotent(t *testing.T) {
	testEnv(t)
	r := newRun(t)

	head, reconciled, err := EnsureWorktree(t.Context(), r.repo, r.wt)
	if err != nil {
		t.Fatal(err)
	}
	if !reconciled || head != r.base {
		t.Errorf("second call = %s, %v; want %s, true", head, reconciled, r.base)
	}

	// After the agent's work the reconcile reports the branch's current head.
	writeFile(t, r.wt.Path, "work.txt", "work\n")
	gitT(t, r.wt.Path, "add", "-A")
	gitT(t, r.wt.Path, "commit", "-q", "-m", "work")
	want := gitT(t, r.wt.Path, "rev-parse", "HEAD")
	head, reconciled, err = EnsureWorktree(t.Context(), r.repo, r.wt)
	if err != nil {
		t.Fatal(err)
	}
	if !reconciled || head != want {
		t.Errorf("third call = %s, %v; want %s, true", head, reconciled, want)
	}
	if n := strings.Count(gitT(t, r.repo, "worktree", "list", "--porcelain"), "worktree "); n != 2 {
		t.Errorf("%d worktrees listed, want 2", n)
	}
}

func TestEnsureWorktreeRecoversBranchWithoutWorktree(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	base := gitT(t, repo, "rev-parse", "HEAD")
	wt := Worktree{Path: filepath.Join(t.TempDir(), "run_01"), Branch: "jackstay/x-ab12", Base: base}
	// The crash left the branch behind: `git worktree add -b` made it, then died.
	gitT(t, repo, "branch", wt.Branch, base)

	head, reconciled, err := EnsureWorktree(t.Context(), repo, wt)
	if err != nil {
		t.Fatal(err)
	}
	if reconciled || head != base {
		t.Errorf("got %s, %v; want %s, false", head, reconciled, base)
	}
	if got := gitT(t, wt.Path, "rev-parse", "--abbrev-ref", "HEAD"); got != wt.Branch {
		t.Errorf("worktree is on %q, want %q", got, wt.Branch)
	}
}

func TestEnsureWorktreeRefusesForeignBranch(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	base := gitT(t, repo, "rev-parse", "HEAD")
	// A branch of that name exists but holds unrelated history.
	gitT(t, repo, "checkout", "-q", "--orphan", "jackstay/x-ab12")
	gitT(t, repo, "commit", "-q", "--allow-empty", "-m", "unrelated")
	gitT(t, repo, "checkout", "-q", "main")
	wt := Worktree{Path: filepath.Join(t.TempDir(), "run_01"), Branch: "jackstay/x-ab12", Base: base}

	_, _, err := EnsureWorktree(t.Context(), repo, wt)
	if !errors.Is(err, ErrDiverged) {
		t.Fatalf("err = %v, want ErrDiverged", err)
	}
	if _, statErr := os.Stat(wt.Path); statErr == nil {
		t.Error("a worktree was created on the unrelated branch")
	}
}

func TestEnsureWorktreeRecoversDeletedDirectory(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	// Someone removed the directory by hand; git still has it registered.
	if err := os.RemoveAll(r.wt.Path); err != nil {
		t.Fatal(err)
	}
	head, reconciled, err := EnsureWorktree(t.Context(), r.repo, r.wt)
	if err != nil {
		t.Fatal(err)
	}
	if reconciled || head != r.base {
		t.Errorf("got %s, %v; want %s, false", head, reconciled, r.base)
	}
	if _, err := os.Stat(filepath.Join(r.wt.Path, "a.txt")); err != nil {
		t.Errorf("worktree was not restored: %v", err)
	}
}

func TestEnsureWorktreeRecoversStaleRegistrationElsewhere(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	// The branch is still registered at an old path that no longer exists, and
	// we are asked for a new path: git refuses until the old entry is pruned.
	if err := os.RemoveAll(r.wt.Path); err != nil {
		t.Fatal(err)
	}
	moved := r.wt
	moved.Path = filepath.Join(t.TempDir(), "run_01") // the data dir moved: same run, new parent
	head, reconciled, err := EnsureWorktree(t.Context(), r.repo, moved)
	if err != nil {
		t.Fatal(err)
	}
	if reconciled || head != r.base {
		t.Errorf("got %s, %v; want %s, false", head, reconciled, r.base)
	}
	if got := gitT(t, moved.Path, "rev-parse", "--abbrev-ref", "HEAD"); got != moved.Branch {
		t.Errorf("worktree is on %q", got)
	}
}

// Recovering the run's own stale registration removes that one alone: the
// user's worktree whose directory is missing stays registered.
func TestEnsureWorktreeRecoversOnlyItsOwnStaleRegistration(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	mine := filepath.Join(t.TempDir(), "mine")
	gitT(t, r.repo, "worktree", "add", "-q", "-b", "users-branch", mine)
	if err := os.RemoveAll(mine); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(r.wt.Path); err != nil {
		t.Fatal(err)
	}
	moved := r.wt
	moved.Path = filepath.Join(t.TempDir(), "run_01") // the data dir moved: same run, new parent
	if _, _, err := EnsureWorktree(t.Context(), r.repo, moved); err != nil {
		t.Fatal(err)
	}
	if out := gitT(t, r.repo, "worktree", "list", "--porcelain"); !strings.Contains(out, "users-branch") {
		t.Errorf("the user's stale registration was pruned:\n%s", out)
	}
}

func TestEnsureWorktreeUsesEmptyLeftoverDirectory(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	base := gitT(t, repo, "rev-parse", "HEAD")
	wt := Worktree{Path: filepath.Join(t.TempDir(), "run_01"), Branch: "jackstay/x-ab12", Base: base}
	// A half-finished add left the directory behind, not registered.
	if err := os.MkdirAll(wt.Path, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, repo, "branch", wt.Branch, base)
	head, _, err := EnsureWorktree(t.Context(), repo, wt)
	if err != nil {
		t.Fatal(err)
	}
	if head != base {
		t.Errorf("head = %s", head)
	}
	if _, err := os.Stat(filepath.Join(wt.Path, "README.md")); err != nil {
		t.Errorf("checkout missing: %v", err)
	}
}

func TestEnsureWorktreeKeepsForeignDirectory(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	base := gitT(t, repo, "rev-parse", "HEAD")
	wt := Worktree{Path: filepath.Join(t.TempDir(), "run_01"), Branch: "jackstay/x-ab12", Base: base}
	writeFile(t, wt.Path, "precious.txt", "not ours\n")

	if _, _, err := EnsureWorktree(t.Context(), repo, wt); err == nil {
		t.Fatal("want an error: the directory is occupied by something that is not a worktree")
	}
	if b, err := os.ReadFile(filepath.Join(wt.Path, "precious.txt")); err != nil || string(b) != "not ours\n" {
		t.Errorf("the occupant was damaged: %v %q", err, b)
	}
}

func TestEnsureWorktreeLockedNeedsAnUnlock(t *testing.T) {
	isolatedEnv(t) // serial: it sets addLockWait
	repo := initRepo(t)
	base := gitT(t, repo, "rev-parse", "HEAD")
	wt := Worktree{Path: filepath.Join(t.TempDir(), "run_01"), Branch: "jackstay/x-ab12", Base: base}
	// An add that died mid-checkout leaves its worktree locked; returning it
	// as done could hand out a half-populated tree.
	gitT(t, repo, "worktree", "add", "-q", "--lock", "--reason", "initializing", "--no-track", "-b", wt.Branch, wt.Path, base)
	setAddLockWait(t, 200*time.Millisecond)

	_, _, err := EnsureWorktree(t.Context(), repo, wt)
	if !errors.Is(err, ErrWorktreeLocked) {
		t.Fatalf("err = %v, want ErrWorktreeLocked", err)
	}
	// A lock left by a killed add never clears by itself, so a caller that
	// retries on ErrRetryable must not loop on it.
	if errors.Is(err, ErrRetryable) {
		t.Error("a locked worktree must not be retryable")
	}
	for _, want := range []string{"git worktree unlock", wt.Path} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	gitT(t, repo, "worktree", "unlock", wt.Path)
	if _, reconciled, err := EnsureWorktree(t.Context(), repo, wt); err != nil || !reconciled {
		t.Errorf("after unlock: reconciled=%v err=%v", reconciled, err)
	}
}

func setAddLockWait(t *testing.T, d time.Duration) {
	t.Helper()
	old := addLockWait
	addLockWait = d
	t.Cleanup(func() { addLockWait = old })
}

func setAddSettle(t *testing.T, d time.Duration) {
	t.Helper()
	old := addSettle
	addSettle = d
	t.Cleanup(func() { addSettle = old })
}

// A daemon killed during `worktree add` leaves git finishing the add, with
// the worktree locked as "initializing". The restarted daemon waits for that
// add (up to addLockWait from when the lock was taken) instead of failing the
// run for a person to unlock.
func TestEnsureWorktreeWaitsForAnAddInProgress(t *testing.T) {
	isolatedEnv(t) // serial: it sets addLockWait
	repo := initRepo(t)
	base := gitT(t, repo, "rev-parse", "HEAD")
	wt := Worktree{Path: filepath.Join(t.TempDir(), "run_01"), Branch: "jackstay/x-ab12", Base: base}
	gitT(t, repo, "worktree", "add", "-q", "--lock", "--reason", "initializing", "--no-track", "-b", wt.Branch, wt.Path, base)
	setAddLockWait(t, 30*time.Second)
	locked := filepath.Join(repo, ".git", "worktrees", "run_01", "locked")
	if _, err := os.Stat(locked); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		os.Remove(locked) // what git does when the add finishes
	}()
	start := time.Now()
	head, reconciled, err := EnsureWorktree(t.Context(), repo, wt)
	if err != nil || !reconciled || head != base {
		t.Fatalf("head=%s reconciled=%v err=%v", head, reconciled, err)
	}
	if d := time.Since(start); d < 250*time.Millisecond {
		t.Fatalf("returned after %v, before the add finished", d)
	}
}

// A lock someone took on purpose, or an "initializing" lock older than
// addLockWait, is not waited for.
func TestEnsureWorktreeDoesNotWaitForOtherLocks(t *testing.T) {
	isolatedEnv(t) // serial: it sets addLockWait
	repo := initRepo(t)
	base := gitT(t, repo, "rev-parse", "HEAD")
	setAddLockWait(t, 30*time.Second)
	for _, c := range []struct {
		name, reason string
		age          time.Duration
	}{
		{"user lock", "on a USB drive", 0},
		{"stale add", "initializing", time.Minute},
	} {
		t.Run(c.name, func(t *testing.T) {
			name := strings.ReplaceAll(c.name, " ", "-")
			wt := Worktree{Path: filepath.Join(t.TempDir(), name), Branch: "jackstay/" + name + "-ab12", Base: base}
			gitT(t, repo, "worktree", "add", "-q", "--lock", "--reason", c.reason, "--no-track", "-b", wt.Branch, wt.Path, base)
			if c.age > 0 {
				setAddLockWait(t, c.age/2)
				old := time.Now().Add(-c.age)
				if err := os.Chtimes(filepath.Join(repo, ".git", "worktrees", name, "locked"), old, old); err != nil {
					t.Fatal(err)
				}
			}
			start := time.Now()
			if _, _, err := EnsureWorktree(t.Context(), repo, wt); !errors.Is(err, ErrWorktreeLocked) {
				t.Fatalf("err = %v, want ErrWorktreeLocked", err)
			}
			if d := time.Since(start); d > 15*time.Second {
				t.Fatalf("waited %v", d)
			}
		})
	}
}

// An add that fails (git killed by SIGPIPE once the daemon that read its
// output is gone, say) removes its lock first and then its admin dir and
// worktree. EnsureWorktree must not take the moment between for a finished
// add and hand out a worktree that is about to vanish.
func TestEnsureWorktreeAfterAFailedAdd(t *testing.T) {
	isolatedEnv(t) // serial: it sets addLockWait
	repo := initRepo(t)
	base := gitT(t, repo, "rev-parse", "HEAD")
	wt := Worktree{Path: filepath.Join(t.TempDir(), "run_01"), Branch: "jackstay/x-ab12", Base: base}
	gitT(t, repo, "worktree", "add", "-q", "--lock", "--reason", "initializing", "--no-track", "-b", wt.Branch, wt.Path, base)
	setAddLockWait(t, 30*time.Second)
	// The goroutine below stands in for git's clean-up, 150 ms after the
	// lock goes. On a loaded machine (with -race) it has been scheduled more
	// than the default 1 s settle later; a real git removes its junk right
	// after the lock. A longer settle keeps the test about the order of
	// events, not the scheduler.
	setAddSettle(t, 5*time.Second)
	admin := filepath.Join(repo, ".git", "worktrees", "run_01")
	start := time.Now()
	var unlocked, cleaned time.Duration // when the stand-in did each step
	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(200 * time.Millisecond)
		os.Remove(filepath.Join(admin, "locked"))
		unlocked = time.Since(start)
		time.Sleep(150 * time.Millisecond)
		os.RemoveAll(admin)
		os.RemoveAll(wt.Path)
		cleaned = time.Since(start)
	}()
	if _, _, err := EnsureWorktree(t.Context(), repo, wt); err != nil {
		t.Fatal(err)
	}
	returned := time.Since(start)
	<-done // past the failed add's clean-up
	if _, err := os.Stat(filepath.Join(wt.Path, ".git")); err != nil {
		// The timings say whether the clean-up came later than the
		// settle allows (a stalled scheduler) or EnsureWorktree did not
		// wait for it.
		t.Fatalf("the worktree handed out is gone: %v (unlocked at %v, cleaned up at %v, EnsureWorktree returned at %v)",
			err, unlocked, cleaned, returned)
	}
}

// A failed `worktree add` unlocks first and removes its admin dir and
// worktree a moment later. A daemon that looks in that moment sees a
// registration that is unlocked and on the branch, exactly like a finished
// add. It must not hand that worktree out until the registration has stood
// still for addSettle: the unlock touched the admin dir, and the clean-up
// follows it within that time.
func TestEnsureWorktreeDuringAFailedAddsCleanUp(t *testing.T) {
	isolatedEnv(t) // serial: it sets addSettle
	repo := initRepo(t)
	base := gitT(t, repo, "rev-parse", "HEAD")
	wt := Worktree{Path: filepath.Join(t.TempDir(), "run_01"), Branch: "jackstay/x-ab12", Base: base}
	gitT(t, repo, "worktree", "add", "-q", "--lock", "--reason", "initializing", "--no-track", "-b", wt.Branch, wt.Path, base)
	setAddSettle(t, 2*time.Second)
	admin := filepath.Join(repo, ".git", "worktrees", "run_01")
	if err := os.Remove(filepath.Join(admin, "locked")); err != nil { // the failed add unlocks
		t.Fatal(err)
	}
	cleaned := make(chan struct{})
	go func() { // and cleans up a moment later
		defer close(cleaned)
		time.Sleep(300 * time.Millisecond)
		os.RemoveAll(admin)
		os.RemoveAll(wt.Path)
	}()
	_, _, err := EnsureWorktree(t.Context(), repo, wt)
	<-cleaned
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(wt.Path, ".git")); err != nil {
		t.Fatalf("the worktree handed out is gone: %v", err)
	}
}

// A registration whose admin dir has not changed for addSettle is handed out
// at once: the settle costs nothing for a worktree that is not new.
func TestEnsureWorktreeOldRegistrationNoWait(t *testing.T) {
	isolatedEnv(t) // serial: it sets addSettle
	repo := initRepo(t)
	base := gitT(t, repo, "rev-parse", "HEAD")
	wt := Worktree{Path: filepath.Join(t.TempDir(), "run_01"), Branch: "jackstay/x-ab12", Base: base}
	gitT(t, repo, "worktree", "add", "-q", "--no-track", "-b", wt.Branch, wt.Path, base)
	admin := filepath.Join(repo, ".git", "worktrees", "run_01")
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(admin, old, old); err != nil {
		t.Fatal(err)
	}
	setAddSettle(t, 10*time.Second)
	start := time.Now()
	if _, reconciled, err := EnsureWorktree(t.Context(), repo, wt); err != nil || !reconciled {
		t.Fatalf("reconciled=%v err=%v", reconciled, err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("waited %v for a registration untouched for an hour", d)
	}
}

// The wait is bounded by EnsureWorktree's own clock, so a lock file whose
// modification time is in the future cannot hold it longer than addLockWait.
func TestEnsureWorktreeWaitIsBoundedByItsOwnClock(t *testing.T) {
	isolatedEnv(t) // serial: it sets addLockWait
	repo := initRepo(t)
	base := gitT(t, repo, "rev-parse", "HEAD")
	wt := Worktree{Path: filepath.Join(t.TempDir(), "run_01"), Branch: "jackstay/x-ab12", Base: base}
	gitT(t, repo, "worktree", "add", "-q", "--lock", "--reason", "initializing", "--no-track", "-b", wt.Branch, wt.Path, base)
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(repo, ".git", "worktrees", "run_01", "locked"), future, future); err != nil {
		t.Fatal(err)
	}
	setAddLockWait(t, 300*time.Millisecond)
	start := time.Now()
	if _, _, err := EnsureWorktree(t.Context(), repo, wt); !errors.Is(err, ErrWorktreeLocked) {
		t.Fatalf("err = %v, want ErrWorktreeLocked", err)
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("waited %v for a lock dated in the future", d)
	}
}

// `worktree add` creates the admin dir before it takes its lock, and points
// HEAD at the branch only near the end. A daemon restarted in between finds a
// registration with no lock and a HEAD that names no branch: it waits for the
// add as it does for the lock, unless that HEAD is older than addLockWait.
func TestEnsureWorktreeWaitsForAHeadNotYetWritten(t *testing.T) {
	isolatedEnv(t) // serial: it sets addLockWait
	repo := initRepo(t)
	base := gitT(t, repo, "rev-parse", "HEAD")
	setAddLockWait(t, 30*time.Second)
	for _, c := range []struct {
		name  string
		age   time.Duration
		comes bool // the add finishes and HEAD names the branch
	}{
		{"add in progress", 0, true},
		{"old detached head", time.Hour, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			name := strings.ReplaceAll(c.name, " ", "-")
			wt := Worktree{Path: filepath.Join(t.TempDir(), name), Branch: "jackstay/" + name + "-ab12", Base: base}
			if _, _, err := EnsureWorktree(t.Context(), repo, wt); err != nil {
				t.Fatal(err)
			}
			head := filepath.Join(repo, ".git", "worktrees", name, "HEAD")
			if err := os.WriteFile(head, []byte(strings.Repeat("0", 40)+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if c.age > 0 {
				old := time.Now().Add(-c.age)
				if err := os.Chtimes(head, old, old); err != nil {
					t.Fatal(err)
				}
			}
			if c.comes {
				go func() {
					time.Sleep(300 * time.Millisecond)
					os.WriteFile(head, []byte("ref: refs/heads/"+wt.Branch+"\n"), 0o644)
				}()
			}
			start := time.Now()
			_, reconciled, err := EnsureWorktree(t.Context(), repo, wt)
			if c.comes {
				if err != nil || !reconciled {
					t.Fatalf("reconciled=%v err=%v", reconciled, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "not on branch") {
				t.Fatalf("err = %v, want the wrong-branch error", err)
			}
			if d := time.Since(start); d > 15*time.Second {
				t.Fatalf("waited %v for an old detached HEAD", d)
			}
		})
	}
}

// The add's output goes to TempDir when it is set (see TestRunGivesGitFilesNotPipes).
func TestEnsureWorktreeAddWritesToTempDir(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	base := gitT(t, repo, "rev-parse", "HEAD")
	tmp := filepath.Join(t.TempDir(), "tmp", "git") // made on first use
	wt := Worktree{Path: filepath.Join(t.TempDir(), "run_01"), Branch: "jackstay/x-ab12", Base: base, TempDir: tmp}
	if _, _, err := EnsureWorktree(t.Context(), repo, wt); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(tmp)
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("TempDir: %v %v", fi, err)
	}
	if entries, _ := os.ReadDir(tmp); len(entries) != 0 {
		t.Errorf("left behind in TempDir: %v", entries)
	}
}

func TestEnsureWorktreePrunesOnlyWhatItNeeds(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	base := gitT(t, repo, "rev-parse", "HEAD")
	// One of the user's own worktrees whose directory is missing (an unplugged
	// drive, say): git calls its registration prunable.
	theirs := Worktree{Path: filepath.Join(t.TempDir(), "theirs"), Branch: "feature-x", Base: base}
	if _, _, err := EnsureWorktree(t.Context(), repo, theirs); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(theirs.Path); err != nil {
		t.Fatal(err)
	}

	// An add that fails for a reason pruning cannot fix.
	occupied := Worktree{Path: filepath.Join(t.TempDir(), "run_01"), Branch: "jackstay/x-ab12", Base: base}
	writeFile(t, occupied.Path, "precious.txt", "not ours\n")
	if _, _, err := EnsureWorktree(t.Context(), repo, occupied); err == nil {
		t.Fatal("want an error: the directory is occupied")
	}
	badBase := Worktree{Path: filepath.Join(t.TempDir(), "run_02"), Branch: "jackstay/y-cd34", Base: "no-such-commit"}
	if _, _, err := EnsureWorktree(t.Context(), repo, badBase); err == nil {
		t.Fatal("want an error: the base does not exist")
	}

	list := gitT(t, repo, "worktree", "list", "--porcelain")
	if !strings.Contains(list, "theirs") || !strings.Contains(list, "prunable") {
		t.Errorf("an unrelated stale registration was pruned:\n%s", list)
	}
}

func TestEnsureWorktreeWrongBranchAtPath(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	other := r.wt
	other.Branch = "jackstay/other-cd34"
	if _, _, err := EnsureWorktree(t.Context(), r.repo, other); err == nil {
		t.Error("want an error when the path holds a different branch")
	}
}

func TestEnsureWorktreeValidatesInput(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	base := gitT(t, repo, "rev-parse", "HEAD")
	abs := filepath.Join(t.TempDir(), "w")
	for name, wt := range map[string]Worktree{
		"relative path": {Path: "w", Branch: "b", Base: base},
		"no branch":     {Path: abs, Base: base},
		"no base":       {Path: abs, Branch: "b"},
		"option branch": {Path: abs, Branch: "-x", Base: base},
		"option base":   {Path: abs, Branch: "b", Base: "--detach"},
	} {
		if _, _, err := EnsureWorktree(t.Context(), repo, wt); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

// snapshot captures everything about the user's checkout that the harness
// promises not to disturb.
type checkoutState struct {
	headFile, branch, head, status string
	index                          []byte
	files                          map[string]string
}

func captureCheckout(t *testing.T, repo string) checkoutState {
	t.Helper()
	idx, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	hf, err := os.ReadFile(filepath.Join(repo, ".git", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, name := range []string{"README.md", "a.txt", "staged.txt", "untracked.txt"} {
		if b, err := os.ReadFile(filepath.Join(repo, name)); err == nil {
			files[name] = string(b)
		}
	}
	return checkoutState{
		headFile: string(hf),
		branch:   gitT(t, repo, "symbolic-ref", "HEAD"),
		head:     gitT(t, repo, "rev-parse", "HEAD"),
		status:   gitT(t, repo, "status", "--porcelain"),
		index:    idx,
		files:    files,
	}
}

func TestEnsureWorktreeLeavesUserCheckoutAlone(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	base := gitT(t, repo, "rev-parse", "HEAD")
	// Make the checkout as awkward as possible: unstaged, staged and untracked work.
	writeFile(t, repo, "a.txt", "one\ntwo\nthree\nfour\n")
	writeFile(t, repo, "staged.txt", "staged\n")
	gitT(t, repo, "add", "staged.txt")
	writeFile(t, repo, "untracked.txt", "u\n")
	before := captureCheckout(t, repo)

	wt := Worktree{Path: filepath.Join(t.TempDir(), "run_01"), Branch: "jackstay/x-ab12", Base: base}
	for i := 0; i < 2; i++ { // create, then reconcile
		if _, _, err := EnsureWorktree(t.Context(), repo, wt); err != nil {
			t.Fatal(err)
		}
	}
	// Harness work inside the worktree must not leak out either.
	writeFile(t, wt.Path, "work.txt", "w\n")
	if _, _, _, err := Commit(t.Context(), CommitSpec{
		Repo: repo, Worktree: wt.Path, Message: "work", InputCommit: base, EffectID: "e.1",
		Run: "run_01", Stage: "implement", Journals: []string{"j1"}, Branch: wt.Branch, TempDir: testTmp(t),
	}); err != nil {
		t.Fatal(err)
	}

	after := captureCheckout(t, repo)
	if before.headFile != after.headFile || before.branch != after.branch || before.head != after.head {
		t.Errorf("HEAD moved: %+v -> %+v", before, after)
	}
	if before.status != after.status {
		t.Errorf("status changed:\n%s\n--\n%s", before.status, after.status)
	}
	if !bytes.Equal(before.index, after.index) {
		t.Error("the user's index was rewritten")
	}
	for name, content := range before.files {
		if after.files[name] != content {
			t.Errorf("%s changed in the user's checkout", name)
		}
	}
	if _, err := os.Stat(filepath.Join(repo, "work.txt")); err == nil {
		t.Error("worktree file appeared in the user's checkout")
	}
}

func TestRemoveWorktreeMerged(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	writeFile(t, r.wt.Path, "work.txt", "w\n")
	if _, _, _, err := Commit(t.Context(), r.spec("e.1")); err != nil {
		t.Fatal(err)
	}
	gitT(t, r.repo, "merge", "-q", "--ff-only", r.wt.Branch)

	if err := RemoveWorktree(t.Context(), r.repo, r.wt.Path, "run_01", true, r.wt.Branch, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(r.wt.Path); err == nil {
		t.Error("worktree directory still exists")
	}
	if out := gitT(t, r.repo, "worktree", "list", "--porcelain"); strings.Contains(out, "run_01") {
		t.Errorf("worktree still registered:\n%s", out)
	}
	if out := gitT(t, r.repo, "branch", "--list", r.wt.Branch); out != "" {
		t.Errorf("merged branch was kept: %s", out)
	}
}

func TestRemoveWorktreeUnmergedKeepsBranch(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	writeFile(t, r.wt.Path, "work.txt", "w\n")
	tip, _, _, err := Commit(t.Context(), r.spec("e.1"))
	if err != nil {
		t.Fatal(err)
	}

	err = RemoveWorktree(t.Context(), r.repo, r.wt.Path, "run_01", true, r.wt.Branch, false)
	if !errors.Is(err, ErrBranchUnmerged) {
		t.Fatalf("err = %v, want ErrBranchUnmerged", err)
	}
	// Everything else was still cleaned up, and the work is safe on the branch.
	if _, statErr := os.Stat(r.wt.Path); statErr == nil {
		t.Error("worktree directory still exists")
	}
	if got := gitT(t, r.repo, "rev-parse", r.wt.Branch); got != tip {
		t.Errorf("branch = %s, want %s", got, tip)
	}

	// Forced: the branch goes too. A second call is a no-op for the worktree.
	if err := RemoveWorktree(t.Context(), r.repo, r.wt.Path, "run_01", true, r.wt.Branch, true); err != nil {
		t.Fatal(err)
	}
	if out := gitT(t, r.repo, "branch", "--list", r.wt.Branch); out != "" {
		t.Errorf("forced removal kept the branch: %s", out)
	}
}

func TestRemoveWorktreeKeepsBranchUnlessAsked(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	if err := RemoveWorktree(t.Context(), r.repo, r.wt.Path, "run_01", false, r.wt.Branch, true); err != nil {
		t.Fatal(err)
	}
	if out := gitT(t, r.repo, "branch", "--list", r.wt.Branch); out == "" {
		t.Error("branch deleted although deleteBranch was false")
	}
}

func TestRemoveWorktreeDirtyAndRunRefs(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	// Uncommitted work and a failed-attempt snapshot: both go with `clean`.
	writeFile(t, r.wt.Path, "wip.txt", "wip\n")
	if _, err := SnapshotFailed(t.Context(), testTmp(t), r.repo, r.wt.Path, r.wt.Branch, "run_01", "implement.1.a1"); err != nil {
		t.Fatal(err)
	}
	gitT(t, r.repo, "update-ref", "refs/jackstay/run_02/failed/x", r.base) // another run's ref
	if out := gitT(t, r.repo, "for-each-ref", "refs/jackstay/run_01/"); out == "" {
		t.Fatal("fixture: snapshot ref missing")
	}

	if err := RemoveWorktree(t.Context(), r.repo, r.wt.Path, "run_01", true, r.wt.Branch, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(r.wt.Path); err == nil {
		t.Error("dirty worktree was not removed")
	}
	if out := gitT(t, r.repo, "for-each-ref", "refs/jackstay/run_01/"); out != "" {
		t.Errorf("run refs left behind:\n%s", out)
	}
	if out := gitT(t, r.repo, "for-each-ref", "refs/jackstay/run_02/"); out == "" {
		t.Error("another run's refs were deleted")
	}
}

func TestRemoveWorktreeAlreadyGone(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	// Directory deleted behind git's back, then cleaned: prune handles it.
	if err := os.RemoveAll(r.wt.Path); err != nil {
		t.Fatal(err)
	}
	if err := RemoveWorktree(t.Context(), r.repo, r.wt.Path, "run_01", false, "", false); err != nil {
		t.Fatal(err)
	}
	if out := gitT(t, r.repo, "worktree", "list", "--porcelain"); strings.Contains(out, "run_01") {
		t.Errorf("stale registration remains:\n%s", out)
	}
	// And never registered at all.
	if err := RemoveWorktree(t.Context(), r.repo, r.wt.Path, "run_01", false, "", false); err != nil {
		t.Errorf("second removal: %v", err)
	}
}

func TestRemoveWorktreeLeavesTheUsersOtherStaleRegistrations(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	// The user's own worktree, whose directory they have moved away: git would
	// call it prunable, and a prune is theirs to run, not jackstay clean's.
	mine := filepath.Join(t.TempDir(), "mine")
	gitT(t, r.repo, "worktree", "add", "-q", "-b", "users-branch", mine)
	if err := os.RemoveAll(mine); err != nil {
		t.Fatal(err)
	}
	if out := gitT(t, r.repo, "worktree", "list", "--porcelain"); !strings.Contains(out, "prunable") {
		t.Fatalf("fixture: the user's worktree is not prunable:\n%s", out)
	}

	if err := RemoveWorktree(t.Context(), r.repo, r.wt.Path, "run_01", true, r.wt.Branch, true); err != nil {
		t.Fatal(err)
	}
	out := gitT(t, r.repo, "worktree", "list", "--porcelain")
	if strings.Contains(out, "run_01") {
		t.Errorf("the run's worktree is still registered:\n%s", out)
	}
	if !strings.Contains(out, "users-branch") {
		t.Errorf("the user's registration was pruned:\n%s", out)
	}
}

func TestRemoveWorktreePrunesItsOwnMissingDirectory(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	mine := filepath.Join(t.TempDir(), "mine")
	gitT(t, r.repo, "worktree", "add", "-q", "-b", "users-branch", mine)
	if err := os.RemoveAll(mine); err != nil {
		t.Fatal(err)
	}
	// The run's directory is gone too: its registration is the stale one that
	// this call is for. Only that one is removed: `git worktree prune` would
	// drop the user's too, so it is not run.
	if err := os.RemoveAll(r.wt.Path); err != nil {
		t.Fatal(err)
	}
	if err := RemoveWorktree(t.Context(), r.repo, r.wt.Path, "run_01", true, r.wt.Branch, true); err != nil {
		t.Fatal(err)
	}
	out := gitT(t, r.repo, "worktree", "list", "--porcelain")
	if strings.Contains(out, "run_01") {
		t.Errorf("the run's stale registration remains:\n%s", out)
	}
	if !strings.Contains(out, "users-branch") || !strings.Contains(out, "prunable") {
		t.Errorf("the user's stale registration was pruned with the run's:\n%s", out)
	}
	if out := gitT(t, r.repo, "branch", "--list", r.wt.Branch); out != "" {
		t.Errorf("branch kept: %s", out)
	}
}

func TestRemoveWorktreeUsesTheRunItIsGiven(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	// A layout where the directory name is not the run ID (workspace.root: sibling).
	sib := Worktree{Path: filepath.Join(t.TempDir(), "myrepo-run_77"), Branch: "jackstay/sib-ef56", Base: r.base}
	if _, _, err := EnsureWorktree(t.Context(), r.repo, sib); err != nil {
		t.Fatal(err)
	}
	if _, err := SnapshotFailed(t.Context(), testTmp(t), r.repo, sib.Path, sib.Branch, "run_77", "implement.1.a1"); err != nil {
		t.Fatal(err)
	}
	gitT(t, r.repo, "update-ref", "refs/jackstay/run_01/failed/x", r.base)

	// A bad run is refused before anything is removed.
	if err := RemoveWorktree(t.Context(), r.repo, sib.Path, "bad/run", false, "", false); err == nil {
		t.Error("want an error for an invalid run")
	}
	if _, err := os.Stat(sib.Path); err != nil {
		t.Errorf("worktree removed despite the invalid run: %v", err)
	}

	if err := RemoveWorktree(t.Context(), r.repo, sib.Path, "run_77", false, "", false); err != nil {
		t.Fatal(err)
	}
	if out := gitT(t, r.repo, "for-each-ref", "refs/jackstay/run_77/"); out != "" {
		t.Errorf("run_77 refs left behind:\n%s", out)
	}
	if out := gitT(t, r.repo, "for-each-ref", "refs/jackstay/run_01/"); out == "" {
		t.Error("another run's refs were deleted")
	}
}

func TestDeleteRunRefsRejectsBadNames(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	for _, run := range []string{"", ".", "..", "a/b", "x y", "-r", "a..b", "x.lock"} {
		if err := DeleteRunRefs(t.Context(), repo, run); err == nil {
			t.Errorf("DeleteRunRefs(%q): want an error", run)
		}
	}
}

// A daemon killed while its `worktree add` ran leaves git finishing the add
// on its own. A restarted daemon that looked before that add registered
// anything starts an add of its own, which fails because the other one
// made the directory (or the branch) meanwhile. The failure is not the
// end: EnsureWorktree looks again, finds the other add's worktree, and
// reports it reconciled. (internal/crashtest saw this as `already exists`
// under load at inbox.after_reply.)
func TestEnsureWorktreeLosesARaceToAnotherAdd(t *testing.T) {
	isolatedEnv(t) // serial: it sets beforeAdd
	setAddSettle(t, 10*time.Millisecond)
	repo := initRepo(t)
	base := gitT(t, repo, "rev-parse", "HEAD")
	wt := Worktree{Path: filepath.Join(t.TempDir(), "run_01"), Branch: "jackstay/x-ab12", Base: base}
	beforeAdd = func() {
		beforeAdd = nil
		gitT(t, repo, "worktree", "add", "-q", "--no-track", "-b", wt.Branch, wt.Path, base)
	}
	t.Cleanup(func() { beforeAdd = nil })
	head, reconciled, err := EnsureWorktree(t.Context(), repo, wt)
	if err != nil || !reconciled || head != base {
		t.Fatalf("head=%s reconciled=%v err=%v", head, reconciled, err)
	}
	if n := strings.Count(gitT(t, repo, "worktree", "list", "--porcelain"), "worktree "); n != 2 {
		t.Errorf("%d worktrees listed, want 2", n)
	}
}

// ForgetRegistrations removes only registrations on the run's branch, and
// only for a run's branch.
func TestForgetRegistrations(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	mine := filepath.Join(t.TempDir(), "mine")
	gitT(t, r.repo, "worktree", "add", "-q", "-b", "users-branch", mine)
	if _, err := ForgetRegistrations(t.Context(), r.repo, "run_01", "users-branch"); err == nil {
		t.Fatal("a branch outside jackstay/ was accepted")
	}
	// HEAD is writable by whoever can write the admin dir: the user's entry
	// made to name the run's branch is still not the run's, since git named
	// it after its own directory, not after the run.
	if err := os.WriteFile(filepath.Join(r.repo, ".git", "worktrees", "mine", "HEAD"), []byte("ref: refs/heads/"+r.wt.Branch+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	n, err := ForgetRegistrations(t.Context(), r.repo, "run_01", r.wt.Branch)
	if err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if _, err := os.Stat(filepath.Join(r.repo, ".git", "worktrees", "mine")); err != nil {
		t.Fatalf("the user's admin dir, its HEAD on the run's branch, was removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(r.repo, ".git", "worktrees", "run_01")); !os.IsNotExist(err) {
		t.Fatalf("the run's admin dir: %v", err)
	}
}

// git names an admin dir after the worktree's directory, with a number
// appended when the name is taken: run_01, run_011, run_012, and only those
// are the run's.
func TestRunAdminName(t *testing.T) {
	for name, want := range map[string]bool{
		"run_01": true, "run_011": true, "run_0123": true,
		"run_0": false, "run_01x": false, "run_01-1": false, "mine": false, "": false,
	} {
		if got := runAdminName(name, "run_01"); got != want {
			t.Errorf("runAdminName(%q) = %v, want %v", name, got, want)
		}
	}
}
