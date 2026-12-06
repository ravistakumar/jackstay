package engine

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/journal"
)

// sim drives the engine the way the actor will: Decide, append, fold, until
// Decide has nothing more to say; with test code playing the executors and
// the people.
type sim struct {
	*chain
	now     time.Time
	commits int
	cmds    int
}

func newSim(t *testing.T, src string) *sim {
	m := &sim{chain: newChain(t), now: t0}
	m.must(created(parseWF(t, src)))
	return m
}

// at returns a draft stamped with the sim's clock.
func (m *sim) at(d journal.Draft) journal.Draft {
	d.TS = m.now
	return d
}

// settle runs Decide to a fixpoint. At every step it checks that Decide is
// deterministic, that Evolve accepts every draft Decide returns, and that
// Outbox and NextWake are deterministic too.
func (m *sim) settle() {
	m.t.Helper()
	for range 100 {
		ds := Decide(m.s, m.now)
		if again := Decide(m.s, m.now); !reflect.DeepEqual(ds, again) {
			m.t.Fatalf("Decide is not deterministic:\n%v\n%v", ds, again)
		}
		if a, b := Outbox(m.s), Outbox(m.s); !reflect.DeepEqual(a, b) {
			m.t.Fatalf("Outbox is not deterministic")
		}
		w1, ok1 := NextWake(m.s)
		w2, ok2 := NextWake(m.s)
		if !w1.Equal(w2) || ok1 != ok2 {
			m.t.Fatalf("NextWake is not deterministic")
		}
		if len(ds) == 0 {
			return
		}
		for _, d := range ds {
			if !d.TS.Equal(m.now) {
				m.t.Fatalf("Decide stamped %s with %s, want now %s", d.Type, d.TS, m.now)
			}
			if d.Actor != journal.SystemActor {
				m.t.Fatalf("Decide's %s has actor %+v", d.Type, d.Actor)
			}
			m.must(d)
		}
	}
	m.t.Fatal("Decide did not reach a fixpoint in 100 rounds")
}

// intents returns the outbox as "kind id" strings.
func (m *sim) intents() []string {
	var out []string
	for _, in := range Outbox(m.s) {
		out = append(out, in.Kind+" "+in.ID)
	}
	return out
}

func (m *sim) wantIntents(want ...string) {
	m.t.Helper()
	if got := m.intents(); !slices.Equal(got, want) {
		m.t.Fatalf("outbox = %q, want %q", got, want)
	}
}

// effects performs every effect in the outbox successfully.
func (m *sim) effects() {
	m.t.Helper()
	for _, in := range Outbox(m.s) {
		if in.Kind != IntentEffect {
			continue
		}
		e := m.s.Effects[in.ID]
		var res EffectResult
		switch in.Effect.Kind {
		case EffectWorktree:
			res = EffectResult{Path: in.Effect.Params.Path, SHA: in.Effect.Params.Base}
		case EffectCommit:
			m.commits++
			res = EffectResult{SHA: fmt.Sprintf("c%d", m.commits)}
		case EffectGateMaterial:
			res = EffectResult{Digest: "dig-" + in.ID, Manifest: &blob.Ref{SHA256: "dig-" + in.ID, Size: 1}}
		case EffectGateCheck:
			res = EffectResult{SHA: in.Effect.Params.Head}
		case EffectFeedback:
			res = EffectResult{Digest: "fb-" + in.ID, Prompt: "fbp-" + in.ID}
		case EffectSnapshot:
			res = EffectResult{SHA: "snap-" + in.ID, Ref: "refs/jackstay/" + m.s.Run + "/failed/" + in.Effect.Params.Attempt}
		case EffectReset:
			res = EffectResult{SHA: in.Effect.Params.Head}
		default:
			m.t.Fatalf("unknown effect kind %q", in.Effect.Kind)
		}
		m.must(m.at(onEffect(dr(EventEffectSucceeded, EffectSucceeded{Result: res}), in.ID, e.Stage, e.Visit)))
	}
}

// failEffect fails the effect id.
func (m *sim) failEffect(id string, retryable bool) {
	m.t.Helper()
	e := m.s.Effects[id]
	m.must(m.at(onEffect(dr(EventEffectFailed, EffectFailed{Error: "boom", Retryable: retryable}), id, e.Stage, e.Visit)))
}

