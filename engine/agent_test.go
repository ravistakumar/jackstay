package engine

import (
	"encoding/json"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/journal"
)

// wfAgent: an agent writes a spec, a person approves it, an agent
// implements it, a command verifies it (looping back to implement).
const wfAgent = `{"version": 1,
  "agents": {"bot": {"runner": "fake", "scripts": "fake"}},
  "shell": {"allow": ["go"]},
  "stages": [
    {"id": "spec", "type": "agent", "agent": "bot", "access": "read", "prompt": "builtin:spec", "produces": ["spec"], "timeout": "10m"},
    {"id": "approve", "type": "gate", "show": ["diff", "spec"], "on_reject": "spec"},
    {"id": "implement", "type": "agent", "agent": "bot", "access": "write", "prompt": "prompts/implement.md",
     "needs": ["spec"], "result": {"verdict": ["ok", "meh"]}},
    {"id": "verify", "type": "command", "run": ["go test"], "on_fail": "implement"}
]}`

// agentFiles are the files run.created stores for wfAgent.
var agentFiles = map[string]string{
	"builtin:spec":          "d-builtin-spec",
	"prompts/implement.md":  "d-implement-md",
	"fake/spec.json":        "d-spec-script",
	"fake/implement.json":   "d-implement-script",
	"fake/implement.1.json": "d-implement-1-script",
}

func newAgentSim(t *testing.T, src string, files, runners map[string]string) *sim {
	m := &sim{chain: newChain(t), now: t0}
	d := created(parseWF(t, src))
	rc := d.Data.(RunCreated)
	rc.Files, rc.Runners = files, runners
	d.Data = rc
	m.must(d)
	return m
}

func agentSim(t *testing.T) *sim {
	return newAgentSim(t, wfAgent, agentFiles, map[string]string{"bot": "fake"})
}

// call journals tool call n of attempt id, as the actor does from an
// observation.
func (m *sim) call(id string, c AttemptToolRequested) {
	m.t.Helper()
	a := m.attempt(id)
	d := onAttempt(dr(EventAttemptToolRequested, c), a.Stage, a.Visit, a.N)
	d.Cause = "out:" + id + "/" + strconv.FormatUint(c.OutSeq, 10)
	m.must(m.at(d))
}

func (m *sim) answers(id string) map[uint64]string {
	out := map[uint64]string{}
	for _, c := range m.attempt(id).Tools {
		if c.Answered {
			out[c.OutSeq] = string(c.Answer)
		}
	}
	return out
}

func args(s string) json.RawMessage { return json.RawMessage(s) }

func (m *sim) exitAgent(id string, code int, signal string) {
	m.t.Helper()
	a := m.attempt(id)
	m.must(m.at(onAttempt(dr(EventAttemptExited, AttemptExited{Code: code, Signal: signal, Offset: 10,
		Stdout: &blob.Ref{SHA256: "out-" + id, Size: 10}, TurnEnded: "ok"}), a.Stage, a.Visit, a.N)))
}

var specRef = blob.Ref{SHA256: "d-spec-content", Size: 12, Type: "text/plain"}

// runSpec runs the spec stage to success: writes the spec, completes done.
func (m *sim) runSpec() {
	m.t.Helper()
	m.start("spec.1.a1")
	m.call("spec.1.a1", AttemptToolRequested{OutSeq: 1, Tool: ToolArtifactWrite, Args: args(`{"name":"spec"}`), ContentBlob: &specRef})
	m.call("spec.1.a1", AttemptToolRequested{OutSeq: 2, Tool: ToolComplete, Args: args(`{"status":"done","summary":"specced"}`)})
	m.settle()
	m.exitAgent("spec.1.a1", 0, "")
	m.settle()
	m.effects() // the commit
	m.settle()
	m.effects() // the gate's material
	m.settle()
}

