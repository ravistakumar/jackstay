package runner

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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

// Preflight refuses a worktree that has anything named .claude at its top,
// in any letter case (the file system may not tell them apart), whether a
// directory, a file or a link; a link at its top that leads to such a name;
// and a worktree that is itself a link. Nothing under .claude is allowed:
// Claude reads project settings, hooks, commands, skills and agents (whose
// front matter grants tools) from there, any of which could change what an
// invocation may do, and jackstay cannot vet them. Launch already loads no
// project setting source; this is the boundary that does not depend on how
// Claude reads them.
func (c *Claude) Preflight(t Turn) error {
	fi, err := os.Lstat(t.Workdir)
	if err != nil {
		return fmt.Errorf("runner: claude: %w", err)
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("runner: claude: the worktree %s is a link or not a directory", t.Workdir)
	}
	entries, err := os.ReadDir(t.Workdir)
	if err != nil {
		return fmt.Errorf("runner: claude: %w", err)
	}
	for _, e := range entries {
		name := e.Name()
		if isDotClaude(name) {
			return fmt.Errorf("runner: claude: the worktree has %s; Claude would read settings, hooks, commands, skills or agents from it, so jackstay does not start Claude there: remove %s from the branch (and the repository), or move what it holds elsewhere", name, name)
		}
		if e.Type()&fs.ModeSymlink == 0 {
			continue
		}
		target, err := os.Readlink(filepath.Join(t.Workdir, name))
		if err != nil {
			return fmt.Errorf("runner: claude: %w", err)
		}
		for _, part := range strings.Split(filepath.ToSlash(target), "/") {
			if isDotClaude(part) {
				return fmt.Errorf("runner: claude: the worktree's link %s leads to %s; remove it from the branch", name, target)
			}
		}
	}
	return nil
}

// isDotClaude reports whether name is .claude in any letter case.
func isDotClaude(name string) bool { return strings.EqualFold(name, ".claude") }
