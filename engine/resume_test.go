package engine

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/runner"
)

// endAgent ends attempt id with an exit: code, signal and why its turn
// ended, with the reset time a limit gave, if any.
func (m *sim) endAgent(id string, code int, signal, turn string, resetAt *time.Time) {
	m.t.Helper()
	a := m.attempt(id)
	m.must(m.at(onAttempt(dr(EventAttemptExited, AttemptExited{Code: code, Signal: signal, Offset: 10,
		Stdout: &blob.Ref{SHA256: "out-" + id, Size: 10}, TurnEnded: turn, ResetAt: resetAt}), a.Stage, a.Visit, a.N)))
}

// bind journals the session attempt id bound.
func (m *sim) bind(id, session string) {
	m.t.Helper()
	a := m.attempt(id)
	m.must(m.at(onAttempt(dr(EventAttemptSessionBound, AttemptSessionBound{NativeSession: session}), a.Stage, a.Visit, a.N)))
}

// retry returns the retry scheduled after attempt id, failing if none is.
func (m *sim) scheduled(id string) AttemptRetryScheduled {
	m.t.Helper()
	r := m.attempt(id).Retry
	if r == nil {
		m.t.Fatalf("no retry scheduled after %s; journal %v", id, m.types(0))
	}
	return *r
}

// wantNoAttempt fails if attempt id exists.
func (m *sim) wantNoAttempt(id string) {
	m.t.Helper()
	if _, ok := m.s.Attempts[id]; ok {
		m.t.Fatalf("attempt %s exists; journal %v", id, m.types(0))
	}
}

// wantWake checks NextWake.
func (m *sim) wantWake(at time.Time) {
	m.t.Helper()
	w, ok := NextWake(m.s)
	if !ok || !w.Equal(at) {
		m.t.Fatalf("NextWake = %v %v, want %v", w, ok, at)
	}
}

// A crashed agent is resumed in its own session after 10 s: the next
// attempt carries the session it bound, the resume flag, the stage's
// prompt (for jackstay_context) and the "interrupted" text as its prompt;
// it then completes and the stage is committed.
func TestAgentResumeAfterCrash(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	m.start("spec.1.a1")
	m.bind("spec.1.a1", "sess-1")
	m.lose("spec.1.a1")
	ended := m.now
	m.settle()
	r := m.scheduled("spec.1.a1")
	want := AttemptRetryScheduled{Mode: RetryResume, At: ended.Add(10 * time.Second), Count: 1, Class: ClassLost,
		Reason: "the agent was lost: reboot"}
	if !reflect.DeepEqual(r, want) {
		t.Fatalf("scheduled\n got %+v\nwant %+v", r, want)
	}
	m.wantIntents()
	m.wantWake(ended.Add(10 * time.Second))
	m.now = ended.Add(9 * time.Second)
	m.settle()
	m.wantNoAttempt("spec.1.a2")
	m.now = ended.Add(10 * time.Second)
	m.settle()
	m.wantIntents("start_attempt spec.1.a2")
	a2 := m.attempt("spec.1.a2")
	spec := a2.Spec
	if !spec.Resume || spec.Session != "sess-1" || spec.Prompt != "d-builtin-spec" ||
		spec.ResumePrompt != ResumeDigest(ResumeInterrupted, testRun, "spec", 1) ||
		spec.Preamble != PreambleDigest(testRun, "spec", 1, "do the thing") || spec.Script != "d-spec-script" ||
		a2.ResumeOf != "spec.1.a1" {
		t.Fatalf("resume attempt %+v spec %+v", a2, spec)
	}
	if !strings.Contains(ResumeText(ResumeInterrupted, testRun, "spec", 1), "jackstay_context") {
		t.Fatal("the interrupted text does not mention jackstay_context")
	}
	m.start("spec.1.a2")
	m.bind("spec.1.a2", "sess-1")
	m.call("spec.1.a2", AttemptToolRequested{OutSeq: 1, Tool: ToolComplete, Args: args(`{"status":"done","summary":"ok"}`)})
	m.settle()
	m.exitAgent("spec.1.a2", 0, "")
	m.settle()
	m.wantIntents("effect spec.1.commit")
}

