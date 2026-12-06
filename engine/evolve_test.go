package engine

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/journal"
)

// buildAttempt requests and starts build.1.a1 on a chain from startedChain.
func buildAttempt(c *chain) {
	c.must(onAttempt(dr(EventAttemptRequested, AttemptRequested{
		Spec:       AttemptSpec{Kind: AttemptKindCommand, Commands: []string{"make"}, Workdir: testWT, Timeout: 600e9, Idempotent: true},
		Idempotent: true,
	}), "build", 1, 1))
	c.must(onAttempt(dr(EventAttemptStarted, AttemptStarted{ShimPID: 42}), "build", 1, 1))
}

// --- Run state table ---

func TestRunCreatedStartsPreparing(t *testing.T) {
	c := newChain(t)
	c.must(created(parseWF(t, wfMain)))
	s := c.s
	if s.Status != StatusPreparing {
		t.Fatalf("status = %q, want preparing", s.Status)
	}
	if s.Run != testRun || s.BaseCommit != testBase || s.Head != testBase || s.Worktree != testWT {
		t.Errorf("run=%q base=%q head=%q worktree=%q", s.Run, s.BaseCommit, s.Head, s.Worktree)
	}
	if s.Stage != -1 || s.Workflow == nil || len(s.Workflow.Stages) != 3 {
		t.Errorf("stage=%d workflow=%v", s.Stage, s.Workflow)
	}
	if s.Last.Seq != 1 || s.Last.Hash != c.head.Hash {
		t.Errorf("last = %+v, want seq 1 hash %s", s.Last, c.head.Hash)
	}
}

func TestFirstRecordMustBeRunCreated(t *testing.T) {
	c := newChain(t)
	c.illegal(dr(EventRunFailed, RunFailed{Reason: "x"}))
}

func TestRunCreatedTwiceIsIllegal(t *testing.T) {
	c := newChain(t)
	c.must(created(parseWF(t, wfMain)))
	c.illegal(created(parseWF(t, wfMain)))
}

func TestRunCreatedNeedsAWorkflow(t *testing.T) {
	c := newChain(t)
	c.illegal(dr(EventRunCreated, RunCreated{BaseCommit: testBase}))
}

func TestPreparingToRunning(t *testing.T) {
	c := startedChain(t, wfMain)
	if c.s.Status != StatusRunning || c.s.Stage != 0 || c.s.Visit != 1 || c.s.Phase != PhaseActive {
		t.Fatalf("status=%q stage=%d visit=%d phase=%q", c.s.Status, c.s.Stage, c.s.Visit, c.s.Phase)
	}
	if c.s.Visits["build"] != 1 {
		t.Errorf("visits = %v", c.s.Visits)
	}
}

func TestStageEnteredBeforeWorktreeIsIllegal(t *testing.T) {
	c := newChain(t)
	c.must(created(parseWF(t, wfMain)))
	c.illegal(onStage(dr(EventStageEntered, StageEntered{Kind: "command", InputCommit: testBase}), "build", 1))
}

func TestStageEnteredWrongStageOrVisitIsIllegal(t *testing.T) {
	c := newChain(t)
	c.must(created(parseWF(t, wfMain)))
	c.must(onEffect(dr(EventEffectRequested, EffectSpec{Kind: EffectWorktree, Try: 1}), WorktreeEffectID, "", 0))
	c.must(onEffect(dr(EventEffectSucceeded, EffectSucceeded{}), WorktreeEffectID, "", 0))
	c.illegal(onStage(dr(EventStageEntered, StageEntered{Kind: "gate"}), "approve", 1))
	c.illegal(onStage(dr(EventStageEntered, StageEntered{Kind: "command"}), "build", 2))
	c.illegal(onStage(dr(EventStageEntered, StageEntered{Kind: "gate"}), "build", 1))
	c.illegal(onStage(dr(EventStageEntered, StageEntered{Kind: "command"}), "nope", 1))
}

func TestRunCompletedAfterLastStage(t *testing.T) {
	c := startedChain(t, `{"version":1,"stages":[{"id":"only","type":"command","run":[]}]}`)
	c.illegal(dr(EventRunCompleted, RunCompleted{}))
	c.must(onStage(dr(EventStageSucceeded, StageSucceeded{OutputCommit: "c1"}), "only", 1))
	c.must(dr(EventRunCompleted, RunCompleted{Head: "c1"}))
	if c.s.Status != StatusCompleted || c.s.Head != "c1" {
		t.Fatalf("status=%q head=%q", c.s.Status, c.s.Head)
	}
	// Nothing follows a terminal state.
	c.illegal(dr(EventRunCancelRequested, RunCancelRequested{}))
	c.illegal(dr(EventNoteAdded, NoteAdded{Text: "late"}))
}

func TestRunCompletedBeforeLastStageIsIllegal(t *testing.T) {
	c := startedChain(t, wfMain)
	c.must(onStage(dr(EventStageSucceeded, StageSucceeded{OutputCommit: "c1"}), "build", 1))
	c.illegal(dr(EventRunCompleted, RunCompleted{}))
}

