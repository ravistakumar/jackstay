package gitws

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// privateGit runs harness git on a run worktree under a GIT_DIR the harness
// made for one operation, never under the agent's admin dir.
//
// The directory is made with os.MkdirTemp (mode 0700) in the temp
// directory the caller names: the daemon's <home>/tmp/git (see
// PrivateTempDir), inside the data dir, which no agent sandbox may write.
// It is never made in the OS temp directory: agents may write there, and a
// process of the same uid could plant a symbolic link in place of the index
// or HEAD between the directory's creation and its use. It holds only what
// the harness puts there: commondir, naming the repository's common dir;
// HEAD, written as `ref: refs/heads/<branch>`; and, once git has written it,
// a private index. With commondir in place GIT_COMMON_DIR is not needed:
// objects, refs and config come from <common>. GIT_WORK_TREE and the working
// directory are the resolved caller path. A config.worktree is read, when the
// repository has extensions.worktreeConfig on, from GIT_DIR, which here has
// none, so the one in the agent's admin dir is never read.
//
// What harness git writes under it: the private index, its lock and the
// private HEAD reflog (all in the private dir, removed by close), objects and
// refs in <common>, and files in the work tree. A daemon killed mid-operation
// leaves its directory behind; the next daemon removes it (SweepPrivate).
type privateGit struct {
	call
	dir  string
	repo string // the user's repository, where identity is looked up
}

// PrivateTempDir is where the daemon whose data directory is home makes
// private GIT_DIRs: <home>/tmp/git.
func PrivateTempDir(home string) string { return filepath.Join(home, "tmp", "git") }

// SweepPrivate removes everything in dir, the private GIT_DIRs a killed
// daemon left behind. The daemon calls it at start, under its lock, before
// any effect runs. A dir that does not exist is not an error.
func SweepPrivate(dir string) error {
	es, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("gitws: sweeping %s: %w", dir, err)
	}
	var errs []error
	for _, e := range es {
		errs = append(errs, os.RemoveAll(filepath.Join(dir, e.Name())))
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("gitws: sweeping %s: %w", dir, err)
	}
	return nil
}

// openPrivate makes the private GIT_DIR for an operation on b's worktree,
// with HEAD on branch, in tmp (created 0700 if missing). The caller must
// close it.
func (b binding) openPrivate(tmp, branch string) (privateGit, error) {
	if tmp == "" || !filepath.IsAbs(tmp) {
		return privateGit{}, fmt.Errorf("gitws: private git directory: the temp dir %q is not an absolute path", tmp)
	}
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return privateGit{}, fmt.Errorf("gitws: private git directory: %w", err)
	}
	dir, err := os.MkdirTemp(tmp, "git-")
	if err != nil {
		return privateGit{}, fmt.Errorf("gitws: private git directory: %w", err)
	}
	files := map[string]string{
		"commondir": b.common + "\n",
		"HEAD":      "ref: refs/heads/" + branch + "\n",
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			os.RemoveAll(dir)
			return privateGit{}, fmt.Errorf("gitws: private git directory: %w", err)
		}
	}
	return privateGit{
		call: call{
			dir: b.wt,
			env: []string{"GIT_DIR=" + dir, "GIT_WORK_TREE=" + b.wt},
			// A split index refers to a sharedindex file beside it, which
			// would stay in this directory: the index installIndex hands
			// the agent must be whole.
			args: []string{"-c", "core.splitIndex=false"},
		},
		dir:  dir,
		repo: b.repo,
	}, nil
}

// close removes the private GIT_DIR.
func (p privateGit) close() { os.RemoveAll(p.dir) }

// index is the private index file.
func (p privateGit) index() string { return filepath.Join(p.dir, "index") }

