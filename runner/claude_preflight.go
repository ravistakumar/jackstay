package runner

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Preflighter is a Runner that checks an attempt's worktree before its
// Launch, which is pure and reads nothing. The supervisor calls Preflight
// first, and an error means the attempt cannot start.
type Preflighter interface {
	// Preflight reports why t's worktree cannot be handed to the agent.
	Preflight(t Turn) error
}

// claudeProjectSettings are the settings files Claude loads from its working
// directory under --setting-sources project.
var claudeProjectSettings = []string{"settings.json", "settings.local.json"}

// Preflight refuses a worktree whose .claude holds settings files, or whose
// .claude is a link. Claude would load those settings along with the ones
// jackstay gives it, and they could add hooks, permission rules or
// sandbox exceptions that undo the stage's policy. The agent's sandbox and
// permission rules keep it from writing them; this catches ones that came
// with the repository or were written by a turn without a sandbox.
func (c *Claude) Preflight(t Turn) error {
	dir := filepath.Join(t.Workdir, ".claude")
	fi, err := os.Lstat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("runner: claude: %w", err)
	case fi.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("runner: claude: the worktree's .claude is a link; Claude would load settings through it, so jackstay does not start it there")
	}
	for _, name := range claudeProjectSettings {
		_, err := os.Lstat(filepath.Join(dir, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("runner: claude: %w", err)
		}
		return fmt.Errorf("runner: claude: the worktree has .claude/%s, which Claude would load on top of the stage's sandbox and permissions; remove it from the repository (or the branch) to run Claude stages", name)
	}
	return nil
}
