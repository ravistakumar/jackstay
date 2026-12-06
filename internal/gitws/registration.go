package gitws

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// registration is one linked worktree registered in <common>/worktrees, read
// by the harness itself rather than through `git worktree list`. Any agent can
// put a FIFO where git expects one of these files (its own admin dir is
// writable), and git opens them blocking, so one agent could stall every
// harness command in the repository that lists worktrees. Every file here is
// read with readSmallFile: without following a link, without blocking, and
// only if it is a small regular file.
type registration struct {
	admin string // <common>/worktrees/<name>, a real directory
	// path is the worktree directory the gitdir file names (the file names
	// <path>/.git), with links resolved before any ".." is applied; "" when it
	// cannot be resolved (see resolveLink). It is only ever compared with a
	// path the caller gave.
	path string
	// raw is that directory as written (joined to admin when relative), for
	// matching a stale registration whose directory no longer exists.
	raw      string
	head     string // the HEAD file's content; "" when it is not readable
	locked   bool   // a locked file exists: git never prunes the entry
	prunable bool   // as git decides it: no readable gitdir, or the .git it names is gone, and not locked
}

// headRef returns the ref a HEAD file's content names, or "" when it is
// detached or unreadable.
func headRef(head string) string {
	ref, ok := strings.CutPrefix(head, "ref:")
	if !ok {
		return ""
	}
	return strings.TrimSpace(ref)
}

// readRegistrations returns the linked worktrees registered in common. An
// entry of <common>/worktrees that is not a real directory is skipped.
func readRegistrations(common string) ([]registration, error) {
	root := filepath.Join(common, "worktrees")
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("gitws: %w", err)
	}
	var res []registration
	for _, e := range entries {
		if !e.IsDir() { // a symbolic link to a directory is not an admin dir
			continue
		}
		r := registration{admin: filepath.Join(root, e.Name())}
		_, err := os.Lstat(filepath.Join(r.admin, "locked"))
		r.locked = err == nil
		r.head, _ = readSmallFile(filepath.Join(r.admin, "HEAD"))
		text, err := readSmallFile(filepath.Join(r.admin, "gitdir"))
		if err != nil {
			r.prunable = !r.locked
			res = append(res, r)
			continue
		}
		dotGit := text
		if !filepath.IsAbs(text) {
			dotGit = r.admin + string(filepath.Separator) + text
		}
		// git's file_exists; Stat does not open. Bounded: the agent chose
		// the path. One that does not answer is not called prunable, so
		// nothing prunes on the strength of a hung mount.
		if _, err := statBounded(dotGit); err != nil && !errors.Is(err, errFSTimeout) {
			r.prunable = !r.locked
		}
		if parent, ok := strings.CutSuffix(text, "/.git"); ok {
			r.raw = parent
			if !filepath.IsAbs(parent) {
				r.raw = r.admin + string(filepath.Separator) + parent
			}
			if p, err := resolveLink(parent, r.admin); err == nil {
				r.path = p
			}
		}
		res = append(res, r)
	}
	return res, nil
}

