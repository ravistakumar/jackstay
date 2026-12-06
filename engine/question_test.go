package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/runner"
	"github.com/ravistakumar/jackstay/workflow"
)

// ask journals jackstay_ask_human call seq of attempt id and settles.
func (m *sim) ask(id string, seq uint64, argsJSON string) {
	m.t.Helper()
	m.call(id, AttemptToolRequested{OutSeq: seq, Tool: ToolAskHuman, Args: args(argsJSON)})
	m.settle()
}

// answer decides question gate gate with text, as jackstay answer does.
func (m *sim) answer(gate, text string) {
	m.t.Helper()
	m.decideGate(gate, text, "")
}

// writeAndComplete writes the spec artifact and completes status, as calls
// seq and seq+1 of attempt id.
func (m *sim) writeAndComplete(id string, seq uint64, status string) {
	m.t.Helper()
	m.call(id, AttemptToolRequested{OutSeq: seq, Tool: ToolArtifactWrite, Args: args(`{"name":"spec"}`), ContentBlob: &specRef})
	m.call(id, AttemptToolRequested{OutSeq: seq + 1, Tool: ToolComplete, Args: args(`{"status":"` + status + `","summary":"s"}`)})
	m.settle()
}

func digestOf(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// jackstay_ask_human opens a question gate carrying the question, its
// options, the asking attempt and the call; its subject digest binds the
// answer to the question. Decided while the call waits, the answer goes
// to the call, and later attempts of the visit see it in their context.
func TestQuestionAnsweredWhileWaiting(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	m.start("spec.1.a1")
	m.bind("spec.1.a1", "sess-1")
	m.ask("spec.1.a1", 1, `{"question":"A or B?","options":["A","B"],"wait_seconds":600}`)
	g, ok := m.s.Gates["spec.1.q1"]
	if !ok || g.Kind != GateQuestion || g.Prompt != "A or B?" || !slices.Equal(g.Options, []string{"A", "B"}) ||
		g.Attempt != 1 || g.OutSeq != 1 || g.Status != GateStatusOpen ||
		g.Subject.Digest != QuestionDigest(testRun, "spec.1.q1", "A or B?", []string{"A", "B"}) {
		t.Fatalf("gate %+v", g)
	}
	if p := m.s.PendingTools("spec.1.a1"); len(p) != 1 {
		t.Fatalf("pending %+v", p)
	}
	// Not one of the options.
	if err := CheckGateDecision(m.s, "spec.1.q1", "C", g.Subject.Digest); err == nil {
		t.Fatal("an answer outside the options was accepted")
	}
	if err := CheckGateDecision(m.s, "spec.1.q1", "A", "stale"); err == nil {
		t.Fatal("a stale subject was accepted")
	}
	m.answer("spec.1.q1", "B")
	m.settle()
	if got := m.answers("spec.1.a1")[1]; got != `{"ok":true,"result":{"answer":"B"}}` {
		t.Fatalf("answer %s", got)
	}
	c := agentContext(m.s, "spec", 1)
	if len(c.Answers) != 1 || c.Answers[0] != (QuestionAnswer{QuestionID: "q-spec.1.a1-1", Gate: "spec.1.q1", Question: "A or B?", Answer: "B"}) {
		t.Fatalf("context answers %+v", c.Answers)
	}
	// The call was answered in the turn, so the clean end that follows
	// completes as usual.
	m.writeAndComplete("spec.1.a1", 2, "done")
	m.exitAgent("spec.1.a1", 0, "")
	m.settle()
	m.wantIntents("effect spec.1.commit")
}

// A question without options takes any non-blank answer of at most
// MaxAnswerBytes; a second question of the visit is q2.
func TestQuestionFreeText(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	m.start("spec.1.a1")
	m.ask("spec.1.a1", 1, `{"question":"Which name?"}`)
	g := m.s.Gates["spec.1.q1"]
	for _, bad := range []string{"", "   ", strings.Repeat("x", MaxAnswerBytes+1), "\xff"} {
		if err := CheckGateDecision(m.s, "spec.1.q1", bad, g.Subject.Digest); err == nil {
			t.Fatalf("answer %.20q accepted", bad)
		}
	}
	m.answer("spec.1.q1", "call it jackstay")
	m.settle()
	m.ask("spec.1.a1", 2, `{"question":"And the flag?"}`)
	if g := m.s.Gates["spec.1.q2"]; g.OutSeq != 2 || g.Prompt != "And the flag?" {
		t.Fatalf("q2 %+v", g)
	}
	// A blank question is refused without a gate.
	m.ask("spec.1.a1", 3, `{"question":"  "}`)
	if got := m.answers("spec.1.a1")[3]; !strings.Contains(got, `"ok":false`) {
		t.Fatalf("blank question answered %s", got)
	}
	if _, ok := m.s.Gates["spec.1.q3"]; ok {
		t.Fatal("a blank question opened a gate")
	}
}

// A turn that ends cleanly with its question open parks the attempt: no
// nudge, nothing counted, no wake. The answer resumes the same session
// with a prompt that carries the question and the answer, not counted.
func TestQuestionParkedThenResumed(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	m.start("spec.1.a1")
	m.bind("spec.1.a1", "sess-1")
	m.ask("spec.1.a1", 1, `{"question":"A or B?","options":["A","B"],"wait_seconds":0}`)
	m.exitAgent("spec.1.a1", 0, "")
	m.settle()
	a1 := m.attempt("spec.1.a1")
	if a1.Gate != "spec.1.q1" || a1.Retry != nil {
		t.Fatalf("a1 %+v", a1)
	}
	if n := strings.Count(strings.Join(m.types(0), " "), EventAttemptParked); n != 1 {
		t.Fatalf("%d attempt.parked", n)
	}
	m.wantIntents()
	if w, ok := NextWake(m.s); ok {
		t.Fatalf("a parked visit wakes at %v", w)
	}
	m.now = m.now.Add(time.Hour)
	m.settle()
	m.wantNoAttempt("spec.1.a2")
	m.answer("spec.1.q1", "A")
	m.settle()
	r := m.scheduled("spec.1.a1")
	if r.Mode != RetryAnswer || r.Gate != "spec.1.q1" || r.Fresh {
		t.Fatalf("scheduled %+v", r)
	}
	a2 := m.attempt("spec.1.a2")
	text := resumeText(m.s, m.attempt("spec.1.a1"))
	if !a2.Spec.Resume || a2.Spec.Session != "sess-1" || a2.ResumeOf != "spec.1.a1" || a2.Spec.ResumePrompt != digestOf(text) {
		t.Fatalf("a2 %+v", a2)
	}
	for _, want := range []string{"A or B?", "Answer: A", "jackstay_complete"} {
		if !strings.Contains(text, want) {
			t.Fatalf("resume text lacks %q:\n%s", want, text)
		}
	}
	if countedResumes(m.s, a2) != 0 {
		t.Fatal("the answer resume was counted")
	}
	if in := Outbox(m.s); len(in) != 1 || len(in[0].Attempt.Context.Answers) != 1 {
		t.Fatalf("a2's context %+v", in)
	}
	m.start("spec.1.a2")
	m.writeAndComplete("spec.1.a2", 1, "done")
	m.exitAgent("spec.1.a2", 0, "")
	m.settle()
	m.wantIntents("effect spec.1.commit")
}

// An answer given after the tool server stopped waiting, while the turn
// still runs, is delivered to the call; a turn that then ends without
// jackstay_complete resumes with the answer rather than a nudge, once.
func TestQuestionAnsweredLateResumesWithAnswer(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	m.start("spec.1.a1")
	m.bind("spec.1.a1", "sess-1")
	m.ask("spec.1.a1", 1, `{"question":"A or B?","options":["A","B"],"wait_seconds":0}`)
	m.answer("spec.1.q1", "B")
	m.settle()
	if got := m.answers("spec.1.a1")[1]; got != `{"ok":true,"result":{"answer":"B"}}` {
		t.Fatalf("answer %s", got)
	}
	m.exitAgent("spec.1.a1", 0, "")
	m.settle()
	if r := m.scheduled("spec.1.a1"); r.Mode != RetryAnswer || r.Gate != "spec.1.q1" {
		t.Fatalf("scheduled %+v", r)
	}
	// The second clean end is a nudge: the answer was given once.
	m.start("spec.1.a2")
	m.exitAgent("spec.1.a2", 0, "")
	m.settle()
	if r := m.scheduled("spec.1.a2"); r.Mode != RetryNudge {
		t.Fatalf("scheduled %+v", r)
	}
}

// A failure with a question open follows the failure policy (counted),
// but the resume waits for the answer, past its backoff.
func TestQuestionOpenFailureWaitsForAnswer(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	m.start("spec.1.a1")
	m.bind("spec.1.a1", "sess-1")
	m.ask("spec.1.a1", 1, `{"question":"A or B?","wait_seconds":0}`)
	m.lose("spec.1.a1")
	m.settle()
	r := m.scheduled("spec.1.a1")
	if r.Mode != RetryResume || r.Count != 1 || r.Class != ClassLost {
		t.Fatalf("scheduled %+v", r)
	}
	if _, ok := NextWake(m.s); ok {
		t.Fatal("a wake while the question is open")
	}
	m.now = r.At.Add(time.Minute)
	m.settle()
	m.wantNoAttempt("spec.1.a2")
	m.answer("spec.1.q1", "A")
	m.settle()
	a2 := m.attempt("spec.1.a2")
	if a2.Spec.ResumePrompt != ResumeDigest(ResumeInterrupted, testRun, "spec", 1) {
		t.Fatalf("a2 %+v", a2.Spec)
	}
	if c := Outbox(m.s)[0].Attempt.Context; len(c.Answers) != 1 || c.Answers[0].Answer != "A" {
		t.Fatalf("a2's context %+v", c)
	}
}

// jackstay_complete blocked opens a question gate "blocked: <summary>";
// whatever the exit, the attempt waits on it, and the answer resumes the
// session, not counted.
func TestBlockedCompletionAsks(t *testing.T) {
	for name, end := range map[string]func(m *sim, id string){
		"clean":  func(m *sim, id string) { m.exitAgent(id, 0, "") },
		"exit 1": func(m *sim, id string) { m.exitAgent(id, 1, "") },
		"lost":   func(m *sim, id string) { m.lose(id) },
	} {
		t.Run(name, func(t *testing.T) {
			m := agentSim(t)
			m.prepare()
			m.start("spec.1.a1")
			m.bind("spec.1.a1", "sess-1")
			m.call("spec.1.a1", AttemptToolRequested{OutSeq: 1, Tool: ToolComplete, Args: args(`{"status":"blocked","summary":"need the API key name"}`)})
			m.settle()
			g := m.s.Gates["spec.1.q1"]
			if g.Prompt != "blocked: need the API key name" || g.Status != GateStatusOpen || g.OutSeq != 1 || len(g.Options) != 0 {
				t.Fatalf("gate %+v", g)
			}
			if got := m.answers("spec.1.a1")[1]; got != `{"ok":true,"result":{"accepted":true}}` {
				t.Fatalf("answer %s", got)
			}
			end(m, "spec.1.a1")
			m.settle()
			if a := m.attempt("spec.1.a1"); a.Gate != "spec.1.q1" || a.Retry != nil {
				t.Fatalf("a1 %+v", a)
			}
			if slices.Contains(m.types(0), EventStageFailed) {
				t.Fatal("blocked failed the stage")
			}
			m.answer("spec.1.q1", "use JACKSTAY_KEY")
			m.settle()
			r := m.scheduled("spec.1.a1")
			if r.Mode != RetryAnswer || r.Gate != "spec.1.q1" {
				t.Fatalf("scheduled %+v", r)
			}
			text := resumeText(m.s, m.attempt("spec.1.a1"))
			if !strings.Contains(text, "use JACKSTAY_KEY") || m.attempt("spec.1.a2").Spec.ResumePrompt != digestOf(text) {
				t.Fatalf("resume %q", text)
			}
			m.start("spec.1.a2")
			m.writeAndComplete("spec.1.a2", 1, "done")
			m.exitAgent("spec.1.a2", 0, "")
			m.settle()
			m.wantIntents("effect spec.1.commit")
		})
	}
}

// Cancelling the run supersedes an open question (the agent is stopped);
// so does the end of the visit, when the agent completed without waiting
// for its answer.
func TestQuestionSuperseded(t *testing.T) {
	t.Run("cancel", func(t *testing.T) {
		m := agentSim(t)
		m.prepare()
		m.start("spec.1.a1")
		m.ask("spec.1.a1", 1, `{"question":"A or B?","wait_seconds":600}`)
		m.cancel()
		m.settle()
		if g := m.s.Gates["spec.1.q1"]; g.Status != GateStatusSuperseded {
			t.Fatalf("gate %+v", g)
		}
	})
	t.Run("visit ends", func(t *testing.T) {
		m := agentSim(t)
		m.prepare()
		m.start("spec.1.a1")
		m.ask("spec.1.a1", 1, `{"question":"A or B?","wait_seconds":0}`)
		m.writeAndComplete("spec.1.a1", 2, "done")
		m.exitAgent("spec.1.a1", 0, "")
		m.settle()
		if g := m.s.Gates["spec.1.q1"]; g.Status != GateStatusSuperseded {
			t.Fatalf("gate %+v; journal %v", g, m.types(0))
		}
		m.wantIntents("effect spec.1.commit")
	})
}

// wfBudget: an agent stage with a budget of $2 and an on_fail loop.
const wfBudget = `{"version": 1,
  "agents": {"bot": {"runner": "fake", "scripts": "fake"}},
  "stages": [
    {"id": "plan", "type": "command", "run": ["plan"]},
    {"id": "implement", "type": "agent", "agent": "bot", "access": "write", "prompt": "builtin:implement",
     "budget_usd": 2, "on_fail": "plan"}
]}`

func budgetSim(t *testing.T) *sim {
	m := newAgentSim(t, wfBudget, map[string]string{"builtin:implement": "d", "fake/implement.json": "s"}, map[string]string{"bot": "fake"})
	m.prepare()
	m.runAttempt("plan.1.a1", 0)
	m.start("implement.1.a1")
	m.bind("implement.1.a1", "sess-1")
	m.endAgent("implement.1.a1", 1, "", runner.ReasonBudget, nil)
	m.settle()
	return m
}

// A turn that ends on its budget opens a budget gate (extend or stop) and
// parks on it; extend journals twice the budget and resumes the session
// with it, not counted.
func TestBudgetGateExtend(t *testing.T) {
	m := budgetSim(t)
	g := m.s.Gates["implement.1.a1.budget"]
	if g.Kind != GateBudget || !slices.Equal(g.Options, []string{ChoiceExtend, ChoiceStop}) || g.Status != GateStatusOpen ||
		!strings.Contains(g.Prompt, "$2:") || !strings.Contains(g.Prompt, "$4 ") {
		t.Fatalf("gate %+v", g)
	}
	if a := m.attempt("implement.1.a1"); a.Gate != g.ID {
		t.Fatalf("a1 %+v", a)
	}
	m.decideGate(g.ID, ChoiceExtend, "")
	m.settle()
	var ext BudgetExtended
	for _, r := range m.recs {
		if r.Type == EventBudgetExtended {
			mustDecode(t, r, &ext)
		}
	}
	if ext != (BudgetExtended{Limit: 400, Gate: g.ID}) {
		t.Fatalf("budget.extended %+v", ext)
	}
	if r := m.scheduled("implement.1.a1"); r.Mode != RetryBudget || r.Gate != g.ID {
		t.Fatalf("scheduled %+v", r)
	}
	a2 := m.attempt("implement.1.a2")
	if !a2.Spec.Resume || a2.Spec.Session != "sess-1" || a2.Spec.Policy.BudgetUSD != 400 ||
		a2.Spec.ResumePrompt != digestOf(resumeText(m.s, m.attempt("implement.1.a1"))) {
		t.Fatalf("a2 %+v", a2.Spec)
	}
	if !strings.Contains(resumeText(m.s, m.attempt("implement.1.a1")), "$4.") {
		t.Fatal("the resume text does not name the new budget")
	}
	// A second budget end in the visit doubles again.
	m.start("implement.1.a2")
	m.endAgent("implement.1.a2", 1, "", runner.ReasonBudget, nil)
	m.settle()
	m.decideGate("implement.1.a2.budget", ChoiceExtend, "")
	m.settle()
	if b := m.attempt("implement.1.a3").Spec.Policy.BudgetUSD; b != 800 {
		t.Fatalf("a3 budget %s", b)
	}
}

// stop fails the stage, class budget, and the stage's on_fail follows.
func TestBudgetGateStop(t *testing.T) {
	m := budgetSim(t)
	m.decideGate("implement.1.a1.budget", ChoiceStop, "")
	m.settle()
	var failed StageFailed
	for _, r := range m.recs {
		if r.Type == EventStageFailed {
			mustDecode(t, r, &failed)
		}
	}
	if failed.Class != ClassBudget || !strings.Contains(failed.Reason, "stop") {
		t.Fatalf("stage.failed %+v", failed)
	}
	if m.s.Visits["plan"] != 2 {
		t.Fatalf("visits %v; journal %v", m.s.Visits, m.types(0))
	}
}

// wfReview: implement, then a fresh-session review whose
// changes_requested sends the run back to implement, at most twice.
const wfReview = `{"version": 1,
  "agents": {"bot": {"runner": "fake", "scripts": "fake"}},
  "stages": [
    {"id": "implement", "type": "agent", "agent": "bot", "access": "write", "prompt": "builtin:implement"},
    {"id": "review", "type": "agent", "agent": "bot", "access": "read", "prompt": "builtin:review", "session": "fresh",
     "produces": ["review"], "result": {"verdict": ["approve", "changes_requested"]},
     "on_result": {"changes_requested": "implement"}, "max_loops": 2}
]}`

func reviewSim(t *testing.T) *sim {
	m := newAgentSim(t, wfReview, map[string]string{"builtin:implement": "d-i", "builtin:review": "d-r",
		"fake/implement.json": "s", "fake/review.json": "s"}, map[string]string{"bot": "fake"})
	m.prepare()
	return m
}

// runVisit runs attempt id to a done completion with result (a review
// also writes its review) and commits it.
func (m *sim) runVisit(id, session, verdict string) {
	m.t.Helper()
	m.start(id)
	m.bind(id, session)
	seq := uint64(1)
	if verdict != "" {
		m.call(id, AttemptToolRequested{OutSeq: 1, Tool: ToolArtifactWrite, Args: args(`{"name":"review"}`), ContentBlob: &specRef})
		m.call(id, AttemptToolRequested{OutSeq: 2, Tool: ToolComplete, Args: args(`{"status":"done","summary":"looked","result":{"verdict":"` + verdict + `"}}`)})
	} else {
		m.call(id, AttemptToolRequested{OutSeq: seq, Tool: ToolComplete, Args: args(`{"status":"done","summary":"built"}`)})
	}
	m.settle()
	m.exitAgent(id, 0, "")
	m.settle()
	m.effects() // the commit
	m.settle()
}

// A result named in on_result sends the run back (after the commit), and
// the stage it returns to continues its earlier session with the review
// as feedback; the review, session fresh, starts anew. The loops are
// capped by max_loops: past it the run fails, naming the loop.
func TestResultLoops(t *testing.T) {
	m := reviewSim(t)
	m.runVisit("implement.1.a1", "impl-sess", "")
	m.runVisit("review.1.a1", "rev-1", "changes_requested")
	var entered StageEntered
	for _, r := range m.recs {
		if r.Type == EventStageEntered {
			mustDecode(t, r, &entered)
		}
	}
	if m.s.Visits["implement"] != 2 || entered.From == nil || *entered.From != (StageFrom{Stage: "review", Visit: 1, Reason: FromResult}) {
		t.Fatalf("entered %+v visits %v", entered, m.s.Visits)
	}
	if m.s.Loops["review"] != 1 {
		t.Fatalf("loops %v", m.s.Loops)
	}
	fb := m.s.Effects["implement.2.feedback"].Spec.Params.Feedback
	if fb.Origin != FeedbackResult || fb.Result["verdict"] != "changes_requested" || fb.Summary != "looked" ||
		!slices.Equal(fb.Artifacts, []string{"review"}) {
		t.Fatalf("feedback %+v", fb)
	}
	text := FeedbackText(*fb, nil)
	for _, want := range []string{"review.1", "verdict=changes_requested", "looked", "review"} {
		if !strings.Contains(text, want) {
			t.Fatalf("feedback text lacks %q:\n%s", want, text)
		}
	}
	m.effects()
	m.settle()
	a := m.attempt("implement.2.a1")
	if !a.Spec.Resume || a.Spec.Session != "impl-sess" || a.ResumeOf != "implement.1.a1" ||
		a.Spec.ResumePrompt != "fbp-implement.2.feedback" || a.Spec.Feedback != "fb-implement.2.feedback" {
		t.Fatalf("implement.2.a1 %+v", a)
	}
	// The feedback tells it to read the review: it may.
	if _, ok := a.Spec.Artifacts["review"]; !ok {
		t.Fatalf("implement.2.a1 cannot read the review: artifacts %v", a.Spec.Artifacts)
	}
	m.runVisit("implement.2.a1", "impl-sess", "")
	m.effects() // review visit 2's feedback
	m.settle()
	if r := m.attempt("review.2.a1"); r.Spec.Resume || r.Spec.Feedback == "" {
		t.Fatalf("review.2.a1 %+v", r.Spec)
	}
	m.runVisit("review.2.a1", "rev-2", "changes_requested")
	m.effects()
	m.settle()
	m.runVisit("implement.3.a1", "impl-sess", "")
	m.effects()
	m.settle()
	m.runVisit("review.3.a1", "rev-3", "changes_requested")
	m.wantStatus(StatusFailed)
	for _, want := range []string{"review.3", "verdict=changes_requested", "implement", "2 loops"} {
		if !strings.Contains(m.s.Reason, want) {
			t.Fatalf("reason %q lacks %q", m.s.Reason, want)
		}
	}
}

// A result that names no on_result target goes on as usual.
func TestResultApproveGoesOn(t *testing.T) {
	m := reviewSim(t)
	m.runVisit("implement.1.a1", "impl-sess", "")
	m.runVisit("review.1.a1", "rev-1", "approve")
	m.wantStatus(StatusCompleted)
}

// A command stage's failure is the next visit's feedback: its commands,
// how the attempt exited and its output.
func TestFeedbackOfFailedCommand(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	m.runSpec()
	m.decideGate("approve.1", ChoiceApprove, "")
	m.settle()
	m.effects() // the gate check
	m.settle()
	m.start("implement.1.a1")
	m.call("implement.1.a1", AttemptToolRequested{OutSeq: 1, Tool: ToolComplete, Args: args(`{"status":"done","summary":"s","result":{"verdict":"ok"}}`)})
	m.settle()
	m.exitAgent("implement.1.a1", 0, "")
	m.settle()
	m.effects()
	m.settle()
	m.runAttempt("verify.1.a1", 2)
	fb := m.s.Effects["implement.2.feedback"].Spec.Params.Feedback
	if fb == nil || fb.Origin != FeedbackFail || fb.Class != ClassExit || fb.Attempt != "verify.1.a1" || fb.Code != 2 ||
		!slices.Equal(fb.Commands, []string{"go test"}) || fb.Output == nil {
		t.Fatalf("feedback %+v", fb)
	}
	text := FeedbackText(*fb, []byte("--- FAIL: TestX\n"))
	for _, want := range []string{"verify.1", "go test", "status 2", "--- FAIL: TestX"} {
		if !strings.Contains(text, want) {
			t.Fatalf("text lacks %q:\n%s", want, text)
		}
	}
	long := strings.Repeat("a", MaxFeedbackOutput) + "THE END"
	if text := FeedbackText(*fb, []byte(long)); !strings.Contains(text, "THE END") || len(text) > MaxFeedbackOutput+1000 {
		t.Fatalf("long output: %d bytes", len(text))
	}
}

// A done completion is refused while an artifact the stage produces was
// never written.
func TestDoneNeedsProducedArtifacts(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	m.start("spec.1.a1")
	m.call("spec.1.a1", AttemptToolRequested{OutSeq: 1, Tool: ToolComplete, Args: args(`{"status":"done","summary":"s"}`)})
	m.call("spec.1.a1", AttemptToolRequested{OutSeq: 2, Tool: ToolComplete, Args: args(`{"status":"failed","summary":"s"}`)})
	m.settle()
	got := m.answers("spec.1.a1")
	if !strings.Contains(got[1], `"ok":false`) || !strings.Contains(got[1], `artifact \"spec\" is not written`) {
		t.Fatalf("answer 1 %s", got[1])
	}
	if !strings.Contains(got[2], `"accepted":true`) {
		t.Fatalf("answer 2 %s", got[2])
	}
}

// A gate that shows an artifact nobody wrote lists it as missing in its
// material, rather than failing.
func TestGateShowsMissingArtifact(t *testing.T) {
	const wf = `{"version": 1,
  "agents": {"bot": {"runner": "fake", "scripts": "fake"}},
  "stages": [
    {"id": "spec", "type": "agent", "agent": "bot", "access": "read", "prompt": "builtin:spec", "produces": ["spec"]},
    {"id": "approve", "type": "gate", "show": ["spec"]}
]}`
	m := newAgentSim(t, wf, map[string]string{"builtin:spec": "d", "fake/spec.json": "s"}, map[string]string{"bot": "fake"})
	m.prepare()
	// A journal from before done needed its artifacts can hold such a
	// visit; the material is built from the state alone.
	arts, missing := gateArtifacts(m.s, m.s.Workflow.Stages[1].Show)
	if len(arts) != 0 || !slices.Equal(missing, []string{"spec"}) {
		t.Fatalf("artifacts %v missing %v", arts, missing)
	}
}

// A nudge (or a resume) with no session to continue starts afresh, and is
// not counted: the visit's resumes are for failures. Decided in 4c and
// kept: a clean end is not a failure.
func TestNudgeWithoutSessionStartsFreshUncounted(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	m.start("spec.1.a1") // binds no session
	m.exitAgent("spec.1.a1", 0, "")
	m.settle()
	r := m.scheduled("spec.1.a1")
	if r.Mode != RetryNudge || !r.Fresh {
		t.Fatalf("scheduled %+v", r)
	}
	a2 := m.attempt("spec.1.a2")
	if a2.Spec.Resume || a2.Spec.ResumePrompt != "" || countedResumes(m.s, a2) != 0 {
		t.Fatalf("a2 %+v", a2.Spec)
	}
}

// Evolve refuses the new records out of order.
func TestQuestionIllegalTransitions(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	m.start("spec.1.a1")
	ask := func(gate string, attempt int, outSeq uint64, opts ...string) journal.Draft {
		return onAttempt(dr(EventGateOpened, GateOpened{Gate: gate, Kind: GateQuestion,
			Subject: GateSubject{Kind: GateQuestion, Digest: "d"}, Prompt: "q?", OutSeq: outSeq, Options: opts}), "spec", 1, attempt)
	}
	m.illegal(ask("spec.1.q1", 1, 0))                                                                                                                                                     // no call
	m.illegal(onStage(dr(EventGateOpened, GateOpened{Gate: "spec.1.q1", Kind: GateQuestion, Prompt: "q?", OutSeq: 1, Subject: GateSubject{Kind: GateQuestion, Digest: "d"}}), "spec", 1)) // no attempt
	// Parking a live attempt, or on no gate.
	m.illegal(onAttempt(dr(EventAttemptParked, AttemptParked{Gate: "spec.1.q1"}), "spec", 1, 1))
	m.must(m.at(ask("spec.1.q1", 1, 1)))
	m.illegal(onAttempt(dr(EventAttemptParked, AttemptParked{Gate: "spec.1.q1"}), "spec", 1, 1)) // still running
	// An answer resume before the answer.
	m.exitAgent("spec.1.a1", 0, "")
	m.illegal(onAttempt(dr(EventAttemptRetryScheduled, AttemptRetryScheduled{Mode: RetryAnswer, At: m.now, Count: 1, Gate: "spec.1.q1"}), "spec", 1, 1))
	m.must(m.at(onAttempt(dr(EventAttemptParked, AttemptParked{Gate: "spec.1.q1"}), "spec", 1, 1)))
	m.illegal(onAttempt(dr(EventAttemptParked, AttemptParked{Gate: "spec.1.q1"}), "spec", 1, 1)) // twice
	// budget.extended without its gate decided extend.
	m.illegal(onStage(dr(EventBudgetExtended, BudgetExtended{Limit: 400, Gate: "spec.1.q1"}), "spec", 1))
	m.illegal(onStage(dr(EventBudgetExtended, BudgetExtended{Limit: 400, Gate: "spec.1.a1.budget"}), "spec", 1))
}

// Run completion and entering any stage but the result's target are
// illegal after a result that loops.
func TestResultIllegalTransitions(t *testing.T) {
	m := reviewSim(t)
	m.runVisit("implement.1.a1", "s", "")
	m.start("review.1.a1")
	m.call("review.1.a1", AttemptToolRequested{OutSeq: 1, Tool: ToolArtifactWrite, Args: args(`{"name":"review"}`), ContentBlob: &specRef})
	m.call("review.1.a1", AttemptToolRequested{OutSeq: 2, Tool: ToolComplete, Args: args(`{"status":"done","summary":"x","result":{"verdict":"changes_requested"}}`)})
	m.settle()
	m.exitAgent("review.1.a1", 0, "")
	m.settle()
	m.effects()
	if ds := Decide(m.s, m.now); len(ds) != 1 || ds[0].Type != EventStageSucceeded {
		t.Fatalf("decided %v", ds)
	}
	m.must(m.at(Decide(m.s, m.now)[0]))
	m.illegal(dr(EventRunCompleted, RunCompleted{Head: m.s.Head}))
	m.illegal(onStage(dr(EventStageEntered, StageEntered{Kind: workflow.TypeAgent}), "review", 2))
	m.must(m.at(onStage(dr(EventStageEntered, StageEntered{Kind: workflow.TypeAgent,
		From: &StageFrom{Stage: "review", Visit: 1, Reason: FromResult}}), "implement", 2)))
}

// memBlobs stores blobs in memory, digesting them as the blob store does.
type memBlobs map[string]string

func (b memBlobs) PutBytes(p []byte, typ string) (blob.Ref, error) {
	d := digestOf(string(p))
	b[d] = string(p)
	return blob.Ref{SHA256: d, Size: int64(len(p)), Type: typ}, nil
}

// The actor stores the prompt of an answer resume (from the journal), and
// refuses a resume prompt digest it cannot name.
func TestStorePreamblesResumePrompts(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	m.start("spec.1.a1")
	m.bind("spec.1.a1", "sess-1")
	m.ask("spec.1.a1", 1, `{"question":"A or B?","wait_seconds":0}`)
	m.exitAgent("spec.1.a1", 0, "")
	m.settle()
	m.answer("spec.1.q1", "A")
	// The settle that requests a2, done by hand to catch its drafts.
	var ds []journal.Draft
	for range 5 {
		ds = Decide(m.s, m.now)
		if slices.ContainsFunc(ds, func(d journal.Draft) bool { return d.Type == EventAttemptRequested }) {
			break
		}
		for _, d := range ds {
			m.must(d)
		}
	}
	blobs := memBlobs{}
	a := &actor{e: &Engine{opt: Options{Blobs: blobs}}, run: testRun, s: m.s}
	if err := a.storePreambles(ds); err != nil {
		t.Fatal(err)
	}
	req := ds[slices.IndexFunc(ds, func(d journal.Draft) bool { return d.Type == EventAttemptRequested })].Data.(AttemptRequested)
	if !strings.Contains(blobs[req.ResumePrompt], "Answer: A") {
		t.Fatalf("stored %q", blobs[req.ResumePrompt])
	}
	req.Spec.ResumePrompt = "0123"
	bad := []journal.Draft{onAttempt(dr(EventAttemptRequested, req), "spec", 1, 2)}
	if err := a.storePreambles(bad); err == nil || !strings.Contains(err.Error(), "but Decide named 0123") {
		t.Fatalf("err %v", err)
	}
	req.ResumeOf = ""
	bad = []journal.Draft{onAttempt(dr(EventAttemptRequested, req), "spec", 1, 2)}
	if err := a.storePreambles(bad); err == nil || !strings.Contains(err.Error(), "unknown resume prompt digest") {
		t.Fatalf("err %v", err)
	}
}

// jackstay retry after a run failed on an agent stage continues the
// stage's session (the agent keeps its context once an outside cause is
// fixed), with the retry as feedback; a stage with session: fresh starts
// a new session instead.
func TestRetryContinuesSession(t *testing.T) {
	m := reviewSim(t)
	fail := func(id, session string) {
		t.Helper()
		m.start(id)
		m.bind(id, session)
		m.call(id, AttemptToolRequested{OutSeq: 1, Tool: ToolComplete, Args: args(`{"status":"failed","summary":"no login"}`)})
		m.settle()
		m.exitAgent(id, 0, "")
		m.settle()
		m.wantStatus(StatusFailed)
	}
	fail("implement.1.a1", "impl-sess")
	m.retry("implement")
	m.settle()
	m.effects() // implement.2's feedback
	m.settle()
	if fb := m.s.Effects["implement.2.feedback"].Spec.Params.Feedback; fb == nil || fb.Origin != FeedbackRetry {
		t.Fatalf("feedback %+v", fb)
	}
	if a := m.attempt("implement.2.a1"); !a.Spec.Resume || a.Spec.Session != "impl-sess" || a.ResumeOf != "implement.1.a1" ||
		a.Spec.ResumePrompt != "fbp-implement.2.feedback" {
		t.Fatalf("implement.2.a1 after retry %+v", a)
	}
	m.runVisit("implement.2.a1", "impl-sess", "")
	fail("review.1.a1", "rev-1")
	m.retry("review")
	m.settle()
	m.effects()
	m.settle()
	if r := m.attempt("review.2.a1"); r.Spec.Resume || r.Spec.Session == "rev-1" || r.ResumeOf != "" || r.Spec.Feedback == "" {
		t.Fatalf("review.2.a1 after retry (session fresh) %+v", r)
	}
}
