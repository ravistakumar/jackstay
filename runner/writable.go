package runner

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// SystemTempDirs are the system's shared temporary directories: a
// sandboxed agent may be able to write them (Codex's :workspace makes /tmp
// writable; Claude's sandbox opens its own directory under it). Tests whose
// temporary directories lie in one of them empty it, in TestMain, and pass
// the directories they mean to refuse explicitly; TestWritableAreas pins
// the list.
var SystemTempDirs = []string{"/tmp", "/private/tmp", "/var/tmp", "/private/var/tmp"}

// DataDirEntries names every entry jackstay keeps at the top of its data
// directory except worktrees/, which holds the agents' own worktrees (one
// of which a turn must write): the daemon's lock, log and markers, the
// inbox and replies (commands, approvals among them), the runs' journals,
// environments and attempt directories, the blobs, the ledger, the locks
// of the repositories, and the daemon's scratch space, where harness git
// keeps its private git directories. A sandboxed agent is denied writing
// each (DataDenyWrite); a test fails when the data directory gains an
// entry this list does not name.
var DataDirEntries = []string{"blobs", "daemon.err", "daemon.lock", "daemon.log", "inbox", "ledger.log", "locks",
	"replies", "runs", "stopped", "tmp"}

// DataWorktreesDir is the one entry at the top of the data directory that
// DataDirEntries leaves out.
const DataWorktreesDir = "worktrees"

// WritableAreas returns the directories a sandboxed agent may write
// outside its worktree, or that its sandbox may come to open: the run's
// temporary directory tmpdir (its captured TMPDIR, "" for none), the
// system's (SystemTempDirs), and the data directory data, where the
// worktrees are. Each is given as named and, when that differs, resolved.
func WritableAreas(tmpdir, data string) []string {
	var out []string
	add := func(p string) {
		if p == "" || !filepath.IsAbs(p) {
			return
		}
		for _, q := range []string{filepath.Clean(p), resolvedOr(p, "")} {
			if q != "" && !slices.Contains(out, q) {
				out = append(out, q)
			}
		}
	}
	add(tmpdir)
	for _, d := range SystemTempDirs {
		add(d)
	}
	add(data)
	return out
}

// resolvedOr is p with its links resolved, or alt when that fails.
func resolvedOr(p, alt string) string {
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		return alt
	}
	return r
}

// ExposedError says that what an agent stage would run outside the
// sandbox, or the data directory, lies in an area a sandboxed agent may
// write.
type ExposedError struct {
	What  string // "claude", "jackstay's own executable", "the data directory", …
	Path  string // as named
	Where string // the path that lies in Area: Path, a link on the way, or the real path
	Area  string
}

func (e *ExposedError) Error() string {
	how := "lies in"
	if e.Where != e.Path {
		how = "is reached through " + e.Where + ", which lies in"
	}
	return fmt.Sprintf("%s %s %s %s, which a sandboxed agent may be able to write: an agent could replace it and the next launch would run its code outside the sandbox",
		e.What, e.Path, how, e.Area)
}

// CheckNotExposed refuses path, an executable an agent stage runs outside
// any sandbox (the agent CLI, jackstay itself) or the data directory, when
// its named path, any symbolic link on the way to it, or its real path
// lies in one of areas (WritableAreas): an *ExposedError, naming what.
// Every link followed is checked where it lies, its parent already
// resolved, so a link elsewhere that leads through one in a temporary
// directory is found too. A path that cannot be resolved is an error.
func CheckNotExposed(what, path string, areas []string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s %q is not an absolute path", what, path)
	}
	links, real, err := linksOnTheWay(path, false)
	if err != nil {
		return fmt.Errorf("%s %s: %w", what, path, err)
	}
	for _, p := range slices.Concat([]string{filepath.Clean(path)}, links, []string{real}) {
		for _, a := range areas {
			if withinFold(p, a) {
				return &ExposedError{What: what, Path: path, Where: p, Area: a}
			}
		}
	}
	return nil
}

// maxLinks bounds the links linksOnTheWay follows, as the kernel does.
const maxLinks = 255

// linksOnTheWay resolves the absolute path p as the kernel would, one
// component at a time, and returns where each symbolic link it followed
// lies (its directory already resolved) and the real path. With missing,
// a component that does not exist ends the walk: the rest is joined to
// what was resolved, as it would be once someone made it.
func linksOnTheWay(p string, missing bool) (links []string, real string, err error) {
	todo := strings.Split(filepath.Clean(p), string(filepath.Separator))
	cur := string(filepath.Separator)
	for n := 0; len(todo) > 0; {
		c := todo[0]
		todo = todo[1:]
		switch c {
		case "", ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
			continue
		}
		next := filepath.Join(cur, c)
		fi, err := os.Lstat(next)
		if missing && errors.Is(err, fs.ErrNotExist) {
			return links, filepath.Join(append([]string{next}, todo...)...), nil
		}
		if err != nil {
			return nil, "", err
		}
		if fi.Mode()&fs.ModeSymlink == 0 {
			cur = next
			continue
		}
		if n++; n > maxLinks {
			return nil, "", errors.New("too many links")
		}
		links = append(links, next)
		target, err := os.Readlink(next)
		if err != nil {
			return nil, "", err
		}
		if filepath.IsAbs(target) {
			cur = string(filepath.Separator)
		}
		todo = append(strings.Split(target, string(filepath.Separator)), todo...)
	}
	return links, cur, nil
}

// SafePath returns the PATH path without the entries that lie, or lead
// through a link that lies, in one of areas (WritableAreas), and the
// entries it dropped: an agent CLI runs outside its sandbox and looks up
// programs on its PATH (git, node), so a directory the sandboxed agent
// could write would let it plant one. An entry that does not exist is
// judged as far as it resolves. Relative entries are dropped too, but not
// listed: a run's PATH has none (run.create drops them).
func SafePath(path string, areas []string) (safe string, dropped []string) {
	var keep []string
	for _, dir := range filepath.SplitList(path) {
		if !filepath.IsAbs(dir) {
			continue
		}
		if exposedDir(dir, areas) {
			dropped = append(dropped, dir)
			continue
		}
		keep = append(keep, dir)
	}
	return strings.Join(keep, string(os.PathListSeparator)), dropped
}

// exposedDir reports whether the directory dir is exposed: it, a link on
// the way to it or its real path (as far as it exists) lies in one of
// areas, or it cannot be resolved for another reason (a loop).
func exposedDir(dir string, areas []string) bool {
	links, real, err := linksOnTheWay(dir, true)
	if err != nil {
		return true
	}
	for _, p := range slices.Concat([]string{filepath.Clean(dir)}, links, []string{real}) {
		for _, a := range areas {
			if withinFold(p, a) {
				return true
			}
		}
	}
	return false
}
