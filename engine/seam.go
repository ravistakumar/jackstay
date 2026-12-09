package engine

import (
	"context"
	"encoding/json"
	"time"

	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/journal"
)

// Observation kinds: what a supervisor saw happen to an attempt.
const (
	// ObsStarted: the shim claimed the attempt. ShimPID is set, and
	// Warnings when the launch has any.
	ObsStarted = "started"
	// ObsProgress: output was ingested up to Offset (the end of the last
	// whole stdout line), with cumulative Usage.
	ObsProgress = "progress"
	// ObsExited: the process ended. Code, Signal, Offset and Stdout are set.
	// A signalled child has Code 128+signo and Signal set; the engine treats
	// any Signal as a failure.
	ObsExited = "exited"
	// ObsLost: the process is gone with no exit status, or never started and
	// never will. Reason is set.
	ObsLost = "lost"
	// ObsTool: the spool file out/<OutSeq> was ingested (design appendix C,
	// "Spool"). Tool, Args (or ArgsBlob), CallID and At come from the
	// request. A file that is not a valid request is reported once with an
	// empty Tool and the reason in Reason, so the engine journals it and
	// moves past it.
	ObsTool = "tool"
	// ObsSessionBound: an agent reported its native session. Session,
	// Model and Version are set. Only the first is journaled.
	ObsSessionBound = "session_bound"
	// ObsHeld: the child exited (exit.json is written and the shim let go
	// of shim.lock), but a process it started still holds child.lock, so
	// the end is not reported yet. Code, Signal and ChildLock are set.
	// Also for a shim that died with no exit.json while child.lock is
	// held: ShimDied, and no Code or Signal. Reported once per follow.
	ObsHeld = "held"
)

// Observation is one thing a supervisor reports about an attempt. The
// engine turns each into at most one attempt.* record, and drops those the
// journal already has: a started for a started attempt, a progress or exit
// at or below the journaled offset, a tool call at or below the journaled
// OutSeq, anything for an attempt that has ended.
// So a supervisor may repeat itself, which it does after a reattach.
type Observation struct {
	Run  string
	Ref  AttemptRef
	Kind string // one of the Obs* constants

	ShimPID int // started
	// Warnings, on started, are what the supervisor wants a person to
	// know about how the attempt was launched (a search it cut short,
	// say); journaled with attempt.started.
	Warnings []string
	Offset   int64  // progress, exited
	Usage    Usage  // progress, exited: an agent's cumulative usage
	Code     int    // exited, held
	Signal   string // exited, held
	// ChildLock is the held child.lock's path, on held; ShimDied says the
	// shim died with no exit.json, so the child's exit is unknown.
	ChildLock string
	ShimDied  bool
	Stdout    *blob.Ref // exited
	Stderr    *blob.Ref // exited
	// Scrubbed counts, by variable name, the env.secret values replaced in
	// what was recorded from the attempt, on exited.
	Scrubbed map[string]int
	Reason   string // lost; tool: why the spool file is not a valid request
	// TurnEnded is why an agent's last turn ended (runner.Reason*), on
	// exited; ResetAt, for a turn that ended on its usage limit, when the
	// agent said the limit resets.
	TurnEnded string
	ResetAt   *time.Time
	// CannotStart, on lost, says the attempt can never start (its runner
	// is not supported, a blob it needs is missing or wrong): the engine
	// does not retry it.
	CannotStart bool

	Session string // session_bound: the agent's native session ID
	Model   string // session_bound
	Version string // session_bound

	OutSeq uint64 // tool: the spool file's sequence number
	Tool   string // tool: the tool called; empty for a bad file
	// Args are the call's arguments in json.Marshal's fixed-point form, or
	// nil when they are longer than MaxInlineArgs and ArgsBlob holds them.
	Args     json.RawMessage // tool
	ArgsBlob *blob.Ref       // tool
	CallID   string          // tool: the agent's own ID for the call
	// ContentBlob holds a jackstay_artifact_write's content, which the
	// supervisor stored and took out of Args.
	ContentBlob *blob.Ref // tool
	At          time.Time // tool: when the tool server spooled the call (informational)
}