// Agent failures are resumed after 10 s, 1 min and 5 min, three times in a
// visit; the fourth fails the run, which rests with a reason naming the
// attempts, and jackstay retry starts a new visit with a fresh count.
func TestAgentResumeCap(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	ends := []func(id string){
		func(id string) { m.endAgent(id, 1, "", runner.ReasonError, nil) },
		func(id string) { m.endAgent(id, 0, "", runner.ReasonTransient, nil) },
		func(id string) { m.endAgent(id, 137, "KILL", runner.ReasonError, nil) },
		func(id string) { m.lose(id) },
	}
	classes := []string{runner.ReasonError, runner.ReasonTransient, ClassExit, ClassLost}
	backoff := []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute}
	for i, end := range ends {
		id := AttemptID("spec", 1, i+1)
		m.start(id)
		m.bind(id, "sess-1")
		end(id)
		m.settle()
		if i == 3 {
			break
		}
		r := m.scheduled(id)
		if r.Mode != RetryResume || r.Count != i+1 || r.Class != classes[i] || !r.At.Equal(m.now.Add(backoff[i])) {
			t.Fatalf("after %s: %+v", id, r)
		}
		m.now = r.At
		m.settle()
		if a := m.attempt(AttemptID("spec", 1, i+2)); !a.Spec.Resume || a.Spec.Session != "sess-1" {
			t.Fatalf("attempt %d: %+v", i+2, a.Spec)
		}
	}
	m.wantStatus(StatusFailed)
	if m.attempt("spec.1.a4").Retry != nil {
		t.Fatal("a fourth retry was scheduled")
	}
	for _, want := range []string{"spec.1", "4 times", "spec.1.a1", "spec.1.a4", "lost", "jackstay retry"} {
		if !strings.Contains(m.s.Reason, want) {
			t.Fatalf("reason %q lacks %q", m.s.Reason, want)
		}
	}
	if _, ok := NextWake(m.s); ok {
		t.Fatal("a failed run has a wake")
	}
	m.retry("")
	m.settle()
	m.wantIntents("start_attempt spec.2.a1")
	m.start("spec.2.a1")
	m.endAgent("spec.2.a1", 1, "", runner.ReasonError, nil)
	m.settle()
	if r := m.scheduled("spec.2.a1"); r.Count != 1 {
		t.Fatalf("visit 2 count %+v", r)
	}
}

// A turn that ends cleanly without jackstay_complete is nudged at once, in
// the same session, with the nudge text; the second time in the visit it
// is an agent failure, counted and backed off.
func TestAgentNudgeThenError(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	m.start("spec.1.a1")
	m.bind("spec.1.a1", "sess-1")
	m.endAgent("spec.1.a1", 0, "", runner.ReasonOK, nil)
	m.settle()
	if r := m.scheduled("spec.1.a1"); r.Mode != RetryNudge || !r.At.Equal(m.now) || r.Class != ClassNoComplete {
		t.Fatalf("nudge %+v", r)
	}
	a2 := m.attempt("spec.1.a2")
	if !a2.Spec.Resume || a2.Spec.Session != "sess-1" || a2.Spec.ResumePrompt != ResumeDigest(ResumeNudge, testRun, "spec", 1) {
		t.Fatalf("nudge attempt %+v", a2.Spec)
	}
	if txt := ResumeText(ResumeNudge, testRun, "spec", 1); !strings.Contains(txt, "jackstay_complete") || !strings.Contains(txt, "done, blocked or failed") {
		t.Fatalf("nudge text %q", txt)
	}
	m.start("spec.1.a2")
	m.endAgent("spec.1.a2", 0, "", runner.ReasonOK, nil)
	m.settle()
	r := m.scheduled("spec.1.a2")
	if r.Mode != RetryResume || r.Count != 1 || r.Class != ClassNoComplete || !r.At.Equal(m.now.Add(10*time.Second)) {
		t.Fatalf("second no-complete %+v", r)
	}
	m.now = r.At
	m.settle()
	if a3 := m.attempt("spec.1.a3"); a3.Spec.Session != "sess-1" || a3.Spec.ResumePrompt != ResumeDigest(ResumeNudge, testRun, "spec", 1) {
		t.Fatalf("a3 %+v", a3.Spec)
	}
}

