package engine

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"

	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/workflow"
)

// MaxEffectTries is how many times an effect is requested in all when it
// keeps failing with a retryable error.
const MaxEffectTries = 3

// Evolve folds the record r into s and returns the new state. It never
// changes s: the returned state is a clone with r applied.
//
// Evolve checks that r is a legal next step: that it follows the chain s has
// folded (next seq, matching prev, no epoch regression), that its type is
// known, that its data decodes, that each state machine it touches allows it
// (design appendix B), and that its cause, if any, has not been seen before.
// An illegal record yields an error wrapping ErrIllegal that names the
// record's seq and the states involved; any error means the journal cannot be
// folded and poisons the run. On error Evolve returns s unchanged.
func Evolve(s RunState, r journal.Record) (RunState, error) {
	if err := checkChain(s, r); err != nil {
		return s, err
	}
	a, ok := appliers[r.Type]
	if !ok {
		return s, fmt.Errorf("engine: seq %d: unknown event type %q", r.Seq, r.Type)
	}
	switch {
	case s.Status == StatusNone && r.Type != EventRunCreated:
		return s, illegal(r, "the run has no run.created yet")
	case s.Status.Terminal():
		return s, illegal(r, "the run is %s", s.Status)
	}
	if r.Cause != "" {
		if seq, dup := s.Seen[r.Cause]; dup {
			return s, illegal(r, "cause %q was already consumed at seq %d", r.Cause, seq)
		}
	}
	n := s.Clone()
	if err := a.apply(&n, r); err != nil {
		return s, err
	}
	if r.Cause != "" {
		n.Seen[r.Cause] = r.Seq
	}
	n.Epoch = r.Epoch
	n.Last = Head{Seq: r.Seq, Hash: r.Hash, TS: r.TS}
	return n, nil
}

// IsKnownType reports whether Evolve knows event type t.
func IsKnownType(t string) bool {
	_, ok := appliers[t]
	return ok
}

// EventTypes returns every event type Evolve knows, sorted.
func EventTypes() []string {
	return slices.Sorted(maps.Keys(appliers))
}

// PayloadType returns the type Evolve decodes event type t's data into.
// Readers that walk the schema (verify's blob references) use it to stay
// tied to this file's structs.
func PayloadType(t string) (reflect.Type, bool) {
	a, ok := appliers[t]
	return a.data, ok
}

// Skip moves s past r, a record of a type Evolve does not know, without
// applying it: r must follow the chain s has folded, come after run.created
// and before the run ended, and carry no cause s has seen. Then only s's
// chain position (Last, Epoch) changes, and its cause, if any, is recorded
// in Seen as consumed. Readers (jackstay status, show, attach, verify) skip
// records a later version may write this way; the daemon does not, and
// folds with Evolve alone, so an unknown type still fails its run closed.
// On error Skip returns s unchanged.
func Skip(s RunState, r journal.Record) (RunState, error) {
	if IsKnownType(r.Type) {
		return s, fmt.Errorf("engine: seq %d: %s is a known event type and is not skipped", r.Seq, r.Type)
	}
	if err := checkChain(s, r); err != nil {
		return s, err
	}
	switch {
	case s.Status == StatusNone:
		return s, illegal(r, "the run has no run.created yet")
	case s.Status.Terminal():
		return s, illegal(r, "the run is %s", s.Status)
	}
	if r.Cause != "" {
		if seq, dup := s.Seen[r.Cause]; dup {
			return s, illegal(r, "cause %q was already consumed at seq %d", r.Cause, seq)
		}
	}
	n := s.Clone()
	if r.Cause != "" {
		n.Seen[r.Cause] = r.Seq
	}
	n.Epoch = r.Epoch
	n.Last = Head{Seq: r.Seq, Hash: r.Hash, TS: r.TS}
	return n, nil
}

// checkChain checks that r is the record after the last one s folded.
func checkChain(s RunState, r journal.Record) error {
	if r.Seq != s.Last.Seq+1 {
		return illegal(r, "seq does not follow %d", s.Last.Seq)
	}
	if s.Last.Seq > 0 && r.Prev != s.Last.Hash {
		return illegal(r, "prev %s is not the hash of seq %d", r.Prev, s.Last.Seq)
	}
	if r.Epoch < s.Epoch {
		return illegal(r, "epoch %d is below %d", r.Epoch, s.Epoch)
	}
	if r.TS.Before(s.Last.TS) {
		return illegal(r, "ts %s is before %s", r.TS, s.Last.TS)
	}
	return nil
}

// illegal makes an ErrIllegal error naming r.
func illegal(r journal.Record, format string, args ...any) error {
	return fmt.Errorf("%w: seq %d %s: %s", ErrIllegal, r.Seq, r.Type, fmt.Sprintf(format, args...))
}

// decodeData decodes r's data into a T.
func decodeData[T any](r journal.Record) (T, error) {
	var v T
	if err := json.Unmarshal(r.Data, &v); err != nil {
		return v, fmt.Errorf("engine: seq %d %s: bad data: %w", r.Seq, r.Type, err)
	}
	return v, nil
}

// applier applies one event type: apply decodes the data into a value of
// type data and folds it.
type applier struct {
	apply func(*RunState, journal.Record) error
	data  reflect.Type
}

// on adapts a typed applier to the table.
func on[T any](f func(s *RunState, r journal.Record, d T) error) applier {
	return applier{
		apply: func(s *RunState, r journal.Record) error {
			d, err := decodeData[T](r)
			if err != nil {
				return err
			}
			return f(s, r, d)
		},
		data: reflect.TypeFor[T](),
	}
}

// appliers applies each event type to a state that Evolve has already
// cloned. An applier that returns an error leaves Evolve to discard the clone.
var appliers map[string]applier

