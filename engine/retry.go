package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/runner"
	"github.com/ravistakumar/jackstay/workflow"
)

// MaxAgentResumes is how many times an agent attempt that failed is
// resumed (or started afresh) within one stage visit. The next failure
// fails the run, which rests until jackstay retry.
const MaxAgentResumes = 3

// RetryPolicy is how long the engine waits before the next attempt of an
// agent stage visit (design appendix B, "What the engine does when an
// attempt ends"). Zero fields take the defaults; tests shorten them.
type RetryPolicy struct {
	// Backoff is the wait before the first, second and third resume after
	// an agent failure (the last repeats if it is shorter). Default 10 s,
	// 1 min, 5 min.
	Backoff []time.Duration
	// LimitWait is the wait after a usage limit whose reset time the agent
	// did not give, doubling with each limit in a row up to LimitMax.
	// Default 15 min and 2 h.
	LimitWait, LimitMax time.Duration
}

// DefaultRetryPolicy is the policy of a zero RetryPolicy.
var DefaultRetryPolicy = RetryPolicy{
	Backoff:   []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute},
	LimitWait: 15 * time.Minute,
	LimitMax:  2 * time.Hour,
}

func (p RetryPolicy) withDefaults() RetryPolicy {
	if len(p.Backoff) == 0 {
		p.Backoff = DefaultRetryPolicy.Backoff
	}
	if p.LimitWait <= 0 {
		p.LimitWait = DefaultRetryPolicy.LimitWait
	}
	if p.LimitMax <= 0 {
		p.LimitMax = DefaultRetryPolicy.LimitMax
	}
	return p
}

// backoff is the wait before resume number k (from 1).
func (p RetryPolicy) backoff(k int) time.Duration {
	return p.Backoff[min(k, len(p.Backoff))-1]
}

// limitWait is the wait after the k-th usage limit in a row (from 1).
func (p RetryPolicy) limitWait(k int) time.Duration {
	w := p.LimitWait
	for i := 1; i < k && w < p.LimitMax; i++ {
		w *= 2
	}
	return min(w, p.LimitMax)
}

// resumable lists the runners whose sessions a later invocation can
// continue (runner.Capabilities.Resume), by name: Decide reads nothing but
// the state.
var resumable = map[string]bool{workflow.RunnerFake: true, workflow.RunnerClaude: true, workflow.RunnerCodex: true}

// The texts of a resumed turn (ResumeText).
const (
	// ResumeInterrupted continues a turn that was interrupted: a crash, a
	// lost process, an error, a timeout or a usage limit.
	ResumeInterrupted = "interrupted"
	// ResumeNudge reminds an agent that stopped without jackstay_complete.
	ResumeNudge = "nudge"
)

// ResumeText is the whole prompt of a resumed turn of visit visit of stage
// stage of run: kind ResumeInterrupted or ResumeNudge. The session
// already holds the preamble and the stage's instructions, so it only
// names where the agent is and what to do now.
func ResumeText(kind, run, stage string, visit int) string {
	where := fmt.Sprintf("You are working in jackstay run %s, stage %q, visit %d.\n\n", run, stage, visit)
	if kind == ResumeNudge {
		return where + `You stopped without calling jackstay_complete. Finish the stage and call
it now, with status done, blocked or failed.
`
	}
	return where + `Your previous turn was interrupted. Continue the stage where you left off;
call jackstay_context if you need the details again. When you are
finished call jackstay_complete with status done, blocked or failed.
`
}

// ResumeDigest is the digest of ResumeText's text: bare lowercase hex
// SHA-256.
func ResumeDigest(kind, run, stage string, visit int) string {
	sum := sha256.Sum256([]byte(ResumeText(kind, run, stage, visit)))
	return hex.EncodeToString(sum[:])
}

