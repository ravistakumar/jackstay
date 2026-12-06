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
	fi, err := os.Lstat(t.Workdir)
	if err != nil {
		return fmt.Errorf("runner: %s: %w", c.runner, err)
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("runner: %s: the worktree %s is a link or not a directory", c.runner, t.Workdir)
	}
	real, err := filepath.EvalSymlinks(t.Workdir)
	if err != nil {
		return fmt.Errorf("runner: %s: %w", c.runner, err)
	}
	ownGit := filepath.Join(t.Workdir, ".git")
	if gi, err := os.Lstat(ownGit); err != nil || !gi.Mode().IsRegular() {
		return fmt.Errorf("runner: %s: the worktree's .git is not a linked worktree's gitfile (a regular file), so jackstay does not start %s there: what is in its place is not checked for %s", c.runner, c.agent, c.label)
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
			refused = fmt.Errorf("runner: %s: the worktree has more than %d entries, too many to check for %s before each launch", c.runner, preflightMaxEntries, c.label)
			return errStopWalk
		}
		if c.has(name) {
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
// front matter grants tools).
var claudeWorktree = worktreeCheck{runner: RunnerClaude, agent: "Claude", names: []string{".claude"}, label: ".claude",
	reads: "settings, hooks, commands, skills or agents"}

// Preflight refuses a worktree with anything named .claude anywhere in it,
// in any letter case, or a link that could lead to one, by the shared
// worktree check (worktreeCheck.preflight). Nothing under .claude is
// allowed: any of what Claude reads there could change what an invocation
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