func (m *sim) attempt(id string) Attempt {
	m.t.Helper()
	a, ok := m.s.Attempts[id]
	if !ok {
		m.t.Fatalf("no attempt %s", id)
	}
	return a
}

func (m *sim) start(id string) {
	m.t.Helper()
	a := m.attempt(id)
	m.must(m.at(onAttempt(dr(EventAttemptStarted, AttemptStarted{ShimPID: 100 + a.N}), a.Stage, a.Visit, a.N)))
}

func (m *sim) exit(id string, code int) {
	m.t.Helper()
	a := m.attempt(id)
	m.must(m.at(onAttempt(dr(EventAttemptExited, AttemptExited{Code: code, Offset: 10,
		Stdout: &blob.Ref{SHA256: "out-" + id, Size: 10}}), a.Stage, a.Visit, a.N)))
}

func (m *sim) lose(id string) {
	m.t.Helper()
	a := m.attempt(id)
	m.must(m.at(onAttempt(dr(EventAttemptLost, AttemptLost{Reason: "reboot"}), a.Stage, a.Visit, a.N)))
}

// command appends a person's command outcome, as the handler will.
func (m *sim) command(typ string, data any) {
	m.t.Helper()
	m.cmds++
	m.must(m.at(journal.Draft{Type: typ, Actor: human, Cause: fmt.Sprintf("cmd:%d", m.cmds), Data: data}))
}

func (m *sim) decideGate(gate, choice, comment string) {
	m.t.Helper()
	g := m.s.Gates[gate]
	if err := CheckGateDecision(m.s, gate, choice, g.Subject.Digest); err != nil {
		m.t.Fatalf("CheckGateDecision(%s, %s): %v", gate, choice, err)
	}
	m.command(EventGateDecided, GateDecided{Gate: gate, Choice: choice, Seen: g.Subject.Digest, Comment: comment})
}

func (m *sim) cancel() {
	m.t.Helper()
	if err := CheckCancel(m.s); err != nil {
		m.t.Fatalf("CheckCancel: %v", err)
	}
	m.command(EventRunCancelRequested, RunCancelRequested{})
}

func (m *sim) retry(stage string) {
	m.t.Helper()
	if err := CheckRetry(m.s, stage); err != nil {
		m.t.Fatalf("CheckRetry(%q): %v", stage, err)
	}
	m.command(EventRunRetried, RunRetried{Stage: stage})
}

// passCommand starts the latest attempt of the current visit, exits it with
// code, and settles; with code 0 it also performs the commit.
func (m *sim) runAttempt(id string, code int) {
	m.t.Helper()
	m.start(id)
	m.exit(id, code)
	m.settle()
	if code == 0 {
		m.effects()
		m.settle()
	}
}

func (m *sim) wantTypes(want ...string) {
	m.t.Helper()
	got := m.types(0)
	if !slices.Equal(got, want) {
		m.t.Fatalf("journal types:\n got  %s\n want %s", strings.Join(got, " "), strings.Join(want, " "))
	}
}

func (m *sim) wantStatus(st Status) {
	m.t.Helper()
	if m.s.Status != st {
		m.t.Fatalf("status = %q, want %q (reason %q)", m.s.Status, st, m.s.Reason)
	}
}

// prepare settles the sim to the first stage's work: worktree made, stage
// entered.
func (m *sim) prepare() {
	m.t.Helper()
	m.settle()
	m.wantIntents("effect run.worktree")
	m.effects()
	m.settle()
}

