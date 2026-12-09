package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/workflow"
)

// MaxLostRetries is how many times a lost idempotent attempt is run again
// within one stage visit. The next loss fails the run.
const MaxLostRetries = 3

// lostBackoff is the wait before re-running a lost attempt, after the first,
// second and third loss of a stage visit, counted from the attempt.lost
// record.
var lostBackoff = [MaxLostRetries]time.Duration{10 * time.Second, time.Minute, 5 * time.Minute}

// Decide returns the records the engine should append next, given the run's
// state and the time now, or nothing if the run is waiting: for an executor's
// outcome, a person, or a deadline (see [NextWake]). Every draft is stamped
// with now and the system actor. Decide is pure: the same state and time give
// the same drafts, and Evolve accepts each of them in order.
//
// The caller appends the drafts, folds them in, and calls Decide again until
// it returns nothing. Decide is an ordered rule list; the first rule that
// fires decides:
//
//  1. A run that is over, or failed and resting, does nothing.
//  2. A cancelling run asks every live attempt to stop and supersedes open
//     gates; once no attempt is live and no effect in flight it is cancelled.
//  3. A preparing run asks for its worktree, then enters the first stage.
//  4. A retried run re-enters the stage the retry named, with a new visit.
//  5. A succeeded visit enters the next stage, or completes the run.
//  6. A failed visit follows on_reject (a rejection; uncapped) or on_fail
//     (capped by max_loops), or fails the run.
//  7. An active visit is decided by its stage type's rules: see
//     decideCommand, decideGate and decideAgent.
func Decide(s RunState, now time.Time) []journal.Draft {
	return DecideWith(s, now, RetryPolicy{})
}

// DecideWith is Decide with the waits of the agent retry policy p (its
// zero fields take the defaults). The waits it decides are journaled as
// times (attempt.retry_scheduled), so NextWake needs no policy, and a
// restart under another policy keeps the waits already decided.
func DecideWith(s RunState, now time.Time, p RetryPolicy) []journal.Draft {
	var ds []journal.Draft
	switch s.Status {
	case StatusCancelling:
		ds = decideCancelling(s, now)
	case StatusPreparing:
		ds = decidePreparing(s, now)
	case StatusRunning:
		ds = decideRunning(s, now, p.withDefaults())
	default: // none, failed, completed, cancelled
		return nil
	}
	for i := range ds {
		ds[i].TS = now
		ds[i].Actor = journal.SystemActor
	}
	return ds
}

// stageDecider decides an active visit of one stage type.
type stageDecider func(s RunState, st workflow.Stage, now time.Time, p RetryPolicy) []journal.Draft

// stageDeciders maps stage types to their rules.
var stageDeciders = map[string]stageDecider{
	workflow.TypeCommand: decideCommand,
	workflow.TypeGate:    decideGate,
	workflow.TypeAgent:   decideAgent,
}

func decideCancelling(s RunState, now time.Time) []journal.Draft {
	var ds []journal.Draft
	for _, id := range s.LiveAttempts() {
		a := s.Attempts[id]
		if a.Status != AttemptStatusCancelling {
			ds = append(ds, attemptDraft(EventAttemptCancelRequested, a.Stage, a.Visit, a.N,
				AttemptCancelRequested{Reason: ReasonRunCancelled}))
		}
	}
	for _, id := range s.OpenGates() {
		g := s.Gates[id]
		if g.Kind == GateStraggler && s.Attempts[AttemptID(g.Stage, g.Visit, g.Attempt)].Status.Live() {
			continue // what the cancel waits on: a person decides it
		}
		ds = append(ds, journal.Draft{Type: EventGateSuperseded, Stage: g.Stage, Visit: g.Visit, Attempt: g.Attempt,
			Data: GateSuperseded{Gate: id}})
	}
	if len(ds) > 0 {
		return ds
	}
	// An attempt asked to stop whose child exited while a process it
	// started still holds child.lock holds up the cancel: its straggler
	// gate opens at once, the stage timeout no longer mattering, and fail
	// gives the attempt up as lost so that the cancel can finish.
	for _, id := range s.LiveAttempts() {
		a := s.Attempts[id]
		if a.Held == nil {
			continue
		}
		open, failed := stragglerNext(s, a, now)
		if failed != "" {
			return []journal.Draft{attemptDraft(EventAttemptLost, a.Stage, a.Visit, a.N, AttemptLost{Reason: "abandoned: " + failed})}
		}
		if len(open) > 0 {
			return open
		}
	}
	if len(s.LiveAttempts()) == 0 && len(s.EffectsInFlight()) == 0 {
		return []journal.Draft{{Type: EventRunCancelled, Data: RunCancelled{}}}
	}
	return nil
}

