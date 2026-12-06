package gitws

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/ravistakumar/jackstay/internal/failpoint"
	"github.com/ravistakumar/jackstay/internal/fsread"
)

// ErrBranchUnmerged is returned by RemoveWorktree, after it has finished
// everything else, when it was asked to delete a branch and kept it because
// the branch is not merged into the repository's HEAD and force was not set.
var ErrBranchUnmerged = errors.New("gitws: branch kept: it is not merged")

// ErrWorktreeLocked is returned by EnsureWorktree for a registered worktree
// that is locked, other than by an add still in progress (EnsureWorktree waits
// for that). It is deliberately not retryable: a killed add leaves the lock
// behind for good, so someone has to look and run `git worktree unlock`.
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
	// TempDir, when set, is a private directory (PrivateTempDir) for the
	// output of `worktree add`; see EnsureWorktree. The daemon always sets it.
	TempDir string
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
	if r, err := evalSymlinksBounded(p); err == nil {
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
	ia, errA := statBounded(a) // a may come from a registration
	ib, errB := statBounded(b)
	return errA == nil && errB == nil && os.SameFile(ia, ib)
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
//   - If a registration of repo (read from <common>/worktrees, see
//     registration) is at wt.Path with HEAD on wt.Branch, nothing is done and
//     reconciled is true; headSHA is the branch's tip now, which is ahead of
//     wt.Base once the agent has committed.
//   - If the branch exists but has no worktree (the crash fell between making
//     the branch and checking it out), the worktree is added for that branch.
//     The branch must descend from wt.Base, or ErrDiverged is returned.
//   - Otherwise `git worktree add --no-track -b` creates both from wt.Base.
//
// A failed add is looked at again first: if a registration is now at
// wt.Path (another add, a killed daemon's that git finished on its own, got
// there between the read and the add), it is waited for and reconciled as
// above.
//
// A failed add is otherwise retried once after `git worktree prune`, but only when a
// registration git would prune is at this path or on this branch (a worktree
// directory deleted by hand, or an interrupted add): pruning also drops the
// registrations of the user's own worktrees whose directories are missing, so
// it is not done for failures it cannot cure. A directory at wt.Path that is
// not a worktree and is not empty is never touched; the add fails and the
// error says why.
//
// `git worktree add` and `prune` read every registration of the repository,
// and would block on a FIFO an agent planted in its admin dir; they are not
// started while anything in any admin dir is neither a regular file nor a
// directory (requireQuietRegistrations walks them all), and the error names
// the file. Each such command is also bounded by listAllTimeout (30 s). The
// same holds for `worktree remove` and `branch -D` in RemoveWorktree.
//
// A registered worktree that is locked is reported as ErrWorktreeLocked, with
// the `git worktree unlock` command in the message: git locks a worktree while
// `worktree add` is still checking it out, and a killed add leaves it locked
// and possibly half populated, so it is not handed out. The one lock waited
// for is git's own "initializing" lock taken less than addLockWait ago: a
// daemon killed during an add leaves git finishing it, and the restarted
// daemon must not fail the run for that.
func EnsureWorktree(ctx context.Context, repo string, wt Worktree) (headSHA string, reconciled bool, err error) {
	return ensureWorktree(ctx, repo, wt, true)
}

func ensureWorktree(ctx context.Context, repo string, wt Worktree, mayWait bool) (headSHA string, reconciled bool, err error) {
	if err := wt.validate(); err != nil {
		return "", false, err
	}
	common, cfg, err := readRepo(ctx, repo)
	if err != nil {
		return "", false, err
	}
	if err := cfg.requireFilesRefs(repo); err != nil {
		return "", false, err
	}
	regs, err := readRegistrations(common)
	if err != nil {
		return "", false, err
	}
	g := call{dir: repo}
	for _, r := range regs {
		if r.prunable || r.path == "" || !samePath(r.path, wt.Path) {
			continue
		}
		switch ref := headRef(r.head); {
		case ref == "" && mayWait && waitForAdd(ctx, r.admin):
			// An add was still writing the registration; it has finished.
			return ensureWorktree(ctx, repo, wt, false)
		case ref != "refs/heads/"+wt.Branch:
			return "", false, fmt.Errorf("gitws: worktree %s is on %q, not on branch %s", wt.Path, ref, wt.Branch)
		case r.locked && mayWait && waitForAdd(ctx, r.admin):
			// The add that held the lock has finished: look again.
			return ensureWorktree(ctx, repo, wt, false)
		case r.locked:
			return "", false, fmt.Errorf("%w: %s: an add is still running, or was killed and left it half checked out; "+
				"if no git process is adding it, run `git worktree unlock %s` (or clean the run) and try again", ErrWorktreeLocked, wt.Path, wt.Path)
		}
		if mayWait {
			waited, err := waitStill(ctx, r.admin)
			if err != nil {
				return "", false, err
			}
			if waited {
				// It was fresh: a failed add's clean-up would be over by now.
				return ensureWorktree(ctx, repo, wt, false)
			}
		}
		out, err := g.run(ctx, "rev-parse", "--verify", "refs/heads/"+wt.Branch+"^{commit}")
		if err != nil {
			return "", false, err
		}
		return oneLine(out), true, nil
	}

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
		if err := requireQuietRegistrations(common); err != nil {
			return "", false, err
		}
		// The add's output goes to files in TempDir: an add that outlives a
		// killed daemon then finishes instead of dying of SIGPIPE and
		// removing the worktree after the next daemon has found it.
		if wt.TempDir != "" {
			if err := os.MkdirAll(wt.TempDir, 0o700); err != nil {
				return "", false, fmt.Errorf("gitws: %w", err)
			}
		}
		if beforeAdd != nil {
			beforeAdd()
		}
		_, err = runListingAll(ctx, call{dir: repo, outDir: wt.TempDir}, args...)
		if err == nil {
			break
		}
		if ctx.Err() != nil || errors.Is(err, ErrRetryable) {
			return "", false, err
		}
		if mayWait {
			// Another add (a killed daemon's, finishing on its own) may have
			// made the branch or the directory since the registrations were
			// read: if it registered the worktree, that is the run's.
			again, lerr := raced(ctx, common, wt)
			if lerr != nil {
				return "", false, lerr
			}
			if again {
				return ensureWorktree(ctx, repo, wt, false)
			}
		}
		if attempt > 0 {
			return "", false, err
		}
		stale, lerr := hasStaleRegistration(common, wt)
		if lerr != nil {
			return "", false, lerr
		}
		if !stale {
			return "", false, err
		}
		if perr := pruneOwn(common, wt); perr != nil {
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

// raced reports whether, after a failed add, a registration that git
// would not prune is at wt's path, or one is still being written (its
// gitdir names no directory yet): the add lost a race with another. It
// waits for an add still at work first (waitForAdd), so the caller can
// look again and reconcile what that add made.
func raced(ctx context.Context, common string, wt Worktree) (bool, error) {
	regs, err := readRegistrations(common)
	if err != nil {
		return false, err
	}
	found := false
	for _, r := range regs {
		switch {
		case r.prunable:
		case r.path != "" && samePath(r.path, wt.Path):
			waitForAdd(ctx, r.admin)
			found = true
		case r.path == "" && r.locked:
			if waitForAdd(ctx, r.admin) {
				found = true
			}
		}
	}
	return found, nil
}

// hasStaleRegistration reports whether a registration in common that git
// would prune is at wt's path or on wt's branch: the kind of leftover that
// makes `worktree add` fail and that `worktree prune` clears.
func hasStaleRegistration(common string, wt Worktree) (bool, error) {
	regs, err := staleRegistrations(common, wt)
	return len(regs) > 0, err
}

// staleRegistrations returns the prunable registrations that are wt's: those
// whose recorded directory is wt.Path, or whose HEAD names wt's branch and
// whose admin dir git named after wt's directory (HEAD alone is a file in an
// admin dir that others may write).
func staleRegistrations(common string, wt Worktree) ([]registration, error) {
	regs, err := readRegistrations(common)
	if err != nil {
		return nil, err
	}
	var res []registration
	for _, r := range regs {
		byHead := headRef(r.head) == "refs/heads/"+wt.Branch && runAdminName(filepath.Base(r.admin), filepath.Base(wt.Path))
		if r.prunable && ((r.raw != "" && samePath(r.raw, wt.Path)) || byHead) {
			res = append(res, r)
		}
	}
	return res, nil
}

// pruneOwn removes the admin dirs of wt's own stale registrations, which is
// what `git worktree prune` would do for them, and nothing else: a prune
// also drops the registrations of the user's worktrees whose directories are
// missing (an unmounted drive), which are not jackstay's to remove. Each
// admin dir is a real directory under <common>/worktrees (readRegistrations
// skips links) and RemoveAll does not follow links inside it.
func pruneOwn(common string, wt Worktree) error {
	regs, err := staleRegistrations(common, wt)
	if err != nil {
		return err
	}
	root := filepath.Join(common, "worktrees")
	for _, r := range regs {
		if filepath.Dir(r.admin) != root {
			return fmt.Errorf("gitws: %s is not a worktree registration", r.admin)
		}
		if err := os.RemoveAll(r.admin); err != nil {
			return fmt.Errorf("gitws: %w", err)
		}
	}
	return nil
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
// own stale registration if its directory was already gone (removing that
// admin dir alone, never a repository-wide prune: the user's other worktrees
// with missing directories are not its business), and deletes the run's refs
// under refs/jackstay/<run>/. It is safe to call again. An invalid run is refused
// before anything is removed.
//
// With deleteBranch set it then deletes branch, but only if the branch is
// merged into the HEAD of repo or force is set. When it keeps an unmerged
// branch it still does everything above and returns an error wrapping
// ErrBranchUnmerged. A branch that does not exist is not an error.
//
// The worktree is removed only through a registration, not stale, whose path
// resolves to path. If the agent rewrote its registration,
// none does, and nothing at path is removed (it is never removed through what
// the agent wrote). If path still exists afterwards, the run's refs are
// deleted, the branch is kept, and the error wraps ErrDiverged and names the
// directory left behind, for the user to remove by hand; calling again once it
// is gone finishes the clean.
func RemoveWorktree(ctx context.Context, repo, path, run string, deleteBranch bool, branch string, force bool) error {
	if err := checkRefComponent("run", run); err != nil {
		return err
	}
	common, _, err := readRepo(ctx, repo)
	if err != nil {
		return err
	}
	regs, err := readRegistrations(common)
	if err != nil {
		return err
	}
	g := call{dir: repo}
	want := canonical(path)
	for _, r := range regs {
		// A directory that is already gone is left to prune. The registered
		// path is compared, resolved, with the caller's and never used: the
		// agent can rewrite its registration (see bindWorktree).
		if r.prunable || r.path == "" || !sameDir(r.path, want) {
			continue
		}
		if err := requireQuietRegistrations(common); err != nil {
			return err
		}
		if _, err := runListingAll(ctx, g, "worktree", "remove", "--force", "--force", want); err != nil {
			return err
		}
	}
	// Clear a leftover registration of this run, and only that: a `git
	// worktree prune` would also drop the user's own stale registrations.
	if err := pruneOwn(common, Worktree{Path: path, Branch: branch}); err != nil {
		return err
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
	fpBeforeBranchDelete.Hit()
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
	if err := requireQuietRegistrations(common); err != nil {
		return err
	}
	_, err = runListingAll(ctx, g, "branch", "-D", branch)
	return err
}

// ForgetRegistrations removes, from repo's <common>/worktrees, the admin
// dirs of the run's registrations: HEAD names branch, which must be a run's
// (jackstay/…), and the admin dir has the name git gives the worktree
// <home>/worktrees/<run> (runAdminName), since HEAD alone can be written by
// whoever can write that admin dir, and a worktree of the user's may be on
// the branch. It is `jackstay clean --force` for a worktree whose
// registration was rewritten to name another directory: once jackstay's own
// directory is removed, the registration is the run's leftover (git would
// keep the branch checked out there), and the directory it now names is
// left as it is. Each admin dir is a real directory under
// <common>/worktrees, removed without following links. It returns how many
// it removed.
func ForgetRegistrations(ctx context.Context, repo, run, branch string) (int, error) {
	if !strings.HasPrefix(branch, "jackstay/") {
		return 0, fmt.Errorf("gitws: %q is not a run's branch", branch)
	}
	if err := checkRefComponent("run", run); err != nil {
		return 0, err
	}
	common, _, err := readRepo(ctx, repo)
	if err != nil {
		return 0, err
	}
	regs, err := readRegistrations(common)
	if err != nil {
		return 0, err
	}
	root := filepath.Join(common, "worktrees")
	n := 0
	for _, r := range regs {
		if headRef(r.head) != "refs/heads/"+branch || filepath.Dir(r.admin) != root || !runAdminName(filepath.Base(r.admin), run) {
			continue
		}
		if err := os.RemoveAll(r.admin); err != nil {
			return n, fmt.Errorf("gitws: %w", err)
		}
		n++
	}
	return n, nil
}

// runAdminName reports whether name is what git names the admin dir of a
// worktree whose directory is called base: base itself, or base with a
// number appended when that name was taken.
func runAdminName(name, base string) bool {
	rest, ok := strings.CutPrefix(name, base)
	if !ok || base == "" {
		return false
	}
	for _, c := range rest {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// fpBeforeBranchDelete is hit by RemoveWorktree once the worktree and the
// run's refs are gone, before the branch is looked at: a `jackstay clean`
// killed there is finished by the next.
var fpBeforeBranchDelete = failpoint.Declare("clean.before_branch_delete")

// CleanPlan is what RemoveWorktree would do for a run, as `jackstay clean
// --dry-run` shows it.
type CleanPlan struct {
	// Worktree says something is at the worktree's path.
	Worktree bool
	// Refs are the run's refs under refs/jackstay/<run>/.
	Refs []string
	// Branch says the run's branch exists; Merged, that it is merged into
	// the repository's HEAD.
	Branch, Merged bool
}

// PlanClean says what RemoveWorktree(ctx, repo, path, run, true, branch, …)
// would find to remove, changing nothing.
func PlanClean(ctx context.Context, repo, path, run, branch string) (CleanPlan, error) {
	var p CleanPlan
	if err := checkRefComponent("run", run); err != nil {
		return p, err
	}
	if _, err := os.Lstat(path); err == nil {
		p.Worktree = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return p, fmt.Errorf("gitws: %w", err)
	}
	g := call{dir: repo}
	out, err := g.run(ctx, "for-each-ref", "--format=%(refname)", "refs/jackstay/"+run+"/")
	if err != nil {
		return p, notRepo(repo, err)
	}
	p.Refs = splitLines(out)
	if branch == "" {
		return p, nil
	}
	if p.Branch, err = branchExists(ctx, repo, branch); err != nil || !p.Branch {
		return p, err
	}
	p.Merged, err = isAncestor(ctx, g, "refs/heads/"+branch, "HEAD")
	if err != nil && exitCode(err) == 128 { // HEAD is unborn: nothing is merged
		err = nil
	}
	return p, err
}

// beforeAdd, when set (by tests only), runs just before EnsureWorktree
// starts `worktree add`.
var beforeAdd func()

// addLockWait bounds how long EnsureWorktree waits for a `worktree add` still
// in progress, counted from when the add locked the worktree. A variable so
// tests can change it.
var addLockWait = 2 * time.Minute

// waitForAdd waits while the registration whose admin dir is admin looks
// like a `worktree add` still at work: it carries git's "initializing" lock,
// or (since git makes the admin dir before it takes the lock, and points HEAD
// at the branch only near the end) its HEAD names no branch yet. It reports
// whether the add finished: the lock went away, HEAD came to name a branch,
// or the whole admin dir went (an add that failed and cleaned up).
//
// It stops at once for a lock with any other reason, and for a lock or HEAD
// last written more than addLockWait ago; in any case it stops after
// addLockWait of its own clock or when ctx ends, so no file (whatever its
// modification time says) holds it longer.
//
// When the add finishes it waits addSettle more before reporting: an add that
// fails removes its lock first and its admin dir and worktree after, and the
// caller must look again only once that clean-up is over.
func waitForAdd(ctx context.Context, admin string) bool {
	deadline := time.Now().Add(addLockWait)
	fresh := func(fi fs.FileInfo) bool {
		return fi.Mode().IsRegular() && time.Since(fi.ModTime()) <= addLockWait && time.Now().Before(deadline)
	}
	for {
		if _, err := os.Lstat(admin); errors.Is(err, fs.ErrNotExist) {
			return settle(ctx)
		}
		locked := filepath.Join(admin, "locked")
		fi, err := os.Lstat(locked)
		switch {
		case err == nil:
			if !fresh(fi) {
				return false
			}
			b, err := fsread.Read(locked, 4096)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil || strings.TrimSpace(string(b)) != "initializing" {
				return false
			}
		case errors.Is(err, fs.ErrNotExist):
			head := filepath.Join(admin, "HEAD")
			fi, err := os.Lstat(head)
			if errors.Is(err, fs.ErrNotExist) {
				if time.Now().After(deadline) {
					return false
				}
				break // not written yet
			}
			if err != nil || !fresh(fi) {
				return false
			}
			b, err := fsread.Read(head, 4096)
			if err != nil {
				return false
			}
			if headRef(string(b)) != "" {
				return settle(ctx)
			}
		default:
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// waitStill waits until the admin dir admin has not changed for addSettle,
// and reports whether it had to wait. A failed `worktree add` unlocks (which
// changes the admin dir) and removes the admin dir and worktree a moment
// later; in between, its registration looks exactly like a finished add's.
// Once the admin dir has stood still for addSettle, any such clean-up is over.
// A worktree in use also changes its admin dir (git writes the index there),
// so the wait stops after addLockWait of its own clock: a registration that
// has lived that long is not a failed add's leftover. An admin dir that is
// already gone is reported as waited, so the caller looks again.
func waitStill(ctx context.Context, admin string) (bool, error) {
	deadline := time.Now().Add(addLockWait)
	waited := false
	for {
		fi, err := os.Lstat(admin)
		if errors.Is(err, fs.ErrNotExist) {
			return true, nil
		}
		if err != nil {
			return waited, fmt.Errorf("gitws: %w", err)
		}
		left := addSettle - time.Since(fi.ModTime())
		if left <= 0 || time.Now().After(deadline) {
			return waited, nil
		}
		waited = true
		select {
		case <-ctx.Done():
			return true, fmt.Errorf("gitws: %w", ctx.Err())
		case <-time.After(min(left, 100*time.Millisecond) + time.Millisecond):
		}
	}
}

// addSettle is how long waitForAdd waits after the lock goes away, and how
// long a registration's admin dir must stand still before it is handed out.
var addSettle = time.Second

func settle(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(addSettle):
		return true
	}
}
