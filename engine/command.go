package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/jackstay-run/jackstay/internal/id"
	"github.com/jackstay-run/jackstay/internal/journal"
)

// Command types.
const (
	// CmdRunCreate creates a run. Args are a RunCreated; the run's ID is
	// derived from the command's: "cmd_<ULID>" makes "run_<ULID>".
	CmdRunCreate = "run.create"
	// CmdGateDecide decides a gate. Args are GateDecideArgs.
	CmdGateDecide = "gate.decide"
	// CmdRunCancel cancels a run. Args are CancelArgs.
	CmdRunCancel = "run.cancel"
	// CmdRunRetry retries a failed run. Args are RetryArgs.
	CmdRunRetry = "run.retry"
	// CmdDaemonStop asks the daemon to stop: the ledger gets
	// daemon.stopping and Engine.Stopping is closed.
	CmdDaemonStop = "daemon.stop"
)

// EventDaemonStopping is the ledger record of an accepted daemon.stop.
const EventDaemonStopping = "daemon.stopping"

// More errors a command can be rejected with.
var (
	// ErrBadCommand means a command is malformed: an unknown type, a bad ID,
	// or arguments that do not decode.
	ErrBadCommand = errors.New("engine: bad command")
	// ErrCommandExpired means a command arrived after its NotAfter.
	ErrCommandExpired = errors.New("engine: command expired")
)

// Command is a person's request, from the inbox (design appendix C,
// "Commands"). ID is the inbox file's ID, "cmd_<ULID>"; a command with an ID
// already handled gets the first answer again.
type Command struct {
	ID    string
	Type  string
	Run   string
	Args  json.RawMessage
	Actor journal.Actor
	// At is when the command was made; NotAfter, if set, is when it goes
	// stale: a command handled later is rejected.
	At, NotAfter time.Time
}

// GateDecideArgs are the arguments of gate.decide. Seen must be the digest
// of the gate's subject the person looked at.
type GateDecideArgs struct {
	Gate    string `json:"gate"`
	Choice  string `json:"choice"`
	Comment string `json:"comment,omitempty"`
	Seen    string `json:"seen"`
}

// CancelArgs are the arguments of run.cancel.
type CancelArgs struct {
	Reason string `json:"reason,omitempty"`
}

// RetryArgs are the arguments of run.retry; an empty Stage means the stage
// the run failed in.
type RetryArgs struct {
	Stage string `json:"stage,omitempty"`
}

// Reply answers a command. It is built from the command's journaled
// outcome, so a command handled twice gets an identical Reply.
type Reply struct {
	ID string `json:"id"`
	OK bool   `json:"ok"`
	// Result, for an accepted command, is {"run", "type", "seq"} of the
	// outcome record.
	Result json.RawMessage `json:"result,omitempty"`
	Error  *ReplyError     `json:"error,omitempty"`
}

// ReplyError says why a command was rejected.
type ReplyError struct {
	// Code is a stable word: not_found, run_sealed, gate_decided,
	// stale_subject, expired, illegal, poisoned, command_expired,
	// bad_command.
	Code    string `json:"code"`
	Message string `json:"message"`
}

// replyResult is the Result of an accepted command.
type replyResult struct {
	Run  string `json:"run,omitempty"`
	Type string `json:"type"`
	Seq  uint64 `json:"seq,omitempty"`
}

type cmdRequest struct {
	c     Command
	reply chan cmdResult // buffered: the actor never waits on it
}

type cmdResult struct {
	reply Reply
	err   error
}

