package effects_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/engine/effects"
	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/gitws"
	"github.com/ravistakumar/jackstay/internal/journal"
)

// testGitConfig is the throwaway global config every test runs under.
const testGitConfig = "[user]\n\tname = Ada Lovelace\n\temail = ada@example.com\n[init]\n\tdefaultBranch = main\n"

// TestMain gives the test binary a hermetic git: a global config in a
// temporary home with the user's identity, no system config, and no
// inherited GIT_* variable that could point git at another repository.
func TestMain(m *testing.M) {
	if os.Getenv(oldGitHelperEnv) != "" {
		// Re-executed by TestOldGitFailsTheEffect: PATH already names a
		// fake git, and the environment is set up by the parent.
		os.Exit(m.Run())
	}
	home, err := os.MkdirTemp("", "effects-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	cfg := filepath.Join(home, "gitconfig")
	if err := os.WriteFile(cfg, []byte(testGitConfig), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	for k, v := range map[string]string{
		"HOME":                home,
		"XDG_CONFIG_HOME":     filepath.Join(home, "xdg"),
		"GIT_CONFIG_GLOBAL":   cfg,
		"GIT_CONFIG_NOSYSTEM": "1",
	} {
		os.Setenv(k, v)
	}
	for _, k := range []string{
		"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE",
		"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_AUTHOR_DATE",
		"GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "GIT_COMMITTER_DATE",
	} {
		os.Unsetenv(k)
	}
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

// gitT runs git in dir and returns its trimmed stdout, failing the test on
// an error.
func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitE(dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// gitE is gitT that returns the error, for goroutines other than the test's.
func gitE(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s (in %s): %v\n%s", strings.Join(args, " "), dir, err, stderr.String())
	}
	return strings.TrimSpace(string(out)), nil
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// initRepo makes a repository with one commit and returns its root (as git
// spells it, symlinks resolved) and the commit.
func initRepo(t *testing.T) (repo, base string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, dir, "init", "-q", "-b", "main", "--template=")
	writeFile(t, dir, "README.md", "hello\n")
	writeFile(t, dir, "a.txt", "one\ntwo\nthree\n")
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-q", "-m", "initial")
	return gitT(t, dir, "rev-parse", "--show-toplevel"), gitT(t, dir, "rev-parse", "HEAD")
}

// checkout is what must stay the same in the user's checkout.
type checkout struct{ head, branch, status string }

func snapshot(t *testing.T, repo string) checkout {
	t.Helper()
	return checkout{
		head:   gitT(t, repo, "rev-parse", "HEAD"),
		branch: gitT(t, repo, "symbolic-ref", "HEAD"),
		status: gitT(t, repo, "status", "--porcelain=v1", "--untracked-files=all"),
	}
}

// fixture is a repository, a blob store and the state of a run on them,
// with its worktree effect requested.
type fixture struct {
	repo, base string
	wt, branch string
	blobs      *blob.Store
	x          engine.Effects
	s          engine.RunState
}

const testRun = "run_01TEST"

func newFixture(t *testing.T) *fixture {
	t.Helper()
	repo, base := initRepo(t)
	f := &fixture{
		repo: repo, base: base,
		wt:     filepath.Join(t.TempDir(), "worktrees", testRun),
		branch: "jackstay/test-ab12",
		blobs:  blob.New(t.TempDir()),
	}
	f.x = effects.New(effects.Options{Blobs: f.blobs, GitTemp: filepath.Join(t.TempDir(), "git"), Logf: t.Logf})
	f.s = engine.RunState{
		Run: testRun, Status: engine.StatusPreparing,
		Created: engine.RunCreated{
			Repo: repo, BaseCommit: base, Branch: f.branch, Worktree: f.wt,
		},
		Worktree: f.wt, BaseCommit: base, Head: base,
		Effects: map[string]engine.Effect{},
	}
	return f
}

func (f *fixture) worktreeSpec() engine.EffectSpec {
	return engine.EffectSpec{Kind: engine.EffectWorktree, Try: 1,
		Params: engine.EffectParams{Path: f.wt, Branch: f.branch, Base: f.base}}
}

// makeWorktree performs the worktree effect and fails the test unless it
// succeeds.
func (f *fixture) makeWorktree(t *testing.T) {
	t.Helper()
	wantSucceeded(t, f.x.Do(context.Background(), testRun, f.s, engine.WorktreeEffectID, f.worktreeSpec()))
}

// commitSpec requests the commit effect of build.1 under the given
// effect.requested hashes and returns its ID and spec.
func (f *fixture) commitSpec(hashes ...string) (string, engine.EffectSpec) {
	id := engine.CommitEffectID("build", 1)
	spec := engine.EffectSpec{Kind: engine.EffectCommit, Try: len(hashes),
		Params: engine.EffectParams{Message: "jackstay: build (visit 1)", InputCommit: f.base}}
	f.s.Effects[id] = engine.Effect{ID: id, Stage: "build", Visit: 1, Spec: spec,
		Status: engine.EffectStatusRequested, RequestedHashes: hashes}
	return id, spec
}

// hash makes a stand-in effect.requested record hash.
func hash(n int) string { return fmt.Sprintf("%064x", n) }

func wantSucceeded(t *testing.T, d journal.Draft) engine.EffectSucceeded {
	t.Helper()
	if d.Type != engine.EventEffectSucceeded {
		t.Fatalf("draft = %s %+v, want %s", d.Type, d.Data, engine.EventEffectSucceeded)
	}
	if d.Actor != journal.SystemActor {
		t.Fatalf("actor = %+v, want the system actor", d.Actor)
	}
	data, ok := d.Data.(engine.EffectSucceeded)
	if !ok {
		t.Fatalf("data is %T, want engine.EffectSucceeded", d.Data)
	}
	return data
}

func wantFailed(t *testing.T, d journal.Draft, retryable bool) engine.EffectFailed {
	t.Helper()
	if d.Type != engine.EventEffectFailed {
		t.Fatalf("draft = %s %+v, want %s", d.Type, d.Data, engine.EventEffectFailed)
	}
	if d.Actor != journal.SystemActor {
		t.Fatalf("actor = %+v, want the system actor", d.Actor)
	}
	data, ok := d.Data.(engine.EffectFailed)
	if !ok {
		t.Fatalf("data is %T, want engine.EffectFailed", d.Data)
	}
	if data.Retryable != retryable || data.Error == "" {
		t.Fatalf("failed = %+v, want retryable %v and an error", data, retryable)
	}
	return data
}

// commitsWithEffect returns the commits on branch whose Jackstay-Effect
// trailer is id.
func commitsWithEffect(t *testing.T, repo, branch, id string) []string {
	t.Helper()
	out := gitT(t, repo, "log", "--format=%H %(trailers:key=Jackstay-Effect,valueonly,separator=)", "refs/heads/"+branch)
	var shas []string
	for _, line := range strings.Split(out, "\n") {
		sha, eff, _ := strings.Cut(line, " ")
		if strings.TrimSpace(eff) == id {
			shas = append(shas, sha)
		}
	}
	return shas
}

// --- worktree ---

func TestWorktreeCreatesThenReconciles(t *testing.T) {
	f := newFixture(t)
	before := snapshot(t, f.repo)
	got := wantSucceeded(t, f.x.Do(context.Background(), testRun, f.s, engine.WorktreeEffectID, f.worktreeSpec()))
	if got.Reconciled || got.Result.Path != f.wt || got.Result.SHA != f.base {
		t.Fatalf("first Do = %+v, want path %s, sha %s, not reconciled", got, f.wt, f.base)
	}
	if b := gitT(t, f.wt, "symbolic-ref", "HEAD"); b != "refs/heads/"+f.branch {
		t.Fatalf("worktree HEAD = %s", b)
	}
	again := wantSucceeded(t, f.x.Do(context.Background(), testRun, f.s, engine.WorktreeEffectID, f.worktreeSpec()))
	if !again.Reconciled || again.Result != got.Result {
		t.Fatalf("second Do = %+v, want the same result, reconciled", again)
	}
	if after := snapshot(t, f.repo); after != before {
		t.Fatalf("user checkout changed: %+v -> %+v", before, after)
	}
}

// Options.Repo names the repository; by default it is s.Created.Repo.
func TestOptionsRepoIsUsed(t *testing.T) {
	f := newFixture(t)
	var calls atomic.Int32
	f.s.Created.Repo = filepath.Join(t.TempDir(), "not-a-repo")
	x := effects.New(effects.Options{Blobs: f.blobs, GitTemp: filepath.Join(t.TempDir(), "git"), Logf: t.Logf, Repo: func(run string, s engine.RunState) string {
		calls.Add(1)
		if run != testRun || s.Run != testRun {
			t.Errorf("Repo(%q, run %q)", run, s.Run)
		}
		return f.repo
	}})
	wantSucceeded(t, x.Do(context.Background(), testRun, f.s, engine.WorktreeEffectID, f.worktreeSpec()))
	if calls.Load() == 0 {
		t.Fatal("Options.Repo was not called")
	}
	// The default reads s.Created.Repo, which here is not a repository.
	wantFailed(t, f.x.Do(context.Background(), testRun, f.s, engine.WorktreeEffectID, f.worktreeSpec()), false)
}

func TestWorktreeLockedIsNotRetryable(t *testing.T) {
	f := newFixture(t)
	f.makeWorktree(t)
	gitT(t, f.repo, "worktree", "lock", f.wt)
	got := wantFailed(t, f.x.Do(context.Background(), testRun, f.s, engine.WorktreeEffectID, f.worktreeSpec()), false)
	if !strings.Contains(got.Error, "git worktree unlock "+f.wt) {
		t.Fatalf("error %q does not name `git worktree unlock %s`", got.Error, f.wt)
	}
}

func TestWorktreeForeignBranchIsDiverged(t *testing.T) {
	f := newFixture(t)
	// A branch of the run's name that does not descend from the base.
	gitT(t, f.repo, "checkout", "-q", "--orphan", "elsewhere")
	writeFile(t, f.repo, "x.txt", "x\n")
	gitT(t, f.repo, "add", "-A")
	gitT(t, f.repo, "commit", "-q", "-m", "unrelated")
	gitT(t, f.repo, "branch", f.branch)
	gitT(t, f.repo, "checkout", "-q", "main")
	got := wantFailed(t, f.x.Do(context.Background(), testRun, f.s, engine.WorktreeEffectID, f.worktreeSpec()), false)
	if !strings.HasPrefix(got.Error, "workspace_diverged: ") {
		t.Fatalf("error = %q, want a workspace_diverged prefix", got.Error)
	}
}

// --- commit ---

func TestCommitWithTrailersThenReconciles(t *testing.T) {
	f := newFixture(t)
	f.makeWorktree(t)
	before := snapshot(t, f.repo)
	writeFile(t, f.wt, "built.txt", "artefact\n")
	id, spec := f.commitSpec(hash(1))
	got := wantSucceeded(t, f.x.Do(context.Background(), testRun, f.s, id, spec))
	if got.Reconciled || got.Result.Empty || len(got.Result.SHA) != 40 || got.Result.SHA == f.base {
		t.Fatalf("Do = %+v, want a new commit", got)
	}
	tr, err := gitws.Trailers(context.Background(), f.wt, got.Result.SHA)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{gitws.TrailerRun: testRun, gitws.TrailerStage: "build", gitws.TrailerEffect: id, gitws.TrailerJournal: hash(1)}
	for k, v := range want {
		if tr[k] != v {
			t.Fatalf("trailer %s = %q, want %q (all: %v)", k, tr[k], v, tr)
		}
	}
	if b := gitT(t, f.repo, "rev-parse", "refs/heads/"+f.branch); b != got.Result.SHA {
		t.Fatalf("branch is at %s, want %s", b, got.Result.SHA)
	}

	// Asked again, after the effect was requested a second time (a retry):
	// the commit made under the first request is found, not made again.
	id, spec = f.commitSpec(hash(1), hash(2))
	again := wantSucceeded(t, f.x.Do(context.Background(), testRun, f.s, id, spec))
	if !again.Reconciled || again.Result.SHA != got.Result.SHA {
		t.Fatalf("second Do = %+v, want %s reconciled", again, got.Result.SHA)
	}
	if n := len(commitsWithEffect(t, f.repo, f.branch, id)); n != 1 {
		t.Fatalf("%d commits carry the effect's trailer, want 1", n)
	}
	if after := snapshot(t, f.repo); after != before {
		t.Fatalf("user checkout changed: %+v -> %+v", before, after)
	}
}

// The new commit names the latest effect.requested record.
func TestCommitNamesTheLatestRequest(t *testing.T) {
	f := newFixture(t)
	f.makeWorktree(t)
	writeFile(t, f.wt, "built.txt", "artefact\n")
	id, spec := f.commitSpec(hash(1), hash(2), hash(3))
	got := wantSucceeded(t, f.x.Do(context.Background(), testRun, f.s, id, spec))
	tr, err := gitws.Trailers(context.Background(), f.wt, got.Result.SHA)
	if err != nil {
		t.Fatal(err)
	}
	if tr[gitws.TrailerJournal] != hash(3) {
		t.Fatalf("Jackstay-Journal = %q, want %q", tr[gitws.TrailerJournal], hash(3))
	}
}

func TestCommitCleanTreeIsEmpty(t *testing.T) {
	f := newFixture(t)
	f.makeWorktree(t)
	id, spec := f.commitSpec(hash(1))
	got := wantSucceeded(t, f.x.Do(context.Background(), testRun, f.s, id, spec))
	if !got.Result.Empty || got.Result.SHA != f.base {
		t.Fatalf("Do = %+v, want empty at %s", got, f.base)
	}
}

func TestCommitDivergedIsNotRetryable(t *testing.T) {
	f := newFixture(t)
	f.makeWorktree(t)
	gitT(t, f.wt, "checkout", "-q", "-b", "agent-branch")
	writeFile(t, f.wt, "built.txt", "artefact\n")
	id, spec := f.commitSpec(hash(1))
	got := wantFailed(t, f.x.Do(context.Background(), testRun, f.s, id, spec), false)
	if !strings.HasPrefix(got.Error, "workspace_diverged: ") {
		t.Fatalf("error = %q, want a workspace_diverged prefix", got.Error)
	}
}

func TestCommitIndexLockIsRetryable(t *testing.T) {
	f := newFixture(t)
	f.makeWorktree(t)
	writeFile(t, f.wt, "built.txt", "artefact\n")
	lock := gitT(t, f.wt, "rev-parse", "--path-format=absolute", "--git-path", "index.lock")
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	id, spec := f.commitSpec(hash(1))
	wantFailed(t, f.x.Do(context.Background(), testRun, f.s, id, spec), true)
	if _, err := os.Stat(lock); err != nil {
		t.Fatalf("the lock was touched: %v", err)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	id, spec = f.commitSpec(hash(1), hash(2))
	got := wantSucceeded(t, f.x.Do(context.Background(), testRun, f.s, id, spec))
	if got.Reconciled || got.Result.Empty {
		t.Fatalf("Do after the lock went = %+v, want a new commit", got)
	}
}

// A commit effect the state does not know cannot be bound to its journal
// records, so it fails rather than committing without them.
func TestCommitUnknownToTheStateFails(t *testing.T) {
	f := newFixture(t)
	f.makeWorktree(t)
	writeFile(t, f.wt, "built.txt", "artefact\n")
	id, spec := f.commitSpec(hash(1))
	delete(f.s.Effects, id)
	wantFailed(t, f.x.Do(context.Background(), testRun, f.s, id, spec), false)
	id, spec = f.commitSpec()
	wantFailed(t, f.x.Do(context.Background(), testRun, f.s, id, spec), false)
}

// --- general ---

func TestUnknownKind(t *testing.T) {
	f := newFixture(t)
	got := wantFailed(t, f.x.Do(context.Background(), testRun, f.s, "x.1.zap", engine.EffectSpec{Kind: "zap", Try: 1}), false)
	if got.Error != "unknown effect kind" {
		t.Fatalf("error = %q", got.Error)
	}
}

func TestCancelledContextIsRetryable(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	wantFailed(t, f.x.Do(ctx, testRun, f.s, engine.WorktreeEffectID, f.worktreeSpec()), true)
}

// Do never panics, even on a state with no maps.
func TestZeroStateDoesNotPanic(t *testing.T) {
	x := effects.New(effects.Options{})
	for _, kind := range []string{engine.EffectWorktree, engine.EffectCommit, engine.EffectGateMaterial, ""} {
		d := x.Do(context.Background(), "", engine.RunState{}, "", engine.EffectSpec{Kind: kind})
		if d.Type != engine.EventEffectFailed {
			t.Fatalf("kind %q: draft %s, want %s", kind, d.Type, engine.EventEffectFailed)
		}
	}
}

// oldGitHelperEnv marks the re-executed test binary of
// TestOldGitFailsTheEffect.
const oldGitHelperEnv = "JACKSTAY_EFFECTS_OLD_GIT"

// An unsupported git fails the effect for good. gitws remembers a version
// check that passed for the life of the process, so the check runs in a
// fresh test binary whose PATH finds a fake git 2.30.
func TestOldGitFailsTheEffect(t *testing.T) {
	if os.Getenv(oldGitHelperEnv) != "" {
		x := effects.New(effects.Options{Blobs: blob.New(t.TempDir())})
		for _, kind := range []string{engine.EffectWorktree, engine.EffectCommit, engine.EffectGateMaterial} {
			d := x.Do(context.Background(), testRun, engine.RunState{Run: testRun}, "e", engine.EffectSpec{Kind: kind, Try: 1})
			got := wantFailed(t, d, false)
			if !strings.Contains(got.Error, "too old") {
				t.Fatalf("kind %s: error = %q, want the version named", kind, got.Error)
			}
		}
		return
	}
	bin := t.TempDir()
	writeFile(t, bin, "git", "#!/bin/sh\necho 'git version 2.30.0'\n")
	if err := os.Chmod(filepath.Join(bin, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestOldGitFailsTheEffect$", "-test.count=1")
	cmd.Env = append(os.Environ(), oldGitHelperEnv+"=1", "PATH="+bin)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("helper: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "PASS") {
		t.Fatalf("helper did not pass:\n%s", out)
	}
}

// With Options.Worktrees set, the worktree effect goes only to
// <Worktrees>/<run>, whatever the journal says.
func TestWorktreeOutsideTheWorktreesRootIsRefused(t *testing.T) {
	f := newFixture(t)
	x := effects.New(effects.Options{Blobs: f.blobs, GitTemp: filepath.Join(t.TempDir(), "git"), Logf: t.Logf,
		Worktrees: filepath.Dir(f.wt)})
	wantSucceeded(t, x.Do(context.Background(), testRun, f.s, engine.WorktreeEffectID, f.worktreeSpec()))

	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	spec := f.worktreeSpec()
	spec.Params.Path = elsewhere
	got := wantFailed(t, x.Do(context.Background(), testRun, f.s, engine.WorktreeEffectID, spec), false)
	if !strings.Contains(got.Error, "not "+f.wt) {
		t.Fatalf("error %q does not say where the worktree must be", got.Error)
	}
	if _, err := os.Stat(elsewhere); err == nil {
		t.Fatal("a worktree was made outside the worktrees root")
	}
	spec = f.worktreeSpec()
	spec.Params.Branch = "main"
	wantFailed(t, x.Do(context.Background(), testRun, f.s, engine.WorktreeEffectID, spec), false)
}

// With Options.Locks set, the worktree effect runs under the repository's
// lock (gitws.LockRepo): while `jackstay clean` holds it, the effect waits,
// and a context that ends meanwhile makes it a retryable failure.
func TestWorktreeWaitsForTheRepositoryLock(t *testing.T) {
	f := newFixture(t)
	locks := filepath.Join(t.TempDir(), "locks")
	x := effects.New(effects.Options{Blobs: f.blobs, GitTemp: filepath.Join(t.TempDir(), "git"), Locks: locks, Logf: t.Logf})
	unlock, err := gitws.LockRepo(context.Background(), locks, f.repo)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	wantFailed(t, x.Do(ctx, testRun, f.s, engine.WorktreeEffectID, f.worktreeSpec()), true)
	if _, err := os.Stat(f.wt); err == nil {
		t.Fatal("the worktree was made while the lock was held")
	}
	unlock()
	wantSucceeded(t, x.Do(context.Background(), testRun, f.s, engine.WorktreeEffectID, f.worktreeSpec()))
}

// A fresh retry's snapshot keeps the failed tree under the run's failed
// ref and is safe to repeat (the ref is kept, even after the reset); the
// reset then brings the worktree and branch back to Head.
func TestSnapshotThenReset(t *testing.T) {
	f := newFixture(t)
	f.makeWorktree(t)
	f.s.Status = engine.StatusRunning
	writeFile(t, f.wt, "half.txt", "half done\n")
	snapID, resetID := engine.RetrySnapshotEffectID(9), engine.RetryResetEffectID(9)
	snap := engine.EffectSpec{Kind: engine.EffectSnapshot, Try: 1,
		Params: engine.EffectParams{Path: f.wt, Branch: f.branch, Attempt: "build.1.a1"}}
	got := wantSucceeded(t, f.x.Do(context.Background(), testRun, f.s, snapID, snap))
	ref := "refs/jackstay/" + testRun + "/failed/build.1.a1"
	if got.Result.Ref != ref || len(got.Result.SHA) != 40 {
		t.Fatalf("snapshot = %+v", got)
	}
	if b := gitT(t, f.repo, "show", got.Result.SHA+":half.txt"); b != "half done" {
		t.Fatalf("snapshot's half.txt = %q", b)
	}
	reset := engine.EffectSpec{Kind: engine.EffectReset, Try: 1,
		Params: engine.EffectParams{Path: f.wt, Branch: f.branch, Head: f.base}}
	if r := wantSucceeded(t, f.x.Do(context.Background(), testRun, f.s, resetID, reset)); r.Result.SHA != f.base {
		t.Fatalf("reset = %+v", r)
	}
	if _, err := os.Stat(filepath.Join(f.wt, "half.txt")); !os.IsNotExist(err) {
		t.Fatalf("half.txt after the reset: %v", err)
	}
	// Done again (an outcome lost to a crash): the same snapshot, the
	// same reset.
	if again := wantSucceeded(t, f.x.Do(context.Background(), testRun, f.s, snapID, snap)); again.Result.SHA != got.Result.SHA {
		t.Fatalf("snapshot again = %+v, want %s", again, got.Result.SHA)
	}
	wantSucceeded(t, f.x.Do(context.Background(), testRun, f.s, resetID, reset))
	if b := gitT(t, f.repo, "rev-parse", "refs/heads/"+f.branch); b != f.base {
		t.Fatalf("branch at %s, want %s", b, f.base)
	}
}

// A snapshot or reset that names another worktree or branch than the
// run's is refused.
func TestSnapshotOfAnotherWorktreeIsRefused(t *testing.T) {
	f := newFixture(t)
	f.makeWorktree(t)
	f.s.Status = engine.StatusRunning
	for _, spec := range []engine.EffectSpec{
		{Kind: engine.EffectSnapshot, Try: 1, Params: engine.EffectParams{Path: f.repo, Branch: f.branch, Attempt: "a"}},
		{Kind: engine.EffectReset, Try: 1, Params: engine.EffectParams{Path: f.wt, Branch: "main", Head: f.base}},
	} {
		wantFailed(t, f.x.Do(context.Background(), testRun, f.s, "retry.1."+spec.Kind, spec), false)
	}
}