func TestGoldenHappyPath(t *testing.T) {
	m := newSim(t, wfMain)
	m.prepare()
	m.wantIntents("start_attempt build.1.a1")
	in := Outbox(m.s)[0]
	wantSpec := AttemptSpec{Kind: AttemptKindCommand, Commands: []string{"make", "make test"}, Workdir: testWT,
		Timeout: m.s.Workflow.Stages[0].Timeout, Idempotent: true}
	if !reflect.DeepEqual(*in.Attempt, wantSpec) {
		t.Fatalf("spec = %+v, want %+v", *in.Attempt, wantSpec)
	}
	if in.Ref != (AttemptRef{Run: testRun, Stage: "build", Visit: 1, N: 1}) {
		t.Fatalf("ref = %+v", in.Ref)
	}
	m.start("build.1.a1")
	m.wantIntents("watch_attempt build.1.a1")
	m.exit("build.1.a1", 0)
	m.settle()
	m.wantIntents("effect build.1.commit")
	if e := Outbox(m.s)[0].Effect; e.Kind != EffectCommit || e.Params.InputCommit != testBase || e.Params.Message == "" {
		t.Fatalf("commit effect = %+v", e)
	}
	m.effects()
	m.settle()
	// The gate stage: material, then the gate.
	m.wantIntents("effect approve.1.material")
	mat := Outbox(m.s)[0].Effect
	if mat.Params.Base != testBase || mat.Params.Head != "c1" || !slices.Equal(mat.Params.Show, []string{"diff", "build"}) {
		t.Fatalf("material params = %+v", mat.Params)
	}
	if r := mat.Params.Results["build"]; r.Attempt != "build.1.a1" || r.Code != 0 || r.Stdout == nil {
		t.Fatalf("material results = %+v", mat.Params.Results)
	}
	m.effects()
	m.settle()
	g := m.s.Gates["approve.1"]
	if g.Status != GateStatusOpen || g.Kind != GateApproval || g.Subject.Digest != "dig-approve.1.material" ||
		!slices.Equal(g.Options, []string{ChoiceApprove, ChoiceReject}) || g.Expires != m.s.Workflow.Stages[1].Expires {
		t.Fatalf("gate = %+v", g)
	}
	if !m.s.Blocked() {
		t.Fatal("not blocked at an open gate")
	}
	m.decideGate("approve.1", ChoiceApprove, "")
	m.settle()
	m.wantIntents("effect approve.1.check")
	m.effects()
	m.settle()
	m.runAttempt("ship.1.a1", 0)
	m.wantStatus(StatusCompleted)
	if m.s.Head != "c2" {
		t.Errorf("head = %q, want c2", m.s.Head)
	}
	m.wantTypes(
		"run.created",
		"effect.requested", "effect.succeeded", // worktree
		"stage.entered", "attempt.requested", "attempt.started", "attempt.exited",
		"effect.requested", "effect.succeeded", "stage.succeeded", // build commit
		"stage.entered", "effect.requested", "effect.succeeded", "gate.opened",
		"gate.decided", "effect.requested", "effect.succeeded", "stage.succeeded", // approval check
		"stage.entered", "attempt.requested", "attempt.started", "attempt.exited",
		"effect.requested", "effect.succeeded", "stage.succeeded",
		"run.completed",
	)
	if len(Outbox(m.s)) != 0 || len(Decide(m.s, m.now.Add(time.Hour))) != 0 {
		t.Fatal("a completed run still has work")
	}
}

func TestGoldenLoopThenPass(t *testing.T) {
	m := newSim(t, wfLoop)
	m.prepare()
	m.runAttempt("implement.1.a1", 0)
	m.runAttempt("verify.1.a1", 1)
	// verify failed and looped back to implement.
	if m.s.Visits["implement"] != 2 || m.s.Loops["verify"] != 1 {
		t.Fatalf("visits=%v loops=%v", m.s.Visits, m.s.Loops)
	}
	last := m.recs[len(m.recs)-2] // stage.entered implement.2, then attempt.requested
	var se StageEntered
	mustDecode(t, last, &se)
	if last.Type != EventStageEntered || se.From == nil || se.From.Stage != "verify" || se.From.Visit != 1 || se.InputCommit != "c1" {
		t.Fatalf("loop record = %s %+v from=%+v", last.Type, se, se.From)
	}
	m.runAttempt("implement.2.a1", 0)
	m.runAttempt("verify.2.a1", 0)
	m.wantStatus(StatusCompleted)
	m.wantTypes(
		"run.created", "effect.requested", "effect.succeeded",
		"stage.entered", "attempt.requested", "attempt.started", "attempt.exited", "effect.requested", "effect.succeeded", "stage.succeeded",
		"stage.entered", "attempt.requested", "attempt.started", "attempt.exited", "stage.failed",
		"stage.entered", "attempt.requested", "attempt.started", "attempt.exited", "effect.requested", "effect.succeeded", "stage.succeeded",
		"stage.entered", "attempt.requested", "attempt.started", "attempt.exited", "effect.requested", "effect.succeeded", "stage.succeeded",
		"run.completed",
	)
}