// requireQuietRegistrations returns an error, naming the file, if anything in
// <common>/worktrees is neither a regular file nor a directory. `git worktree
// add`, `git worktree remove`, `git worktree prune` and `git branch -D` read
// files in every admin dir (HEAD, gitdir, locked, commondir, but also
// rebase-merge/head-name, bisect state and the per-worktree refs under
// refs/worktree/) and would wait forever on a FIFO or follow a symbolic link,
// so they are not started. Each admin dir is walked recursively without
// following links (filepath.WalkDir uses Lstat and does not descend into a
// link). Git never leaves anything but regular files and directories there;
// whatever did has to be removed by hand. (A process still running could
// plant one after this check; listAllTimeout bounds that wait.)
func requireQuietRegistrations(common string) error {
	root := filepath.Join(common, "worktrees")
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("gitws: %w", err)
	}
	for _, e := range entries {
		top := filepath.Join(root, e.Name())
		if !e.IsDir() {
			if !e.Type().IsRegular() {
				return notQuiet(top, e.Type())
			}
			continue
		}
		err := filepath.WalkDir(top, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return fmt.Errorf("gitws: reading %s: %w", p, err)
			}
			if t := d.Type(); !t.IsDir() && !t.IsRegular() {
				return notQuiet(p, t)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if afterQuietCheck != nil {
		afterQuietCheck()
	}
	return nil
}

// afterQuietCheck is a test seam: it runs when requireQuietRegistrations
// found nothing, before the caller runs git.
var afterQuietCheck func()

// notQuiet is requireQuietRegistrations' error for the file at p.
func notQuiet(p string, t fs.FileMode) error {
	return fmt.Errorf("gitws: %s is not a regular file or a directory (%v); git commands that read every worktree "+
		"would block on it or follow it, so none is run. The worktree it belongs to was tampered with: "+
		"remove the file by hand and try again", p, t)
}

// listAllTimeout bounds each git command that reads every worktree's admin
// dir (worktree add, remove and prune, branch -D): 30 s, far more than any of
// them needs, so that a FIFO planted after requireQuietRegistrations looked
// stalls one effect, which then fails and is retried, rather than the run
// for good. A variable so tests can shorten it.
var listAllTimeout = 30 * time.Second

// runListingAll runs git command args with g, bounded by listAllTimeout as
// well as ctx.
func runListingAll(ctx context.Context, g call, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, listAllTimeout)
	defer cancel()
	return g.run(ctx, args...)
}

// repoConfig is what the harness needs from the repository's config.
type repoConfig struct {
	bare       bool
	worktree   string // core.worktree as written; "" when unset
	refStorage string // extensions.refStorage; "" when unset
}

// readRepo returns the common git directory of repo, resolved, and the
// settings in repoConfig. Both are read-only git calls in the user's
// repository; neither reads a worktree's admin dir.
func readRepo(ctx context.Context, repo string) (common string, cfg repoConfig, err error) {
	out, err := call{dir: repo}.run(ctx, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", cfg, notRepo(repo, err)
	}
	common, err = filepath.EvalSymlinks(oneLine(out))
	if err != nil {
		return "", cfg, fmt.Errorf("gitws: git directory of repository %s: %w", repo, err)
	}
	out, err = call{dir: repo}.run(ctx, "config", "--get-regexp", `^(core\.bare|core\.worktree|extensions\.refstorage)$`)
	if err != nil && exitCode(err) != 1 { // 1: none is set
		return "", cfg, err
	}
	for _, line := range splitLines(out) {
		key, val, _ := strings.Cut(line, " ")
		switch key {
		case "core.bare":
			cfg.bare = parseBool(val)
		case "core.worktree":
			cfg.worktree = val
		case "extensions.refstorage":
			cfg.refStorage = strings.ToLower(val)
		}
	}
	return common, cfg, nil
}

// parseBool reads a git boolean the way git does.
func parseBool(v string) bool {
	switch strings.ToLower(v) {
	case "", "true", "yes", "on":
		return true
	case "false", "no", "off":
		return false
	}
	n, err := strconv.Atoi(v)
	return err == nil && n != 0
}

// requireFilesRefs refuses a repository that keeps its refs in reftable.
// There a worktree's HEAD lives in a binary table in its admin dir, not in the
// HEAD file the harness reads, and a private GIT_DIR would need a table of its
// own.
func (c repoConfig) requireFilesRefs(repo string) error {
	if c.refStorage != "" && c.refStorage != "files" {
		return fmt.Errorf("gitws: repository %s stores refs in %q; only the files backend is supported", repo, c.refStorage)
	}
	return nil
}

// mainWorktree returns the repository's main working tree, as git finds it
// (the common dir's parent when the common dir is named .git, or core.worktree
// when set), or "" for a bare repository.
func (c repoConfig) mainWorktree(common string) string {
	switch {
	case c.worktree != "":
		if filepath.IsAbs(c.worktree) {
			return canonical(c.worktree)
		}
		return canonical(common + string(filepath.Separator) + c.worktree)
	case c.bare:
		return ""
	}
	if parent, ok := strings.CutSuffix(common, string(filepath.Separator)+".git"); ok {
		return parent
	}
	return common
}

// CommonDir returns the common git directory of the repository at repo, as
// an absolute path with links resolved: the directory an agent's sandbox
// must not write.
func CommonDir(ctx context.Context, repo string) (string, error) {
	common, _, err := readRepo(ctx, repo)
	return common, err
}