// An agent stage visit requests one agent attempt whose spec carries the
// runner chosen at creation, the prompt, preamble and script digests, the
// session the engine chose, the policy and the stage's artifacts and
// result; the start intent adds the run's intent and notes.
func TestAgentAttemptRequested(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	m.wantIntents("start_attempt spec.1.a1")
	in := Outbox(m.s)[0]
	st := m.s.Workflow.Stages[0]
	want := AttemptSpec{
		Kind: AttemptKindAgent, Workdir: testWT, Timeout: st.Timeout,
		Agent: "bot", Runner: "fake", Session: SessionID(testRun, "spec", 1),
		Policy:   &AgentPolicy{Access: "read", Network: st.Network, Shell: []string{"go"}, BudgetUSD: st.BudgetUSD},
		Prompt:   "d-builtin-spec",
		Preamble: PreambleDigest(testRun, "spec", 1, "do the thing"),
		Script:   "d-spec-script",
		Produces: []string{"spec"},
		Context:  &AgentContext{Intent: "do the thing", Repo: "/repo"},
	}
	if !reflect.DeepEqual(*in.Attempt, want) {
		t.Fatalf("spec\n got %+v\nwant %+v", *in.Attempt, want)
	}
	var req AttemptRequested
	mustDecode(t, m.recs[len(m.recs)-1], &req)
	if req.Runner != "fake" || req.Prompt != "d-builtin-spec" || req.Preamble != want.Preamble || req.Spec.Context != nil {
		t.Fatalf("attempt.requested %+v", req)
	}
	if strings.Contains(string(m.recs[len(m.recs)-1].Data), "context") || strings.Contains(string(m.recs[len(m.recs)-1].Data), `"commands"`) {
		t.Fatalf("attempt.requested journals more than the spec: %s", m.recs[len(m.recs)-1].Data)
	}
}

// The second agent stage reads the spec, and its visit-specific script
// wins over the stage's.
func TestAgentSecondStageSpec(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	m.runSpec()
	m.decideGate("approve.1", ChoiceApprove, "")
	m.settle()
	m.effects()
	m.settle()
	m.wantIntents("start_attempt implement.1.a1")
	spec := *Outbox(m.s)[0].Attempt
	if spec.Script != "d-implement-1-script" || spec.Prompt != "d-implement-md" ||
		!reflect.DeepEqual(spec.Artifacts, map[string]blob.Ref{"spec": specRef}) ||
		!reflect.DeepEqual(spec.Result, map[string][]string{"verdict": {"ok", "meh"}}) ||
		spec.Session != SessionID(testRun, "implement", 1) || spec.Policy.Access != "write" {
		t.Fatalf("implement spec %+v", spec)
	}
}

func TestSessionID(t *testing.T) {
	id := SessionID("run_1", "spec", 1)
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-8[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(id) {
		t.Fatalf("SessionID = %q, not a version 8 UUID", id)
	}
	if id != SessionID("run_1", "spec", 1) {
		t.Fatal("SessionID is not deterministic")
	}
	for _, other := range []string{SessionID("run_2", "spec", 1), SessionID("run_1", "spec2", 1), SessionID("run_1", "spec", 2)} {
		if other == id {
			t.Fatalf("SessionID collides: %s", other)
		}
	}
	p := Preamble("run_1", "spec", 2, "  fix the bug\n")
	for _, want := range []string{"run_1", `"spec"`, "visit 2", "fix the bug", "jackstay_context"} {
		if !strings.Contains(p, want) {
			t.Fatalf("preamble lacks %q:\n%s", want, p)
		}
	}
}

// What a run cannot start an agent without fails it.
func TestAgentMissingPiecesFailRun(t *testing.T) {
	noScript := map[string]string{"builtin:spec": "d", "prompts/implement.md": "d"}
	for name, c := range map[string]struct {
		files, runners map[string]string
		want           string
	}{
		"no runner": {agentFiles, nil, "no runner was chosen"},
		"no prompt": {map[string]string{"fake/spec.json": "d"}, map[string]string{"bot": "fake"}, "prompt builtin:spec was not stored"},
		"no script": {noScript, map[string]string{"bot": "fake"}, "fake/spec.1.1.json, fake/spec.1.json, fake/spec.json"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newAgentSim(t, wfAgent, c.files, c.runners)
			m.prepare()
			m.wantStatus(StatusFailed)
			if !strings.Contains(m.s.Reason, c.want) {
				t.Fatalf("reason %q, want %q in it", m.s.Reason, c.want)
			}
		})
	}
}