func TestGoldenLoopsExhausted(t *testing.T) {
	m := newSim(t, wfLoop) // max_loops 2
	m.prepare()
	m.runAttempt("implement.1.a1", 0)
	m.runAttempt("verify.1.a1", 1)
	m.runAttempt("implement.2.a1", 0)
	m.runAttempt("verify.2.a1", 1)
	m.runAttempt("implement.3.a1", 0)
	m.runAttempt("verify.3.a1", 1)
	m.wantStatus(StatusFailed)
	if m.s.Loops["verify"] != 2 {
		t.Fatalf("loops = %v", m.s.Loops)
	}
	got := m.types(len(m.recs) - 4)
	want := []string{"attempt.started", "attempt.exited", "stage.failed", "run.failed"}
	if !slices.Equal(got, want) {
		t.Fatalf("tail = %v, want %v", got, want)
	}
	if len(Decide(m.s, m.now.Add(24*time.Hour))) != 0 {
		t.Fatal("a failed run does not rest")
	}
	if _, ok := NextWake(m.s); ok {
		t.Fatal("a failed run has a wake")
	}
}

func TestGoldenGateRejectLoopsBack(t *testing.T) {
	m := newSim(t, wfMain)
	m.prepare()
	m.runAttempt("build.1.a1", 0)
	m.effects()
	m.settle()
	m.decideGate("approve.1", ChoiceReject, "please fix the typo")
	m.settle()
	if m.s.Workflow.Stages[m.s.Stage].ID != "build" || m.s.Visit != 2 {
		t.Fatalf("stage=%d visit=%d", m.s.Stage, m.s.Visit)
	}
	entered := m.recs[len(m.recs)-2]
	var se StageEntered
	mustDecode(t, entered, &se)
	if se.From == nil || se.From.Stage != "approve" || se.From.Reason != "please fix the typo" {
		t.Fatalf("from = %+v", se.From)
	}
	// Rejections are not capped and not counted.
	if len(m.s.Loops) != 0 {
		t.Fatalf("loops = %v", m.s.Loops)
	}
	m.runAttempt("build.2.a1", 0)
	m.effects()
	m.settle()
	m.decideGate("approve.2", ChoiceReject, "again")
	m.settle()
	m.runAttempt("build.3.a1", 0)
	m.effects()
	m.settle()
	m.decideGate("approve.3", ChoiceApprove, "")
	m.settle()
	m.effects()
	m.settle()
	m.runAttempt("ship.1.a1", 0)
	m.wantStatus(StatusCompleted)
	got := strings.Join(m.types(0), " ")
	if n := strings.Count(got, "gate.decided stage.failed stage.entered"); n != 2 {
		t.Fatalf("want 2 rejections looping back, journal: %s", got)
	}
}

func TestGoldenRejectWithoutTargetFailsRun(t *testing.T) {
	m := newSim(t, `{"version":1,"stages":[{"id":"approve","type":"gate"}]}`)
	m.prepare()
	m.effects()
	m.settle()
	m.decideGate("approve.1", ChoiceReject, "no")
	m.settle()
	m.wantStatus(StatusFailed)
	m.wantTypes("run.created", "effect.requested", "effect.succeeded", "stage.entered",
		"effect.requested", "effect.succeeded", "gate.opened", "gate.decided", "stage.failed", "run.failed")
}

func TestGoldenCancelMidAttempt(t *testing.T) {
	m := newSim(t, wfMain)
	m.prepare()
	m.start("build.1.a1")
	m.cancel()
	m.settle()
	m.wantStatus(StatusCancelling)
	m.wantIntents("cancel_attempt build.1.a1", "watch_attempt build.1.a1")
	if in := Outbox(m.s)[0]; in.Reason != ReasonRunCancelled {
		t.Fatalf("cancel reason = %q", in.Reason)
	}
	m.now = m.now.Add(time.Second)
	m.exit("build.1.a1", 143)
	m.settle()
	m.wantStatus(StatusCancelled)
	m.wantTypes("run.created", "effect.requested", "effect.succeeded",
		"stage.entered", "attempt.requested", "attempt.started",
		"run.cancel_requested", "attempt.cancel_requested", "attempt.exited", "run.cancelled")
}