func TestRunFailedThenRetried(t *testing.T) {
	c := startedChain(t, wfMain)
	c.must(onStage(dr(EventStageFailed, StageFailed{Class: ClassExit}), "build", 1))
	c.must(dr(EventRunFailed, RunFailed{Reason: "build failed"}))
	if c.s.Status != StatusFailed || c.s.Reason != "build failed" {
		t.Fatalf("status=%q reason=%q", c.s.Status, c.s.Reason)
	}
	// A failed run rests: no stage is entered until a retry.
	c.illegal(onStage(dr(EventStageEntered, StageEntered{Kind: "command"}), "build", 2))
	c.must(journal.Draft{Type: EventRunRetried, Actor: human, Cause: "cmd:1", Data: RunRetried{Stage: "build"}})
	if c.s.Status != StatusRunning || c.s.RetryStage != "build" || c.s.Seen["cmd:1"] != c.s.Last.Seq {
		t.Fatalf("status=%q retry=%q seen=%v", c.s.Status, c.s.RetryStage, c.s.Seen)
	}
	// Only the retried stage may be entered.
	c.illegal(onStage(dr(EventStageEntered, StageEntered{Kind: "gate"}), "approve", 1))
	c.must(onStage(dr(EventStageEntered, StageEntered{Kind: "command", From: &StageFrom{Stage: "build", Visit: 1, Reason: "retried"}}), "build", 2))
	if c.s.RetryStage != "" || c.s.Visit != 2 || c.s.Phase != PhaseActive {
		t.Fatalf("retry=%q visit=%d phase=%q", c.s.RetryStage, c.s.Visit, c.s.Phase)
	}
}

func TestRunRetriedOnlyWhenFailed(t *testing.T) {
	c := startedChain(t, wfMain)
	c.illegal(dr(EventRunRetried, RunRetried{Stage: "build"}))
}

func TestRunFailedWithLiveAttemptIsIllegal(t *testing.T) {
	c := startedChain(t, wfMain)
	buildAttempt(c)
	c.illegal(dr(EventRunFailed, RunFailed{Reason: "x"}))
}

func TestCancelFromEachState(t *testing.T) {
	t.Run("preparing", func(t *testing.T) {
		c := newChain(t)
		c.must(created(parseWF(t, wfMain)))
		c.must(dr(EventRunCancelRequested, RunCancelRequested{}))
		if c.s.Status != StatusCancelling {
			t.Fatalf("status = %q", c.s.Status)
		}
	})
	t.Run("running", func(t *testing.T) {
		c := startedChain(t, wfMain)
		c.must(dr(EventRunCancelRequested, RunCancelRequested{}))
		if c.s.Status != StatusCancelling {
			t.Fatalf("status = %q", c.s.Status)
		}
	})
	t.Run("failed", func(t *testing.T) {
		c := startedChain(t, wfMain)
		c.must(dr(EventRunFailed, RunFailed{Reason: "x"}))
		c.must(dr(EventRunCancelRequested, RunCancelRequested{}))
		if c.s.Status != StatusCancelling {
			t.Fatalf("status = %q", c.s.Status)
		}
	})
	t.Run("cancelling", func(t *testing.T) {
		c := startedChain(t, wfMain)
		c.must(dr(EventRunCancelRequested, RunCancelRequested{}))
		c.illegal(dr(EventRunCancelRequested, RunCancelRequested{}))
	})
}

func TestRunCancelledNeedsSettledAttempts(t *testing.T) {
	c := startedChain(t, wfMain)
	buildAttempt(c)
	c.must(dr(EventRunCancelRequested, RunCancelRequested{}))
	c.illegal(dr(EventRunCancelled, RunCancelled{}))
	c.must(onAttempt(dr(EventAttemptCancelRequested, AttemptCancelRequested{Reason: ReasonRunCancelled}), "build", 1, 1))
	c.must(onAttempt(dr(EventAttemptExited, AttemptExited{Code: -1, Signal: "TERM"}), "build", 1, 1))
	c.must(dr(EventRunCancelled, RunCancelled{}))
	if c.s.Status != StatusCancelled {
		t.Fatalf("status = %q", c.s.Status)
	}
}

func TestRunCancelledOnlyWhenCancelling(t *testing.T) {
	c := startedChain(t, wfMain)
	c.illegal(dr(EventRunCancelled, RunCancelled{}))
}

func TestRunRecoveredRecordsEpoch(t *testing.T) {
	c := startedChain(t, wfMain)
	d := dr(EventRunRecovered, RunRecovered{Epoch: 1, LedgerSeq: 9, LedgerHash: "h"})
	c.must(d)
	if c.s.Status != StatusRunning || c.s.Epoch != 1 {
		t.Fatalf("status=%q epoch=%d", c.s.Status, c.s.Epoch)
	}
}

