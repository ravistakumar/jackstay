package gitws

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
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

// Version returns the major and minor version of the git binary on PATH. The
// package needs 2.38 or later, for `git merge-tree --write-tree`.
func Version(ctx context.Context) (major, minor int, err error) {
	out, err := call{}.run(ctx, "version")
	if err != nil {
		return 0, 0, err
	}
	return parseVersion(string(out))
}
