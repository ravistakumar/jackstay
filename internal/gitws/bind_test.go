package gitws

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// fingerprint records every entry under root: kind, mode and content (or link
// target). skip, if not nil, leaves out the entries it names (paths relative to
// root, with "/" separators) and everything under them.
func fingerprint(t *testing.T, root string, skip func(rel string) bool) map[string]string {
	t.Helper()
	res := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if skip != nil && skip(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			res[rel] = "dir"
		case info.Mode()&os.ModeSymlink != 0:
			target, _ := os.Readlink(p)
			res[rel] = "link " + target
		default:
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			res[rel] = info.Mode().String() + " " + string(b)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// sameFingerprint fails the test if after differs from before in any entry.
func sameFingerprint(t *testing.T, what string, before, after map[string]string) {
	t.Helper()
	var diffs []string
	for k, v := range before {
		switch got, ok := after[k]; {
		case !ok:
			diffs = append(diffs, "removed: "+k)
		case got != v:
			diffs = append(diffs, "changed: "+k)
		}
	}
	for k := range after {
		if _, ok := before[k]; !ok {
			diffs = append(diffs, "added: "+k)
		}
	}
	sort.Strings(diffs)
	if len(diffs) > 0 {
		t.Errorf("%s was changed:\n  %s", what, strings.Join(diffs, "\n  "))
	}
}

// dirtyMainCheckout gives the user's checkout uncommitted work of every kind:
// an edit, an untracked file and a staged file.
func dirtyMainCheckout(t *testing.T, repo string) {
	t.Helper()
	writeFile(t, repo, "a.txt", "edited by the user\n")
	writeFile(t, repo, "mine.txt", "the user's own work\n")
	writeFile(t, repo, "staged.txt", "staged by the user\n")
	gitT(t, repo, "add", "staged.txt")
}

// plantFakeRepo builds, with nothing but files inside the run's worktree, the
// repository an agent would use to make harness git act somewhere else: a
// complete fake repository whose "linked worktree" x has the run's branch
// checked out, shares the fake repository's objects with the real one, and
// (when mainCheckout is not empty) says that its work tree is the user's
// checkout. x's gitdir file names the worktree's .git, so the fake repository
// is internally consistent and git does not take x for a stale registration.
// It returns the fake repository's directory; the caller decides what the
// worktree's .git file says (see pointDotGitAt).
func plantFakeRepo(t *testing.T, r run, mainCheckout string) (fake string) {
	t.Helper()
	fake = filepath.Join(r.wt.Path, ".fake")
	admin := filepath.Join(fake, "worktrees", "x")
	head := "ref: refs/heads/" + r.wt.Branch + "\n"
	writeFile(t, fake, "HEAD", head)
	writeFile(t, fake, "config", "[core]\n\trepositoryformatversion = 1\n[extensions]\n\tworktreeConfig = true\n")
	writeFile(t, fake, "objects/info/alternates", filepath.Join(r.repo, ".git", "objects")+"\n")
	writeFile(t, fake, "refs/heads/"+r.wt.Branch, r.base+"\n")
	writeFile(t, admin, "HEAD", head)
	writeFile(t, admin, "commondir", "../..\n")
	writeFile(t, admin, "gitdir", filepath.Join(r.wt.Path, ".git")+"\n")
	if mainCheckout != "" {
		writeFile(t, admin, "config.worktree", "[core]\n\tworktree = "+mainCheckout+"\n")
	}
	return fake
}

// pointDotGitAt rewrites the worktree's .git file as an agent can.
func pointDotGitAt(t *testing.T, r run, admin string) {
	t.Helper()
	writeFile(t, r.wt.Path, ".git", "gitdir: "+admin+"\n")
}

func TestFakeAdminDirInsideWorktreeIsRefused(t *testing.T) {
	for name, redirect := range map[string]bool{"core.worktree names the user's checkout": true, "plain fake repository": false} {
		t.Run(name, func(t *testing.T) {
			testEnv(t)
			r := newRun(t)
			dirtyMainCheckout(t, r.repo)
			mainDir := ""
			if redirect {
				mainDir = r.repo
			}
			fake := plantFakeRepo(t, r, mainDir)
			pointDotGitAt(t, r, filepath.Join(fake, "worktrees", "x"))
			writeFile(t, r.wt.Path, "agent.txt", "agent\n")

			// The fixture does what the agent means it to: plain git in the
			// worktree believes it is on the run branch of the fake repository.
			if got := gitT(t, r.wt.Path, "symbolic-ref", "HEAD"); got != "refs/heads/"+r.wt.Branch {
				t.Fatalf("fixture: HEAD = %s", got)
			}
			if redirect {
				if got := gitT(t, r.wt.Path, "rev-parse", "--show-toplevel"); !samePath(got, r.repo) {
					t.Fatalf("fixture: work tree = %s, want the user's checkout", got)
				}
			}
			mainBefore := fingerprint(t, r.repo, nil)
			wtBefore := fingerprint(t, r.wt.Path, nil)

			if _, _, _, err := Commit(t.Context(), r.spec("implement.1.commit")); !errors.Is(err, ErrDiverged) {
				t.Errorf("Commit: err = %v, want ErrDiverged", err)
			}
			if err := ResetHard(t.Context(), testTmp(t), r.repo, r.wt.Path, r.wt.Branch, r.base); !errors.Is(err, ErrDiverged) {
				t.Errorf("ResetHard: err = %v, want ErrDiverged", err)
			}
			if _, err := SnapshotFailed(t.Context(), testTmp(t), r.repo, r.wt.Path, r.wt.Branch, "run_01", "implement.1.a1"); !errors.Is(err, ErrDiverged) {
				t.Errorf("SnapshotFailed: err = %v, want ErrDiverged", err)
			}

			// Nothing happened to the user's checkout (files, index, HEAD, refs,
			// objects: all of it), to the worktree, or to the fake repository.
			sameFingerprint(t, "the user's checkout", mainBefore, fingerprint(t, r.repo, nil))
			sameFingerprint(t, "the worktree", wtBefore, fingerprint(t, r.wt.Path, nil))
			if got := mustRead(t, filepath.Join(fake, "refs", "heads", filepath.FromSlash(r.wt.Branch))); got != r.base+"\n" {
				t.Errorf("a commit was made in the fake repository: %s", got)
			}
		})
	}
}

func TestTamperedWorktreeLinksAreRefused(t *testing.T) {
	cases := map[string]func(t *testing.T, r run){
		// A git directory of the agent's own, with a config that runs a
		// program, where git started in the worktree would find it.
		"pointed at a git directory the agent made": func(t *testing.T, r run) {
			fake := plantFakeRepo(t, r, "")
			writeFile(t, fake, "config", "[core]\n\trepositoryformatversion = 0\n\tfsmonitor = touch planted\n")
			pointDotGitAt(t, r, fake)
		},
		"removed": func(t *testing.T, r run) {
			if err := os.Remove(filepath.Join(r.wt.Path, ".git")); err != nil {
				t.Fatal(err)
			}
		},
		"replaced by a repository of its own": func(t *testing.T, r run) {
			if err := os.Remove(filepath.Join(r.wt.Path, ".git")); err != nil {
				t.Fatal(err)
			}
			gitT(t, r.wt.Path, "init", "-q", "-b", r.wt.Branch, "--template=")
		},
		"garbage": func(t *testing.T, r run) {
			writeFile(t, r.wt.Path, ".git", "not a gitdir line\n")
		},
		"a symbolic link": func(t *testing.T, r run) {
			link := mustRead(t, filepath.Join(r.wt.Path, ".git"))
			if err := os.Remove(filepath.Join(r.wt.Path, ".git")); err != nil {
				t.Fatal(err)
			}
			writeFile(t, r.wt.Path, "real-dot-git", link)
			if err := os.Symlink(filepath.Join(r.wt.Path, "real-dot-git"), filepath.Join(r.wt.Path, ".git")); err != nil {
				t.Skip("symlinks are not available:", err)
			}
		},
		// The administrative directory is under .git, which the agent's own git
		// writes to; its commondir file says where the shared objects, refs and
		// config are.
		"commondir rewritten to a fake repository": func(t *testing.T, r run) {
			fake := plantFakeRepo(t, r, "")
			admin := gitT(t, r.wt.Path, "rev-parse", "--path-format=absolute", "--git-dir")
			writeFile(t, admin, "commondir", fake+"\n")
			if got := gitT(t, r.wt.Path, "rev-parse", "--path-format=absolute", "--git-common-dir"); !samePath(got, fake) {
				t.Fatalf("fixture: common dir = %s, want %s", got, fake)
			}
		},
	}
	for name, tamper := range cases {
		t.Run(name, func(t *testing.T) {
			testEnv(t)
			r := newRun(t)
			writeFile(t, r.wt.Path, "agent.txt", "agent\n")
			tamper(t, r)
			mainBefore := fingerprint(t, r.repo, nil)

			// What the supervisor checks before every agent launch.
			if err := CheckLinks(t.Context(), r.repo, r.wt.Path); !errors.Is(err, ErrDiverged) {
				t.Errorf("CheckLinks: err = %v, want ErrDiverged", err)
			}
			if _, _, _, err := Commit(t.Context(), r.spec("implement.1.commit")); !errors.Is(err, ErrDiverged) {
				t.Errorf("Commit: err = %v, want ErrDiverged", err)
			}
			if err := ResetHard(t.Context(), testTmp(t), r.repo, r.wt.Path, r.wt.Branch, r.base); !errors.Is(err, ErrDiverged) {
				t.Errorf("ResetHard: err = %v, want ErrDiverged", err)
			}
			if _, err := SnapshotFailed(t.Context(), testTmp(t), r.repo, r.wt.Path, r.wt.Branch, "run_01", "implement.1.a1"); !errors.Is(err, ErrDiverged) {
				t.Errorf("SnapshotFailed: err = %v, want ErrDiverged", err)
			}
			sameFingerprint(t, "the user's repository", mainBefore, fingerprint(t, r.repo, nil))
			if got := mustRead(t, filepath.Join(r.wt.Path, "agent.txt")); got != "agent\n" {
				t.Errorf("agent's file changed: %q", got)
			}
		})
	}
}

// The agent may use git itself, from inside its worktree, to say where the
// work tree is: with extensions.worktreeConfig, `git config --worktree
// core.worktree` is a legitimate way to write the worktree's own config.worktree
// in the real administrative directory. The harness must not follow it.
func TestWorktreeConfigCannotRedirectTheWorkTree(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	dirtyMainCheckout(t, r.repo)
	gitT(t, r.wt.Path, "config", "extensions.worktreeConfig", "true")
	gitT(t, r.wt.Path, "config", "--worktree", "core.worktree", r.repo)
	if got := gitT(t, r.wt.Path, "rev-parse", "--show-toplevel"); !samePath(got, r.repo) {
		t.Fatalf("fixture: plain git's work tree is %s, want the user's checkout", got)
	}
	writeFile(t, r.wt.Path, "agent.txt", "agent\n")

	// Everything of the user's that a reset or a commit could change.
	mainFiles := func() map[string]string {
		return fingerprint(t, r.repo, func(rel string) bool {
			return rel == ".git" || strings.HasPrefix(rel, ".git/")
		})
	}
	mainFilesBefore := mainFiles()
	mainIndex := mustRead(t, filepath.Join(r.repo, ".git", "index"))
	mainHead := gitT(t, r.repo, "rev-parse", "main")

	sha, empty, reconciled, err := Commit(t.Context(), r.spec("implement.1.commit"))
	if err != nil {
		t.Fatal(err)
	}
	if empty || reconciled {
		t.Fatalf("Commit: empty=%v reconciled=%v, want a new commit", empty, reconciled)
	}
	files := gitT(t, r.repo, "ls-tree", "-r", "--name-only", sha)
	if !strings.Contains(files, "agent.txt") {
		t.Errorf("the worktree's file is not in the commit:\n%s", files)
	}
	for _, bad := range []string{"mine.txt", "staged.txt"} {
		if strings.Contains(files, bad) {
			t.Errorf("the user's %s was committed to the run branch", bad)
		}
	}
	if got := gitT(t, r.repo, "rev-parse", r.wt.Branch); got != sha {
		t.Errorf("run branch = %s, want %s", got, sha)
	}

	snap, err := SnapshotFailed(t.Context(), testTmp(t), r.repo, r.wt.Path, r.wt.Branch, "run_01", "implement.1.a1")
	if err != nil {
		t.Fatal(err)
	}
	if got := gitT(t, r.repo, "rev-parse", snap+"^"); got != sha {
		t.Errorf("snapshot parent = %s, want %s", got, sha)
	}
	writeFile(t, r.wt.Path, "later.txt", "later\n")
	if err := ResetHard(t.Context(), testTmp(t), r.repo, r.wt.Path, r.wt.Branch, r.base); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"agent.txt", "later.txt"} {
		if _, err := os.Stat(filepath.Join(r.wt.Path, gone)); err == nil {
			t.Errorf("%s survived ResetHard in the worktree", gone)
		}
	}

	sameFingerprint(t, "the user's files", mainFilesBefore, mainFiles())
	if got := mustRead(t, filepath.Join(r.repo, ".git", "index")); got != mainIndex {
		t.Error("the user's index was rewritten")
	}
	if got := gitT(t, r.repo, "rev-parse", "main"); got != mainHead {
		t.Errorf("main moved to %s", got)
	}
}

func TestUnregisteredPathsAreRefused(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	dirtyMainCheckout(t, r.repo)
	writeFile(t, r.wt.Path, "sub/deep.txt", "d\n")

	// A worktree of some other repository, and a repository that is not a
	// worktree at all: neither is registered in r.repo.
	other := newRun(t)
	stranger := filepath.Join(t.TempDir(), "stranger")
	if err := os.MkdirAll(stranger, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, stranger, "init", "-q", "-b", r.wt.Branch, "--template=")
	notRepo := t.TempDir()
	missing := filepath.Join(t.TempDir(), "no-such-dir")

	for name, dir := range map[string]string{
		"the main working tree":                   r.repo,
		"a subdirectory of the worktree":          filepath.Join(r.wt.Path, "sub"),
		"a worktree of another repository":        other.wt.Path,
		"an unrelated repository":                 stranger,
		"a directory outside any repository":      notRepo,
		"a directory that does not exist":         missing,
		"the repository's .git directory":         filepath.Join(r.repo, ".git"),
		"the worktree's registration (admin) dir": gitT(t, r.wt.Path, "rev-parse", "--path-format=absolute", "--git-dir"),
	} {
		t.Run(name, func(t *testing.T) {
			mainBefore := fingerprint(t, r.repo, nil)
			wtBefore := fingerprint(t, r.wt.Path, nil)
			spec := r.spec("implement.1.commit")
			spec.Worktree = dir
			if _, _, _, err := Commit(t.Context(), spec); err == nil {
				t.Error("Commit: want an error")
			}
			if err := ResetHard(t.Context(), testTmp(t), r.repo, dir, r.wt.Branch, r.base); err == nil {
				t.Error("ResetHard: want an error")
			}
			if _, err := SnapshotFailed(t.Context(), testTmp(t), r.repo, dir, r.wt.Branch, "run_01", "implement.1.a1"); err == nil {
				t.Error("SnapshotFailed: want an error")
			}
			sameFingerprint(t, "the user's repository", mainBefore, fingerprint(t, r.repo, nil))
			sameFingerprint(t, "the run's worktree", wtBefore, fingerprint(t, r.wt.Path, nil))
		})
	}
}

func TestRepoMustNotBeInsideTheWorktree(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	writeFile(t, r.wt.Path, "sub/deep.txt", "d\n")
	// A fake repository in the worktree that registers the worktree itself, so
	// that a caller who handed it over as the repository would be answered
	// "yes, this is a linked worktree of mine" by git.
	fake := plantFakeRepo(t, r, "")
	mainBefore := fingerprint(t, r.repo, nil)
	fakeBefore := fingerprint(t, fake, nil)

	// A caller that passed the worktree, or a directory inside it, as the
	// repository would let the agent choose the repository again.
	for name, repo := range map[string]string{
		"the worktree itself":              r.wt.Path,
		"a subdirectory of the worktree":   filepath.Join(r.wt.Path, "sub"),
		"a repository inside the worktree": fake,
	} {
		t.Run(name, func(t *testing.T) {
			spec := r.spec("implement.1.commit")
			spec.Repo = repo
			if _, _, _, err := Commit(t.Context(), spec); err == nil {
				t.Error("Commit: want an error")
			}
			if err := ResetHard(t.Context(), testTmp(t), repo, r.wt.Path, r.wt.Branch, r.base); err == nil {
				t.Error("ResetHard: want an error")
			}
			if _, err := SnapshotFailed(t.Context(), testTmp(t), repo, r.wt.Path, r.wt.Branch, "run_01", "implement.1.a1"); err == nil {
				t.Error("SnapshotFailed: want an error")
			}
		})
	}
	sameFingerprint(t, "the user's repository", mainBefore, fingerprint(t, r.repo, nil))
	sameFingerprint(t, "the fake repository", fakeBefore, fingerprint(t, fake, nil))
}

func TestCommitSpecNeedsARepo(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	spec := r.spec("implement.1.commit")
	spec.Repo = ""
	if _, _, _, err := Commit(t.Context(), spec); err == nil {
		t.Error("Commit without a repository: want an error")
	}
	if err := ResetHard(t.Context(), testTmp(t), "", r.wt.Path, r.wt.Branch, r.base); err == nil {
		t.Error("ResetHard without a repository: want an error")
	}
	if _, err := SnapshotFailed(t.Context(), testTmp(t), "", r.wt.Path, r.wt.Branch, "run_01", "implement.1.a1"); err == nil {
		t.Error("SnapshotFailed without a repository: want an error")
	}
}

func TestRelativeWorktreePathsAreAccepted(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	base := gitT(t, repo, "rev-parse", "HEAD")
	// git 2.48 can write worktree links as relative paths. Older gits ignore
	// the setting, which still leaves the test meaningful but not relative.
	gitT(t, repo, "config", "worktree.useRelativePaths", "true")
	wt := Worktree{Path: filepath.Join(t.TempDir(), "run_01"), Branch: "jackstay/rel-ab12", Base: base}
	if _, _, err := EnsureWorktree(t.Context(), repo, wt); err != nil {
		t.Fatal(err)
	}
	if link := mustRead(t, filepath.Join(wt.Path, ".git")); strings.HasPrefix(link, "gitdir: /") {
		t.Skipf("this git writes absolute worktree links: %q", link)
	}
	r := run{repo: repo, base: base, wt: wt, tmp: testTmp(t), inputs: map[string]string{}}
	writeFile(t, wt.Path, "f.txt", "f\n")
	sha, empty, _, err := Commit(t.Context(), r.spec("implement.1.commit"))
	if err != nil || empty {
		t.Fatalf("Commit: %v (empty %v)", err, empty)
	}
	if got := gitT(t, repo, "rev-parse", wt.Branch); got != sha {
		t.Errorf("branch = %s, want %s", got, sha)
	}
	if err := ResetHard(t.Context(), testTmp(t), repo, wt.Path, wt.Branch, base); err != nil {
		t.Errorf("ResetHard: %v", err)
	}
}

func TestWorktreeReachedThroughASymlink(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	// macOS spells /tmp as /private/tmp; any caller may spell a path through a
	// link, and git prints worktree paths resolved.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(r.wt.Path, link); err != nil {
		t.Skip("symlinks are not available:", err)
	}
	writeFile(t, r.wt.Path, "f.txt", "f\n")
	spec := r.spec("implement.1.commit")
	spec.Worktree = link
	if _, empty, _, err := Commit(t.Context(), spec); err != nil || empty {
		t.Fatalf("Commit through a symlink: %v (empty %v)", err, empty)
	}
	if err := ResetHard(t.Context(), testTmp(t), r.repo, link, r.wt.Branch, r.base); err != nil {
		t.Errorf("ResetHard through a symlink: %v", err)
	}
}

// An untouched worktree passes the check made before every agent launch.
func TestCheckLinksPassesAnUntouchedWorktree(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	if err := CheckLinks(t.Context(), r.repo, r.wt.Path); err != nil {
		t.Fatal(err)
	}
}