// Each pending tool call is recorded and answered in order; refusals are
// answered ok:false; ask_human is left pending.
func TestAgentToolsAnswered(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	id := "spec.1.a1"
	m.start(id)
	other := blob.Ref{SHA256: "d-other", Size: 3}
	calls := []AttemptToolRequested{
		{Tool: ToolNote, Args: args(`{"text":"chose B"}`)},
		{Tool: ToolArtifactWrite, Args: args(`{"name":"spec"}`), ContentBlob: &specRef},
		{Tool: ToolArtifactWrite, Args: args(`{"name":"other"}`), ContentBlob: &other},
		{Tool: ToolArtifactWrite, Args: args(`{"name":"spec"}`)},
		{Error: "out/0000000005.json: not a valid request"},
		{Tool: ToolComplete, Args: args(`{"status":"finished","summary":"x"}`)},
		{Tool: ToolAskHuman, Args: args(`{"question":"A or B?","wait_seconds":0}`)},
		{Tool: ToolComplete, Args: args(`{"status":"done","summary":"specced"}`)},
		{Tool: ToolComplete, Args: args(`{"status":"done","summary":"again"}`)},
		{Tool: "jackstay_context", Args: args(`{}`)},
		{Tool: ToolNote, ArgsBlob: &blob.Ref{SHA256: "d-long", Size: 1 << 20}},
	}
	for i, c := range calls {
		c.OutSeq = uint64(i + 1)
		m.call(id, c)
	}
	from := len(m.recs)
	m.settle()
	want := map[uint64]string{
		1:  `{"ok":true,"result":{"id":"note-1"}}`,
		2:  `{"ok":true,"result":{"sha256":"d-spec-content","bytes":12}}`,
		3:  `{"ok":false,"error":{"code":"refused","message":"artifact \"other\" is not one stage spec produces"}}`,
		4:  `{"ok":false,"error":{"code":"refused","message":"the content of artifact \"spec\" was not stored"}}`,
		5:  `{"ok":false,"error":{"code":"refused","message":"not a valid request: out/0000000005.json: not a valid request"}}`,
		6:  `{"ok":false,"error":{"code":"refused","message":"jackstay_complete refused: status \"finished\" is not one of done, blocked, failed"}}`,
		8:  `{"ok":true,"result":{"accepted":true}}`,
		9:  `{"ok":false,"error":{"code":"refused","message":"already completed: this stage's jackstay_complete was accepted earlier"}}`,
		10: `{"ok":false,"error":{"code":"refused","message":"the engine does not answer jackstay_context calls"}}`,
		11: `{"ok":false,"error":{"code":"refused","message":"the arguments are too long"}}`,
	}
	if got := m.answers(id); !reflect.DeepEqual(got, want) {
		t.Fatalf("answers:\n got %v\nwant %v", got, want)
	}
	if p := m.s.PendingTools(id); len(p) != 1 || p[0].Tool != ToolAskHuman {
		t.Fatalf("pending %+v", p)
	}
	wantTypes := []string{EventNoteAdded, EventAttemptToolAnswered, EventArtifactRecorded, EventAttemptToolAnswered,
		EventAttemptToolAnswered, EventAttemptToolAnswered, EventAttemptToolAnswered, EventAttemptToolAnswered,
		EventGateOpened, EventAttemptCompleted, EventAttemptToolAnswered, EventAttemptToolAnswered, EventAttemptToolAnswered, EventAttemptToolAnswered}
	if got := m.types(from); !slices.Equal(got, wantTypes) {
		t.Fatalf("records:\n got %v\nwant %v", got, wantTypes)
	}
	a := m.attempt(id)
	if a.Status != AttemptStatusCompleted || a.Completion == nil || !reflect.DeepEqual(*a.Completion, Completion{OutSeq: 8, Status: "done", Summary: "specced"}) {
		t.Fatalf("attempt %+v completion %+v", a, a.Completion)
	}
	if m.s.Artifacts["spec"] != specRef || len(m.s.Artifacts) != 1 {
		t.Fatalf("artifacts %v", m.s.Artifacts)
	}
	if !slices.Equal(m.s.Notes, []Note{{ID: "spec.1.a1/note-1", Stage: "spec", Text: "chose B"}}) {
		t.Fatalf("notes %+v", m.s.Notes)
	}
	// The next attempt's context carries the notes.
	m.exitAgent(id, 0, "")
	m.settle()
	m.effects()
	m.settle()
	m.effects()
	m.settle()
	m.decideGate("approve.1", ChoiceApprove, "")
	m.settle()
	m.effects()
	m.settle()
	if ctx := Outbox(m.s)[0].Attempt.Context; ctx == nil || !slices.Equal(ctx.Notes, m.s.Notes) {
		t.Fatalf("context %+v", ctx)
	}
}

