package gitws

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// rewriteGitdir does what an agent whose shell is not sandboxed can: its
// worktree's administrative directory is under the repository's .git (a
// sandboxed agent may not write there; the harness is the only committer),
// so the gitdir file that registers the worktree is writable too.
func rewriteGitdir(t *testing.T, r run, text string) (admin string) {
	t.Helper()
	admin = gitT(t, r.wt.Path, "rev-parse", "--path-format=absolute", "--git-dir")
	writeFile(t, admin, "gitdir", text+"\n")
	return admin
}

// requireAllRefused runs Commit, ResetHard and SnapshotFailed for r and wants
// ErrDiverged from each.
func requireAllRefused(t *testing.T, r run) {
	t.Helper()
	if _, _, _, err := Commit(t.Context(), r.spec("implement.1.commit")); !errors.Is(err, ErrDiverged) {
		t.Errorf("Commit: err = %v, want ErrDiverged", err)
	}
	if err := ResetHard(t.Context(), testTmp(t), r.repo, r.wt.Path, r.wt.Branch, r.base); !errors.Is(err, ErrDiverged) {
		t.Errorf("ResetHard: err = %v, want ErrDiverged", err)
	}
	if _, err := SnapshotFailed(t.Context(), testTmp(t), r.repo, r.wt.Path, r.wt.Branch, "run_01", "implement.1.a1"); !errors.Is(err, ErrDiverged) {
		t.Errorf("SnapshotFailed: err = %v, want ErrDiverged", err)
	}
}

// A symbolic link in the worktree and a ".." in the registered gitdir make git
// list the worktree as <worktree>/sub/.., which the kernel resolves to the
// parent of the link's target and which looks, lexically, like the worktree
// itself. Nothing read from the worktree or its admin dir may choose which
// directory the harness works in.
func TestSymlinkAndDotDotInTheRegisteredGitdirAreRefused(t *testing.T) {
	for _, target := range []string{"the user's checkout", "a sibling run's worktree"} {
		for _, form := range []string{"absolute", "relative"} {
			t.Run(target+"/"+form, func(t *testing.T) {
				testEnv(t)
				r := newRun(t)
				victim := r.repo
				var sibling Worktree
				if target != "the user's checkout" {
					sibling = Worktree{Path: filepath.Join(t.TempDir(), "run_02"), Branch: "jackstay/sibling-cd34", Base: r.base}
					if _, _, err := EnsureWorktree(t.Context(), r.repo, sibling); err != nil {
						t.Fatal(err)
					}
					victim = sibling.Path
				}
				dirtyMainCheckout(t, r.repo)
				writeFile(t, victim, "deep/inner.txt", "the victim's own work\n")
				writeFile(t, victim, "untracked-in-victim.txt", "u\n")
				// <worktree>/sub -> <victim>/deep, so <worktree>/sub/.. is <victim>.
				if err := os.Symlink(filepath.Join(victim, "deep"), filepath.Join(r.wt.Path, "sub")); err != nil {
					t.Skip("symlinks are not available:", err)
				}
				sub := r.wt.Path + "/sub/../.git"
				if form == "relative" {
					admin := gitT(t, r.wt.Path, "rev-parse", "--path-format=absolute", "--git-dir")
					rel, err := filepath.Rel(admin, r.wt.Path)
					if err != nil {
						t.Fatal(err)
					}
					sub = rel + "/sub/../.git"
				}
				rewriteGitdir(t, r, sub)
				writeFile(t, r.wt.Path, "agent.txt", "agent\n")

				if form == "absolute" {
					// The fixture does what the agent means it to: git lists the
					// registration under a path that is not prunable (the kernel
					// resolves it to the victim's .git) and that is not the
					// worktree's own.
					out := gitT(t, r.repo, "worktree", "list", "--porcelain")
					if !strings.Contains(out, r.wt.Path+"/sub/..") || strings.Contains(out, "prunable") {
						t.Fatalf("fixture: git does not list the rewritten path as an ordinary worktree:\n%s", out)
					}
				}
				repoBefore := fingerprint(t, r.repo, nil)
				victimBefore := fingerprint(t, victim, nil)
				wtBefore := fingerprint(t, r.wt.Path, nil)

				requireAllRefused(t, r)

				sameFingerprint(t, "the user's repository", repoBefore, fingerprint(t, r.repo, nil))
				sameFingerprint(t, "the victim", victimBefore, fingerprint(t, victim, nil))
				sameFingerprint(t, "the worktree", wtBefore, fingerprint(t, r.wt.Path, nil))

				// jackstay clean must not follow the rewritten registration into
				// the victim either.
				// It says it left the worktree behind.
				if err := RemoveWorktree(t.Context(), r.repo, r.wt.Path, "run_01", false, "", false); !errors.Is(err, ErrDiverged) {
					t.Errorf("RemoveWorktree: err = %v, want ErrDiverged", err)
				}
				sameFingerprint(t, "the victim", victimBefore, fingerprint(t, victim, nil))
				if _, err := os.Stat(filepath.Join(victim, "deep", "inner.txt")); err != nil {
					t.Errorf("the victim's file is gone after RemoveWorktree: %v", err)
				}
			})
		}
	}
}