// FreshSessionID is the session the engine gives attempt n of a stage
// visit that starts a new session, for a runner that takes a preset one:
// SessionID for the first attempt, and for a later one (a fresh start) an
// ID that also depends on n, since the visit's own ID may already name a
// session the agent knows.
func FreshSessionID(run, stage string, visit, n int) string {
	if n <= 1 {
		return SessionID(run, stage, visit)
	}
	return SessionID(run, fmt.Sprintf("%s\x00fresh\x00%d", stage, n), visit)
}

// sessionOf is the session a resume after attempt a continues: the one it
// bound, else the one it was itself resuming, else none.
func sessionOf(a Attempt) string {
	if a.NativeSession != "" {
		return a.NativeSession
	}
	if a.Spec.Resume {
		return a.Spec.Session
	}
	return ""
}

// agentEnded decides an agent attempt a that ended (exited or lost)
// without an accepted jackstay_complete: once its retry is scheduled it
// requests the next attempt when that is due; before, it decides what the
// end means:
//
//   - it could never start: the run fails at once;
//   - turn end auth: the run fails, asking for a login;
//   - turn end budget: the stage fails, class budget;
//   - turn end limit: wait for the reset, then resume (not counted);
//   - timed out, lost, killed, non-zero, a transient or error turn end, a
//     second clean end without jackstay_complete in the visit, or
//     resume_unavailable (afresh): resume after a backoff, at most
//     MaxAgentResumes times in the visit, then the run fails;
//   - a first clean end without jackstay_complete: nudge at once.
func agentEnded(s RunState, st workflow.Stage, a Attempt, now time.Time, p RetryPolicy) []journal.Draft {
	if r := a.Retry; r != nil {
		if now.Before(r.At) {
			return nil
		}
		return requestNext(s, st, a)
	}
	turn := a.TurnEnded
	switch {
	case a.CannotStart:
		return runFailed(fmt.Sprintf("%s could not start, so it is not retried: %s", a.ID, a.LostReason))
	case a.CancelReason == ReasonTimeout:
		return scheduleResume(s, a, now, p, ClassTimeout, "timed out after "+a.Spec.Timeout.String(), false)
	case a.Status == AttemptStatusLost:
		return scheduleResume(s, a, now, p, ClassLost, "the agent was lost: "+a.LostReason, false)
	case turn == runner.ReasonAuth:
		return runFailed(fmt.Sprintf("log in to %s, then jackstay retry: %s ended because the agent is not logged in",
			a.Spec.Runner, a.ID))
	case turn == runner.ReasonBudget:
		return stageFailed(s, st, ClassBudget, "the agent's turn ended on its budget")
	case turn == runner.ReasonLimit:
		k := 1
		for n := a.N - 1; n >= 1; n-- {
			prev, ok := s.Attempts[AttemptID(a.Stage, a.Visit, n)]
			if !ok || prev.Retry == nil || prev.Retry.Mode != RetryLimit {
				break
			}
			k++
		}
		at := now.Add(p.limitWait(k))
		reason := "the usage limit was reached"
		if a.ResetAt != nil {
			at = *a.ResetAt
			if at.Before(now) {
				at = now
			}
			reason += "; it resets at " + a.ResetAt.UTC().Format(time.RFC3339)
		}
		return []journal.Draft{retryDraft(a, AttemptRetryScheduled{Mode: RetryLimit, At: at, Count: k,
			Class: runner.ReasonLimit, Reason: reason, Fresh: freshAfter(a)})}
	case turn == runner.ReasonResumeUnavailable:
		return scheduleResume(s, a, now, p, runner.ReasonResumeUnavailable, "the agent could not resume its session", true)
	case a.Signal != "":
		return scheduleResume(s, a, now, p, ClassExit, "killed by signal "+a.Signal, false)
	case a.Code != 0:
		class := ClassExit
		if turn == runner.ReasonTransient || turn == runner.ReasonError {
			class = turn
		}
		return scheduleResume(s, a, now, p, class, fmt.Sprintf("exit status %d", a.Code), false)
	case turn == runner.ReasonTransient || turn == runner.ReasonError:
		return scheduleResume(s, a, now, p, turn, "the turn ended with "+turn+" error", false)
	}
	reason := "the agent stopped without calling jackstay_complete"
	if nudged(s, a) {
		return scheduleResume(s, a, now, p, ClassNoComplete, reason+" again", false)
	}
	return []journal.Draft{retryDraft(a, AttemptRetryScheduled{Mode: RetryNudge, At: now, Count: 1,
		Class: ClassNoComplete, Reason: reason, Fresh: freshAfter(a)})}
}

