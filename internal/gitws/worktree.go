package gitws

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// ErrBranchUnmerged is returned by RemoveWorktree, after it has finished
// everything else, when it was asked to delete a branch and kept it because
// the branch is not merged into the repository's HEAD and force was not set.
var ErrBranchUnmerged = errors.New("gitws: branch kept: it is not merged")

// ErrWorktreeLocked is returned by EnsureWorktree for a registered worktree
// that is locked. It is deliberately not retryable: git locks a worktree for
// the length of `worktree add` and a kill leaves the lock behind for good, so
// someone has to look and run `git worktree unlock`.
var ErrWorktreeLocked = errors.New("gitws: worktree is locked")

// Worktree names the workspace of one run.
type Worktree struct {
	// Path is the absolute path of the worktree directory.
	Path string
	// Branch is the run's branch, without the refs/heads/ prefix.
	Branch string
	// Base is the commit the branch starts from. Callers pin it to a full SHA
	// when the run begins, so that a branch found after a crash can be checked
	// against it.
	Base string
}

func (w Worktree) validate() error {
	switch {
	case !filepath.IsAbs(w.Path):
		return fmt.Errorf("gitws: worktree path %q is not absolute", w.Path)
	case w.Branch == "" || strings.HasPrefix(w.Branch, "-"):
		return fmt.Errorf("gitws: invalid worktree branch %q", w.Branch)
	case w.Base == "" || strings.HasPrefix(w.Base, "-"):
		return fmt.Errorf("gitws: invalid worktree base %q", w.Base)
	}
	return nil
}

var (
	nonSlug   = regexp.MustCompile(`[^a-z0-9]+`)
	slugLimit = 40
)

// Slug turns a run's intent into the readable part of its branch name: lower
// case, only a-z, 0-9 and "-", at most 40 characters, no leading or trailing
// "-", and "run" when nothing is left. The caller builds the branch name
// jackstay/<slug>-<id4>.
func Slug(intent string) string {
	s := nonSlug.ReplaceAllString(strings.ToLower(intent), "-")
	s = strings.Trim(s, "-")
	if len(s) > slugLimit {
		s = strings.TrimRight(s[:slugLimit], "-")
	}
	if s == "" {
		return "run"
	}
	return s
}

// canonical resolves symbolic links in p, before any ".." in it is applied: a
// path is never cleaned first, because cleaning turns link/.. into the link's
// parent and not into the parent of the directory the link points at. The tail
// of p that does not exist yet (nothing there can be a link) is kept as
// written, so a worktree that has not been created compares equal to the same
// path spelled through a symlink (macOS's /tmp, for one).
func canonical(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	trimmed := strings.TrimRight(p, string(filepath.Separator))
	if trimmed == "" {
		return filepath.Clean(p)
	}
	dir, base := filepath.Split(trimmed)
	if dir == "" {
		return filepath.Clean(trimmed)
	}
	return filepath.Join(canonical(dir), base)
}

// samePath reports whether a and b name the same file system location. Git
// prints worktree paths with symbolic links resolved, so they are not always
// spelled the way the caller spelled them.
func samePath(a, b string) bool {
	if canonical(a) == canonical(b) {
		return true
	}
	ia, errA := os.Stat(a)
	ib, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(ia, ib)
}

// listed is one entry of `git worktree list --porcelain`.
type listed struct {
	Path     string
	Head     string
	Branch   string // full ref name; "" when detached
	Main     bool   // the repository's own working tree, which git lists first
	Locked   bool
	Prunable bool
}

// listWorktrees returns every worktree git has registered for repo.
func listWorktrees(ctx context.Context, repo string) ([]listed, error) {
	out, err := call{dir: repo}.run(ctx, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, notRepo(repo, err)
	}
	var (
		res []listed
		cur *listed
	)
	for _, tok := range strings.Split(string(out), "\x00") {
		if tok == "" { // a blank field ends a record
			cur = nil
			continue
		}
		key, val, _ := strings.Cut(tok, " ")
		if key == "worktree" {
			res = append(res, listed{Path: val, Main: len(res) == 0})
			cur = &res[len(res)-1]
			continue
		}
		if cur == nil {
			continue
		}
		switch key {
		case "HEAD":
			cur.Head = val
		case "branch":
			cur.Branch = val
		case "locked":
			cur.Locked = true
		case "prunable":
			cur.Prunable = true
		}
	}
	return res, nil
}

