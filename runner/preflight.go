package runner

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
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

// worktreeCheck is what a runner's Preflight refuses in a worktree: the
// names its agent loads configuration from.
type worktreeCheck struct {
	// runner is the runner's name, for the errors' prefix.
	runner string
	// agent is the agent as a person would name it, such as "Claude".
	agent string
	// names are the entry names refused anywhere in the worktree, in any
	// letter case, such as ".claude".
	names []string
	// label names them in a sentence: ".claude", or ".codex or .agents".
	label string
	// reads is what the agent would read from them.
	reads string
	// own, if set, is "<name>/<dir>": a directory the agent makes for
	// itself at the worktree's top inside one of names, such as Claude
	// Code's .claude/.cc-writes. A top <name> that is a directory holding
	// nothing but <dir>, itself a directory, is not refused; what <dir>
	// holds is walked like the rest of the worktree.
	own string
}

// ownOnly reports whether the entry rel (slash-separated, relative to root)
// is c.own's top directory and holds nothing but c.own's inner directory,
// both directories and not links, by their exact names.
func (c worktreeCheck) ownOnly(root, rel string, d fs.DirEntry) bool {
	top, inner, ok := strings.Cut(c.own, "/")
	if !ok || rel != top || !d.IsDir() {
		return false
	}
	entries, err := os.ReadDir(filepath.Join(root, top))
	return err == nil && len(entries) == 1 && entries[0].Name() == inner && entries[0].IsDir()
}

// ownChild reports whether rel (slash-separated, relative to the
// worktree) is a direct child of c.own's top directory, which the walk
// reaches only once ownOnly has allowed that top directory, and if so
// whether it is c.own's inner directory: a directory, not a link, by its
// exact name. The walk refuses every other child itself, so the boundary
// does not rest on ownOnly's one look at the top directory.
func (c worktreeCheck) ownChild(rel string, d fs.DirEntry) (child, ok bool) {
	top, inner, found := strings.Cut(c.own, "/")
	if !found {
		return false, false
	}
	dir, name := path.Split(rel)
	if dir != top+"/" {
		return false, false
	}
	return true, name == inner && d.IsDir()
}

// has reports whether name is one of c's names in any letter case (the
// file system may not tell the cases apart).
func (c worktreeCheck) has(name string) bool {
	return slices.ContainsFunc(c.names, func(n string) bool { return strings.EqualFold(name, n) })
}

// hasComponent reports whether a component of path is one of c's names.
func (c worktreeCheck) hasComponent(path string) bool {
	return slices.ContainsFunc(strings.Split(filepath.ToSlash(path), "/"), c.has)
}

// preflight is the worktree check every runner's Preflight shares. It
// refuses a worktree that has anything with one of c's names anywhere in
// it, in any letter case, whether a directory, a file or a link; a link
// anywhere in it whose target, as written or joined to the link's
// directory, has such a component; a link the kernel cannot resolve
// (dangling, a loop, no permission) or that resolves outside the
// worktree's real path, since what it leads to is not walked; a link that
// resolves to or into the worktree's own .git (compared without letter
// case), which the walk skips; a worktree that is itself a link; and a
// worktree whose own .git is not a regular file. jackstay's worktrees are
// linked worktrees, whose .git is a gitfile; a directory or link there
// (one the agent put in its place) could hold anything, unwalked. It walks
// the tree without following links (Lstat semantics), skips only the
// worktree's own .git (a nested .git is walked like any directory), and
// refuses a tree of more than preflightMaxEntries entries. Every other
// link resolves to a path the walk visits.
func (c worktreeCheck) preflight(t Turn) error {
	return c.check(t.Workdir, false, nil)
}