// scheduleResume schedules the resume after agent failure class of
// attempt a, or fails the run if the visit's resumes are used up.
func scheduleResume(s RunState, a Attempt, now time.Time, p RetryPolicy, class, reason string, fresh bool) []journal.Draft {
	done := countedResumes(s, a)
	if done >= MaxAgentResumes {
		var parts []string
		for n := 1; n < a.N; n++ {
			prev, ok := s.Attempts[AttemptID(a.Stage, a.Visit, n)]
			if ok && prev.Retry != nil && prev.Retry.Mode == RetryResume {
				parts = append(parts, fmt.Sprintf("%s %s: %s", prev.ID, prev.Retry.Class, prev.Retry.Reason))
			}
		}
		parts = append(parts, fmt.Sprintf("%s %s: %s", a.ID, class, reason))
		return runFailed(fmt.Sprintf("%s: the agent failed %d times and its %d resumes are used up (%s); jackstay retry starts the stage again",
			VisitID(a.Stage, a.Visit), done+1, MaxAgentResumes, strings.Join(parts, "; ")))
	}
	return []journal.Draft{retryDraft(a, AttemptRetryScheduled{Mode: RetryResume, At: now.Add(p.backoff(done + 1)),
		Count: done + 1, Class: class, Reason: reason, Fresh: fresh || freshAfter(a)})}
}

// freshAfter says the attempt after a cannot resume a's session: the
// runner cannot resume, or there is no session to resume.
func freshAfter(a Attempt) bool {
	return !resumable[a.Spec.Runner] || sessionOf(a) == ""
}

// countedResumes counts the resumes (and fresh starts) of a's visit that
// count toward MaxAgentResumes.
func countedResumes(s RunState, a Attempt) int {
	n := 0
	for _, x := range s.Attempts {
		if x.Stage == a.Stage && x.Visit == a.Visit && x.Retry != nil && x.Retry.Mode == RetryResume {
			n++
		}
	}
	return n
}

// nudged says a's visit has already nudged its agent once.
func nudged(s RunState, a Attempt) bool {
	for _, x := range s.Attempts {
		if x.Stage == a.Stage && x.Visit == a.Visit && x.Retry != nil && x.Retry.Mode == RetryNudge {
			return true
		}
	}
	return false
}

// requestNext requests the attempt after a, as its retry says: a fresh
// start (the stage's prompt after the preamble, a new session), or a resume
// of a's session with the nudge or the interrupted text.
func requestNext(s RunState, st workflow.Stage, a Attempt) []journal.Draft {
	n := a.N + 1
	spec, fail := agentSpec(s, st, n)
	if fail != nil {
		return fail
	}
	if !a.Retry.Fresh {
		kind := ResumeInterrupted
		if a.Retry.Class == ClassNoComplete {
			kind = ResumeNudge
		}
		spec.Resume, spec.Session = true, sessionOf(a)
		spec.ResumePrompt = ResumeDigest(kind, s.Run, st.ID, s.Visit)
	}
	return requestAgent(st, s.Visit, n, spec, a.ID)
}

func retryDraft(a Attempt, d AttemptRetryScheduled) journal.Draft {
	return attemptDraft(EventAttemptRetryScheduled, a.Stage, a.Visit, a.N, d)
}

// agentRetryAt returns when the next attempt after agent attempt a is due,
// if a retry was scheduled after it.
func agentRetryAt(a Attempt) (time.Time, bool) {
	if a.Status.Live() || a.Retry == nil {
		return time.Time{}, false
	}
	return a.Retry.At, true
}