func TestCommandRejectedAddsSeen(t *testing.T) {
	c := startedChain(t, wfMain)
	c.must(journal.Draft{Type: EventCommandRejected, Actor: human, Cause: "cmd:9", Data: CommandRejected{Reason: "no"}})
	if c.s.Seen["cmd:9"] != c.s.Last.Seq {
		t.Fatalf("seen = %v", c.s.Seen)
	}
	// A cause is consumed once.
	c.illegal(journal.Draft{Type: EventCommandRejected, Actor: human, Cause: "cmd:9", Data: CommandRejected{Reason: "no"}})
}

func TestUnknownEventTypeIsAnError(t *testing.T) {
	c := startedChain(t, wfMain)
	err := c.apply(dr("run.exploded", nil))
	if err == nil || !strings.Contains(err.Error(), "run.exploded") {
		t.Fatalf("err = %v, want an error naming the type", err)
	}
}

// Readers skip a record of a type they do not know: Skip checks it follows
// the chain and moves past it without applying it. Evolve, which the daemon
// folds with, still refuses it.
func TestSkipUnknownType(t *testing.T) {
	if !IsKnownType(EventRunCreated) || !IsKnownType(EventNoteAdded) || IsKnownType("run.exploded") || IsKnownType("") {
		t.Fatal("IsKnownType is wrong")
	}
	c := startedChain(t, wfMain)
	r := c.build(dr("run.exploded", map[string]any{"why": "a later version"}))
	before := deepCopy(c.s)
	s, err := Skip(c.s, r)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, c.s) {
		t.Fatal("Skip changed its input state")
	}
	if s.Last != (Head{Seq: r.Seq, Hash: r.Hash, TS: r.TS}) || s.Status != c.s.Status || s.Stage != c.s.Stage {
		t.Fatalf("after Skip: last %+v status %s stage %d", s.Last, s.Status, s.Stage)
	}
	// The fold goes on after it.
	c.s, c.head = s, r.Head()
	c.must(dr(EventNoteAdded, NoteAdded{Text: "after"}))

	// A skipped record's cause is consumed, as any record's is: a later
	// record may not repeat it, and a skipped record may not repeat one.
	r = c.build(journal.Draft{Type: "run.exploded", Actor: human, Cause: "cmd:77"})
	if s, err = Skip(c.s, r); err != nil || s.Seen["cmd:77"] != r.Seq {
		t.Fatalf("skip with a cause: seen %v, err %v", s.Seen, err)
	}
	c.s, c.head = s, r.Head()
	c.illegal(journal.Draft{Type: EventCommandRejected, Actor: human, Cause: "cmd:77", Data: CommandRejected{Reason: "no"}})
	if _, err := Skip(c.s, c.build(journal.Draft{Type: "run.exploded", Actor: human, Cause: "cmd:77"})); !errors.Is(err, ErrIllegal) {
		t.Fatalf("repeated cause: err = %v, want ErrIllegal", err)
	}

	// A known type is not skipped, nor a record off the chain.
	if _, err := Skip(c.s, c.build(dr(EventNoteAdded, NoteAdded{Text: "x"}))); err == nil {
		t.Fatal("Skip of a known type succeeded")
	}
	r = c.build(dr("run.exploded", nil))
	r.Seq++
	if _, err := Skip(c.s, r); !errors.Is(err, ErrIllegal) {
		t.Fatalf("gap: err = %v, want ErrIllegal", err)
	}
	// Nor before run.created, nor after the run has ended.
	n := newChain(t)
	if _, err := Skip(n.s, n.build(dr("run.exploded", nil))); !errors.Is(err, ErrIllegal) {
		t.Fatalf("first record: err = %v, want ErrIllegal", err)
	}
	c.must(dr(EventRunCancelRequested, RunCancelRequested{Reason: "stop"}))
	c.must(dr(EventRunCancelled, nil))
	if _, err := Skip(c.s, c.build(dr("run.exploded", nil))); !errors.Is(err, ErrIllegal) {
		t.Fatalf("after run.cancelled: err = %v, want ErrIllegal", err)
	}
}

func TestBadDataIsAnError(t *testing.T) {
	c := startedChain(t, wfMain)
	if err := c.apply(dr(EventRunFailed, map[string]any{"reason": 7})); err == nil {
		t.Fatal("run.failed with a numeric reason was accepted")
	}
}

func TestRecordsMustFollowTheChain(t *testing.T) {
	c := startedChain(t, wfMain)
	r := c.build(dr(EventNoteAdded, NoteAdded{Text: "a"}))
	r.Seq += 1 // a gap
	if _, err := Evolve(c.s, r); !errors.Is(err, ErrIllegal) {
		t.Fatalf("gap: err = %v, want ErrIllegal", err)
	}
	r = c.build(dr(EventNoteAdded, NoteAdded{Text: "a"}))
	r.Prev = journal.ZeroHash
	if _, err := Evolve(c.s, r); !errors.Is(err, ErrIllegal) {
		t.Fatalf("wrong prev: err = %v, want ErrIllegal", err)
	}
	r = c.build(dr(EventNoteAdded, NoteAdded{Text: "a"}))
	r.Epoch = 0 // the chain is at epoch 1
	if _, err := Evolve(c.s, r); !errors.Is(err, ErrIllegal) {
		t.Fatalf("epoch regression: err = %v, want ErrIllegal", err)
	}
}

