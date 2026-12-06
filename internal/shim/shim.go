package shim

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/ravistakumar/jackstay/internal/failpoint"
	"github.com/ravistakumar/jackstay/internal/journal"
)

// fpAfterFork is hit right after the child starts, before child.json is
// written.
var fpAfterFork = failpoint.Declare("attempt.spawn.after_fork")

const (
	// pollInterval is how often the shim looks for the cancel file and the
	// wall-clock limit, and moves the stop ladder on.
	pollInterval = 200 * time.Millisecond
	// daemonCheckInterval is how often the shim checks the daemon's lock.
	daemonCheckInterval = 3 * time.Second
	// daemonBackoffMin and daemonBackoffMax bound the wait between two
	// attempts to start the daemon.
	daemonBackoffMin = 5 * time.Second
	daemonBackoffMax = 5 * time.Minute
)

// nextBackoff doubles d up to daemonBackoffMax.
func nextBackoff(d time.Duration) time.Duration {
	return min(2*d, daemonBackoffMax)
}

// Run is the body of `jackstay shim <attemptDir>`: it supervises the child
// that attemptDir/launch.json describes and returns the process exit code.
//
// In order, it takes shim.lock (returning 0 at once if another shim holds
// it), claims the attempt by creating started.json (returning 0 at once if
// it was already claimed: an attempt is never started twice), takes
// child.lock, starts the child with the log files as its stdio and child.lock
// as descriptor 3, and writes child.json. While the child runs it watches
// for the cancel file and the wall-clock limit and keeps the daemon alive.
// When the child exits it kills what is left of the child's process group
// and writes exit.json. A child that cannot be started gets an exit.json
// with exit code -1 and the error. So does a child whose attempt was
// cancelled before it started: the shim then never starts it, and exit.json
// has the error "cancelled before start" and cancel.requested set.
//
// Run returns 0 once exit.json is written or the attempt turns out to be
// someone else's, and 1 if it could not do its job; its own errors go to
// shim.log.
func Run(attemptDir string) int {
	dir, err := filepath.Abs(attemptDir)
	if err != nil {
		return 1
	}
	s := &shim{dir: dir}
	return s.run()
}

type shim struct {
	dir    string
	launch Launch
}

func (s *shim) path(name string) string { return filepath.Join(s.dir, name) }

// logf appends a line to shim.log. Errors writing it are dropped: there is
// nowhere else to report them.
func (s *shim) logf(format string, args ...any) {
	f, err := os.OpenFile(s.path(ShimLogFile), os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s shim[%d]: %s\n", time.Now().UTC().Format(time.RFC3339Nano), os.Getpid(), fmt.Sprintf(format, args...))
}

func (s *shim) run() int {
	// os.OpenFile sets O_CLOEXEC: no child inherits shim.lock.
	lock, err := os.OpenFile(s.path(ShimLockFile), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		s.logf("opening %s: %v", ShimLockFile, err)
		return 1
	}
	defer lock.Close() // keeps the lock held for the life of the shim
	if err := lockExclusive(lock); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return 0 // another shim owns the attempt
		}
		s.logf("locking %s: %v", ShimLockFile, err)
		return 1
	}

	launchErr := ReadJSON(s.path(LaunchFile), &s.launch)
	if launchErr == nil {
		launchErr = validate(s.launch)
	}
	err = claim(s.dir, Started{
		V:          Version,
		Attempt:    s.launch.Attempt,
		ShimPID:    os.Getpid(),
		ArgvSHA256: argvSHA256(s.launch.Argv),
	})
	if errors.Is(err, errClaimed) {
		return 0
	}
	if err != nil {
		s.logf("%v", err)
		return 1
	}
	if launchErr != nil {
		return s.finish(s.spawnFailure(launchErr))
	}
	return s.supervise()
}

// validate checks the parts of l that the shim relies on.
func validate(l Launch) error {
	switch {
	case len(l.Argv) == 0 || l.Argv[0] == "":
		return errors.New("shim: launch.json has no argv")
	case l.Interrupt != "" && l.Interrupt != "INT" && l.Interrupt != "TERM":
		return fmt.Errorf("shim: launch.json interrupt %q is not INT or TERM", l.Interrupt)
	case l.GraceMS[0] < 0 || l.GraceMS[1] < 0 || l.MaxWallMS < 0:
		return errors.New("shim: launch.json has a negative grace_ms or max_wall_ms")
	case l.Stdin != "" && !filepath.IsLocal(l.Stdin):
		return fmt.Errorf("shim: launch.json stdin %q is not a name inside the attempt directory", l.Stdin)
	}
	return nil
}

