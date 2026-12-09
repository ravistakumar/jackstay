package engine

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/workflow"
)

// Event types of a run's journal (design appendix B). Each has a payload
// struct below, named after it, which is what a record of that type carries
// in its data.
const (
	// Run group.
	EventRunCreated         = "run.created"
	EventRunRecovered       = "run.recovered"
	EventRunFailed          = "run.failed"
	EventRunRetried         = "run.retried"
	EventRunCancelRequested = "run.cancel_requested"
	EventRunCancelled       = "run.cancelled"
	EventRunCompleted       = "run.completed"
	EventCommandRejected    = "command.rejected"

	// Stage group.
	EventStageEntered   = "stage.entered"
	EventStageSucceeded = "stage.succeeded"
	EventStageFailed    = "stage.failed"

	// Attempt group.
	EventAttemptRequested       = "attempt.requested"
	EventAttemptStarted         = "attempt.started"
	EventAttemptSessionBound    = "attempt.session_bound"
	EventAttemptProgress        = "attempt.progress"
	EventAttemptToolRequested   = "attempt.tool_requested"
	EventAttemptToolAnswered    = "attempt.tool_answered"
	EventAttemptParked          = "attempt.parked"
	EventAttemptHeld            = "attempt.held"
	EventAttemptCompleted       = "attempt.completed"
	EventAttemptCancelRequested = "attempt.cancel_requested"
	EventAttemptExited          = "attempt.exited"
	EventAttemptLost            = "attempt.lost"
	EventAttemptRetryScheduled  = "attempt.retry_scheduled"

	// Gate group.
	EventGateOpened     = "gate.opened"
	EventGateDecided    = "gate.decided"
	EventGateExpired    = "gate.expired"
	EventGateSuperseded = "gate.superseded"

	// Effect group.
	EventEffectRequested = "effect.requested"
	EventEffectSucceeded = "effect.succeeded"
	EventEffectFailed    = "effect.failed"
	EventEffectAmbiguous = "effect.ambiguous"
	EventEffectResolved  = "effect.resolved"

	// Other.
	EventArtifactRecorded = "artifact.recorded"
	EventNoteAdded        = "note.added"
	EventBudgetExceeded   = "budget.exceeded"
	EventBudgetExtended   = "budget.extended"
)

// Effect kinds: the Kind of an [EffectSpec].
const (
	// EffectWorktree creates the run's worktree and branch at the base commit.
	// Params: Path, Branch, Base. Result: Path, SHA (the worktree's HEAD).
	EffectWorktree = "worktree"
	// EffectCommit commits everything in the worktree on top of InputCommit,
	// with a "Jackstay-Effect: <effect id>" trailer. Params: Message,
	// InputCommit. Result: SHA (the new head, or InputCommit's head if the
	// tree was clean), Empty.
	EffectCommit = "commit"
	// EffectGateMaterial builds the manifest a gate shows (the diff Base..Head
	// and the named results), stores it as a blob, and reports its digest.
	// Params: Show, Base, Head, Results. Result: Digest, Manifest.
	EffectGateMaterial = "gate_material"
	// EffectGateCheck binds an approval to what the gate showed. It runs
	// after the approval, before the gate stage succeeds, and fails as
	// workspace_diverged unless the run branch is still at Head and the
	// worktree holds nothing that is not in Head. Params: Branch, Head (the
	// head the gate's material was built from). Result: SHA (the tip found).
	EffectGateCheck = "gate_check"
	// EffectFeedback stores the feedback of an agent stage visit after the
	// first (FeedbackText: why the visit started, with the tail of a
	// failing command's output read from its blob) and the visit prompt
	// that continues the stage's session with it (VisitPrompt). Params:
	// Feedback. Result: Digest (the feedback's blob), Prompt (the visit
	// prompt's blob).
	EffectFeedback = "feedback"
	// EffectSnapshot keeps the worktree of a failed run, before a fresh
	// retry resets it, as a commit on the branch tip under
	// refs/jackstay/<run>/failed/<attempt> (create-only: a ref already there
	// is kept). Run-level. Params: Path, Branch, Attempt (the failed
	// attempt, or the visit with none). Result: SHA, Ref.
	EffectSnapshot = "snapshot"
	// EffectReset resets the worktree and the run branch to Head (the run's
	// head, the fresh visit's input commit) and removes untracked files.
	// Run-level; requested once the snapshot succeeded. Params: Path,
	// Branch, Head. Result: SHA (Head).
	EffectReset = "reset"
)

