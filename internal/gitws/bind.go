package gitws

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// maxLinkFile bounds how much of a .git, gitdir or commondir file is read.
// Real ones are a single path; the agent can put anything in them.
const maxLinkFile = 64 << 10

// binding is a run worktree tied to the repository that registered it. It
// holds paths, not a runner: harness git never runs with the worktree's admin
// directory as GIT_DIR (see openPrivate).
type binding struct {
	wt     string // the caller's worktree path, resolved; the work tree
	admin  string // git's administrative directory for wt; checked, never a GIT_DIR
	common string // the repository's common git directory
}

// bindWorktree ties the caller's worktree path to repo, the user's
// repository, and checks that git's record of it has not been tampered with.
//
// The agent can write anything in its worktree and in the administrative
// directory git keeps for it, <common>/worktrees/<id>: the worktree's .git
// file, the admin dir's gitdir, commondir, HEAD, index, config.worktree,
// logs, and symbolic links in place of any of them. It cannot write <common>
// itself or <common>/worktrees. So:
//
//  1. The work tree is the caller's path, resolved with filepath.EvalSymlinks
//     before anything is collapsed. Its parent is outside what the agent can
//     write, so the result is the one directory it names.
//  2. git, asked in repo (which must not be inside the worktree), must not say
//     the path is the repository's main working tree. The admin dir is the one
//     real directory under <common>/worktrees whose gitdir file, resolved the
//     same way, names that path. None, or more than one, is ErrDiverged. git
//     must also list the path (resolved, not prunable).
//  3. The worktree's .git file and the admin dir's commondir file must point
//     back at that admin dir and at <common>, or ErrDiverged is returned.
//
// The files read here (gitdir, commondir, .git, and later HEAD) are only
// compared with paths the harness already has; none of them is used as a
// path. The admin dir itself is never made git's GIT_DIR: the commands that
// stage, commit and reset run in a private one (openPrivate), so nothing in
// it, symbolic links and config.worktree included, is read or written by them.
// (`git worktree list`, run here in repo, reads the registrations and writes
// nothing.) The only write the harness makes in the admin dir is replacing the
// agent's index by a rename (installIndex).
//
// A rogue agent can deny service to a sibling run: by rewriting its own
// gitdir file to name the sibling's worktree, it makes two admin dirs claim
// that path, and the sibling's Commit, ResetHard and SnapshotFailed return
// ErrDiverged. Nothing of the sibling's is read or written. Preferring the
// claimant the sibling's .git file names would make the choice depend on a
// file the sibling's own agent can write, so the ambiguity is refused instead.
func bindWorktree(ctx context.Context, repo, worktree string) (binding, error) {
	switch {
	case repo == "":
		return binding{}, errors.New("gitws: no repository to bind the worktree to")
	case !filepath.IsAbs(worktree):
		return binding{}, fmt.Errorf("gitws: worktree path %q is not absolute", worktree)
	}
	wt, err := filepath.EvalSymlinks(worktree)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return binding{}, fmt.Errorf("%w: worktree %s does not exist", ErrDiverged, worktree)
		}
		return binding{}, fmt.Errorf("gitws: worktree %s: %w", worktree, err)
	}
	if inside(repo, wt) {
		return binding{}, fmt.Errorf("gitws: repository %s is inside the worktree %s, which the agent can write; "+
			"pass the user's repository", repo, worktree)
	}
	out, err := call{dir: repo}.run(ctx, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return binding{}, notRepo(repo, err)
	}
	common, err := filepath.EvalSymlinks(oneLine(out))
	if err != nil {
		return binding{}, fmt.Errorf("gitws: git directory of repository %s: %w", repo, err)
	}
	if inside(common, wt) {
		return binding{}, fmt.Errorf("gitws: the git directory %s of repository %s is inside the worktree %s, "+
			"which the agent can write; pass the user's repository", common, repo, worktree)
	}
	if err := requireFilesRefs(ctx, repo); err != nil {
		return binding{}, err
	}

	list, err := listWorktrees(ctx, repo)
	if err != nil {
		return binding{}, err
	}
	var entry *listed
	for i := range list {
		if p, ok := resolveListed(list[i].Path); ok && sameDir(p, wt) {
			entry = &list[i]
			break
		}
	}
	if entry != nil && entry.Main {
		return binding{}, fmt.Errorf("gitws: %s is the main working tree of its repository, not a jackstay worktree; refusing to change it", worktree)
	}

	admin, err := adminDir(common, wt)
	if err != nil {
		return binding{}, err
	}
	switch {
	case entry == nil:
		return binding{}, fmt.Errorf("%w: git does not list %s as a worktree of %s", ErrDiverged, worktree, repo)
	case entry.Prunable:
		return binding{}, fmt.Errorf("%w: git says the registration of %s is stale", ErrDiverged, worktree)
	}
	if err := checkLinkBack(wt, admin, common); err != nil {
		return binding{}, err
	}
	return binding{wt: wt, admin: admin, common: common}, nil
}

