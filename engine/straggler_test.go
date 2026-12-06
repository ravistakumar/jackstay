package engine

import (
	"strings"
	"testing"
	"time"
)

// wfStraggle is a command stage with a timeout whose failure would loop
// back to an earlier stage.
const wfStraggle = `{"version": 1, "stages": [
  {"id": "prep", "type": "command", "run": ["true"]},
  {"id": "build", "type": "command", "run": ["make"], "timeout": "10m", "on_fail": "prep"}
]}`

// held journals that attempt id's child exited but a process it started
// still holds child.lock.
func (m *sim) held(id string) {
	m.t.Helper()
	a := m.attempt(id)
	m.must(m.at(onAttempt(dr(EventAttemptHeld, AttemptHeld{Code: 0, ChildLock: "/data/attempts/" + id + "/child.lock"}),
		a.Stage, a.Visit, a.N)))
}

// stragglingSim is a run whose build.1.a1 exited while a straggler holds
// its child.lock, settled at its stage timeout.
func stragglingSim(t *testing.T) *sim {
	m := newSim(t, wfStraggle)
	m.prepare()
	m.runAttempt("prep.1.a1", 0)
	m.start("build.1.a1")
	deadline := m.head.TS.Add(10 * time.Minute)
	m.held("build.1.a1")
	m.settle()
	if len(m.s.OpenGates()) != 0 {
		t.Fatalf("a gate opened before the timeout: %v", m.s.OpenGates())
	}
	if w, ok := NextWake(m.s); !ok || !w.Equal(deadline) {
		t.Fatalf("wake %v %v, want the timeout %v", w, ok, deadline)
	}
	m.now = deadline
	m.settle()
	return m
}

// Past the stage timeout, an attempt held by a straggler opens one gate
// that names the lock and the lsof command; a restart (the same state)
// opens no second one.
func TestStragglerOpensGate(t *testing.T) {
	m := stragglingSim(t)
	g, ok := m.s.Gates["build.1.a1.straggler"]
	if !ok || g.Status != GateStatusOpen || g.Kind != GateStraggler {
		t.Fatalf("gates %+v", m.s.Gates)
	}
	if g.Attempt != 1 || g.Stage != "build" || !slicesEqual(g.Options, []string{ChoiceRecheck, ChoiceFail}) {
		t.Fatalf("gate %+v", g)
	}
	for _, want := range []string{"build.1.a1", "/data/attempts/build.1.a1/child.lock", "lsof /data/attempts/build.1.a1/child.lock"} {
		if !strings.Contains(g.Prompt, want) {
			t.Fatalf("prompt lacks %q: %s", want, g.Prompt)
		}
	}
	if ds := Decide(m.s, m.now.Add(time.Hour)); len(ds) != 0 {
		t.Fatalf("Decide with the gate open = %v", ds)
	}
}

// recheck with the lock still held: once the recheck wait has passed, the
// gate opens again; once the straggler is gone (the exit is reported) an
// open straggler gate is superseded and the stage goes on.
func TestStragglerRecheck(t *testing.T) {
	m := stragglingSim(t)
	m.decideGate("build.1.a1.straggler", ChoiceRecheck, "")
	decided := m.now
	m.settle()
	if len(m.s.OpenGates()) != 0 {
		t.Fatalf("a gate reopened at once: %v", m.s.OpenGates())
	}
	if w, ok := NextWake(m.s); !ok || !w.Equal(decided.Add(StragglerRecheck)) {
		t.Fatalf("wake %v %v", w, ok)
	}
	m.now = decided.Add(StragglerRecheck)
	m.settle()
	if g, ok := m.s.Gates["build.1.a1.straggler.2"]; !ok || g.Status != GateStatusOpen {
		t.Fatalf("no second gate: %+v", m.s.Gates)
	}
	m.exit("build.1.a1", 0)
	m.settle()
	if g := m.s.Gates["build.1.a1.straggler.2"]; g.Status != GateStatusSuperseded {
		t.Fatalf("gate after the exit: %+v", g)
	}
	if len(m.s.OpenGates()) != 0 {
		t.Fatalf("open gates %v", m.s.OpenGates())
	}
}

// fail ends the attempt as lost, fails the stage with class straggler and
// then the run, without following on_fail (which would run beside the
// straggler).
func TestStragglerFail(t *testing.T) {
	m := stragglingSim(t)
	m.decideGate("build.1.a1.straggler", ChoiceFail, "")
	m.settle()
	m.wantStatus(StatusFailed)
	if a := m.attempt("build.1.a1"); a.Status != AttemptStatusLost || !strings.Contains(a.LostReason, "child.lock") {
		t.Fatalf("attempt %+v", a)
	}
	if m.s.FailClass != ClassStraggler || m.s.Visits["prep"] != 1 {
		t.Fatalf("class %q, prep visits %d", m.s.FailClass, m.s.Visits["prep"])
	}
	if !strings.Contains(m.s.Reason, "straggler") {
		t.Fatalf("reason %q", m.s.Reason)
	}
}