// Gate kinds: the Kind of a [GateOpened].
const (
	// GateApproval is a gate stage waiting for approve or reject.
	GateApproval = "approval"
	// GateQuestion is an agent's question to a person: a call of
	// jackstay_ask_human, or a jackstay_complete with status blocked. Its
	// decision's choice is the answer: one of its options, or free text
	// when it has none.
	GateQuestion = "question"
	// GateBudget asks a person whether to extend an agent stage's budget
	// after its turn ended on it, or stop: ChoiceExtend or ChoiceStop.
	GateBudget = "budget"
	// GateAmbiguous asks a person what happened to something the engine cannot
	// safely repeat, such as a lost run-once command.
	GateAmbiguous = "ambiguous"
	// GateStraggler asks a person to stop a process that still holds an
	// exited attempt's child.lock past the stage timeout: ChoiceRecheck
	// once it is stopped, or ChoiceFail.
	GateStraggler = "straggler"
)

// Gate choices the engine understands.
const (
	ChoiceApprove = "approve"
	ChoiceReject  = "reject"
	// An ambiguous attempt gate's choices.
	ChoiceSucceeded = "succeeded"
	ChoiceFailed    = "failed"
	ChoiceRerun     = "rerun"
	// A budget gate's choices.
	ChoiceExtend = "extend"
	ChoiceStop   = "stop"
	// A straggler gate's choices.
	ChoiceRecheck = "recheck"
	ChoiceFail    = "fail"
)

// MaxAnswerBytes is the longest free-text answer to a question gate.
const MaxAnswerBytes = 16 << 10

// Stage failure classes: the Class of a [StageFailed].
const (
	ClassExit     = "exit"     // a command exited non-zero
	ClassTimeout  = "timeout"  // the stage ran past its timeout and was cancelled
	ClassRejected = "rejected" // a person rejected the gate
	// Agent stages.
	ClassAgentFailed = "agent_failed" // the agent completed with status failed
	ClassNoComplete  = "no_complete"  // the agent exited 0 without calling jackstay_complete
	ClassLost        = "lost"         // the agent's process was lost
	// ClassBudget: the agent's turn ended on its budget and a person
	// chose to stop at the budget gate.
	ClassBudget = "budget"
	// ClassStraggler: a person chose fail at a straggler gate. It fails
	// the run, never following on_fail: the straggler may still run in the
	// worktree.
	ClassStraggler = "straggler"
)

// Retry modes: the Mode of an [AttemptRetryScheduled], what the engine
// does after an agent attempt that ended without a clean done.
const (
	// RetryResume: an agent failure (lost, timed out, exited non-zero or by
	// a signal, a transient or error turn end, a second turn end without
	// jackstay_complete, or resume_unavailable). The next attempt resumes
	// the session, or starts a fresh one (Fresh). At most MaxAgentResumes
	// per stage visit.
	RetryResume = "resume"
	// RetryNudge: the agent's turn ended cleanly without jackstay_complete;
	// the next attempt resumes the session at once with a reminder. Once
	// per stage visit; not counted.
	RetryNudge = "nudge"
	// RetryLimit: the agent hit its usage limit; the next attempt resumes
	// once the window opens again. Not counted.
	RetryLimit = "limit"
	// RetryAnswer: a person answered the question gate (Gate) the attempt
	// opened, by jackstay_ask_human or a blocked jackstay_complete, after
	// its turn ended; the next attempt resumes the session at once with
	// the answer. Not counted.
	RetryAnswer = "answer"
	// RetryBudget: a person extended the budget at the budget gate (Gate);
	// the next attempt resumes the session at once with the new budget.
	// Not counted.
	RetryBudget = "budget"
)

// Cancel reasons the engine writes in [AttemptCancelRequested].
const (
	ReasonRunCancelled = "run cancelled"
	ReasonTimeout      = "timeout"
)

// Attempt kinds: the Kind of an [AttemptSpec].
const (
	// AttemptKindCommand runs a command stage's commands.
	AttemptKindCommand = "command"
	// AttemptKindAgent runs one turn of an agent stage's agent.
	AttemptKindAgent = "agent"
)

// Structural IDs. Everything inside a run is named from the stage and visit,
// so that Decide never needs a random source.

// VisitID names a visit of a stage: "verify.2". Visits count from 1. A gate
// stage's gate has this ID too.
func VisitID(stage string, visit int) string { return fmt.Sprintf("%s.%d", stage, visit) }

// AttemptID names attempt n (from 1) of a stage visit: "verify.2.a1". The
// ambiguity gate opened for a lost run-once attempt has this ID too.
func AttemptID(stage string, visit, n int) string {
	return fmt.Sprintf("%s.%d.a%d", stage, visit, n)
}

// WorktreeEffectID is the ID of the effect that creates the run's worktree.
const WorktreeEffectID = "run.worktree"

// RetrySnapshotEffectID and RetryResetEffectID name the effects of the fresh
// retry journaled at seq: "retry.12.snapshot", "retry.12.reset".
func RetrySnapshotEffectID(seq uint64) string { return fmt.Sprintf("retry.%d.snapshot", seq) }

// RetryResetEffectID: see RetrySnapshotEffectID.
func RetryResetEffectID(seq uint64) string { return fmt.Sprintf("retry.%d.reset", seq) }

// CommitEffectID names the commit effect of a command stage visit:
// "verify.2.commit".
func CommitEffectID(stage string, visit int) string { return VisitID(stage, visit) + ".commit" }