// Submit handles a command exactly once and returns its answer once the
// outcome is durably journaled. If the command was handled before (its
// cause is in the run's journal, or for run.create the run exists), the
// Reply is rebuilt from the journaled outcome and nothing is appended.
// Otherwise exactly one outcome record is appended with cause "cmd:<id>"
// and the command's actor: gate.decided, run.cancel_requested, run.retried
// or run.created, or command.rejected. A rejection goes into the run's
// journal when the run is open, and into the ledger otherwise (an unknown,
// sealed or poisoned run, or a run.create that cannot be made). The error is
// for failures to journal at all, a closed engine, or ctx.
func (e *Engine) Submit(ctx context.Context, c Command) (Reply, error) {
	if e.isClosed() {
		return Reply{}, ErrClosed
	}
	if c.ID == "" {
		return Reply{}, errors.New("engine: a command needs an ID")
	}
	switch c.Type {
	case CmdRunCreate:
		return e.create(c)
	case CmdDaemonStop:
		return e.daemonStop(c)
	}
	a := e.actorOf(c.Run)
	if a == nil {
		return e.notOpen(c)
	}
	req := &cmdRequest{c: c, reply: make(chan cmdResult, 1)}
	select {
	case a.inbox <- input{kind: inCommand, cmd: req}:
	case <-a.done:
		return e.afterActor(c)
	case <-ctx.Done():
		return Reply{}, ctx.Err()
	}
	select {
	case r := <-req.reply:
		return r.reply, r.err
	case <-a.done:
		select {
		case r := <-req.reply:
			return r.reply, r.err
		default:
		}
		return e.afterActor(c)
	case <-ctx.Done():
		return Reply{}, ctx.Err()
	}
}

// afterActor handles a command whose run's actor stopped before taking it.
func (e *Engine) afterActor(c Command) (Reply, error) {
	if e.isClosed() {
		return Reply{}, ErrClosed
	}
	return e.notOpen(c)
}

// command handles a command in the run's actor.
func (a *actor) command(c Command) (Reply, error) {
	cause := "cmd:" + c.ID
	if r, ok := a.outcomes[cause]; ok {
		return replyFrom(c.ID, r), nil
	}
	if a.poison == nil {
		// Let anything overdue happen first, so that a gate past its expiry
		// is expired, not decided.
		a.settle()
	}
	if a.poison != nil {
		return a.e.rejectInLedger(c, fmt.Errorf("%w: %v", ErrPoisoned, a.poison))
	}
	now := a.e.now()
	d, err := a.commandDraft(c, now)
	if err == nil {
		if derr := a.dryRun([]journal.Draft{d}); derr != nil {
			err = derr
		}
	}
	if err != nil {
		d = rejection(c, err, now, "")
	}
	recs, err := a.append([]journal.Draft{d})
	if err != nil {
		return Reply{}, err
	}
	return replyFrom(c.ID, recs[0]), nil
}

// commandDraft validates c against the run's state and returns its outcome
// record, or the error to reject it with.
func (a *actor) commandDraft(c Command, now time.Time) (journal.Draft, error) {
	if !c.NotAfter.IsZero() && now.After(c.NotAfter) {
		return journal.Draft{}, fmt.Errorf("%w: it was not to be handled after %s", ErrCommandExpired, c.NotAfter.UTC().Format(time.RFC3339))
	}
	d := journal.Draft{TS: now, Actor: c.Actor, Cause: "cmd:" + c.ID}
	switch c.Type {
	case CmdGateDecide:
		var args GateDecideArgs
		if err := decodeArgs(c.Args, &args); err != nil {
			return d, err
		}
		if err := CheckGateDecision(a.s, args.Gate, args.Choice, args.Seen); err != nil {
			return d, err
		}
		g := a.s.Gates[args.Gate]
		d.Type, d.Stage, d.Visit, d.Attempt = EventGateDecided, g.Stage, g.Visit, g.Attempt
		d.Data = GateDecided{Gate: args.Gate, Choice: args.Choice, Seen: args.Seen, Comment: args.Comment}
	case CmdRunCancel:
		var args CancelArgs
		if err := decodeArgs(c.Args, &args); err != nil {
			return d, err
		}
		if err := CheckCancel(a.s); err != nil {
			return d, err
		}
		d.Type, d.Data = EventRunCancelRequested, RunCancelRequested{Reason: args.Reason}
	case CmdRunRetry:
		var args RetryArgs
		if err := decodeArgs(c.Args, &args); err != nil {
			return d, err
		}
		if err := CheckRetry(a.s, args.Stage); err != nil {
			return d, err
		}
		d.Type, d.Data = EventRunRetried, RunRetried{Stage: args.Stage}
	default:
		return d, fmt.Errorf("%w: unknown command type %q", ErrBadCommand, c.Type)
	}
	return d, nil
}

