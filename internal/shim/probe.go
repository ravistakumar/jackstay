package shim

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// State is the daemon's verdict on an attempt.
type State int

const (
	// NotStarted: no claim and no live shim. Start a shim.
	NotStarted State = iota
	// Running: a shim holds shim.lock. Reattach.
	Running
	// Exited: exit.json is present. Record the exit.
	Exited
	// Lost: claimed, but no shim holds the lock and there is no exit.json:
	// the shim died. Signal nothing; wait while ChildLockHeld.
	Lost
)

// String names the state.
func (s State) String() string {
	switch s {
	case NotStarted:
		return "not started"
	case Running:
		return "running"
	case Exited:
		return "exited"
	case Lost:
		return "lost"
	}
	return fmt.Sprintf("State(%d)", int(s))
}

// Verdict is what Probe found.
type Verdict struct {
	State State
	// Exit is the content of exit.json when State is Exited.
	Exit *Exit
	// ChildLockHeld is set when State is Lost and child.lock is still
	// held: something started by the attempt is still running, so the
	// caller should wait before resuming. It is a hint, never proof of
	// which process.
	ChildLockHeld bool
}

// Probe decides from the files and locks in attemptDir whether its child is
// running, finished or lost (appendix E of docs/design.md). It never trusts
// a PID, never signals anything, and never creates a file. Its lock probes
// take a shared lock for an instant only; a shim that is starting retries
// past them.
func Probe(attemptDir string) (Verdict, error) {
	if e, err := readExitFile(attemptDir); err != nil || e != nil {
		return Verdict{State: Exited, Exit: e}, err
	}
	// Look for the claim before the lock. The shim locks before it claims,
	// so a claim seen here and a free lock seen next mean a dead shim.
	claimed, err := present(filepath.Join(attemptDir, StartedFile))
	if err != nil {
		return Verdict{}, err
	}
	held, err := lockHeld(filepath.Join(attemptDir, ShimLockFile))
	if err != nil {
		return Verdict{}, err
	}
	if held {
		return Verdict{State: Running}, nil
	}
	// The shim writes exit.json before it lets go of the lock: it may have
	// finished between the first look and the lock probe.
	if e, err := readExitFile(attemptDir); err != nil || e != nil {
		return Verdict{State: Exited, Exit: e}, err
	}
	if !claimed {
		// A claim that appeared since the first look belongs to a shim
		// that took the lock after the probe: call it running, and let
		// the next probe see it as it is.
		if now, err := present(filepath.Join(attemptDir, StartedFile)); err != nil || now {
			return Verdict{State: Running}, err
		}
		return Verdict{State: NotStarted}, nil
	}
	childHeld, err := lockHeld(filepath.Join(attemptDir, ChildLockFile))
	if err != nil {
		return Verdict{}, err
	}
	return Verdict{State: Lost, ChildLockHeld: childHeld}, nil
}

// readExitFile returns the attempt's exit.json, or nil if there is none.
func readExitFile(attemptDir string) (*Exit, error) {
	var e Exit
	err := ReadJSON(filepath.Join(attemptDir, ExitFile), &e)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// present reports whether path exists.
func present(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("shim: %w", err)
	}
	return true, nil
}

// RequestCancel asks the attempt's shim to stop its child by creating the
// cancel file and flushing it to disk. The shim notices within 200 ms.
// Asking twice is harmless.
func RequestCancel(attemptDir string) error {
	f, err := os.OpenFile(filepath.Join(attemptDir, CancelFile), os.O_WRONLY|os.O_CREATE|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("shim: requesting cancel: %w", err)
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("shim: requesting cancel: %w", err)
	}
	return syncDir(attemptDir)
}