// MaterialEffectID names the gate-material effect of a gate stage visit:
// "approve.1.material".
func MaterialEffectID(stage string, visit int) string {
	return VisitID(stage, visit) + ".material"
}

// CheckEffectID names the approval check effect of a gate stage visit:
// "approve.1.check".
func CheckEffectID(stage string, visit int) string { return VisitID(stage, visit) + ".check" }

// FeedbackEffectID names the feedback effect of an agent stage visit after
// the first: "implement.2.feedback".
func FeedbackEffectID(stage string, visit int) string { return VisitID(stage, visit) + ".feedback" }

// QuestionGateID names question n (from 1) of a stage visit:
// "spec.1.q1".
func QuestionGateID(stage string, visit, n int) string {
	return fmt.Sprintf("%s.q%d", VisitID(stage, visit), n)
}

// BudgetGateID names the budget gate of an agent attempt whose turn ended
// on its budget: "implement.1.a2.budget".
func BudgetGateID(stage string, visit, n int) string { return AttemptID(stage, visit, n) + ".budget" }

// RunCreated is the first record of a run's journal. It carries everything
// the run needs to be rebuilt without reading anything else.
type RunCreated struct {
	// Workflow is the parsed workflow the run follows, fixed for its life.
	Workflow *workflow.Workflow `json:"workflow"`
	// WorkflowDigest is workflow.Digest of the file's bytes.
	WorkflowDigest string `json:"workflow_digest"`
	// WorkflowBlob is the file's bytes in the blob store.
	WorkflowBlob blob.Ref `json:"workflow_blob"`
	// Repo is the repository's root directory.
	Repo string `json:"repo"`
	// BaseCommit is the full SHA the run starts from.
	BaseCommit string `json:"base_commit"`
	// Branch is the branch the run's worktree works on.
	Branch string `json:"branch"`
	// Worktree is the path of the run's worktree.
	Worktree string `json:"worktree"`
	// Intent is the text given to "jackstay run".
	Intent string `json:"intent"`
	// EnvDigest is the digest of the non-secret environment captured at
	// creation, stored as a blob.
	EnvDigest string `json:"env_digest,omitempty"`
	// Files maps every prompt and fake agent script the run's agent stages
	// use to the digest of its blob: a file under .jackstay/ by its
	// slash-separated path there ("prompts/spec.md", "fake/spec.json"), a
	// built-in prompt as "builtin:<name>". A run never reads them from the
	// repository again.
	Files map[string]string `json:"files,omitempty"`
	// Runners maps each agent the agent stages use to the runner chosen
	// for it when the run was created: its runner, or its fallback when
	// the runner cannot run.
	Runners map[string]string `json:"runners,omitempty"`
	// RunnerPaths maps each runner in Runners whose agent is a program of
	// the user's ("claude") to the absolute path of its executable, found
	// on the run's PATH when the run was created. Attempts launch that
	// path, never a name looked up again.
	RunnerPaths map[string]string `json:"runner_paths,omitempty"`
}

// RunRecovered is a run's first record in a new daemon epoch.
type RunRecovered struct {
	Epoch      uint64 `json:"epoch"`
	LedgerSeq  uint64 `json:"ledger_seq"`
	LedgerHash string `json:"ledger_hash"`
}

// RunFailed puts the run to rest in the failed state until a retry.
type RunFailed struct {
	Reason string `json:"reason"`
}

// RunRetried is appended by the command handler for "jackstay retry". It
// re-enters Stage with a new visit; an empty Stage means the stage the run
// failed in. If the worktree was never made, the run goes back to preparing.
//
// Fresh ("jackstay retry --fresh") first keeps the failed tree as a
// snapshot (EffectSnapshot, under refs/jackstay/<run>/failed/<attempt>) and
// then resets the worktree to the run's head, the new visit's input commit
// (EffectReset); the visit's StageFrom says so, and an agent stage starts a
// new session. A fresh retry needs a stage to have been entered.
type RunRetried struct {
	Stage string `json:"stage,omitempty"`
	Fresh bool   `json:"fresh,omitempty"`
}

// RunCancelRequested is appended by the command handler for "jackstay
// cancel".
type RunCancelRequested struct {
	Reason string `json:"reason,omitempty"`
}

// RunCancelled ends a cancelled run once its attempts have settled.
type RunCancelled struct{}

// RunCompleted ends a run whose last stage succeeded.
type RunCompleted struct {
	// Head is the run's final commit.
	Head string `json:"head,omitempty"`
}

// CommandRejected records a command the handler refused, so a redelivered
// command gets the same answer.
type CommandRejected struct {
	Command string `json:"command,omitempty"`
	Reason  string `json:"reason"`
	// Code is the ReplyError code the rejection answers with.
	Code string `json:"code,omitempty"`
	// Run names the run a ledger rejection was about (a run journal's
	// rejection has it in the envelope).
	Run string `json:"run,omitempty"`
}