// supervise starts the child, watches it until it exits and records the
// exit.
func (s *shim) supervise() int {
	l := s.launch

	// The child inherits child.lock as descriptor 3 (ExtraFiles clears
	// close-on-exec on the child's copy only), so the lock stays held while
	// the shim, the child or any descendant that kept the descriptor lives.
	childLock, err := os.OpenFile(s.path(ChildLockFile), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return s.finish(s.spawnFailure(fmt.Errorf("shim: opening %s: %w", ChildLockFile, err)))
	}
	defer childLock.Close()
	if err := lockExclusive(childLock); err != nil {
		return s.finish(s.spawnFailure(fmt.Errorf("shim: locking %s: %w", ChildLockFile, err)))
	}
	stdout, err := openLog(s.path(StdoutFile))
	if err != nil {
		return s.finish(s.spawnFailure(err))
	}
	defer stdout.Close()
	stderr, err := openLog(s.path(StderrFile))
	if err != nil {
		return s.finish(s.spawnFailure(err))
	}
	defer stderr.Close()

	cmd := &exec.Cmd{
		Args:        l.Argv,
		Dir:         l.Cwd,
		Stdout:      stdout,
		Stderr:      stderr,
		ExtraFiles:  []*os.File{childLock},
		SysProcAttr: &syscall.SysProcAttr{Setpgid: true},
	}
	if cmd.Dir == "" {
		cmd.Dir = s.dir
	}
	if l.Stdin != "" { // otherwise os/exec gives the child /dev/null
		stdin, err := os.Open(s.path(l.Stdin))
		if err != nil {
			return s.finish(s.spawnFailure(fmt.Errorf("shim: opening stdin: %w", err)))
		}
		defer stdin.Close()
		cmd.Stdin = stdin
	}
	if cmd.Env, err = childEnv(l, s.dir); err != nil {
		return s.finish(s.spawnFailure(err))
	}
	if cmd.Path, err = lookPath(l.Argv[0], cmd.Env, cmd.Dir); err != nil {
		return s.finish(s.spawnFailure(err))
	}
	// A cancel that came before the child started means it never starts.
	// Checked as late as possible; a cancel after this point stops the
	// running child through the ladder instead.
	if s.cancelRequested() {
		return s.finish(s.spawnFailure(errCancelledBeforeStart))
	}
	if err := cmd.Start(); err != nil {
		return s.finish(s.spawnFailure(fmt.Errorf("shim: starting %s: %w", l.Argv[0], err)))
	}
	startedAt := time.Now()
	pgid := cmd.Process.Pid // Setpgid makes the child its group's leader

	// A shim that panics tears its child down first: nobody else may
	// signal it.
	defer func() {
		if r := recover(); r != nil {
			syscall.Kill(-pgid, syscall.SIGKILL)
			panic(r)
		}
	}()
	fpAfterFork.Hit()

	done := make(chan struct{})
	var waitErr error
	go func() {
		// The exit status is read from cmd.ProcessState; waitErr matters
		// only when Wait failed and left that nil.
		waitErr = cmd.Wait()
		close(done)
	}()
	if err := WriteJSONAtomic(s.dir, ChildFile, Child{ChildPID: cmd.Process.Pid, PGID: pgid}); err != nil {
		s.logf("%v", err)
	}

	s.watch(cmd.Process, pgid, startedAt, done)

	// Sweep what is left of the child's process group. ESRCH (nothing
	// left) and EPERM (macOS, when only zombies are left) are expected.
	//
	// The leader has been reaped, so pgid could in principle name a new
	// group by now. That race is harmless: a process group id cannot be
	// reused while any member of the group is alive, so if the sweep has
	// something to kill, pgid still names the child's group; pgid can only
	// have been recycled when the group is empty and the sweep has nothing
	// to do.
	syscall.Kill(-pgid, syscall.SIGKILL)

	e := exitRecord(cmd.ProcessState, waitErr)
	if fi, err := stdout.Stat(); err == nil {
		e.StdoutBytes = fi.Size()
	} else {
		s.logf("stat %s: %v", StdoutFile, err)
	}
	e.Cancel.Requested = s.cancelRequested()
	return s.finish(e)
}

