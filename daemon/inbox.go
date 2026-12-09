package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/gitws"
	"github.com/ravistakumar/jackstay/internal/id"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/internal/mailbox"
	"github.com/ravistakumar/jackstay/internal/supervisor"
)

// Tuning of the inbox's housekeeping. Variables, so tests can change them;
// each Run copies them when it starts.
var (
	// sweepEvery is how often the sweeper runs.
	sweepEvery = time.Minute
	// stuckAfter is how long a file in inbox/new may keep two links before
	// it is quarantined.
	stuckAfter = 10 * time.Minute
	// maxReadFailures is how many times in a row an inbox file may fail to
	// be read, or inbox/new to be listed, before the daemon gives up on it.
	maxReadFailures = 10
)

// afterPrepare, if set, runs after a run.create has been prepared. Tests
// use it.
var afterPrepare func()

const (
	// halfPublishedAge is the age past which a staged file in inbox/tmp or
	// replies/.tmp is finished or discarded (design appendix I).
	halfPublishedAge = time.Minute
	// replyMaxAge is the age past which a reply is deleted.
	replyMaxAge = 24 * time.Hour
	// retryMin and retryMax bound the wait before a command answered
	// retry_later is tried again.
	retryMin = time.Second
	retryMax = time.Minute
)

// Reply codes the daemon itself uses, besides the engine's.
const (
	// CodeBadCommand is the code of a command file that could not be read
	// as a command, and of a run.create that cannot be made. The engine uses
	// it too.
	CodeBadCommand = "bad_command"
	// CodeRetryLater means the command could not be handled now and stays
	// in the inbox; the daemon tries it again with backoff.
	CodeRetryLater = "retry_later"
)

// maxVia is the longest via a command may name: it is recorded in every
// outcome, and a long one could make a record too large to journal.
const maxVia = 64

// commandTypes are the command types the inbox accepts.
var commandTypes = []string{
	engine.CmdRunCreate, engine.CmdGateDecide, engine.CmdRunCancel, engine.CmdRunRetry, engine.CmdDaemonStop,
}

// retry is the backoff of one inbox file.
type retry struct {
	next  time.Time
	delay time.Duration
}

// inbox handles the command files of one data directory. All of its methods
// run on one goroutine.
type inbox struct {
	ctx   context.Context
	home  string
	q     mailbox.Queue
	eng   *engine.Engine
	dir   *journal.Dir
	blobs *blob.Store
	now   func() time.Time
	logf  func(string, ...any)
	// owner is the only user whose command files are acted on: the
	// daemon's own.
	owner uint32

	sweepEvery, stuckAfter time.Duration
	maxReadFailures        int

	backoff   map[string]*retry    // file name -> when to try it again
	readFails map[string]int       // file name -> failed reads in a row
	twoLinks  map[string]time.Time // file name -> when it was first seen with two links
	lastSweep time.Time

	// listFails counts failed Lists of inbox/new in a row; listNext is
	// when to try again.
	listFails int
	listNext  retry

	// failed is set when a journal write failed while handling a command:
	// the daemon must fail closed (see journalFailed).
	failed error
}

func newInbox(ctx context.Context, home string, eng *engine.Engine, dir *journal.Dir, blobs *blob.Store, now func() time.Time, logf func(string, ...any)) *inbox {
	return &inbox{
		ctx: ctx, home: home, q: mailbox.Inbox(home), eng: eng, dir: dir, blobs: blobs, now: now, logf: logf,
		owner:      uint32(os.Getuid()),
		sweepEvery: sweepEvery, stuckAfter: stuckAfter, maxReadFailures: maxReadFailures,
		backoff: map[string]*retry{}, readFails: map[string]int{}, twoLinks: map[string]time.Time{},
	}
}