// branchExists reports whether refs/heads/<branch> exists in repo.
func branchExists(ctx context.Context, repo, branch string) (bool, error) {
	_, err := call{dir: repo}.run(ctx, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	switch {
	case err == nil:
		return true, nil
	case exitCode(err) == 1:
		return false, nil
	}
	return false, err
}

// isAncestor reports whether commit a is an ancestor of (or equal to) b, as g
// sees them.
func isAncestor(ctx context.Context, g call, a, b string) (bool, error) {
	_, err := g.run(ctx, "merge-base", "--is-ancestor", a, b)
	switch {
	case err == nil:
		return true, nil
	case exitCode(err) == 1:
		return false, nil
	}
	return false, err
}

// EnsureWorktree makes sure the run's worktree exists on its branch, without
// touching the user's checkout, index or current branch. It returns the
// worktree's current HEAD. It is safe to call again after a crash:
//
//   - If git already lists wt.Path on wt.Branch, nothing is done and
//     reconciled is true; headSHA is the worktree's HEAD now, which is ahead of
//     wt.Base once the agent has committed.
//   - If the branch exists but has no worktree (the crash fell between making
//     the branch and checking it out), the worktree is added for that branch.
//     The branch must descend from wt.Base, or ErrDiverged is returned.
//   - Otherwise `git worktree add --no-track -b` creates both from wt.Base.
//
// A failed add is retried once after `git worktree prune`, but only when git
// lists a prunable registration for this path or this branch (a worktree
// directory deleted by hand, or an interrupted add): pruning also drops the
// registrations of the user's own worktrees whose directories are missing, so
// it is not done for failures it cannot cure. A directory at wt.Path that is
// not a worktree and is not empty is never touched; the add fails and the
// error says why.
//
// A registered worktree that is locked is reported as ErrWorktreeLocked, with
// the `git worktree unlock` command in the message: git locks a worktree while
// `worktree add` is still checking it out, and a killed add leaves it locked
// and possibly half populated, so it is not handed out.
func EnsureWorktree(ctx context.Context, repo string, wt Worktree) (headSHA string, reconciled bool, err error) {
	if err := wt.validate(); err != nil {
		return "", false, err
	}
	list, err := listWorktrees(ctx, repo)
	if err != nil {
		return "", false, err
	}
	for _, e := range list {
		if e.Prunable || !samePath(e.Path, wt.Path) {
			continue
		}
		switch {
		case e.Branch != "refs/heads/"+wt.Branch:
			return "", false, fmt.Errorf("gitws: worktree %s is on %q, not on branch %s", wt.Path, e.Branch, wt.Branch)
		case e.Locked:
			return "", false, fmt.Errorf("%w: %s: an add is still running, or was killed and left it half checked out; "+
				"if no git process is adding it, run `git worktree unlock %s` (or clean the run) and try again", ErrWorktreeLocked, wt.Path, wt.Path)
		}
		return e.Head, true, nil
	}

	g := call{dir: repo}
	for attempt := 0; ; attempt++ {
		exists, err := branchExists(ctx, repo, wt.Branch)
		if err != nil {
			return "", false, err
		}
		args := []string{"worktree", "add", "--no-track", "-b", wt.Branch, wt.Path, wt.Base}
		if exists {
			descends, err := isAncestor(ctx, g, wt.Base, "refs/heads/"+wt.Branch)
			if err != nil {
				return "", false, err
			}
			if !descends {
				return "", false, fmt.Errorf("%w: branch %s exists but does not descend from %s", ErrDiverged, wt.Branch, wt.Base)
			}
			args = []string{"worktree", "add", wt.Path, wt.Branch}
		}
		_, err = g.run(ctx, args...)
		if err == nil {
			break
		}
		if attempt > 0 || ctx.Err() != nil || errors.Is(err, ErrRetryable) {
			return "", false, err
		}
		stale, lerr := hasStaleRegistration(ctx, repo, wt)
		if lerr != nil {
			return "", false, lerr
		}
		if !stale {
			return "", false, err
		}
		if _, perr := g.run(ctx, "worktree", "prune"); perr != nil {
			return "", false, perr
		}
	}
	// The branch tip is what the new worktree checked out. It is read from the
	// repository, not by running git in the worktree, whose .git file is not
	// to be trusted once an agent has had it.
	out, err := g.run(ctx, "rev-parse", "--verify", "refs/heads/"+wt.Branch+"^{commit}")
	if err != nil {
		return "", false, err
	}
	return oneLine(out), false, nil
}

// hasStaleRegistration reports whether git lists a prunable worktree at wt's
// path or on wt's branch: the kind of leftover that makes `worktree add` fail
// and that `worktree prune` clears.
func hasStaleRegistration(ctx context.Context, repo string, wt Worktree) (bool, error) {
	list, err := listWorktrees(ctx, repo)
	if err != nil {
		return false, err
	}
	for _, e := range list {
		if e.Prunable && (samePath(e.Path, wt.Path) || e.Branch == "refs/heads/"+wt.Branch) {
			return true, nil
		}
	}
	return false, nil
}

var refComponent = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)