func init() {
	appliers = map[string]applier{
		EventRunCreated:         on(applyRunCreated),
		EventRunRecovered:       on(func(*RunState, journal.Record, RunRecovered) error { return nil }),
		EventRunFailed:          on(applyRunFailed),
		EventRunRetried:         on(applyRunRetried),
		EventRunCancelRequested: on(applyRunCancelRequested),
		EventRunCancelled:       on(applyRunCancelled),
		EventRunCompleted:       on(applyRunCompleted),
		EventCommandRejected:    on(func(*RunState, journal.Record, CommandRejected) error { return nil }),

		EventStageEntered:   on(applyStageEntered),
		EventStageSucceeded: on(applyStageSucceeded),
		EventStageFailed:    on(applyStageFailed),

		EventAttemptRequested:       on(applyAttemptRequested),
		EventAttemptStarted:         on(applyAttemptStarted),
		EventAttemptSessionBound:    on(applyAttemptSessionBound),
		EventAttemptProgress:        on(applyAttemptProgress),
		EventAttemptToolRequested:   on(applyAttemptToolRequested),
		EventAttemptToolAnswered:    on(applyAttemptToolAnswered),
		EventAttemptParked:          on(applyAttemptParked),
		EventAttemptHeld:            on(applyAttemptHeld),
		EventAttemptCompleted:       on(applyAttemptCompleted),
		EventAttemptCancelRequested: on(applyAttemptCancelRequested),
		EventAttemptExited:          on(applyAttemptExited),
		EventAttemptLost:            on(applyAttemptLost),
		EventAttemptRetryScheduled:  on(applyAttemptRetryScheduled),

		EventGateOpened:     on(applyGateOpened),
		EventGateDecided:    on(applyGateDecided),
		EventGateExpired:    on(applyGateClosed[GateExpired](GateStatusExpired, func(d GateExpired) string { return d.Gate })),
		EventGateSuperseded: on(applyGateClosed[GateSuperseded](GateStatusSuperseded, func(d GateSuperseded) string { return d.Gate })),

		EventEffectRequested: on(applyEffectRequested),
		EventEffectSucceeded: on(applyEffectSucceeded),
		EventEffectFailed:    on(applyEffectFailed),
		EventEffectAmbiguous: on(applyEffectAmbiguous),
		EventEffectResolved:  on(applyEffectResolved),

		EventArtifactRecorded: on(applyArtifactRecorded),
		EventNoteAdded:        on(applyNoteAdded),
		// budget.exceeded is accepted and changes nothing: budgets enforced
		// by the harness are M3.
		EventBudgetExceeded: on(func(*RunState, journal.Record, BudgetExceeded) error { return nil }),
		EventBudgetExtended: on(applyBudgetExtended),
	}
}

// wantStatus checks that the run is in one of the given states.
func wantStatus(s *RunState, r journal.Record, ok ...Status) error {
	if slices.Contains(ok, s.Status) {
		return nil
	}
	return illegal(r, "the run is %s, want %v", statusName(s.Status), ok)
}

func statusName(st Status) string {
	if st == StatusNone {
		return "(none)"
	}
	return string(st)
}

// --- run ---

func applyRunCreated(s *RunState, r journal.Record, d RunCreated) error {
	if s.Status != StatusNone {
		return illegal(r, "the run is %s, want (none)", s.Status)
	}
	if d.Workflow == nil || len(d.Workflow.Stages) == 0 {
		return illegal(r, "the run has no workflow stages")
	}
	for _, st := range d.Workflow.Stages {
		if !workflow.ValidStageID(st.ID) {
			return illegal(r, "stage ID %q is not one the workflow parser accepts", st.ID)
		}
	}
	*s = RunState{
		Run:        r.Run,
		Status:     StatusPreparing,
		Workflow:   d.Workflow,
		Created:    d,
		Worktree:   d.Worktree,
		BaseCommit: d.BaseCommit,
		Head:       d.BaseCommit,
		Stage:      -1,
		Visits:     map[string]int{},
		Loops:      map[string]int{},
		Budgets:    map[string]workflow.USD{},
		Attempts:   map[string]Attempt{},
		Effects:    map[string]Effect{},
		Gates:      map[string]Gate{},
		Seen:       map[string]uint64{},
		Artifacts:  map[string]blob.Ref{},
	}
	return nil
}

func applyRunFailed(s *RunState, r journal.Record, d RunFailed) error {
	if err := wantStatus(s, r, StatusPreparing, StatusRunning); err != nil {
		return err
	}
	if live := s.LiveAttempts(); len(live) > 0 {
		return illegal(r, "attempt %s is still live", live[0])
	}
	s.Status = StatusFailed
	s.Reason = d.Reason
	return nil
}

func applyRunRetried(s *RunState, r journal.Record, d RunRetried) error {
	if err := wantStatus(s, r, StatusFailed); err != nil {
		return err
	}
	if err := checkRetryStage(*s, d.Stage); err != nil {
		return illegal(r, "%v", err)
	}
	if err := checkRetryFresh(*s, d.Fresh); err != nil {
		return illegal(r, "%v", err)
	}
	s.RetryFresh, s.RetryFailure = d.Fresh, ""
	if d.Fresh {
		s.RetryFailure = s.Reason
	}
	s.Reason = ""
	s.RetriedSeq = r.Seq
	s.Loops = map[string]int{}
	if s.Stage < 0 {
		// The worktree was never made: prepare again.
		s.Status = StatusPreparing
		return nil
	}
	s.Status = StatusRunning
	s.RetryStage = d.Stage
	if s.RetryStage == "" {
		s.RetryStage = s.Workflow.Stages[s.Stage].ID
	}
	return nil
}

// checkRetryFresh checks that a fresh retry has a tree to reset: a stage
// was entered.
func checkRetryFresh(s RunState, fresh bool) error {
	if fresh && s.Stage < 0 {
		return fmt.Errorf("%w: no stage was entered, so there is no worktree to reset; retry without --fresh", ErrIllegal)
	}
	return nil
}

