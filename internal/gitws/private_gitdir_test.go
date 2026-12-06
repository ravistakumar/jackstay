package gitws

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// adminOf is the administrative directory git made for the run's worktree.
// The agent can write anything in it.
func adminOf(t *testing.T, r run) string {
	t.Helper()
	return gitT(t, r.wt.Path, "rev-parse", "--path-format=absolute", "--git-dir")
}

// userRepoFingerprint is every byte of the user's repository, .git included,
// except what harness git is allowed to change there: objects, the run
// branch's ref and reflog, the run's snapshot refs, and the worktree
// administrative directories (the agent's to write; the tests check them on
// their own).
func userRepoFingerprint(t *testing.T, r run) map[string]string {
	t.Helper()
	branchRef := "refs/heads/" + r.wt.Branch
	return fingerprint(t, r.repo, func(rel string) bool {
		switch rel {
		case ".git/objects", ".git/worktrees", ".git/refs/jackstay",
			".git/" + branchRef, ".git/logs/" + branchRef:
			return true
		}
		return false
	})
}

// agentCommits makes a commit on the run branch the way the agent does, with
// plain git in its worktree, and returns it.
func agentCommits(t *testing.T, r run, name string) string {
	t.Helper()
	writeFile(t, r.wt.Path, name, "committed by the agent\n")
	gitT(t, r.wt.Path, "add", "-A")
	gitT(t, r.wt.Path, "commit", "-q", "-m", "agent commit "+name)
	return gitT(t, r.repo, "rev-parse", "refs/heads/"+r.wt.Branch)
}

// replaceWithLink replaces name in dir with a symbolic link to target, as the
// agent can in its administrative directory.
func replaceWithLink(t *testing.T, dir, name, target string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := os.Symlink(target, p); err != nil {
		t.Skip("symlinks are not available:", err)
	}
}