func decidePreparing(s RunState, now time.Time) []journal.Draft {
	spec := EffectSpec{Kind: EffectWorktree, Params: EffectParams{
		Path: s.Worktree, Branch: s.Created.Branch, Base: s.BaseCommit,
	}}
	ds, _, done := effectStep(s, now, WorktreeEffectID, spec, "", 0)
	if !done {
		return ds
	}
	return enter(s, s.Workflow.Stages[0], nil)
}

func decideRunning(s RunState, now time.Time, p RetryPolicy) []journal.Draft {
	cur, ok := s.CurrentStage()
	if !ok {
		return nil // cannot happen: running implies a stage was entered
	}
	if s.RetryStage != "" {
		if ds := supersedeOpen(s); len(ds) > 0 {
			return ds
		}
		st, _, _ := s.Workflow.Stage(s.RetryStage)
		from := &StageFrom{Stage: cur.ID, Visit: s.Visit, Reason: FromRetried}
		if s.RetryFresh {
			ds, ref, done := freshStep(s, now)
			if !done {
				return ds
			}
			from.Fresh, from.Failure, from.Snapshot = true, s.RetryFailure, ref
		}
		return enter(s, st, from)
	}
	switch s.Phase {
	case PhaseSucceeded:
		return afterSuccess(s, cur)
	case PhaseFailed:
		return afterFailure(s, cur)
	case PhaseActive:
		if ds := decideStraggler(s, cur, now); len(ds) > 0 {
			return ds
		}
		if decide, ok := stageDeciders[cur.Type]; ok {
			return decide(s, cur, now, p)
		}
	}
	return nil
}

// afterSuccess goes on from a succeeded visit: back to the stage its
// result names (on_result, capped by max_loops with on_fail), else to the
// next stage, else the run completes.
func afterSuccess(s RunState, cur workflow.Stage) []journal.Draft {
	if idx, ok := resultTarget(s); ok {
		target := s.Workflow.Stages[idx]
		limit := cur.MaxLoops
		if limit == 0 {
			limit = workflow.DefaultMaxLoops
		}
		if s.Loops[cur.ID] < limit {
			return enter(s, target, &StageFrom{Stage: cur.ID, Visit: s.Visit, Reason: FromResult})
		}
		a, _ := s.LatestAttempt(cur.ID, s.Visit)
		return runFailed(fmt.Sprintf("%s's result (%s) sends the run back to %s, and its %d loops are used up; jackstay retry starts it again",
			VisitID(cur.ID, s.Visit), resultWords(a.Completion.Result), target.ID, limit))
	}
	if s.Stage == len(s.Workflow.Stages)-1 {
		return []journal.Draft{{Type: EventRunCompleted, Data: RunCompleted{Head: s.Head}}}
	}
	return enter(s, s.Workflow.Stages[s.Stage+1], nil)
}

// resultWords shows a result as "field=value, …", sorted.
func resultWords(r map[string]string) string {
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(r)) {
		parts = append(parts, k+"="+r[k])
	}
	return strings.Join(parts, ", ")
}

