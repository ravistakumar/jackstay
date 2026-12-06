package engine

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// Errors the engine reports. Compare them with errors.Is.
var (
	// ErrNotFound means a run, stage or gate does not exist.
	ErrNotFound = errors.New("engine: not found")
	// ErrRunSealed means the run is over: completed or cancelled.
	ErrRunSealed = errors.New("engine: run sealed")
	// ErrGateDecided means the gate is no longer open: decided or superseded.
	ErrGateDecided = errors.New("engine: gate already decided")
	// ErrStaleSubject means a decision echoed a subject digest other than the
	// one the gate shows: the person decided on something else.
	ErrStaleSubject = errors.New("engine: stale subject")
	// ErrExpired means the gate expired before the decision.
	ErrExpired = errors.New("engine: expired")
	// ErrIllegal means a record or command is not a legal next step.
	ErrIllegal = errors.New("engine: illegal transition")
	// ErrPoisoned means the run's journal failed to fold and the run accepts
	// no more work.
	ErrPoisoned = errors.New("engine: run poisoned")
)

// The command handler calls these validators before appending a command's
// outcome. When one returns nil the handler appends the outcome record
// (gate.decided, run.cancel_requested, run.retried), which Evolve then
// accepts; otherwise it appends command.rejected with the error's text.

// checkRun reports a run that does not exist or is over.
func checkRun(s RunState) error {
	switch {
	case s.Status == StatusNone:
		return fmt.Errorf("%w: no such run", ErrNotFound)
	case s.Status.Terminal():
		return fmt.Errorf("%w: the run is %s", ErrRunSealed, s.Status)
	}
	return nil
}

// CheckGateDecision checks a decision on gate gateID: the run is running,
// the gate exists (ErrNotFound) and is open (ErrExpired if it expired,
// ErrGateDecided if it was decided or superseded), seen equals the digest of
// the gate's subject (ErrStaleSubject), and choice is one of the gate's
// options (ErrIllegal). A question gate with no options takes any answer
// that is not blank, of at most MaxAnswerBytes.
func CheckGateDecision(s RunState, gateID, choice, seen string) error {
	if err := checkRun(s); err != nil {
		return err
	}
	// A gate that is gone or closed says so first: "gate expired" tells a
	// person more than "the run is failed" once the expiry failed the run.
	// A straggler gate is decided while cancelling too: the cancel waits on it.
	if g, ok := s.Gates[gateID]; ok && g.Status == GateStatusOpen && s.Status != StatusRunning &&
		!(s.Status == StatusCancelling && g.Kind == GateStraggler) {
		return fmt.Errorf("%w: the run is %s", ErrIllegal, s.Status)
	}
	return checkDecision(s, gateID, choice, seen)
}

// checkDecision checks the gate side of a decision.
func checkDecision(s RunState, gateID, choice, seen string) error {
	g, ok := s.Gates[gateID]
	switch {
	case !ok:
		return fmt.Errorf("%w: no gate %q", ErrNotFound, gateID)
	case g.Status == GateStatusExpired:
		return fmt.Errorf("%w: gate %s expired", ErrExpired, gateID)
	case g.Status != GateStatusOpen:
		return fmt.Errorf("%w: gate %s is %s", ErrGateDecided, gateID, g.Status)
	case seen != g.Subject.Digest:
		return fmt.Errorf("%w: gate %s shows %s, the decision saw %q", ErrStaleSubject, gateID, g.Subject.Digest, seen)
	case g.Kind == GateQuestion && len(g.Options) == 0:
		switch {
		case strings.TrimSpace(choice) == "":
			return fmt.Errorf("%w: gate %s needs an answer", ErrIllegal, gateID)
		case len(choice) > MaxAnswerBytes:
			return fmt.Errorf("%w: the answer is %d bytes; at most %d", ErrIllegal, len(choice), MaxAnswerBytes)
		case !utf8.ValidString(choice):
			return fmt.Errorf("%w: the answer is not UTF-8", ErrIllegal)
		}
	case !slices.Contains(g.Options, choice):
		return fmt.Errorf("%w: %q is not one of gate %s's options %v", ErrIllegal, choice, gateID, g.Options)
	}
	return nil
}

// CheckCancel checks a cancel: the run exists, is not over (ErrRunSealed)
// and is not already cancelling (ErrIllegal).
func CheckCancel(s RunState) error {
	if err := checkRun(s); err != nil {
		return err
	}
	if s.Status == StatusCancelling {
		return fmt.Errorf("%w: the run is already cancelling", ErrIllegal)
	}
	return nil
}

// CheckRetry checks a retry that re-enters stage ("" means the stage the run
// failed in): the run has failed (ErrIllegal otherwise; ErrRunSealed if it is
// over) and stage exists (ErrNotFound) and is not later than the stage the
// run failed in (ErrIllegal).
func CheckRetry(s RunState, stage string) error {
	return CheckRetryArgs(s, RetryArgs{Stage: stage})
}

// CheckRetryArgs is CheckRetry for a retry's arguments: a fresh retry also
// needs a stage to have been entered (before one there is no tree to
// reset; ErrIllegal).
func CheckRetryArgs(s RunState, args RetryArgs) error {
	if err := checkRun(s); err != nil {
		return err
	}
	if s.Status != StatusFailed {
		return fmt.Errorf("%w: the run is %s, not failed", ErrIllegal, s.Status)
	}
	if err := checkRetryFresh(s, args.Fresh); err != nil {
		return err
	}
	return checkRetryStage(s, args.Stage)
}
