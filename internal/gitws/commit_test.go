package gitws

import (
	"bytes"
	"errors"
	"fmt"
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

// What Claude Code stages in its own .claude/.cc-writes is not the stage's
// work: the harness commit leaves it out, and a worktree holding only that
// commits as empty; also when the user's global excludes ignore .claude (the
// first live run's setup, where naming it to git add failed); and what a
// branch already tracks there is kept as the stage's start had it.
func TestCommitLeavesOutClaudeOwnDir(t *testing.T) {
	cfg := isolatedEnv(t)
	ignore := filepath.Join(t.TempDir(), "ignore")
	if err := os.WriteFile(ignore, []byte(".claude\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(cfg, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(f, "[core]\n\texcludesFile = %s\n", ignore)
	f.Close()
	r := newRun(t)
	writeFile(t, r.wt.Path, ".claude/.cc-writes/tmp-1", "staged\n")
	if _, empty, _, err := Commit(t.Context(), r.spec("spec.1.commit")); err != nil || !empty {
		t.Fatalf("Commit: empty=%v err=%v, want an empty commit", empty, err)
	}
	writeFile(t, r.wt.Path, "feature.go", "package x\n")
	sha, empty, _, err := Commit(t.Context(), r.spec("implement.1.commit"))
	if err != nil || empty {
		t.Fatalf("Commit: empty=%v err=%v", empty, err)
	}
	files := gitT(t, r.wt.Path, "ls-tree", "-r", "--name-only", sha)
	if strings.Contains(files, ".claude") || !strings.Contains(files, "feature.go") {
		t.Errorf("committed files:\n%s\nwant feature.go and nothing under .claude", files)
	}
}

// A file the branch already tracks under .claude/.cc-writes stays as the
// stage's start had it: the harness neither commits its change nor deletes
// it.
func TestCommitKeepsTrackedClaudeOwnDir(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	writeFile(t, r.wt.Path, ".claude/.cc-writes/kept", "v1\n")
	gitT(t, r.wt.Path, "add", "-f", ".claude/.cc-writes/kept")
	gitT(t, r.wt.Path, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "tracked")
	spec := r.spec("implement.1.commit") // its input is the branch's tip, the commit above
	writeFile(t, r.wt.Path, ".claude/.cc-writes/kept", "v2\n")
	writeFile(t, r.wt.Path, "feature.go", "package x\n")
	sha, _, _, err := Commit(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if got := gitT(t, r.wt.Path, "show", sha+":.claude/.cc-writes/kept"); got != "v1" {
		t.Errorf("committed .claude/.cc-writes/kept = %q, want the start's v1", got)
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
	// The run branch is moved onto a commit that does not descend from the
	// stage's start: HEAD is still on the right branch, so only the ancestry
	// check can catch it.
	spec := r.spec("implement.1.commit")
	root := gitT(t, r.wt.Path, "commit-tree", "-m", "unrelated", gitT(t, r.wt.Path, "hash-object", "-t", "tree", "/dev/null"))
	gitT(t, r.wt.Path, "reset", "-q", "--hard", root)
	writeFile(t, r.wt.Path, "f.txt", "x\n")

	_, _, _, err := Commit(t.Context(), spec)
	if !errors.Is(err, ErrDiverged) {
		t.Fatalf("err = %v, want ErrDiverged", err)
	}
	if st := gitT(t, r.wt.Path, "status", "--porcelain"); st != "?? f.txt" {
		t.Errorf("a diverged workspace must be left as found, status:\n%s", st)
	}
}

func TestCommitDivergedOrphanBranch(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	gitT(t, r.wt.Path, "checkout", "-q", "--orphan", "elsewhere")
	gitT(t, r.wt.Path, "commit", "-q", "--allow-empty", "-m", "unrelated")
	writeFile(t, r.wt.Path, "f.txt", "x\n")
	if _, _, _, err := Commit(t.Context(), r.spec("implement.1.commit")); !errors.Is(err, ErrDiverged) {
		t.Fatalf("err = %v, want ErrDiverged", err)
	}
	if st := gitT(t, r.wt.Path, "status", "--porcelain"); !strings.Contains(st, "?? f.txt") {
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
	if _, _, _, err := Commit(t.Context(), r.spec("implement.1.commit")); !errors.Is(err, ErrDiverged) {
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
	if n := commitCount(t, r.wt.Path, r.base); n != "0" {
		t.Errorf("%s commits on the side branch, want 0", n)
	}
}

func TestCommitDivergenceIsCheckedBeforeReconcile(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	writeFile(t, r.wt.Path, "f.txt", "x\n")
	if _, _, _, err := Commit(t.Context(), r.spec("implement.1.commit")); err != nil {
		t.Fatal(err)
	}
	// The commit exists, but the worktree is no longer on the run branch: the
	// stage must fail, not report success for a branch the harness has lost.
	gitT(t, r.wt.Path, "checkout", "-q", "-b", "agent-side-branch")
	sha, _, reconciled, err := Commit(t.Context(), r.spec("implement.1.commit"))
	if !errors.Is(err, ErrDiverged) || reconciled {
		t.Errorf("got %s reconciled=%v err=%v, want ErrDiverged", sha, reconciled, err)
	}
}

// forge makes a commit the way an agent (or a finishing git child) could: with
// the given message and committer name, over whatever is in the worktree.
func forge(t *testing.T, dir, message, committer string) string {
	t.Helper()
	gitT(t, dir, "add", "-A")
	gitEnvT(t, dir, []string{"GIT_COMMITTER_NAME=" + committer}, "commit", "-q", "-m", message)
	return gitT(t, dir, "rev-parse", "HEAD")
}

func TestCommitForgedTrailersAreNotReconciled(t *testing.T) {
	testEnv(t)
	const good = "agent work\n\nJackstay-Run: run_01\nJackstay-Stage: implement\nJackstay-Effect: implement.1.commit\nJackstay-Journal: ab12cd34"
	for _, tc := range []struct {
		name, message, committer string
		reconciled               bool
	}{
		{"all four trailers and the jackstay committer", good, "jackstay", true},
		{"wrong journal", strings.Replace(good, "ab12cd34", "00000000", 1), "jackstay", false},
		{"no journal", strings.Replace(good, "\nJackstay-Journal: ab12cd34", "", 1), "jackstay", false},
		{"wrong stage", strings.Replace(good, "Stage: implement", "Stage: review", 1), "jackstay", false},
		{"no stage", strings.Replace(good, "\nJackstay-Stage: implement", "", 1), "jackstay", false},
		{"wrong run", strings.Replace(good, "run_01", "run_99", 1), "jackstay", false},
		{"committed by the user, not jackstay", good, "Ada Lovelace", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRun(t)
			spec := r.spec("implement.1.commit") // the stage starts
			writeFile(t, r.wt.Path, "agent.txt", "agent\n")
			forged := forge(t, r.wt.Path, tc.message, tc.committer)
			writeFile(t, r.wt.Path, "rest.txt", "the rest of the work\n")

			sha, empty, reconciled, err := Commit(t.Context(), spec)
			if !tc.reconciled {
				// The forgery does not stand in for the harness commit, and
				// the harness does not build on it either.
				if !errors.Is(err, ErrDiverged) {
					t.Fatalf("got %s err=%v, want ErrDiverged", sha, err)
				}
				if got := gitT(t, r.repo, "rev-parse", "refs/heads/"+r.wt.Branch); got != forged {
					t.Errorf("run branch = %s, want it left at %s", got, forged)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if empty || reconciled != tc.reconciled {
				t.Fatalf("empty=%v reconciled=%v, want reconciled=%v", empty, reconciled, tc.reconciled)
			}
			if sha != forged {
				t.Errorf("sha = %s, want the matching commit %s", sha, forged)
			}
		})
	}
}

func TestCommitReconcilesUnderAnEarlierRequest(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	first := r.spec("implement.1.commit")
	first.Journals = []string{"j1"}
	writeFile(t, r.wt.Path, "f.txt", "x\n")
	sha, _, _, err := Commit(t.Context(), first)
	if err != nil {
		t.Fatal(err)
	}
	if tr, _ := Trailers(t.Context(), r.repo, sha); tr[TrailerJournal] != "j1" {
		t.Errorf("Jackstay-Journal = %q, want j1", tr[TrailerJournal])
	}

	// The effect failed retryably after the commit landed and was requested
	// again: the request hash changed, the commit it made did not.
	again := first
	again.Journals = []string{"j1", "j2"}
	got, empty, reconciled, err := Commit(t.Context(), again)
	if err != nil {
		t.Fatal(err)
	}
	if got != sha || empty || !reconciled {
		t.Errorf("got %s empty=%v reconciled=%v; want %s, false, true", got, empty, reconciled, sha)
	}

	// A new commit under the second request carries the last hash.
	writeFile(t, r.wt.Path, "g.txt", "y\n")
	second := r.spec("implement.2.commit")
	second.Journals = []string{"j1", "j2"}
	sha2, _, reconciled, err := Commit(t.Context(), second)
	if err != nil || reconciled {
		t.Fatalf("reconciled=%v err=%v", reconciled, err)
	}
	if tr, _ := Trailers(t.Context(), r.repo, sha2); tr[TrailerJournal] != "j2" {
		t.Errorf("Jackstay-Journal = %q, want the last request's j2", tr[TrailerJournal])
	}
	// ...and is found again under the same list.
	if got, _, reconciled, err := Commit(t.Context(), second); err != nil || !reconciled || got != sha2 {
		t.Errorf("got %s reconciled=%v err=%v; want %s, true", got, reconciled, err, sha2)
	}
	// A request list that does not include the commit's hash does not find
	// it, and does not build on a commit it cannot account for.
	other := second
	other.Journals = []string{"j9"}
	writeFile(t, r.wt.Path, "h.txt", "z\n")
	if got, _, reconciled, err := Commit(t.Context(), other); !errors.Is(err, ErrDiverged) {
		t.Errorf("got %s reconciled=%v err=%v; want ErrDiverged", got, reconciled, err)
	}
}

// The branch moves between Commit's first search for the effect's commit and
// the moment it would report an empty commit or move the branch: a git child
// of a killed daemon finishing the effect's commit, or the agent's own commit.
// The first is the effect's result; the second is a diverged workspace.
func TestCommitFindsRacingChildCommitBeforeReportingEmpty(t *testing.T) {
	for _, tc := range []struct {
		name string
		// dirty: the worktree has a change, so Commit's tree differs from the
		// branch tip's and it reaches update-ref, whose compare-and-swap is
		// lost. Clean: the tree is unchanged, so it is on the empty path.
		dirty bool
		// effect: the racing commit is the effect's (jackstay, exact trailers).
		effect bool
	}{
		{"tree unchanged, branch moved to the effect's commit", false, true},
		{"tree changed, swap lost to the effect's commit", true, true},
		{"tree unchanged, branch moved by the agent", false, false},
		{"tree changed, swap lost to the agent", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolatedEnv(t) // serial: it sets a package-level hook
			r := newRun(t)
			if tc.dirty {
				writeFile(t, r.wt.Path, "f.txt", "x\n")
			}
			spec := r.spec("implement.1.commit")
			message, committer := string(spec.message()), CommitterName
			if !tc.effect {
				message, committer = "the agent's own commit", "Ada Lovelace"
			}
			var racer string
			afterReconcile = func() {
				// The racing commit is made just after Commit looked for the
				// effect's commit and before it stages anything. It holds
				// exactly what the worktree holds, as a git child of the killed
				// daemon would have committed it.
				gitT(t, r.wt.Path, "add", "-A")
				gitEnvT(t, r.wt.Path, []string{"GIT_COMMITTER_NAME=" + committer}, "commit", "-q", "--allow-empty", "-m", message)
				racer = gitT(t, r.wt.Path, "rev-parse", "HEAD")
			}
			t.Cleanup(func() { afterReconcile = nil })

			sha, empty, reconciled, err := Commit(t.Context(), spec)
			if racer == "" {
				t.Fatal("fixture: the hook did not run")
			}
			if tc.effect {
				if err != nil {
					t.Fatal(err)
				}
				if empty || !reconciled || sha != racer {
					t.Errorf("got %s empty=%v reconciled=%v; want %s, false, true", sha, empty, reconciled, racer)
				}
			} else if !errors.Is(err, ErrDiverged) {
				t.Errorf("got %s empty=%v reconciled=%v err=%v; want ErrDiverged", sha, empty, reconciled, err)
			}
			if n := commitCount(t, r.wt.Path, r.base); n != "1" {
				t.Errorf("%s commits, want only the racing one", n)
			}
			if got := gitT(t, r.repo, "rev-parse", "refs/heads/"+r.wt.Branch); got != racer {
				t.Errorf("run branch = %s, want the racing commit %s", got, racer)
			}
		})
	}
}

func TestCommitCountsSubmoduleChangesWhateverTheUserIgnores(t *testing.T) {
	cfg := isolatedEnv(t)
	f, err := os.OpenFile(cfg, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("[diff]\n\tignoreSubmodules = all\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	r := newRun(t)

	nested := filepath.Join(r.wt.Path, "vendor", "lib")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, nested, "init", "-q", "-b", "main", "--template=")
	writeFile(t, nested, "l.txt", "l\n")
	gitT(t, nested, "add", "-A")
	gitT(t, nested, "commit", "-q", "-m", "nested 1")
	first, empty, _, err := Commit(t.Context(), r.spec("implement.1.commit"))
	if err != nil || empty {
		t.Fatalf("first commit: empty=%v err=%v", empty, err)
	}

	// The nested repository moves on; the outer one sees a changed gitlink.
	writeFile(t, nested, "m.txt", "m\n")
	gitT(t, nested, "add", "-A")
	gitT(t, nested, "commit", "-q", "-m", "nested 2")
	second, empty, _, err := Commit(t.Context(), r.spec("implement.2.commit"))
	if err != nil {
		t.Fatal(err)
	}
	if empty || second == first {
		t.Fatalf("a changed gitlink was reported as no change: %s empty=%v", second, empty)
	}
	if a, b := gitT(t, r.wt.Path, "rev-parse", first+":vendor/lib"), gitT(t, r.wt.Path, "rev-parse", second+":vendor/lib"); a == b {
		t.Error("the new commit does not record the new gitlink")
	}
}

// The harness is the only committer (the agent's sandbox denies writes to
// <common>), so the run branch must still be where the stage started, unless
// the commit on it is this effect's own. A commit anyone else made after the
// stage started, even one that descends from the start, is a diverged
// workspace: it must not ride into the run's head (and past the next gate)
// on the harness's commit.
func TestCommitRefusesACommitMadeAfterTheStageStarted(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	spec := r.spec("implement.1.commit")
	writeFile(t, r.wt.Path, "agent.txt", "a\n")
	gitT(t, r.wt.Path, "add", "-A")
	gitT(t, r.wt.Path, "commit", "-q", "-m", "agent commit")
	agent := gitT(t, r.wt.Path, "rev-parse", "HEAD")
	writeFile(t, r.wt.Path, "left.txt", "l\n")
	if _, _, _, err := Commit(t.Context(), spec); !errors.Is(err, ErrDiverged) {
		t.Fatalf("err = %v, want ErrDiverged", err)
	}
	if got := gitT(t, r.repo, "rev-parse", "refs/heads/"+r.wt.Branch); got != agent {
		t.Errorf("run branch = %s, want it left at %s", got, agent)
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
		Repo: repo, Worktree: repo, Message: "m", InputCommit: base, EffectID: "e.1", Run: "r", Stage: "s", Journals: []string{"j"}, Branch: "main", TempDir: testTmp(t),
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
		"no repository":  func(c *CommitSpec) { c.Repo = "" },
		"no worktree":    func(c *CommitSpec) { c.Worktree = "" },
		"no message":     func(c *CommitSpec) { c.Message = "  \n" },
		"no input":       func(c *CommitSpec) { c.InputCommit = "" },
		"no effect":      func(c *CommitSpec) { c.EffectID = "" },
		"no run":         func(c *CommitSpec) { c.Run = "" },
		"no stage":       func(c *CommitSpec) { c.Stage = "" },
		"no journal":     func(c *CommitSpec) { c.Journals = nil },
		"empty journal":  func(c *CommitSpec) { c.Journals = []string{"j1", ""} },
		"no branch":      func(c *CommitSpec) { c.Branch = "" },
		"option branch":  func(c *CommitSpec) { c.Branch = "--all" },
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

	snap, err := SnapshotFailed(t.Context(), testTmp(t), r.repo, r.wt.Path, r.wt.Branch, "run_01", "implement.1.a1")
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
	if err := ResetHard(t.Context(), testTmp(t), r.repo, r.wt.Path, r.wt.Branch, start); err != nil {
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
	again, err := SnapshotFailed(t.Context(), testTmp(t), r.repo, r.wt.Path, r.wt.Branch, "run_01", "implement.1.a1")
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
	snap, err := SnapshotFailed(t.Context(), testTmp(t), r.repo, r.wt.Path, r.wt.Branch, "run_01", "verify.1.a1")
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
		if _, err := SnapshotFailed(t.Context(), testTmp(t), r.repo, r.wt.Path, r.wt.Branch, c[0], c[1]); err == nil {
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
	if err := ResetHard(t.Context(), testTmp(t), repo, repo, "main", base); err == nil {
		t.Fatal("ResetHard ran in the user's own checkout")
	}
	if b, err := os.ReadFile(filepath.Join(repo, "mine.txt")); err != nil || string(b) != "the user's own work\n" {
		t.Errorf("user's file lost: %v %q", err, b)
	}
	if b, err := os.ReadFile(filepath.Join(repo, "a.txt")); err != nil || string(b) != "edited by the user\n" {
		t.Errorf("user's edit lost: %v %q", err, b)
	}
}

func TestRewrittenGitFileIsRefused(t *testing.T) {
	testEnv(t)
	a := newRun(t)
	// A sibling run in the same repository, with work in progress.
	sib := Worktree{Path: filepath.Join(t.TempDir(), "run_02"), Branch: "jackstay/sibling-cd34", Base: a.base}
	if _, _, err := EnsureWorktree(t.Context(), a.repo, sib); err != nil {
		t.Fatal(err)
	}
	writeFile(t, sib.Path, "sibling-work.txt", "sibling\n")
	sibAdmin := gitT(t, sib.Path, "rev-parse", "--path-format=absolute", "--git-dir")
	sibIndex, err := os.ReadFile(filepath.Join(sibAdmin, "index"))
	if err != nil {
		t.Fatal(err)
	}
	sibBefore := gitT(t, sib.Path, "rev-parse", "HEAD") + "|" + gitT(t, sib.Path, "status", "--porcelain")

	// The agent rewrites its worktree's .git file to point at the sibling's
	// administrative directory, so that harness git acts on the sibling.
	if err := os.WriteFile(filepath.Join(a.wt.Path, ".git"), []byte("gitdir: "+sibAdmin+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeFile(t, a.wt.Path, "agent.txt", "agent\n")

	if _, _, _, err := Commit(t.Context(), a.spec("implement.1.commit")); !errors.Is(err, ErrDiverged) {
		t.Errorf("Commit: err = %v, want ErrDiverged", err)
	}
	if err := ResetHard(t.Context(), testTmp(t), a.repo, a.wt.Path, a.wt.Branch, a.base); !errors.Is(err, ErrDiverged) {
		t.Errorf("ResetHard: err = %v, want ErrDiverged", err)
	}
	if _, err := SnapshotFailed(t.Context(), testTmp(t), a.repo, a.wt.Path, a.wt.Branch, "run_01", "implement.1.a1"); !errors.Is(err, ErrDiverged) {
		t.Errorf("SnapshotFailed: err = %v, want ErrDiverged", err)
	}

	// The sibling is exactly as it was, and nothing was written for the snapshot.
	if got := gitT(t, sib.Path, "rev-parse", "HEAD") + "|" + gitT(t, sib.Path, "status", "--porcelain"); got != sibBefore {
		t.Errorf("sibling changed:\n%s\n--\n%s", sibBefore, got)
	}
	if got := gitT(t, a.repo, "rev-parse", sib.Branch); got != a.base {
		t.Errorf("sibling branch moved to %s", got)
	}
	if idx, err := os.ReadFile(filepath.Join(sibAdmin, "index")); err != nil || !bytes.Equal(idx, sibIndex) {
		t.Errorf("sibling's index was rewritten (%v)", err)
	}
	if out := gitT(t, a.repo, "for-each-ref", "refs/jackstay/"); out != "" {
		t.Errorf("refs written:\n%s", out)
	}
	if got := mustRead(t, filepath.Join(a.wt.Path, "agent.txt")); got != "agent\n" {
		t.Errorf("agent's file changed: %q", got)
	}
}