// A completion is checked against the stage's result schema again.
func TestAgentCompleteCheckedAgainstSchema(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	m.runSpec()
	m.decideGate("approve.1", ChoiceApprove, "")
	m.settle()
	m.effects()
	m.settle()
	id := "implement.1.a1"
	m.start(id)
	m.call(id, AttemptToolRequested{OutSeq: 1, Tool: ToolComplete, Args: args(`{"status":"done","summary":"x"}`)})
	m.call(id, AttemptToolRequested{OutSeq: 2, Tool: ToolComplete, Args: args(`{"status":"done","summary":"x","result":{"verdict":"meh"}}`)})
	m.settle()
	got := m.answers(id)
	if !strings.Contains(got[1], `"ok":false`) || !strings.Contains(got[1], "result.verdict is required") {
		t.Fatalf("answer 1 %s", got[1])
	}
	if c := m.attempt(id).Completion; c == nil || c.OutSeq != 2 || c.Result["verdict"] != "meh" {
		t.Fatalf("completion %+v", c)
	}
}

// The outcome of an exited agent attempt that completed (one that did not
// is resumed: resume_test.go).
func TestAgentOutcomes(t *testing.T) {
	type row struct {
		complete string // the status jackstay_complete was called with, or ""
		code     int
		signal   string
		timeout  bool
		lost     bool
		class    string // "" means the stage succeeds
	}
	for name, r := range map[string]row{
		"done":           {complete: "done"},
		"failed":         {complete: "failed", class: ClassAgentFailed},
		"done, exit 3":   {complete: "done", code: 3, class: ClassExit},
		"done, signal":   {complete: "done", code: 137, signal: "KILL", class: ClassExit},
		"failed, exit 1": {complete: "failed", code: 1, class: ClassAgentFailed},
		"timeout":        {complete: "done", timeout: true, class: ClassTimeout},
		"lost":           {complete: "done", lost: true, class: ClassLost},
	} {
		t.Run(name, func(t *testing.T) {
			m := agentSim(t)
			m.prepare()
			id := "spec.1.a1"
			m.start(id)
			if r.complete != "" {
				m.call(id, AttemptToolRequested{OutSeq: 1, Tool: ToolArtifactWrite, Args: args(`{"name":"spec"}`), ContentBlob: &specRef})
				m.call(id, AttemptToolRequested{OutSeq: 2, Tool: ToolComplete, Args: args(`{"status":"` + r.complete + `","summary":"said so"}`)})
				m.settle()
			}
			switch {
			case r.timeout:
				m.now = m.now.Add(11 * time.Minute)
				m.settle()
				if a := m.attempt(id); a.Status != AttemptStatusCancelling || a.CancelReason != ReasonTimeout {
					t.Fatalf("attempt %+v", a)
				}
				m.exitAgent(id, 143, "TERM")
			case r.lost:
				m.lose(id)
			default:
				m.exitAgent(id, r.code, r.signal)
			}
			m.settle()
			if r.class == "" {
				m.wantIntents("effect spec.1.commit")
				m.effects()
				m.settle()
				if m.s.Phase != PhaseActive || m.s.Workflow.Stages[m.s.Stage].ID != "approve" {
					t.Fatalf("stage %d phase %s", m.s.Stage, m.s.Phase)
				}
				return
			}
			var failed StageFailed
			for _, rec := range m.recs {
				if rec.Type == EventStageFailed {
					mustDecode(t, rec, &failed)
				}
			}
			if failed.Class != r.class {
				t.Fatalf("class %q, want %q (journal %v)", failed.Class, r.class, m.types(0))
			}
			if r.complete == "failed" && !strings.Contains(failed.Reason, "said so") {
				t.Fatalf("reason %q", failed.Reason)
			}
			// spec has no on_fail: the run fails and rests.
			m.wantStatus(StatusFailed)
			if _, ok := m.s.Effects["spec.1.commit"]; ok {
				t.Fatal("a failed agent stage was committed")
			}
		})
	}
}