// The agent rewrites its registration to claim another run's worktree.
func TestGitdirRewrittenToASiblingIsRefused(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	sib := Worktree{Path: filepath.Join(t.TempDir(), "run_02"), Branch: "jackstay/sibling-cd34", Base: r.base}
	if _, _, err := EnsureWorktree(t.Context(), r.repo, sib); err != nil {
		t.Fatal(err)
	}
	writeFile(t, sib.Path, "sibling-work.txt", "sibling\n")
	rewriteGitdir(t, r, filepath.Join(sib.Path, ".git"))
	writeFile(t, r.wt.Path, "agent.txt", "agent\n")
	repoBefore := fingerprint(t, r.repo, nil)
	sibBefore := fingerprint(t, sib.Path, nil)
	wtBefore := fingerprint(t, r.wt.Path, nil)

	requireAllRefused(t, r)

	sameFingerprint(t, "the user's repository", repoBefore, fingerprint(t, r.repo, nil))
	sameFingerprint(t, "the sibling's worktree", sibBefore, fingerprint(t, sib.Path, nil))
	sameFingerprint(t, "the worktree", wtBefore, fingerprint(t, r.wt.Path, nil))
}

// A second administrative directory that names the worktree makes the
// registration ambiguous, and an ambiguous registration chooses nothing.
func TestTwoAdminDirsClaimingTheWorktreeAreRefused(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	admin := gitT(t, r.wt.Path, "rev-parse", "--path-format=absolute", "--git-dir")
	evil := filepath.Join(filepath.Dir(admin), "evil")
	writeFile(t, evil, "gitdir", mustRead(t, filepath.Join(admin, "gitdir")))
	writeFile(t, evil, "HEAD", mustRead(t, filepath.Join(admin, "HEAD")))
	writeFile(t, evil, "commondir", mustRead(t, filepath.Join(admin, "commondir")))
	writeFile(t, r.wt.Path, "agent.txt", "agent\n")
	repoBefore := fingerprint(t, r.repo, nil)
	wtBefore := fingerprint(t, r.wt.Path, nil)

	requireAllRefused(t, r)

	sameFingerprint(t, "the user's repository", repoBefore, fingerprint(t, r.repo, nil))
	sameFingerprint(t, "the worktree", wtBefore, fingerprint(t, r.wt.Path, nil))
}

