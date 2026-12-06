package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/ravistakumar/jackstay/daemon"
	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/gitws"
	"github.com/ravistakumar/jackstay/internal/supervisor"
)

// cleanTimeout bounds one run's clean, the wait for the repository's lock
// included.
const cleanTimeout = 2 * time.Minute

// cleanCmd is `jackstay clean`: for each run named (or, with --all, every
// run in the ledger) that has ended, completed or cancelled, or that failed
// and rests, it removes the worktree, deletes the run's refs under
// refs/jackstay/<run>/ and deletes the branch if it is merged into the
// repository's HEAD (or with --force). A live run is refused by name
// (--all skips it). It never touches the journal, the ledger or the blobs,
// and records nothing: the audit trail stays as it was. --dry-run says what
// it would do. It is idempotent.
func cleanCmd(c *cmd, args []string) int {
	fs := c.flags()
	all := fs.Bool("all", false, "")
	force := fs.Bool("force", false, "")
	dry := fs.Bool("dry-run", false, "")
	pos, err := c.parse(fs, args)
	switch {
	case err != nil:
		return c.usage("%v", err)
	case *all && len(pos) > 0:
		return c.usage("name runs or give --all, not both")
	case !*all && len(pos) == 0:
		return c.usage("name a run, or give --all")
	}
	l, err := readLedger(c.env.Home)
	if err != nil {
		return c.fail("%v", err)
	}
	var runs []*ledgerRun
	if *all {
		runs = l.Runs
	}
	for _, arg := range pos {
		lr, err := l.resolve(arg)
		if err != nil {
			return c.fail("%v", err)
		}
		runs = append(runs, lr)
	}
	code := ExitOK
	for _, lr := range runs {
		v, err := lr.open(c.env.Home)
		if err != nil {
			code = max(code, c.fail("%v", err))
			continue
		}
		if why := notCleanable(c.env.Home, v.State); why != "" {
			if *all {
				c.out("skipped %s: it %s", lr.ID, why)
				continue
			}
			code = max(code, c.refuse("%s %s; clean only takes what a run that has ended (completed or cancelled) or failed left behind", lr.ID, why))
			continue
		}
		code = max(code, cleanRun(c, v.State, *force, *dry))
	}
	return code
}

// notCleanable says why the run in state s cannot be cleaned, or "". A
// failed run whose attempt directories have a held child.lock is in use:
// a process it started may still change its worktree.
func notCleanable(home string, s engine.RunState) string {
	switch {
	case s.Status == engine.StatusCompleted, s.Status == engine.StatusCancelled:
		return ""
	case s.Status == engine.StatusFailed && len(s.LiveAttempts()) == 0:
		held, err := supervisor.HeldChildLocks(home, s.Run)
		if err != nil {
			return fmt.Sprintf("failed, and cannot be checked for processes still running: %v", err)
		}
		if len(held) > 0 {
			return fmt.Sprintf("failed, but a process it started still holds %s (find it with: lsof %s)", held[0], shellWord(held[0]))
		}
		return ""
	case s.Status == engine.StatusNone:
		return "has no journal yet"
	}
	return "is " + string(s.Status)
}

