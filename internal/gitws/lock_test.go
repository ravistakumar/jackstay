package gitws

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// LockRepo is one lock per repository, however the repository is named (a
// subdirectory, a linked worktree): a second holder waits for the first,
// and gives up when its context ends.
func TestLockRepo(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	os.MkdirAll(filepath.Join(repo, "sub"), 0o755)
	locks := filepath.Join(t.TempDir(), "locks")
	ctx := context.Background()
	unlock, err := LockRepo(ctx, locks, repo)
	if err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if _, err := LockRepo(short, locks, filepath.Join(repo, "sub")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a second LockRepo while held: %v, want the deadline", err)
	}
	got := make(chan error, 1)
	go func() {
		u, err := LockRepo(ctx, locks, filepath.Join(repo, "sub"))
		if err == nil {
			u()
		}
		got <- err
	}()
	select {
	case err := <-got:
		t.Fatalf("LockRepo did not wait: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	unlock()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("LockRepo did not get the lock once it was free")
	}
	// Another repository has a lock of its own.
	other := initRepo(t)
	u, err := LockRepo(ctx, locks, other)
	if err != nil {
		t.Fatalf("another repository: %v", err)
	}
	u()
}