// watch waits for done, the child's exit, running the stop ladder when the
// cancel file appears or the wall-clock limit passes, and keeping the daemon
// alive meanwhile.
func (s *shim) watch(child *os.Process, pgid int, startedAt time.Time, done <-chan struct{}) {
	l := s.launch
	interrupt := syscall.SIGINT
	if l.Interrupt == "TERM" {
		interrupt = syscall.SIGTERM
	}
	maxWall := time.Duration(l.MaxWallMS) * time.Millisecond
	grace := [2]time.Duration{
		time.Duration(l.GraceMS[0]) * time.Millisecond,
		time.Duration(l.GraceMS[1]) * time.Millisecond,
	}

	daemon := daemonWatch{home: l.Home, logf: s.logf}
	daemon.check(time.Now())

	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	step := 0 // 0 none sent, 1 interrupt sent, 2 TERM sent, 3 KILL sent
	var next time.Time
	for {
		select {
		case <-done:
			return
		case <-tick.C:
		}
		now := time.Now()
		switch {
		case step == 0:
			if s.cancelRequested() || (maxWall > 0 && now.Sub(startedAt) >= maxWall) {
				// The interrupt goes to the child alone, as a terminal's
				// ^C would reach a foreground agent; the rest of the
				// ladder goes to the whole group.
				child.Signal(interrupt)
				step, next = 1, now.Add(grace[0])
			}
		case step == 1 && !now.Before(next):
			syscall.Kill(-pgid, syscall.SIGTERM)
			step, next = 2, now.Add(grace[1])
		case step == 2 && !now.Before(next):
			syscall.Kill(-pgid, syscall.SIGKILL)
			step = 3
		}
		daemon.check(now)
	}
}

// errCancelledBeforeStart is the exit.json error of an attempt cancelled
// before its child started.
var errCancelledBeforeStart = errors.New("cancelled before start")

// exitRecord is the exit record of a child whose Wait gave ps and waitErr.
// If Wait failed without a process state, the exit status is unknown: the
// record has exit code -1 and the error.
func exitRecord(ps *os.ProcessState, waitErr error) Exit {
	e := Exit{V: Version, EndedAt: time.Now().UTC()}
	if ps == nil {
		e.ExitCode = -1
		if waitErr == nil {
			waitErr = errors.New("no process state")
		}
		e.Error = fmt.Sprintf("shim: waiting for the child: %v", waitErr)
		return e
	}
	switch ws, ok := ps.Sys().(syscall.WaitStatus); {
	case ok && ws.Signaled():
		e.Signal = signalName(ws.Signal())
		e.ExitCode = 128 + int(ws.Signal())
	default:
		e.ExitCode = ps.ExitCode()
	}
	return e
}

// cancelRequested reports whether the cancel file exists.
func (s *shim) cancelRequested() bool {
	_, err := os.Lstat(s.path(CancelFile))
	return err == nil
}

// spawnFailure is the exit record of a child that could not be started.
func (s *shim) spawnFailure(err error) Exit {
	e := Exit{V: Version, ExitCode: -1, EndedAt: time.Now().UTC(), Error: err.Error()}
	if fi, err := os.Stat(s.path(StdoutFile)); err == nil {
		e.StdoutBytes = fi.Size()
	}
	e.Cancel.Requested = s.cancelRequested()
	return e
}

// finish writes exit.json and returns the shim's exit code.
func (s *shim) finish(e Exit) int {
	if err := WriteJSONAtomic(s.dir, ExitFile, e); err != nil {
		s.logf("%v", err)
		return 1
	}
	return 0
}

// openLog opens one of the child's output files for appending.
func openLog(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("shim: opening %s: %w", filepath.Base(path), err)
	}
	return f, nil
}

// daemonWatch restarts the daemon when its lock is free, unless a marker in
// the data directory says not to, backing off between attempts.
type daemonWatch struct {
	home      string
	logf      func(string, ...any)
	nextCheck time.Time
	nextStart time.Time
	backoff   time.Duration
}

func (d *daemonWatch) check(now time.Time) {
	if d.home == "" || now.Before(d.nextCheck) {
		return
	}
	d.nextCheck = now.Add(daemonCheckInterval)
	held, _, err := journal.ProbeLock(d.home)
	if err != nil {
		d.logf("%v", err)
		return
	}
	if held {
		d.backoff, d.nextStart = 0, time.Time{}
		return
	}
	if marker(filepath.Join(d.home, "stopped")) || marker(filepath.Join(d.home, "daemon.err")) {
		return
	}
	if now.Before(d.nextStart) {
		return
	}
	if d.backoff == 0 {
		d.backoff = daemonBackoffMin
	}
	if err := StartDaemon(d.home); err != nil {
		d.logf("%v", err)
	}
	d.nextStart = now.Add(d.backoff)
	d.backoff = nextBackoff(d.backoff)
}

// marker reports whether path exists. When it cannot tell, it says yes, so
// that a shim errs towards not starting a daemon.
func marker(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, fs.ErrNotExist)
}
