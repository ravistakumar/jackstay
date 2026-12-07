package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/engine/effects"
	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/gitws"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/internal/mailbox"
	"github.com/ravistakumar/jackstay/internal/supervisor"
)

// Defaults for Options.
const (
	DefaultPoll      = 250 * time.Millisecond
	DefaultIdleAfter = 60 * time.Second
)

// Options configure Run.
type Options struct {
	// Home is the data directory. Required; made absolute.
	Home string
	// Exe is the jackstay binary shims are started from; it defaults to
	// os.Executable.
	Exe string
	// Version is recorded in daemon.started and daemon.lock.
	Version string
	// Poll is how often the inbox is read; DefaultPoll if zero.
	Poll time.Duration
	// IdleAfter is how long the daemon stays with nothing to do before it
	// exits; DefaultIdleAfter if zero.
	IdleAfter time.Duration
	// NoSync skips the journals' fsyncs. Tests only.
	NoSync bool
	// Now is the journals' and the engine's clock; time.Now if nil.
	Now func() time.Time
	// Logf logs; log.Printf if nil.
	Logf func(string, ...any)
	// Retry is the engine's wait before the next attempt of an agent stage
	// (engine.Options.Retry); the defaults if zero. Tests shorten it.
	Retry engine.RetryPolicy
	// Runners, if not nil, makes the runner of each agent attempt by the
	// runner's name, in place of the real ones (supervisor.Options.Runners).
	// Tests only: the end-to-end tests run the default workflow's claude
	// and codex agents as the scripted fake agent this way.
	Runners map[string]supervisor.RunnerFor
	// ProgressEvery is the shortest time between two attempt.progress
	// records of one attempt (supervisor.Options.ProgressEvery); the
	// supervisor's default if zero. Tests only: the crash suite, which
	// counts journal writes, makes it long so that none comes in between.
	ProgressEvery time.Duration

	// ownerUID, if not zero, stands in for os.Getuid as the only user whose
	// command files are acted on. Tests only.
	ownerUID uint32
}

// Run is the daemon: it opens the data directory (taking the lock), starts
// the engine over the run journals with the shim supervisor and the git
// effect executor, and handles the inbox until ctx ends, a daemon.stop is
// accepted, or it has been idle for IdleAfter. It then stops cleanly: the
// engine is closed, the ledger gets daemon.stopped and the lock is released;
// shims and their children are left running.
//
// If another daemon holds the lock, Run returns an error matching
// journal.ErrLocked. Any other failure to start is written to
// home/daemon.err and returned; a start that works removes daemon.err.
func Run(ctx context.Context, opt Options) error {
	if opt.Home == "" {
		return errors.New("daemon: no data directory")
	}
	home, err := filepath.Abs(opt.Home)
	if err != nil {
		return fmt.Errorf("daemon: %w", err)
	}
	if opt.Exe == "" {
		if opt.Exe, err = os.Executable(); err != nil {
			return startFailed(home, err)
		}
	}
	if opt.Poll <= 0 {
		opt.Poll = DefaultPoll
	}
	if opt.IdleAfter <= 0 {
		opt.IdleAfter = DefaultIdleAfter
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Logf == nil {
		opt.Logf = log.Printf
	}

	if err := checkHome(home); err != nil {
		return startFailed(home, err)
	}
	dir, err := journal.OpenDir(home, journal.DirOptions{Version: opt.Version, NoSync: opt.NoSync, Now: opt.Now})
	if errors.Is(err, journal.ErrLocked) {
		return fmt.Errorf("daemon: %w", err)
	}
	if err != nil {
		return startFailed(home, err)
	}
	eng, err := start(home, dir, opt)
	if err == nil {
		// daemon.err goes before the lock says ready, so that a caller
		// that sees a ready daemon never sees the last start's failure.
		if rerr := os.Remove(filepath.Join(home, ErrFile)); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			opt.Logf("daemon: removing %s: %v", ErrFile, rerr)
		}
		if err = dir.MarkReady(); err != nil {
			eng.Close()
		}
	}
	if err != nil {
		dir.Close(false)
		return startFailed(home, err)
	}
	opt.Logf("daemon: started (epoch %d, pid %d)", dir.Epoch(), os.Getpid())

	why, idle, failed := loop(ctx, home, eng, dir, opt)
	if failed != nil {
		// Fail closed: nothing more is journaled, not even daemon.stopped,
		// and shims are left running. The next daemon recovers from the
		// journals as they are on disk.
		err := fmt.Errorf("daemon: failing closed: a journal write failed: %w", failed)
		opt.Logf("%v", err)
		eng.Close()
		dir.Close(false)
		return err
	}
	opt.Logf("daemon: stopping: %s", why)
	eng.Close()
	if err := dir.Close(true); err != nil {
		return fmt.Errorf("daemon: stopping: %w", err)
	}
	if idle {
		// A command sent while this daemon was closing found the lock
		// held, so its sender started no daemon: start one for it.
		if inboxNonEmpty(mailbox.Inbox(home)) {
			opt.Logf("daemon: a command arrived while stopping; starting a new daemon")
			if err := Spawn(opt.Exe, home); err != nil {
				opt.Logf("%v", err)
			}
		}
	}
	return nil
}