// StageEntered starts a visit of a stage. Stage and Visit are in the record's
// envelope.
type StageEntered struct {
	// Kind is the stage's type: workflow.TypeCommand or workflow.TypeGate.
	Kind string `json:"kind"`
	// From says why the run came here when it was not a plain step forward:
	// an on_fail or on_reject loop, or a retry.
	From *StageFrom `json:"from,omitempty"`
	// InputCommit is the commit the visit starts from.
	InputCommit string `json:"input_commit"`
}

// StageFrom names the stage visit a loop or retry came from, and why.
// Reason is the failure's reason for an on_fail or on_reject loop (with
// Class its failure class), FromResult for an on_result loop, and
// FromRetried for a retry.
//
// A fresh retry's StageFrom has Fresh, Failure (why the run had failed)
// and Snapshot (the ref that keeps the failed tree).
type StageFrom struct {
	Stage    string `json:"stage"`
	Visit    int    `json:"visit"`
	Reason   string `json:"reason,omitempty"`
	Class    string `json:"class,omitempty"`
	Fresh    bool   `json:"fresh,omitempty"`
	Failure  string `json:"failure,omitempty"`
	Snapshot string `json:"snapshot,omitempty"`
}

// The Reason of a StageFrom that is not a failure.
const (
	FromResult  = "result"
	FromRetried = "retried"
)

// StageSucceeded ends a visit successfully.
type StageSucceeded struct {
	// OutputCommit is the run's head after the visit.
	OutputCommit string `json:"output_commit,omitempty"`
}

// StageFailed ends a visit unsuccessfully.
type StageFailed struct {
	// Class is ClassExit, ClassTimeout or ClassRejected.
	Class string `json:"class"`
	// Reason is a person-readable detail: the exit status, or the comment a
	// rejection carried. It becomes the From.Reason of the loop it causes.
	Reason string `json:"reason,omitempty"`
}

// AttemptSpec says what an attempt runs. It is journaled in
// attempt.requested and is what the supervisor is given.
type AttemptSpec struct {
	// Kind is AttemptKindCommand or AttemptKindAgent.
	Kind string `json:"kind"`
	// Commands run in order, each with sh -c, each announced by a marker line,
	// stopping at the first that exits non-zero. Commands only.
	Commands []string `json:"commands,omitempty"`
	// Workdir is the directory they run in: the run's worktree.
	Workdir string `json:"workdir"`
	// Timeout is how long the attempt may run, counted from attempt.started.
	Timeout workflow.Duration `json:"timeout,omitzero"`
	// Idempotent says the commands may safely run again if lost.
	Idempotent bool `json:"idempotent"`
	// Secret names the workflow's env.secret variables: the supervisor
	// replaces their values in everything it records from the attempt
	// (internal/scrub). The names only; never the values.
	Secret []string `json:"secret,omitempty"`

	// The rest is for agent attempts only.

	// Agent names the workflow's agent; Runner is the runner chosen for it
	// when the run was created (run.created's runners).
	Agent  string `json:"agent,omitempty"`
	Runner string `json:"runner,omitempty"`
	// Model and Effort are the agent's (workflow.Agent's), passed to the
	// runner when set; empty leaves the runner's own default.
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
	// Session is the agent's native session ID, chosen by the engine for a
	// runner that takes a preset one (see SessionID); with Resume, the
	// session to resume.
	Session string `json:"session,omitempty"`
	Resume  bool   `json:"resume,omitempty"`
	// Policy is what the agent may do.
	Policy *AgentPolicy `json:"policy,omitempty"`
	// Prompt, Preamble and Script are the digests of blobs: the stage's
	// prompt, the preamble put before it (see Preamble), and, for the fake
	// runner, the script the fake agent follows. prompt.md is the preamble
	// and then the prompt.
	Prompt   string `json:"prompt,omitempty"`
	Preamble string `json:"preamble,omitempty"`
	Script   string `json:"script,omitempty"`
	// ResumePrompt is, for a resumed turn (Resume), the digest of the blob
	// that is its whole prompt.md: a short text (see ResumeText) rather
	// than the preamble and the prompt, which the session already holds.
	// Prompt is still the stage's prompt, which jackstay_context returns.
	ResumePrompt string `json:"resume_prompt,omitempty"`
	// Produces lists the artifacts the stage may write.
	Produces []string `json:"produces,omitempty"`
	// Artifacts are the artifacts the agent may read when the attempt was
	// requested: those of the stage's needs and produces that exist, by
	// name, at their latest version.
	Artifacts map[string]blob.Ref `json:"artifacts,omitempty"`
	// Result is the stage's result schema: each field and its values.
	Result map[string][]string `json:"result,omitempty"`
	// Feedback is the digest of the blob that says why the visit started
	// (FeedbackText), for a visit after the first: context.json's
	// feedback.
	Feedback string `json:"feedback,omitempty"`

	// Context is what the supervisor writes into context.json beyond the
	// fields above. It is never journaled: Outbox fills it from the state
	// when it lists the start of an agent attempt.
	Context *AgentContext `json:"-"`
}

