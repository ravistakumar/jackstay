package engine

import (
	"time"

	"github.com/ravistakumar/jackstay/workflow"
)

// NextWake returns the earliest time at which Decide would act on its own,
// with nothing else happening: the timeout of the running attempt, the
// expiry of the open gate, the end of a lost attempt's backoff, the time
// an agent attempt's retry is scheduled for (attempt.retry_scheduled)
// unless the visit waits on a gate, or the end of a failed effect's retry
// backoff (a fresh retry's snapshot and reset included). It returns false if there is none.
// Each is a journaled timestamp plus a duration, so after a restart the same
// wake comes back, and one already past fires at once.
func NextWake(s RunState) (time.Time, bool) {
	var wakes []time.Time
	switch {
	case s.Status == StatusPreparing:
		if e, ok := s.Effects[WorktreeEffectID]; ok && e.OutcomeSeq >= s.RetriedSeq {
			if at, ok := effectRetryAt(e); ok {
				wakes = append(wakes, at)
			}
		}
	case s.Status == StatusCancelling:
		for _, id := range s.LiveAttempts() {
			if at, ok := stragglerWake(s, s.Attempts[id]); ok {
				wakes = append(wakes, at)
			}
		}
	case s.Status == StatusRunning && s.RetryStage != "" && s.RetryFresh:
		for _, id := range []string{RetrySnapshotEffectID(s.RetriedSeq), RetryResetEffectID(s.RetriedSeq)} {
			if at, ok := effectRetryAt(s.Effects[id]); ok {
				wakes = append(wakes, at)
			}
		}
	case s.Status == StatusRunning && s.Phase == PhaseActive && s.RetryStage == "":
		cur, ok := s.CurrentStage()
		if !ok {
			break
		}
		wakes = append(wakes, stageWakes(s, cur)...)
	}
	if len(wakes) == 0 {
		return time.Time{}, false
	}
	earliest := wakes[0]
	for _, w := range wakes[1:] {
		if w.Before(earliest) {
			earliest = w
		}
	}
	return earliest, true
}

// stageWakes returns the deadlines of the active visit of stage cur.
func stageWakes(s RunState, cur workflow.Stage) []time.Time {
	var wakes []time.Time
	for _, e := range s.Effects {
		if e.Stage != cur.ID || e.Visit != s.Visit || e.OutcomeSeq < s.RetriedSeq {
			continue
		}
		if at, ok := effectRetryAt(e); ok {
			wakes = append(wakes, at)
		}
	}
	if a, ok := s.LatestAttempt(cur.ID, s.Visit); ok {
		if at, ok := stragglerWake(s, a); ok {
			wakes = append(wakes, at)
		}
	}
	switch cur.Type {
	case workflow.TypeCommand:
		a, ok := s.LatestAttempt(cur.ID, s.Visit)
		if !ok {
			break
		}
		switch {
		case a.Status == AttemptStatusRunning || a.Status == AttemptStatusCompleted:
			if dl, ok := attemptDeadline(a); ok {
				wakes = append(wakes, dl)
			}
		case a.Status == AttemptStatusLost && a.Idempotent && a.CancelReason != ReasonTimeout:
			if at, ok := lostRetryAt(s, a); ok {
				wakes = append(wakes, at)
			}
		}
	case workflow.TypeAgent:
		a, ok := s.LatestAttempt(cur.ID, s.Visit)
		if !ok {
			break
		}
		if a.Status == AttemptStatusRunning || a.Status == AttemptStatusCompleted {
			if dl, ok := attemptDeadline(a); ok {
				wakes = append(wakes, dl)
			}
		}
		if at, ok := agentRetryAt(a); ok && len(s.OpenVisitGates(cur.ID, s.Visit)) == 0 {
			wakes = append(wakes, at)
		}
	case workflow.TypeGate:
		if g, ok := s.Gates[VisitID(cur.ID, s.Visit)]; ok && g.Status == GateStatusOpen {
			if dl, ok := g.Deadline(); ok {
				wakes = append(wakes, dl)
			}
		}
	}
	return wakes
}