// start checks git, makes the inbox and replies directories, sweeps the
// private git temp directory (a sweep that fails is logged, not fatal) and
// opens the engine.
func start(home string, dir *journal.Dir, opt Options) (*engine.Engine, error) {
	if err := gitws.CheckVersion(context.Background()); err != nil {
		return nil, err
	}
	for _, d := range []string{"inbox/tmp", "inbox/new", "replies"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o700); err != nil {
			return nil, err
		}
	}
	// Harness git's private GIT_DIRs: under the data dir, which no agent
	// may write, and emptied of what a killed daemon left there before any
	// effect runs. A sweep that fails is logged and the daemon goes on: a
	// directory left behind is harmless (each operation makes its own with
	// a fresh name), and a start that failed would write daemon.err, which
	// stops the shims restarting a daemon. A cause is RemoveAll racing a git
	// child of a killed daemon that is still writing in its directory.
	gitTemp := gitws.PrivateTempDir(home)
	if err := os.MkdirAll(gitTemp, 0o700); err != nil {
		return nil, err
	}
	if err := gitws.SweepPrivate(gitTemp); err != nil {
		opt.Logf("daemon: leftover private git directories stay: %v", err)
	}
	blobs := blob.New(home)
	sup := supervisor.New(supervisor.Options{Home: home, Exe: opt.Exe, Blobs: blobs, Logf: opt.Logf, Runners: opt.Runners,
		ProgressEvery: opt.ProgressEvery})
	return engine.Open(context.Background(), engine.Options{
		Store:      engine.NewDirStore(dir, home),
		Supervisor: sup,
		Effects:    effects.New(effects.Options{Blobs: blobs, GitTemp: gitTemp, Locks: LocksDir(home), Worktrees: filepath.Join(home, "worktrees"), Logf: opt.Logf}),
		Now:        opt.Now,
		Logf:       opt.Logf,
		Blobs:      blobs,
		Retry:      opt.Retry,
	})
}

// afterIdle, if set, runs once the daemon has decided to stop for
// idleness, before it closes. Tests use it.
var afterIdle func()

// loop handles the inbox until the daemon is to stop, and says why; idle
// reports that it stopped for idleness. failed, if not nil, is a journal
// write that failed: the daemon must stop at once without a clean close.
func loop(ctx context.Context, home string, eng *engine.Engine, dir *journal.Dir, opt Options) (why string, idle bool, failed error) {
	in := newInbox(ctx, home, eng, dir, blob.New(home), opt.Now, opt.Logf)
	if opt.ownerUID != 0 {
		in.owner = opt.ownerUID
	}
	tick := time.NewTicker(opt.Poll)
	defer tick.Stop()
	var idleSince time.Time
	for {
		pending, stop := in.poll()
		if err := journalFailed(in, eng, dir); err != nil {
			return "a journal write failed", false, err
		}
		if stop {
			break
		}
		in.removeSealedEnv()
		in.maybeSweep()
		if now := time.Now(); eng.Idle() && !pending {
			if idleSince.IsZero() {
				idleSince = now
			}
			if now.Sub(idleSince) >= opt.IdleAfter {
				// One last look before going: a command may have come
				// since the poll. If so, the next poll takes it and the
				// idle clock starts again: handling it can leave the
				// engine idle for a moment before its work is journaled.
				if finalLook(in.q) {
					idleSince = time.Time{}
				} else {
					if afterIdle != nil {
						afterIdle()
					}
					return fmt.Sprintf("idle for %s", opt.IdleAfter), true, nil
				}
			}
		} else {
			idleSince = time.Time{}
		}
		select {
		case <-ctx.Done():
			return "asked to stop", false, nil
		case <-eng.Stopping():
			return engine.CmdDaemonStop, false, nil
		case <-tick.C:
		}
	}
	select {
	case <-eng.Stopping():
		return engine.CmdDaemonStop, false, nil
	default:
		return "asked to stop", false, nil
	}
}