// AgentPolicy is an agent stage's access, network, shell allow-list and
// budget.
type AgentPolicy struct {
	Access    string       `json:"access"`
	Network   string       `json:"network"`
	Shell     []string     `json:"shell,omitempty"`
	BudgetUSD workflow.USD `json:"budget_usd,omitzero"`
	// SpentUSD is what the visit's earlier attempts cost, as their agents
	// reported it (each invocation's own cost, summed). An agent that can
	// cap itself is given BudgetUSD less this.
	SpentUSD float64 `json:"spent_usd,omitempty"`
}

// AgentContext is the run's state an agent attempt is told about when it
// starts: the run's intent, the notes left so far, and the answers to the
// questions of its stage visit.
type AgentContext struct {
	Intent  string
	Notes   []Note
	Answers []QuestionAnswer
	// Repo is the run's repository (RunCreated.Repo), whose common git
	// directory an agent's sandbox must not write.
	Repo string
	// RunnerPath is the executable of the attempt's runner, as
	// RunCreated.RunnerPaths resolved it; empty for the fake runner.
	RunnerPath string
}

// QuestionAnswer is a person's answer to a question gate of a stage
// visit: QuestionID is the question_id the tool server told the agent
// (mcp.QuestionID of the asking attempt and call), Gate the gate's ID,
// Question its prompt.
type QuestionAnswer struct {
	QuestionID string
	Gate       string
	Question   string
	Answer     string
}

// AttemptRequested asks for an attempt to be started. Stage, Visit and
// Attempt (n) are in the envelope; the attempt's ID is AttemptID of them.
type AttemptRequested struct {
	Spec AttemptSpec `json:"spec"`
	// Agent-stage fields; empty for commands. Runner, Model, Effort,
	// Prompt and Preamble repeat the spec's: the runner, the model and
	// effort it is given, and the digests of the prompt and of the
	// preamble blobs, both stored before this record.
	Runner   string `json:"runner,omitempty"`
	Model    string `json:"model,omitempty"`
	Effort   string `json:"effort,omitempty"`
	Harness  string `json:"harness,omitempty"`
	Prompt   string `json:"prompt,omitempty"`
	Preamble string `json:"preamble,omitempty"`
	Policy   string `json:"policy,omitempty"`
	// ResumePrompt repeats the spec's: the digest of a resumed turn's
	// prompt, stored before this record.
	ResumePrompt string `json:"resume_prompt,omitempty"`
	// Feedback repeats the spec's: the digest of the visit's feedback.
	Feedback string `json:"feedback,omitempty"`
	// ResumeOf is the ID of the attempt this one follows after it ended
	// without succeeding (a lost command, or an agent resumed, nudged or
	// started afresh), if any.
	ResumeOf string `json:"resume_of,omitempty"`
	// Idempotent repeats Spec.Idempotent.
	Idempotent bool `json:"idempotent"`
}

// AttemptStarted records that the shim claimed the attempt. Warnings are
// what the supervisor reported about the launch that a person should know
// and that did not stop it: a search for links inside a home secret that
// was cut short, say.
type AttemptStarted struct {
	ShimPID  int      `json:"shim_pid"`
	Warnings []string `json:"warnings,omitempty"`
}

// AttemptSessionBound records the agent session an attempt runs in, as the
// agent reported it. Warning is set when it is not the session the engine
// chose (the spec's Session): recorded, not a failure.
type AttemptSessionBound struct {
	NativeSession string `json:"native_session"`
	Model         string `json:"model,omitempty"`
	Version       string `json:"version,omitempty"`
	Warning       string `json:"warning,omitempty"`
}

// Usage is what an attempt has consumed so far (M2; zero for commands).
type Usage struct {
	InputTokens  int64   `json:"input_tokens,omitempty"`
	OutputTokens int64   `json:"output_tokens,omitempty"`
	CostUSD      float64 `json:"cost_usd,omitempty"`
}

// AttemptProgress advances the attempt's output cursor.
type AttemptProgress struct {
	// Offset is the end of the last stdout line ingested.
	Offset int64 `json:"offset"`
	Usage  Usage `json:"usage,omitzero"`
}

// AttemptToolRequested ingests out/<OutSeq>.json from the attempt's spool
// (design appendix I, "Tool call"). Its cause is "out:<attempt id>/<OutSeq>".
// Args are the call's arguments in json.Marshal's fixed-point form, or, when
// they are too long to journal (over MaxInlineArgs bytes), ArgsBlob names a
// blob holding them. A spool file that is not a valid request is journaled
// too, so the attempt moves past it: Tool is empty and Error says why. For
// jackstay_artifact_write the supervisor stores the content as a blob,
// named by ContentBlob, and Args keep only the name.
type AttemptToolRequested struct {
	OutSeq      uint64          `json:"out_seq"`
	Tool        string          `json:"tool"`
	Args        json.RawMessage `json:"args,omitempty"`
	ArgsBlob    *blob.Ref       `json:"args_blob,omitempty"`
	ContentBlob *blob.Ref       `json:"content_blob,omitempty"`
	CallID      string          `json:"call_id,omitempty"`
	Error       string          `json:"error,omitempty"`
}

