package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// homeDirs are the directories under the data directory the daemon reads
// from, writes into or deletes in. checkHome requires each one that exists to
// be a real directory, not a symbolic link: the daemon makes the missing ones
// itself, with mode 0700.
var homeDirs = []string{
	"inbox", "inbox/tmp", "inbox/new", "inbox/bad", "replies",
	"runs", "blobs", "worktrees", "tmp", "tmp/git",
}

// checkHome refuses a data directory that someone else could use to make
// the daemon act: one owned by another user, writable by group or others
// (anyone who can drop a file in inbox/new could start runs as you), or
// with a symbolic link where the daemon expects one of its own directories
// (the daemon would write, or at tmp/git delete, wherever the link leads).
// The data directory itself may be reached through a link; what it leads
// to is checked. A data directory that does not exist yet is fine: the
// daemon makes it with mode 0700.
func checkHome(home string) error {
	st, err := os.Stat(home)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("daemon: the data directory: %w", err)
	}
	if err := checkOwnDir(home, st); err != nil {
		return err
	}
	for _, d := range homeDirs {
		p := filepath.Join(home, d)
		st, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("daemon: %w", err)
		}
		if st.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("daemon: %s is a symbolic link; the data directory's own directories must be real ones (move it aside and run any jackstay command)", p)
		}
		if err := checkOwnDir(p, st); err != nil {
			return err
		}
	}
	return nil
}

// checkOwnDir requires st, the file at p, to be a directory owned by this
// user and not writable by group or others.
func checkOwnDir(p string, st fs.FileInfo) error {
	if !st.IsDir() {
		return fmt.Errorf("daemon: %s is not a directory", p)
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok && int(sys.Uid) != os.Getuid() {
		return fmt.Errorf("daemon: %s is owned by uid %d, not by you (uid %d)", p, sys.Uid, os.Getuid())
	}
	if st.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("daemon: %s is writable by others (mode %04o): anyone who can write it could make the daemon act for you; run: chmod go-w %s", p, st.Mode().Perm(), p)
	}
	return nil
}
