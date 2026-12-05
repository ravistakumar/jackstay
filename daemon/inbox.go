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

	"github.com/jackstay-run/jackstay/engine"
	"github.com/jackstay-run/jackstay/internal/blob"
	"github.com/jackstay-run/jackstay/internal/id"
	"github.com/jackstay-run/jackstay/internal/journal"
	"github.com/jackstay-run/jackstay/internal/mailbox"
)

// Tuning of the inbox's housekeeping. Variables, so tests can shorten them;
// Run reads them once at start.
var (
	// sweepEvery is how often the sweeper runs.
	sweepEvery = time.Minute
	// stuckAfter is how long a file in inbox/new may keep two links before
	// it is quarantined.
	stuckAfter = 10 * time.Minute
)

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
	logf  func(string, ...any)

	sweepEvery, stuckAfter time.Duration

	backoff   map[string]*retry    // file name -> when to try it again
	twoLinks  map[string]time.Time // file name -> when it was first seen with two links
	lastSweep time.Time
}

func newInbox(ctx context.Context, home string, eng *engine.Engine, dir *journal.Dir, blobs *blob.Store, logf func(string, ...any)) *inbox {
	return &inbox{
		ctx: ctx, home: home, q: mailbox.Inbox(home), eng: eng, dir: dir, blobs: blobs, logf: logf,
		sweepEvery: sweepEvery, stuckAfter: stuckAfter,
		backoff: map[string]*retry{}, twoLinks: map[string]time.Time{},
	}
}

// poll handles every inbox file that is ready, in name order. pending
// reports whether inbox/new still holds anything; stop, that the daemon is
// to stop (a daemon.stop was accepted, or the engine is closed).
func (in *inbox) poll() (pending, stop bool) {
	names, err := in.q.List()
	if err != nil {
		in.logf("daemon: listing the inbox: %v", err)
		return true, false
	}
	for n := range in.backoff {
		if !slices.Contains(names, n) {
			delete(in.backoff, n)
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
	case errors.Is(err, mailbox.ErrNotReady):
		if _, ok := in.twoLinks[name]; !ok {
			in.twoLinks[name] = time.Now()
		}
		return true, false
	case errors.Is(err, fs.ErrNotExist):
		return false, false
	case errors.Is(err, mailbox.ErrTooLarge), errors.Is(err, mailbox.ErrNotRegular), errors.Is(err, mailbox.ErrBadName):
		return in.reject(name, err.Error()), false
	default:
		in.logf("daemon: reading inbox file %s: %v", name, err)
		return true, false
	}

	c, reason := parseCommand(name, msg.Data)
	if reason != "" {
		return in.reject(name, reason), false
	}
	return in.submit(name, c, msg.UID)
}

// parseCommand decodes an inbox file. reason says why it is not a command.
func parseCommand(name string, data []byte) (c mailbox.Command, reason string) {
	want, ok := cmdIDOf(name)
	if !ok {
		return c, fmt.Sprintf("the file name %q is not cmd_<ULID>.json", name)
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return c, fmt.Sprintf("bad JSON: %v", err)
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

// reject quarantines an inbox file that is not a command, answering
// bad_command first if its name is a command ID. kept reports whether the
// file is still in inbox/new.
func (in *inbox) reject(name, reason string) bool {
	in.logf("daemon: inbox file %s is not a command: %s", name, reason)
	if cmdID, ok := cmdIDOf(name); ok {
		r := mailbox.Reply{ID: cmdID, Error: &mailbox.ReplyError{Code: CodeBadCommand, Message: reason}}
		if err := mailbox.WriteReply(in.home, r); err != nil {
			in.logf("daemon: replying to %s: %v", cmdID, err)
		}
	}
	if err := in.q.Quarantine(name, reason); err != nil {
		in.logf("daemon: quarantining inbox file %s: %v", name, err)
		return true
	}
	return false
}

// submit hands a command to the engine and answers it.
func (in *inbox) submit(name string, c mailbox.Command, uid uint32) (kept, stop bool) {
	ec := engine.Command{
		ID: c.ID, Type: c.Type, Run: c.Run, Args: c.Args, At: c.At, NotAfter: c.NotAfter,
		Actor: journal.Actor{Kind: "human", Principal: fmt.Sprintf("uid:%d", uid), Auth: "file-owner"},
	}
	var invalid error
	var envPath string
	if c.Type == engine.CmdRunCreate {
		args, err := prepareCreate(in.home, in.blobs, c.ID, c.Args)
		switch {
		case errors.Is(err, errInvalid):
			// The engine rejects a run.create without a workflow in the
			// ledger, which makes the refusal durable and deduplicated.
			invalid, ec.Args = err, json.RawMessage(`{}`)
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

	reply, err := in.eng.Submit(in.ctx, ec)
	if err != nil {
		if errors.Is(err, engine.ErrClosed) || in.ctx.Err() != nil {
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
		if invalid != nil && r.Error.Code == CodeBadCommand {
			r.Error.Message = invalid.Error()
		}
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
	r := in.backoff[name]
	if r == nil {
		r = &retry{delay: retryMin}
		in.backoff[name] = r
	} else {
		r.delay = min(2*r.delay, retryMax)
	}
	r.next = time.Now().Add(r.delay)
	in.logf("daemon: command %s: retry_later %s: %v (next try in %s)", name, cmdID, cause, r.delay)
	reply := mailbox.Reply{ID: cmdID, Error: &mailbox.ReplyError{Code: CodeRetryLater, Message: cause.Error()}}
	if err := mailbox.WriteReply(in.home, reply); err != nil {
		in.logf("daemon: replying to %s: %v", cmdID, err)
	}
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
		if !in.reject(name, reason) {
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
		// Not created yet (a run.create being prepared): keep it.
		if err := in.dir.ReadRun(run, func(journal.Record) error { return errStop }); !errors.Is(err, errStop) {
			continue
		}
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			in.logf("daemon: removing %s: %v", p, err)
		}
	}
}