// poll handles every inbox file that is ready, in name order. pending
// reports whether inbox/new still holds anything; stop, that the daemon is
// to stop (a daemon.stop was accepted, or the engine is closed).
//
// A List that fails is tried again with backoff (1s doubling to 60s) and
// logged once per try. It counts as pending, so the daemon does not go idle
// over a passing failure, until maxReadFailures tries in a row have failed.
func (in *inbox) poll() (pending, stop bool) {
	if in.listFails > 0 && time.Now().Before(in.listNext.next) {
		return in.listFails < in.maxReadFailures, false
	}
	names, err := in.q.List()
	if err != nil {
		in.listFails++
		in.listNext.delay = nextDelay(in.listNext.delay)
		in.listNext.next = time.Now().Add(in.listNext.delay)
		in.logf("daemon: listing the inbox (failure %d, next try in %s): %v", in.listFails, in.listNext.delay, err)
		return in.listFails < in.maxReadFailures, false
	}
	in.listFails, in.listNext = 0, retry{}
	for n := range in.backoff {
		if !slices.Contains(names, n) {
			delete(in.backoff, n)
		}
	}
	for n := range in.readFails {
		if !slices.Contains(names, n) {
			delete(in.readFails, n)
		}
	}
	for n := range in.twoLinks {
		if !slices.Contains(names, n) {
			delete(in.twoLinks, n)
		}
	}
	for _, name := range names {
		if in.ctx.Err() != nil {
			return true, true
		}
		kept, stop := in.handle(name)
		pending = pending || kept
		if stop {
			return true, true
		}
	}
	return pending, false
}

// handle handles one inbox file. kept reports whether it is still there.
func (in *inbox) handle(name string) (kept, stop bool) {
	if r := in.backoff[name]; r != nil && time.Now().Before(r.next) {
		return true, false
	}
	msg, err := in.q.Read(name)
	switch {
	case err == nil:
		delete(in.twoLinks, name)
		delete(in.readFails, name)
	case errors.Is(err, mailbox.ErrNotReady):
		if _, ok := in.twoLinks[name]; !ok {
			in.twoLinks[name] = time.Now()
		}
		return true, false
	case errors.Is(err, fs.ErrNotExist):
		return false, false
	case errors.Is(err, mailbox.ErrTooLarge), errors.Is(err, mailbox.ErrBadName):
		return in.reject(name, err.Error(), true), false
	case errors.Is(err, mailbox.ErrNotRegular):
		return in.reject(name, err.Error(), false), false
	default:
		// Something the daemon does not know (a file it may not read, say):
		// try again with backoff, and give up on the file after a while.
		in.readFails[name]++
		n := in.readFails[name]
		in.logf("daemon: reading inbox file %s (failure %d): %v", name, n, err)
		if n >= in.maxReadFailures {
			delete(in.readFails, name)
			return in.reject(name, fmt.Sprintf("unreadable after %d tries: %v", n, err), true), false
		}
		in.delay(name)
		return true, false
	}

	// Only the daemon's own user may command it. checkHome keeps others
	// out of inbox/new; this also covers a file another user owns that
	// was put there some other way.
	if msg.UID != in.owner {
		return in.reject(name, fmt.Sprintf("the file is owned by uid %d; only uid %d may command this daemon", msg.UID, in.owner), true), false
	}
	c, reason := parseCommand(name, msg.Data)
	if reason != "" {
		// A run.create, or a body that cannot be told apart from one, may
		// hold environment values: its body is not kept.
		scrub := c.Type == "" || c.Type == engine.CmdRunCreate
		return in.reject(name, reason, scrub), false
	}
	return in.submit(name, c, msg.UID)
}

