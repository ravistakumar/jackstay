package gitws

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runPlainCommit makes a commit with ordinary git, hooks and all.
func runPlainCommit(t *testing.T, dir string) error {
	t.Helper()
	cmd := exec.Command("git", "commit", "-q", "-m", "plain")
	cmd.Dir = dir
	return cmd.Run()
}

func commitCount(t *testing.T, dir, base string) string {
	t.Helper()
	return gitT(t, dir, "rev-list", "--count", base+"..HEAD")
}

func TestCommitCreatesOneCommitWithTrailers(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	writeFile(t, r.wt.Path, "feature.go", "package x\n")
	writeFile(t, r.wt.Path, "a.txt", "one\ntwo\nthree\nfour\n")

	sha, empty, reconciled, err := Commit(t.Context(), r.spec("implement.1.commit"))
	if err != nil {
		t.Fatal(err)
	}
	if empty || reconciled {
		t.Errorf("empty=%v reconciled=%v, want both false", empty, reconciled)
	}
	if head := gitT(t, r.wt.Path, "rev-parse", "HEAD"); sha != head {
		t.Errorf("sha = %s, HEAD = %s", sha, head)
	}
	if n := commitCount(t, r.wt.Path, r.base); n != "1" {
		t.Errorf("%s commits, want 1", n)
	}
	if got := gitT(t, r.wt.Path, "rev-parse", sha+"^"); got != r.base {
		t.Errorf("parent = %s, want %s", got, r.base)
	}
	if st := gitT(t, r.wt.Path, "status", "--porcelain"); st != "" {
		t.Errorf("tree not clean after commit:\n%s", st)
	}

	wantMsg := "implement: add feature\n\n" +
		"Jackstay-Run: run_01\n" +
		"Jackstay-Stage: implement\n" +
		"Jackstay-Effect: implement.1.commit\n" +
		"Jackstay-Journal: ab12cd34"
	if got := gitT(t, r.wt.Path, "log", "-1", "--format=%B", sha); got != wantMsg {
		t.Errorf("message:\n%s\nwant:\n%s", got, wantMsg)
	}
	tr, err := Trailers(t.Context(), r.repo, sha)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"Jackstay-Run":     "run_01",
		"Jackstay-Stage":   "implement",
		"Jackstay-Effect":  "implement.1.commit",
		"Jackstay-Journal": "ab12cd34",
	}
	if len(tr) != len(want) {
		t.Errorf("trailers = %v", tr)
	}
	for k, v := range want {
		if tr[k] != v {
			t.Errorf("trailer %s = %q, want %q", k, tr[k], v)
		}
	}
}

func TestCommitIdentity(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	writeFile(t, r.wt.Path, "f.txt", "x\n")
	sha, _, _, err := Commit(t.Context(), r.spec("implement.1.commit"))
	if err != nil {
		t.Fatal(err)
	}
	got := gitT(t, r.wt.Path, "log", "-1", "--format=%an <%ae>|%cn <%ce>", sha)
	if want := "Ada Lovelace <ada@example.com>|jackstay <ada@example.com>"; got != want {
		t.Errorf("identity = %q, want %q", got, want)
	}
}

func TestCommitIdentityFollowsUserEmailFromEnvironment(t *testing.T) {
	isolatedEnv(t)
	r := newRun(t)
	t.Setenv("GIT_AUTHOR_NAME", "Grace Hopper")
	t.Setenv("GIT_AUTHOR_EMAIL", "grace@example.org")
	t.Setenv("GIT_COMMITTER_NAME", "Grace Hopper")
	t.Setenv("GIT_COMMITTER_EMAIL", "grace@example.org")
	writeFile(t, r.wt.Path, "f.txt", "x\n")
	sha, _, _, err := Commit(t.Context(), r.spec("implement.1.commit"))
	if err != nil {
		t.Fatal(err)
	}
	got := gitT(t, r.wt.Path, "log", "-1", "--format=%an <%ae>|%cn <%ce>", sha)
	if want := "Grace Hopper <grace@example.org>|jackstay <grace@example.org>"; got != want {
		t.Errorf("identity = %q, want %q", got, want)
	}
}