// checkRetryStage checks that a retry may re-enter stage: the current stage
// or an earlier one ("" means the current one). Before any stage was entered
// only "" or the first stage will do.
func checkRetryStage(s RunState, stage string) error {
	if stage == "" {
		return nil
	}
	_, idx, ok := s.Workflow.Stage(stage)
	if !ok {
		return fmt.Errorf("%w: no stage %q", ErrNotFound, stage)
	}
	cur := max(s.Stage, 0)
	if idx > cur {
		return fmt.Errorf("%w: stage %q comes after the stage the run failed in", ErrIllegal, stage)
	}
	return nil
}

func applyRunCancelRequested(s *RunState, r journal.Record, d RunCancelRequested) error {
	if err := wantStatus(s, r, StatusPreparing, StatusRunning, StatusFailed); err != nil {
		return err
	}
	s.Status = StatusCancelling
	s.Reason = d.Reason
	if s.Reason == "" {
		s.Reason = "cancelled"
	}
	return nil
}

func applyRunCancelled(s *RunState, r journal.Record, _ RunCancelled) error {
	if err := wantStatus(s, r, StatusCancelling); err != nil {
		return err
	}
	if live := s.LiveAttempts(); len(live) > 0 {
		return illegal(r, "attempt %s is still live", live[0])
	}
	if busy := s.EffectsInFlight(); len(busy) > 0 {
		return illegal(r, "effect %s is still in flight", busy[0])
	}
	s.Status = StatusCancelled
	return nil
}

func applyRunCompleted(s *RunState, r journal.Record, _ RunCompleted) error {
	if err := wantStatus(s, r, StatusRunning); err != nil {
		return err
	}
	if s.Phase != PhaseSucceeded || s.Stage != len(s.Workflow.Stages)-1 {
		return illegal(r, "the last stage has not succeeded (stage %d of %d is %s)",
			s.Stage+1, len(s.Workflow.Stages), phaseName(s.Phase))
	}
	if idx, ok := resultTarget(*s); ok {
		return illegal(r, "the last stage's result sends the run back to %s", s.Workflow.Stages[idx].ID)
	}
	s.Status = StatusCompleted
	return nil
}

func phaseName(p Phase) string {
	if p == PhaseNone {
		return "(none)"
	}
	return string(p)
}

// --- stage ---

// enterTarget returns the index of the stage the run may enter next, or an
// error saying why none may be entered now.
func enterTarget(s *RunState) (allowed []int, why string) {
	switch {
	case s.Status == StatusPreparing:
		if e, ok := s.Effects[WorktreeEffectID]; !ok || e.Status != EffectStatusSucceeded {
			return nil, "the worktree is not ready"
		}
		if s.Stage >= 0 {
			return nil, "a stage was already entered"
		}
		return []int{0}, ""
	case s.Status != StatusRunning:
		return nil, fmt.Sprintf("the run is %s", statusName(s.Status))
	case s.RetryStage != "":
		_, idx, _ := s.Workflow.Stage(s.RetryStage)
		return []int{idx}, ""
	case s.Phase == PhaseSucceeded:
		// A result that names an on_result target sends the run back
		// there (or, past the loop cap, fails it); nothing else.
		if idx, ok := resultTarget(*s); ok {
			return []int{idx}, ""
		}
		if s.Stage+1 >= len(s.Workflow.Stages) {
			return nil, "the last stage has succeeded"
		}
		return []int{s.Stage + 1}, ""
	case s.Phase == PhaseFailed:
		cur := s.Workflow.Stages[s.Stage]
		for _, target := range []string{cur.OnFail, cur.OnReject} {
			if _, idx, ok := s.Workflow.Stage(target); ok {
				allowed = append(allowed, idx)
			}
		}
		if len(allowed) == 0 {
			return nil, fmt.Sprintf("stage %s failed and loops nowhere", cur.ID)
		}
		return allowed, ""
	default:
		return nil, fmt.Sprintf("stage visit %s is %s", VisitID(s.Workflow.Stages[s.Stage].ID, s.Visit), phaseName(s.Phase))
	}
}

func applyStageEntered(s *RunState, r journal.Record, d StageEntered) error {
	allowed, why := enterTarget(s)
	if why != "" {
		return illegal(r, "cannot enter %s: %s", VisitID(r.Stage, r.Visit), why)
	}
	st, idx, ok := s.Workflow.Stage(r.Stage)
	if !ok || !slices.Contains(allowed, idx) {
		var names []string
		for _, i := range allowed {
			names = append(names, s.Workflow.Stages[i].ID)
		}
		return illegal(r, "cannot enter stage %q: the next stage is one of %v", r.Stage, names)
	}
	if want := s.Visits[st.ID] + 1; r.Visit != want {
		return illegal(r, "visit %d of %s, want %d", r.Visit, st.ID, want)
	}
	if d.Kind != st.Type {
		return illegal(r, "kind %q, but stage %s is %q", d.Kind, st.ID, st.Type)
	}
	if live := s.LiveAttempts(); len(live) > 0 {
		return illegal(r, "attempt %s is still live", live[0])
	}
	if open := s.OpenGates(); len(open) > 0 {
		return illegal(r, "gate %s is still open", open[0])
	}
	fresh := d.From != nil && d.From.Fresh
	switch {
	case fresh && !s.RetryFresh:
		return illegal(r, "the visit says it is a fresh retry's, but no fresh retry is pending")
	case s.RetryFresh && !fresh:
		return illegal(r, "a fresh retry is pending, but the visit does not say it is fresh")
	case s.RetryFresh:
		if e := s.Effects[RetryResetEffectID(s.RetriedSeq)]; e.Status != EffectStatusSucceeded {
			return illegal(r, "the fresh retry's reset %s has not succeeded", RetryResetEffectID(s.RetriedSeq))
		}
	}
	// An automatic loop back, from a failed stage or on a result, counts
	// against its cap; a rejection (a person's choice) and a retry do not.
	automatic := s.Phase == PhaseFailed && s.FailClass != ClassRejected ||
		s.Phase == PhaseSucceeded && idx <= s.Stage
	if s.Status == StatusRunning && s.RetryStage == "" && automatic {
		s.Loops[s.Workflow.Stages[s.Stage].ID]++
	}
	s.Status = StatusRunning
	s.Stage, s.Visit, s.Phase = idx, r.Visit, PhaseActive
	s.FailClass, s.FailReason = "", ""
	s.From = nil
	if d.From != nil {
		from := *d.From
		s.From, s.Back = &from, &from
	}
	s.RetryStage = ""
	s.RetryFresh, s.RetryFailure = false, ""
	s.Visits[st.ID] = r.Visit
	return nil
}