// MaxInlineArgs is the longest a tool call's arguments may be to go into
// attempt.tool_requested itself; longer ones go to the blob store, so a
// record stays well under journal.MaxRecord.
const MaxInlineArgs = 256 << 10

// AttemptToolAnswered records the answer to request OutSeq, which is written
// to in/<OutSeq>.json. Answer is the reply's body as the tool server reads
// it, without its version and sequence number: {"ok": true, "result": ...}
// or {"ok": false, "error": {"code": ..., "message": ...}}, in json.Marshal's
// fixed-point form.
type AttemptToolAnswered struct {
	OutSeq uint64          `json:"out_seq"`
	Answer json.RawMessage `json:"answer"`
}

// AttemptParked records that an agent attempt ended and its stage visit
// waits on a gate the attempt opened: a question (its turn ended without
// jackstay_complete, or it completed blocked) or its budget gate.
type AttemptParked struct {
	Gate string `json:"gate"`
}

// AttemptHeld is the data of attempt.held: the attempt's child exited (the
// shim wrote exit.json and let go of shim.lock), but a process it started
// still holds child.lock, so the end is not reported (design appendix E).
// Journaled once per attempt. Past the stage timeout it opens a straggler
// gate.
type AttemptHeld struct {
	// Code and Signal are what exit.json says of the child.
	Code   int    `json:"code"`
	Signal string `json:"signal,omitempty"`
	// ChildLock is the path of the held child.lock.
	ChildLock string `json:"child_lock"`
	// ShimDied: the shim died without writing exit.json, so the child's
	// exit is unknown (Code and Signal are zero); what holds child.lock
	// may be the child itself.
	ShimDied bool `json:"shim_died,omitempty"`
}

// AttemptCompleted records an agent's accepted jackstay_complete: tool call
// OutSeq, checked again by the engine. Status is done, failed or blocked.
type AttemptCompleted struct {
	OutSeq  uint64            `json:"out_seq"`
	Status  string            `json:"status"`
	Summary string            `json:"summary"`
	Result  map[string]string `json:"result,omitempty"`
}

// AttemptCancelRequested asks for the attempt's process to be stopped.
type AttemptCancelRequested struct {
	// Reason is ReasonRunCancelled or ReasonTimeout.
	Reason string `json:"reason"`
}

// AttemptExited records how the attempt's process ended.
type AttemptExited struct {
	// Code is the exit status; it is meaningful when Signal is empty.
	Code   int    `json:"code"`
	Signal string `json:"signal,omitempty"`
	// Offset is the end of the output ingested: a size of stdout.log as
	// written, which differs from Stdout's size when values were scrubbed.
	Offset int64 `json:"offset"`
	// Stdout is the attempt's whole output, stored as a blob, and Stderr
	// its stderr.log, both with every env.secret value replaced.
	Stdout *blob.Ref `json:"stdout,omitempty"`
	Stderr *blob.Ref `json:"stderr,omitempty"`
	// Scrubbed counts, by variable name, the env.secret values replaced in
	// everything recorded from the attempt: its output, and, for an agent,
	// its tool calls. Names only; never the values.
	Scrubbed map[string]int `json:"scrubbed,omitempty"`
	// TurnEnded is why an agent's last turn ended, as its decoder reported
	// it (runner.Reason*), and Usage what the agent used in all. Agents
	// only.
	TurnEnded string `json:"turn_ended,omitempty"`
	Usage     Usage  `json:"usage,omitzero"`
	// ResetAt is, for a turn that ended on its usage limit, when the agent
	// said the limit resets, if it did.
	ResetAt *time.Time `json:"reset_at,omitempty"`
}

// AttemptLost records that the attempt's process is gone with no exit
// status (a crash or a reboot), or never started and never will.
type AttemptLost struct {
	Reason string `json:"reason"`
	// CannotStart says the attempt can never start (its runner is not
	// supported, a blob it needs is missing or does not match its
	// digest): it is not retried.
	CannotStart bool `json:"cannot_start,omitempty"`
}

// AttemptRetryScheduled records what the engine does after an agent
// attempt (the one the record names) ended without a clean done, and
// when: the next attempt is requested at At, which a restart reads back,
// so a wait survives one. Count is, for RetryResume, which of the
// MaxAgentResumes of the visit this is; for RetryLimit, how many limits
// in a row the visit has hit; 1 for RetryNudge. Class says why the attempt
// ended (a ClassX, or the turn-end reason), Reason in words. Fresh says
// the next attempt starts a new session instead of resuming. Gate names
// the gate whose decision this follows, for RetryAnswer and RetryBudget.
//
// The next attempt is never requested while a gate of the visit is open:
// a resume after a failure waits for the answer to a question still open.
type AttemptRetryScheduled struct {
	Mode   string    `json:"mode"`
	At     time.Time `json:"at"`
	Count  int       `json:"count"`
	Class  string    `json:"class"`
	Reason string    `json:"reason,omitempty"`
	Fresh  bool      `json:"fresh,omitempty"`
	Gate   string    `json:"gate,omitempty"`
}