// journalFailed returns the error of a journal write that failed (design:
// a write error fails closed): one met while handling a command, the
// sticky failure of the ledger or of an open run's journal (which covers
// writes whose errors the engine only logs), or the one that poisoned an
// open run. A run poisoned for another reason (a record its state cannot
// fold) is left alone, as before.
func journalFailed(in *inbox, eng *engine.Engine, dir *journal.Dir) error {
	if in.failed != nil {
		return in.failed
	}
	if err := dir.Failed(); err != nil {
		return err
	}
	for _, run := range dir.Runs() {
		if err := eng.Poisoned(run); errors.Is(err, journal.ErrFailed) {
			return err
		}
	}
	return nil
}

// beforeFinalLook, if set, runs just before the last look at the inbox
// before going idle. Tests use it.
var beforeFinalLook func()

// finalLook is the last look at the inbox before going idle.
func finalLook(q mailbox.Queue) bool {
	if beforeFinalLook != nil {
		beforeFinalLook()
	}
	return inboxNonEmpty(q)
}

// inboxNonEmpty reports whether inbox/new lists anything.
func inboxNonEmpty(q mailbox.Queue) bool {
	names, err := q.List()
	return err == nil && len(names) > 0
}

// startFailed writes err to home/daemon.err, atomically, and returns it.
func startFailed(home string, err error) error {
	err = fmt.Errorf("daemon: starting: %w", err)
	tmp, werr := os.CreateTemp(home, "."+ErrFile+".tmp-*")
	if werr == nil {
		_, werr = tmp.WriteString(err.Error() + "\n")
		if werr == nil {
			werr = tmp.Sync()
		}
		if cerr := tmp.Close(); werr == nil {
			werr = cerr
		}
		if werr == nil {
			werr = os.Rename(tmp.Name(), filepath.Join(home, ErrFile))
		}
		if werr != nil {
			os.Remove(tmp.Name())
		} else {
			journal.SyncDir(home)
		}
	}
	if werr != nil {
		return errors.Join(err, fmt.Errorf("daemon: writing %s: %w", ErrFile, werr))
	}
	return err
}

// Main is `jackstay daemon`: it runs the daemon for the data directory named
// by JACKSTAY_HOME (default ~/.jackstay), with this executable for shims,
// until SIGINT or SIGTERM, a daemon.stop or idleness, logging to stderr. It
// returns the exit code: 0 after a clean stop or when a daemon is already
// running, 1 on an error. Of test, only Retry, Runners, Now and
// ProgressEvery are used: zero (the defaults) except in a test binary that
// re-executes itself as the daemon, shortens the waits, swaps runners,
// moves the clock or spaces progress records out.
func Main(version string, stderr io.Writer, test Options) int {
	logger := log.New(stderr, "", log.LstdFlags|log.Lmicroseconds)
	home := os.Getenv("JACKSTAY_HOME")
	if home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			logger.Printf("jackstay daemon: no data directory: %v", err)
			return 1
		}
		home = filepath.Join(h, ".jackstay")
	}
	exe, err := os.Executable()
	if err != nil {
		logger.Printf("jackstay daemon: %v", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err = Run(ctx, Options{Home: home, Exe: exe, Version: version, Logf: logger.Printf, Retry: test.Retry, Runners: test.Runners, Now: test.Now,
		ProgressEvery: test.ProgressEvery})
	switch {
	case errors.Is(err, journal.ErrLocked):
		_, info, _ := journal.ProbeLock(home)
		logger.Printf("jackstay daemon: already running (pid %d)", info.PID)
		return 0
	case err != nil:
		logger.Printf("jackstay daemon: %v", err)
		return 1
	}
	return 0
}