// resultTarget returns the index of the stage the current visit's result
// sends the run back to (on_result), if the visit is of an agent stage
// whose latest attempt completed with a result value that names one.
func resultTarget(s RunState) (int, bool) {
	cur, ok := s.CurrentStage()
	if !ok || cur.Type != workflow.TypeAgent || len(cur.OnResult) == 0 {
		return 0, false
	}
	a, ok := s.LatestAttempt(cur.ID, s.Visit)
	if !ok || a.Completion == nil {
		return 0, false
	}
	for _, field := range slices.Sorted(maps.Keys(a.Completion.Result)) {
		if target, ok := cur.OnResult[a.Completion.Result[field]]; ok {
			if _, idx, ok := s.Workflow.Stage(target); ok {
				return idx, true
			}
		}
	}
	return 0, false
}

// checkActiveVisit checks that r names the current stage visit and that it
// has no outcome yet.
func checkActiveVisit(s *RunState, r journal.Record) error {
	if err := wantStatus(s, r, StatusRunning); err != nil {
		return err
	}
	cur, ok := s.CurrentStage()
	if !ok {
		return illegal(r, "no stage has been entered")
	}
	if r.Stage != cur.ID || r.Visit != s.Visit {
		return illegal(r, "record names %s, the current visit is %s", VisitID(r.Stage, r.Visit), VisitID(cur.ID, s.Visit))
	}
	if s.Phase != PhaseActive {
		return illegal(r, "visit %s is %s, want active", VisitID(cur.ID, s.Visit), phaseName(s.Phase))
	}
	return nil
}

func applyStageSucceeded(s *RunState, r journal.Record, d StageSucceeded) error {
	if err := checkStageOutcome(s, r); err != nil {
		return err
	}
	s.Phase = PhaseSucceeded
	if d.OutputCommit != "" {
		s.Head = d.OutputCommit
	}
	return nil
}

func applyStageFailed(s *RunState, r journal.Record, d StageFailed) error {
	if err := checkStageOutcome(s, r); err != nil {
		return err
	}
	if d.Class == "" {
		return illegal(r, "no failure class")
	}
	s.Phase = PhaseFailed
	s.FailClass, s.FailReason = d.Class, d.Reason
	return nil
}

func checkStageOutcome(s *RunState, r journal.Record) error {
	if err := checkActiveVisit(s, r); err != nil {
		return err
	}
	if live := s.LiveAttempts(); len(live) > 0 {
		return illegal(r, "attempt %s is still live", live[0])
	}
	if open := s.OpenGates(); len(open) > 0 {
		return illegal(r, "gate %s is still open", open[0])
	}
	return nil
}

// --- attempt ---

// attemptOf returns the attempt r names and checks that it is in one of the
// given states.
func attemptOf(s *RunState, r journal.Record, ok ...AttemptStatus) (Attempt, error) {
	id := AttemptID(r.Stage, r.Visit, r.Attempt)
	a, found := s.Attempts[id]
	if !found {
		return a, illegal(r, "attempt %s is (none), want %v", id, ok)
	}
	if !slices.Contains(ok, a.Status) {
		return a, illegal(r, "attempt %s is %s, want %v", id, a.Status, ok)
	}
	return a, nil
}

func applyAttemptRequested(s *RunState, r journal.Record, d AttemptRequested) error {
	if r.Stage == "" || r.Visit < 1 || r.Attempt < 1 {
		return illegal(r, "the record does not name a stage, visit and attempt")
	}
	if err := checkActiveVisit(s, r); err != nil {
		return err
	}
	switch cur, _ := s.CurrentStage(); {
	case cur.Type == workflow.TypeCommand && d.Spec.Kind == AttemptKindCommand:
	case cur.Type == workflow.TypeAgent && d.Spec.Kind == AttemptKindAgent:
		if d.Spec.Runner == "" || d.Spec.Prompt == "" || d.Spec.Preamble == "" {
			return illegal(r, "an agent attempt needs a runner, a prompt and a preamble")
		}
		if d.Spec.Resume && (d.Spec.Session == "" || d.Spec.ResumePrompt == "") {
			return illegal(r, "a resumed agent attempt needs the session it resumes and its prompt")
		}
	case cur.Type == workflow.TypeGate:
		return illegal(r, "stage %s is a %s stage, which runs no attempts", cur.ID, cur.Type)
	default:
		return illegal(r, "a %q attempt in %s stage %s", d.Spec.Kind, cur.Type, cur.ID)
	}
	id := AttemptID(r.Stage, r.Visit, r.Attempt)
	if a, ok := s.Attempts[id]; ok {
		return illegal(r, "attempt %s is %s, want (none)", id, a.Status)
	}
	last, ok := s.LatestAttempt(r.Stage, r.Visit)
	if ok && last.Status.Live() {
		return illegal(r, "attempt %s is still %s", last.ID, last.Status)
	}
	if r.Attempt != last.N+1 {
		return illegal(r, "attempt %d of %s, want %d", r.Attempt, VisitID(r.Stage, r.Visit), last.N+1)
	}
	s.Attempts[id] = Attempt{
		ID: id, Stage: r.Stage, Visit: r.Visit, N: r.Attempt,
		Spec: d.Spec, Idempotent: d.Idempotent, ResumeOf: d.ResumeOf,
		Status: AttemptStatusRequested, RequestedAt: r.TS,
	}
	return nil
}

