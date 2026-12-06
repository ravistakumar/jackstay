package gitws

import (
	"context"

	"fmt"
	"strings"
)

// GateCheck describes the check that binds an approval to what the gate
// showed.
type GateCheck struct {
	// Repo is the user's repository, which registered Worktree.
	Repo string
	// Worktree is the run's worktree, an absolute path.
	Worktree string
	// Branch is the run branch, without refs/heads/.
	Branch string
	// Head is the commit the gate showed (the head of its base..head diff).
	Head string
	// TempDir is where the private GIT_DIR is made (see CommitSpec).
	TempDir string
}

// CheckGate checks, after a person approved a gate that showed g.Head, that
// the run is still exactly what they saw: the worktree is bound to g.Repo as
// Commit binds it, the agent's HEAD names g.Branch, refs/heads/<g.Branch>
// points at g.Head, and the worktree holds nothing that is not in g.Head
// (staged with `add -A` into a private index, as the next harness commit
// would stage it; ignored files do not count). Otherwise it returns
// ErrDiverged: a commit made behind the harness's back, or a change left in
// the worktree, would else ride into the next stage and its commit without
// approval. It returns the branch tip. Nothing is changed but objects for
// what was staged; the agent's index is not touched.
func CheckGate(ctx context.Context, g GateCheck) (tip string, err error) {
	if g.Head == "" || strings.HasPrefix(g.Head, "-") {
		return "", fmt.Errorf("gitws: gate check: invalid head %q", g.Head)
	}
	b, err := bindWorktree(ctx, g.Repo, g.Worktree)
	if err != nil {
		return "", err
	}
	if err := b.requireOnBranch(g.Branch); err != nil {
		return "", err
	}
	p, err := b.openPrivate(g.TempDir, g.Branch)
	if err != nil {
		return "", err
	}
	defer p.close()
	tip, err = p.tip(ctx, g.Branch)
	if err != nil {
		return "", err
	}
	out, err := p.run(ctx, "rev-parse", "--verify", g.Head+"^{commit}")
	if err != nil {
		return "", err
	}
	if head := oneLine(out); tip != head {
		return "", fmt.Errorf("%w: the run branch %s moved from %s, the head the gate showed, to %s",
			ErrDiverged, g.Branch, head, tip)
	}
	tree, err := p.stage(ctx, tip)
	if err != nil {
		return "", err
	}
	tipTree, err := p.treeOf(ctx, tip)
	if err != nil {
		return "", err
	}
	if tree != tipTree {
		return "", fmt.Errorf("%w: the worktree %s has changes that are not in %s, the head the gate showed",
			ErrDiverged, g.Worktree, tip)
	}
	return tip, nil
}