// Spelling a path through a symbolic link, on either side, is not an attack:
// macOS's /var is /private/var and /tmp is /private/tmp, and the user may have
// made the worktree through a link. Resolved, it is the same directory.
func TestWorktreeSpelledThroughSymlinksStillWorks(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	base := gitT(t, repo, "rev-parse", "HEAD")
	realDir := filepath.Join(t.TempDir(), "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Skip("symlinks are not available:", err)
	}
	wt := Worktree{Path: filepath.Join(link, "run_01"), Branch: "jackstay/spell-ab12", Base: base}
	if _, _, err := EnsureWorktree(t.Context(), repo, wt); err != nil {
		t.Fatal(err)
	}
	r := run{repo: repo, base: base, wt: wt, tmp: testTmp(t), inputs: map[string]string{}}
	admin := gitT(t, filepath.Join(realDir, "run_01"), "rev-parse", "--path-format=absolute", "--git-dir")

	n := 0
	for registered, spelling := range map[string]string{"real": realDir, "link": link} {
		for caller, dir := range map[string]string{"real": realDir, "link": link} {
			t.Run("registered "+registered+", called "+caller, func(t *testing.T) {
				writeFile(t, admin, "gitdir", filepath.Join(spelling, "run_01", ".git")+"\n")
				r.wt.Path = filepath.Join(dir, "run_01")
				n++
				if _, err := SnapshotFailed(t.Context(), testTmp(t), r.repo, r.wt.Path, r.wt.Branch, "run_01", fmt.Sprintf("implement.1.a%d", n)); err != nil {
					t.Errorf("SnapshotFailed: %v", err)
				}
				writeFile(t, r.wt.Path, fmt.Sprintf("f%d.txt", n), "f\n")
				if _, _, _, err := Commit(t.Context(), r.spec(fmt.Sprintf("implement.%d.commit", n))); err != nil {
					t.Errorf("Commit: %v", err)
				}
				if err := ResetHard(t.Context(), testTmp(t), r.repo, r.wt.Path, r.wt.Branch, r.base); err != nil {
					t.Errorf("ResetHard: %v", err)
				}
			})
			if t.Failed() {
				return
			}
		}
	}
}

func TestCanonicalResolvesSymlinksBeforeCollapsingDotDot(t *testing.T) {
	testEnv(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// a/sub -> b/deep, so a/sub/.. is b and not a.
	for _, d := range []string{"a", "b/deep"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "b", "deep"), filepath.Join(root, "a", "sub")); err != nil {
		t.Skip("symlinks are not available:", err)
	}
	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	raw := a + "/sub/.."
	if got := canonical(raw); got != b {
		t.Errorf("canonical(%s) = %s, want %s", raw, got, b)
	}
	if got := canonical(raw + "/not-yet"); got != filepath.Join(b, "not-yet") {
		t.Errorf("canonical(%s/not-yet) = %s, want %s", raw, got, filepath.Join(b, "not-yet"))
	}
	if got := canonical(a + "/sub/not-yet/../later"); got != filepath.Join(b, "deep", "later") {
		t.Errorf("canonical of a path whose missing part holds a ..: %s", got)
	}
	if samePath(raw, a) {
		t.Errorf("samePath(%s, %s) = true: a/sub/.. is not a", raw, a)
	}
	if !samePath(raw, b) {
		t.Errorf("samePath(%s, %s) = false: a/sub/.. is b", raw, b)
	}
}

func TestResolveLink(t *testing.T) {
	testEnv(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"a/x", "b/deep/y", "c"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// a/sub -> b/deep, so a/sub/.. is b.
	if err := os.Symlink(filepath.Join(root, "b", "deep"), filepath.Join(root, "a", "sub")); err != nil {
		t.Skip("symlinks are not available:", err)
	}
	if err := os.Symlink(filepath.Join(root, "c"), filepath.Join(root, "a", "toc")); err != nil {
		t.Fatal(err)
	}
	a := filepath.Join(root, "a")

	for _, tc := range []struct {
		name, text, base, want string // want "" means an error
	}{
		{"absolute", a + "/x", "", filepath.Join(a, "x")},
		{"absolute through a link", a + "/toc", "", filepath.Join(root, "c")},
		{"relative", "x", a, filepath.Join(a, "x")},
		{"relative with leading ..", "../../c", filepath.Join(a, "x"), filepath.Join(root, "c")},
		{"leading .. from a link applies to the link's target", "..", a + "/sub", filepath.Join(root, "b")},
		{"absolute with ..", a + "/x/../c", "", ""},
		{"absolute with .. after a link", a + "/sub/..", "", ""},
		{"relative with .. after a name", "x/../c", a, ""},
		{"relative with .. after a link", "sub/..", a, ""},
		{"relative with .. in the middle", "../x/../c", a, ""},
		{"missing", a + "/nope", "", ""},
		{"empty", "", a, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveLink(tc.text, tc.base)
			switch {
			case tc.want == "" && err == nil:
				t.Errorf("resolveLink(%q, %q) = %q, want an error", tc.text, tc.base, got)
			case tc.want != "" && (err != nil || got != tc.want):
				t.Errorf("resolveLink(%q, %q) = %q, %v, want %q", tc.text, tc.base, got, err, tc.want)
			}
		})
	}
}