func TestCommitReconcilesByTrailer(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	writeFile(t, r.wt.Path, "f.txt", "x\n")
	first, _, _, err := Commit(t.Context(), r.spec("implement.1.commit"))
	if err != nil {
		t.Fatal(err)
	}

	// The daemon died before journaling the result; the effect runs again.
	again, empty, reconciled, err := Commit(t.Context(), r.spec("implement.1.commit"))
	if err != nil {
		t.Fatal(err)
	}
	if !reconciled || empty || again != first {
		t.Errorf("got %s empty=%v reconciled=%v; want %s, false, true", again, empty, reconciled, first)
	}
	if n := commitCount(t, r.wt.Path, r.base); n != "1" {
		t.Errorf("%s commits after reconcile, want 1", n)
	}
}

func TestCommitReconcileIgnoresNewerWork(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	writeFile(t, r.wt.Path, "f.txt", "x\n")
	first, _, _, err := Commit(t.Context(), r.spec("implement.1.commit"))
	if err != nil {
		t.Fatal(err)
	}
	// The next stage already committed on top before this effect was retried.
	writeFile(t, r.wt.Path, "g.txt", "y\n")
	if _, _, _, err := Commit(t.Context(), r.spec("review.1.commit")); err != nil {
		t.Fatal(err)
	}
	// Leave uncommitted work too: reconciling must not sweep it into a commit.
	writeFile(t, r.wt.Path, "late.txt", "late\n")

	got, _, reconciled, err := Commit(t.Context(), r.spec("implement.1.commit"))
	if err != nil {
		t.Fatal(err)
	}
	if !reconciled || got != first {
		t.Errorf("got %s reconciled=%v, want %s true", got, reconciled, first)
	}
	if n := commitCount(t, r.wt.Path, r.base); n != "2" {
		t.Errorf("%s commits, want 2", n)
	}
}

func TestCommitReconcileMatchesTrailerExactly(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	writeFile(t, r.wt.Path, "f.txt", "x\n")
	if _, _, _, err := Commit(t.Context(), r.spec("implement.1.commit")); err != nil {
		t.Fatal(err)
	}
	// "implement.1" is a prefix of "implement.1.commit"; it is a different effect.
	writeFile(t, r.wt.Path, "g.txt", "y\n")
	sha, empty, reconciled, err := Commit(t.Context(), r.spec("implement.1"))
	if err != nil {
		t.Fatal(err)
	}
	if reconciled || empty {
		t.Errorf("a prefix of another effect's ID was reconciled: %s empty=%v reconciled=%v", sha, empty, reconciled)
	}
	if n := commitCount(t, r.wt.Path, r.base); n != "2" {
		t.Errorf("%s commits, want 2", n)
	}
}

func TestCommitReconcileIgnoresOtherRunsTrailer(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	// A commit the agent made itself, with a trailer copied from some other run.
	writeFile(t, r.wt.Path, "f.txt", "x\n")
	gitT(t, r.wt.Path, "add", "-A")
	gitT(t, r.wt.Path, "commit", "-q", "-m", "copied\n\nJackstay-Run: run_99\nJackstay-Effect: implement.1.commit")

	writeFile(t, r.wt.Path, "g.txt", "y\n")
	_, _, reconciled, err := Commit(t.Context(), r.spec("implement.1.commit"))
	if err != nil {
		t.Fatal(err)
	}
	if reconciled {
		t.Error("reconciled onto a commit that names a different run")
	}
}

func TestCommitIgnoresTrailerOutsideTrailerBlock(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	writeFile(t, r.wt.Path, "f.txt", "x\n")
	gitT(t, r.wt.Path, "add", "-A")
	// Mentioning the key in the body is not a trailer.
	gitT(t, r.wt.Path, "commit", "-q", "-m", "talks about Jackstay-Effect: implement.1.commit\n\nand Jackstay-Run: run_01 in prose.\n\nmore text")

	writeFile(t, r.wt.Path, "g.txt", "y\n")
	_, _, reconciled, err := Commit(t.Context(), r.spec("implement.1.commit"))
	if err != nil {
		t.Fatal(err)
	}
	if reconciled {
		t.Error("a mention in the message body was taken for the trailer")
	}
}