// A failing agent stage with on_fail loops back, as a command stage does;
// the new visit's feedback says why, and with no session to continue it
// gets its own.
func TestAgentFailureFollowsOnFail(t *testing.T) {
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
	m.call("implement.1.a1", AttemptToolRequested{OutSeq: 1, Tool: ToolComplete, Args: args(`{"status":"failed","summary":"cannot"}`)})
	m.settle()
	m.exitAgent("implement.1.a1", 0, "")
	m.settle()
	m.wantIntents("start_attempt plan.2.a1")
	if m.s.Loops["implement"] != 1 {
		t.Fatalf("loops %v", m.s.Loops)
	}
	m.runAttempt("plan.2.a1", 0)
	m.wantIntents("effect implement.2.feedback")
	fb := m.s.Effects["implement.2.feedback"].Spec.Params.Feedback
	if fb == nil || fb.Origin != FeedbackReturn || fb.Class != ClassAgentFailed || fb.From.Stage != "implement" {
		t.Fatalf("feedback %+v", fb)
	}
	m.effects()
	m.settle()
	a := m.attempt("implement.2.a1")
	if a.Spec.Session != SessionID(testRun, "implement", 2) || a.Spec.Resume || a.Spec.Feedback != "fb-implement.2.feedback" {
		t.Fatalf("spec of visit 2: %+v", a.Spec)
	}
}

// A gate that shows an artifact puts its latest version in the material
// it asks for, so the manifest's digest covers it.
func TestAgentGateShowsArtifact(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	m.runSpec()
	e := m.s.Effects[MaterialEffectID("approve", 1)]
	if !reflect.DeepEqual(e.Spec.Params.Artifacts, map[string]blob.Ref{"spec": specRef}) {
		t.Fatalf("material params %+v", e.Spec.Params)
	}
	m.decideGate("approve.1", ChoiceReject, "too vague")
	m.settle()
	m.wantIntents("effect spec.2.feedback")
	if fb := m.s.Effects["spec.2.feedback"].Spec.Params.Feedback; fb.Origin != FeedbackReject || fb.Reason != "too vague" {
		t.Fatalf("feedback %+v", fb)
	}
	m.effects()
	m.settle()
	m.wantIntents("start_attempt spec.2.a1")
	// The agent's revised spec is the one the next gate visit shows.
	v2 := blob.Ref{SHA256: "d-spec-v2", Size: 20}
	m.start("spec.2.a1")
	m.call("spec.2.a1", AttemptToolRequested{OutSeq: 1, Tool: ToolArtifactWrite, Args: args(`{"name":"spec"}`), ContentBlob: &v2})
	m.call("spec.2.a1", AttemptToolRequested{OutSeq: 2, Tool: ToolComplete, Args: args(`{"status":"done","summary":"v2"}`)})
	m.settle()
	if a := Outbox(m.s); a[0].Attempt == nil {
		t.Fatal("no watch")
	}
	m.exitAgent("spec.2.a1", 0, "")
	m.settle()
	m.effects()
	m.settle()
	if e := m.s.Effects[MaterialEffectID("approve", 2)]; !reflect.DeepEqual(e.Spec.Params.Artifacts, map[string]blob.Ref{"spec": v2}) {
		t.Fatalf("material params of visit 2 %+v", e.Spec.Params)
	}
}