// afterFailure follows a failed visit's loop, or fails the run.
func afterFailure(s RunState, cur workflow.Stage) []journal.Draft {
	from := &StageFrom{Stage: cur.ID, Visit: s.Visit, Reason: s.FailReason, Class: s.FailClass}
	if s.FailClass == ClassStraggler {
		return runFailed(fmt.Sprintf("%s failed (%s): %s", VisitID(cur.ID, s.Visit), s.FailClass, s.FailReason))
	}
	if s.FailClass == ClassRejected {
		if cur.OnReject != "" {
			st, _, _ := s.Workflow.Stage(cur.OnReject)
			return enter(s, st, from)
		}
		return runFailed(fmt.Sprintf("%s was rejected", VisitID(cur.ID, s.Visit)))
	}
	if cur.OnFail != "" {
		limit := cur.MaxLoops
		if limit == 0 {
			limit = workflow.DefaultMaxLoops
		}
		if s.Loops[cur.ID] < limit {
			st, _, _ := s.Workflow.Stage(cur.OnFail)
			return enter(s, st, from)
		}
		return runFailed(fmt.Sprintf("%s failed (%s) and its %d loops are used up",
			VisitID(cur.ID, s.Visit), s.FailClass, limit))
	}
	return runFailed(fmt.Sprintf("%s failed (%s)", VisitID(cur.ID, s.Visit), s.FailClass))
}

// decideCommand decides an active command stage visit:
//
//   - no attempt yet: request one that runs all the stage's commands in
//     order (or, with no commands, succeed at once);
//   - running past its timeout: ask it to stop, for "timeout";
//   - exited 0: commit the worktree, then succeed with the commit, unless
//     it was stopped for its timeout and is idempotent;
//   - exited otherwise (or 0 after a timeout, idempotent): fail, class
//     "timeout" if it was stopped for that, else "exit";
//   - lost and idempotent: fail with class "timeout" if it was being
//     stopped for that, else run it again after a backoff, up to
//     MaxLostRetries times, then fail the run;
//   - lost and run-once (even after a timeout cancel, since its commands
//     may have done their work): open an ambiguity gate and do what the
//     person says: treat it as succeeded, as failed, or run it again.
func decideCommand(s RunState, st workflow.Stage, now time.Time, _ RetryPolicy) []journal.Draft {
	a, ok := s.LatestAttempt(st.ID, s.Visit)
	if !ok {
		if len(st.Run) == 0 {
			return []journal.Draft{stageDraft(EventStageSucceeded, st.ID, s.Visit, StageSucceeded{OutputCommit: s.Head})}
		}
		return requestAttempt(s, st, 1, "")
	}
	switch a.Status {
	case AttemptStatusRunning, AttemptStatusCompleted:
		if dl, ok := attemptDeadline(a); ok && !now.Before(dl) {
			return []journal.Draft{attemptDraft(EventAttemptCancelRequested, a.Stage, a.Visit, a.N,
				AttemptCancelRequested{Reason: ReasonTimeout})}
		}
	case AttemptStatusExited:
		// The stage timeout applies even to an exit 0 reported after it
		// fired (the supervisor reports the end only once child.lock is
		// free, so a straggler holding it can carry the attempt past its
		// deadline). A run-once stage that exited 0 did its work, though:
		// failing it would invite running it again.
		timedOut := a.CancelReason == ReasonTimeout
		if a.Code == 0 && a.Signal == "" && (!timedOut || !a.Idempotent) {
			return commitStep(s, st, now)
		}
		if timedOut {
			return stageFailed(s, st, ClassTimeout, "timed out after "+a.Spec.Timeout.String())
		}
		if a.Signal != "" {
			return stageFailed(s, st, ClassExit, "killed by signal "+a.Signal)
		}
		return stageFailed(s, st, ClassExit, fmt.Sprintf("exit status %d", a.Code))
	case AttemptStatusLost:
		if !a.Idempotent {
			// Lost, even after a timeout cancel: its commands may have done
			// their work, so a person decides.
			return decideLostRunOnce(s, st, a, now)
		}
		if a.CancelReason == ReasonTimeout {
			return stageFailed(s, st, ClassTimeout, "timed out after "+a.Spec.Timeout.String())
		}
		lost := s.LostCount(st.ID, s.Visit)
		if lost > MaxLostRetries {
			return runFailed(fmt.Sprintf("%s was lost %d times", VisitID(st.ID, s.Visit), lost))
		}
		if at, _ := lostRetryAt(s, a); !now.Before(at) {
			return requestAttempt(s, st, a.N+1, a.ID)
		}
	}
	return nil // requested or cancelling: wait for the executor
}