// Sink receives observations. The engine is the sink: Observe queues the
// observation on the run's inbox and blocks while the inbox is full, so a
// supervisor is slowed down rather than ever having an observation dropped.
// After the run's actor has stopped, Observe returns at once.
type Sink interface {
	Observe(Observation)
}

// Supervisor runs attempts (design appendix C, "Seam to the supervisor").
// The engine calls each method on a goroutine of its own. Observations go to
// the sink, never as return values.
//
// The contract, which the fake in package enginetest follows too:
//
//   - StartAttempt and Reattach follow the attempt: they block until its
//     end (exited or lost) has been reported to the sink, or ctx is done.
//
//   - ctx is cancelled when the engine shuts down. Cancellation only stops
//     the watching; it must never touch the child, which outlives the
//     daemon by design.
//
//   - Only an explicit ObsLost ends an attempt as lost. An error return, or
//     a nil return before the end was reported, means the supervisor lost
//     track of the attempt, not that the attempt is gone: the engine follows
//     it again (StartAttempt if it has not started, else Reattach from the
//     journaled cursor) after a backoff of 1s doubling to 30s.
//
//   - StartAttempt is idempotent per ref: a second call for a ref that was
//     already started must not start it again; it reports what it knows
//     about the attempt (started, progress, the end) to the new sink.
//
//   - Reattach follows an attempt the journal says was started, after a
//     restart: it reports progress past from.Offset and the tool calls past
//     from.OutSeq, then the end. spec is the attempt's journaled spec (an
//     agent attempt's output is decoded by its runner). An
//     attempt it can establish is gone (no claim, no process, no exit
//     status) is reported lost.
//
//   - While following, the supervisor reports the attempt's tool calls
//     (ObsTool) in OutSeq order, and drains both its output and its spool
//     before it reports the end.
//
//   - AnswerTool writes the answer to tool call outSeq where the agent's
//     tool server reads it (in/<outSeq>.json). answer is the body of
//     attempt.tool_answered. It is idempotent: an existing identical answer
//     is success; an existing different one is an error and is left as it
//     is. The engine does not wait on it: in/ is a projection of the
//     journal, rewritten whenever the attempt is followed again.
//
//   - CancelAttempt stops the attempt's process. The end is reported as
//     exited, or as lost if the attempt never started: an attempt.exited
//     for an attempt that never started is illegal.
//
//   - For an agent attempt the supervisor also reports the session the
//     agent bound (ObsSessionBound), its usage with progress and exit, and
//     why its turn ended with the exit; and stores the content of each
//     jackstay_artifact_write as a blob (ObsTool's ContentBlob).
//
//   - A resumed agent attempt (spec.Resume) is started like any other,
//     with spec.Session as the session to resume and the blob
//     spec.ResumePrompt as its whole prompt. Before it starts any agent
//     attempt after the first of a visit, StartAttempt waits while the
//     previous attempt's child.lock is held, so that a resume never runs
//     beside a straggler of the attempt it follows.
type Supervisor interface {
	StartAttempt(ctx context.Context, ref AttemptRef, spec AttemptSpec, sink Sink) error
	Reattach(ctx context.Context, ref AttemptRef, spec AttemptSpec, from Cursor, sink Sink) error
	CancelAttempt(ctx context.Context, ref AttemptRef) error
	AnswerTool(ctx context.Context, ref AttemptRef, outSeq uint64, answer json.RawMessage) error
}

// Effects performs a run's effects (design appendix D). The engine calls Do
// on a goroutine of its own, once per effect.requested it has not seen an
// outcome for, and again after a restart: so Do must reconcile first (has
// the effect already been done?) and perform it only if not.
type Effects interface {
	// Do performs (after reconciling) the effect id of run, whose request is
	// spec and whose state when it was dispatched is s, and returns the
	// outcome record to append: effect.succeeded, effect.failed or
	// effect.ambiguous with the data the Task 5 contract gives (see the
	// Effect* constants). The engine fills in the envelope (Effect, Stage,
	// Visit), the time and, if empty, the system actor. A draft with an
	// empty Type means Do gave up (ctx was cancelled): nothing is appended.
	Do(ctx context.Context, run string, s RunState, id string, spec EffectSpec) journal.Draft
}