// tip returns the commit refs/heads/<branch> points at in the repository.
// A branch that is gone is ErrDiverged.
func (p privateGit) tip(ctx context.Context, branch string) (string, error) {
	out, err := p.run(ctx, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}")
	if err != nil {
		if exitCode(err) == 1 {
			return "", fmt.Errorf("%w: the run branch %s does not exist", ErrDiverged, branch)
		}
		return "", err
	}
	return oneLine(out), nil
}

// treeOf returns the tree of commit.
func (p privateGit) treeOf(ctx context.Context, commit string) (string, error) {
	out, err := p.run(ctx, "rev-parse", "--verify", commit+"^{tree}")
	if err != nil {
		return "", err
	}
	return oneLine(out), nil
}

// stage fills the private index with commit's tree, stages everything in the
// work tree over it (`add -A`) and returns the tree that results. The
// directory in which Claude Code stages its own writes (runner.ClaudeOwnDir)
// is the agent's bookkeeping, not the stage's work: it is put back as commit
// has it (`reset <commit> -- :(top)<dir>`), so nothing new there is staged
// and what commit tracks there is kept. (Naming it to `add` as an excluded
// pathspec fails when the user's excludes ignore .claude.)
func (p privateGit) stage(ctx context.Context, commit string) (string, error) {
	if _, err := p.run(ctx, "read-tree", commit); err != nil {
		return "", err
	}
	if _, err := p.run(ctx, "add", "-A"); err != nil {
		return "", err
	}
	if _, err := p.run(ctx, "reset", "-q", commit, "--", ":(top)"+claudeOwnDir); err != nil {
		return "", err
	}
	out, err := p.run(ctx, "write-tree")
	if err != nil {
		return "", err
	}
	return oneLine(out), nil
}

// commitTree makes a commit of tree with parent and message, the user's
// identity in the user's repository as author and jackstay as committer (see
// harnessIdentity), and returns it. Nothing but the object is
// written: no ref, no COMMIT_EDITMSG, no reflog.
func (p privateGit) commitTree(ctx context.Context, tree, parent string, message []byte) (string, error) {
	env, err := harnessIdentity(ctx, p.repo)
	if err != nil {
		return "", err
	}
	out, err := p.with(env...).feeding(message).run(ctx, "commit-tree", tree, "-p", parent, "-F", "-")
	if err != nil {
		return "", err
	}
	return oneLine(out), nil
}

// moveBranch points refs/heads/<branch> at to, but only if it still points at
// from. If the branch has moved meanwhile the error wraps ErrDiverged. The ref
// is named in full and not dereferenced, so the agent's HEAD plays no part.
func (p privateGit) moveBranch(ctx context.Context, branch, to, from, why string) error {
	ref := "refs/heads/" + branch
	_, err := p.run(ctx, "update-ref", "--no-deref", "-m", why, ref, to, from)
	if err == nil {
		return nil
	}
	if now, terr := p.tip(ctx, branch); terr != nil || now != from {
		return fmt.Errorf("%w: the run branch %s moved from %s while the harness was changing it: %v", ErrDiverged, branch, from, err)
	}
	return err
}

// installIndex gives the agent the harness's index: src is copied to a new
// file in the admin dir, which is then renamed over <admin>/index. The new
// file is created exclusively, so a name the agent planted is not opened, and
// a rename replaces a symbolic link at <admin>/index rather than writing
// through it. The admin dir is a real directory in <common>/worktrees, which
// the agent cannot replace.
func (b binding) installIndex(src string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("gitws: agent index: %w", err)
	}
	f, err := os.CreateTemp(b.admin, "jackstay-index-")
	if err != nil {
		return fmt.Errorf("gitws: agent index: %w", err)
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	cerr := f.Close()
	if err := errors.Join(werr, cerr); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("gitws: agent index: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(b.admin, "index")); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("gitws: agent index: %w", err)
	}
	return nil
}

// claudeOwnDir is runner.ClaudeOwnDir (gitws does not import runner): the
// directory, relative to the worktree's top, where Claude Code stages its
// own atomic writes.
const claudeOwnDir = ".claude/.cc-writes"