// decideLostRunOnce handles a lost attempt that must not run again blindly.
func decideLostRunOnce(s RunState, st workflow.Stage, a Attempt, now time.Time) []journal.Draft {
	g, ok := s.Gates[a.ID]
	if !ok {
		sum := sha256.Sum256([]byte("attempt\x00" + s.Run + "\x00" + a.ID + "\x00lost"))
		return []journal.Draft{{
			Type: EventGateOpened, Stage: a.Stage, Visit: a.Visit, Attempt: a.N,
			Data: GateOpened{
				Gate:    a.ID,
				Kind:    GateAmbiguous,
				Subject: GateSubject{Kind: "attempt", Digest: hex.EncodeToString(sum[:])},
				Options: []string{ChoiceSucceeded, ChoiceFailed, ChoiceRerun},
				Prompt: fmt.Sprintf("attempt %s of run-once stage %s was lost; did its commands succeed, fail, "+
					"or should they run again?", a.ID, st.ID),
			},
		}}
	}
	if g.Status != GateStatusDecided {
		return nil
	}
	switch g.Choice {
	case ChoiceSucceeded:
		return commitStep(s, st, now)
	case ChoiceFailed:
		return stageFailed(s, st, ClassExit, "marked failed after it was lost")
	case ChoiceRerun:
		return requestAttempt(s, st, a.N+1, a.ID)
	}
	return nil
}

// decideGate decides an active gate stage visit: build the material it
// shows (the diff, the artifacts and the command results its show names), open the approval gate on its digest, expire it when its time is
// up (then fail the run), and on approve check that the branch is still at
// the head the gate showed (a gate_check effect, which fails the run as
// workspace_diverged if not) and succeed, or fail ("rejected", with the
// comment as the reason) on reject.
func decideGate(s RunState, st workflow.Stage, now time.Time, _ RetryPolicy) []journal.Draft {
	id := VisitID(st.ID, s.Visit)
	g, ok := s.Gates[id]
	if !ok {
		artifacts, missing := gateArtifacts(s, st.Show)
		spec := EffectSpec{Kind: EffectGateMaterial, Params: EffectParams{
			Show: slices.Clone(st.Show), Base: s.BaseCommit, Head: s.Head, Results: latestResults(s, st.Show),
			Artifacts: artifacts, Missing: missing,
		}}
		ds, res, done := effectStep(s, now, MaterialEffectID(st.ID, s.Visit), spec, st.ID, s.Visit)
		if !done {
			return ds
		}
		return []journal.Draft{stageDraft(EventGateOpened, st.ID, s.Visit, GateOpened{
			Gate:    id,
			Kind:    GateApproval,
			Subject: GateSubject{Kind: "manifest", Digest: res.Digest, Manifest: res.Manifest},
			Options: []string{ChoiceApprove, ChoiceReject},
			Expires: st.Expires,
		})}
	}
	switch g.Status {
	case GateStatusOpen:
		if dl, ok := g.Deadline(); ok && !now.Before(dl) {
			return []journal.Draft{stageDraft(EventGateExpired, st.ID, s.Visit, GateExpired{Gate: id})}
		}
	case GateStatusDecided:
		if g.Choice == ChoiceApprove {
			// The approval names the head the gate showed: check that the
			// run branch and worktree are still exactly that before anything
			// builds on it (a commit made behind the harness's back would
			// otherwise ride through). Decide stays pure: the executor looks.
			spec := EffectSpec{Kind: EffectGateCheck, Params: EffectParams{
				Branch: s.Created.Branch, Head: approvedHead(s, st),
			}}
			ds, _, done := effectStep(s, now, CheckEffectID(st.ID, s.Visit), spec, st.ID, s.Visit)
			if !done {
				return ds
			}
			return []journal.Draft{stageDraft(EventStageSucceeded, st.ID, s.Visit, StageSucceeded{OutputCommit: s.Head})}
		}
		return stageFailed(s, st, ClassRejected, g.Comment)
	case GateStatusExpired:
		return runFailed("gate expired")
	}
	return nil
}

// approvedHead is the head the current visit of gate stage st showed: the
// Head its material was built from.
func approvedHead(s RunState, st workflow.Stage) string {
	if e, ok := s.Effects[MaterialEffectID(st.ID, s.Visit)]; ok && e.Spec.Params.Head != "" {
		return e.Spec.Params.Head
	}
	return s.Head
}