// A usage limit waits until the reset time the agent gave, else 15 min
// doubling to 2 h across consecutive limits; it is not counted, so three
// agent failures are still resumed after it.
func TestAgentLimitWait(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	reset := t0.Add(3 * time.Hour)
	// The first limit gives its reset time; it still counts as the first
	// in the row, so the next waits 30 min.
	waits := []time.Duration{-1, 30 * time.Minute, time.Hour, 2 * time.Hour, 2 * time.Hour}
	n := 0
	for i, w := range waits {
		n++
		id := AttemptID("spec", 1, n)
		m.start(id)
		m.bind(id, "sess-1")
		var at *time.Time
		if w < 0 {
			at = &reset
		}
		m.endAgent(id, 1, "", runner.ReasonLimit, at)
		m.settle()
		r := m.scheduled(id)
		wantAt := m.now.Add(w)
		if w < 0 {
			wantAt = reset
		}
		if r.Mode != RetryLimit || r.Count != i+1 || !r.At.Equal(wantAt) || r.Class != runner.ReasonLimit {
			t.Fatalf("limit %d: %+v, want at %v", i+1, r, wantAt)
		}
		m.wantWake(wantAt)
		m.now = r.At
		m.settle()
		if a := m.attempt(AttemptID("spec", 1, n+1)); !a.Spec.Resume || a.Spec.ResumePrompt != ResumeDigest(ResumeInterrupted, testRun, "spec", 1) {
			t.Fatalf("after limit %d: %+v", i+1, a.Spec)
		}
	}
	// A reset time already past resumes at once.
	n++
	id := AttemptID("spec", 1, n)
	m.start(id)
	past := m.now.Add(-time.Minute)
	m.endAgent(id, 1, "", runner.ReasonLimit, &past)
	m.settle()
	m.attempt(AttemptID("spec", 1, n+1))
	// Not counted: three failures are resumed, the fourth fails the run.
	for k := range 4 {
		n++
		id := AttemptID("spec", 1, n)
		m.start(id)
		m.endAgent(id, 1, "", runner.ReasonError, nil)
		m.settle()
		if k == 3 {
			break
		}
		if r := m.scheduled(id); r.Count != k+1 {
			t.Fatalf("failure %d after the limits: %+v", k+1, r)
		}
		m.now = m.scheduled(id).At
		m.settle()
	}
	m.wantStatus(StatusFailed)
}

// A limit after a failure restarts the doubling only across consecutive
// limits.
func TestAgentLimitDoublingIsConsecutive(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	steps := []struct {
		turn string
		wait time.Duration
	}{
		{runner.ReasonLimit, 15 * time.Minute},
		{runner.ReasonLimit, 30 * time.Minute},
		{runner.ReasonError, 10 * time.Second},
		{runner.ReasonLimit, 15 * time.Minute},
	}
	for i, st := range steps {
		id := AttemptID("spec", 1, i+1)
		m.start(id)
		m.endAgent(id, 1, "", st.turn, nil)
		m.settle()
		r := m.scheduled(id)
		if !r.At.Equal(m.now.Add(st.wait)) {
			t.Fatalf("step %d: %+v, want a wait of %v", i+1, r, st.wait)
		}
		m.now = r.At
		m.settle()
	}
}

// An expired login fails the run at once, naming the runner; nothing is
// retried.
func TestAgentAuthFailsRun(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	m.start("spec.1.a1")
	m.endAgent("spec.1.a1", 1, "", runner.ReasonAuth, nil)
	m.settle()
	m.wantStatus(StatusFailed)
	if !strings.HasPrefix(m.s.Reason, "log in to fake, then jackstay retry") {
		t.Fatalf("reason %q", m.s.Reason)
	}
	if m.attempt("spec.1.a1").Retry != nil {
		t.Fatal("a retry was scheduled")
	}
	if _, ok := NextWake(m.s); ok {
		t.Fatal("a wake after an auth failure")
	}
}