// GateSubject is what a gate shows. A decision must echo Digest as seen.
type GateSubject struct {
	// Kind is "manifest" for an approval gate, "attempt" for an ambiguity
	// gate, "question" for a question gate (the digest of its question
	// and options, see QuestionDigest) and "budget" for a budget gate.
	Kind string `json:"kind"`
	// Digest is the lowercase hex SHA-256 of the subject.
	Digest string `json:"digest"`
	// Manifest is the manifest blob, for an approval gate.
	Manifest *blob.Ref `json:"manifest,omitempty"`
}

// GateOpened opens a gate. Stage and Visit (and Attempt, for an ambiguity,
// question or budget gate) are in the envelope.
type GateOpened struct {
	// Gate is the gate's ID: VisitID for a gate stage, AttemptID for an
	// ambiguity gate, QuestionGateID for a question, BudgetGateID for a
	// budget gate.
	Gate string `json:"gate"`
	// Kind is GateApproval, GateQuestion, GateAmbiguous or GateBudget.
	Kind    string      `json:"kind"`
	Subject GateSubject `json:"subject"`
	// Options are the choices a decision may make. A question gate may
	// have none: its answer is then free text.
	Options []string `json:"options"`
	// Prompt says to a person what is being asked: a question gate's
	// question ("blocked: <summary>" for a blocked completion).
	Prompt string `json:"prompt,omitempty"`
	// OutSeq is, for a question gate, the tool call that asked it: the
	// attempt's jackstay_ask_human, or its blocked jackstay_complete.
	OutSeq uint64 `json:"out_seq,omitempty"`
	// Expires is how long the gate waits, counted from this record's ts; zero
	// means it never expires.
	Expires workflow.Duration `json:"expires,omitzero"`
}

// GateDecided is appended by the command handler for "jackstay approve",
// "reject" or "decide", after [CheckGateDecision] accepts it.
type GateDecided struct {
	Gate    string `json:"gate"`
	Choice  string `json:"choice"`
	Seen    string `json:"seen"`
	Comment string `json:"comment,omitempty"`
}

// GateExpired closes a gate whose time ran out.
type GateExpired struct {
	Gate string `json:"gate"`
}

// GateSuperseded closes a gate that no longer matters, such as one still
// open when the run is cancelled.
type GateSuperseded struct {
	Gate string `json:"gate"`
}

// EffectParams are an effect's inputs. Which fields apply depends on the
// effect's kind (see the Effect* constants); the rest are empty.
type EffectParams struct {
	// Worktree.
	Path   string `json:"path,omitempty"`
	Branch string `json:"branch,omitempty"`
	// Worktree (the base commit) and gate material (the diff's base).
	Base string `json:"base,omitempty"`
	// Commit.
	Message     string `json:"message,omitempty"`
	InputCommit string `json:"input_commit,omitempty"`
	// Gate material, and gate check (Branch and Head).
	Show    []string               `json:"show,omitempty"`
	Head    string                 `json:"head,omitempty"`
	Results map[string]StageResult `json:"results,omitempty"`
	// Gate material: the artifacts the gate shows, at their latest version.
	Artifacts map[string]blob.Ref `json:"artifacts,omitempty"`
	// Gate material: the artifacts the gate's show list names that no
	// stage has written, shown as not written.
	Missing []string `json:"missing,omitempty"`
	// Feedback: why an agent stage visit after the first started.
	Feedback *Feedback `json:"feedback,omitempty"`
	// Snapshot: the attempt whose tree it keeps.
	Attempt string `json:"attempt,omitempty"`
}

// StageResult is the latest result of a command stage, as a gate shows it.
type StageResult struct {
	Attempt string    `json:"attempt"`
	Code    int       `json:"code"`
	Stdout  *blob.Ref `json:"stdout,omitempty"`
}

// EffectSpec is an effect to perform: what effect.requested carries and what
// an executor is given.
type EffectSpec struct {
	Kind   string       `json:"kind"`
	Params EffectParams `json:"params"`
	// Try counts requests of this effect, from 1.
	Try int `json:"try"`
}

// EffectRequested asks for an effect. The effect ID is the record's Effect
// envelope field.
type EffectRequested = EffectSpec

