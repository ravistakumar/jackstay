package gitws

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// I1: users commonly pick a work identity with includeIf "gitdir:" in their
// global config. Harness commits must carry the identity plain git in that
// repository would use, though harness git runs under a private GIT_DIR that
// no such pattern names.
func TestCommitIdentityFollowsIncludeIfGitdir(t *testing.T) {
	cfg := isolatedEnv(t)
	r := newRun(t)
	repo, err := filepath.EvalSymlinks(r.repo)
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(t.TempDir(), "work.gitconfig")
	if err := os.WriteFile(work, []byte("[user]\n\tname = Work Person\n\temail = work@corp.example\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(cfg, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("[includeIf \"gitdir:" + repo + "/\"]\n\tpath = " + work + "\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	// The fixture works: plain git in the worktree uses the work identity.
	if got := gitT(t, r.wt.Path, "var", "GIT_AUTHOR_IDENT"); !strings.HasPrefix(got, "Work Person <work@corp.example>") {
		t.Fatalf("fixture: plain git's author is %q", got)
	}

	writeFile(t, r.wt.Path, "f.txt", "x\n")
	sha, _, _, err := Commit(t.Context(), r.spec("implement.1.commit"))
	if err != nil {
		t.Fatal(err)
	}
	got := gitT(t, r.repo, "log", "-1", "--format=%an <%ae>|%cn <%ce>", sha)
	if want := "Work Person <work@corp.example>|jackstay <work@corp.example>"; got != want {
		t.Errorf("Commit identity = %q, want %q", got, want)
	}

	writeFile(t, r.wt.Path, "g.txt", "y\n")
	snap, err := SnapshotFailed(t.Context(), testTmp(t), r.repo, r.wt.Path, r.wt.Branch, "run_01", "implement.1.a1")
	if err != nil {
		t.Fatal(err)
	}
	got = gitT(t, r.repo, "log", "-1", "--format=%an <%ae>|%cn <%ce>", snap)
	if want := "Work Person <work@corp.example>|jackstay <work@corp.example>"; got != want {
		t.Errorf("SnapshotFailed identity = %q, want %q", got, want)
	}
}

// m1: with core.splitIndex on, git writes an index that refers to a
// sharedindex file beside it. The index the harness hands the agent must not
// refer to one left in the private GIT_DIR, which is deleted.
func TestSplitIndexLeavesTheAgentIndexUsable(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	gitT(t, r.repo, "config", "core.splitIndex", "true")
	writeFile(t, r.wt.Path, "f.txt", "x\n")
	if _, _, _, err := Commit(t.Context(), r.spec("implement.1.commit")); err != nil {
		t.Fatal(err)
	}
	if st := gitT(t, r.wt.Path, "status", "--porcelain"); st != "" {
		t.Errorf("status after Commit:\n%s", st)
	}
	writeFile(t, r.wt.Path, "g.txt", "y\n")
	if err := ResetHard(t.Context(), testTmp(t), r.repo, r.wt.Path, r.wt.Branch, r.base); err != nil {
		t.Fatal(err)
	}
	if st := gitT(t, r.wt.Path, "status", "--porcelain"); st != "" {
		t.Errorf("status after ResetHard:\n%s", st)
	}
}

// A FIFO in place of a file git reads in a sibling run's admin dir makes git
// commands that read every registration (worktree list, add, remove, branch
// -D) wait forever. One agent must not stall every run in the repository:
// the harness reads registrations itself without blocking, runs the commands
// that do not read them, and fails fast, naming the file, before the ones
// that do.
func TestSiblingFifoDoesNotStallOtherRuns(t *testing.T) {
	for _, name := range []string{"HEAD", "gitdir", "locked", "refs/worktree/x", "rebase-merge/head-name"} {
		t.Run(name, func(t *testing.T) {
			testEnv(t)
			r := newRun(t)
			sib := Worktree{Path: filepath.Join(t.TempDir(), "run_02"), Branch: "jackstay/sibling-cd34", Base: r.base}
			if _, _, err := EnsureWorktree(t.Context(), r.repo, sib); err != nil {
				t.Fatal(err)
			}
			sibAdmin := gitT(t, sib.Path, "rev-parse", "--path-format=absolute", "--git-dir")
			fifo := filepath.Join(sibAdmin, name)
			if err := os.Remove(fifo); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(fifo), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(fifo, 0o644); err != nil {
				t.Skip("mkfifo:", err)
			}

			// Each operation gets 20 s; git blocked on the FIFO would use it
			// all and fail with the context's error. The bound only has to
			// tell "stalled" from "slow": on a loaded machine (CI, or a
			// laptop running several test suites) these git calls have taken
			// more than 5 s.
			bounded := func(what string, op func(ctx context.Context) error) error {
				t.Helper()
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				err := op(ctx)
				if ctx.Err() != nil {
					t.Errorf("%s stalled until its deadline: %v", what, err)
				}
				return err
			}
			if err := bounded("EnsureWorktree", func(ctx context.Context) error {
				_, reconciled, err := EnsureWorktree(ctx, r.repo, r.wt)
				if err == nil && !reconciled {
					err = errors.New("not reconciled")
				}
				return err
			}); err != nil {
				t.Errorf("EnsureWorktree of an existing run: %v", err)
			}
			writeFile(t, r.wt.Path, "f.txt", "x\n")
			if err := bounded("Commit", func(ctx context.Context) error {
				_, _, _, err := Commit(ctx, r.spec("implement.1.commit"))
				return err
			}); err != nil {
				t.Errorf("Commit: %v", err)
			}
			if err := bounded("SnapshotFailed", func(ctx context.Context) error {
				_, err := SnapshotFailed(ctx, testTmp(t), r.repo, r.wt.Path, r.wt.Branch, "run_01", "implement.1.a1")
				return err
			}); err != nil {
				t.Errorf("SnapshotFailed: %v", err)
			}
			if err := bounded("ResetHard", func(ctx context.Context) error {
				return ResetHard(ctx, testTmp(t), r.repo, r.wt.Path, r.wt.Branch, r.base)
			}); err != nil {
				t.Errorf("ResetHard: %v", err)
			}
			// Commands git would block in are refused at once, and say why.
			fresh := Worktree{Path: filepath.Join(t.TempDir(), "run_03"), Branch: "jackstay/fresh-ef56", Base: r.base}
			if err := bounded("EnsureWorktree of a new run", func(ctx context.Context) error {
				_, _, err := EnsureWorktree(ctx, r.repo, fresh)
				return err
			}); err == nil || !strings.Contains(err.Error(), fifo) {
				t.Errorf("EnsureWorktree of a new run: err = %v, want one naming %s", err, fifo)
			}
			if err := bounded("RemoveWorktree", func(ctx context.Context) error {
				return RemoveWorktree(ctx, r.repo, r.wt.Path, "run_01", true, r.wt.Branch, true)
			}); err == nil || !strings.Contains(err.Error(), fifo) {
				t.Errorf("RemoveWorktree: err = %v, want one naming %s", err, fifo)
			}
		})
	}
}

// A FIFO planted after requireQuietRegistrations looked (by a process still
// running) stalls a git command that reads every worktree only until
// listAllTimeout, not for as long as the caller's context allows.
func TestListAllTimeoutBoundsAFifoPlantedLate(t *testing.T) {
	// Serial: listAllTimeout and afterQuietCheck are package state.
	r := newRun(t)
	sib := Worktree{Path: filepath.Join(t.TempDir(), "run_02"), Branch: "jackstay/sibling-cd34", Base: r.base}
	if _, _, err := EnsureWorktree(t.Context(), r.repo, sib); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(gitT(t, sib.Path, "rev-parse", "--path-format=absolute", "--git-dir"), "rebase-merge", "head-name")
	if err := os.MkdirAll(filepath.Dir(fifo), 0o755); err != nil {
		t.Fatal(err)
	}
	old := listAllTimeout
	listAllTimeout = time.Second
	checks := 0
	afterQuietCheck = func() {
		// The second check is the one before branch -D (the first is
		// before worktree remove).
		if checks++; checks != 2 {
			return
		}
		if err := syscall.Mkfifo(fifo, 0o644); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { listAllTimeout, afterQuietCheck = old, nil })
	begin := time.Now()
	err := RemoveWorktree(t.Context(), r.repo, r.wt.Path, "run_01", true, r.wt.Branch, true)
	if err == nil {
		t.Skip("this git does not read rebase-merge/head-name on branch -D")
	}
	if d := time.Since(begin); d > 15*time.Second {
		t.Fatalf("RemoveWorktree took %v with a 1s bound", d)
	}
	if !strings.Contains(err.Error(), "branch") {
		t.Fatalf("err = %v, want the branch -D that blocked", err)
	}
}