// parseCommand decodes an inbox file. reason says why it is not a command.
// c.Type is set whenever the body decodes, even when reason is not empty;
// after bad JSON c is zero.
func parseCommand(name string, data []byte) (c mailbox.Command, reason string) {
	jerr := json.Unmarshal(data, &c)
	if jerr != nil {
		c = mailbox.Command{}
	}
	want, ok := cmdIDOf(name)
	if !ok {
		return c, fmt.Sprintf("the file name %q is not cmd_<ULID>.json", name)
	}
	if jerr != nil {
		return c, fmt.Sprintf("bad JSON: %v", jerr)
	}
	if c.V != mailbox.Version {
		return c, fmt.Sprintf("unsupported version %d (want %d)", c.V, mailbox.Version)
	}
	if c.ID != want {
		return c, fmt.Sprintf("command ID %q does not match the file name %q", c.ID, name)
	}
	if !slices.Contains(commandTypes, c.Type) {
		return c, fmt.Sprintf("unknown command type %q", c.Type)
	}
	if len(c.Via) > maxVia {
		return c, fmt.Sprintf("via is %d bytes, over the limit of %d", len(c.Via), maxVia)
	}
	return c, ""
}

// cmdIDOf returns the command ID a file name stands for, if it is one.
func cmdIDOf(name string) (string, bool) {
	base, ok := strings.CutSuffix(name, ".json")
	if !ok {
		return "", false
	}
	if prefix, _, err := id.Parse(base); err != nil || prefix != "cmd" {
		return "", false
	}
	return base, true
}

// reject sets aside an inbox file that is not a command, answering
// bad_command first if its name is a command ID. Without scrub the file is
// moved to inbox/bad beside its .reason. With scrub its body, which may hold
// environment values, is not kept: the .reason is written and flushed in
// inbox/bad, then the file is unlinked from inbox/new and the directory
// flushed. A crash between the two leaves the file in inbox/new, to be
// rejected again. kept reports whether the file is still in inbox/new.
func (in *inbox) reject(name, reason string, scrub bool) bool {
	in.logf("daemon: inbox file %s is not a command: %s", name, reason)
	if cmdID, ok := cmdIDOf(name); ok {
		r := mailbox.Reply{ID: cmdID, Error: &mailbox.ReplyError{Code: CodeBadCommand, Message: reason}}
		if err := mailbox.WriteReply(in.home, r); err != nil {
			in.logf("daemon: replying to %s: %v", cmdID, err)
		}
	}
	src := filepath.Join(in.q.Dir, "new", name)
	fi, err := os.Lstat(src)
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	if !scrub || !fi.Mode().IsRegular() {
		if err := in.q.Quarantine(name, reason); err != nil {
			in.logf("daemon: quarantining inbox file %s: %v", name, err)
			return true
		}
		return false
	}
	if err := in.writeReason(name, reason+"\nbody deleted: it may hold environment values"); err != nil {
		in.logf("daemon: quarantining inbox file %s: %v", name, err)
		return true
	}
	if err := os.Remove(src); err != nil && !errors.Is(err, fs.ErrNotExist) {
		in.logf("daemon: deleting inbox file %s: %v", name, err)
		return true
	}
	if err := journal.SyncDir(filepath.Dir(src)); err != nil {
		in.logf("daemon: %v", err)
	}
	return false
}