// attempt.held is legal once, on a started live attempt.
func TestStragglerHeldIllegal(t *testing.T) {
	m := newSim(t, wfStraggle)
	m.prepare()
	held := onAttempt(dr(EventAttemptHeld, AttemptHeld{ChildLock: "/x"}), "prep", 1, 1)
	m.illegal(m.at(held)) // requested, not started
	m.start("prep.1.a1")
	m.must(m.at(held))
	m.illegal(m.at(held)) // twice
	m.exit("prep.1.a1", 0)
	m.illegal(m.at(onAttempt(dr(EventAttemptHeld, AttemptHeld{ChildLock: "/x"}), "prep", 1, 1))) // ended
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// A cancel that a straggler holds up: the attempt, asked to stop, exits
// but a process it started still holds child.lock. The straggler gate
// opens at once (the stage timeout no longer matters: the run is ending),
// recheck opens it again after the wait, and fail ends the attempt as
// lost, so the run is cancelled.
func TestStragglerWhileCancelling(t *testing.T) {
	m := newSim(t, wfStraggle)
	m.prepare()
	m.runAttempt("prep.1.a1", 0)
	m.start("build.1.a1")
	m.cancel()
	m.settle()
	if a := m.attempt("build.1.a1"); a.Status != AttemptStatusCancelling {
		t.Fatalf("attempt %s, want cancelling", a.Status)
	}
	m.held("build.1.a1")
	m.settle()
	m.wantStatus(StatusCancelling)
	g, ok := m.s.Gates["build.1.a1.straggler"]
	if !ok || g.Status != GateStatusOpen || g.Kind != GateStraggler {
		t.Fatalf("gates %+v", m.s.Gates)
	}
	if !strings.Contains(g.Prompt, "cancel") {
		t.Errorf("the prompt does not say the cancel waits: %s", g.Prompt)
	}
	m.decideGate("build.1.a1.straggler", ChoiceRecheck, "")
	decided := m.now
	m.settle()
	if w, ok := NextWake(m.s); !ok || !w.Equal(decided.Add(StragglerRecheck)) {
		t.Fatalf("wake %v %v, want the recheck", w, ok)
	}
	m.now = decided.Add(StragglerRecheck)
	m.settle()
	if g := m.s.Gates["build.1.a1.straggler.2"]; g.Status != GateStatusOpen {
		t.Fatalf("no second gate: %+v", m.s.Gates)
	}
	m.decideGate("build.1.a1.straggler.2", ChoiceFail, "")
	m.settle()
	m.wantStatus(StatusCancelled)
	if a := m.attempt("build.1.a1"); a.Status != AttemptStatusLost || !strings.Contains(a.LostReason, "child.lock") {
		t.Fatalf("attempt %+v", a)
	}
}

// A straggler gate opened while the run ran stays open through a cancel,
// and is decided then; other gates are superseded as before. While
// cancelling only straggler gates may open or be decided.
func TestStragglerGateSurvivesCancel(t *testing.T) {
	m := stragglingSim(t)
	m.cancel()
	m.settle()
	if g := m.s.Gates["build.1.a1.straggler"]; g.Status != GateStatusOpen {
		t.Fatalf("the straggler gate after the cancel: %+v", g)
	}
	m.illegal(m.at(onAttempt(dr(EventGateOpened, GateOpened{Gate: "other", Kind: GateApproval, Options: []string{ChoiceApprove}}), "build", 1, 0)))
	m.decideGate("build.1.a1.straggler", ChoiceFail, "")
	m.settle()
	m.wantStatus(StatusCancelled)
}

// A dead shim's held attempt (no exit.json) opens the same gate past the
// timeout; its prompt says the exit is unknown.
func TestStragglerDeadShim(t *testing.T) {
	m := newSim(t, wfStraggle)
	m.prepare()
	m.runAttempt("prep.1.a1", 0)
	m.start("build.1.a1")
	a := m.attempt("build.1.a1")
	m.must(m.at(onAttempt(dr(EventAttemptHeld, AttemptHeld{ShimDied: true, ChildLock: "/data/l"}), a.Stage, a.Visit, a.N)))
	m.now = m.head.TS.Add(10 * time.Minute)
	m.settle()
	g, ok := m.s.Gates["build.1.a1.straggler"]
	if !ok || !strings.Contains(g.Prompt, "shim died") || strings.Contains(g.Prompt, "code 0") {
		t.Fatalf("gate %+v", g)
	}
}