// EffectResult is what a succeeded effect reports. Which fields apply depends
// on the effect's kind.
type EffectResult struct {
	// Worktree.
	Path string `json:"path,omitempty"`
	// Worktree (its HEAD), commit (the new head) and gate check (the
	// branch tip).
	SHA string `json:"sha,omitempty"`
	// Commit: the tree was clean, so SHA is the input commit.
	Empty bool `json:"empty,omitempty"`
	// Gate material (the manifest's), and feedback (the feedback blob's).
	Digest   string    `json:"digest,omitempty"`
	Manifest *blob.Ref `json:"manifest,omitempty"`
	// Feedback: the digest of the visit prompt (VisitPrompt), which
	// continues the stage's earlier session.
	Prompt string `json:"prompt,omitempty"`
	// Snapshot: the ref that keeps the failed tree.
	Ref string `json:"ref,omitempty"`
}

// EffectSucceeded records an effect's success.
type EffectSucceeded struct {
	Result EffectResult `json:"result"`
	// Reconciled says the effect was found already done.
	Reconciled bool `json:"reconciled,omitempty"`
}

// EffectFailed records an effect's failure. A retryable failure is requested
// again, up to MaxEffectTries in all; any other fails the run.
type EffectFailed struct {
	Error     string `json:"error"`
	Retryable bool   `json:"retryable,omitempty"`
}

// EffectAmbiguous records that an effect's outcome cannot be determined.
type EffectAmbiguous struct {
	Evidence string `json:"evidence"`
}

// EffectResolved settles an ambiguous effect: As is "succeeded" or "failed".
type EffectResolved struct {
	As   string `json:"as"`
	Gate string `json:"gate,omitempty"`
}

// ArtifactRecorded names a blob a stage produced. OutSeq is the agent's
// jackstay_artifact_write call it records (the record names the attempt).
type ArtifactRecorded struct {
	Name   string   `json:"name"`
	Blob   blob.Ref `json:"blob"`
	OutSeq uint64   `json:"out_seq,omitempty"`
}

// NoteAdded is a free-text note on the run. OutSeq is the agent's
// jackstay_note call it records, when an agent left it (the record names
// the attempt).
type NoteAdded struct {
	Text   string `json:"text"`
	OutSeq uint64 `json:"out_seq,omitempty"`
}

// BudgetExceeded records an agent stage over its budget (M2).
type BudgetExceeded struct {
	Scope string  `json:"scope"`
	Dim   string  `json:"dim"`
	Limit float64 `json:"limit"`
	Used  float64 `json:"used"`
}

// BudgetExtended records the new budget of an agent stage visit after a
// person chose extend at its budget gate Gate: Limit, in dollars, is
// twice the budget the turn ended on (at most workflow.MaxUSD); absent
// for a stage with no budget, which keeps none. The visit's later
// attempts run with it.
type BudgetExtended struct {
	Limit workflow.USD `json:"limit,omitzero"`
	Gate  string       `json:"gate"`
}

// Feedback origins: the Origin of a [Feedback], why a visit started.
const (
	// FeedbackFail: an on_fail loop from a failed stage (a command stage's
	// failing commands, or an agent stage's failure class and reason).
	FeedbackFail = "on_fail"
	// FeedbackResult: an on_result loop from an agent stage's result.
	FeedbackResult = "on_result"
	// FeedbackReject: an on_reject loop from a rejected gate.
	FeedbackReject = "on_reject"
	// FeedbackRetry: jackstay retry.
	FeedbackRetry = "retry"
	// FeedbackReturn: the run went back to an earlier stage and came
	// forward to this one again.
	FeedbackReturn = "return"
)

// Feedback says why an agent stage visit after the first started: the
// params of its feedback effect, all from the journal. FeedbackText turns
// it into the text the agent reads.
type Feedback struct {
	// Stage and Visit are the visit the feedback is for.
	Stage string `json:"stage"`
	Visit int    `json:"visit"`
	// Origin is one of the Feedback* origins; From is the stage visit the
	// run came from (for FeedbackReturn, the latest that sent the run
	// back, if any).
	Origin string     `json:"origin"`
	From   *StageFrom `json:"from,omitempty"`
	// Class and Reason are the sending visit's failure (on_fail,
	// on_reject: Reason is the rejection's comment).
	Class  string `json:"class,omitempty"`
	Reason string `json:"reason,omitempty"`
	// A failed command stage: its commands, the attempt that failed, how
	// it exited, and its output (the tail of which the text quotes).
	Commands []string  `json:"commands,omitempty"`
	Attempt  string    `json:"attempt,omitempty"`
	Code     int       `json:"code,omitempty"`
	Signal   string    `json:"signal,omitempty"`
	Output   *blob.Ref `json:"output,omitempty"`
	// An agent stage's result (on_result): the result, the summary of the
	// completion that gave it, and the artifacts that visit wrote.
	Result    map[string]string `json:"result,omitempty"`
	Summary   string            `json:"summary,omitempty"`
	Artifacts []string          `json:"artifacts,omitempty"`
	// A fresh retry (From.Fresh): the commit the worktree was reset to.
	// Reason is why the run had failed.
	Head string `json:"head,omitempty"`
}