// writeReason writes bad/<name>.reason, or bad/<name>.<n>.reason when that
// name is taken, as Queue.Quarantine names its files, and flushes it and
// bad/.
func (in *inbox) writeReason(name, reason string) error {
	bad := filepath.Join(in.q.Dir, "bad")
	if err := os.MkdirAll(bad, 0o700); err != nil {
		return err
	}
	for i := 0; i < 1000; i++ {
		p := filepath.Join(bad, name)
		if i > 0 {
			p += fmt.Sprintf(".%d", i)
		}
		_, err1 := os.Lstat(p)
		_, err2 := os.Lstat(p + ".reason")
		if !errors.Is(err1, fs.ErrNotExist) || !errors.Is(err2, fs.ErrNotExist) {
			continue
		}
		f, err := os.OpenFile(p+".reason", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		_, err = f.WriteString(reason + "\nquarantined at " + time.Now().UTC().Format(time.RFC3339) + "\n")
		if err == nil {
			err = f.Sync()
		}
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
		return journal.SyncDir(bad)
	}
	return fmt.Errorf("daemon: no free name for %s in %s", name, bad)
}

// submit hands a command to the engine and answers it.
func (in *inbox) submit(name string, c mailbox.Command, uid uint32) (kept, stop bool) {
	ec := engine.Command{
		ID: c.ID, Type: c.Type, Run: c.Run, Args: c.Args, At: c.At, NotAfter: c.NotAfter, Via: c.Via,
		Actor: journal.Actor{Kind: "human", Principal: fmt.Sprintf("uid:%d", uid), Auth: "file-owner"},
	}
	var invalid error
	var envPath string
	expired := !c.NotAfter.IsZero() && in.now().After(c.NotAfter)
	if c.Type == engine.CmdRunCreate && expired {
		// Not prepared: nothing is stored or written for it. The engine
		// checks NotAfter before it looks at the arguments, and rejects
		// it as expired in the ledger.
		ec.Args = json.RawMessage(`{}`)
	} else if c.Type == engine.CmdRunCreate {
		args, err := prepareCreate(in.home, in.blobs, c.ID, c.Args, !in.handledBefore(c.ID))
		if afterPrepare != nil {
			afterPrepare()
		}
		switch {
		case errors.Is(err, errInvalid):
			// Engine.Reject journals the refusal, with this reason, in the
			// ledger, which makes it durable and deduplicated.
			invalid = err
		case err != nil:
			in.retryLater(name, c.ID, err)
			return true, false
		default:
			ec.Args = args
			if run, err := engine.RunIDFor(c.ID); err == nil {
				envPath = filepath.Join(in.home, "runs", run, EnvFile)
			}
		}
	}

	if c.Type == engine.CmdRunRetry && invalid == nil {
		invalid = stragglerRefusal(in.home, c.Run)
	}
	if c.Type == engine.CmdRunRetry && invalid == nil {
		// Held until the retry is journaled (or refused) and answered:
		// jackstay clean takes the same lock before it checks the run and
		// removes its worktree, so the two never interleave.
		unlock, refusal, err := in.retryGuard(c.Run)
		if err != nil {
			in.retryLater(name, c.ID, err)
			return true, false
		}
		if unlock != nil {
			defer unlock()
		}
		invalid = refusal
	}

	var reply engine.Reply
	var err error
	if invalid != nil {
		reply, err = in.eng.Reject(in.ctx, ec, invalid.Error())
	} else {
		reply, err = in.eng.Submit(in.ctx, ec)
	}
	if err != nil {
		if errors.Is(err, engine.ErrClosed) || in.ctx.Err() != nil {
			return true, true
		}
		if errors.Is(err, journal.ErrFailed) {
			// The ledger (or the run's journal) can no longer be written:
			// the command stays in the inbox for the next daemon.
			in.failed = err
			return true, true
		}
		in.retryLater(name, c.ID, err)
		return true, false
	}
	if !reply.OK && envPath != "" {
		// No run was made, so nothing will remove its environment.
		if err := os.Remove(envPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			in.logf("daemon: removing %s: %v", envPath, err)
		}
	}
	r := mailbox.Reply{ID: reply.ID, OK: reply.OK, Result: reply.Result}
	if reply.Error != nil {
		r.Error = &mailbox.ReplyError{Code: reply.Error.Code, Message: reply.Error.Message}
	}
	mailbox.InboxAfterAppend.Hit()
	if err := mailbox.WriteReply(in.home, r); err != nil {
		// The outcome is journaled; the next try answers from it.
		in.retryLater(name, c.ID, err)
		return true, false
	}
	mailbox.InboxAfterReply.Hit()
	if err := in.q.Remove(name); err != nil {
		in.logf("daemon: removing inbox file %s: %v", name, err)
		return true, false
	}
	delete(in.backoff, name)
	if c.Type == engine.CmdDaemonStop {
		select {
		case <-in.eng.Stopping():
			return false, true
		default:
		}
	}
	return false, false
}

// retryLater answers a command that could not be handled now with
// retry_later and sets when its file is tried again: 1s after the first
// failure, doubling to 60s.
func (in *inbox) retryLater(name, cmdID string, cause error) {
	r := in.delay(name)
	in.logf("daemon: command %s: retry_later %s: %v (next try in %s)", name, cmdID, cause, r.delay)
	reply := mailbox.Reply{ID: cmdID, Error: &mailbox.ReplyError{Code: CodeRetryLater, Message: cause.Error()}}
	if err := mailbox.WriteReply(in.home, reply); err != nil {
		in.logf("daemon: replying to %s: %v", cmdID, err)
	}
}

// delay sets when the file called name is tried again: 1s after its first
// failure, doubling to 60s.
func (in *inbox) delay(name string) *retry {
	r := in.backoff[name]
	if r == nil {
		r = &retry{}
		in.backoff[name] = r
	}
	r.delay = nextDelay(r.delay)
	r.next = time.Now().Add(r.delay)
	return r
}

// nextDelay is the backoff after d: retryMin first, then doubling to
// retryMax.
func nextDelay(d time.Duration) time.Duration {
	if d == 0 {
		return retryMin
	}
	return min(2*d, retryMax)
}

// handledBefore reports whether the run.create cmdID was handled by an
// earlier delivery: its run exists, or the ledger answered it.
func (in *inbox) handledBefore(cmdID string) bool {
	run, err := engine.RunIDFor(cmdID)
	if err != nil {
		return false
	}
	errStop := errors.New("stop")
	if err := in.dir.ReadRun(run, func(journal.Record) error { return errStop }); errors.Is(err, errStop) {
		return true
	}
	found := false
	cause := "cmd:" + cmdID
	journal.ReadFile(filepath.Join(in.home, "ledger.log"), journal.ZeroHash, func(r journal.Record) error {
		if r.Cause == cause {
			found = true
			return errStop
		}
		return nil
	})
	return found
}

// maybeSweep runs the sweeper if it is due.
func (in *inbox) maybeSweep() {
	now := time.Now()
	if !in.lastSweep.IsZero() && now.Sub(in.lastSweep) < in.sweepEvery {
		return
	}
	in.lastSweep = now
	if err := in.q.Sweep(halfPublishedAge); err != nil {
		in.logf("daemon: sweeping the inbox: %v", err)
	}
	replies := mailbox.RepliesDir(in.home)
	if err := mailbox.SweepFlat(replies, halfPublishedAge); err != nil && !errors.Is(err, fs.ErrNotExist) {
		in.logf("daemon: sweeping replies: %v", err)
	}
	in.deleteOldReplies(replies, now)
	for name, since := range in.twoLinks {
		if now.Sub(since) <= in.stuckAfter {
			continue
		}
		if _, err := in.q.Read(name); !errors.Is(err, mailbox.ErrNotReady) {
			delete(in.twoLinks, name) // gone, or ready now: the next poll handles it
			continue
		}
		reason := fmt.Sprintf("stuck mid-publish: it has had two links for more than %s", in.stuckAfter)
		if !in.reject(name, reason, true) {
			delete(in.twoLinks, name)
		}
	}
}

// deleteOldReplies deletes replies last written more than replyMaxAge ago.
func (in *inbox) deleteOldReplies(dir string, now time.Time) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			in.logf("daemon: listing replies: %v", err)
		}
		return
	}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".") || !e.Type().IsRegular() {
			continue
		}
		fi, err := e.Info()
		if err != nil || now.Sub(fi.ModTime()) <= replyMaxAge {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			in.logf("daemon: deleting an old reply: %v", err)
		}
	}
}