// A budget turn end fails the stage with class budget, and the run rests
// even when the stage has on_fail.
func TestAgentBudgetFailsStage(t *testing.T) {
	const wf = `{"version": 1,
  "agents": {"bot": {"runner": "fake", "scripts": "fake"}},
  "stages": [
    {"id": "plan", "type": "command", "run": ["plan"]},
    {"id": "implement", "type": "agent", "agent": "bot", "access": "write", "prompt": "builtin:implement", "on_fail": "plan"}
]}`
	m := newAgentSim(t, wf, map[string]string{"builtin:implement": "d", "fake/implement.json": "s"}, map[string]string{"bot": "fake"})
	m.prepare()
	m.runAttempt("plan.1.a1", 0)
	m.start("implement.1.a1")
	m.endAgent("implement.1.a1", 1, "", runner.ReasonBudget, nil)
	m.settle()
	var failed StageFailed
	for _, r := range m.recs {
		if r.Type == EventStageFailed {
			mustDecode(t, r, &failed)
		}
	}
	if failed.Class != ClassBudget {
		t.Fatalf("stage.failed %+v; journal %v", failed, m.types(0))
	}
	m.wantStatus(StatusFailed)
	if m.s.Visits["plan"] != 1 {
		t.Fatalf("looped on a budget failure: visits %v", m.s.Visits)
	}
}

// resume_unavailable starts a fresh session: no --resume, the preamble and
// stage prompt again, a new session ID; it counts toward the three.
func TestAgentResumeUnavailableFreshStart(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	m.start("spec.1.a1")
	m.bind("spec.1.a1", "sess-1")
	m.endAgent("spec.1.a1", 1, "", runner.ReasonResumeUnavailable, nil)
	m.settle()
	r := m.scheduled("spec.1.a1")
	if r.Mode != RetryResume || !r.Fresh || r.Count != 1 || r.Class != runner.ReasonResumeUnavailable {
		t.Fatalf("scheduled %+v", r)
	}
	m.now = r.At
	m.settle()
	spec := m.attempt("spec.1.a2").Spec
	if spec.Resume || spec.ResumePrompt != "" || spec.Session == "sess-1" || spec.Session == "" ||
		spec.Session != FreshSessionID(testRun, "spec", 1, 2) || spec.Session == SessionID(testRun, "spec", 1) ||
		spec.Preamble != PreambleDigest(testRun, "spec", 1, "do the thing") || spec.Prompt != "d-builtin-spec" {
		t.Fatalf("fresh spec %+v", spec)
	}
	if FreshSessionID(testRun, "spec", 1, 1) != SessionID(testRun, "spec", 1) {
		t.Fatal("the first attempt's session changed")
	}
}

// An attempt that can never start fails the run at once, with its reason.
func TestAgentNeverStartedFailsRun(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	m.must(m.at(onAttempt(dr(EventAttemptLost, AttemptLost{Reason: "the agent cannot be started: runner \"x\" is not supported", CannotStart: true}), "spec", 1, 1)))
	m.settle()
	m.wantStatus(StatusFailed)
	if !strings.Contains(m.s.Reason, `runner "x" is not supported`) || !strings.Contains(m.s.Reason, "spec.1.a1") {
		t.Fatalf("reason %q", m.s.Reason)
	}
	if m.attempt("spec.1.a1").Retry != nil {
		t.Fatal("retried")
	}
}

// A timed-out agent whose shim is then lost is class timeout, and resumed.
func TestAgentTimeoutThenLost(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	m.start("spec.1.a1")
	m.bind("spec.1.a1", "sess-1")
	m.now = m.now.Add(11 * time.Minute)
	m.settle()
	if a := m.attempt("spec.1.a1"); a.CancelReason != ReasonTimeout {
		t.Fatalf("attempt %+v", a)
	}
	m.lose("spec.1.a1")
	m.settle()
	r := m.scheduled("spec.1.a1")
	if r.Class != ClassTimeout || r.Mode != RetryResume || r.Fresh || !strings.Contains(r.Reason, "timed out after 10m") {
		t.Fatalf("scheduled %+v", r)
	}
}

