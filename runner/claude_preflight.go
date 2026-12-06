package runner

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Preflighter is a Runner that checks an attempt's worktree before its
// Launch, which is pure and reads nothing. The supervisor calls Preflight
// before every launch (a first attempt, a resume, a nudge, a later visit),
// and an error means the attempt cannot start.
type Preflighter interface {
	// Preflight reports why t's worktree cannot be handed to the agent.
	Preflight(t Turn) error
}

// preflightMaxEntries bounds Preflight's walk: a worktree with more
// entries (outside .git) is refused rather than handed over unchecked. A
// var so tests can lower it.
var preflightMaxEntries = 1_000_000

// errStopWalk ends the walk once something is refused.
var errStopWalk = errors.New("stop")

// Preflight refuses a worktree that has anything named .claude anywhere in
// it, in any letter case (the file system may not tell them apart),
// whether a directory, a file or a link; a link anywhere in it whose
// target, as written or joined to the link's directory, has a .claude
// component; a link the kernel cannot resolve (dangling, a loop, no
// permission) or that resolves outside the worktree's real path, since
// what it leads to is not walked; a link that resolves to or into the
// worktree's own .git (compared without letter case), which the walk
// skips; a worktree that is itself a link; and a worktree whose own .git
// is not a regular file. jackstay's worktrees are linked worktrees, whose
// .git is a gitfile; a directory or link there (one the agent put in its
// place) could hold anything, unwalked. It walks the tree without
// following links (Lstat semantics), skips only the worktree's own .git (a
// nested .git is walked like any directory), and refuses a tree of more
// than preflightMaxEntries entries. Every other link resolves to a path
// the walk visits. Nothing under .claude is
// allowed: Claude reads project settings, hooks, commands, skills and
// agents (whose front matter grants tools) from there, any of which could
// change what an invocation may do, and jackstay cannot vet them. Launch
// already loads no project setting source; this is the boundary that does
// not depend on how, or from which directories, Claude reads them.
func (c *Claude) Preflight(t Turn) error {
	fi, err := os.Lstat(t.Workdir)
	if err != nil {
		return fmt.Errorf("runner: claude: %w", err)
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("runner: claude: the worktree %s is a link or not a directory", t.Workdir)
	}
	real, err := filepath.EvalSymlinks(t.Workdir)
	if err != nil {
		return fmt.Errorf("runner: claude: %w", err)
	}
	ownGit := filepath.Join(t.Workdir, ".git")
	if gi, err := os.Lstat(ownGit); err != nil || !gi.Mode().IsRegular() {
		return fmt.Errorf("runner: claude: the worktree's .git is not a linked worktree's gitfile (a regular file), so jackstay does not start Claude there: what is in its place is not checked for .claude")
	}
	realGit := filepath.Join(real, ".git")
	var refused error
	n := 0
	err = filepath.WalkDir(t.Workdir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == t.Workdir {
			return nil
		}
		rel, _ := filepath.Rel(t.Workdir, path)
		name := d.Name()
		if path == ownGit {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if n++; n > preflightMaxEntries {
			refused = fmt.Errorf("runner: claude: the worktree has more than %d entries, too many to check for .claude before each launch", preflightMaxEntries)
			return errStopWalk
		}
		if isDotClaude(name) {
			refused = fmt.Errorf("runner: claude: the worktree has %s; Claude would read settings, hooks, commands, skills or agents from it, so jackstay does not start Claude there: remove it from the branch (and the repository), or move what it holds elsewhere", rel)
			return errStopWalk
		}
		if d.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		target, err := os.Readlink(path)
		if err != nil {
			return err
		}
		joined := target
		if !filepath.IsAbs(target) {
			joined = filepath.Join(filepath.Dir(path), target)
		}
		if hasDotClaude(target) || hasDotClaude(joined) {
			refused = fmt.Errorf("runner: claude: the worktree's link %s leads to %s; remove it from the branch", rel, target)
			return errStopWalk
		}
		resolved, rerr := filepath.EvalSymlinks(path)
		if rerr != nil {
			refused = fmt.Errorf("runner: claude: the worktree's link %s (to %s) cannot be resolved, so jackstay cannot check where it leads for .claude: %v; remove it from the branch", rel, target, rerr)
			return errStopWalk
		}
		if withinFold(resolved, realGit) {
			refused = fmt.Errorf("runner: claude: the worktree's link %s leads into the worktree's .git, to %s; remove it from the branch", rel, target)
			return errStopWalk
		}
		if !within(resolved, real) {
			refused = fmt.Errorf("runner: claude: the worktree's link %s leads outside the worktree, to %s, where jackstay cannot check for .claude; remove it from the branch", rel, target)
			return errStopWalk
		}
		return nil
	})
	if refused != nil {
		return refused
	}
	if err != nil {
		return fmt.Errorf("runner: claude: checking the worktree: %w", err)
	}
	return nil
}

// hasDotClaude reports whether a component of path is .claude in any
// letter case.
func hasDotClaude(path string) bool {
	return slices.ContainsFunc(strings.Split(filepath.ToSlash(path), "/"), isDotClaude)
}

// isDotClaude reports whether name is .claude in any letter case.
func isDotClaude(name string) bool { return strings.EqualFold(name, ".claude") }

// withinFold is within without letter case, for a file system (macOS's)
// that may not tell .git and .GIT apart.
func withinFold(path, dir string) bool {
	return within(strings.ToLower(path), strings.ToLower(dir))
}