// removeSealedEnv removes the env.json of every run that is sealed: known to
// the ledger, and neither open nor quarantined.
func (in *inbox) removeSealedEnv() {
	paths, err := filepath.Glob(filepath.Join(in.home, "runs", "*", EnvFile))
	if err != nil || len(paths) == 0 {
		return
	}
	quarantined := in.dir.Quarantined()
	errStop := errors.New("stop")
	for _, p := range paths {
		run := filepath.Base(filepath.Dir(p))
		if _, open := in.dir.Run(run); open {
			continue
		}
		if _, ok := quarantined[run]; ok {
			continue
		}
		// Not created yet (a run.create being prepared): keep it. The
		// run's genesis carries its workflow, and so the env.secret names
		// its output files are scrubbed of first.
		var created engine.RunCreated
		err := in.dir.ReadRun(run, func(r journal.Record) error {
			if r.Type == engine.EventRunCreated {
				if err := json.Unmarshal(r.Data, &created); err != nil {
					return err
				}
			}
			return errStop
		})
		if !errors.Is(err, errStop) {
			continue
		}
		if _, err := RemoveEnv(in.home, run, created.Workflow.Env.Secret); err != nil {
			in.logf("daemon: %v", err)
		}
	}
}

// retryLockWait bounds how long a retry waits for its repository's lock,
// which jackstay clean holds while it cleans; past it the command is tried
// again later.
var retryLockWait = 10 * time.Second