// cleanRun cleans one run, or with dry says what it would do.
func cleanRun(c *cmd, s engine.RunState, force, dry bool) int {
	run, repo, wt, branch := s.Run, s.Created.Repo, s.Worktree, s.Created.Branch
	ctx, cancel := context.WithTimeout(context.Background(), cleanTimeout)
	defer cancel()
	if _, err := gitws.RepoRoot(repo); err != nil {
		return cleanOrphan(c, s, force, dry)
	}
	plan, err := gitws.PlanClean(ctx, repo, wt, run, branch)
	if err != nil {
		return c.fail("%s: %v", run, err)
	}
	if !plan.Worktree && len(plan.Refs) == 0 && (!plan.Branch || !plan.Merged && !force) {
		if plan.Branch {
			c.out("%s: nothing to clean but the branch %s, which is not merged into %s's HEAD (--force deletes it)", run, branch, repo)
		} else {
			c.out("%s: nothing to clean", run)
		}
		return ExitOK
	}
	verb := func(would, did string) string {
		if dry {
			return "would " + would
		}
		return did
	}
	if dry {
		if plan.Worktree {
			c.out("%s: would remove the worktree %s", run, wt)
		}
		if n := len(plan.Refs); n > 0 {
			c.out("%s: would delete %s under refs/jackstay/%s/", run, plural(n, "ref"), run)
		}
		cleanBranchLine(c, run, repo, branch, plan, force, verb)
		return ExitOK
	}
	unlock, err := gitws.LockRepo(ctx, daemon.LocksDir(c.env.Home), repo)
	if err != nil {
		return c.fail("%s: %v", run, err)
	}
	defer unlock()
	err = gitws.RemoveWorktree(ctx, repo, wt, run, true, branch, force)
	if errors.Is(err, gitws.ErrDiverged) && force && inWorktrees(c.env.Home, run, wt) {
		// The registration was rewritten, so git cannot remove the
		// worktree. --force removes the directory (it is jackstay's own,
		// <home>/worktrees/<run>; links in it are removed, not followed),
		// and the clean goes on: the registration, its directory now gone,
		// is pruned.
		if rerr := os.RemoveAll(wt); rerr != nil {
			return c.fail("%s: removing %s: %v", run, wt, rerr)
		}
		err = gitws.RemoveWorktree(ctx, repo, wt, run, true, branch, force)
	}
	switch {
	case errors.Is(err, gitws.ErrDiverged):
		return c.fail("%s: %v (jackstay clean --force removes it, since it is jackstay's own directory)", run, err)
	case err != nil && !errors.Is(err, gitws.ErrBranchUnmerged):
		return c.fail("%s: %v", run, err)
	}
	if plan.Worktree {
		c.out("%s: removed the worktree %s", run, wt)
	}
	if n := len(plan.Refs); n > 0 {
		c.out("%s: deleted %s under refs/jackstay/%s/", run, plural(n, "ref"), run)
	}
	cleanBranchLine(c, run, repo, branch, plan, force, verb)
	return ExitOK
}

// cleanBranchLine says what happens to the run's branch.
func cleanBranchLine(c *cmd, run, repo, branch string, plan gitws.CleanPlan, force bool, verb func(would, did string) string) {
	switch {
	case !plan.Branch:
	case plan.Merged || force:
		c.out("%s: %s the branch %s", run, verb("delete", "deleted"), branch)
	default:
		c.out("%s: %s the branch %s: it is not merged into %s's HEAD (--force deletes it)", run, verb("keep", "kept"), branch, repo)
	}
}

// cleanOrphan cleans a run whose repository is gone: only its worktree
// directory is left, and only --force removes it (nothing can check it
// against git).
func cleanOrphan(c *cmd, s engine.RunState, force, dry bool) int {
	wt := s.Worktree
	if _, err := os.Lstat(wt); err != nil {
		c.out("%s: nothing to clean (its repository %s is gone)", s.Run, s.Created.Repo)
		return ExitOK
	}
	if !force || !inWorktrees(c.env.Home, s.Run, wt) {
		return c.fail("%s: its repository %s is gone; jackstay clean --force removes the worktree directory %s", s.Run, s.Created.Repo, wt)
	}
	if dry {
		c.out("%s: would remove the worktree %s (its repository %s is gone)", s.Run, wt, s.Created.Repo)
		return ExitOK
	}
	if err := os.RemoveAll(wt); err != nil {
		return c.fail("%s: %v", s.Run, err)
	}
	c.out("%s: removed the worktree %s (its repository %s is gone)", s.Run, wt, s.Created.Repo)
	return ExitOK
}

// inWorktrees reports whether wt is the directory jackstay makes for run's
// worktree, <home>/worktrees/<run>: the only one --force removes by hand.
func inWorktrees(home, run, wt string) bool {
	abs, err := filepath.Abs(home)
	if err != nil {
		return false
	}
	return wt == filepath.Join(abs, "worktrees", run) || wt == filepath.Join(home, "worktrees", run)
}