func TestGoldenCancelAtGateSupersedesIt(t *testing.T) {
	m := newSim(t, wfMain)
	m.prepare()
	m.runAttempt("build.1.a1", 0)
	m.effects()
	m.settle()
	m.cancel()
	m.settle()
	m.wantStatus(StatusCancelled)
	if g := m.s.Gates["approve.1"]; g.Status != GateStatusSuperseded {
		t.Fatalf("gate = %+v", g)
	}
	tail := m.types(len(m.recs) - 3)
	if !slices.Equal(tail, []string{"run.cancel_requested", "gate.superseded", "run.cancelled"}) {
		t.Fatalf("tail = %v", tail)
	}
}

func TestGoldenCancelWaitsForEffects(t *testing.T) {
	m := newSim(t, wfMain)
	m.settle() // worktree requested
	m.cancel()
	m.settle()
	m.wantStatus(StatusCancelling)
	m.wantIntents("effect run.worktree")
	m.effects()
	m.settle()
	m.wantStatus(StatusCancelled)
}

func TestGoldenLostIdempotentRetriedWithBackoff(t *testing.T) {
	m := newSim(t, wfMain)
	m.prepare()
	for i, wait := range []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute} {
		id := AttemptID("build", 1, i+1)
		m.start(id)
		m.lose(id)
		lostAt := m.head.TS
		m.settle()
		wake, ok := NextWake(m.s)
		if !ok || !wake.Equal(lostAt.Add(wait)) {
			t.Fatalf("after loss %d: wake = %v %v, want %v", i+1, wake, ok, lostAt.Add(wait))
		}
		m.now = lostAt.Add(wait - time.Millisecond)
		if ds := Decide(m.s, m.now); len(ds) != 0 {
			t.Fatalf("after loss %d: Decide before the backoff = %v", i+1, ds)
		}
		m.now = lostAt.Add(wait)
		m.settle()
		next := AttemptID("build", 1, i+2)
		if a := m.attempt(next); a.ResumeOf != id || a.Status != AttemptStatusRequested {
			t.Fatalf("attempt %s = %+v", next, a)
		}
	}
	// The fourth loss fails the run.
	m.start("build.1.a4")
	m.lose("build.1.a4")
	m.settle()
	m.wantStatus(StatusFailed)
	got := strings.Join(m.types(0), " ")
	want := "run.created effect.requested effect.succeeded stage.entered " +
		"attempt.requested attempt.started attempt.lost " +
		"attempt.requested attempt.started attempt.lost " +
		"attempt.requested attempt.started attempt.lost " +
		"attempt.requested attempt.started attempt.lost run.failed"
	if got != want {
		t.Fatalf("journal:\n got  %s\n want %s", got, want)
	}
	// A retry gives the stage a fresh visit.
	m.retry("")
	m.settle()
	m.wantIntents("start_attempt build.2.a1")
}

func TestGoldenLostRunOnceOpensAmbiguityGate(t *testing.T) {
	for _, tc := range []struct {
		choice string
		tail   []string
	}{
		{ChoiceSucceeded, []string{"gate.decided", "effect.requested", "effect.succeeded", "stage.succeeded", "run.completed"}},
		{ChoiceFailed, []string{"gate.decided", "stage.failed", "run.failed"}},
		{ChoiceRerun, []string{"gate.decided", "attempt.requested", "attempt.started", "attempt.exited", "effect.requested", "effect.succeeded", "stage.succeeded", "run.completed"}},
	} {
		t.Run(tc.choice, func(t *testing.T) {
			m := newSim(t, wfMain)
			m.prepare()
			m.runAttempt("build.1.a1", 0)
			m.effects()
			m.settle()
			m.decideGate("approve.1", ChoiceApprove, "")
			m.settle()
			m.effects()
			m.settle()
			m.start("ship.1.a1")
			m.lose("ship.1.a1")
			m.settle()
			g, ok := m.s.Gates["ship.1.a1"]
			if !ok || g.Kind != GateAmbiguous || g.Status != GateStatusOpen || g.Subject.Digest == "" ||
				!slices.Equal(g.Options, []string{ChoiceSucceeded, ChoiceFailed, ChoiceRerun}) {
				t.Fatalf("gate = %+v", g)
			}
			if !m.s.Blocked() {
				t.Fatal("not blocked")
			}
			// Once: nothing more until a person decides.
			m.now = m.now.Add(time.Hour)
			if ds := Decide(m.s, m.now); len(ds) != 0 {
				t.Fatalf("Decide = %v", ds)
			}
			m.decideGate("ship.1.a1", tc.choice, "")
			m.settle()
			m.effects()
			m.settle()
			if tc.choice == ChoiceRerun {
				m.runAttempt("ship.1.a2", 0)
			}
			got := m.types(len(m.recs) - len(tc.tail))
			if !slices.Equal(got, tc.tail) {
				t.Fatalf("tail = %v, want %v", got, tc.tail)
			}
		})
	}
}

