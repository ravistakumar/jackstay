package engine

import (
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/workflow"
)

// Status is a run's state (design appendix B).
type Status string

// Run states. Completed and cancelled are terminal: the run's journal is
// sealed. Failed is a resting state a retry leaves.
const (
	StatusNone       Status = "" // no run.created yet
	StatusPreparing  Status = "preparing"
	StatusRunning    Status = "running"
	StatusFailed     Status = "failed"
	StatusCancelling Status = "cancelling"
	StatusCompleted  Status = "completed"
	StatusCancelled  Status = "cancelled"
)

// Terminal reports whether the run is over.
func (st Status) Terminal() bool { return st == StatusCompleted || st == StatusCancelled }

// Phase is where the current stage visit stands.
type Phase string

// Stage visit phases.
const (
	PhaseNone      Phase = ""          // no stage entered yet
	PhaseActive    Phase = "active"    // entered, no outcome
	PhaseSucceeded Phase = "succeeded" // stage.succeeded
	PhaseFailed    Phase = "failed"    // stage.failed
)

// AttemptStatus is an attempt's state (design appendix B).
type AttemptStatus string

// Attempt states.
const (
	AttemptStatusRequested  AttemptStatus = "requested"
	AttemptStatusRunning    AttemptStatus = "running"
	AttemptStatusCompleted  AttemptStatus = "completed"
	AttemptStatusCancelling AttemptStatus = "cancelling"
	AttemptStatusExited     AttemptStatus = "exited"
	AttemptStatusLost       AttemptStatus = "lost"
)

// Live reports whether an attempt's process may exist or be about to.
func (st AttemptStatus) Live() bool { return st != AttemptStatusExited && st != AttemptStatusLost }

// EffectStatus is an effect's state.
type EffectStatus string

// Effect states.
const (
	EffectStatusRequested EffectStatus = "requested"
	EffectStatusSucceeded EffectStatus = "succeeded"
	EffectStatusFailed    EffectStatus = "failed"
	EffectStatusAmbiguous EffectStatus = "ambiguous"
	EffectStatusResolved  EffectStatus = "resolved"
)

// GateStatus is a gate's state.
type GateStatus string

// Gate states.
const (
	GateStatusOpen       GateStatus = "open"
	GateStatusDecided    GateStatus = "decided"
	GateStatusExpired    GateStatus = "expired"
	GateStatusSuperseded GateStatus = "superseded"
)

// Cursor is how far the engine has ingested an attempt's output: the point
// a watcher reattaches from.
type Cursor struct {
	Offset int64  `json:"offset"`
	OutSeq uint64 `json:"out_seq"`
}

// Attempt is the state of one attempt.
type Attempt struct {
	ID         string
	Stage      string
	Visit, N   int
	Spec       AttemptSpec
	Idempotent bool
	ResumeOf   string
	Status     AttemptStatus
	Cursor     Cursor
	// RequestedAt, StartedAt and EndedAt are the ts of attempt.requested,
	// attempt.started, and attempt.exited or attempt.lost.
	RequestedAt, StartedAt, EndedAt time.Time
	// CancelReason is set by attempt.cancel_requested.
	CancelReason string
	// Code, Signal and Stdout come from attempt.exited.
	Code   int
	Signal string
	Stdout *blob.Ref
	// Stderr and Scrubbed come from attempt.exited too.
	Stderr   *blob.Ref
	Scrubbed map[string]int
	// LostReason and CannotStart come from attempt.lost.
	LostReason  string
	CannotStart bool
	// Warnings come from attempt.started: what the supervisor reported
	// about the launch. Evolve never writes the slice in place.
	Warnings []string
	// NativeSession comes from attempt.session_bound.
	NativeSession string
	// Completion is the agent's accepted jackstay_complete
	// (attempt.completed), or nil.
	Completion *Completion
	// TurnEnded and Usage come from attempt.exited (agents), Usage from
	// attempt.progress too.
	TurnEnded string
	Usage     Usage
	// ResetAt is when a usage limit resets, as the agent said with the
	// turn end limit (attempt.exited).
	ResetAt *time.Time
	// Retry is what the engine decided after the attempt ended without a
	// clean done (attempt.retry_scheduled), or nil.
	Retry *AttemptRetryScheduled
	// Held is set by attempt.held: the child exited but a straggler holds
	// child.lock.
	Held *AttemptHeld
	// Gate is the gate the attempt is parked on (attempt.parked): a
	// question it asked, or its budget gate.
	Gate string
	// Tools are the attempt's tool calls ingested from its spool, in order:
	// Tools[i] has OutSeq i+1. Evolve never writes the slice in place.
	Tools []ToolCall
}

