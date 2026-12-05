package supervisor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/jackstay-run/jackstay/engine"
	"github.com/jackstay-run/jackstay/internal/shim"
)

// follow polls the attempt directory dir until the attempt ends, reporting
// progress past from (coalesced to one observation per ProgressEvery) and
// then the end. It returns nil once the end was reported, ctx's error when
// ctx is done first, and another error only when the directory cannot be
// read.
func (s *Supervisor) follow(ctx context.Context, ref engine.AttemptRef, dir string, from int64, sink engine.Sink) error {
	out := &tail{path: filepath.Join(dir, shim.StdoutFile), scanned: from, lineEnd: from}
	reported, lastAt := from, time.Now()
	for {
		v, err := shim.Probe(dir)
		if err != nil {
			return fmt.Errorf("supervisor: %w", err)
		}
		switch v.State {
		case shim.Exited:
			if lostChildRunning(dir, v.Exit) {
				// The child ran but its status is unknown: report it lost
				// only once nothing it started is still running.
				break
			}
			return s.reportExit(ref, dir, v.Exit, sink)
		case shim.NotStarted:
			// The claim is gone: the directory was removed under us.
			sink.Observe(s.obs(ref, engine.Observation{Kind: engine.ObsLost, Reason: ReasonDirRemoved}))
			return nil
		case shim.Lost:
			if !v.ChildLockHeld {
				sink.Observe(s.obs(ref, engine.Observation{Kind: engine.ObsLost, Reason: ReasonShimDied}))
				return nil
			}
			// The shim died, but something it started still runs and
			// may still write output: keep following it until it ends.
		}
		end, err := out.lastLineEnd()
		if err != nil {
			return err
		}
		if now := time.Now(); end > reported && now.Sub(lastAt) >= s.opt.ProgressEvery {
			sink.Observe(s.obs(ref, engine.Observation{Kind: engine.ObsProgress, Offset: end}))
			reported, lastAt = end, now
		}
		if err := s.sleep(ctx); err != nil {
			return err
		}
	}
}

// reportExit reports the end recorded in exit.json: exited, with stdout.log
// put in the blob store, or lost if the child never ran.
func (s *Supervisor) reportExit(ref engine.AttemptRef, dir string, e *shim.Exit, sink engine.Sink) error {
	if e.ExitCode == -1 {
		reason := e.Error
		if reason == "" {
			reason = "the shim could not start the child"
		}
		sink.Observe(s.obs(ref, engine.Observation{Kind: engine.ObsLost, Reason: reason}))
		return nil
	}
	var r io.Reader = strings.NewReader("")
	f, err := os.Open(filepath.Join(dir, shim.StdoutFile))
	switch {
	case err == nil:
		defer f.Close()
		r = f
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("supervisor: %w", err)
	}
	out, err := s.opt.Blobs.Put(r, "text/plain")
	if err != nil {
		return fmt.Errorf("supervisor: storing the output of %s: %w", filepath.Base(dir), err)
	}
	sink.Observe(s.obs(ref, engine.Observation{
		Kind:   engine.ObsExited,
		Code:   e.ExitCode,
		Signal: e.Signal,
		Offset: out.Size,
		Stdout: &out,
	}))
	return nil
}

// lostChildRunning reports whether e is an exit with no status (code -1)
// for a child that did start (child.json exists: a Wait that failed, not a
// spawn failure or a cancel before start) while child.lock is still held.
func lostChildRunning(dir string, e *shim.Exit) bool {
	if e.ExitCode != -1 || !exists(filepath.Join(dir, shim.ChildFile)) {
		return false
	}
	return lockHeld(filepath.Join(dir, shim.ChildLockFile))
}

// lockHeld reports whether someone holds a lock on the file at path. It
// takes a shared lock without blocking for an instant, as shim.Probe does;
// a file it cannot open counts as not held.
func lockHeld(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
		switch {
		case err == nil:
			syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			return false
		case errors.Is(err, syscall.EINTR):
			continue
		}
		return errors.Is(err, syscall.EWOULDBLOCK)
	}
}

// tail finds the end of the last whole line of a growing file.
type tail struct {
	path    string
	scanned int64 // bytes looked at so far
	lineEnd int64 // offset just past the last newline seen
}

// lastLineEnd reads what was appended since the last call and returns the
// offset just past the file's last newline.
func (t *tail) lastLineEnd() (int64, error) {
	f, err := os.Open(t.path)
	if errors.Is(err, fs.ErrNotExist) {
		return t.lineEnd, nil
	}
	if err != nil {
		return 0, fmt.Errorf("supervisor: %w", err)
	}
	defer f.Close()
	buf := make([]byte, 64<<10)
	for {
		n, err := f.ReadAt(buf, t.scanned)
		if i := bytes.LastIndexByte(buf[:n], '\n'); i >= 0 {
			t.lineEnd = t.scanned + int64(i) + 1
		}
		t.scanned += int64(n)
		if errors.Is(err, io.EOF) || n == 0 {
			return t.lineEnd, nil
		}
		if err != nil {
			return 0, fmt.Errorf("supervisor: %w", err)
		}
	}
}
