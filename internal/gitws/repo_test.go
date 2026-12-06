package gitws

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestRepoRoot(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	writeFile(t, repo, "deep/er/file.txt", "x\n")
	got, err := RepoRoot(filepath.Join(repo, "deep", "er"))
	if err != nil {
		t.Fatal(err)
	}
	if !samePath(got, repo) {
		t.Errorf("RepoRoot = %s, want %s", got, repo)
	}
}

func TestRepoRootOutsideRepo(t *testing.T) {
	isolatedEnv(t)
	outside := filepath.Join(t.TempDir(), "plain")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	// Do not let a repository above the temp directory (a developer's $HOME
	// under git, say) turn "outside" into "inside".
	parent, err := filepath.EvalSymlinks(filepath.Dir(outside))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CEILING_DIRECTORIES", parent)
	_, err = RepoRoot(outside)
	if !errors.Is(err, ErrNotRepo) {
		t.Errorf("err = %v, want ErrNotRepo", err)
	}
	if _, err := HeadCommit(outside); !errors.Is(err, ErrNotRepo) {
		t.Errorf("HeadCommit err = %v, want ErrNotRepo", err)
	}
	if _, err := Dirty(outside); !errors.Is(err, ErrNotRepo) {
		t.Errorf("Dirty err = %v, want ErrNotRepo", err)
	}
}

func TestRepoRootMissingDirectory(t *testing.T) {
	testEnv(t)
	_, err := RepoRoot(filepath.Join(t.TempDir(), "nope"))
	if err == nil || errors.Is(err, ErrNotRepo) {
		t.Errorf("err = %v, want a plain error for a directory that does not exist", err)
	}
}

func TestHeadCommit(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	want := gitT(t, repo, "rev-parse", "HEAD")
	got, err := HeadCommit(repo)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("HeadCommit = %s, want %s", got, want)
	}
}

func TestHeadCommitNoCommits(t *testing.T) {
	testEnv(t)
	repo := filepath.Join(t.TempDir(), "empty")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, repo, "init", "-q", "-b", "main", "--template=")
	if _, err := HeadCommit(repo); !errors.Is(err, ErrNoCommits) {
		t.Errorf("err = %v, want ErrNoCommits", err)
	}
	// An empty repository is still a repository.
	if _, err := RepoRoot(repo); err != nil {
		t.Errorf("RepoRoot on an empty repo: %v", err)
	}
}

func TestDirty(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	dirty := func() bool {
		t.Helper()
		d, err := Dirty(repo)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	if dirty() {
		t.Error("fresh repo reported dirty")
	}
	writeFile(t, repo, "new.txt", "x\n")
	if !dirty() {
		t.Error("untracked file not reported")
	}
	gitT(t, repo, "add", "new.txt")
	if !dirty() {
		t.Error("staged file not reported")
	}
	gitT(t, repo, "commit", "-q", "-m", "add new")
	if dirty() {
		t.Error("clean again but reported dirty")
	}
	writeFile(t, repo, "a.txt", "changed\n")
	if !dirty() {
		t.Error("modified file not reported")
	}
}

func TestDirtyDoesNotTouchIndex(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	before, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	// Touching the file makes the cached stat data stale, which is exactly
	// when a plain `git status` would rewrite the index.
	stale := time.Unix(1_700_000_000, 0)
	if err := os.Chtimes(filepath.Join(repo, "a.txt"), stale, stale); err != nil {
		t.Fatal(err)
	}
	if _, err := Dirty(repo); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Error("Dirty rewrote the user's index")
	}
}

func TestVersion(t *testing.T) {
	testEnv(t)
	major, minor, err := Version(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !supportedVersion(major, minor) {
		t.Errorf("git %d.%d is older than the 2.40 this package supports", major, minor)
	}
	if err := CheckVersion(t.Context()); err != nil {
		t.Errorf("CheckVersion: %v", err)
	}
}

func TestSupportedVersion(t *testing.T) {
	for _, tc := range []struct {
		major, minor int
		want         bool
	}{
		{2, 54, true}, {2, 40, true}, {2, 39, false}, {2, 38, false}, {1, 99, false}, {3, 0, true}, {10, 1, true},
	} {
		if got := supportedVersion(tc.major, tc.minor); got != tc.want {
			t.Errorf("supportedVersion(%d, %d) = %v, want %v", tc.major, tc.minor, got, tc.want)
		}
	}
}

func TestParseVersion(t *testing.T) {
	for _, tc := range []struct {
		in           string
		major, minor int
		ok           bool
	}{
		{"git version 2.54.0 (Apple Git-157)\n", 2, 54, true},
		{"git version 2.39.5", 2, 39, true},
		{"git version 2.43.0.windows.1", 2, 43, true},
		{"git version 10.1.0", 10, 1, true},
		{"not git", 0, 0, false},
		{"", 0, 0, false},
	} {
		major, minor, err := parseVersion(tc.in)
		if (err == nil) != tc.ok || major != tc.major || minor != tc.minor {
			t.Errorf("parseVersion(%q) = %d, %d, %v", tc.in, major, minor, err)
		}
	}
}

// TrackedPaths lists HEAD's tree, recursively: not what is only in the
// working tree or the index.
func TestTrackedPaths(t *testing.T) {
	repo := initRepo(t)
	writeFile(t, repo, "dir/sub/a.txt", "a")
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "commit", "-q", "-m", "more")
	writeFile(t, repo, "staged.txt", "s")
	gitT(t, repo, "add", "staged.txt")
	writeFile(t, repo, "untracked.txt", "u")
	got, err := TrackedPaths(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got, "dir/sub/a.txt") || slices.Contains(got, "staged.txt") || slices.Contains(got, "untracked.txt") {
		t.Fatalf("TrackedPaths = %q", got)
	}
}