func applyAttemptStarted(s *RunState, r journal.Record, d AttemptStarted) error {
	a, err := attemptOf(s, r, AttemptStatusRequested, AttemptStatusCancelling)
	if err != nil {
		return err
	}
	if !a.StartedAt.IsZero() {
		return illegal(r, "attempt %s already started", a.ID)
	}
	if a.Status == AttemptStatusRequested {
		a.Status = AttemptStatusRunning
	}
	a.StartedAt = r.TS
	a.Warnings = slices.Clone(d.Warnings)
	s.Attempts[a.ID] = a
	return nil
}

func applyAttemptSessionBound(s *RunState, r journal.Record, d AttemptSessionBound) error {
	a, err := attemptOf(s, r, AttemptStatusRunning, AttemptStatusCompleted, AttemptStatusCancelling)
	if err != nil {
		return err
	}
	switch {
	case a.StartedAt.IsZero():
		return illegal(r, "attempt %s has not started", a.ID)
	case d.NativeSession == "":
		return illegal(r, "no session")
	case a.NativeSession != "":
		return illegal(r, "attempt %s is already bound to session %s", a.ID, a.NativeSession)
	}
	a.NativeSession = d.NativeSession
	s.Attempts[a.ID] = a
	return nil
}

func applyAttemptProgress(s *RunState, r journal.Record, d AttemptProgress) error {
	a, err := attemptOf(s, r, AttemptStatusRunning, AttemptStatusCompleted, AttemptStatusCancelling)
	if err != nil {
		return err
	}
	if a.StartedAt.IsZero() {
		return illegal(r, "attempt %s has not started", a.ID)
	}
	if d.Offset <= a.Cursor.Offset {
		return illegal(r, "offset %d is not past the cursor %d of attempt %s", d.Offset, a.Cursor.Offset, a.ID)
	}
	a.Cursor.Offset = d.Offset
	if d.Usage != (Usage{}) {
		a.Usage = d.Usage
	}
	s.Attempts[a.ID] = a
	return nil
}

func applyAttemptToolRequested(s *RunState, r journal.Record, d AttemptToolRequested) error {
	a, err := attemptOf(s, r, AttemptStatusRunning, AttemptStatusCompleted, AttemptStatusCancelling)
	if err != nil {
		return err
	}
	if a.StartedAt.IsZero() {
		return illegal(r, "attempt %s has not started", a.ID)
	}
	if d.OutSeq != a.Cursor.OutSeq+1 {
		return illegal(r, "out_seq %d of attempt %s, want %d", d.OutSeq, a.ID, a.Cursor.OutSeq+1)
	}
	if want := fmt.Sprintf("out:%s/%d", a.ID, d.OutSeq); r.Cause != want {
		return illegal(r, "cause %q, want %q", r.Cause, want)
	}
	if (d.Tool == "") == (d.Error == "") {
		return illegal(r, "a tool request needs a tool, or an error and no tool")
	}
	a.Cursor.OutSeq = d.OutSeq
	// Clip so the append copies: an earlier state may share the old slice.
	a.Tools = append(slices.Clip(a.Tools), ToolCall{
		OutSeq: d.OutSeq, Tool: d.Tool, Args: d.Args, ArgsBlob: d.ArgsBlob, ContentBlob: d.ContentBlob,
		CallID: d.CallID, Error: d.Error,
	})
	s.Attempts[a.ID] = a
	return nil
}

func applyAttemptToolAnswered(s *RunState, r journal.Record, d AttemptToolAnswered) error {
	a, err := attemptOf(s, r, AttemptStatusRunning, AttemptStatusCompleted, AttemptStatusCancelling)
	if err != nil {
		return err
	}
	if d.OutSeq < 1 || d.OutSeq > a.Cursor.OutSeq || int(d.OutSeq) > len(a.Tools) {
		return illegal(r, "out_seq %d of attempt %s was never requested", d.OutSeq, a.ID)
	}
	if err := CheckAnswer(d.Answer); err != nil {
		return illegal(r, "%v", err)
	}
	i := int(d.OutSeq) - 1
	if a.Tools[i].Answered {
		return illegal(r, "out_seq %d of attempt %s is already answered", d.OutSeq, a.ID)
	}
	a.Tools = slices.Clone(a.Tools)
	a.Tools[i].Answered, a.Tools[i].Answer = true, d.Answer
	s.Attempts[a.ID] = a
	return nil
}

// applyAttemptParked records that the latest attempt of the current visit
// of an agent stage ended and the visit waits on gate d.Gate, an open
// question or budget gate of the visit: once per attempt.
func applyAttemptParked(s *RunState, r journal.Record, d AttemptParked) error {
	a, err := attemptOf(s, r, AttemptStatusExited, AttemptStatusLost)
	if err != nil {
		return err
	}
	if err := checkActiveVisit(s, r); err != nil {
		return err
	}
	if last, _ := s.LatestAttempt(r.Stage, r.Visit); last.ID != a.ID {
		return illegal(r, "attempt %s is not the latest of %s (%s is)", a.ID, VisitID(r.Stage, r.Visit), last.ID)
	}
	g, ok := s.Gates[d.Gate]
	switch {
	case a.Gate != "":
		return illegal(r, "attempt %s is already parked on %s", a.ID, a.Gate)
	case a.Retry != nil:
		return illegal(r, "attempt %s already has a %s scheduled", a.ID, a.Retry.Mode)
	case !ok:
		return illegal(r, "gate %q is (none), want open", d.Gate)
	case g.Status != GateStatusOpen:
		return illegal(r, "gate %s is %s, want open", d.Gate, g.Status)
	case g.Kind != GateQuestion && g.Kind != GateBudget:
		return illegal(r, "gate %s is a %s gate; an attempt parks on a question or budget gate", d.Gate, g.Kind)
	case g.Stage != a.Stage || g.Visit != a.Visit:
		return illegal(r, "gate %s is not of visit %s", d.Gate, VisitID(a.Stage, a.Visit))
	}
	a.Gate = d.Gate
	s.Attempts[a.ID] = a
	return nil
}