// latestResults returns, for each item of show that names a command stage,
// that stage's latest finished attempt.
func latestResults(s RunState, show []string) map[string]StageResult {
	var out map[string]StageResult
	for _, name := range show {
		st, _, ok := s.Workflow.Stage(name)
		if !ok || st.Type != workflow.TypeCommand {
			continue
		}
		var best Attempt
		found := false
		for _, a := range s.Attempts {
			if a.Stage != name || a.Status != AttemptStatusExited {
				continue
			}
			if !found || a.Visit > best.Visit || (a.Visit == best.Visit && a.N > best.N) {
				best, found = a, true
			}
		}
		if found {
			if out == nil {
				out = map[string]StageResult{}
			}
			out[name] = StageResult{Attempt: best.ID, Code: best.Code, Stdout: best.Stdout}
		}
	}
	return out
}

// commitStep commits the visit's work and then succeeds the stage.
func commitStep(s RunState, st workflow.Stage, now time.Time) []journal.Draft {
	spec := EffectSpec{Kind: EffectCommit, Params: EffectParams{
		Message:     fmt.Sprintf("jackstay: %s (visit %d)", st.ID, s.Visit),
		InputCommit: s.Head,
	}}
	ds, res, done := effectStep(s, now, CommitEffectID(st.ID, s.Visit), spec, st.ID, s.Visit)
	if !done {
		return ds
	}
	out := res.SHA
	if out == "" {
		out = s.Head
	}
	return []journal.Draft{stageDraft(EventStageSucceeded, st.ID, s.Visit, StageSucceeded{OutputCommit: out})}
}

// freshStep drives a fresh retry's effects: the snapshot of the failed
// tree, then the reset to the run's head. Each is journaled before it is
// done and named by the retry's seq, so a crash between them keeps the
// snapshot and redoes only what is not journaled as done; the reset is not
// requested until the snapshot has succeeded. done reports both have, with
// the snapshot's ref.
func freshStep(s RunState, now time.Time) (ds []journal.Draft, ref string, done bool) {
	cur := s.Workflow.Stages[s.Stage]
	att := VisitID(cur.ID, s.Visit)
	if a, ok := s.LatestAttempt(cur.ID, s.Visit); ok {
		att = a.ID
	}
	ds, res, done := effectStep(s, now, RetrySnapshotEffectID(s.RetriedSeq), EffectSpec{Kind: EffectSnapshot,
		Params: EffectParams{Path: s.Worktree, Branch: s.Created.Branch, Attempt: att}}, "", 0)
	if !done {
		return ds, "", false
	}
	ds, _, done = effectStep(s, now, RetryResetEffectID(s.RetriedSeq), EffectSpec{Kind: EffectReset,
		Params: EffectParams{Path: s.Worktree, Branch: s.Created.Branch, Head: s.Head}}, "", 0)
	return ds, res.Ref, done
}

// effectStep drives an effect the visit needs before it can go on. It
// requests the effect if it has not been, requests it again after a
// retryable failure (up to MaxEffectTries, each after the backoff
// effectRetryAt gives) or at once after a run.retried that followed the
// failure, and fails the run on any other failure. done reports that the
// effect has succeeded, with its result.
func effectStep(s RunState, now time.Time, id string, spec EffectSpec, stage string, visit int) (ds []journal.Draft, res EffectResult, done bool) {
	e, ok := s.Effects[id]
	if !ok {
		spec.Try = 1
		return []journal.Draft{effectDraft(id, stage, visit, spec)}, res, false
	}
	switch e.Status {
	case EffectStatusSucceeded:
		return nil, e.Result, true
	case EffectStatusResolved:
		if e.ResolvedAs == "succeeded" {
			return nil, e.Result, true
		}
		return runFailed(fmt.Sprintf("effect %s was resolved as failed", id)), res, false
	case EffectStatusFailed, EffectStatusAmbiguous:
		retried := e.OutcomeSeq < s.RetriedSeq
		at, again := effectRetryAt(e)
		if again && !retried && now.Before(at) {
			return nil, res, false // backing off
		}
		if retried || again {
			next := e.Spec
			next.Params.Show = slices.Clone(next.Params.Show)
			next.Params.Results = maps.Clone(next.Params.Results)
			next.Params.Artifacts = maps.Clone(next.Params.Artifacts)
			next.Params.Missing = slices.Clone(next.Params.Missing)
			next.Params.Feedback = cloneFeedback(next.Params.Feedback)
			next.Try++
			return []journal.Draft{effectDraft(id, e.Stage, e.Visit, next)}, res, false
		}
		if e.Status == EffectStatusAmbiguous {
			return runFailed(fmt.Sprintf("effect %s is ambiguous: %s", id, e.Evidence)), res, false
		}
		return runFailed(fmt.Sprintf("effect %s failed: %s", id, e.Error)), res, false
	}
	return nil, res, false // requested: wait for the executor
}

