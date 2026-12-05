package gitws

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// maxLinkFile bounds how much of a .git or commondir file is read. Real ones
// are a single path; the agent can put anything in its worktree.
const maxLinkFile = 64 << 10

// bindWorktree returns the runner for harness commands that read or change the
// run's worktree, bound to the repository the caller says owns it.
//
// The worktree is the agent's to write. Its .git file says which repository
// and administrative directory git uses there, and git also takes the work
// tree from core.worktree in the worktree's own config, so an agent can make
// plain git in its worktree act on a repository of its own making, or on the
// user's checkout. Nothing in the worktree is therefore allowed to choose.
// bindWorktree works from repo, the user's repository, which the worktree must
// not be part of:
//
//  1. git itself, asked in repo, must list worktree as a linked worktree: not
//     the main working tree, not a path it has never heard of. Its
//     administrative directory is the worktrees/<name> directory of the
//     repository's common directory whose gitdir file names the worktree.
//  2. The worktree's .git file and that directory's commondir file must point
//     back at what git registered. If they do not, someone rewrote them, and
//     ErrDiverged is returned without a command having run in the worktree.
//  3. Every command is then run with GIT_DIR, GIT_COMMON_DIR and
//     GIT_WORK_TREE set to the registered values. Those override the .git
//     file, the commondir file and core.worktree, so the checks in 2 cannot be
//     raced, and a core.worktree written through a perfectly real
//     `git config --worktree` is not followed either.
func bindWorktree(ctx context.Context, repo, worktree string) (call, error) {
	switch {
	case repo == "":
		return call{}, errors.New("gitws: no repository to bind the worktree to")
	case !filepath.IsAbs(worktree):
		return call{}, fmt.Errorf("gitws: worktree path %q is not absolute", worktree)
	case inside(repo, worktree):
		return call{}, fmt.Errorf("gitws: repository %s is inside the worktree %s, which the agent can write; "+
			"pass the user's repository", repo, worktree)
	}
	out, err := call{dir: repo}.run(ctx, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return call{}, notRepo(repo, err)
	}
	common := oneLine(out)
	if inside(common, worktree) {
		return call{}, fmt.Errorf("gitws: the git directory %s of repository %s is inside the worktree %s, "+
			"which the agent can write; pass the user's repository", common, repo, worktree)
	}

	list, err := listWorktrees(ctx, repo)
	if err != nil {
		return call{}, err
	}
	var entry *listed
	for i := range list {
		if samePath(list[i].Path, worktree) {
			entry = &list[i]
			break
		}
	}
	switch {
	case entry == nil:
		return call{}, fmt.Errorf("gitws: %s is not a worktree that git lists for repository %s", worktree, repo)
	case entry.Main:
		return call{}, fmt.Errorf("gitws: %s is the main working tree of its repository, not a jackstay worktree; refusing to change it", worktree)
	case entry.Prunable:
		return call{}, fmt.Errorf("%w: worktree %s is registered but its directory is missing", ErrDiverged, worktree)
	}

	admin, err := adminDir(common, entry.Path)
	if err != nil {
		return call{}, err
	}
	if err := checkLinkBack(entry.Path, admin, common); err != nil {
		return call{}, err
	}
	return call{dir: entry.Path, env: []string{
		"GIT_DIR=" + admin,
		"GIT_COMMON_DIR=" + common,
		"GIT_WORK_TREE=" + entry.Path,
	}}, nil
}

// adminDir finds the administrative directory git registered for the linked
// worktree at path: the .git/worktrees/<name> directory of the common
// directory whose gitdir file names path/.git. That is how `git worktree list`
// finds the worktrees it lists.
func adminDir(common, path string) (string, error) {
	root := filepath.Join(common, "worktrees")
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", fmt.Errorf("gitws: %s is not a registered linked worktree: %w", path, err)
	}
	var found []string
	for _, e := range entries {
		dir := filepath.Join(root, e.Name())
		link, err := readLink(filepath.Join(dir, "gitdir"), "", dir)
		if err != nil || filepath.Base(link) != ".git" {
			continue
		}
		if samePath(filepath.Dir(link), path) {
			found = append(found, dir)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return "", fmt.Errorf("gitws: git lists %s but has no administrative directory for it under %s", path, root)
	}
	return "", fmt.Errorf("gitws: more than one administrative directory under %s names %s: %s", root, path, strings.Join(found, ", "))
}

// checkLinkBack verifies that the worktree's .git file names admin, and that
// admin's commondir file names common: the two links an agent can rewrite.
func checkLinkBack(path, admin, common string) error {
	dotGit := filepath.Join(path, ".git")
	got, err := readLink(dotGit, "gitdir:", path)
	if err != nil {
		return fmt.Errorf("%w: %s is not the .git file git made: %v", ErrDiverged, dotGit, err)
	}
	if !samePath(got, admin) {
		return fmt.Errorf("%w: %s says the git directory is %s, but git registered %s for this worktree",
			ErrDiverged, dotGit, got, admin)
	}
	file := filepath.Join(admin, "commondir")
	got, err = readLink(file, "", admin)
	if err != nil {
		return fmt.Errorf("%w: %s: %v", ErrDiverged, file, err)
	}
	if !samePath(got, common) {
		return fmt.Errorf("%w: %s says the common directory is %s, not %s", ErrDiverged, file, got, common)
	}
	return nil
}

// readLink reads a one-line file that holds a path, after the prefix if there
// is one, and returns it as an absolute path (a relative one is taken from
// base, as git does). Anything but a small regular file is refused: a worktree
// may hold a FIFO, a symbolic link or a huge file where git left a text file.
func readLink(file, prefix, base string) (string, error) {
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
	if prefix != "" {
		rest, ok := strings.CutPrefix(line, prefix)
		if !ok {
			return "", fmt.Errorf("%s does not start with %q", filepath.Base(file), prefix)
		}
		line = strings.TrimSpace(rest)
	}
	if line == "" || strings.ContainsRune(line, '\n') {
		return "", fmt.Errorf("%s does not hold a single path", filepath.Base(file))
	}
	if !filepath.IsAbs(line) {
		line = filepath.Join(base, line)
	}
	return filepath.Clean(line), nil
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