func applyAttemptCompleted(s *RunState, r journal.Record, d AttemptCompleted) error {
	a, i, err := agentCall(s, r, d.OutSeq, ToolComplete)
	if err != nil {
		return err
	}
	if a.Completion != nil {
		return illegal(r, "attempt %s already completed with call %d", a.ID, a.Completion.OutSeq)
	}
	if !slices.Contains(completeStatuses, d.Status) {
		return illegal(r, "status %q is not one of %v", d.Status, completeStatuses)
	}
	if a.Status == AttemptStatusRunning {
		a.Status = AttemptStatusCompleted
	}
	a.Completion = &Completion{OutSeq: d.OutSeq, Status: d.Status, Summary: d.Summary, Result: maps.Clone(d.Result)}
	a.Tools = slices.Clone(a.Tools)
	a.Tools[i].Applied = true
	s.Attempts[a.ID] = a
	return nil
}

// agentCall returns the live, started attempt r names and the index in its
// Tools of call outSeq, which must be a call of tool whose record has not
// been journaled yet, nor its answer.
func agentCall(s *RunState, r journal.Record, outSeq uint64, tool string) (Attempt, int, error) {
	a, err := attemptOf(s, r, AttemptStatusRunning, AttemptStatusCompleted, AttemptStatusCancelling)
	if err != nil {
		return a, 0, err
	}
	if outSeq < 1 || int(outSeq) > len(a.Tools) {
		return a, 0, illegal(r, "out_seq %d of attempt %s was never requested", outSeq, a.ID)
	}
	i := int(outSeq) - 1
	c := a.Tools[i]
	switch {
	case c.Tool != tool:
		return a, 0, illegal(r, "out_seq %d of attempt %s is a call of %q, not %s", outSeq, a.ID, c.Tool, tool)
	case c.Applied:
		return a, 0, illegal(r, "out_seq %d of attempt %s was already recorded", outSeq, a.ID)
	case c.Answered:
		return a, 0, illegal(r, "out_seq %d of attempt %s is already answered", outSeq, a.ID)
	}
	return a, i, nil
}

func applyAttemptCancelRequested(s *RunState, r journal.Record, d AttemptCancelRequested) error {
	a, err := attemptOf(s, r, AttemptStatusRequested, AttemptStatusRunning, AttemptStatusCompleted)
	if err != nil {
		return err
	}
	a.Status = AttemptStatusCancelling
	a.CancelReason = d.Reason
	s.Attempts[a.ID] = a
	return nil
}

func applyAttemptExited(s *RunState, r journal.Record, d AttemptExited) error {
	a, err := attemptOf(s, r, AttemptStatusRunning, AttemptStatusCompleted, AttemptStatusCancelling)
	if err != nil {
		return err
	}
	if a.StartedAt.IsZero() {
		return illegal(r, "attempt %s never started", a.ID)
	}
	if d.Offset < a.Cursor.Offset {
		return illegal(r, "offset %d is before the cursor %d of attempt %s", d.Offset, a.Cursor.Offset, a.ID)
	}
	a.Status = AttemptStatusExited
	a.Code, a.Signal, a.Stdout = d.Code, d.Signal, d.Stdout
	a.Stderr, a.Scrubbed = d.Stderr, d.Scrubbed
	a.TurnEnded, a.ResetAt = d.TurnEnded, d.ResetAt
	if d.Usage != (Usage{}) {
		a.Usage = d.Usage
	}
	a.Cursor.Offset = d.Offset
	a.EndedAt = r.TS
	s.Attempts[a.ID] = a
	return nil
}

func applyAttemptLost(s *RunState, r journal.Record, d AttemptLost) error {
	a, err := attemptOf(s, r, AttemptStatusRequested, AttemptStatusRunning, AttemptStatusCompleted, AttemptStatusCancelling)
	if err != nil {
		return err
	}
	a.Status = AttemptStatusLost
	a.LostReason, a.CannotStart = d.Reason, d.CannotStart
	a.EndedAt = r.TS
	s.Attempts[a.ID] = a
	return nil
}

// applyAttemptHeld records that an attempt's child exited while a process
// of its own still holds its child.lock (the straggler gate's evidence):
// once per attempt, after it started.
func applyAttemptHeld(s *RunState, r journal.Record, d AttemptHeld) error {
	a, err := attemptOf(s, r, AttemptStatusRunning, AttemptStatusCompleted, AttemptStatusCancelling)
	if err != nil {
		return err
	}
	switch {
	case a.StartedAt.IsZero():
		return illegal(r, "attempt %s never started", a.ID)
	case a.Held != nil:
		return illegal(r, "attempt %s is already held", a.ID)
	case d.ChildLock == "":
		return illegal(r, "no child.lock path")
	}
	a.Held = &d
	s.Attempts[a.ID] = a
	return nil
}

