package journal

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestSyncDirSyncsTheDirectory(t *testing.T) {
	dir := t.TempDir()
	var synced []string
	hookSync(t, func(f *os.File) error {
		synced = append(synced, f.Name())
		return f.Sync()
	})
	if err := SyncDir(dir); err != nil {
		t.Fatal(err)
	}
	if len(synced) != 1 || synced[0] != dir {
		t.Errorf("fsynced %v, want [%s]", synced, dir)
	}
}

func TestSyncDirReportsFailures(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no", "such", "dir")
	if err := SyncDir(missing); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("SyncDir of a missing directory = %v, want os.ErrNotExist", err)
	}
	hookSync(t, func(*os.File) error { return syscall.EIO })
	if err := SyncDir(t.TempDir()); !errors.Is(err, syscall.EIO) {
		t.Errorf("SyncDir with a failing fsync = %v, want EIO", err)
	}
}