func TestGoldenTimeout(t *testing.T) {
	m := newSim(t, wfMain) // build: timeout 10m
	m.prepare()
	m.start("build.1.a1")
	startedAt := m.head.TS
	m.settle()
	wake, ok := NextWake(m.s)
	if !ok || !wake.Equal(startedAt.Add(10*time.Minute)) {
		t.Fatalf("wake = %v %v", wake, ok)
	}
	m.now = wake.Add(-time.Nanosecond)
	if ds := Decide(m.s, m.now); len(ds) != 0 {
		t.Fatalf("Decide before the deadline = %v", ds)
	}
	m.now = wake
	m.settle()
	if a := m.attempt("build.1.a1"); a.Status != AttemptStatusCancelling || a.CancelReason != ReasonTimeout {
		t.Fatalf("attempt = %+v", a)
	}
	if _, ok := NextWake(m.s); ok {
		t.Fatal("a cancelling attempt still has a timeout wake")
	}
	m.wantIntents("cancel_attempt build.1.a1", "watch_attempt build.1.a1")
	m.exit("build.1.a1", 137)
	m.settle()
	m.wantStatus(StatusFailed)
	m.wantTypes("run.created", "effect.requested", "effect.succeeded", "stage.entered",
		"attempt.requested", "attempt.started", "attempt.cancel_requested", "attempt.exited",
		"stage.failed", "run.failed")
	var sf StageFailed
	mustDecode(t, m.recs[len(m.recs)-2], &sf)
	if sf.Class != ClassTimeout {
		t.Fatalf("class = %q", sf.Class)
	}
}

func TestGoldenGateExpiry(t *testing.T) {
	m := newSim(t, wfMain) // approve: expires 24h
	m.prepare()
	m.runAttempt("build.1.a1", 0)
	m.effects()
	m.settle()
	openedAt := m.head.TS
	wake, ok := NextWake(m.s)
	if !ok || !wake.Equal(openedAt.Add(24*time.Hour)) {
		t.Fatalf("wake = %v %v", wake, ok)
	}
	m.now = wake
	m.settle()
	m.wantStatus(StatusFailed)
	if m.s.Reason != "gate expired" {
		t.Fatalf("reason = %q", m.s.Reason)
	}
	tail := m.types(len(m.recs) - 2)
	if !slices.Equal(tail, []string{"gate.expired", "run.failed"}) {
		t.Fatalf("tail = %v", tail)
	}
	if err := CheckGateDecision(m.s, "approve.1", ChoiceApprove, "dig-approve.1.material"); err == nil {
		t.Fatal("a decision on an expired gate of a failed run was accepted")
	}
	// A retry re-enters the gate stage with a new visit and a new gate.
	m.retry("")
	m.settle()
	m.effects()
	m.settle()
	if g := m.s.Gates["approve.2"]; g.Status != GateStatusOpen {
		t.Fatalf("gate approve.2 = %+v", g)
	}
}

