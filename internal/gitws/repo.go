package gitws

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
)

var (
	// ErrNotRepo means the directory is not inside a git repository.
	ErrNotRepo = errors.New("gitws: not a git repository")
	// ErrNoCommits means the repository has no commits yet, so there is no
	// commit to start a run from.
	ErrNoCommits = errors.New("gitws: repository has no commits")
)

// notRepo turns git's "not a git repository" failure into ErrNotRepo and
// leaves every other error as it is.
func notRepo(dir string, err error) error {
	if err != nil && strings.Contains(stderrOf(err), "not a git repository") {
		return fmt.Errorf("%w: %s", ErrNotRepo, dir)
	}
	return err
}

// RepoRoot returns the top-level directory of the working tree that contains
// dir, as git spells it (symbolic links resolved). It returns ErrNotRepo when
// dir is not inside a git repository.
func RepoRoot(dir string) (string, error) {
	out, err := call{dir: dir}.run(context.Background(), "rev-parse", "--show-toplevel")
	if err != nil {
		return "", notRepo(dir, err)
	}
	return oneLine(out), nil
}

// HeadCommit returns the full SHA of the commit HEAD points at in repo. It
// returns ErrNoCommits when the repository has none and ErrNotRepo when repo
// is not a repository.
func HeadCommit(repo string) (string, error) {
	out, err := call{dir: repo}.run(context.Background(), "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil {
		if err = notRepo(repo, err); errors.Is(err, ErrNotRepo) {
			return "", err
		}
		// With --quiet, a HEAD that does not name a commit is a silent exit 1.
		if exitCode(err) == 1 {
			return "", fmt.Errorf("%w: %s", ErrNoCommits, repo)
		}
		return "", err
	}
	return oneLine(out), nil
}

// Dirty reports whether the working tree of repo has any change, staged,
// unstaged or untracked, as `git status --porcelain` sees it. It never
// refreshes the index.
func Dirty(repo string) (bool, error) {
	out, err := call{dir: repo}.run(context.Background(), "status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		return false, notRepo(repo, err)
	}
	return len(strings.TrimSpace(string(out))) > 0, nil
}

var versionRE = regexp.MustCompile(`^git version (\d+)\.(\d+)`)

// parseVersion reads the output of `git version`.
func parseVersion(s string) (major, minor int, err error) {
	m := versionRE.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, 0, fmt.Errorf("gitws: cannot read git version from %q", s)
	}
	major, _ = strconv.Atoi(m[1])
	minor, _ = strconv.Atoi(m[2])
	return major, minor, nil
}

// minGitMajor and minGitMinor are the oldest git this package supports. 2.40
// is the first with GIT_ATTR_SOURCE, which GateMaterial relies on; `git
// merge-tree --write-tree` came in 2.38.
const minGitMajor, minGitMinor = 2, 40

// supportedVersion reports whether git major.minor is new enough.
func supportedVersion(major, minor int) bool {
	return major > minGitMajor || (major == minGitMajor && minor >= minGitMinor)
}

// versionOK remembers a successful CheckVersion for the life of the process.
var versionOK atomic.Bool

// CheckVersion returns an error unless the git binary on PATH is 2.40 or
// later. Older git ignores GIT_ATTR_SOURCE without a word, which would let a
// run's own .gitattributes change what a gate shows, so GateMaterial calls it
// and refuses to run on an old git. A success is remembered.
func CheckVersion(ctx context.Context) error {
	if versionOK.Load() {
		return nil
	}
	major, minor, err := Version(ctx)
	if err != nil {
		return err
	}
	if !supportedVersion(major, minor) {
		return fmt.Errorf("gitws: git %d.%d is too old: %d.%d or later is required", major, minor, minGitMajor, minGitMinor)
	}
	versionOK.Store(true)
	return nil
}

// Version returns the major and minor version of the git binary on PATH. The
// package needs 2.40 or later; see CheckVersion.
func Version(ctx context.Context) (major, minor int, err error) {
	out, err := call{}.run(ctx, "version")
	if err != nil {
		return 0, 0, err
	}
	return parseVersion(string(out))
}

// TrackedPaths returns the paths, slash-separated and relative to the
// root of repo, of everything in the tree of repo's HEAD commit: what a
// run's worktree holds when it is created. `jackstay doctor` checks only
// these in the checkout.
func TrackedPaths(ctx context.Context, repo string) ([]string, error) {
	out, err := call{dir: repo}.run(ctx, "ls-tree", "-r", "-z", "--full-tree", "--name-only", "HEAD")
	if err != nil {
		return nil, notRepo(repo, err)
	}
	var paths []string
	for _, p := range bytes.Split(out, []byte{0}) {
		if len(p) > 0 {
			paths = append(paths, string(p))
		}
	}
	return paths, nil
}
