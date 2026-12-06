package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ravistakumar/jackstay/daemon"
	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/gitws"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/internal/supervisor"
)

// cleanTimeout bounds one run's clean, the wait for the repository's lock
// included.
const cleanTimeout = 2 * time.Minute

// cleanCmd is `jackstay clean`: for each run named (or, with --all, every
// run in the ledger) that has ended, completed or cancelled, or that failed
// and rests, it removes the worktree, deletes the run's refs under
// refs/jackstay/<run>/ and deletes the branch if it is merged into the
// repository's HEAD (or with --force), and removes the run's env.json if a
// failed run left it (the env.secret values kept for retry, which a run
// without its worktree cannot use). A live run is refused by name (--all
// skips it). It never touches the journal, the ledger or the blobs,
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
		code = max(code, cleanOne(c, lr, *all, *force, *dry))
	}
	return code
}

// cleanOne cleans the run lr. Unless dry, it first takes the repository's
// lock, which the daemon also holds while it decides a retry of the run and
// while it makes a worktree, and only then reads the run's state and checks
// that it may be cleaned: a retry is either journaled before the check (the
// run is then running, and refused) or decided after the removal (and
// refused, the worktree being gone).
func cleanOne(c *cmd, lr *ledgerRun, all, force, dry bool) int {
	v, err := lr.open(c.env.Home)
	if err != nil {
		return c.fail("%v", err)
	}
	s := v.State
	if s.Status == engine.StatusNone {
		return cleanRefused(c, lr.ID, "has no journal yet", all)
	}
	if err := cleanTarget(c.env.Home, s); err != nil {
		return c.fail("%s: %v; not cleaned", lr.ID, err)
	}
	gone, err := repoGone(s.Created.Repo)
	if err != nil {
		return c.fail("%s: %v; not cleaned", lr.ID, err)
	}
	if !gone && !dry {
		ctx, cancel := context.WithTimeout(context.Background(), cleanTimeout)
		defer cancel()
		unlock, err := gitws.LockRepo(ctx, daemon.LocksDir(c.env.Home), s.Created.Repo)
		if err != nil {
			return c.fail("%s: %v", lr.ID, err)
		}
		defer unlock()
		if v, err = lr.open(c.env.Home); err != nil {
			return c.fail("%v", err)
		}
		s = v.State
	}
	if why := notCleanable(c.env.Home, s); why != "" {
		return cleanRefused(c, lr.ID, why, all)
	}
	if gone {
		return cleanOrphan(c, s, force, dry)
	}
	return cleanRun(c, s, force, dry)
}

// cleanRefused says why run is not cleaned: --all skips it, naming a run
// refuses it.
func cleanRefused(c *cmd, run, why string, all bool) int {
	if all {
		c.out("skipped %s: it %s", run, why)
		return ExitOK
	}
	return c.refuse("%s %s; clean only takes what a run that has ended (completed or cancelled) or failed left behind", run, why)
}

// cleanTarget checks what the journal says clean would remove before
// anything is: the run's branch must be one jackstay makes (jackstay/…) and
// its worktree jackstay's own directory, <home>/worktrees/<run>, the rule
// the effects layer holds the worktree effect to. --force does not lift it.
func cleanTarget(home string, s engine.RunState) error {
	b := s.Created.Branch
	rest, ok := strings.CutPrefix(b, "jackstay/")
	switch {
	case !ok || rest == "" || strings.Contains(b, "..") || strings.ContainsAny(b, " ~^:?*[\\") || strings.HasSuffix(b, "/") || strings.HasSuffix(b, ".lock"):
		return fmt.Errorf("its branch %q is not one jackstay makes (jackstay/…)", b)
	case s.Run == "" || s.Run != filepath.Base(s.Run) || strings.HasPrefix(s.Run, "."):
		return fmt.Errorf("invalid run %q", s.Run)
	case !inWorktrees(home, s.Run, s.Worktree):
		return fmt.Errorf("its worktree %s is not jackstay's own directory for it (%s)", s.Worktree, filepath.Join(home, "worktrees", s.Run))
	}
	return nil
}

// repoGone reports whether the run's repository is gone: git says the
// directory is not a repository, or it does not exist. Any other failure
// (git missing, safe.directory, permissions) is an error, so the run is not
// cleaned as an orphan on the strength of it.
func repoGone(repo string) (bool, error) {
	_, err := gitws.RepoRoot(repo)
	switch {
	case err == nil:
		return false, nil
	case errors.Is(err, gitws.ErrNotRepo):
		return true, nil
	}
	if _, serr := os.Stat(repo); errors.Is(serr, fs.ErrNotExist) {
		return true, nil
	}
	return false, fmt.Errorf("cannot read its repository %s: %v", repo, err)
}

