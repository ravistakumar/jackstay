package engine

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// retryFresh is retry with Fresh, through the check, as the handler does it.
func (m *sim) retryFresh(stage string) {
	m.t.Helper()
	args := RetryArgs{Stage: stage, Fresh: true}
	if err := CheckRetryArgs(m.s, args); err != nil {
		m.t.Fatalf("CheckRetryArgs(%+v): %v", args, err)
	}
	m.command(EventRunRetried, RunRetried{Stage: stage, Fresh: true})
}

// jackstay retry --fresh on an agent stage snapshots the failed tree, resets
// the worktree to the visit's input commit, and starts a new session whose
// feedback names the failure, the snapshot ref and the reset; the old session
// is not resumed.
func TestRetryFreshAgent(t *testing.T) {
	m := reviewSim(t)
	m.start("implement.1.a1")
	m.bind("implement.1.a1", "impl-sess")
	m.call("implement.1.a1", AttemptToolRequested{OutSeq: 1, Tool: ToolComplete, Args: args(`{"status":"failed","summary":"no login"}`)})
	m.settle()
	m.exitAgent("implement.1.a1", 0, "")
	m.settle()
	m.wantStatus(StatusFailed)
	reason := m.s.Reason
	head := m.s.Head
	m.retryFresh("")
	seq := m.s.RetriedSeq
	m.settle()
	snap, reset := RetrySnapshotEffectID(seq), RetryResetEffectID(seq)
	m.wantIntents("effect " + snap)
	e := m.s.Effects[snap]
	if e.Stage != "" || e.Spec.Kind != EffectSnapshot || e.Spec.Params.Attempt != "implement.1.a1" ||
		e.Spec.Params.Branch != testBranch || e.Spec.Params.Path != testWT {
		t.Fatalf("snapshot %+v", e)
	}
	m.effects()
	m.settle()
	m.wantIntents("effect " + reset)
	if r := m.s.Effects[reset]; r.Spec.Kind != EffectReset || r.Spec.Params.Head != head || r.Spec.Params.Branch != testBranch {
		t.Fatalf("reset %+v", r)
	}
	if m.s.Visits["implement"] != 1 {
		t.Fatalf("a visit was entered before the reset: %v", m.s.Visits)
	}
	m.effects()
	m.settle()
	from := m.s.From
	if from == nil || !from.Fresh || from.Reason != FromRetried || from.Failure != reason ||
		from.Snapshot != "refs/jackstay/"+m.s.Run+"/failed/implement.1.a1" {
		t.Fatalf("from %+v", from)
	}
	m.effects() // implement.2's feedback
	m.settle()
	fb := m.s.Effects["implement.2.feedback"].Spec.Params.Feedback
	if fb == nil || fb.Origin != FeedbackRetry {
		t.Fatalf("feedback %+v", fb)
	}
	text := FeedbackText(*fb, nil)
	for _, want := range []string{"jackstay retry --fresh", reason, from.Snapshot, short7(head)} {
		if !strings.Contains(text, want) {
			t.Errorf("feedback has no %q:\n%s", want, text)
		}
	}
	a := m.attempt("implement.2.a1")
	if a.Spec.Resume || a.Spec.Session == "impl-sess" || a.ResumeOf != "" || a.Spec.Feedback == "" {
		t.Fatalf("implement.2.a1 after retry --fresh %+v", a)
	}
	if m.s.RetryFresh || m.s.RetryFailure != "" {
		t.Fatalf("retry state left after the visit was entered: %v %q", m.s.RetryFresh, m.s.RetryFailure)
	}
}