func TestIllegalErrorNamesSeqAndStates(t *testing.T) {
	c := startedChain(t, wfMain)
	err := c.apply(onAttempt(dr(EventAttemptStarted, AttemptStarted{}), "build", 1, 1))
	if !errors.Is(err, ErrIllegal) {
		t.Fatalf("err = %v", err)
	}
	for _, want := range []string{"seq 5", "attempt.started", "build.1.a1"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

// --- Stage transitions ---

func TestStageSucceededTwiceIsIllegal(t *testing.T) {
	c := startedChain(t, wfMain)
	c.must(onStage(dr(EventStageSucceeded, StageSucceeded{OutputCommit: "c1"}), "build", 1))
	if c.s.Phase != PhaseSucceeded || c.s.Head != "c1" {
		t.Fatalf("phase=%q head=%q", c.s.Phase, c.s.Head)
	}
	c.illegal(onStage(dr(EventStageSucceeded, StageSucceeded{OutputCommit: "c1"}), "build", 1))
	c.illegal(onStage(dr(EventStageFailed, StageFailed{Class: ClassExit}), "build", 1))
}

func TestStageOutcomeForOtherVisitIsIllegal(t *testing.T) {
	c := startedChain(t, wfMain)
	c.illegal(onStage(dr(EventStageSucceeded, StageSucceeded{}), "build", 2))
	c.illegal(onStage(dr(EventStageSucceeded, StageSucceeded{}), "approve", 1))
}

func TestStageSucceededWithLiveAttemptIsIllegal(t *testing.T) {
	c := startedChain(t, wfMain)
	buildAttempt(c)
	c.illegal(onStage(dr(EventStageSucceeded, StageSucceeded{}), "build", 1))
}

func TestStageEnteredFollowsSuccessToNextStage(t *testing.T) {
	c := startedChain(t, wfMain)
	c.must(onStage(dr(EventStageSucceeded, StageSucceeded{OutputCommit: "c1"}), "build", 1))
	c.illegal(onStage(dr(EventStageEntered, StageEntered{Kind: "command"}), "ship", 1))
	c.must(onStage(dr(EventStageEntered, StageEntered{Kind: "gate", InputCommit: "c1"}), "approve", 1))
}

func TestStageEnteredAfterFailureFollowsLoopTarget(t *testing.T) {
	c := startedChain(t, wfLoop)
	c.must(onStage(dr(EventStageSucceeded, StageSucceeded{OutputCommit: "c1"}), "implement", 1))
	c.must(onStage(dr(EventStageEntered, StageEntered{Kind: "command", InputCommit: "c1"}), "verify", 1))
	c.must(onStage(dr(EventStageFailed, StageFailed{Class: ClassExit}), "verify", 1))
	if c.s.Phase != PhaseFailed || c.s.FailClass != ClassExit {
		t.Fatalf("phase=%q class=%q", c.s.Phase, c.s.FailClass)
	}
	c.illegal(onStage(dr(EventStageEntered, StageEntered{Kind: "command"}), "verify", 2))
	c.must(onStage(dr(EventStageEntered, StageEntered{Kind: "command", From: &StageFrom{Stage: "verify", Visit: 1, Reason: "exit"}}), "implement", 2))
	if c.s.Loops["verify"] != 1 {
		t.Fatalf("loops = %v", c.s.Loops)
	}
}

// --- Attempt state table ---

func TestAttemptLifecycle(t *testing.T) {
	c := startedChain(t, wfMain)
	c.must(onAttempt(dr(EventAttemptRequested, AttemptRequested{Spec: AttemptSpec{Kind: AttemptKindCommand, Commands: []string{"make"}}, Idempotent: true}), "build", 1, 1))
	a := c.s.Attempts["build.1.a1"]
	if a.Status != AttemptStatusRequested || a.N != 1 || a.Stage != "build" || !a.Idempotent {
		t.Fatalf("attempt = %+v", a)
	}
	c.must(onAttempt(dr(EventAttemptStarted, AttemptStarted{ShimPID: 42}), "build", 1, 1))
	if a := c.s.Attempts["build.1.a1"]; a.Status != AttemptStatusRunning || !a.StartedAt.Equal(c.head.TS) {
		t.Fatalf("attempt = %+v", a)
	}
	c.must(onAttempt(dr(EventAttemptProgress, AttemptProgress{Offset: 100}), "build", 1, 1))
	c.must(onAttempt(dr(EventAttemptSessionBound, AttemptSessionBound{NativeSession: "s1"}), "build", 1, 1))
	if a := c.s.Attempts["build.1.a1"]; a.Status != AttemptStatusRunning || a.Cursor.Offset != 100 || a.NativeSession != "s1" {
		t.Fatalf("attempt = %+v", a)
	}
	// The cursor never goes back.
	c.illegal(onAttempt(dr(EventAttemptProgress, AttemptProgress{Offset: 50}), "build", 1, 1))
	ref := &blob.Ref{SHA256: "out", Size: 3}
	c.must(onAttempt(dr(EventAttemptExited, AttemptExited{Code: 2, Offset: 120, Stdout: ref}), "build", 1, 1))
	a = c.s.Attempts["build.1.a1"]
	if a.Status != AttemptStatusExited || a.Code != 2 || a.Cursor.Offset != 120 || a.Stdout == nil || a.Stdout.SHA256 != "out" {
		t.Fatalf("attempt = %+v", a)
	}
	// Nothing follows an exit.
	c.illegal(onAttempt(dr(EventAttemptLost, AttemptLost{Reason: "x"}), "build", 1, 1))
	c.illegal(onAttempt(dr(EventAttemptProgress, AttemptProgress{Offset: 200}), "build", 1, 1))
	c.illegal(onAttempt(dr(EventAttemptCancelRequested, AttemptCancelRequested{Reason: ReasonTimeout}), "build", 1, 1))
}

func TestAttemptCompletedThenCancelledThenLost(t *testing.T) {
	c := startedChain(t, wfMain)
	buildAttempt(c)
	c.must(onAttempt(dr(EventAttemptCompleted, AttemptCompleted{Offset: 10, Result: "done"}), "build", 1, 1))
	if a := c.s.Attempts["build.1.a1"]; a.Status != AttemptStatusCompleted {
		t.Fatalf("status = %q", a.Status)
	}
	c.illegal(onAttempt(dr(EventAttemptCompleted, AttemptCompleted{Offset: 10}), "build", 1, 1))
	c.must(onAttempt(dr(EventAttemptCancelRequested, AttemptCancelRequested{Reason: ReasonTimeout}), "build", 1, 1))
	if a := c.s.Attempts["build.1.a1"]; a.Status != AttemptStatusCancelling || a.CancelReason != ReasonTimeout {
		t.Fatalf("attempt = %+v", a)
	}
	c.illegal(onAttempt(dr(EventAttemptCancelRequested, AttemptCancelRequested{Reason: ReasonTimeout}), "build", 1, 1))
	c.must(onAttempt(dr(EventAttemptLost, AttemptLost{Reason: "gone"}), "build", 1, 1))
	if a := c.s.Attempts["build.1.a1"]; a.Status != AttemptStatusLost || a.LostReason != "gone" || a.EndedAt.IsZero() {
		t.Fatalf("attempt = %+v", a)
	}
}

func TestAttemptIllegalPairs(t *testing.T) {
	c := startedChain(t, wfMain)
	// Unknown attempt.
	c.illegal(onAttempt(dr(EventAttemptStarted, AttemptStarted{}), "build", 1, 1))
	c.illegal(onAttempt(dr(EventAttemptExited, AttemptExited{}), "build", 1, 1))
	// Wrong numbering: attempts count from 1 within a visit.
	c.illegal(onAttempt(dr(EventAttemptRequested, AttemptRequested{Spec: AttemptSpec{Kind: AttemptKindCommand}}), "build", 1, 2))
	// Another stage's visit.
	c.illegal(onAttempt(dr(EventAttemptRequested, AttemptRequested{Spec: AttemptSpec{Kind: AttemptKindCommand}}), "ship", 1, 1))
	c.must(onAttempt(dr(EventAttemptRequested, AttemptRequested{Spec: AttemptSpec{Kind: AttemptKindCommand}}), "build", 1, 1))
	// Requested twice; a second attempt while one is live.
	c.illegal(onAttempt(dr(EventAttemptRequested, AttemptRequested{Spec: AttemptSpec{Kind: AttemptKindCommand}}), "build", 1, 1))
	c.illegal(onAttempt(dr(EventAttemptRequested, AttemptRequested{Spec: AttemptSpec{Kind: AttemptKindCommand}}), "build", 1, 2))
	// Not started yet.
	c.illegal(onAttempt(dr(EventAttemptExited, AttemptExited{}), "build", 1, 1))
	c.illegal(onAttempt(dr(EventAttemptProgress, AttemptProgress{Offset: 1}), "build", 1, 1))
	c.illegal(onAttempt(dr(EventAttemptCompleted, AttemptCompleted{}), "build", 1, 1))
	c.must(onAttempt(dr(EventAttemptStarted, AttemptStarted{}), "build", 1, 1))
	c.illegal(onAttempt(dr(EventAttemptStarted, AttemptStarted{}), "build", 1, 1))
}

func TestAttemptRequestedNotStartedCanBeCancelledOrLost(t *testing.T) {
	c := startedChain(t, wfMain)
	c.must(onAttempt(dr(EventAttemptRequested, AttemptRequested{Spec: AttemptSpec{Kind: AttemptKindCommand}}), "build", 1, 1))
	c.must(onAttempt(dr(EventAttemptCancelRequested, AttemptCancelRequested{Reason: ReasonRunCancelled}), "build", 1, 1))
	// A start that raced the cancel is recorded; the attempt stays cancelling.
	c.must(onAttempt(dr(EventAttemptStarted, AttemptStarted{ShimPID: 7}), "build", 1, 1))
	if a := c.s.Attempts["build.1.a1"]; a.Status != AttemptStatusCancelling || a.StartedAt.IsZero() {
		t.Fatalf("attempt = %+v", a)
	}
	c.must(onAttempt(dr(EventAttemptExited, AttemptExited{Code: -1, Signal: "KILL"}), "build", 1, 1))

	c2 := startedChain(t, wfMain)
	c2.must(onAttempt(dr(EventAttemptRequested, AttemptRequested{Spec: AttemptSpec{Kind: AttemptKindCommand}}), "build", 1, 1))
	c2.must(onAttempt(dr(EventAttemptLost, AttemptLost{Reason: "shim failed to start"}), "build", 1, 1))
}

func TestAttemptRequestedNeedsAnActiveCommandVisit(t *testing.T) {
	c := startedChain(t, `{"version":1,"stages":[{"id":"approve","type":"gate"}]}`)
	c.illegal(onAttempt(dr(EventAttemptRequested, AttemptRequested{Spec: AttemptSpec{Kind: AttemptKindCommand}}), "approve", 1, 1))
}

func TestAttemptRecordsAfterLoss(t *testing.T) {
	c := startedChain(t, wfMain)
	buildAttempt(c)
	c.must(onAttempt(dr(EventAttemptLost, AttemptLost{Reason: "reboot"}), "build", 1, 1))
	c.must(onAttempt(dr(EventAttemptRequested, AttemptRequested{Spec: AttemptSpec{Kind: AttemptKindCommand}, ResumeOf: "build.1.a1", Idempotent: true}), "build", 1, 2))
	if n := c.s.LostCount("build", 1); n != 1 {
		t.Fatalf("lost = %d", n)
	}
	a, ok := c.s.LatestAttempt("build", 1)
	if !ok || a.ID != "build.1.a2" || a.ResumeOf != "build.1.a1" {
		t.Fatalf("latest = %+v", a)
	}
}

func TestToolRecordsAdvanceOutSeq(t *testing.T) {
	c := startedChain(t, wfMain)
	buildAttempt(c)
	d := onAttempt(dr(EventAttemptToolRequested, AttemptToolRequested{OutSeq: 1, Tool: "t"}), "build", 1, 1)
	d.Cause = "out:build.1.a1/1"
	c.must(d)
	if a := c.s.Attempts["build.1.a1"]; a.Cursor.OutSeq != 1 {
		t.Fatalf("cursor = %+v", a.Cursor)
	}
	d = onAttempt(dr(EventAttemptToolRequested, AttemptToolRequested{OutSeq: 3, Tool: "t"}), "build", 1, 1)
	d.Cause = "out:build.1.a1/3"
	c.illegal(d) // a gap
	c.must(onAttempt(dr(EventAttemptToolAnswered, AttemptToolAnswered{OutSeq: 1}), "build", 1, 1))
}

// --- Effects ---

func TestEffectLifecycle(t *testing.T) {
	c := newChain(t)
	c.must(created(parseWF(t, wfMain)))
	c.illegal(onEffect(dr(EventEffectSucceeded, EffectSucceeded{}), WorktreeEffectID, "", 0))
	c.must(onEffect(dr(EventEffectRequested, EffectSpec{Kind: EffectWorktree, Try: 1}), WorktreeEffectID, "", 0))
	c.illegal(onEffect(dr(EventEffectRequested, EffectSpec{Kind: EffectWorktree, Try: 1}), WorktreeEffectID, "", 0))
	c.must(onEffect(dr(EventEffectFailed, EffectFailed{Error: "index.lock", Retryable: true}), WorktreeEffectID, "", 0))
	e := c.s.Effects[WorktreeEffectID]
	if e.Status != EffectStatusFailed || !e.Retryable || e.Error != "index.lock" {
		t.Fatalf("effect = %+v", e)
	}
	// A failed effect may be requested again, with the next try.
	c.illegal(onEffect(dr(EventEffectRequested, EffectSpec{Kind: EffectWorktree, Try: 1}), WorktreeEffectID, "", 0))
	c.must(onEffect(dr(EventEffectRequested, EffectSpec{Kind: EffectWorktree, Try: 2}), WorktreeEffectID, "", 0))
	c.must(onEffect(dr(EventEffectSucceeded, EffectSucceeded{Result: EffectResult{SHA: testBase}}), WorktreeEffectID, "", 0))
	c.illegal(onEffect(dr(EventEffectSucceeded, EffectSucceeded{}), WorktreeEffectID, "", 0))
	c.illegal(onEffect(dr(EventEffectFailed, EffectFailed{}), WorktreeEffectID, "", 0))
	c.illegal(onEffect(dr(EventEffectRequested, EffectSpec{Kind: EffectWorktree, Try: 3}), WorktreeEffectID, "", 0))
}

// Every effect.requested record's hash is kept, oldest first: a commit's
// Jackstay-Journal trailer names one, and reconciling accepts any of them.
func TestEffectRequestedHashes(t *testing.T) {
	c := startedChain(t, wfMain)
	id := CommitEffectID("build", 1)
	other := CommitEffectID("build", 2)
	c.must(onEffect(dr(EventEffectRequested, EffectSpec{Kind: EffectCommit, Try: 1}), id, "build", 1))
	first := c.recs[len(c.recs)-1].Hash
	if got := c.s.Effects[id].RequestedHashes; !slices.Equal(got, []string{first}) {
		t.Fatalf("after try 1: RequestedHashes = %v, want [%s]", got, first)
	}
	held := c.s // a state taken before the next request must not change
	c.must(onEffect(dr(EventEffectFailed, EffectFailed{Error: "busy", Retryable: true}), id, "build", 1))
	c.must(onEffect(dr(EventEffectRequested, EffectSpec{Kind: EffectCommit, Try: 2}), id, "build", 1))
	second := c.recs[len(c.recs)-1].Hash
	c.must(onEffect(dr(EventEffectFailed, EffectFailed{Error: "busy", Retryable: true}), id, "build", 1))
	c.must(onEffect(dr(EventEffectRequested, EffectSpec{Kind: EffectCommit, Try: 3}), id, "build", 1))
	third := c.recs[len(c.recs)-1].Hash
	c.must(onEffect(dr(EventEffectSucceeded, EffectSucceeded{Result: EffectResult{SHA: testBase}}), id, "build", 1))
	if got, want := c.s.Effects[id].RequestedHashes, []string{first, second, third}; !slices.Equal(got, want) {
		t.Fatalf("RequestedHashes = %v, want %v", got, want)
	}
	if got := held.Effects[id].RequestedHashes; !slices.Equal(got, []string{first}) {
		t.Fatalf("an earlier state's RequestedHashes changed to %v", got)
	}
	if got := c.s.Effects[other].RequestedHashes; got != nil {
		t.Fatalf("an effect never requested has hashes %v", got)
	}
}

func TestEffectAmbiguousThenResolved(t *testing.T) {
	c := startedChain(t, wfMain)
	id := CommitEffectID("build", 1)
	c.must(onEffect(dr(EventEffectRequested, EffectSpec{Kind: EffectCommit, Try: 1}), id, "build", 1))
	c.must(onEffect(dr(EventEffectAmbiguous, EffectAmbiguous{Evidence: "?"}), id, "build", 1))
	c.illegal(onEffect(dr(EventEffectSucceeded, EffectSucceeded{}), id, "build", 1))
	c.illegal(onEffect(dr(EventEffectResolved, EffectResolved{As: "maybe"}), id, "build", 1))
	c.must(onEffect(dr(EventEffectResolved, EffectResolved{As: "succeeded"}), id, "build", 1))
	if e := c.s.Effects[id]; e.Status != EffectStatusResolved || e.ResolvedAs != "succeeded" {
		t.Fatalf("effect = %+v", e)
	}
}

func TestEffectNeedsAnID(t *testing.T) {
	c := newChain(t)
	c.must(created(parseWF(t, wfMain)))
	c.illegal(dr(EventEffectRequested, EffectSpec{Kind: EffectWorktree, Try: 1}))
}

// --- Gates ---

func gateChain(t *testing.T) *chain {
	c := startedChain(t, wfMain)
	c.must(onStage(dr(EventStageSucceeded, StageSucceeded{OutputCommit: "c1"}), "build", 1))
	c.must(onStage(dr(EventStageEntered, StageEntered{Kind: "gate", InputCommit: "c1"}), "approve", 1))
	c.must(onStage(dr(EventGateOpened, GateOpened{Gate: "approve.1", Kind: GateApproval,
		Subject: GateSubject{Kind: "manifest", Digest: "d1"}, Options: []string{ChoiceApprove, ChoiceReject}, Expires: 3600e9}), "approve", 1))
	return c
}

func TestGateLifecycle(t *testing.T) {
	c := gateChain(t)
	g := c.s.Gates["approve.1"]
	if g.Status != GateStatusOpen || g.Subject.Digest != "d1" || !g.OpenedAt.Equal(c.head.TS) {
		t.Fatalf("gate = %+v", g)
	}
	if dl, ok := g.Deadline(); !ok || !dl.Equal(g.OpenedAt.Add(time.Hour)) {
		t.Fatalf("deadline = %v %v", dl, ok)
	}
	if !c.s.Blocked() {
		t.Error("an open gate with no live attempt is not Blocked")
	}
	c.illegal(onStage(dr(EventGateOpened, GateOpened{Gate: "approve.1", Kind: GateApproval, Options: []string{"approve"}}), "approve", 1))
	c.must(journal.Draft{Type: EventGateDecided, Actor: human, Cause: "cmd:1", Stage: "approve", Visit: 1,
		Data: GateDecided{Gate: "approve.1", Choice: ChoiceApprove, Seen: "d1"}})
	if g := c.s.Gates["approve.1"]; g.Status != GateStatusDecided || g.Choice != ChoiceApprove {
		t.Fatalf("gate = %+v", g)
	}
	if c.s.Blocked() {
		t.Error("Blocked with no open gate")
	}
	// Decided on a decided gate; expired after a decision.
	c.illegal(journal.Draft{Type: EventGateDecided, Actor: human, Cause: "cmd:2", Data: GateDecided{Gate: "approve.1", Choice: ChoiceReject, Seen: "d1"}})
	c.illegal(dr(EventGateExpired, GateExpired{Gate: "approve.1"}))
}

func TestGateDecidedIllegalPairs(t *testing.T) {
	c := gateChain(t)
	c.illegal(dr(EventGateDecided, GateDecided{Gate: "nope.1", Choice: ChoiceApprove, Seen: "d1"}))
	c.illegal(dr(EventGateDecided, GateDecided{Gate: "approve.1", Choice: "maybe", Seen: "d1"}))
	c.illegal(dr(EventGateDecided, GateDecided{Gate: "approve.1", Choice: ChoiceApprove, Seen: "stale"}))
}

func TestGateExpiredAndSuperseded(t *testing.T) {
	c := gateChain(t)
	c.must(dr(EventGateExpired, GateExpired{Gate: "approve.1"}))
	if g := c.s.Gates["approve.1"]; g.Status != GateStatusExpired {
		t.Fatalf("gate = %+v", g)
	}
	c.illegal(dr(EventGateSuperseded, GateSuperseded{Gate: "approve.1"}))

	c = gateChain(t)
	c.must(dr(EventGateSuperseded, GateSuperseded{Gate: "approve.1"}))
	if g := c.s.Gates["approve.1"]; g.Status != GateStatusSuperseded {
		t.Fatalf("gate = %+v", g)
	}
	c.illegal(dr(EventGateExpired, GateExpired{Gate: "approve.1"}))
}

func TestGateOpenedNeedsAnID(t *testing.T) {
	c := startedChain(t, wfMain)
	c.illegal(onStage(dr(EventGateOpened, GateOpened{Kind: GateApproval, Options: []string{"approve"}}), "build", 1))
}

// --- Other ---

func TestArtifactAndNote(t *testing.T) {
	c := startedChain(t, wfMain)
	c.must(dr(EventArtifactRecorded, ArtifactRecorded{Name: "spec", Blob: blob.Ref{SHA256: "s", Size: 1}}))
	c.must(dr(EventNoteAdded, NoteAdded{Text: "hello"}))
	if c.s.Artifacts["spec"].SHA256 != "s" || c.s.Notes != 1 {
		t.Fatalf("artifacts=%v notes=%d", c.s.Artifacts, c.s.Notes)
	}
}

// --- Purity ---

func TestEvolveDoesNotMutateInput(t *testing.T) {
	// chain.apply checks this for every record; this test makes sure the
	// check sees every map by mutating a clone.
	c := gateChain(t)
	orig := c.s
	cl := orig.Clone()
	cl.Visits["build"] = 99
	cl.Gates["approve.1"] = Gate{}
	cl.Seen["x"] = 1
	cl.Loops["x"] = 1
	cl.Effects["x"] = Effect{}
	cl.Attempts["x"] = Attempt{}
	cl.Artifacts["x"] = blob.Ref{}
	if orig.Visits["build"] == 99 || orig.Gates["approve.1"].ID == "" || orig.Seen["x"] != 0 || orig.Loops["x"] != 0 {
		t.Fatal("Clone shares a map with the original")
	}
	if _, ok := orig.Attempts["x"]; ok {
		t.Fatal("Clone shares Attempts")
	}
	if _, ok := orig.Artifacts["x"]; ok {
		t.Fatal("Clone shares Artifacts")
	}
	if _, ok := orig.Effects["x"]; ok {
		t.Fatal("Clone shares Effects")
	}
}

func TestAgentOnlyRecordsAreFolded(t *testing.T) {
	c := startedChain(t, wfMain)
	buildAttempt(c)
	c.illegal(onAttempt(dr(EventAttemptParked, AttemptParked{}), "build", 1, 1))
	c.must(onAttempt(dr(EventAttemptParked, AttemptParked{Gate: "build.1.q1"}), "build", 1, 1))
	if a := c.s.Attempts["build.1.a1"]; a.Gate != "build.1.q1" {
		t.Fatalf("attempt = %+v", a)
	}
	c.illegal(onAttempt(dr(EventAttemptToolAnswered, AttemptToolAnswered{OutSeq: 1}), "build", 1, 1))
	c.must(dr(EventBudgetExceeded, BudgetExceeded{Scope: "visit", Dim: "usd", Limit: 5, Used: 6}))
	c.must(dr(EventBudgetExtended, BudgetExtended{Limit: 10}))
	c.illegal(dr(EventArtifactRecorded, ArtifactRecorded{}))
}

// A run.created whose workflow has a stage ID the workflow parser would
// refuse is illegal: stage IDs become parts of paths (attempt directories).
func TestRunCreatedRefusesABadStageID(t *testing.T) {
	for _, id := range []string{"../../x", "a/b", "", "UPPER", strings.Repeat("a", 33)} {
		c := newChain(t)
		wf := parseWF(t, wfMain)
		wf.Stages[1].ID = id
		c.illegal(created(wf))
	}
}