// notCleanable says why the run in state s cannot be cleaned, or "". A run
// that has ended, however it ended, whose attempt directories have a held
// child.lock is in use: a process it started may still change its worktree
// (a cancel that gave up a straggler ends the run with it still running).
func notCleanable(home string, s engine.RunState) string {
	switch {
	case s.Status == engine.StatusCompleted, s.Status == engine.StatusCancelled,
		s.Status == engine.StatusFailed && len(s.LiveAttempts()) == 0:
	case s.Status == engine.StatusNone:
		return "has no journal yet"
	default:
		return "is " + string(s.Status)
	}
	held, err := supervisor.HeldChildLocks(home, s.Run)
	if err != nil {
		return fmt.Sprintf("is %s, and cannot be checked for processes still running: %v", s.Status, err)
	}
	if len(held) > 0 {
		return fmt.Sprintf("is %s, but a process it started still holds %s (find it with: lsof %s)", s.Status, held[0], shellWord(held[0]))
	}
	return ""
}

// cleanRun cleans one run, or with dry says what it would do.
func cleanRun(c *cmd, s engine.RunState, force, dry bool) int {
	run, repo, wt, branch := s.Run, s.Created.Repo, s.Worktree, s.Created.Branch
	ctx, cancel := context.WithTimeout(context.Background(), cleanTimeout)
	defer cancel()
	plan, err := gitws.PlanClean(ctx, repo, wt, run, branch)
	if err != nil {
		return c.fail("%s: %v", run, err)
	}
	env, hasEnv := envFile(c.env.Home, run)
	if !plan.Worktree && len(plan.Refs) == 0 && (!plan.Branch || !plan.Merged && !force) {
		// The worktree is gone (an earlier clean's), but not env.json.
		switch {
		case hasEnv && dry:
			c.out("%s: would remove %s", run, env)
		case hasEnv:
			if err := removeEnv(c, run, env); err != nil {
				return c.fail("%s: %v", run, err)
			}
		}
		switch {
		case plan.Branch:
			c.out("%s: nothing %sto clean but the branch %s, which is not merged into %s's HEAD (--force deletes it)", run, ifStr(hasEnv, "else "), branch, repo)
		case !hasEnv:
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
		if hasEnv {
			c.out("%s: would remove %s", run, env)
		}
		cleanBranchLine(c, run, repo, branch, plan, force, verb)
		return ExitOK
	}
	err = gitws.RemoveWorktree(ctx, repo, wt, run, true, branch, force)
	if errors.Is(err, gitws.ErrDiverged) && force && inWorktrees(c.env.Home, run, wt) {
		// The registration was rewritten, so git cannot remove the
		// worktree. --force removes the directory (it is jackstay's own,
		// <home>/worktrees/<run>; links in it are removed, not followed)
		// and the run's registration (its admin dir: named after the run,
		// with HEAD on the run's branch), never the directory the
		// registration now names;
		// then the clean goes on.
		if rerr := os.RemoveAll(wt); rerr != nil {
			return c.fail("%s: removing %s: %v", run, wt, rerr)
		}
		if _, ferr := gitws.ForgetRegistrations(ctx, repo, run, branch); ferr != nil {
			return c.fail("%s: %v", run, ferr)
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
	if hasEnv {
		if err := removeEnv(c, run, env); err != nil {
			return c.fail("%s: %v", run, err)
		}
	}
	cleanBranchLine(c, run, repo, branch, plan, force, verb)
	return ExitOK
}

// ifStr returns s if b, else "".
func ifStr(b bool, s string) string {
	if b {
		return s
	}
	return ""
}

// envFile returns the path of run's env.json and whether it is there. Only
// a failed run has one by the time it can be cleaned: a sealed run's is
// removed by the daemon.
func envFile(home, run string) (string, bool) {
	p := filepath.Join(home, "runs", run, daemon.EnvFile)
	_, err := os.Lstat(p)
	return p, err == nil
}

// removeEnv removes run's env.json, p, durably (its directory fsynced), and
// says so.
func removeEnv(c *cmd, run, p string) error {
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := journal.SyncDir(filepath.Dir(p)); err != nil {
		return err
	}
	c.out("%s: removed %s", run, p)
	return nil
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
	if !force {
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
	if env, ok := envFile(c.env.Home, s.Run); ok {
		if err := removeEnv(c, s.Run, env); err != nil {
			return c.fail("%s: %v", s.Run, err)
		}
	}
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