// check is preflight on the tree at root. For a checkout (doctor's dry
// run) root's own .git may be a directory, which is skipped like the
// gitfile; and keep, if not nil, chooses the entries walked by their path
// relative to root: one it leaves out is skipped with all it holds.
func (c worktreeCheck) check(root string, checkout bool, keep func(rel string) bool) error {
	fi, err := os.Lstat(root)
	if err != nil {
		return fmt.Errorf("runner: %s: %w", c.runner, err)
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("runner: %s: the worktree %s is a link or not a directory", c.runner, root)
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("runner: %s: %w", c.runner, err)
	}
	ownGit := filepath.Join(root, ".git")
	if gi, err := os.Lstat(ownGit); !checkout && (err != nil || !gi.Mode().IsRegular()) {
		return fmt.Errorf("runner: %s: the worktree's .git is not a linked worktree's gitfile (a regular file), so jackstay does not start %s there: what is in its place is not checked for %s", c.runner, c.agent, c.label)
	}
	realGit := filepath.Join(real, ".git")
	var refused error
	n := 0
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		name := d.Name()
		if path == ownGit || keep != nil && !keep(filepath.ToSlash(rel)) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if n++; n > preflightMaxEntries {
			refused = fmt.Errorf("runner: %s: the worktree has more than %d entries, too many to check for %s before each launch", c.runner, preflightMaxEntries, c.label)
			return errStopWalk
		}
		if child, ok := c.ownChild(filepath.ToSlash(rel), d); child && !ok {
			refused = fmt.Errorf("runner: %s: the worktree has %s beside %s, which alone is allowed there; %s would read %s from it, so jackstay does not start %s there: remove it", c.runner, rel, c.own, c.agent, c.reads, c.agent)
			return errStopWalk
		}
		if c.has(name) && !c.ownOnly(root, filepath.ToSlash(rel), d) {
			refused = fmt.Errorf("runner: %s: the worktree has %s; %s would read %s from it, so jackstay does not start %s there: remove it from the branch (and the repository), or move what it holds elsewhere", c.runner, rel, c.agent, c.reads, c.agent)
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
		if c.hasComponent(target) || c.hasComponent(joined) {
			refused = fmt.Errorf("runner: %s: the worktree's link %s leads to %s; remove it from the branch", c.runner, rel, target)
			return errStopWalk
		}
		resolved, rerr := filepath.EvalSymlinks(path)
		if rerr != nil {
			refused = fmt.Errorf("runner: %s: the worktree's link %s (to %s) cannot be resolved, so jackstay cannot check where it leads for %s: %v; remove it from the branch", c.runner, rel, target, c.label, rerr)
			return errStopWalk
		}
		if withinFold(resolved, realGit) {
			refused = fmt.Errorf("runner: %s: the worktree's link %s leads into the worktree's .git, to %s; remove it from the branch", c.runner, rel, target)
			return errStopWalk
		}
		if !within(resolved, real) {
			refused = fmt.Errorf("runner: %s: the worktree's link %s leads outside the worktree, to %s, where jackstay cannot check for %s; remove it from the branch", c.runner, rel, target, c.label)
			return errStopWalk
		}
		return nil
	})
	if refused != nil {
		return refused
	}
	if err != nil {
		return fmt.Errorf("runner: %s: checking the worktree: %w", c.runner, err)
	}
	return nil
}

// claudeWorktree is what Claude's Preflight refuses: .claude, from which
// Claude reads project settings, hooks, commands, skills and agents (whose
// front matter grants tools). Not a top .claude that holds only
// ClaudeOwnDir: Claude Code makes that itself.
var claudeWorktree = worktreeCheck{runner: RunnerClaude, agent: "Claude", names: []string{".claude"}, label: ".claude",
	reads: "settings, hooks, commands, skills or agents", own: ClaudeOwnDir}

// ClaudeOwnDir is the directory, relative to its working directory, in
// which Claude Code stages its own atomic file writes. Claude makes it
// during a turn (seen with Claude Code 2.1.326 after an edit), so a resumed
// turn finds it; it holds no configuration. Preflight allows a top .claude
// that holds only it, and harness commits leave it out.
const ClaudeOwnDir = ".claude/.cc-writes"

// Preflight refuses a worktree with anything named .claude anywhere in it,
// in any letter case, or a link that could lead to one, by the shared
// worktree check (worktreeCheck.preflight). Nothing under .claude is
// allowed but Claude Code's own ClaudeOwnDir, alone in a top .claude: any of what Claude reads there could change what an invocation
// may do, and jackstay cannot vet it. Launch already loads no project
// setting source; this is the boundary that does not depend on how, or
// from which directories, Claude reads them.
func (c *Claude) Preflight(t Turn) error { return claudeWorktree.preflight(t) }

// withinFold is within without letter case, for a file system (macOS's)
// that may not tell .git and .GIT apart.
func withinFold(path, dir string) bool {
	return within(strings.ToLower(path), strings.ToLower(dir))
}

// codexWorktree is what Codex's Preflight refuses: .codex, from which
// Codex reads project configuration (for a trusted project), hooks, rules,
// agents and skills, and .agents, from which it reads skills and plugin
// marketplaces.
var codexWorktree = worktreeCheck{runner: RunnerCodex, agent: "Codex", names: codexWorktreeConfig, label: ".codex or .agents",
	reads: "configuration, hooks, rules, skills or plugins"}

// Preflight refuses a worktree with anything named .codex or .agents
// anywhere in it, in any letter case, or a link that could lead to one, by
// the shared worktree check (worktreeCheck.preflight). Launch already
// turns off what Codex loads from them (--ignore-user-config,
// --ignore-rules, hooks, plugins and skills disabled) and keeps both
// read-only in the sandbox; this is the boundary that does not depend on
// those flags. AGENTS.md and AGENTS.override.md are instructions the
// repository gives the agent, like the prompt, and are allowed.
func (c *Codex) Preflight(t Turn) error { return codexWorktree.preflight(t) }

// worktreeChecks are the runners whose Preflight checks the worktree.
var worktreeChecks = map[string]worktreeCheck{RunnerClaude: claudeWorktree, RunnerCodex: codexWorktree}

// CheckTree runs runner's worktree check (the one its Preflight runs
// before every launch) on a checkout at root, as a dry run: `jackstay
// doctor` uses it on the repository a run would start from. root's own
// .git, a directory or a file, is skipped, and keep, if not nil, chooses
// the entries checked by their slash-separated path relative to root (an
// entry it leaves out is skipped with everything under it): doctor keeps
// what is committed, which is what a run's worktree holds. A runner that
// checks no worktree (the fake one) passes.
func CheckTree(runner, root string, keep func(rel string) bool) error {
	c, ok := worktreeChecks[runner]
	if !ok {
		return nil
	}
	return c.check(root, true, keep)
}
