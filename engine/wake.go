package engine

import (
	"time"

	"github.com/jackstay-run/jackstay/workflow"
)

// NextWake returns the earliest time at which Decide would act on its own,
// with nothing else happening: the timeout of the running attempt, the
// expiry of the open gate, or the end of a lost attempt's backoff. It
// returns false if there is none. Each is a journaled timestamp plus a
// duration, so after a restart the same wake comes back, and one already
// past fires at once.
func NextWake(s RunState) (time.Time, bool) {
	if s.Status != StatusRunning || s.Phase != PhaseActive || s.RetryStage != "" {
		return time.Time{}, false
	}
	cur, ok := s.CurrentStage()
	if !ok {
		return time.Time{}, false
	}
	var wakes []time.Time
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
	case workflow.TypeGate:
		if g, ok := s.Gates[VisitID(cur.ID, s.Visit)]; ok && g.Status == GateStatusOpen {
			if dl, ok := g.Deadline(); ok {
				wakes = append(wakes, dl)
			}
		}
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
