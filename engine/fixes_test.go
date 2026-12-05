package engine

import (
	"reflect"
	"testing"
	"time"
)

// A retryable effect failure is requested again only after a backoff counted
// from the effect.failed record: 2s after the first failure, 10s after the
// second. NextWake reports each.
func TestEffectRetryBackoff(t *testing.T) {
	m := newSim(t, wfMain)
	m.settle()
	for i, wait := range []time.Duration{2 * time.Second, 10 * time.Second} {
		m.failEffect(WorktreeEffectID, true)
		failedAt := m.head.TS
		m.settle()
		if e := m.s.Effects[WorktreeEffectID]; e.Status != EffectStatusFailed {
			t.Fatalf("failure %d: re-requested at once: %+v", i+1, e)
		}
		wake, ok := NextWake(m.s)
		if !ok || !wake.Equal(failedAt.Add(wait)) {
			t.Fatalf("failure %d: wake = %v %v, want %v", i+1, wake, ok, failedAt.Add(wait))
		}
		m.now = failedAt.Add(wait - time.Millisecond)
		if ds := Decide(m.s, m.now); len(ds) != 0 {
			t.Fatalf("failure %d: Decide before the backoff = %v", i+1, ds)
		}
		m.now = failedAt.Add(wait)
		m.settle()
		if e := m.s.Effects[WorktreeEffectID]; e.Status != EffectStatusRequested || e.Spec.Try != i+2 {
			t.Fatalf("failure %d: after the backoff: %+v", i+1, e)
		}
	}
	m.failEffect(WorktreeEffectID, true)
	m.settle()
	m.wantStatus(StatusFailed)
	if _, ok := NextWake(m.s); ok {
		t.Fatal("a failed run still has a wake")
	}
}

// The same backoff applies to a stage's effects (here the commit).
func TestEffectRetryBackoffInStage(t *testing.T) {
	m := newSim(t, wfMain)
	m.prepare()
	m.start("build.1.a1")
	m.exit("build.1.a1", 0)
	m.settle()
	id := CommitEffectID("build", 1)
	m.failEffect(id, true)
	failedAt := m.head.TS
	m.settle()
	wake, ok := NextWake(m.s)
	if !ok || !wake.Equal(failedAt.Add(2*time.Second)) {
		t.Fatalf("wake = %v %v", wake, ok)
	}
	m.now = wake
	m.settle()
	if e := m.s.Effects[id]; e.Status != EffectStatusRequested || e.Spec.Try != 2 {
		t.Fatalf("commit = %+v", e)
	}
}

// wfRunOnceTimeout is a run-once command with a timeout.
const wfRunOnceTimeout = `{"version": 1, "stages": [
  {"id": "ship", "type": "command", "run": ["deploy"], "idempotent": false, "timeout": "1m"}
]}`

// A run-once attempt that is lost after a timeout cancel may have done its
// work: that is ambiguous, so a person is asked.
func TestLostRunOnceAfterTimeoutOpensAmbiguityGate(t *testing.T) {
	m := newSim(t, wfRunOnceTimeout)
	m.prepare()
	m.start("ship.1.a1")
	m.now = m.head.TS.Add(time.Minute)
	m.settle()
	if a := m.attempt("ship.1.a1"); a.CancelReason != ReasonTimeout {
		t.Fatalf("attempt = %+v", a)
	}
	m.lose("ship.1.a1")
	m.settle()
	g, ok := m.s.Gates["ship.1.a1"]
	if !ok || g.Kind != GateAmbiguous || g.Status != GateStatusOpen {
		t.Fatalf("gates = %+v, status %s", m.s.Gates, m.s.Status)
	}
}

// An idempotent attempt lost after a timeout cancel still fails the stage
// with class timeout.
func TestLostIdempotentAfterTimeoutFailsTimeout(t *testing.T) {
	m := newSim(t, wfMain) // build: idempotent, 10m
	m.prepare()
	m.start("build.1.a1")
	m.now = m.head.TS.Add(10 * time.Minute)
	m.settle()
	m.lose("build.1.a1")
	m.settle()
	m.wantStatus(StatusFailed)
	var sf StageFailed
	mustDecode(t, m.recs[len(m.recs)-2], &sf)
	if sf.Class != ClassTimeout {
		t.Fatalf("class = %q", sf.Class)
	}
}

// A signalled child reports code 128+signo with Signal set; and a signal
// means failure whatever the code says, even 0.
func TestSignalIsFailureRegardlessOfCode(t *testing.T) {
	for _, code := range []int{0, 143} {
		m := newSim(t, wfMain)
		m.prepare()
		m.start("build.1.a1")
		a := m.attempt("build.1.a1")
		m.must(m.at(onAttempt(dr(EventAttemptExited, AttemptExited{Code: code, Signal: "SIGTERM", Offset: 1}), a.Stage, a.Visit, a.N)))
		m.settle()
		m.wantStatus(StatusFailed)
		var sf StageFailed
		mustDecode(t, m.recs[len(m.recs)-2], &sf)
		if sf.Class != ClassExit || sf.Reason != "killed by signal SIGTERM" {
			t.Fatalf("code %d: stage.failed = %+v", code, sf)
		}
	}
}

// attempt.exited for an attempt that never started is illegal: a supervisor
// must report a cancelled, never-started attempt as attempt.lost.
func TestCancelledNeverStartedIsLostNotExited(t *testing.T) {
	m := newSim(t, wfMain)
	m.prepare()
	m.cancel()
	m.settle()
	a := m.attempt("build.1.a1")
	if a.Status != AttemptStatusCancelling || !a.StartedAt.IsZero() {
		t.Fatalf("attempt = %+v", a)
	}
	m.illegal(m.at(onAttempt(dr(EventAttemptExited, AttemptExited{Code: 143, Signal: "SIGTERM"}), "build", 1, 1)))
	m.lose("build.1.a1")
	m.settle()
	m.wantStatus(StatusCancelled)
}

// deepCopy shares nothing with its input, so a write into a nested slice
// shows up as a difference (Clone would hide it).
func TestDeepCopyCatchesNestedWrites(t *testing.T) {
	m := newSim(t, wfMain)
	m.prepare()
	before := deepCopy(m.s)
	if !reflect.DeepEqual(before, m.s) {
		t.Fatal("deepCopy differs from its input")
	}
	shallow := m.s.Clone()
	m.s.Workflow.Stages[0].Run[0] = "changed"
	if !reflect.DeepEqual(shallow, m.s) {
		t.Fatal("Clone was expected to share the workflow")
	}
	if reflect.DeepEqual(before, m.s) {
		t.Fatal("deepCopy shares the workflow with its input")
	}
}