// ToolCall is one attempt.tool_requested, and its answer once
// attempt.tool_answered has recorded it.
type ToolCall struct {
	OutSeq   uint64
	Tool     string
	Args     json.RawMessage
	ArgsBlob *blob.Ref
	CallID   string
	// ContentBlob holds a jackstay_artifact_write's content.
	ContentBlob *blob.Ref
	// Error is why the spool file was not a valid request (Tool is empty).
	Error string
	// Applied says the record the call asks for (note.added,
	// artifact.recorded, attempt.completed) has been journaled, so it is
	// never journaled twice, even if the answer is not yet.
	Applied  bool
	Answered bool
	Answer   json.RawMessage
}

// Completion is an agent's accepted jackstay_complete.
type Completion struct {
	OutSeq  uint64
	Status  string
	Summary string
	Result  map[string]string
}

// Note is a note on the run. ID is "<attempt id>/note-<out seq>" for a note
// an agent left, "note-<seq>" (the record's seq) for any other; Stage is
// the stage of the attempt that left it.
type Note struct {
	ID    string
	Stage string
	Text  string
}

// Effect is the state of one effect.
type Effect struct {
	ID     string
	Stage  string // empty for run-level effects
	Visit  int
	Spec   EffectSpec
	Status EffectStatus
	Result EffectResult
	// Error and Retryable come from effect.failed; Evidence from
	// effect.ambiguous; ResolvedAs from effect.resolved.
	Error      string
	Retryable  bool
	Evidence   string
	ResolvedAs string
	// OutcomeSeq and OutcomeAt are the seq and ts of the latest outcome
	// record.
	OutcomeSeq uint64
	OutcomeAt  time.Time
	// RequestedHashes are the hashes of every effect.requested record of this
	// effect, oldest first. A harness commit names the latest in its
	// Jackstay-Journal trailer; reconciling accepts a commit made under any.
	// Evolve never appends in place, so a cloned state may share it.
	RequestedHashes []string
}

// Gate is the state of one gate.
type Gate struct {
	ID       string
	Kind     string
	Stage    string
	Visit    int
	Attempt  int // for an ambiguity, question or budget gate
	Subject  GateSubject
	Options  []string
	Prompt   string
	OpenedAt time.Time
	Expires  workflow.Duration
	Status   GateStatus
	// OutSeq is the tool call that asked a question gate.
	OutSeq uint64
	// Choice, Seen and Comment come from gate.decided, DecidedAt is its ts.
	Choice, Seen, Comment string
	DecidedAt             time.Time
	// Extended says budget.extended was journaled after this budget gate.
	Extended bool
}

// Deadline returns when the gate expires, and false if it never does.
func (g Gate) Deadline() (time.Time, bool) {
	if g.Expires <= 0 {
		return time.Time{}, false
	}
	return g.OpenedAt.Add(time.Duration(g.Expires)), true
}

// Head is the position of the last record folded into a state.
type Head struct {
	Seq  uint64
	Hash string
	TS   time.Time
}