func TestCommitCleanTreeIsEmpty(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	sha, empty, reconciled, err := Commit(t.Context(), r.spec("verify.1.commit"))
	if err != nil {
		t.Fatal(err)
	}
	if !empty || reconciled || sha != r.base {
		t.Errorf("got %s empty=%v reconciled=%v; want %s, true, false", sha, empty, reconciled, r.base)
	}
	if n := commitCount(t, r.wt.Path, r.base); n != "0" {
		t.Errorf("%s commits, want 0", n)
	}
}

func TestCommitIgnoredFilesAreNotCommitted(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	writeFile(t, r.wt.Path, ".gitignore", "build/\n")
	writeFile(t, r.wt.Path, "build/out.bin", "junk\n")
	if _, _, _, err := Commit(t.Context(), r.spec("implement.1.commit")); err != nil {
		t.Fatal(err)
	}
	if out := gitT(t, r.wt.Path, "ls-files"); strings.Contains(out, "build/") {
		t.Errorf("ignored file was committed:\n%s", out)
	}
}

func TestCommitCapturesDeletionsAndNewDirectories(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	if err := os.Remove(filepath.Join(r.wt.Path, "a.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, r.wt.Path, "pkg/sub/new.go", "package sub\n")
	sha, _, _, err := Commit(t.Context(), r.spec("implement.1.commit"))
	if err != nil {
		t.Fatal(err)
	}
	got := gitT(t, r.wt.Path, "show", "--name-status", "--format=", sha)
	for _, want := range []string{"D\ta.txt", "A\tpkg/sub/new.go"} {
		if !strings.Contains(got, want) {
			t.Errorf("commit lacks %q:\n%s", want, got)
		}
	}
}

func TestCommitMessageIsNormalised(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	writeFile(t, r.wt.Path, "f.txt", "x\n")
	spec := r.spec("implement.1.commit")
	spec.Message = "subject line\n\n# not a comment\nbody with ünïcode\n\n\n"
	sha, _, _, err := Commit(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	got := gitT(t, r.wt.Path, "log", "-1", "--format=%B", sha)
	want := "subject line\n\n# not a comment\nbody with ünïcode\n\nJackstay-Run: run_01\nJackstay-Stage: implement\nJackstay-Effect: implement.1.commit\nJackstay-Journal: ab12cd34"
	if got != want {
		t.Errorf("message:\n%q\nwant:\n%q", got, want)
	}
}

func TestCommitDivergedUnrelatedHistory(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	// HEAD jumps to a commit that does not descend from the stage's start.
	gitT(t, r.wt.Path, "checkout", "-q", "--orphan", "elsewhere")
	gitT(t, r.wt.Path, "commit", "-q", "--allow-empty", "-m", "unrelated")
	writeFile(t, r.wt.Path, "f.txt", "x\n")

	spec := r.spec("implement.1.commit")
	spec.Branch = "" // the ancestry check alone must catch it
	_, _, _, err := Commit(t.Context(), spec)
	if !errors.Is(err, ErrDiverged) {
		t.Fatalf("err = %v, want ErrDiverged", err)
	}
	if st := gitT(t, r.wt.Path, "status", "--porcelain"); !strings.Contains(st, "f.txt") || strings.Contains(st, "A  f.txt") {
		t.Errorf("a diverged workspace must be left as found, status:\n%s", st)
	}
}

func TestCommitDivergedResetPastStart(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	writeFile(t, r.wt.Path, "f.txt", "x\n")
	if _, _, _, err := Commit(t.Context(), r.spec("implement.1.commit")); err != nil {
		t.Fatal(err)
	}
	// The stage starts from the tip it just made; the agent then rewinds the
	// branch to before it. HEAD no longer descends from the start.
	tip := gitT(t, r.wt.Path, "rev-parse", "HEAD")
	gitT(t, r.wt.Path, "reset", "-q", "--hard", r.base)
	writeFile(t, r.wt.Path, "g.txt", "y\n")
	spec := r.spec("review.1.commit")
	spec.InputCommit = tip
	if _, _, _, err := Commit(t.Context(), spec); !errors.Is(err, ErrDiverged) {
		t.Fatalf("err = %v, want ErrDiverged", err)
	}
}

func TestCommitDivergedDetachedHead(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	gitT(t, r.wt.Path, "checkout", "-q", "--detach")
	writeFile(t, r.wt.Path, "f.txt", "x\n")
	spec := r.spec("implement.1.commit")
	spec.Branch = ""
	if _, _, _, err := Commit(t.Context(), spec); !errors.Is(err, ErrDiverged) {
		t.Fatalf("err = %v, want ErrDiverged", err)
	}
}

func TestCommitDivergedOtherBranch(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	// The agent switched branches; the commit would land off the run branch.
	gitT(t, r.wt.Path, "checkout", "-q", "-b", "agent-side-branch")
	writeFile(t, r.wt.Path, "f.txt", "x\n")
	if _, _, _, err := Commit(t.Context(), r.spec("implement.1.commit")); !errors.Is(err, ErrDiverged) {
		t.Fatalf("err = %v, want ErrDiverged", err)
	}
	// Without naming the run branch the harness cannot tell, and commits.
	spec := r.spec("implement.1.commit")
	spec.Branch = ""
	if _, _, _, err := Commit(t.Context(), spec); err != nil {
		t.Errorf("Branch unset: %v", err)
	}
}

func TestCommitToleratesAgentCommits(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	// Commits the agent made itself are fine while HEAD still descends from the start.
	writeFile(t, r.wt.Path, "agent.txt", "a\n")
	gitT(t, r.wt.Path, "add", "-A")
	gitT(t, r.wt.Path, "commit", "-q", "-m", "agent commit")
	writeFile(t, r.wt.Path, "left.txt", "l\n")
	sha, empty, _, err := Commit(t.Context(), r.spec("implement.1.commit"))
	if err != nil {
		t.Fatal(err)
	}
	if empty {
		t.Error("left-over file was not committed")
	}
	if n := commitCount(t, r.wt.Path, r.base); n != "2" {
		t.Errorf("%s commits, want 2", n)
	}
	if got := gitT(t, r.wt.Path, "rev-parse", "HEAD"); got != sha {
		t.Errorf("HEAD = %s, want %s", got, sha)
	}
}

func TestCommitDoesNotRunHooks(t *testing.T) {
	cfg := isolatedEnv(t)
	r := newRun(t)
	marker := filepath.Join(t.TempDir(), "hook-ran")
	hook := "#!/bin/sh\necho ran >> '" + marker + "'\nexit 1\n"

	// Hooks installed in the repository itself...
	repoHooks := filepath.Join(r.repo, ".git", "hooks")
	if err := os.MkdirAll(repoHooks, 0o755); err != nil {
		t.Fatal(err)
	}
	// ...and a hooks directory the user's own config points at.
	userHooks := filepath.Join(t.TempDir(), "hooks")
	if err := os.MkdirAll(userHooks, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{repoHooks, userHooks} {
		for _, name := range []string{"pre-commit", "commit-msg", "post-commit", "prepare-commit-msg"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(hook), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}

	for _, tc := range []struct {
		name  string
		setup func()
	}{
		{"repo hooks", func() {}},
		{"user core.hooksPath", func() {
			f, err := os.OpenFile(cfg, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if _, err := f.WriteString("[core]\n\thooksPath = " + userHooks + "\n"); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		tc.setup()
		slug := strings.ReplaceAll(tc.name, " ", "-")
		writeFile(t, r.wt.Path, "f-"+slug+".txt", "x\n")
		if _, _, _, err := Commit(t.Context(), r.spec("implement.1."+slug)); err != nil {
			t.Errorf("%s: commit failed: %v", tc.name, err)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("%s: a hook ran", tc.name)
		}
	}
	// Sanity: the hooks do fire for plain git, so the test proves something.
	writeFile(t, r.wt.Path, "plain.txt", "x\n")
	gitT(t, r.wt.Path, "add", "-A")
	cmdErr := runPlainCommit(t, r.wt.Path)
	if cmdErr == nil {
		t.Fatal("fixture: the failing hook did not stop a plain commit")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("fixture: hook never ran for plain git")
	}
}

func TestCommitIgnoresSigningConfig(t *testing.T) {
	cfg := isolatedEnv(t)
	r := newRun(t)
	f, err := os.OpenFile(cfg, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// A signing setup that cannot work: a commit that tried to sign would fail.
	if _, err := f.WriteString("[commit]\n\tgpgsign = true\n[gpg]\n\tprogram = /nonexistent/gpg\n"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, r.wt.Path, "f.txt", "x\n")
	if _, _, _, err := Commit(t.Context(), r.spec("implement.1.commit")); err != nil {
		t.Fatalf("commit with commit.gpgsign=true: %v", err)
	}
}

func TestCommitIndexLockIsRetryable(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	writeFile(t, r.wt.Path, "f.txt", "x\n")
	lock := gitT(t, r.wt.Path, "rev-parse", "--path-format=absolute", "--git-path", "index.lock")
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, _, err := Commit(t.Context(), r.spec("implement.1.commit"))
	if !errors.Is(err, ErrRetryable) {
		t.Fatalf("err = %v, want ErrRetryable", err)
	}
	if _, statErr := os.Stat(lock); statErr != nil {
		t.Error("the lock file must be left alone")
	}

	// Once the other git process is done, the same effect goes through.
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := Commit(t.Context(), r.spec("implement.1.commit")); err != nil {
		t.Fatalf("retry after the lock cleared: %v", err)
	}
	if n := commitCount(t, r.wt.Path, r.base); n != "1" {
		t.Errorf("%s commits, want 1", n)
	}
}

func TestCommitRefusesMainWorkingTree(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	base := gitT(t, repo, "rev-parse", "HEAD")
	writeFile(t, repo, "mine.txt", "the user's own uncommitted work\n")
	_, _, _, err := Commit(t.Context(), CommitSpec{
		Worktree: repo, Message: "m", InputCommit: base, EffectID: "e.1", Run: "r", Stage: "s", Journal: "j",
	})
	if err == nil {
		t.Fatal("Commit ran in the user's own checkout")
	}
	if st := gitT(t, repo, "status", "--porcelain"); st != "?? mine.txt" {
		t.Errorf("user's checkout was touched:\n%s", st)
	}
}

func TestCommitValidatesSpec(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	writeFile(t, r.wt.Path, "f.txt", "x\n")
	for name, mutate := range map[string]func(*CommitSpec){
		"no worktree":    func(c *CommitSpec) { c.Worktree = "" },
		"no message":     func(c *CommitSpec) { c.Message = "  \n" },
		"no input":       func(c *CommitSpec) { c.InputCommit = "" },
		"no effect":      func(c *CommitSpec) { c.EffectID = "" },
		"no run":         func(c *CommitSpec) { c.Run = "" },
		"no stage":       func(c *CommitSpec) { c.Stage = "" },
		"no journal":     func(c *CommitSpec) { c.Journal = "" },
		"newline effect": func(c *CommitSpec) { c.EffectID = "a\nJackstay-Run: forged" },
		"padded stage":   func(c *CommitSpec) { c.Stage = " implement" },
		"option input":   func(c *CommitSpec) { c.InputCommit = "--all" },
	} {
		c := r.spec("implement.1.commit")
		mutate(&c)
		if _, _, _, err := Commit(t.Context(), c); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	if n := commitCount(t, r.wt.Path, r.base); n != "0" {
		t.Errorf("invalid specs created %s commits", n)
	}
}

func TestTrailersOfPlainCommit(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	tr, err := Trailers(t.Context(), repo, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if len(tr) != 0 {
		t.Errorf("trailers = %v, want none", tr)
	}
	gitT(t, repo, "commit", "-q", "--allow-empty", "-m", "subject\n\nbody\n\nSigned-off-by: Ada <ada@example.com>\nJackstay-Run: r1")
	tr, err = Trailers(t.Context(), repo, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if tr["Signed-off-by"] != "Ada <ada@example.com>" || tr["Jackstay-Run"] != "r1" || len(tr) != 2 {
		t.Errorf("trailers = %v", tr)
	}
	if _, err := Trailers(t.Context(), repo, "no-such-commit"); err == nil {
		t.Error("want an error for an unknown commit")
	}
	if _, err := Trailers(t.Context(), repo, "--all"); err == nil {
		t.Error("want an error for an option-like argument")
	}
}

func TestSnapshotFailedAndResetHard(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	// The stage starts from this commit: it has a tracked file and an ignore rule.
	writeFile(t, r.wt.Path, "kept.txt", "kept\n")
	writeFile(t, r.wt.Path, ".gitignore", "cache/\n")
	start, _, _, err := Commit(t.Context(), r.spec("spec.1.commit"))
	if err != nil {
		t.Fatal(err)
	}

	// The stage then fails with a messy tree.
	writeFile(t, r.wt.Path, "a.txt", "one\nCHANGED\nthree\n") // modified tracked file
	writeFile(t, r.wt.Path, "new/untracked.txt", "fresh\n")   // untracked file
	writeFile(t, r.wt.Path, "staged.txt", "staged\n")
	gitT(t, r.wt.Path, "add", "staged.txt") // staged file
	if err := os.Remove(filepath.Join(r.wt.Path, "README.md")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, r.wt.Path, "cache/blob", "ignored\n")
	statusBefore := gitT(t, r.wt.Path, "status", "--porcelain")

	snap, err := SnapshotFailed(t.Context(), r.wt.Path, "run_01", "implement.1.a1")
	if err != nil {
		t.Fatal(err)
	}
	ref := "refs/jackstay/run_01/failed/implement.1.a1"
	if got := gitT(t, r.repo, "rev-parse", ref); got != snap {
		t.Errorf("ref %s = %s, want %s", ref, got, snap)
	}
	if got := gitT(t, r.repo, "rev-parse", snap+"^"); got != start {
		t.Errorf("snapshot parent = %s, want %s", got, start)
	}
	// The snapshot holds the whole dirty tree, untracked files included, but not ignored ones.
	files := gitT(t, r.repo, "ls-tree", "-r", "--name-only", snap)
	for _, want := range []string{"a.txt", "new/untracked.txt", "staged.txt", "kept.txt"} {
		if !strings.Contains(files, want) {
			t.Errorf("snapshot lacks %s:\n%s", want, files)
		}
	}
	for _, bad := range []string{"README.md", "cache/blob"} {
		if strings.Contains(files, bad) {
			t.Errorf("snapshot should not contain %s", bad)
		}
	}
	if got := gitT(t, r.repo, "show", snap+":a.txt"); got != "one\nCHANGED\nthree" {
		t.Errorf("snapshot a.txt = %q", got)
	}
	// Taking the snapshot leaves the worktree exactly as it was.
	if got := gitT(t, r.wt.Path, "status", "--porcelain"); got != statusBefore {
		t.Errorf("SnapshotFailed disturbed the worktree:\n%s\n--\n%s", statusBefore, got)
	}
	if got := gitT(t, r.wt.Path, "rev-parse", "HEAD"); got != start {
		t.Errorf("HEAD moved to %s", got)
	}

	// retry --fresh: put the stage's start back.
	writeFile(t, r.wt.Path, "later.txt", "a later commit by the agent\n")
	gitT(t, r.wt.Path, "add", "-A")
	gitT(t, r.wt.Path, "commit", "-q", "-m", "agent commit")
	if err := ResetHard(t.Context(), r.wt.Path, start); err != nil {
		t.Fatal(err)
	}
	if got := gitT(t, r.wt.Path, "rev-parse", "HEAD"); got != start {
		t.Errorf("HEAD = %s, want %s", got, start)
	}
	if got := gitT(t, r.repo, "rev-parse", r.wt.Branch); got != start {
		t.Errorf("branch = %s, want %s", got, start)
	}
	if st := gitT(t, r.wt.Path, "status", "--porcelain"); st != "" {
		t.Errorf("tree not clean after ResetHard:\n%s", st)
	}
	for _, gone := range []string{"new/untracked.txt", "staged.txt", "later.txt"} {
		if _, err := os.Stat(filepath.Join(r.wt.Path, gone)); err == nil {
			t.Errorf("%s survived ResetHard", gone)
		}
	}
	for name, want := range map[string]string{"README.md": "hello\n", "a.txt": "one\ntwo\nthree\n", "kept.txt": "kept\n"} {
		if got := mustRead(t, filepath.Join(r.wt.Path, name)); got != want {
			t.Errorf("%s = %q after ResetHard, want %q", name, got, want)
		}
	}
	// Ignored files (build caches) are not the harness's to delete.
	if _, err := os.Stat(filepath.Join(r.wt.Path, "cache", "blob")); err != nil {
		t.Errorf("ignored file was deleted: %v", err)
	}

	// Taking the snapshot again (the daemon died before moving on) returns the
	// original, not a snapshot of the clean tree that ResetHard left.
	again, err := SnapshotFailed(t.Context(), r.wt.Path, "run_01", "implement.1.a1")
	if err != nil {
		t.Fatal(err)
	}
	if again != snap {
		t.Errorf("repeat snapshot = %s, want the original %s", again, snap)
	}
	if got := gitT(t, r.repo, "show", snap+":new/untracked.txt"); got != "fresh" {
		t.Errorf("snapshot no longer holds the untracked file: %q", got)
	}
}

func TestSnapshotFailedCleanTree(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	snap, err := SnapshotFailed(t.Context(), r.wt.Path, "run_01", "verify.1.a1")
	if err != nil {
		t.Fatal(err)
	}
	if got := gitT(t, r.repo, "rev-parse", "refs/jackstay/run_01/failed/verify.1.a1"); got != snap {
		t.Errorf("ref = %s, want %s", got, snap)
	}
	if a, b := gitT(t, r.repo, "rev-parse", snap+"^{tree}"), gitT(t, r.repo, "rev-parse", r.base+"^{tree}"); a != b {
		t.Error("snapshot of a clean tree should have the same tree as HEAD")
	}
}

func TestSnapshotFailedValidatesNames(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	for _, c := range [][2]string{{"", "a"}, {"r", ""}, {"a/b", "x"}, {"r", "../x"}, {"r", "x.lock"}, {"-r", "a"}, {"r", "a b"}} {
		if _, err := SnapshotFailed(t.Context(), r.wt.Path, c[0], c[1]); err == nil {
			t.Errorf("SnapshotFailed(run=%q, attempt=%q): want an error", c[0], c[1])
		}
	}
	if out := gitT(t, r.repo, "for-each-ref", "refs/jackstay/"); out != "" {
		t.Errorf("refs created for invalid names:\n%s", out)
	}
}

func TestResetHardRefusesMainWorkingTree(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	base := gitT(t, repo, "rev-parse", "HEAD")
	writeFile(t, repo, "mine.txt", "the user's own work\n")
	writeFile(t, repo, "a.txt", "edited by the user\n")
	if err := ResetHard(t.Context(), repo, base); err == nil {
		t.Fatal("ResetHard ran in the user's own checkout")
	}
	if b, err := os.ReadFile(filepath.Join(repo, "mine.txt")); err != nil || string(b) != "the user's own work\n" {
		t.Errorf("user's file lost: %v %q", err, b)
	}
	if b, err := os.ReadFile(filepath.Join(repo, "a.txt")); err != nil || string(b) != "edited by the user\n" {
		t.Errorf("user's edit lost: %v %q", err, b)
	}
}

func TestResetHardFromSubdirectory(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	writeFile(t, r.wt.Path, "top.txt", "t\n")
	writeFile(t, r.wt.Path, "sub/deep.txt", "d\n")
	// Called with a subdirectory, the whole tree is still reset.
	if err := ResetHard(t.Context(), filepath.Join(r.wt.Path, "sub"), r.base); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"top.txt", "sub/deep.txt"} {
		if _, err := os.Stat(filepath.Join(r.wt.Path, gone)); err == nil {
			t.Errorf("%s survived", gone)
		}
	}
}
