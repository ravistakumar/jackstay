package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/internal/shim"
)

// LogFile is the file under the data directory a spawned daemon's output is
// appended to, whether the CLI or a shim started it.
const LogFile = shim.DaemonLogFile

// LocksDir is where the per-repository locks are (gitws.LockRepo): the
// daemon's worktree effects and `jackstay clean` take them.
func LocksDir(home string) string { return filepath.Join(home, "locks") }

// ErrFile is the file under the data directory where a daemon whose start
// failed writes why.
const ErrFile = "daemon.err"

// ensurePoll is how often Ensure looks for the lock.
const ensurePoll = 20 * time.Millisecond

// onSpawn, if set, is told about every process spawn starts. Tests use it to
// reap them.
var onSpawn func(home string, p *os.Process)

// process is a daemon process this one started.
type process struct {
	proc *os.Process
	done chan struct{}    // closed once the process has exited and been reaped
	ps   *os.ProcessState // how it ended; read only after done is closed
}

// Spawn starts `exe daemon` for the data directory home, detached: in a
// session of its own, with / as its working directory, stdin from /dev/null,
// stdout and stderr appended to home/daemon.log, and JACKSTAY_HOME set to
// home in an environment otherwise inherited from this process. It does not
// wait for the daemon; a goroutine reaps it if it exits while this process
// is still alive. The shim's self-healing does the same with its own code.
func Spawn(exe, home string) error {
	_, err := spawn(exe, home, nil)
	return err
}

// spawn is Spawn with extra environment, returning the process.
func spawn(exe, home string, extra []string) (*process, error) {
	home, err := filepath.Abs(home)
	if err != nil {
		return nil, fmt.Errorf("daemon: starting a daemon: %w", err)
	}
	if strings.Contains(exe, "/") && !filepath.IsAbs(exe) {
		// The daemon starts in /, where a relative path means nothing.
		if exe, err = filepath.Abs(exe); err != nil {
			return nil, fmt.Errorf("daemon: starting a daemon: %w", err)
		}
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, fmt.Errorf("daemon: starting a daemon: %w", err)
	}
	logf, err := os.OpenFile(filepath.Join(home, LogFile), os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("daemon: starting a daemon: %w", err)
	}
	defer logf.Close()

	env := make([]string, 0, len(os.Environ())+len(extra)+1)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "JACKSTAY_HOME=") {
			env = append(env, kv)
		}
	}
	env = append(env, extra...)
	env = append(env, "JACKSTAY_HOME="+home)

	cmd := exec.Command(exe, "daemon")
	cmd.Dir = "/"
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = logf, logf // nil Stdin is /dev/null
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("daemon: starting %s daemon: %w", exe, err)
	}
	p := &process{proc: cmd.Process, done: make(chan struct{})}
	if onSpawn != nil {
		onSpawn(home, cmd.Process)
	}
	go func() {
		cmd.Wait()
		p.ps = cmd.ProcessState
		close(p.done)
	}()
	return p, nil
}

// Ensure makes sure a daemon runs for home and has finished starting. It
// returns false at once if a daemon holds the lock and says it is ready
// (journal.LockInfo.Ready). A daemon that holds the lock but is still
// starting is waited for. When the lock is free it spawns `exe daemon` (see
// Spawn) and waits until a daemon holds the lock and is ready, returning true.
//
// Holding the lock is not enough: a daemon takes it before it reads its
// ledger, and lets go if that fails. Ensure returns an error, with started
// true if it spawned a daemon, if a new daemon.err appears (the error
// carries its text), if the daemon it spawned exits before one is ready, or
// when ctx ends.
//
// Ensure neither clears nor obeys the `stopped` and daemon.err markers: a
// command that needs the daemon clears them first. A daemon.err already
// there before Ensure began is not taken for a new daemon's.
func Ensure(ctx context.Context, exe, home string) (started bool, err error) {
	errPath := filepath.Join(home, ErrFile)
	before, _ := os.Stat(errPath)
	var p *process
	tick := time.NewTicker(ensurePoll)
	defer tick.Stop()
	for {
		held, info, err := journal.ProbeLock(home)
		if err != nil {
			return p != nil, fmt.Errorf("daemon: %w", err)
		}
		if held && info.Ready {
			return p != nil, nil
		}
		if msg, ok := newErrFile(errPath, before); ok {
			return p != nil, fmt.Errorf("daemon: the daemon could not start: %s", msg)
		}
		if !held && p == nil {
			if p, err = spawn(exe, home, nil); err != nil {
				return false, err
			}
		}
		var done <-chan struct{}
		if p != nil {
			done = p.done
		}
		select {
		case <-done:
			// Look once more: it may have exited because another daemon
			// won the lock, or after writing daemon.err.
			if held, info, err := journal.ProbeLock(home); err == nil && held {
				if info.Ready {
					return true, nil
				}
				p = nil // another daemon is starting: wait for it
				continue
			}
			if msg, ok := newErrFile(errPath, before); ok {
				return true, fmt.Errorf("daemon: the daemon could not start: %s", msg)
			}
			return true, fmt.Errorf("daemon: %s daemon exited (%v) without starting; see %s",
				exe, p.ps, filepath.Join(home, LogFile))
		case <-ctx.Done():
			return p != nil, fmt.Errorf("daemon: waiting for the daemon to start: %w", ctx.Err())
		case <-tick.C:
		}
	}
}

// newErrFile returns the text of the daemon.err at path if it is not the
// file before was (nil: there was none).
func newErrFile(path string, before fs.FileInfo) (string, bool) {
	now, err := os.Stat(path)
	if err != nil || (before != nil && os.SameFile(before, now) && now.ModTime().Equal(before.ModTime())) {
		return "", false
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false
	}
	return strings.TrimSpace(string(b)), true
}