// requestAttempt requests attempt n of the current visit of command stage st.
func requestAttempt(s RunState, st workflow.Stage, n int, resumeOf string) []journal.Draft {
	spec := AttemptSpec{
		Kind:       AttemptKindCommand,
		Commands:   slices.Clone(st.Run),
		Workdir:    s.Worktree,
		Timeout:    st.Timeout,
		Idempotent: st.Idempotent,
		Secret:     slices.Clone(s.Workflow.Env.Secret),
	}
	return []journal.Draft{attemptDraft(EventAttemptRequested, st.ID, s.Visit, n,
		AttemptRequested{Spec: spec, ResumeOf: resumeOf, Idempotent: st.Idempotent})}
}

// enter enters the next visit of st from the run's head.
func enter(s RunState, st workflow.Stage, from *StageFrom) []journal.Draft {
	return []journal.Draft{stageDraft(EventStageEntered, st.ID, s.Visits[st.ID]+1,
		StageEntered{Kind: st.Type, From: from, InputCommit: s.Head})}
}

func stageFailed(s RunState, st workflow.Stage, class, reason string) []journal.Draft {
	return []journal.Draft{stageDraft(EventStageFailed, st.ID, s.Visit, StageFailed{Class: class, Reason: reason})}
}

func runFailed(reason string) []journal.Draft {
	return []journal.Draft{{Type: EventRunFailed, Data: RunFailed{Reason: reason}}}
}

// attemptDeadline returns when a started attempt runs out of time.
func attemptDeadline(a Attempt) (time.Time, bool) {
	if a.StartedAt.IsZero() || a.Spec.Timeout <= 0 {
		return time.Time{}, false
	}
	return a.StartedAt.Add(time.Duration(a.Spec.Timeout)), true
}

// lostRetryAt returns when a lost idempotent attempt may run again: its loss
// plus the backoff for the visit's loss count. false means it never will.
func lostRetryAt(s RunState, a Attempt) (time.Time, bool) {
	lost := s.LostCount(a.Stage, a.Visit)
	if lost < 1 || lost > MaxLostRetries {
		return time.Time{}, false
	}
	return a.EndedAt.Add(lostBackoff[lost-1]), true
}

// effectBackoff is the wait before requesting an effect again after a
// retryable failure of its first and second try, counted from the
// effect.failed record.
var effectBackoff = [MaxEffectTries - 1]time.Duration{2 * time.Second, 10 * time.Second}

// effectRetryAt returns when an effect that failed retryably may be
// requested again. false means a retryable re-request is not due at all: the
// effect did not fail retryably, or its tries are used up.
func effectRetryAt(e Effect) (time.Time, bool) {
	if e.Status != EffectStatusFailed || !e.Retryable || e.Spec.Try < 1 || e.Spec.Try >= MaxEffectTries {
		return time.Time{}, false
	}
	return e.OutcomeAt.Add(effectBackoff[e.Spec.Try-1]), true
}

// Draft constructors. Decide stamps TS and Actor on the way out.

func stageDraft(typ, stage string, visit int, data any) journal.Draft {
	return journal.Draft{Type: typ, Stage: stage, Visit: visit, Data: data}
}

func attemptDraft(typ, stage string, visit, n int, data any) journal.Draft {
	return journal.Draft{Type: typ, Stage: stage, Visit: visit, Attempt: n, Data: data}
}

func effectDraft(id, stage string, visit int, spec EffectSpec) journal.Draft {
	return journal.Draft{Type: EventEffectRequested, Effect: id, Stage: stage, Visit: visit, Data: spec}
}
