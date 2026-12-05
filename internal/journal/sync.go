package journal

import (
	"fmt"
	"os"
)

// syncFn is how this package fsyncs a file or directory. It is a variable so
// that tests can watch the order of fsyncs and make one fail. On macOS
// (*os.File).Sync issues F_FULLFSYNC, which is what a journal needs: a plain
// fsync there only reaches the drive's cache.
var syncFn = (*os.File).Sync

// syncFile flushes f to stable storage unless noSync is set.
func syncFile(f *os.File, noSync bool) error {
	if noSync {
		return nil
	}
	return syncFn(f)
}

// SyncDir flushes the directory dir to stable storage, so that files created,
// renamed or removed in it survive a crash. Syncing a file makes its contents
// durable but not its name: until the directory entry is flushed too, a crash
// can lose a file that was fully written.
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("journal: opening directory %s to sync it: %w", dir, err)
	}
	defer d.Close()
	if err := syncFn(d); err != nil {
		return fmt.Errorf("journal: syncing directory %s: %w", dir, err)
	}
	return nil
}

// syncDir flushes dir unless noSync is set.
func syncDir(dir string, noSync bool) error {
	if noSync {
		return nil
	}
	return SyncDir(dir)
}