// applyAttemptRetryScheduled records the decision taken after the latest
// attempt of the current visit of an agent stage ended: once per attempt.
func applyAttemptRetryScheduled(s *RunState, r journal.Record, d AttemptRetryScheduled) error {
	a, err := attemptOf(s, r, AttemptStatusExited, AttemptStatusLost)
	if err != nil {
		return err
	}
	if err := checkActiveVisit(s, r); err != nil {
		return err
	}
	if cur, _ := s.CurrentStage(); cur.Type != workflow.TypeAgent {
		return illegal(r, "stage %s is a %s stage; only agent attempts are retried this way", cur.ID, cur.Type)
	}
	if last, _ := s.LatestAttempt(r.Stage, r.Visit); last.ID != a.ID {
		return illegal(r, "attempt %s is not the latest of %s (%s is)", a.ID, VisitID(r.Stage, r.Visit), last.ID)
	}
	switch {
	case a.Retry != nil:
		return illegal(r, "attempt %s already has a %s scheduled", a.ID, a.Retry.Mode)
	case !slices.Contains([]string{RetryResume, RetryNudge, RetryLimit, RetryAnswer, RetryBudget}, d.Mode):
		return illegal(r, "mode %q is not resume, nudge, limit, answer or budget", d.Mode)
	case d.At.IsZero():
		return illegal(r, "no time")
	case d.Count < 1:
		return illegal(r, "count %d", d.Count)
	}
	if d.Mode == RetryAnswer || d.Mode == RetryBudget {
		g, ok := s.Gates[d.Gate]
		kind := GateQuestion
		if d.Mode == RetryBudget {
			kind = GateBudget
		}
		switch {
		case !ok:
			return illegal(r, "a %s retry follows a decided %s gate; gate %q is (none)", d.Mode, kind, d.Gate)
		case g.Kind != kind || g.Status != GateStatusDecided || g.Stage != a.Stage || g.Visit != a.Visit:
			return illegal(r, "a %s retry follows a decided %s gate of its visit; gate %s is a %s %s gate of %s",
				d.Mode, kind, d.Gate, g.Status, g.Kind, VisitID(g.Stage, g.Visit))
		case kind == GateBudget && (g.Choice != ChoiceExtend || !g.Extended):
			return illegal(r, "a budget retry follows an extend whose budget.extended is journaled")
		}
	}
	a.Retry = &d
	s.Attempts[a.ID] = a
	return nil
}

// --- gate ---

func applyGateOpened(s *RunState, r journal.Record, d GateOpened) error {
	// A cancel that a straggler holds up opens a straggler gate; no other
	// gate opens while cancelling.
	if s.Status != StatusCancelling || d.Kind != GateStraggler {
		if err := wantStatus(s, r, StatusRunning); err != nil {
			return err
		}
	}
	if d.Gate == "" || d.Kind == "" || len(d.Options) == 0 && d.Kind != GateQuestion {
		return illegal(r, "a gate needs an ID, a kind and options")
	}
	if (d.Kind == GateQuestion || d.Kind == GateBudget) && r.Attempt < 1 {
		return illegal(r, "a %s gate names the attempt it is for", d.Kind)
	}
	if d.Kind == GateQuestion && d.OutSeq < 1 {
		return illegal(r, "a question gate names the tool call that asked it")
	}
	if g, ok := s.Gates[d.Gate]; ok {
		return illegal(r, "gate %s is %s, want (none)", d.Gate, g.Status)
	}
	s.Gates[d.Gate] = Gate{
		ID: d.Gate, Kind: d.Kind, Stage: r.Stage, Visit: r.Visit, Attempt: r.Attempt,
		Subject: d.Subject, Options: d.Options, Prompt: d.Prompt, OutSeq: d.OutSeq,
		OpenedAt: r.TS, Expires: d.Expires, Status: GateStatusOpen,
	}
	return nil
}

func applyGateDecided(s *RunState, r journal.Record, d GateDecided) error {
	if s.Status != StatusCancelling || s.Gates[d.Gate].Kind != GateStraggler {
		if err := wantStatus(s, r, StatusRunning); err != nil {
			return err
		}
	}
	if err := checkDecision(*s, d.Gate, d.Choice, d.Seen); err != nil {
		return illegal(r, "%v", err)
	}
	g := s.Gates[d.Gate]
	g.Status = GateStatusDecided
	g.Choice, g.Seen, g.Comment = d.Choice, d.Seen, d.Comment
	g.DecidedAt = r.TS
	s.Gates[d.Gate] = g
	return nil
}

func applyGateClosed[T any](to GateStatus, gateOf func(T) string) func(*RunState, journal.Record, T) error {
	return func(s *RunState, r journal.Record, d T) error {
		id := gateOf(d)
		g, ok := s.Gates[id]
		if !ok {
			return illegal(r, "gate %q is (none), want open", id)
		}
		if g.Status != GateStatusOpen {
			return illegal(r, "gate %s is %s, want open", id, g.Status)
		}
		g.Status = to
		s.Gates[id] = g
		return nil
	}
}

// applyBudgetExtended records the budget a person extended an agent stage
// visit to: once per budget gate decided extend.
func applyBudgetExtended(s *RunState, r journal.Record, d BudgetExtended) error {
	if err := wantStatus(s, r, StatusRunning); err != nil {
		return err
	}
	g, ok := s.Gates[d.Gate]
	switch {
	case !ok:
		return illegal(r, "gate %q is (none), want a budget gate decided extend", d.Gate)
	case g.Kind != GateBudget || g.Status != GateStatusDecided || g.Choice != ChoiceExtend:
		return illegal(r, "gate %s is a %s %s gate (%q), want a budget gate decided extend", d.Gate, g.Status, g.Kind, g.Choice)
	case g.Extended:
		return illegal(r, "the budget was already extended after gate %s", d.Gate)
	case d.Limit < 0 || d.Limit > workflow.MaxUSD:
		return illegal(r, "limit %s is out of range", d.Limit)
	}
	g.Extended = true
	s.Gates[g.ID] = g
	if d.Limit > 0 {
		s.Budgets[VisitID(g.Stage, g.Visit)] = d.Limit
	}
	return nil
}

// --- effect ---

func effectOf(s *RunState, r journal.Record, ok ...EffectStatus) (Effect, error) {
	e, found := s.Effects[r.Effect]
	if !found {
		return e, illegal(r, "effect %q is (none), want %v", r.Effect, ok)
	}
	if !slices.Contains(ok, e.Status) {
		return e, illegal(r, "effect %s is %s, want %v", r.Effect, e.Status, ok)
	}
	return e, nil
}