// A runner that cannot resume, or an attempt that never bound a session,
// gets a fresh start instead, counted the same way.
func TestAgentFreshWhenNoResume(t *testing.T) {
	t.Run("no resume capability", func(t *testing.T) {
		const wf = `{"version": 1, "agents": {"bot": {"runner": "fake", "scripts": "fake"}}, "stages": [
  {"id": "spec", "type": "agent", "agent": "bot", "access": "read", "prompt": "builtin:spec"}]}`
		m := newAgentSim(t, wf, map[string]string{"builtin:spec": "d"}, map[string]string{"bot": "plain"})
		m.prepare()
		m.start("spec.1.a1")
		m.bind("spec.1.a1", "sess-1")
		m.lose("spec.1.a1")
		m.settle()
		r := m.scheduled("spec.1.a1")
		if !r.Fresh || r.Count != 1 {
			t.Fatalf("scheduled %+v", r)
		}
		m.now = r.At
		m.settle()
		if spec := m.attempt("spec.1.a2").Spec; spec.Resume || spec.Session != "" || spec.ResumePrompt != "" {
			t.Fatalf("spec %+v", spec)
		}
	})
	t.Run("no session bound", func(t *testing.T) {
		m := agentSim(t)
		m.prepare()
		m.start("spec.1.a1")
		m.lose("spec.1.a1")
		m.settle()
		r := m.scheduled("spec.1.a1")
		if !r.Fresh {
			t.Fatalf("scheduled %+v", r)
		}
		m.now = r.At
		m.settle()
		if spec := m.attempt("spec.1.a2").Spec; spec.Resume || spec.Session != FreshSessionID(testRun, "spec", 1, 2) {
			t.Fatalf("spec %+v", spec)
		}
	})
	t.Run("a resume lost before it bound", func(t *testing.T) {
		m := agentSim(t)
		m.prepare()
		m.start("spec.1.a1")
		m.bind("spec.1.a1", "sess-1")
		m.lose("spec.1.a1")
		m.settle()
		m.now = m.scheduled("spec.1.a1").At
		m.settle()
		m.start("spec.1.a2")
		m.lose("spec.1.a2")
		m.settle()
		r := m.scheduled("spec.1.a2")
		m.now = r.At
		m.settle()
		if spec := m.attempt("spec.1.a3").Spec; r.Fresh || !spec.Resume || spec.Session != "sess-1" {
			t.Fatalf("scheduled %+v spec %+v", r, spec)
		}
	})
}

// What an accepted completion decides is unchanged by the resume policy.
func TestAgentCompletedOutcomesUnchanged(t *testing.T) {
	for name, c := range map[string]struct {
		status string
		end    func(m *sim, id string)
		class  string
	}{
		"done, exit 3": {"done", func(m *sim, id string) { m.endAgent(id, 3, "", runner.ReasonError, nil) }, ClassExit},
		"done, lost":   {"done", func(m *sim, id string) { m.lose(id) }, ClassLost},
		"failed":       {"failed", func(m *sim, id string) { m.endAgent(id, 0, "", runner.ReasonOK, nil) }, ClassAgentFailed},
		"blocked":      {"blocked", func(m *sim, id string) { m.endAgent(id, 0, "", runner.ReasonOK, nil) }, ClassAgentBlocked},
		"done, limit":  {"done", func(m *sim, id string) { m.endAgent(id, 1, "", runner.ReasonLimit, nil) }, ClassExit},
	} {
		t.Run(name, func(t *testing.T) {
			m := agentSim(t)
			m.prepare()
			m.start("spec.1.a1")
			m.call("spec.1.a1", AttemptToolRequested{OutSeq: 1, Tool: ToolComplete, Args: args(`{"status":"` + c.status + `","summary":"s"}`)})
			m.settle()
			c.end(m, "spec.1.a1")
			m.settle()
			if m.attempt("spec.1.a1").Retry != nil {
				t.Fatal("retried")
			}
			var failed StageFailed
			for _, r := range m.recs {
				if r.Type == EventStageFailed {
					mustDecode(t, r, &failed)
				}
			}
			if failed.Class != c.class {
				t.Fatalf("class %q, want %q", failed.Class, c.class)
			}
		})
	}
}