// requireFilesRefs refuses a repository that keeps its refs in reftable. There
// a worktree's HEAD lives in a binary table in its admin dir, not in the HEAD
// file the harness reads, and a private GIT_DIR would need a table of its own.
func requireFilesRefs(ctx context.Context, repo string) error {
	out, err := call{dir: repo}.run(ctx, "config", "--get", "extensions.refStorage")
	switch {
	case exitCode(err) == 1: // not set: the files backend
		return nil
	case err != nil:
		return err
	}
	if f := strings.ToLower(oneLine(out)); f != "files" {
		return fmt.Errorf("gitws: repository %s stores refs in %q; only the files backend is supported", repo, f)
	}
	return nil
}

// requireOnBranch returns ErrDiverged unless the agent's HEAD is the branch
// refs/heads/<branch>. It reads <admin>/HEAD once, and only if it is a small
// regular file (not a symbolic link), and only to compare it: the agent can
// check out another branch, and the harness then refuses to act. The harness
// never acts through this HEAD: what it changes is refs/heads/<branch>, named
// explicitly, so a HEAD rewritten after this check moves nothing else.
func (b binding) requireOnBranch(branch string) error {
	if branch == "" || strings.HasPrefix(branch, "-") {
		return fmt.Errorf("gitws: invalid run branch %q", branch)
	}
	file := filepath.Join(b.admin, "HEAD")
	text, err := readSmallFile(file)
	if err != nil {
		return fmt.Errorf("%w: %s: %v", ErrDiverged, file, err)
	}
	ref, ok := strings.CutPrefix(text, "ref:")
	if !ok {
		return fmt.Errorf("%w: HEAD is detached", ErrDiverged)
	}
	if ref = strings.TrimSpace(ref); ref != "refs/heads/"+branch {
		return fmt.Errorf("%w: HEAD is on %s, not on the run branch %s", ErrDiverged, ref, branch)
	}
	return nil
}

// requireIndexUnlocked returns an error wrapping ErrRetryable while
// <admin>/index.lock exists: some git process (the agent's, or one a kill left
// behind) is writing the agent's index, which the harness is about to replace,
// and the worktree may still be changing. The lock is never removed here.
func (b binding) requireIndexUnlocked() error {
	lock := filepath.Join(b.admin, "index.lock")
	_, err := os.Lstat(lock)
	switch {
	case err == nil:
		return fmt.Errorf("%w: %s exists: a git process is working in the worktree, or was killed there", ErrRetryable, lock)
	case errors.Is(err, fs.ErrNotExist):
		return nil
	}
	return fmt.Errorf("gitws: %w", err)
}

// resolveListed resolves a path from `git worktree list`, which prints the
// gitdir files' contents as written. One with a ".." component is not a path
// git made, so it is not one the harness considers.
func resolveListed(p string) (string, bool) {
	if !filepath.IsAbs(p) || hasDotDot(p) {
		return "", false
	}
	r, err := filepath.EvalSymlinks(p)
	return r, err == nil
}

// adminDir finds the administrative directory registered for the linked
// worktree wt (already resolved): the one directory <common>/worktrees/<name>
// whose gitdir file names wt/.git, with every symbolic link in the name
// resolved before it is compared and no ".." collapsed first. Several
// directories naming wt, or none, is ErrDiverged: whoever rewrote the
// registrations, git's own record of this worktree can no longer be told.
func adminDir(common, wt string) (string, error) {
	root := filepath.Join(common, "worktrees")
	entries, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("gitws: %w", err)
	}
	var found []string
	for _, e := range entries {
		if !e.IsDir() { // a symbolic link to a directory is not an admin dir
			continue
		}
		dir := filepath.Join(root, e.Name())
		text, err := readSmallFile(filepath.Join(dir, "gitdir"))
		if err != nil {
			continue
		}
		parent, ok := strings.CutSuffix(text, "/.git")
		if !ok {
			continue
		}
		if p, err := resolveLink(parent, dir); err == nil && sameDir(p, wt) {
			found = append(found, dir)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return "", fmt.Errorf("%w: no administrative directory under %s is registered for %s", ErrDiverged, root, wt)
	}
	return "", fmt.Errorf("%w: more than one administrative directory under %s is registered for %s: %s",
		ErrDiverged, root, wt, strings.Join(found, ", "))
}