func applyEffectRequested(s *RunState, r journal.Record, d EffectRequested) error {
	if r.Effect == "" || d.Kind == "" {
		return illegal(r, "an effect needs an ID and a kind")
	}
	if err := wantStatus(s, r, StatusPreparing, StatusRunning); err != nil {
		return err
	}
	if r.Stage != "" {
		if err := checkActiveVisit(s, r); err != nil {
			return err
		}
	}
	if err := checkRetryEffect(s, r, d); err != nil {
		return err
	}
	prev, exists := s.Effects[r.Effect]
	switch {
	case !exists && d.Try != 1:
		return illegal(r, "effect %s is (none), so try must be 1, not %d", r.Effect, d.Try)
	case exists && prev.Status != EffectStatusFailed && prev.Status != EffectStatusAmbiguous:
		return illegal(r, "effect %s is %s, want (none), failed or ambiguous", r.Effect, prev.Status)
	case exists && (d.Try != prev.Spec.Try+1 || d.Kind != prev.Spec.Kind):
		return illegal(r, "effect %s: try %d of %q follows try %d of %q", r.Effect, d.Try, d.Kind, prev.Spec.Try, prev.Spec.Kind)
	}
	// Clip so the append copies: an earlier state may share the old slice.
	hashes := append(slices.Clip(prev.RequestedHashes), r.Hash)
	s.Effects[r.Effect] = Effect{ID: r.Effect, Stage: r.Stage, Visit: r.Visit, Spec: d, Status: EffectStatusRequested,
		RequestedHashes: hashes}
	return nil
}

// checkRetryEffect checks a fresh retry's effects: run-level, while that
// retry is pending, under its IDs, and the reset only once the snapshot
// succeeded.
func checkRetryEffect(s *RunState, r journal.Record, d EffectRequested) error {
	if d.Kind != EffectSnapshot && d.Kind != EffectReset {
		return nil
	}
	want := RetrySnapshotEffectID(s.RetriedSeq)
	if d.Kind == EffectReset {
		want = RetryResetEffectID(s.RetriedSeq)
	}
	switch {
	case r.Stage != "":
		return illegal(r, "a %s effect is run-level, not of a stage", d.Kind)
	case s.Status != StatusRunning || !s.RetryFresh:
		return illegal(r, "a %s effect needs a pending fresh retry", d.Kind)
	case r.Effect != want:
		return illegal(r, "the pending fresh retry's %s effect is %s, not %s", d.Kind, want, r.Effect)
	case d.Kind == EffectReset && s.Effects[RetrySnapshotEffectID(s.RetriedSeq)].Status != EffectStatusSucceeded:
		return illegal(r, "the reset comes after the snapshot %s succeeded", RetrySnapshotEffectID(s.RetriedSeq))
	}
	return nil
}

func applyEffectSucceeded(s *RunState, r journal.Record, d EffectSucceeded) error {
	e, err := effectOf(s, r, EffectStatusRequested)
	if err != nil {
		return err
	}
	e.Status, e.Result, e.OutcomeSeq, e.OutcomeAt = EffectStatusSucceeded, d.Result, r.Seq, r.TS
	s.Effects[e.ID] = e
	return nil
}

func applyEffectFailed(s *RunState, r journal.Record, d EffectFailed) error {
	e, err := effectOf(s, r, EffectStatusRequested)
	if err != nil {
		return err
	}
	e.Status, e.Error, e.Retryable, e.OutcomeSeq, e.OutcomeAt = EffectStatusFailed, d.Error, d.Retryable, r.Seq, r.TS
	s.Effects[e.ID] = e
	return nil
}

func applyEffectAmbiguous(s *RunState, r journal.Record, d EffectAmbiguous) error {
	e, err := effectOf(s, r, EffectStatusRequested)
	if err != nil {
		return err
	}
	e.Status, e.Evidence, e.OutcomeSeq, e.OutcomeAt = EffectStatusAmbiguous, d.Evidence, r.Seq, r.TS
	s.Effects[e.ID] = e
	return nil
}

func applyEffectResolved(s *RunState, r journal.Record, d EffectResolved) error {
	e, err := effectOf(s, r, EffectStatusAmbiguous)
	if err != nil {
		return err
	}
	if d.As != "succeeded" && d.As != "failed" {
		return illegal(r, "resolved as %q, want succeeded or failed", d.As)
	}
	e.Status, e.ResolvedAs, e.OutcomeSeq, e.OutcomeAt = EffectStatusResolved, d.As, r.Seq, r.TS
	s.Effects[e.ID] = e
	return nil
}

// --- other ---

func applyArtifactRecorded(s *RunState, r journal.Record, d ArtifactRecorded) error {
	if d.Name == "" {
		return illegal(r, "an artifact needs a name")
	}
	if d.OutSeq > 0 || r.Attempt > 0 {
		a, i, err := agentCall(s, r, d.OutSeq, ToolArtifactWrite)
		if err != nil {
			return err
		}
		a.Tools = slices.Clone(a.Tools)
		a.Tools[i].Applied = true
		s.Attempts[a.ID] = a
	}
	s.Artifacts[d.Name] = d.Blob
	return nil
}

func applyNoteAdded(s *RunState, r journal.Record, d NoteAdded) error {
	n := Note{ID: fmt.Sprintf("note-%d", r.Seq), Text: d.Text}
	if d.OutSeq > 0 || r.Attempt > 0 {
		a, i, err := agentCall(s, r, d.OutSeq, ToolNote)
		if err != nil {
			return err
		}
		a.Tools = slices.Clone(a.Tools)
		a.Tools[i].Applied = true
		s.Attempts[a.ID] = a
		n = Note{ID: fmt.Sprintf("%s/note-%d", a.ID, d.OutSeq), Stage: a.Stage, Text: d.Text}
	}
	// Clip so the append copies: an earlier state may share the old slice.
	s.Notes = append(slices.Clip(s.Notes), n)
	return nil
}