// decodeArgs decodes a command's arguments strictly; none at all is an
// empty object.
func decodeArgs(raw json.RawMessage, v any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%w: arguments: %v", ErrBadCommand, err)
	}
	if dec.More() {
		return fmt.Errorf("%w: arguments: trailing data", ErrBadCommand)
	}
	return nil
}

// rejection is the command.rejected record for c. run is set for a ledger
// rejection, whose envelope names no run.
func rejection(c Command, err error, now time.Time, run string) journal.Draft {
	return journal.Draft{
		Type: EventCommandRejected, TS: now, Actor: c.Actor, Cause: "cmd:" + c.ID,
		Data: CommandRejected{Command: c.Type, Reason: err.Error(), Code: errorCode(err), Run: run},
	}
}

// errorCode maps an error to ReplyError.Code.
func errorCode(err error) string {
	for _, m := range []struct {
		err  error
		code string
	}{
		{ErrPoisoned, "poisoned"},
		{ErrCommandExpired, "command_expired"},
		{ErrBadCommand, "bad_command"},
		{ErrNotFound, "not_found"},
		{ErrRunSealed, "run_sealed"},
		{ErrGateDecided, "gate_decided"},
		{ErrStaleSubject, "stale_subject"},
		{ErrExpired, "expired"},
		{ErrIllegal, "illegal"},
	} {
		if errors.Is(err, m.err) {
			return m.code
		}
	}
	return "illegal"
}

// replyFrom rebuilds a command's Reply from its outcome record.
func replyFrom(cmdID string, r journal.Record) Reply {
	if r.Type == EventCommandRejected {
		var d CommandRejected
		if err := json.Unmarshal(r.Data, &d); err != nil {
			d.Reason = "rejected (unreadable record: " + err.Error() + ")"
		}
		return Reply{ID: cmdID, Error: &ReplyError{Code: d.Code, Message: d.Reason}}
	}
	res, _ := json.Marshal(replyResult{Run: r.Run, Type: r.Type, Seq: r.Seq})
	return Reply{ID: cmdID, OK: true, Result: res}
}

// rejectInLedger journals a rejection of c in the ledger.
func (e *Engine) rejectInLedger(c Command, err error) (Reply, error) {
	d := rejection(c, err, e.now(), c.Run)
	if aerr := e.opt.Store.AppendLedger(d); aerr != nil {
		return Reply{}, fmt.Errorf("engine: journaling the rejection of command %s: %w", c.ID, aerr)
	}
	return Reply{ID: c.ID, Error: &ReplyError{Code: errorCode(err), Message: err.Error()}}, nil
}

// notOpen handles a command for a run that has no actor: one handled before
// the run was sealed gets its journaled answer; anything else is rejected
// in the ledger.
func (e *Engine) notOpen(c Command) (Reply, error) {
	if c.Run == "" {
		return e.rejectInLedger(c, fmt.Errorf("%w: the command names no run", ErrNotFound))
	}
	cause := "cmd:" + c.ID
	var found *journal.Record
	var last journal.Record
	err := e.opt.Store.Read(c.Run, func(r journal.Record) error {
		if r.Cause == cause {
			found = &r
		}
		last = r
		return nil
	})
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return e.rejectInLedger(c, fmt.Errorf("%w: no run %s", ErrNotFound, c.Run))
	case err != nil:
		return Reply{}, fmt.Errorf("engine: reading run %s: %w", c.Run, err)
	case found != nil:
		return replyFrom(c.ID, *found), nil
	case last.Type == EventRunCompleted || last.Type == EventRunCancelled:
		return e.rejectInLedger(c, fmt.Errorf("%w: run %s is over", ErrRunSealed, c.Run))
	default:
		return e.rejectInLedger(c, fmt.Errorf("%w: run %s is not open", ErrNotFound, c.Run))
	}
}

// RunIDFor returns the ID of the run a run.create command makes:
// "cmd_<ULID>" gives "run_<ULID>".
func RunIDFor(cmdID string) (string, error) {
	prefix, _, err := id.Parse(cmdID)
	if err != nil || prefix != "cmd" {
		return "", fmt.Errorf("%w: %q is not a command ID", ErrBadCommand, cmdID)
	}
	return "run_" + strings.TrimPrefix(cmdID, "cmd_"), nil
}

