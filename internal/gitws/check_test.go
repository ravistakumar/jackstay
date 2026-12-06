package gitws

import (
	"errors"
	"strings"
	"testing"
)

// CheckGate passes while the run branch is at the approved head and the
// worktree holds nothing more, ignored files aside.
func TestCheckGateClean(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	writeFile(t, r.wt.Path, ".gitignore", "build/\n")
	gitT(t, r.wt.Path, "add", "-A")
	gitT(t, r.wt.Path, "commit", "-q", "-m", "ignore build")
	head := gitT(t, r.wt.Path, "rev-parse", "HEAD")
	writeFile(t, r.wt.Path, "build/out", "x\n")
	tip, err := CheckGate(t.Context(), GateCheck{Repo: r.repo, Worktree: r.wt.Path, Branch: r.wt.Branch, Head: head, TempDir: r.tmp})
	if err != nil || tip != head {
		t.Fatalf("CheckGate = %q, %v; want %s", tip, err, head)
	}
}

// Claude Code's own staging directory, untracked in the worktree, is not
// a change: the next harness commit leaves it out, so the gate check must
// too, or every Claude stage would look diverged at its gate.
func TestCheckGateIgnoresClaudeOwnDir(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	head := gitT(t, r.wt.Path, "rev-parse", "HEAD")
	writeFile(t, r.wt.Path, claudeOwnDir+"/tmp-1", "staged\n")
	tip, err := CheckGate(t.Context(), GateCheck{Repo: r.repo, Worktree: r.wt.Path, Branch: r.wt.Branch, Head: head, TempDir: r.tmp})
	if err != nil || tip != head {
		t.Fatalf("CheckGate = %q, %v; want %s", tip, err, head)
	}
	// Anything else under .claude is still a change.
	writeFile(t, r.wt.Path, ".claude/settings.json", "{}\n")
	if _, err := CheckGate(t.Context(), GateCheck{Repo: r.repo, Worktree: r.wt.Path, Branch: r.wt.Branch, Head: head, TempDir: r.tmp}); !errors.Is(err, ErrDiverged) {
		t.Fatalf("err = %v, want ErrDiverged", err)
	}
}

// A commit made on the run branch after the gate opened, by anyone but the
// harness, is ErrDiverged: the approval named another head.
func TestCheckGateBranchMoved(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	writeFile(t, r.wt.Path, "sneaky.txt", "x\n")
	gitT(t, r.wt.Path, "add", "-A")
	gitT(t, r.wt.Path, "commit", "-q", "-m", "behind the harness's back")
	_, err := CheckGate(t.Context(), GateCheck{Repo: r.repo, Worktree: r.wt.Path, Branch: r.wt.Branch, Head: r.base, TempDir: r.tmp})
	if !errors.Is(err, ErrDiverged) || !strings.Contains(err.Error(), "moved") {
		t.Fatalf("err = %v, want ErrDiverged (moved)", err)
	}
}

// Changes left in the worktree after the gate opened would be committed by
// the next stage without approval: ErrDiverged too.
func TestCheckGateWorktreeChanged(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	writeFile(t, r.wt.Path, "late.txt", "x\n")
	_, err := CheckGate(t.Context(), GateCheck{Repo: r.repo, Worktree: r.wt.Path, Branch: r.wt.Branch, Head: r.base, TempDir: r.tmp})
	if !errors.Is(err, ErrDiverged) || !strings.Contains(err.Error(), "changes") {
		t.Fatalf("err = %v, want ErrDiverged (changes)", err)
	}
	if st := gitT(t, r.wt.Path, "status", "--porcelain"); !strings.Contains(st, "late.txt") {
		t.Fatalf("the check changed the worktree: %q", st)
	}
}

// The agent's HEAD on another branch is ErrDiverged, as for a commit.
func TestCheckGateOtherBranch(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	gitT(t, r.wt.Path, "checkout", "-q", "-b", "elsewhere")
	_, err := CheckGate(t.Context(), GateCheck{Repo: r.repo, Worktree: r.wt.Path, Branch: r.wt.Branch, Head: r.base, TempDir: r.tmp})
	if !errors.Is(err, ErrDiverged) {
		t.Fatalf("err = %v, want ErrDiverged", err)
	}
}