// The illegal pairs of the agent records.
func TestAgentRecordsIllegalPairs(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	id := "spec.1.a1"
	on := func(typ string, data any) journal.Draft { return onAttempt(dr(typ, data), "spec", 1, 1) }
	// Session before the start.
	m.illegal(on(EventAttemptSessionBound, AttemptSessionBound{NativeSession: "s"}))
	m.start(id)
	m.illegal(on(EventAttemptSessionBound, AttemptSessionBound{}))
	m.must(on(EventAttemptSessionBound, AttemptSessionBound{NativeSession: "s", Warning: "not the one asked for"}))
	m.illegal(on(EventAttemptSessionBound, AttemptSessionBound{NativeSession: "s"}))
	m.call(id, AttemptToolRequested{OutSeq: 1, Tool: ToolNote, Args: args(`{"text":"n"}`)})
	m.call(id, AttemptToolRequested{OutSeq: 2, Tool: ToolComplete, Args: args(`{"status":"done","summary":"s"}`)})
	// A record that names the wrong call, or none.
	m.illegal(on(EventAttemptCompleted, AttemptCompleted{OutSeq: 1, Status: "done", Summary: "s"}))
	m.illegal(on(EventAttemptCompleted, AttemptCompleted{OutSeq: 3, Status: "done", Summary: "s"}))
	m.illegal(on(EventAttemptCompleted, AttemptCompleted{OutSeq: 2, Status: "finished", Summary: "s"}))
	m.illegal(on(EventArtifactRecorded, ArtifactRecorded{Name: "spec", Blob: specRef, OutSeq: 1}))
	m.illegal(on(EventNoteAdded, NoteAdded{Text: "n", OutSeq: 2}))
	m.illegal(on(EventNoteAdded, NoteAdded{Text: "n"}))
	// Each once.
	m.must(on(EventNoteAdded, NoteAdded{Text: "n", OutSeq: 1}))
	m.illegal(on(EventNoteAdded, NoteAdded{Text: "n", OutSeq: 1}))
	m.must(on(EventAttemptCompleted, AttemptCompleted{OutSeq: 2, Status: "done", Summary: "s"}))
	m.illegal(on(EventAttemptCompleted, AttemptCompleted{OutSeq: 2, Status: "done", Summary: "s"}))
	// Answers are checked for shape.
	for _, bad := range []string{`[]`, `{}`, `{"ok":false}`, `{"ok":true,"error":{"code":"x","message":"y"}}`, `{"ok":true,"extra":1}`} {
		m.illegal(on(EventAttemptToolAnswered, AttemptToolAnswered{OutSeq: 1, Answer: args(bad)}))
	}
	m.must(on(EventAttemptToolAnswered, AttemptToolAnswered{OutSeq: 1, Answer: args(`{"ok":true,"result":{"id":"note-1"}}`)}))
	// An answered call takes no record.
	m.call(id, AttemptToolRequested{OutSeq: 3, Tool: ToolNote, Args: args(`{"text":"m"}`)})
	m.must(on(EventAttemptToolAnswered, AttemptToolAnswered{OutSeq: 3, Answer: args(`{"ok":false,"error":{"code":"x","message":"y"}}`)}))
	m.illegal(on(EventNoteAdded, NoteAdded{Text: "m", OutSeq: 3}))

	// Attempt kinds must match the stage.
	c := startedChain(t, wfMain)
	c.illegal(onAttempt(dr(EventAttemptRequested, AttemptRequested{Spec: AttemptSpec{Kind: AttemptKindAgent, Runner: "fake", Prompt: "p", Preamble: "q"}}), "build", 1, 1))
	a := agentSim(t)
	a.settle()
	a.effects()
	ds := Decide(a.s, a.now)
	if len(ds) != 1 || ds[0].Type != EventStageEntered {
		t.Fatalf("drafts %v", ds)
	}
	a.must(ds[0])
	a.illegal(onAttempt(dr(EventAttemptRequested, AttemptRequested{Spec: AttemptSpec{Kind: AttemptKindCommand, Commands: []string{"x"}}}), "spec", 1, 1))
	a.illegal(onAttempt(dr(EventAttemptRequested, AttemptRequested{Spec: AttemptSpec{Kind: AttemptKindAgent, Runner: "fake", Prompt: "p"}}), "spec", 1, 1))
	a.must(onAttempt(dr(EventAttemptRequested, AttemptRequested{Spec: AttemptSpec{Kind: AttemptKindAgent, Runner: "fake", Prompt: "p", Preamble: "q"}}), "spec", 1, 1))
}

// A crash between an agent's note and its answer journals the note once.
func TestAgentRecordThenCrashAnswersOnly(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	id := "spec.1.a1"
	m.start(id)
	m.call(id, AttemptToolRequested{OutSeq: 1, Tool: ToolNote, Args: args(`{"text":"n"}`)})
	ds := Decide(m.s, m.now)
	if len(ds) != 2 || ds[0].Type != EventNoteAdded {
		t.Fatalf("drafts %v", ds)
	}
	m.must(ds[0]) // the answer is lost in the crash
	from := len(m.recs)
	m.settle()
	if got := m.types(from); !slices.Equal(got, []string{EventAttemptToolAnswered}) {
		t.Fatalf("after the crash: %v", got)
	}
	if len(m.s.Notes) != 1 {
		t.Fatalf("notes %+v", m.s.Notes)
	}
}

// The start intent names the executable the run resolved for the
// attempt's runner (run.created runner_paths), which is never journaled
// with the attempt.
func TestAgentStartNamesRunnerPath(t *testing.T) {
	m := agentSim(t)
	m.s.Created.RunnerPaths = map[string]string{"fake": "/opt/bin/agent"}
	m.prepare()
	in := Outbox(m.s)[0]
	if in.Attempt.Context == nil || in.Attempt.Context.RunnerPath != "/opt/bin/agent" {
		t.Fatalf("context %+v", in.Attempt.Context)
	}
	var req AttemptRequested
	mustDecode(t, m.recs[len(m.recs)-1], &req)
	if req.Spec.Context != nil {
		t.Fatalf("attempt.requested %+v", req)
	}
}