func TestGoldenRetryAfterFailed(t *testing.T) {
	m := newSim(t, wfLoop)
	m.prepare()
	m.runAttempt("implement.1.a1", 0)
	m.runAttempt("verify.1.a1", 1)
	m.runAttempt("implement.2.a1", 0)
	m.runAttempt("verify.2.a1", 1)
	m.runAttempt("implement.3.a1", 0)
	m.runAttempt("verify.3.a1", 1)
	m.wantStatus(StatusFailed)
	n := len(m.recs)
	m.retry("implement")
	m.settle()
	m.wantStatus(StatusRunning)
	var se StageEntered
	mustDecode(t, m.recs[n+1], &se)
	if m.recs[n+1].Type != EventStageEntered || m.recs[n+1].Stage != "implement" || m.recs[n+1].Visit != 4 ||
		se.From == nil || se.From.Stage != "verify" || se.From.Visit != 3 || se.From.Reason != "retried" {
		t.Fatalf("re-entry = %s %s.%d from %+v", m.recs[n+1].Type, m.recs[n+1].Stage, m.recs[n+1].Visit, se.From)
	}
	// Loops start again after a retry.
	if len(m.s.Loops) != 0 {
		t.Fatalf("loops = %v", m.s.Loops)
	}
	m.runAttempt("implement.4.a1", 0)
	m.runAttempt("verify.4.a1", 1)
	if m.s.Visits["implement"] != 5 {
		t.Fatalf("no loop after a retry: visits = %v", m.s.Visits)
	}
	m.runAttempt("implement.5.a1", 0)
	m.runAttempt("verify.5.a1", 0)
	m.wantStatus(StatusCompleted)
	got := m.types(n)
	if got[0] != EventRunRetried || got[1] != EventStageEntered {
		t.Fatalf("after retry: %v", got)
	}
}

func TestGoldenEmptyCommandStageSucceedsAtOnce(t *testing.T) {
	m := newSim(t, `{"version":1,"stages":[{"id":"ship","type":"command","run":[]}]}`)
	m.prepare()
	m.wantStatus(StatusCompleted)
	m.wantTypes("run.created", "effect.requested", "effect.succeeded", "stage.entered", "stage.succeeded", "run.completed")
}

func TestGoldenWorktreeFailure(t *testing.T) {
	m := newSim(t, wfMain)
	m.settle()
	m.failEffect(WorktreeEffectID, true)
	m.now = m.now.Add(2 * time.Second) // the backoff (see TestEffectRetryBackoff)
	m.settle()
	if e := m.s.Effects[WorktreeEffectID]; e.Status != EffectStatusRequested || e.Spec.Try != 2 {
		t.Fatalf("a retryable failure was not requested again: %+v", e)
	}
	m.failEffect(WorktreeEffectID, true)
	m.now = m.now.Add(10 * time.Second)
	m.settle()
	m.failEffect(WorktreeEffectID, true)
	m.settle()
	m.wantStatus(StatusFailed)
	m.wantTypes("run.created",
		"effect.requested", "effect.failed", "effect.requested", "effect.failed", "effect.requested", "effect.failed",
		"run.failed")
	// A retry prepares again.
	m.retry("")
	m.settle()
	m.wantStatus(StatusPreparing)
	if e := m.s.Effects[WorktreeEffectID]; e.Status != EffectStatusRequested || e.Spec.Try != 4 {
		t.Fatalf("worktree after retry = %+v", e)
	}
	m.effects()
	m.settle()
	m.wantIntents("start_attempt build.1.a1")
}

func TestGoldenCommitFailureFailsRun(t *testing.T) {
	m := newSim(t, wfMain)
	m.prepare()
	m.start("build.1.a1")
	m.exit("build.1.a1", 0)
	m.settle()
	m.failEffect("build.1.commit", false)
	m.settle()
	m.wantStatus(StatusFailed)
	if !strings.Contains(m.s.Reason, "build.1.commit") {
		t.Fatalf("reason = %q", m.s.Reason)
	}
	m.retry("")
	m.settle()
	m.wantIntents("start_attempt build.2.a1")
}

func TestDecideNothingWhileWaiting(t *testing.T) {
	m := newSim(t, wfMain)
	m.prepare()
	// Requested, not started: nothing to decide, however late.
	if ds := Decide(m.s, m.now.Add(48*time.Hour)); len(ds) != 0 {
		t.Fatalf("Decide = %v", ds)
	}
	if _, ok := NextWake(m.s); ok {
		t.Fatal("an attempt that has not started has a wake")
	}
}

func mustDecode(t *testing.T, r journal.Record, v any) {
	t.Helper()
	if err := json.Unmarshal(r.Data, v); err != nil {
		t.Fatalf("decode %s: %v", r.Type, err)
	}
}