// checkLinkBack verifies that the worktree's .git file names admin, and that
// admin's commondir file names common: the two links an agent can rewrite.
func checkLinkBack(wt, admin, common string) error {
	dotGit := filepath.Join(wt, ".git")
	text, err := readSmallFile(dotGit)
	if err != nil {
		return fmt.Errorf("%w: %s is not the .git file git made: %v", ErrDiverged, dotGit, err)
	}
	rest, ok := strings.CutPrefix(text, "gitdir:")
	if !ok {
		return fmt.Errorf("%w: %s does not start with \"gitdir:\"", ErrDiverged, dotGit)
	}
	got, err := resolveLink(strings.TrimSpace(rest), wt)
	if err != nil {
		return fmt.Errorf("%w: %s: %v", ErrDiverged, dotGit, err)
	}
	if !sameDir(got, admin) {
		return fmt.Errorf("%w: %s says the git directory is %s, but git registered %s for this worktree",
			ErrDiverged, dotGit, got, admin)
	}
	file := filepath.Join(admin, "commondir")
	if text, err = readSmallFile(file); err != nil {
		return fmt.Errorf("%w: %s: %v", ErrDiverged, file, err)
	}
	if got, err = resolveLink(text, admin); err != nil {
		return fmt.Errorf("%w: %s: %v", ErrDiverged, file, err)
	}
	if !sameDir(got, common) {
		return fmt.Errorf("%w: %s says the common directory is %s, not %s", ErrDiverged, file, got, common)
	}
	return nil
}

// readSmallFile reads a one-line file that git writes and the agent can
// rewrite, and returns its line without the trailing newline. Anything but a
// small regular file is refused: a worktree may hold a FIFO, a symbolic link or
// a huge file where git left a text file. The file is opened without following
// a link and without blocking, and the opened file is what is checked, so it
// cannot be swapped between the check and the read.
func readSmallFile(file string) (string, error) {
	f, err := os.OpenFile(file, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return "", fmt.Errorf("%s is not a regular file", filepath.Base(file))
		}
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", filepath.Base(file))
	}
	b, err := io.ReadAll(io.LimitReader(f, maxLinkFile+1))
	if err != nil {
		return "", err
	}
	if len(b) > maxLinkFile {
		return "", fmt.Errorf("%s is too large", filepath.Base(file))
	}
	line := strings.TrimRight(string(b), " \t\r\n")
	if line == "" || strings.ContainsAny(line, "\n\x00") {
		return "", fmt.Errorf("%s does not hold a single path", filepath.Base(file))
	}
	return line, nil
}

// resolveLink resolves text, a path written in one of git's link files, to the
// real directory it names. An absolute path is taken as is; a relative one is
// taken from base, as git does (git 2.48 can write them). Symbolic links are
// resolved before a ".." is applied, as the kernel does: the path is never
// cleaned first, because cleaning turns link/.. into the link's parent and
// not into the parent of its target. Git does not write a ".." into an
// absolute path, nor after a name in a relative one, so a link file that has
// one has been rewritten and is refused.
func resolveLink(text, base string) (string, error) {
	if text == "" {
		return "", errors.New("empty path")
	}
	parts := strings.Split(filepath.ToSlash(text), "/")
	abs := filepath.IsAbs(text)
	leading := !abs
	for _, p := range parts {
		switch {
		case p != "..":
			leading = false
		case !leading:
			return "", fmt.Errorf("%q has a \"..\" after a name", text)
		}
	}
	full := text
	if !abs {
		full = base + string(filepath.Separator) + text
	}
	return filepath.EvalSymlinks(full)
}

// hasDotDot reports whether p has a ".." component.
func hasDotDot(p string) bool {
	return slices.Contains(strings.Split(filepath.ToSlash(p), "/"), "..")
}

// sameDir reports whether a and b, which have both been resolved, are the same
// directory. Names that differ only in case on a case-insensitive file system
// are the same directory but not the same string.
func sameDir(a, b string) bool {
	if a == b {
		return true
	}
	ia, errA := os.Stat(a)
	ib, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(ia, ib)
}

// inside reports whether path is root or lies below it, with symbolic links
// resolved on both sides.
func inside(path, root string) bool {
	rel, err := filepath.Rel(canonical(root), canonical(path))
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// with returns a copy of c that also has the given environment.
func (c call) with(env ...string) call {
	c.env = append(append([]string(nil), c.env...), env...)
	return c
}

// feeding returns a copy of c that is given stdin.
func (c call) feeding(stdin []byte) call {
	c.stdin = stdin
	return c
}
