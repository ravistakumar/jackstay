package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/workflow"
)

// StragglerRecheck is how long after a person chose recheck at a straggler
// gate the engine waits for the attempt's end before it opens the gate
// again: the supervisor reports the end within a poll of the lock coming
// free. A constant, so NextWake needs no policy.
const StragglerRecheck = 3 * time.Second

// StragglerGateID is the ID of the k-th straggler gate (from 1) of attempt
// id: <attempt>.straggler, then <attempt>.straggler.<k>.
func StragglerGateID(attempt string, k int) string {
	if k == 1 {
		return attempt + ".straggler"
	}
	return attempt + ".straggler." + strconv.Itoa(k)
}

// stragglerGates returns the IDs of attempt a's straggler gates, in order.
func stragglerGates(s RunState, a Attempt) []string {
	var ids []string
	for k := 1; ; k++ {
		id := StragglerGateID(a.ID, k)
		if _, ok := s.Gates[id]; !ok {
			return ids
		}
		ids = append(ids, id)
	}
}

// decideStraggler decides the straggler gates of the active visit of
// stage cur (design appendix E): it supersedes one whose attempt has
// ended; and for the visit's latest attempt, held by a straggler
// (attempt.held) past its timeout, it opens a gate, opens it again
// StragglerRecheck after a recheck that did not see the end, or, on fail,
// ends the attempt as lost and fails the stage with ClassStraggler. It
// returns nothing when the stage's own rules decide.
func decideStraggler(s RunState, cur workflow.Stage, now time.Time) []journal.Draft {
	var ds []journal.Draft
	for _, id := range s.OpenGates() {
		g := s.Gates[id]
		if g.Kind == GateStraggler && !s.Attempts[AttemptID(g.Stage, g.Visit, g.Attempt)].Status.Live() {
			ds = append(ds, journal.Draft{Type: EventGateSuperseded, Stage: g.Stage, Visit: g.Visit, Attempt: g.Attempt,
				Data: GateSuperseded{Gate: id}})
		}
	}
	if len(ds) > 0 {
		return ds
	}
	a, ok := s.LatestAttempt(cur.ID, s.Visit)
	if !ok || !a.Status.Live() || a.Held == nil {
		return nil
	}
	if dl, ok := attemptDeadline(a); !ok || now.Before(dl) {
		return nil
	}
	open, reason := stragglerNext(s, a, now)
	if reason != "" {
		return superseding(s, cur, []journal.Draft{
			attemptDraft(EventAttemptLost, a.Stage, a.Visit, a.N, AttemptLost{Reason: "abandoned: " + reason}),
			stageDraft(EventStageFailed, cur.ID, s.Visit, StageFailed{Class: ClassStraggler,
				Reason: "a straggler outlived attempt " + a.ID + ": " + reason}),
		})
	}
	return open
}

// stragglerNext is what the straggler gates of attempt a, live and held,
// call for: the gate to open (the first; the next once a recheck's wait is
// over; the next after one a cancel superseded), or, after fail, the
// reason the attempt is given up (failed). It returns nothing while a gate
// is open or a recheck waits.
func stragglerNext(s RunState, a Attempt, now time.Time) (open []journal.Draft, failed string) {
	ids := stragglerGates(s, a)
	if len(ids) == 0 {
		return openStraggler(s, a, 1), ""
	}
	g := s.Gates[ids[len(ids)-1]]
	switch {
	case g.Status == GateStatusSuperseded:
		return openStraggler(s, a, len(ids)+1), ""
	case g.Status != GateStatusDecided:
		return nil, ""
	case g.Choice == ChoiceFail:
		return nil, fmt.Sprintf("%s chose fail while a process still held %s", g.ID, a.Held.ChildLock)
	case g.Choice == ChoiceRecheck && !now.Before(g.DecidedAt.Add(StragglerRecheck)):
		return openStraggler(s, a, len(ids)+1), ""
	}
	return nil, ""
}

// openStraggler opens the k-th straggler gate of attempt a.
func openStraggler(s RunState, a Attempt, k int) []journal.Draft {
	id := StragglerGateID(a.ID, k)
	sum := sha256.Sum256([]byte("straggler\x00" + s.Run + "\x00" + id + "\x00" + a.Held.ChildLock))
	exit := fmt.Sprintf("code %d", a.Held.Code)
	switch {
	case a.Held.ShimDied:
		exit = "its shim died, so how is unknown"
	case a.Held.Signal != "":
		exit = "signal " + a.Held.Signal
	}
	lock := a.Held.ChildLock
	prompt := fmt.Sprintf("attempt %s exited (%s), but a process it started still holds %s past the stage timeout (%s), "+
		"so nothing can run in the worktree. Find it with: lsof %s, stop it, then choose recheck; "+
		"or choose fail to fail the stage and the run now (jackstay retry later runs beside it if it still runs)",
		a.ID, exit, lock, a.Spec.Timeout, shellQuote(lock))
	if s.Status == StatusCancelling {
		prompt = fmt.Sprintf("attempt %s exited (%s) when the cancel stopped it, but a process it started still holds %s, "+
			"so the cancel cannot finish. Find it with: lsof %s, stop it, then choose recheck; "+
			"or choose fail to give it up and let the cancel finish (the process may still change the worktree)",
			a.ID, exit, lock, shellQuote(lock))
	}
	return []journal.Draft{{
		Type: EventGateOpened, Stage: a.Stage, Visit: a.Visit, Attempt: a.N,
		Data: GateOpened{
			Gate:    id,
			Kind:    GateStraggler,
			Subject: GateSubject{Kind: GateStraggler, Digest: hex.EncodeToString(sum[:])},
			Options: []string{ChoiceRecheck, ChoiceFail},
			Prompt:  prompt,
		},
	}}
}

// stragglerWake is when a recheck at a straggler gate of attempt a opens
// the next one, if it is waiting for that.
func stragglerWake(s RunState, a Attempt) (time.Time, bool) {
	if !a.Status.Live() || a.Held == nil {
		return time.Time{}, false
	}
	ids := stragglerGates(s, a)
	if len(ids) == 0 {
		return time.Time{}, false
	}
	g := s.Gates[ids[len(ids)-1]]
	if g.Status != GateStatusDecided || g.Choice != ChoiceRecheck {
		return time.Time{}, false
	}
	return g.DecidedAt.Add(StragglerRecheck), true
}

// shellQuote returns p as one shell word: as it is when it needs no
// quoting, else single-quoted.
func shellQuote(p string) string {
	for _, r := range p {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-+:@%,=", r)) {
			return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
		}
	}
	return p
}
