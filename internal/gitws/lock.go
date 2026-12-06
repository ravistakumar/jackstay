package gitws

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// LockRepo takes the lock of repository repo, a file in dir (created 0700
// if missing; the daemon's and the CLI's is <home>/locks), and returns the
// function that lets it go. The lock is per repository, keyed by the real
// path of its common git directory, so every name of the repository (a
// subdirectory, a linked worktree) takes the same one.
//
// The git commands that walk or change every worktree registration
// (`worktree add`, `remove`, `prune`) run under it: `jackstay clean`
// removing one run's worktree and the daemon adding another's cannot then
// race, which would make the walk of <common>/worktrees fail on a
// directory going away under it. A holder that waits gives up when ctx
// ends; the lock is free first, without waiting, whatever ctx says. It is
// an flock, so a holder that dies lets go.
func LockRepo(ctx context.Context, dir, repo string) (unlock func(), err error) {
	common, err := CommonDir(ctx, repo)
	if err != nil {
		return nil, err
	}
	if r, err := filepath.EvalSymlinks(common); err == nil {
		common = r
	}
	sum := sha256.Sum256([]byte(common))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("gitws: %w", err)
	}
	path := filepath.Join(dir, "repo-"+hex.EncodeToString(sum[:12])+".lock")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("gitws: %w", err)
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			f.Close()
			return nil, fmt.Errorf("gitws: locking %s: %w", path, err)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, fmt.Errorf("gitws: waiting for the lock of %s (%s): %w", repo, path, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}
