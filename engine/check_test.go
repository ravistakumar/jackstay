package engine

import (
	"errors"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/internal/journal"
)

func TestCheckGateDecision(t *testing.T) {
	c := gateChain(t) // approve.1 open, digest d1
	for _, tc := range []struct {
		gate, choice, seen string
		want               error
	}{
		{"approve.1", ChoiceApprove, "d1", nil},
		{"approve.1", ChoiceReject, "d1", nil},
		{"nope.1", ChoiceApprove, "d1", ErrNotFound},
		{"approve.1", ChoiceApprove, "d0", ErrStaleSubject},
		{"approve.1", "maybe", "d1", ErrIllegal},
	} {
		if err := CheckGateDecision(c.s, tc.gate, tc.choice, tc.seen); !errors.Is(err, tc.want) || (tc.want == nil) != (err == nil) {
			t.Errorf("CheckGateDecision(%s, %s, %s) = %v, want %v", tc.gate, tc.choice, tc.seen, err, tc.want)
		}
	}
	if err := CheckGateDecision(RunState{}, "approve.1", ChoiceApprove, "d1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("no run: %v", err)
	}

	decided := gateChain(t)
	decided.must(journal.Draft{Type: EventGateDecided, Actor: human, Cause: "cmd:1", Data: GateDecided{Gate: "approve.1", Choice: ChoiceApprove, Seen: "d1"}})
	if err := CheckGateDecision(decided.s, "approve.1", ChoiceApprove, "d1"); !errors.Is(err, ErrGateDecided) {
		t.Errorf("decided gate: %v", err)
	}

	expired := gateChain(t)
	expired.must(dr(EventGateExpired, GateExpired{Gate: "approve.1"}))
	if err := CheckGateDecision(expired.s, "approve.1", ChoiceApprove, "d1"); !errors.Is(err, ErrExpired) {
		t.Errorf("expired gate: %v", err)
	}

	// Once an expired gate has failed the run, a late decision still hears
	// that the gate expired, not just that the run is not running.
	expired.must(dr(EventRunFailed, RunFailed{Reason: "gate expired"}))
	if err := CheckGateDecision(expired.s, "approve.1", ChoiceApprove, "d1"); !errors.Is(err, ErrExpired) {
		t.Errorf("expired gate, failed run: %v", err)
	}

	cancelling := gateChain(t)
	cancelling.must(dr(EventRunCancelRequested, RunCancelRequested{}))
	if err := CheckGateDecision(cancelling.s, "approve.1", ChoiceApprove, "d1"); !errors.Is(err, ErrIllegal) {
		t.Errorf("cancelling run: %v", err)
	}
}

func TestCheckCancel(t *testing.T) {
	if err := CheckCancel(RunState{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("no run: %v", err)
	}
	c := startedChain(t, wfMain)
	if err := CheckCancel(c.s); err != nil {
		t.Errorf("running: %v", err)
	}
	c.must(dr(EventRunCancelRequested, RunCancelRequested{}))
	if err := CheckCancel(c.s); !errors.Is(err, ErrIllegal) {
		t.Errorf("cancelling: %v", err)
	}
	c.must(dr(EventRunCancelled, RunCancelled{}))
	if err := CheckCancel(c.s); !errors.Is(err, ErrRunSealed) {
		t.Errorf("cancelled: %v", err)
	}
}

func TestCheckRetry(t *testing.T) {
	c := startedChain(t, wfMain)
	if err := CheckRetry(c.s, ""); !errors.Is(err, ErrIllegal) {
		t.Errorf("running: %v", err)
	}
	c.must(onStage(dr(EventStageSucceeded, StageSucceeded{OutputCommit: "c1"}), "build", 1))
	c.must(onStage(dr(EventStageEntered, StageEntered{Kind: "gate", InputCommit: "c1"}), "approve", 1))
	c.must(dr(EventRunFailed, RunFailed{Reason: "x"}))
	for _, tc := range []struct {
		stage string
		want  error
	}{
		{"", nil},
		{"approve", nil},
		{"build", nil},
		{"ship", ErrIllegal}, // later than where it failed
		{"nope", ErrNotFound},
	} {
		if err := CheckRetry(c.s, tc.stage); !errors.Is(err, tc.want) || (tc.want == nil) != (err == nil) {
			t.Errorf("CheckRetry(%q) = %v, want %v", tc.stage, err, tc.want)
		}
	}
	// Evolve agrees with the check.
	c.illegal(dr(EventRunRetried, RunRetried{Stage: "ship"}))
	c.must(dr(EventRunRetried, RunRetried{Stage: "build"}))

	done := startedChain(t, `{"version":1,"stages":[{"id":"only","type":"command","run":[]}]}`)
	done.must(onStage(dr(EventStageSucceeded, StageSucceeded{}), "only", 1))
	done.must(dr(EventRunCompleted, RunCompleted{}))
	if err := CheckRetry(done.s, ""); !errors.Is(err, ErrRunSealed) {
		t.Errorf("completed: %v", err)
	}
}

func TestOutboxOrderAndShapes(t *testing.T) {
	c := startedChain(t, wfMain)
	c.must(onAttempt(dr(EventAttemptRequested, AttemptRequested{Spec: AttemptSpec{Kind: AttemptKindCommand, Commands: []string{"make"}}, Idempotent: true}), "build", 1, 1))
	c.must(onAttempt(dr(EventAttemptStarted, AttemptStarted{}), "build", 1, 1))
	c.must(onAttempt(dr(EventAttemptProgress, AttemptProgress{Offset: 77}), "build", 1, 1))
	c.must(onEffect(dr(EventEffectRequested, EffectSpec{Kind: EffectCommit, Params: EffectParams{InputCommit: testBase}, Try: 1}), "build.1.commit", "build", 1))
	got := Outbox(c.s)
	if len(got) != 2 {
		t.Fatalf("outbox = %+v", got)
	}
	if got[0].Kind != IntentWatchAttempt || got[0].ID != "build.1.a1" || got[0].Cursor.Offset != 77 || got[0].Attempt == nil {
		t.Errorf("intent 0 = %+v", got[0])
	}
	if got[1].Kind != IntentEffect || got[1].ID != "build.1.commit" || got[1].Effect == nil || got[1].Effect.Params.InputCommit != testBase {
		t.Errorf("intent 1 = %+v", got[1])
	}
	// The intents are copies: changing one does not change the state.
	got[1].Effect.Params.InputCommit = "x"
	if Outbox(c.s)[1].Effect.Params.InputCommit != testBase {
		t.Error("Outbox shares an EffectSpec with the state")
	}
}

func TestNextWakeEarliest(t *testing.T) {
	c := gateChain(t) // gate approve.1 expires 1h after it opened
	g := c.s.Gates["approve.1"]
	w, ok := NextWake(c.s)
	if !ok || !w.Equal(g.OpenedAt.Add(time.Hour)) {
		t.Fatalf("wake = %v %v", w, ok)
	}
	c.must(dr(EventRunCancelRequested, RunCancelRequested{}))
	if _, ok := NextWake(c.s); ok {
		t.Fatal("a cancelling run waits on a gate's expiry")
	}
}
