package gitws

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// errFSTimeout is returned when a file system call on a path the agent could
// have chosen did not answer within fsTimeout.
var errFSTimeout = errors.New("gitws: the file system did not answer in time")

// fsTimeout bounds each stat or link resolution of a path read from a
// worktree registration or a .git file. The agent can write those, and a path
// under an automounter (or a hung network mount) can make stat wait for
// minutes; without a bound one agent would stall every bind in the
// repository. 5 s is far more than a local stat takes. A variable so tests can
// shorten it.
var fsTimeout = 5 * time.Second

// bounded runs fn on a goroutine of its own and returns its result, or
// errFSTimeout (naming what) if it has not answered within d. A call that
// timed out keeps running until the kernel answers; its result is dropped.
// That leaks a goroutine per hung call, which is the price of never blocking
// the caller: Go cannot interrupt a stat.
func bounded[T any](d time.Duration, what string, fn func() (T, error)) (T, error) {
	type result struct {
		v   T
		err error
	}
	ch := make(chan result, 1) // buffered: a late answer never blocks
	go func() {
		v, err := fn()
		ch <- result{v, err}
	}()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case r := <-ch:
		return r.v, r.err
	case <-t.C:
		var zero T
		return zero, fmt.Errorf("%w: %s took longer than %v", errFSTimeout, what, d)
	}
}

// statBounded is os.Stat bounded by fsTimeout.
func statBounded(p string) (fs.FileInfo, error) {
	return bounded(fsTimeout, "stat "+p, func() (fs.FileInfo, error) { return os.Stat(p) })
}

// evalSymlinksBounded is filepath.EvalSymlinks bounded by fsTimeout.
func evalSymlinksBounded(p string) (string, error) {
	return bounded(fsTimeout, "resolving "+p, func() (string, error) { return filepath.EvalSymlinks(p) })
}