// create handles run.create: the run is created with its genesis carrying
// the command's cause, then its actor starts. A run that exists already
// means the command was handled: its genesis answers it.
func (e *Engine) create(c Command) (Reply, error) {
	e.createMu.Lock()
	defer e.createMu.Unlock()
	run, err := RunIDFor(c.ID)
	if err != nil {
		return e.rejectInLedger(c, err)
	}
	c.Run = run
	if r, ok, err := e.genesisOf(run); err != nil {
		return Reply{}, err
	} else if ok {
		return replyFrom(c.ID, r), nil
	}
	now := e.now()
	var rc RunCreated
	err = decodeArgs(c.Args, &rc)
	if err == nil && !c.NotAfter.IsZero() && now.After(c.NotAfter) {
		err = fmt.Errorf("%w: it was not to be handled after %s", ErrCommandExpired, c.NotAfter.UTC().Format(time.RFC3339))
	}
	genesis := journal.Draft{Type: EventRunCreated, TS: now, Actor: c.Actor, Cause: "cmd:" + c.ID, Data: rc}
	if err == nil {
		err = checkGenesis(run, genesis)
	}
	if err != nil {
		return e.rejectInLedger(c, err)
	}
	ledgerData := map[string]any{
		"workflow_digest": rc.WorkflowDigest,
		"repo":            rc.Repo,
		"base":            rc.BaseCommit,
		"created_by":      c.Actor,
	}
	rec, err := e.opt.Store.CreateRun(run, ledgerData, genesis)
	if errors.Is(err, journal.ErrConflict) {
		if r, ok, rerr := e.genesisOf(run); rerr == nil && ok {
			return replyFrom(c.ID, r), nil
		}
	}
	if err != nil {
		return Reply{}, fmt.Errorf("engine: creating run %s: %w", run, err)
	}
	a := newActor(e, run)
	if err := a.fold(rec); err != nil {
		a.setPoison(err)
	}
	a.publish()
	if err := e.start(a); err != nil {
		return Reply{}, err
	}
	return replyFrom(c.ID, rec), nil
}

// genesisOf returns the first record of run, and false if there is no such
// run.
func (e *Engine) genesisOf(run string) (journal.Record, bool, error) {
	var first journal.Record
	errStop := errors.New("stop")
	err := e.opt.Store.Read(run, func(r journal.Record) error {
		first = r
		return errStop
	})
	switch {
	case errors.Is(err, errStop):
		return first, true, nil
	case errors.Is(err, fs.ErrNotExist):
		return journal.Record{}, false, nil
	case err != nil:
		return journal.Record{}, false, fmt.Errorf("engine: reading run %s: %w", run, err)
	}
	return journal.Record{}, false, fmt.Errorf("engine: run %s has an empty journal", run)
}

// checkGenesis checks that Evolve would accept genesis as a run's first
// record.
func checkGenesis(run string, genesis journal.Draft) error {
	r, err := journal.Build(journal.Head{Hash: journal.ZeroHash}, run, 0, genesis, func() string { return "evt_check" })
	if err == nil {
		_, err = Evolve(RunState{}, r)
	}
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBadCommand, err)
	}
	return nil
}

// daemonStop handles daemon.stop: it journals daemon.stopping in the ledger
// and closes Stopping. Stopping twice is harmless, so it is not
// deduplicated.
func (e *Engine) daemonStop(c Command) (Reply, error) {
	d := journal.Draft{Type: EventDaemonStopping, TS: e.now(), Actor: c.Actor, Cause: "cmd:" + c.ID}
	if err := e.opt.Store.AppendLedger(d); err != nil {
		return Reply{}, fmt.Errorf("engine: journaling daemon.stopping: %w", err)
	}
	e.stopOnce.Do(func() { close(e.stopping) })
	res, _ := json.Marshal(replyResult{Type: EventDaemonStopping})
	return Reply{ID: c.ID, OK: true, Result: res}, nil
}