// RunState is everything the engine knows about a run: the fold of its
// journal by [Evolve]. It is a value: a copy made with [RunState.Clone] shares
// nothing that Evolve writes to. Evolve never changes the state it is given;
// it clones first. Workflow and the slices inside the sub-states are never
// written in place, so they are safely shared.
type RunState struct {
	Run    string
	Status Status
	Epoch  uint64
	Last   Head

	// From run.created.
	Workflow   *workflow.Workflow
	Created    RunCreated
	Worktree   string
	BaseCommit string
	// Head is the latest commit: the base, then each stage's output.
	Head string

	// Stage is the index in Workflow.Stages of the current stage, -1 before
	// the first stage.entered. Visit is its current visit and Phase where
	// that visit stands.
	Stage int
	Visit int
	Phase Phase
	// FailClass and FailReason come from the current visit's stage.failed.
	FailClass, FailReason string
	// From is where the current visit came from (stage.entered's from).
	// Back is the latest from of the run: the loop (or retry) that last
	// sent the run back, which a later visit entered in order may still
	// owe its feedback to. Evolve replaces them, never writes through them.
	From, Back *StageFrom

	// Visits counts the visits of each stage by ID.
	Visits map[string]int
	// Loops counts, per stage ID, the on_fail and on_result loops back from
	// that stage. A retry resets them.
	Loops map[string]int
	// Budgets maps agent stage visits (VisitID) to the budget a person
	// extended them to (budget.extended).
	Budgets map[string]workflow.USD

	Attempts map[string]Attempt
	Effects  map[string]Effect
	Gates    map[string]Gate

	// Seen maps each cause ("cmd:<id>", "out:<attempt>/<n>") to the seq of
	// the record that carried it.
	Seen map[string]uint64

	// Reason is why the run failed (run.failed) or was cancelled.
	Reason string
	// RetryStage is the stage a run.retried asked to re-enter, until it is
	// entered. RetriedSeq is the seq of the latest run.retried.
	RetryStage string
	RetriedSeq uint64
	// RetryFresh says the pending retry is fresh (RunRetried.Fresh), and
	// RetryFailure is the reason the run had failed, for its feedback;
	// both until the visit is entered.
	RetryFresh   bool
	RetryFailure string

	// Artifacts maps artifact names to their latest blob.
	Artifacts map[string]blob.Ref
	// Notes are the run's notes, oldest first. Evolve never appends in
	// place, so a cloned state may share the slice.
	Notes []Note
}

// Clone returns a copy of s that shares no map with it.
func (s RunState) Clone() RunState {
	c := s
	c.Visits = maps.Clone(s.Visits)
	c.Loops = maps.Clone(s.Loops)
	c.Budgets = maps.Clone(s.Budgets)
	c.Attempts = maps.Clone(s.Attempts)
	c.Effects = maps.Clone(s.Effects)
	c.Gates = maps.Clone(s.Gates)
	c.Seen = maps.Clone(s.Seen)
	c.Artifacts = maps.Clone(s.Artifacts)
	return c
}

// CurrentStage returns the current stage, and false before the first.
func (s RunState) CurrentStage() (workflow.Stage, bool) {
	if s.Workflow == nil || s.Stage < 0 || s.Stage >= len(s.Workflow.Stages) {
		return workflow.Stage{}, false
	}
	return s.Workflow.Stages[s.Stage], true
}

// LiveAttempts returns the IDs of attempts that may still have a process,
// sorted.
func (s RunState) LiveAttempts() []string {
	var ids []string
	for id, a := range s.Attempts {
		if a.Status.Live() {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// EffectsInFlight returns the IDs of effects requested with no outcome yet,
// sorted.
func (s RunState) EffectsInFlight() []string {
	var ids []string
	for id, e := range s.Effects {
		if e.Status == EffectStatusRequested {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// OpenGates returns the IDs of open gates, sorted.
func (s RunState) OpenGates() []string {
	var ids []string
	for id, g := range s.Gates {
		if g.Status == GateStatusOpen {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// OpenVisitGates returns the IDs of the open gates of a stage visit,
// sorted.
func (s RunState) OpenVisitGates(stage string, visit int) []string {
	var ids []string
	for id, g := range s.Gates {
		if g.Status == GateStatusOpen && g.Stage == stage && g.Visit == visit {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// Blocked reports whether the run waits on a person: a gate is open and no
// attempt is live.
func (s RunState) Blocked() bool {
	return len(s.OpenGates()) > 0 && len(s.LiveAttempts()) == 0
}

// LatestAttempt returns the highest-numbered attempt of a stage visit, and
// false if it has none.
func (s RunState) LatestAttempt(stage string, visit int) (Attempt, bool) {
	var best Attempt
	found := false
	for _, a := range s.Attempts {
		if a.Stage == stage && a.Visit == visit && (!found || a.N > best.N) {
			best, found = a, true
		}
	}
	return best, found
}

// LostCount returns how many attempts of a stage visit were lost.
func (s RunState) LostCount(stage string, visit int) int {
	n := 0
	for _, a := range s.Attempts {
		if a.Stage == stage && a.Visit == visit && a.Status == AttemptStatusLost {
			n++
		}
	}
	return n
}

// PendingTools returns the tool calls of attempt id that have no answer yet,
// in order.
func (s RunState) PendingTools(id string) []ToolCall {
	var out []ToolCall
	for _, c := range s.Attempts[id].Tools {
		if !c.Answered {
			out = append(out, c)
		}
	}
	return out
}
