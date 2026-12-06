package cli

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/ravistakumar/jackstay/daemon"
	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/internal/mailbox"
)

// cancelCmd is `jackstay cancel`.
func cancelCmd(c *cmd, args []string) int {
	fs := c.flags()
	reason := fs.String("reason", "", "")
	pos, err := c.parse(fs, args)
	if err != nil || len(pos) != 1 {
		return c.usage("name one run")
	}
	run := c.runID(pos[0])
	_, reply, code := c.send(engine.CmdRunCancel, run, engine.CancelArgs{Reason: *reason})
	if reply == nil {
		return code
	}
	if !reply.OK {
		return c.rejected(reply)
	}
	c.out("cancel requested for %s", run)
	return ExitOK
}

// retryCmd is `jackstay retry [--fresh] <run> [stage]`. The stage may also
// be given as --stage. --fresh keeps the failed tree under
// refs/jackstay/<run>/failed/<attempt>, resets the worktree to where the
// stage starts, and starts an agent stage in a new session.
func retryCmd(c *cmd, args []string) int {
	fs := c.flags()
	stage := fs.String("stage", "", "")
	fresh := fs.Bool("fresh", false, "")
	pos, err := c.parse(fs, args)
	switch {
	case err != nil:
		return c.usage("%v", err)
	case len(pos) == 2 && *stage == "":
		*stage = pos[1]
	case len(pos) != 1:
		return c.usage("name one run, and at most one stage")
	}
	run := c.runID(pos[0])
	_, reply, code := c.send(engine.CmdRunRetry, run, engine.RetryArgs{Stage: *stage, Fresh: *fresh})
	if reply == nil {
		return code
	}
	if !reply.OK {
		return c.rejected(reply)
	}
	if *fresh {
		c.out("retried %s (fresh)", run)
	} else {
		c.out("retried %s", run)
	}
	return ExitOK
}

// runID returns the ID of the run arg names in the ledger, or arg itself
// when the ledger does not know it (the daemon then rejects the command).
func (c *cmd) runID(arg string) string {
	if l, err := readLedger(c.env.Home); err == nil {
		if lr, err := l.resolve(arg); err == nil {
			return lr.ID
		}
	}
	return arg
}

// upCmd is `jackstay up`: clear the markers and make sure a daemon runs.
func upCmd(c *cmd, args []string) int {
	if pos, err := c.parse(c.flags(), args); err != nil || len(pos) != 0 {
		return c.usage("%v", orExtra(err, pos))
	}
	if err := clearMarkers(c.env.Home); err != nil {
		return c.fail("%v", err)
	}
	if err := os.MkdirAll(c.env.Home, 0o700); err != nil {
		return c.fail("%v", err)
	}
	ctx, cancel := contextFor(c.env.Wait)
	defer cancel()
	started, err := daemon.Ensure(ctx, c.env.Exe, c.env.Home)
	if err != nil {
		return c.fail("%v", err)
	}
	_, info, _ := journal.ProbeLock(c.env.Home)
	if started {
		c.out("daemon running (pid %d), started", info.PID)
	} else {
		c.out("daemon running (pid %d), already running", info.PID)
	}
	return ExitOK
}

// downCmd is `jackstay down`: write `stopped` so shims do not restart the
// daemon, ask the daemon to stop, and wait for its lock to be free. A
// daemon.stop is sent only while a daemon holds the lock, and one left in
// the inbox once the lock is free is removed, so it cannot stop the next
// daemon.
func downCmd(c *cmd, args []string) int {
	if pos, err := c.parse(c.flags(), args); err != nil || len(pos) != 0 {
		return c.usage("%v", orExtra(err, pos))
	}
	if err := os.MkdirAll(c.env.Home, 0o700); err != nil {
		return c.fail("%v", err)
	}
	if err := writeStopped(c.env.Home); err != nil {
		return c.fail("%v", err)
	}
	held, _, err := journal.ProbeLock(c.env.Home)
	if err != nil {
		return c.fail("%v", err)
	}
	if !held {
		c.out("daemon not running; it stays stopped until the next command")
		return ExitOK
	}
	m, err := mailbox.NewCommand(engine.CmdDaemonStop, "", nil, c.env.Wait)
	if err == nil {
		err = mailbox.Send(c.env.Home, m)
	}
	if err != nil {
		return c.fail("%v", err)
	}
	deadline := time.Now().Add(c.env.Wait)
	for {
		held, _, err := journal.ProbeLock(c.env.Home)
		if err == nil && !held {
			break
		}
		if time.Now().After(deadline) {
			return c.fail("the daemon still holds %s after %s; command %s is queued",
				filepath.Join(c.env.Home, "daemon.lock"), c.env.Wait, m.ID)
		}
		time.Sleep(replyPoll)
	}
	// The daemon may have gone idle before reading it.
	if err := mailbox.Inbox(c.env.Home).Remove(m.ID + ".json"); err != nil && !errors.Is(err, os.ErrNotExist) {
		c.note("removing the unread stop command: %v", err)
	}
	c.out("daemon stopped; it stays stopped until the next command")
	return ExitOK
}

// writeStopped writes the `stopped` marker durably.
func writeStopped(home string) error {
	p := filepath.Join(home, StoppedFile)
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return journal.SyncDir(home)
}