// checkRefComponent rejects names that could not be one safe component of a
// ref: it keeps run and attempt IDs from escaping refs/jackstay/.
func checkRefComponent(what, s string) error {
	if !refComponent.MatchString(s) || strings.Contains(s, "..") || strings.HasSuffix(s, ".lock") || strings.HasSuffix(s, ".") {
		return fmt.Errorf("gitws: invalid %s %q for a ref name", what, s)
	}
	return nil
}

// DeleteRunRefs deletes every ref under refs/jackstay/<run>/ in repo, which is
// where failed-attempt snapshots are kept. It is not an error for there to be
// none.
func DeleteRunRefs(ctx context.Context, repo, run string) error {
	if err := checkRefComponent("run", run); err != nil {
		return err
	}
	g := call{dir: repo}
	out, err := g.run(ctx, "for-each-ref", "--format=%(refname)", "refs/jackstay/"+run+"/")
	if err != nil {
		return err
	}
	refs := splitLines(out)
	if len(refs) == 0 {
		return nil
	}
	var in bytes.Buffer
	for _, ref := range refs {
		fmt.Fprintf(&in, "delete %s\n", ref)
	}
	g.stdin = in.Bytes()
	_, err = g.run(ctx, "update-ref", "--stdin")
	return err
}

// RemoveWorktree is `jackstay clean` for one run: it removes the worktree
// (even with uncommitted changes, even if git has it locked), clears the run's
// own stale registration if its directory was already gone, and deletes the
// run's refs under refs/jackstay/<run>/. It prunes only for that registration
// (see EnsureWorktree): the user's other worktrees with missing directories
// are not its business. It is safe to call again. An invalid run is refused
// before anything is removed.
//
// With deleteBranch set it then deletes branch, but only if the branch is
// merged into the HEAD of repo or force is set. When it keeps an unmerged
// branch it still does everything above and returns an error wrapping
// ErrBranchUnmerged. A branch that does not exist is not an error.
//
// The worktree is removed only through a registration that git lists, not
// stale, whose path resolves to path. If the agent rewrote its registration,
// none does, and nothing at path is removed (it is never removed through what
// the agent wrote). If path still exists afterwards, the run's refs are
// deleted, the branch is kept, and the error wraps ErrDiverged and names the
// directory left behind, for the user to remove by hand; calling again once it
// is gone finishes the clean.
func RemoveWorktree(ctx context.Context, repo, path, run string, deleteBranch bool, branch string, force bool) error {
	if err := checkRefComponent("run", run); err != nil {
		return err
	}
	list, err := listWorktrees(ctx, repo)
	if err != nil {
		return err
	}
	g := call{dir: repo}
	want := canonical(path)
	for _, e := range list {
		if e.Prunable {
			continue // a directory that is already gone is left to prune
		}
		// The registered path is compared, resolved, with the caller's and
		// never used: the agent can rewrite what git lists (see bindWorktree).
		have, ok := resolveListed(e.Path)
		if !ok || !sameDir(have, want) {
			continue
		}
		if _, err := g.run(ctx, "worktree", "remove", "--force", "--force", have); err != nil {
			return err
		}
	}
	// Prune only to clear a leftover of this run: a prune also drops the
	// registrations of the user's own worktrees whose directories are missing.
	stale, err := hasStaleRegistration(ctx, repo, Worktree{Path: path, Branch: branch})
	if err != nil {
		return err
	}
	if stale {
		if _, err := g.run(ctx, "worktree", "prune"); err != nil {
			return err
		}
	}
	if err := DeleteRunRefs(ctx, repo, run); err != nil {
		return err
	}
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("%w: %s is still there: git has no intact registration for it (was it rewritten?), "+
			"so it was not removed; remove it by hand and clean again", ErrDiverged, path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("gitws: %w", err)
	}
	if !deleteBranch || branch == "" {
		return nil
	}
	exists, err := branchExists(ctx, repo, branch)
	if err != nil || !exists {
		return err
	}
	if !force {
		merged, err := isAncestor(ctx, g, "refs/heads/"+branch, "HEAD")
		if err != nil && exitCode(err) != 128 { // 128: HEAD is unborn, so nothing is merged
			return err
		}
		if !merged {
			return fmt.Errorf("%w: %s", ErrBranchUnmerged, branch)
		}
	}
	_, err = g.run(ctx, "branch", "-D", branch)
	return err
}