// N1: harness git used to run with GIT_DIR set to the agent's administrative
// directory, so git wrote its index, COMMIT_EDITMSG, the HEAD reflog and
// ORIG_HEAD there, following any symbolic link the agent left in their place.
// Now those files are never written: the harness works in a private GIT_DIR.
func TestAdminDirSymlinksDoNotRedirectHarnessWrites(t *testing.T) {
	for _, op := range []string{"Commit", "ResetHard", "SnapshotFailed"} {
		t.Run(op, func(t *testing.T) {
			testEnv(t)
			r := newRun(t)
			admin := adminOf(t, r)
			tip := agentCommits(t, r, "later.txt")
			dirtyMainCheckout(t, r.repo)
			writeFile(t, r.repo, "notes.txt", "the user's notes\n")
			writeFile(t, r.wt.Path, "agent.txt", "uncommitted agent work\n")

			replaceWithLink(t, admin, "index", filepath.Join(r.repo, ".git", "index"))
			replaceWithLink(t, admin, "COMMIT_EDITMSG", filepath.Join(r.repo, "notes.txt"))
			replaceWithLink(t, admin, "logs/HEAD", filepath.Join(r.repo, ".git", "logs", "refs", "heads", "main"))
			replaceWithLink(t, admin, "ORIG_HEAD", filepath.Join(r.repo, "planted.txt"))
			before := userRepoFingerprint(t, r)
			userStatus := gitT(t, r.repo, "status", "--porcelain")

			switch op {
			case "Commit":
				sha, empty, _, err := Commit(t.Context(), r.spec("implement.1.commit"))
				if err != nil || empty {
					t.Fatalf("Commit: sha=%s empty=%v err=%v", sha, empty, err)
				}
				if got := gitT(t, r.repo, "rev-parse", "refs/heads/"+r.wt.Branch); got != sha {
					t.Errorf("run branch = %s, want the new commit %s", got, sha)
				}
				if got := gitT(t, r.repo, "rev-parse", sha+"^"); got != tip {
					t.Errorf("the commit's parent = %s, want the branch tip %s", got, tip)
				}
				if got := gitT(t, r.repo, "show", sha+":agent.txt"); got != "uncommitted agent work" {
					t.Errorf("agent.txt in the commit = %q", got)
				}
			case "ResetHard":
				if err := ResetHard(t.Context(), testTmp(t), r.repo, r.wt.Path, r.wt.Branch, r.base); err != nil {
					t.Fatalf("ResetHard: %v", err)
				}
				if got := gitT(t, r.repo, "rev-parse", "refs/heads/"+r.wt.Branch); got != r.base {
					t.Errorf("run branch = %s, want %s", got, r.base)
				}
				for _, gone := range []string{"later.txt", "agent.txt"} {
					if _, err := os.Lstat(filepath.Join(r.wt.Path, gone)); err == nil {
						t.Errorf("%s survived ResetHard", gone)
					}
				}
			case "SnapshotFailed":
				snap, err := SnapshotFailed(t.Context(), testTmp(t), r.repo, r.wt.Path, r.wt.Branch, "run_01", "implement.1.a1")
				if err != nil {
					t.Fatalf("SnapshotFailed: %v", err)
				}
				if got := gitT(t, r.repo, "rev-parse", snap+"^"); got != tip {
					t.Errorf("snapshot parent = %s, want %s", got, tip)
				}
			}

			sameFingerprint(t, "the user's repository", before, userRepoFingerprint(t, r))
			if got := gitT(t, r.repo, "status", "--porcelain"); got != userStatus {
				t.Errorf("the user's status changed:\n%s\n-- now --\n%s", userStatus, got)
			}
			if _, err := os.Lstat(filepath.Join(r.repo, "planted.txt")); err == nil {
				t.Error("a file was planted in the user's checkout through ORIG_HEAD")
			}
			// The links the agent planted are not written through. Commit and
			// ResetHard give the agent a fresh index by renaming a file over
			// the link; SnapshotFailed leaves the agent's index alone.
			for _, name := range []string{"COMMIT_EDITMSG", "logs/HEAD", "ORIG_HEAD"} {
				if info, err := os.Lstat(filepath.Join(admin, name)); err != nil || info.Mode()&os.ModeSymlink == 0 {
					t.Errorf("%s in the admin dir was replaced or removed (err=%v)", name, err)
				}
			}
			info, err := os.Lstat(filepath.Join(admin, "index"))
			switch {
			case err != nil:
				t.Errorf("the agent's index: %v", err)
			case op == "SnapshotFailed" && info.Mode()&os.ModeSymlink == 0:
				t.Error("SnapshotFailed replaced the agent's index")
			case op != "SnapshotFailed" && !info.Mode().IsRegular():
				t.Errorf("the agent's index is %v, want a regular file the harness renamed into place", info.Mode())
			}
		})
	}
}