func short7(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

// A command stage's fresh retry resets before the visit, then runs its
// commands again; an earlier stage may be named.
func TestRetryFreshCommand(t *testing.T) {
	m := newSim(t, wfLoop)
	m.prepare()
	m.runAttempt("implement.1.a1", 0)
	head := m.s.Head
	m.runAttempt("verify.1.a1", 1)
	m.runAttempt("implement.2.a1", 0)
	m.runAttempt("verify.2.a1", 1)
	m.runAttempt("implement.3.a1", 0)
	m.runAttempt("verify.3.a1", 1)
	m.wantStatus(StatusFailed)
	head = m.s.Head
	m.retryFresh("implement")
	seq := m.s.RetriedSeq
	m.settle()
	if p := m.s.Effects[RetrySnapshotEffectID(seq)].Spec.Params; p.Attempt != "verify.3.a1" {
		t.Fatalf("snapshot of %q, want the failed attempt verify.3.a1", p.Attempt)
	}
	m.effects()
	m.settle()
	if p := m.s.Effects[RetryResetEffectID(seq)].Spec.Params; p.Head != head {
		t.Fatalf("reset to %q, want %q", p.Head, head)
	}
	m.effects()
	m.settle()
	if _, ok := m.s.Attempts["implement.4.a1"]; !ok || m.s.From == nil || !m.s.From.Fresh {
		t.Fatalf("no fresh visit implement.4: %v %+v", m.s.Visits, m.s.From)
	}
	m.runAttempt("implement.4.a1", 0)
	m.runAttempt("verify.4.a1", 0)
	m.wantStatus(StatusCompleted)
}

// A snapshot that fails retryably is requested again after its backoff,
// which NextWake names; one that fails otherwise fails the run, and the
// next retry --fresh starts over with effects of its own.
func TestRetryFreshEffectFailures(t *testing.T) {
	m := newSim(t, wfLoop)
	m.prepare()
	m.runAttempt("implement.1.a1", 1)
	m.wantStatus(StatusFailed)
	m.retryFresh("")
	seq := m.s.RetriedSeq
	m.settle()
	snap := RetrySnapshotEffectID(seq)
	m.failEffect(snap, true)
	m.settle()
	at, ok := NextWake(m.s)
	if !ok || !at.Equal(m.now.Add(2*time.Second)) {
		t.Fatalf("NextWake = %v %v, want the snapshot's backoff", at, ok)
	}
	m.now = at
	m.settle()
	if e := m.s.Effects[snap]; e.Status != EffectStatusRequested || e.Spec.Try != 2 {
		t.Fatalf("snapshot after its backoff %+v", e)
	}
	m.failEffect(snap, false)
	m.settle()
	m.wantStatus(StatusFailed)
	if m.s.Visits["implement"] != 1 {
		t.Fatalf("a visit was entered: %v", m.s.Visits)
	}
	m.retryFresh("")
	seq2 := m.s.RetriedSeq
	m.settle()
	m.wantIntents("effect " + RetrySnapshotEffectID(seq2))
	m.effects()
	m.settle()
	m.effects()
	m.settle()
	if _, ok := m.s.Attempts["implement.2.a1"]; !ok {
		t.Fatalf("no implement.2.a1 after the second retry --fresh")
	}
}

// The journal cannot skip or reorder the fresh retry's steps.
func TestRetryFreshIllegal(t *testing.T) {
	// Before any stage was entered there is no tree to reset.
	c := newChain(t)
	c.must(created(parseWF(t, wfMain)))
	c.must(dr(EventRunFailed, RunFailed{Reason: "no worktree"}))
	if err := CheckRetryArgs(c.s, RetryArgs{Fresh: true}); !errors.Is(err, ErrIllegal) {
		t.Errorf("fresh before a stage: %v", err)
	}
	c.illegal(dr(EventRunRetried, RunRetried{Fresh: true}))

	c = startedChain(t, wfMain)
	c.must(onStage(dr(EventStageFailed, StageFailed{Class: ClassExit, Reason: "exit 1"}), "build", 1))
	c.must(dr(EventRunFailed, RunFailed{Reason: "build failed"}))
	head := c.s.Head
	// A snapshot or reset outside a fresh retry is refused.
	c.must(dr(EventRunRetried, RunRetried{}))
	seq := c.s.RetriedSeq
	c.illegal(onEffect(dr(EventEffectRequested, EffectSpec{Kind: EffectSnapshot, Try: 1}), RetrySnapshotEffectID(seq), "", 0))
	// A plain retry's visit may not claim to be fresh.
	c.illegal(onStage(dr(EventStageEntered, StageEntered{Kind: "command", InputCommit: head,
		From: &StageFrom{Stage: "build", Visit: 1, Reason: FromRetried, Fresh: true}}), "build", 2))
	c.must(onStage(dr(EventStageEntered, StageEntered{Kind: "command", InputCommit: head,
		From: &StageFrom{Stage: "build", Visit: 1, Reason: FromRetried}}), "build", 2))
	c.must(onStage(dr(EventStageFailed, StageFailed{Class: ClassExit, Reason: "exit 1"}), "build", 2))
	c.must(dr(EventRunFailed, RunFailed{Reason: "build failed"}))

	c.must(dr(EventRunRetried, RunRetried{Fresh: true}))
	seq = c.s.RetriedSeq
	snap, reset := RetrySnapshotEffectID(seq), RetryResetEffectID(seq)
	fresh := onStage(dr(EventStageEntered, StageEntered{Kind: "command", InputCommit: head,
		From: &StageFrom{Stage: "build", Visit: 2, Reason: FromRetried, Fresh: true}}), "build", 3)
	// Not before the reset; not without saying it is fresh.
	c.illegal(fresh)
	// The reset only after the snapshot succeeded; each under this retry's ID.
	c.illegal(onEffect(dr(EventEffectRequested, EffectSpec{Kind: EffectReset, Params: EffectParams{Head: head}, Try: 1}), reset, "", 0))
	c.illegal(onEffect(dr(EventEffectRequested, EffectSpec{Kind: EffectSnapshot, Try: 1}), RetrySnapshotEffectID(seq-1), "", 0))
	c.illegal(onEffect(dr(EventEffectRequested, EffectSpec{Kind: EffectSnapshot, Try: 1}), snap, "build", 2))
	c.must(onEffect(dr(EventEffectRequested, EffectSpec{Kind: EffectSnapshot, Try: 1}), snap, "", 0))
	c.must(onEffect(dr(EventEffectSucceeded, EffectSucceeded{Result: EffectResult{SHA: "s1", Ref: "refs/jackstay/r/failed/build.2"}}), snap, "", 0))
	c.illegal(fresh)
	c.must(onEffect(dr(EventEffectRequested, EffectSpec{Kind: EffectReset, Params: EffectParams{Head: head}, Try: 1}), reset, "", 0))
	c.must(onEffect(dr(EventEffectSucceeded, EffectSucceeded{Result: EffectResult{SHA: head}}), reset, "", 0))
	c.illegal(onStage(dr(EventStageEntered, StageEntered{Kind: "command", InputCommit: head,
		From: &StageFrom{Stage: "build", Visit: 2, Reason: FromRetried}}), "build", 3))
	c.must(fresh)
	if c.s.RetryFresh {
		t.Fatal("RetryFresh after the visit was entered")
	}
}
