package cli

import (
	"fmt"
	"time"

	"github.com/ravistakumar/jackstay/engine"
)

// retryJSON is the wait before the next attempt of an agent stage visit
// (engine.AttemptRetryScheduled), in `status --json`.
type retryJSON struct {
	// Attempt is the attempt that ended.
	Attempt string `json:"attempt"`
	// Mode is resume, nudge or limit.
	Mode string    `json:"mode"`
	At   time.Time `json:"at"`
	// Count is the resume's number in the visit and Max the most there
	// are (resume); the nudge's (1); the usage limit's number in a row.
	Count  int    `json:"count"`
	Max    int    `json:"max,omitempty"`
	Class  string `json:"class"`
	Reason string `json:"reason,omitempty"`
	// Fresh says the next attempt starts a new session.
	Fresh bool `json:"fresh,omitempty"`
}

// retryOf returns the wait before the next attempt of the visit of stage,
// if its latest attempt ended with a retry scheduled and the run goes on.
func retryOf(s engine.RunState, stage string, visit int) *retryJSON {
	if s.Status.Terminal() || s.Status == engine.StatusFailed {
		return nil
	}
	a, ok := s.LatestAttempt(stage, visit)
	if !ok || a.Retry == nil || a.Status.Live() {
		return nil
	}
	r := a.Retry
	j := &retryJSON{Attempt: a.ID, Mode: r.Mode, At: r.At, Count: r.Count, Class: r.Class, Reason: r.Reason, Fresh: r.Fresh}
	if r.Mode == engine.RetryResume {
		j.Max = engine.MaxAgentResumes
	}
	return j
}

// line is the wait as status shows it at now.
func (r retryJSON) line(now time.Time) string {
	if r.Mode == engine.RetryResume {
		return fmt.Sprintf("%s: %s, %s", r.next(now), r.Class, oneLine(r.Reason))
	}
	return fmt.Sprintf("%s: %s", r.next(now), oneLine(r.Reason))
}

// next says what happens next, and when, seen at now.
func (r retryJSON) next(now time.Time) string {
	in := "now"
	if d := r.At.Sub(now).Round(time.Second); d > 0 {
		in = "in " + d.String()
	}
	switch r.Mode {
	case engine.RetryNudge:
		return "nudging the agent " + in
	case engine.RetryLimit:
		return fmt.Sprintf("waiting for the usage limit until %s (%s)", r.At.UTC().Format(time.RFC3339), in)
	}
	verb := "resuming"
	if r.Fresh {
		verb = "starting a fresh session"
	}
	return fmt.Sprintf("%s %s (%d/%d)", verb, in, r.Count, r.Max)
}