// DecideWith's policy sets the waits; the journaled time is what a
// restart (NextWake) goes by.
func TestAgentRetryPolicyOverride(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	m.start("spec.1.a1")
	m.lose("spec.1.a1")
	p := RetryPolicy{Backoff: []time.Duration{time.Millisecond}, LimitWait: time.Second, LimitMax: 2 * time.Second}
	ds := DecideWith(m.s, m.now, p)
	if len(ds) != 1 || ds[0].Type != EventAttemptRetryScheduled {
		t.Fatalf("drafts %v", ds)
	}
	m.must(ds[0])
	m.wantWake(m.now.Add(time.Millisecond))
}

// The illegal steps of a scheduled retry.
func TestRetryScheduledIllegal(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	at := m.now.Add(time.Minute)
	sched := func(n int) any {
		return AttemptRetryScheduled{Mode: RetryResume, At: at, Count: 1, Class: ClassLost, Reason: "r"}
	}
	// Live attempt.
	m.illegal(m.at(onAttempt(dr(EventAttemptRetryScheduled, sched(1)), "spec", 1, 1)))
	m.start("spec.1.a1")
	m.illegal(m.at(onAttempt(dr(EventAttemptRetryScheduled, sched(1)), "spec", 1, 1)))
	m.lose("spec.1.a1")
	for _, bad := range []AttemptRetryScheduled{
		{Mode: "again", At: at, Count: 1},
		{Mode: RetryResume, Count: 1},
		{Mode: RetryResume, At: at},
	} {
		m.illegal(m.at(onAttempt(dr(EventAttemptRetryScheduled, bad), "spec", 1, 1)))
	}
	m.must(m.at(onAttempt(dr(EventAttemptRetryScheduled, sched(1)), "spec", 1, 1)))
	m.illegal(m.at(onAttempt(dr(EventAttemptRetryScheduled, sched(1)), "spec", 1, 1)))
	// A resume needs its session and its prompt.
	spec := m.attempt("spec.1.a1").Spec
	spec.Resume, spec.Session = true, ""
	m.illegal(m.at(onAttempt(dr(EventAttemptRequested, AttemptRequested{Spec: spec, ResumeOf: "spec.1.a1"}), "spec", 1, 2)))
	spec.Session = "s"
	m.illegal(m.at(onAttempt(dr(EventAttemptRequested, AttemptRequested{Spec: spec, ResumeOf: "spec.1.a1"}), "spec", 1, 2)))
	spec.ResumePrompt = "d"
	m.must(m.at(onAttempt(dr(EventAttemptRequested, AttemptRequested{Spec: spec, ResumeOf: "spec.1.a1"}), "spec", 1, 2)))
	// Only the latest attempt of the visit is retried.
	m.start("spec.1.a2")
	m.lose("spec.1.a2")
	c := startedChain(t, wfAgent)
	c.must(onAttempt(dr(EventAttemptRequested, AttemptRequested{Spec: AttemptSpec{Kind: AttemptKindAgent, Runner: "fake", Prompt: "p", Preamble: "q"}}), "spec", 1, 1))
	c.must(onAttempt(dr(EventAttemptLost, AttemptLost{Reason: "x"}), "spec", 1, 1))
	c.must(onAttempt(dr(EventAttemptRequested, AttemptRequested{Spec: AttemptSpec{Kind: AttemptKindAgent, Runner: "fake", Prompt: "p", Preamble: "q"}}), "spec", 1, 2))
	c.must(onAttempt(dr(EventAttemptLost, AttemptLost{Reason: "x"}), "spec", 1, 2))
	c.illegal(onAttempt(dr(EventAttemptRetryScheduled, sched(1)), "spec", 1, 1))
	c.must(onAttempt(dr(EventAttemptRetryScheduled, sched(1)), "spec", 1, 2))
	if !slices.Contains(c.types(0), EventAttemptRetryScheduled) {
		t.Fatal("not journaled")
	}
}
