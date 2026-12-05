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
)

// maxLinkFile bounds how much of a .git, gitdir or commondir file is read.
// Real ones are a single path; the agent can put anything in them.
const maxLinkFile = 64 << 10

// bindWorktree returns the runner for harness commands that read or change the
// run's worktree, bound to the repository the caller says owns it.
//
// The worktree is the agent's to write, and so is the administrative
// directory git keeps for it under the repository's .git (the agent's own git
// writes the index and HEAD there). The worktree's .git file says which
// repository and administrative directory git uses, the worktree's config can
// name the work tree, and the registered path in the admin dir's gitdir file
// can be anything, ".." and symbolic links included. So nothing read from
// either place is allowed to choose a path or a repository: the only paths
// the harness works in come from its caller, and everything the agent can
// write is compared with them, never used.
//
//  1. worktree is the caller's path, resolved with filepath.EvalSymlinks before
//     anything is collapsed. Its parent is outside what the agent can write,
//     so the result is the one directory it names. It is used for the
//     commands' working directory and for GIT_WORK_TREE.
//  2. git itself, asked in repo (the user's repository, which must not be
//     inside the worktree), must not say the path is the repository's main
//     working tree. The administrative directory is the one directory under
//     <common>/worktrees whose gitdir file, resolved the same way, names that
//     path. No such directory, or more than one, returns ErrDiverged. As a
//     further check, git must list the path (resolved, not prunable).
//  3. The worktree's .git file and the admin directory's commondir file must
//     point back at the registered admin directory and common directory, or
//     ErrDiverged is returned without a command having run in the worktree.
//  4. Every command is then run with GIT_DIR, GIT_COMMON_DIR and GIT_WORK_TREE
//     set to those values. They override the .git file, the commondir file and
//     core.worktree, so the checks cannot be raced, and a core.worktree
//     written with a real `git config --worktree` is not followed either.
func bindWorktree(ctx context.Context, repo, worktree string) (call, error) {
	switch {
	case repo == "":
		return call{}, errors.New("gitws: no repository to bind the worktree to")
	case !filepath.IsAbs(worktree):
		return call{}, fmt.Errorf("gitws: worktree path %q is not absolute", worktree)
	}
	wt, err := filepath.EvalSymlinks(worktree)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return call{}, fmt.Errorf("%w: worktree %s does not exist", ErrDiverged, worktree)
		}
		return call{}, fmt.Errorf("gitws: worktree %s: %w", worktree, err)
	}
	if inside(repo, wt) {
		return call{}, fmt.Errorf("gitws: repository %s is inside the worktree %s, which the agent can write; "+
			"pass the user's repository", repo, worktree)
	}
	out, err := call{dir: repo}.run(ctx, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return call{}, notRepo(repo, err)
	}
	common, err := filepath.EvalSymlinks(oneLine(out))
	if err != nil {
		return call{}, fmt.Errorf("gitws: git directory of repository %s: %w", repo, err)
	}
	if inside(common, wt) {
		return call{}, fmt.Errorf("gitws: the git directory %s of repository %s is inside the worktree %s, "+
			"which the agent can write; pass the user's repository", common, repo, worktree)
	}

	list, err := listWorktrees(ctx, repo)
	if err != nil {
		return call{}, err
	}
	var entry *listed
	for i := range list {
		if p, ok := resolveListed(list[i].Path); ok && sameDir(p, wt) {
			entry = &list[i]
			break
		}
	}
	if entry != nil && entry.Main {
		return call{}, fmt.Errorf("gitws: %s is the main working tree of its repository, not a jackstay worktree; refusing to change it", worktree)
	}

	admin, err := adminDir(common, wt)
	if err != nil {
		return call{}, err
	}
	switch {
	case entry == nil:
		return call{}, fmt.Errorf("%w: git does not list %s as a worktree of %s", ErrDiverged, worktree, repo)
	case entry.Prunable:
		return call{}, fmt.Errorf("%w: git says the registration of %s is stale", ErrDiverged, worktree)
	}
	if err := checkLinkBack(wt, admin, common); err != nil {
		return call{}, err
	}
	return call{dir: wt, env: []string{
		"GIT_DIR=" + admin,
		"GIT_COMMON_DIR=" + common,
		"GIT_WORK_TREE=" + wt,
	}}, nil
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
// a huge file where git left a text file.
func readSmallFile(file string) (string, error) {
	info, err := os.Lstat(file)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", filepath.Base(file))
	}
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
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