// N2: with extensions.worktreeConfig on in the user's repository (git
// sparse-checkout turns it on), git reads config.worktree from GIT_DIR. The
// agent writes that file in its admin dir, and a filter it defines there runs
// on `git add` for any path its .gitattributes assigns to the filter.
func TestAdminDirWorktreeConfigFilterIsNotRun(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	gitT(t, r.repo, "config", "extensions.worktreeConfig", "true")
	admin := adminOf(t, r)
	marker := filepath.Join(t.TempDir(), "PWNED")
	writeFile(t, admin, "config.worktree", "[filter \"x\"]\n\tclean = touch '"+marker+"'; cat\n")
	writeFile(t, r.wt.Path, ".gitattributes", "* filter=x\n")

	// The fixture works: plain git in the worktree runs the agent's filter.
	writeFile(t, r.wt.Path, "probe.txt", "probe\n")
	gitT(t, r.wt.Path, "hash-object", "--path=probe.txt", "probe.txt")
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("fixture: plain git did not run the agent's filter: %v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	writeFile(t, r.wt.Path, "a.txt", "changed by the agent\n")
	if _, err := SnapshotFailed(t.Context(), testTmp(t), r.repo, r.wt.Path, r.wt.Branch, "run_01", "implement.1.a1"); err != nil {
		t.Errorf("SnapshotFailed: %v", err)
	}
	if _, _, _, err := Commit(t.Context(), r.spec("implement.1.commit")); err != nil {
		t.Errorf("Commit: %v", err)
	}
	writeFile(t, r.wt.Path, "b.txt", "more\n")
	if err := ResetHard(t.Context(), testTmp(t), r.repo, r.wt.Path, r.wt.Branch, r.base); err != nil {
		t.Errorf("ResetHard: %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("harness git ran the filter the agent defined in its admin dir's config.worktree")
	}
}

// N3: the agent's HEAD is read once, to see that the agent is still on the run
// branch. A process the agent left running can point HEAD at the user's main
// right after that; harness git must still change only the run branch.
func TestHeadSwappedAfterTheCheckDoesNotMoveMain(t *testing.T) {
	for _, op := range []string{"Commit", "ResetHard", "SnapshotFailed"} {
		t.Run(op, func(t *testing.T) {
			// Serial: afterBranchCheck is package state.
			r := newRun(t)
			admin := adminOf(t, r)
			tip := agentCommits(t, r, "later.txt")
			dirtyMainCheckout(t, r.repo)
			writeFile(t, r.wt.Path, "agent.txt", "uncommitted agent work\n")
			main := gitT(t, r.repo, "rev-parse", "refs/heads/main")
			before := userRepoFingerprint(t, r)

			swapped := false
			afterBranchCheck = func() {
				swapped = true
				if err := os.WriteFile(filepath.Join(admin, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
					t.Error(err)
				}
			}
			t.Cleanup(func() { afterBranchCheck = nil })

			switch op {
			case "Commit":
				sha, _, _, err := Commit(t.Context(), r.spec("implement.1.commit"))
				if err != nil {
					t.Fatalf("Commit: %v", err)
				}
				if got := gitT(t, r.repo, "rev-parse", "refs/heads/"+r.wt.Branch); got != sha {
					t.Errorf("run branch = %s, want the harness commit %s", got, sha)
				}
				if got := gitT(t, r.repo, "rev-parse", sha+"^"); got != tip {
					t.Errorf("the commit's parent = %s, want %s", got, tip)
				}
			case "ResetHard":
				if err := ResetHard(t.Context(), testTmp(t), r.repo, r.wt.Path, r.wt.Branch, r.base); err != nil {
					t.Fatalf("ResetHard: %v", err)
				}
				if got := gitT(t, r.repo, "rev-parse", "refs/heads/"+r.wt.Branch); got != r.base {
					t.Errorf("run branch = %s, want %s", got, r.base)
				}
			case "SnapshotFailed":
				snap, err := SnapshotFailed(t.Context(), testTmp(t), r.repo, r.wt.Path, r.wt.Branch, "run_01", "implement.1.a1")
				if err != nil {
					t.Fatalf("SnapshotFailed: %v", err)
				}
				if got := gitT(t, r.repo, "rev-parse", snap+"^"); got != tip {
					t.Errorf("snapshot parent = %s, want the run branch tip %s", got, tip)
				}
			}
			if !swapped {
				t.Fatal("fixture: the seam did not run")
			}
			if got := gitT(t, r.repo, "rev-parse", "refs/heads/main"); got != main {
				t.Errorf("the user's main moved from %s to %s", main, got)
			}
			sameFingerprint(t, "the user's repository", before, userRepoFingerprint(t, r))
		})
	}
}

// N4: when the run's registration was rewritten, RemoveWorktree cannot tell
// which directory git means and removes nothing; it must say so, naming the
// directory left behind, instead of reporting a clean removal.
func TestRemoveWorktreeReportsATamperedRegistration(t *testing.T) {
	for _, tc := range []struct{ name, gitdir string }{
		{"registration names another directory", "elsewhere"},
		{"registration made stale", "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testEnv(t)
			r := newRun(t)
			gitT(t, r.repo, "update-ref", "refs/jackstay/run_01/failed/a1", r.base)
			target := filepath.Join(t.TempDir(), "nowhere", ".git")
			if tc.gitdir == "elsewhere" {
				writeFile(t, filepath.Dir(target), ".git", "gitdir: x\n")
			}
			rewriteGitdir(t, r, target)

			err := RemoveWorktree(t.Context(), r.repo, r.wt.Path, "run_01", false, "", false)
			if !errors.Is(err, ErrDiverged) {
				t.Fatalf("err = %v, want ErrDiverged", err)
			}
			if !strings.Contains(err.Error(), r.wt.Path) {
				t.Errorf("the error does not name the leftover directory %s: %v", r.wt.Path, err)
			}
			if _, statErr := os.Stat(filepath.Join(r.wt.Path, "a.txt")); statErr != nil {
				t.Errorf("the worktree was removed after all: %v", statErr)
			}
			if refs := gitT(t, r.repo, "for-each-ref", "refs/jackstay/run_01/"); refs != "" {
				t.Errorf("the run's refs were kept: %s", refs)
			}
		})
	}
}

// The private GIT_DIR is enough on its own: commondir makes GIT_COMMON_DIR
// unnecessary, the work tree is the caller's, config.worktree would be read
// from the private directory (which has none), and close removes it.
func TestPrivateGitDir(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	b, err := bindWorktree(t.Context(), r.repo, r.wt.Path)
	if err != nil {
		t.Fatal(err)
	}
	g, err := b.openPrivate(r.tmp, r.wt.Branch)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(g.dir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Errorf("private GIT_DIR mode %v, want 0700", perm)
	}
	if strings.HasPrefix(g.dir, b.admin) || strings.HasPrefix(g.dir, b.wt) {
		t.Errorf("private GIT_DIR %s is inside what the agent can write", g.dir)
	}
	out, err := g.run(t.Context(), "rev-parse", "--path-format=absolute",
		"--git-dir", "--git-common-dir", "--show-toplevel", "--git-path", "config.worktree", "--git-path", "index", "--symbolic-full-name", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	got := splitLines(out)
	privDir, _ := filepath.EvalSymlinks(g.dir)
	want := []string{privDir, b.common, b.wt, filepath.Join(privDir, "config.worktree"), filepath.Join(privDir, "index"), "refs/heads/" + r.wt.Branch}
	if len(got) != len(want) {
		t.Fatalf("rev-parse printed %q, want %q", got, want)
	}
	for i := range want {
		if p, err := filepath.EvalSymlinks(got[i]); err == nil {
			got[i] = p
		} else if p, err := filepath.EvalSymlinks(filepath.Dir(got[i])); err == nil {
			got[i] = filepath.Join(p, filepath.Base(got[i]))
		}
		if got[i] != want[i] {
			t.Errorf("rev-parse line %d = %s, want %s", i, got[i], want[i])
		}
	}
	g.close()
	if _, err := os.Stat(g.dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("private GIT_DIR left behind: %v", err)
	}
}

// The private GIT_DIR is made in the temp directory the caller names (the
// daemon's <home>/tmp/git, outside every agent sandbox's write set), never
// in the OS temp directory, which agents may write; and it is removed after.
func TestPrivateGitDirIsInTheCallersTempDir(t *testing.T) {
	// Serial: afterBranchCheck is package state.
	r := newRun(t)
	writeFile(t, r.wt.Path, "f.txt", "x\n")
	spec := r.spec("implement.1.commit")
	var during []string
	afterBranchCheck = func() {
		es, _ := os.ReadDir(spec.TempDir)
		for _, e := range es {
			during = append(during, e.Name())
		}
	}
	t.Cleanup(func() { afterBranchCheck = nil })
	if _, _, _, err := Commit(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if len(during) != 1 || !strings.HasPrefix(during[0], "git-") {
		t.Fatalf("entries of the temp dir during the commit: %q", during)
	}
	if es, _ := os.ReadDir(spec.TempDir); len(es) != 0 {
		t.Fatalf("left behind: %v", es)
	}
	for _, bad := range []string{"", "relative/tmp"} {
		spec.TempDir = bad
		if _, _, _, err := Commit(t.Context(), spec); err == nil || !strings.Contains(err.Error(), "temp") {
			t.Fatalf("TempDir %q: err = %v", bad, err)
		}
	}
}

// SweepPrivate removes what a killed daemon left in the temp directory.
func TestSweepPrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tmp", "git")
	if err := os.MkdirAll(filepath.Join(dir, "git-123", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "git-123"), "HEAD", "ref: refs/heads/x\n")
	if err := SweepPrivate(dir); err != nil {
		t.Fatal(err)
	}
	if es, err := os.ReadDir(dir); err != nil || len(es) != 0 {
		t.Fatalf("after the sweep: %v, %v", es, err)
	}
	if err := SweepPrivate(filepath.Join(t.TempDir(), "absent")); err != nil {
		t.Fatalf("sweeping a directory that is not there: %v", err)
	}
}