func TestGoldenAmbiguousEffectFailsRun(t *testing.T) {
	m := newSim(t, wfMain)
	m.prepare()
	m.start("build.1.a1")
	m.exit("build.1.a1", 0)
	m.settle()
	m.must(m.at(onEffect(dr(EventEffectAmbiguous, EffectAmbiguous{Evidence: "index.lock held"}), "build.1.commit", "build", 1)))
	m.settle()
	m.wantStatus(StatusFailed)
	if !strings.Contains(m.s.Reason, "ambiguous") {
		t.Fatalf("reason = %q", m.s.Reason)
	}
}

func TestGoldenNonZeroExitWithoutOnFailFailsRun(t *testing.T) {
	m := newSim(t, wfMain)
	m.prepare()
	m.runAttempt("build.1.a1", 2)
	m.wantStatus(StatusFailed)
	tail := m.types(len(m.recs) - 2)
	if !slices.Equal(tail, []string{"stage.failed", "run.failed"}) {
		t.Fatalf("tail = %v", tail)
	}
	var sf StageFailed
	mustDecode(t, m.recs[len(m.recs)-2], &sf)
	if sf.Class != ClassExit || sf.Reason != "exit status 2" {
		t.Fatalf("stage.failed = %+v", sf)
	}
}

// An approval is bound to the head the gate showed: before the gate stage
// succeeds, a gate_check effect checks that the run branch is still there.
// If it moved (or the worktree holds more), the check fails as
// workspace_diverged and the run fails: the next stage never starts.
func TestGoldenApprovalChecksTheBranchTip(t *testing.T) {
	m := newSim(t, wfMain)
	m.prepare()
	m.runAttempt("build.1.a1", 0)
	m.effects()
	m.settle()
	m.decideGate("approve.1", ChoiceApprove, "")
	m.settle()
	m.wantIntents("effect approve.1.check")
	e := Outbox(m.s)[0].Effect
	if e.Kind != EffectGateCheck || e.Params.Branch != testBranch || e.Params.Head != "c1" {
		t.Fatalf("check effect = %+v", e)
	}
	if _, ok := m.s.Attempts["ship.1.a1"]; ok || m.s.Phase != PhaseActive {
		t.Fatal("the stage after the gate started before the check")
	}
	e2 := m.s.Effects["approve.1.check"]
	m.must(m.at(onEffect(dr(EventEffectFailed, EffectFailed{Error: "workspace_diverged: the run branch moved"}), "approve.1.check", e2.Stage, e2.Visit)))
	m.settle()
	m.wantStatus(StatusFailed)
	if !strings.Contains(m.s.Reason, "workspace_diverged") {
		t.Fatalf("reason %q", m.s.Reason)
	}
	if _, ok := m.s.Attempts["ship.1.a1"]; ok {
		t.Fatal("ship ran after a failed approval check")
	}
}

// A command whose exit is reported only after its stage timeout passed (the
// supervisor waits while a descendant holds child.lock) has its timeout
// applied: the deadline still fires while the end is unreported, and an
// idempotent stage then fails as timed out even if the exit was 0. A
// run-once stage that exits 0 did its work, and succeeds.
func TestGoldenTimeoutAppliesToALateExit(t *testing.T) {
	for _, tc := range []struct {
		wf, id string
		want   Phase
	}{
		{wfMain, "build.1.a1", PhaseFailed},
		{`{"version": 1, "stages": [{"id": "ship", "type": "command", "run": ["deploy"], "idempotent": false, "timeout": "10m"}]}`,
			"ship.1.a1", PhaseSucceeded},
	} {
		t.Run(tc.id, func(t *testing.T) {
			m := newSim(t, tc.wf)
			m.prepare()
			m.start(tc.id)
			m.settle()
			wake, _ := NextWake(m.s)
			m.now = wake
			m.settle()
			if a := m.attempt(tc.id); a.Status != AttemptStatusCancelling || a.CancelReason != ReasonTimeout {
				t.Fatalf("attempt = %+v", a)
			}
			m.exit(tc.id, 0)
			m.settle()
			m.effects()
			m.settle()
			if tc.want == PhaseFailed {
				m.wantStatus(StatusFailed)
				if m.s.FailClass != ClassTimeout {
					t.Fatalf("class %q", m.s.FailClass)
				}
				return
			}
			m.wantStatus(StatusCompleted)
		})
	}
}