// retryGuard takes the lock of the failed run's repository (the lock
// jackstay clean takes) and refuses the retry if the run's worktree, made
// before it failed, is gone: jackstay clean removed it (and perhaps the
// branch), and a retry would enter a stage on nothing. The caller holds the
// returned unlock until the retry is journaled. A run that is not failed,
// or failed before its worktree was made, is left to the engine.
func (in *inbox) retryGuard(run string) (unlock func(), refusal, err error) {
	s, ok := in.eng.State(run)
	if !ok || s.Status != engine.StatusFailed {
		return nil, nil, nil
	}
	if e, ok := s.Effects[engine.WorktreeEffectID]; !ok || e.Status != engine.EffectStatusSucceeded {
		return nil, nil, nil
	}
	ctx, cancel := context.WithTimeout(in.ctx, retryLockWait)
	defer cancel()
	unlock, err = gitws.LockRepo(ctx, LocksDir(in.home), s.Created.Repo)
	switch {
	case err != nil && ctx.Err() != nil:
		return nil, nil, fmt.Errorf("daemon: waiting for the lock of %s (is jackstay clean running?): %w", s.Created.Repo, err)
	case err != nil:
		// The repository cannot be read (gone, say): nothing can clean it
		// either, and the retry fails on its own if the worktree is gone.
		return nil, worktreeGone(s), nil
	}
	if r := worktreeGone(s); r != nil {
		unlock()
		return nil, r, nil
	}
	return unlock, nil, nil
}

// worktreeGone refuses a retry of s if its worktree directory is gone.
func worktreeGone(s engine.RunState) error {
	if _, err := os.Lstat(s.Worktree); errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("its worktree %s is gone (jackstay clean removes it): a cleaned run cannot be retried; start a new run", s.Worktree)
	}
	return nil
}

// stragglerRefusal refuses a retry of run while a process one of its
// attempts started still holds the attempt's child.lock: it may still
// change the worktree that the retry, fresh or not, would work in. A run
// with a live attempt is not failed, so the engine refuses it anyway.
func stragglerRefusal(home, run string) error {
	if run == "" || run != filepath.Base(run) || strings.ContainsAny(run, `*?[\`) || strings.HasPrefix(run, ".") {
		return nil // not a run's name: the engine rejects it as unknown
	}
	held, err := supervisor.HeldChildLocks(home, run)
	switch {
	case err != nil:
		return fmt.Errorf("cannot check the run's attempts for processes still running: %v", err)
	case len(held) > 0:
		return fmt.Errorf("a process the run started still holds %s and may still change its worktree; stop it first (find it with: lsof %s)", held[0], held[0])
	}
	return nil
}
