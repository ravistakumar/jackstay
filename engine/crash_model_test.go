package engine_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/engine/enginetest"
	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/id"
	"github.com/ravistakumar/jackstay/internal/journal"
)

// wfCrash: implement (an agent: its first attempt binds its session and is
// lost, so it is resumed after 10 s in that session; the resumed attempt
// asks a question and exits, so it parks until a person answers; the
// answer resumes the session, and that attempt leaves a note, spools a bad
// file, writes an artifact and completes), then verify, which fails
// once and loops back to implement, then passes; then a gate a person
// approves; then ship, which keeps the run open for a while after the
// decision (so a redelivered decision reaches the run's actor).
const wfCrash = `{"version": 1, "agents": {"bot": {"runner": "fake", "scripts": "fake"}}, "stages": [
  {"id": "implement", "type": "agent", "agent": "bot", "access": "write", "prompt": "builtin:implement", "produces": ["plan"]},
  {"id": "verify", "type": "command", "run": ["verify"], "on_fail": "implement", "max_loops": 2},
  {"id": "approve", "type": "gate", "show": ["diff", "verify"]},
  {"id": "ship", "type": "command", "run": ["ship"]}
]}`

// crashOutcome is what one run of the crash scenario left behind.
type crashOutcome struct {
	crashes     int
	redelivered int
	epochs      uint64
	writes      int
	recs        []journal.Record
	sealed      bool
	performs    map[string]int
	maxDo       map[string]int // per run/effect#try: most Do calls at once
	maxFollow   map[string]int // per attempt: most StartAttempt/Reattach calls at once
	doCalls     map[string]int
	starts      map[string]int
	replies     map[string][]engine.Reply // per command ID, every reply it got
	logs        []string
}

// crashMode says how a crash point is reached.
type crashMode struct {
	// durable: the crashing write is kept (the process died after its
	// fsync) rather than lost (it died before).
	durable bool
	// linger: the world goes on for a while before the engine is reopened,
	// so attempts finish while no engine runs.
	linger bool
}

// runCrashScenario plays the scenario with the store going down at its
// crashAt-th write (0: never). On a crash it drops the engine, lets the
// world go on for a while if mode.linger, restarts the store in a new epoch
// and opens a new engine, then resubmits every command whose Submit failed
// (an inbox file that was never unlinked). Every observation is delivered
// twice.
func runCrashScenario(t *testing.T, crashAt int, mode crashMode) crashOutcome {
	var out crashOutcome
	synctest.Test(t, func(t *testing.T) {
		store := enginetest.NewMemStore()
		sup := enginetest.NewFakeSupervisor()
		sup.DeliverTwice(true)
		works := enginetest.Script{Progress: 1, Delay: time.Second, BindSession: true, TurnEnded: "ok", Tools: []engine.Observation{
			{Tool: "jackstay_note", Args: json.RawMessage(`{"text":"one"}`)}, {Reason: "not a valid request"},
			{Tool: "jackstay_artifact_write", Args: json.RawMessage(`{"name":"plan"}`), ContentBlob: &blob.Ref{SHA256: "d-plan", Size: 4}},
			{Tool: "jackstay_complete", Args: json.RawMessage(`{"status":"done","summary":"implemented"}`)},
		}}
		asks := enginetest.Script{Delay: time.Second, BindSession: true, TurnEnded: "ok", Tools: []engine.Observation{
			{Tool: "jackstay_ask_human", Args: json.RawMessage(`{"question":"A or B?","options":["A","B"],"wait_seconds":0}`)},
		}}
		sup.Script("implement", enginetest.Script{PerStart: []enginetest.Script{
			{Progress: 1, Delay: time.Second, BindSession: true, Lose: true}, asks, works}})
		sup.Script("verify", enginetest.Script{Progress: 2, Delay: 2 * time.Second, Codes: []int{1, 0}})
		sup.Script("ship", enginetest.Script{Delay: 3 * time.Second})
		fx := enginetest.NewFakeEffects()
		fx.SetDoDelay(100 * time.Millisecond) // widens the window for a duplicate dispatch
		opt := engine.Options{Store: store, Supervisor: sup, Effects: fx,
			Logf: func(f string, a ...any) { out.logs = append(out.logs, fmt.Sprintf(f, a...)) }}
		switch {
		case crashAt > 0 && mode.durable:
			store.CrashAfter(crashAt)
		case crashAt > 0:
			store.CrashBefore(crashAt)
		}
		eng, err := engine.Open(context.Background(), opt)
		if err != nil {
			t.Fatal(err)
		}

		create := createCommand(t, wfCrash)
		run, _ := engine.RunIDFor(create.ID)
		approveID, answerID := id.New("cmd"), id.New("cmd")
		out.replies = map[string][]engine.Reply{}
		var unanswered []engine.Command
		submit := func(c engine.Command) {
			r, err := eng.Submit(context.Background(), c)
			if err != nil {
				unanswered = append(unanswered, c)
				return
			}
			out.replies[c.ID] = append(out.replies[c.ID], r)
		}

		submit(create)
		for range 500 {
			synctest.Wait()
			if store.Down() {
				eng.Close()
				out.crashes++
				if mode.linger {
					time.Sleep(5 * time.Second) // attempts finish while no engine runs
				}
				store.Restart()
				if eng, err = engine.Open(context.Background(), opt); err != nil {
					t.Fatal(err)
				}
				// Redeliver what was never answered, before anything else.
				again := unanswered
				unanswered = nil
				for _, c := range again {
					submit(c)
				}
				out.redelivered += len(again)
				continue
			}
			if store.Sealed(run) {
				break
			}
			s, ok := eng.State(run)
			if !ok {
				submit(create)
				continue
			}
			// The person answers once the asking attempt has parked.
			if g, ok := s.Gates["implement.1.q1"]; ok && g.Status == engine.GateStatusOpen && s.Attempts["implement.1.a2"].Gate != "" {
				submit(engine.Command{ID: answerID, Type: engine.CmdGateDecide, Run: run, Actor: person,
					Args: mustJSON(engine.GateDecideArgs{Gate: "implement.1.q1", Choice: "B", Seen: g.Subject.Digest})})
				continue
			}
			if g, ok := s.Gates["approve.1"]; ok && g.Status == engine.GateStatusOpen {
				submit(engine.Command{ID: approveID, Type: engine.CmdGateDecide, Run: run, Actor: person,
					Args: mustJSON(engine.GateDecideArgs{Gate: "approve.1", Choice: "approve", Seen: g.Subject.Digest})})
				continue
			}
			time.Sleep(time.Second)
		}
		// Both commands once more, as redelivered inbox files: same answers.
		submit(create)
		if store.Sealed(run) {
			submit(engine.Command{ID: approveID, Type: engine.CmdGateDecide, Run: run, Actor: person,
				Args: mustJSON(engine.GateDecideArgs{Gate: "approve.1", Choice: "approve", Seen: "whatever"})})
		}
		eng.Close()
		sup.Close()
		out.epochs = store.Epoch()
		out.writes = store.Writes()
		out.recs = store.Records(run)
		out.sealed = store.Sealed(run)
		out.performs = fx.AllPerforms()
		out.starts = sup.AllStarts()
		out.maxDo = fx.MaxConcurrentDo()
		out.maxFollow = sup.MaxConcurrentFollows()
		out.doCalls = fx.DoCalls()
	})
	return out
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// checkCrashOutcome asserts the exactly-once guarantees.
func checkCrashOutcome(t *testing.T, o crashOutcome) {
	t.Helper()
	fail := func(format string, args ...any) {
		t.Helper()
		t.Fatalf(format+"\nlogs:\n%s\njournal: %s", append(args, strings.Join(o.logs, "\n"), typesOf(o.recs))...)
	}
	if !o.sealed || len(o.recs) == 0 || o.recs[len(o.recs)-1].Type != engine.EventRunCompleted {
		fail("the run did not complete and seal")
	}
	// The journal replays from scratch.
	var s engine.RunState
	for _, r := range o.recs {
		var err error
		if s, err = engine.Evolve(s, r); err != nil {
			fail("replay: %v", err)
		}
	}
	if s.Status != engine.StatusCompleted || s.Visits["implement"] != 2 || s.Visits["verify"] != 2 {
		fail("replayed state: status %s visits %v", s.Status, s.Visits)
	}
	// Each effect performed exactly once.
	wantEffects := []string{"run.worktree", "implement.1.commit", "implement.2.feedback", "implement.2.commit", "verify.2.commit", "approve.1.material", "approve.1.check", "ship.1.commit"}
	if len(o.performs) != len(wantEffects) {
		fail("performs = %v", o.performs)
	}
	for _, e := range wantEffects {
		if n := o.performs[s.Run+"/"+e]; n != 1 {
			fail("effect %s performed %d times (%v)", e, n, o.performs)
		}
	}
	// Each attempt started at most once.
	for ref, n := range o.starts {
		if n > 1 {
			fail("attempt %s started %d times", ref, n)
		}
	}
	// Never two dispatches of one intent at once.
	for k, n := range o.maxDo {
		if n > 1 {
			fail("effect %s had %d Do calls at once", k, n)
		}
	}
	for k, n := range o.maxFollow {
		if n > 1 {
			fail("attempt %s had %d start/watch calls at once", k, n)
		}
	}
	if len(o.maxDo) == 0 || len(o.maxFollow) == 0 {
		fail("no dispatch was counted")
	}
	// Every tool call the implement attempts spooled is journaled exactly
	// once, in order, and answered exactly once, before the attempt's
	// exit; its session, note, artifact and completion are journaled once.
	tools := map[string][]uint64{}
	answers := map[string][]uint64{}
	once := map[string]int{}
	for _, r := range o.recs {
		id := engine.AttemptID(r.Stage, r.Visit, r.Attempt)
		switch r.Type {
		case engine.EventAttemptToolRequested:
			var d engine.AttemptToolRequested
			json.Unmarshal(r.Data, &d)
			tools[id] = append(tools[id], d.OutSeq)
		case engine.EventAttemptToolAnswered:
			var d engine.AttemptToolAnswered
			json.Unmarshal(r.Data, &d)
			answers[id] = append(answers[id], d.OutSeq)
		case engine.EventAttemptSessionBound, engine.EventNoteAdded, engine.EventArtifactRecorded, engine.EventAttemptCompleted:
			once[id+" "+r.Type]++
		case engine.EventAttemptParked, engine.EventGateDecided:
			once[id+" "+r.Type]++
		case engine.EventAttemptExited:
			switch {
			case id == "implement.1.a2":
				// It asked and exited: the question was answered after.
				if fmt.Sprint(tools[id]) != "[1]" || len(answers[id]) != 0 {
					fail("attempt %s exited with tool requests %v and answers %v, want [1] and none", id, tools[id], answers[id])
				}
			case r.Stage == "implement" && (fmt.Sprint(tools[id]) != "[1 2 3 4]" || fmt.Sprint(answers[id]) != "[1 2 3 4]"):
				fail("attempt %s exited with tool requests %v and answers %v, want [1 2 3 4]", id, tools[id], answers[id])
			}
		}
	}
	if len(tools) != 3 {
		fail("tool requests %v, want three implement attempts", tools)
	}
	// The sessions of four attempts; note, artifact and completion in two;
	// the question's park, and the two gates' decisions.
	if len(once) != 13 {
		fail("agent records %v, want 13 kinds", once)
	}
	// The lost attempt is resumed once, in its own session, after one
	// journaled wait; the parked one once, with the answer, at once.
	var retries []journal.Record
	for _, r := range o.recs {
		if r.Type == engine.EventAttemptRetryScheduled {
			retries = append(retries, r)
		}
	}
	a1, a2, a3 := s.Attempts["implement.1.a1"], s.Attempts["implement.1.a2"], s.Attempts["implement.1.a3"]
	if len(retries) != 2 || a1.Status != engine.AttemptStatusLost || a1.Retry == nil || a1.NativeSession == "" ||
		!a2.Spec.Resume || a2.Spec.Session != a1.NativeSession || a2.ResumeOf != a1.ID || a2.RequestedAt.Before(a1.Retry.At) {
		fail("resume: %d retry_scheduled; a1 %+v; a2 %+v", len(retries), a1, a2)
	}
	if a2.Gate != "implement.1.q1" || a2.Retry == nil || a2.Retry.Mode != engine.RetryAnswer ||
		!a3.Spec.Resume || a3.Spec.Session != a1.NativeSession || a3.ResumeOf != a2.ID {
		fail("answer resume: a2 %+v; a3 %+v", a2, a3)
	}
	if g := s.Gates["implement.1.q1"]; g.Status != engine.GateStatusDecided || g.Choice != "B" {
		fail("question %+v", g)
	}
	if _, ok := s.Attempts["implement.1.a4"]; ok {
		fail("implement.1 has a fourth attempt")
	}
	for k, n := range once {
		if n != 1 {
			fail("%s journaled %d times", k, n)
		}
	}
	// Causes are unique.
	causes := map[string]int{}
	for _, r := range o.recs {
		if r.Cause != "" {
			causes[r.Cause]++
		}
	}
	for c, n := range causes {
		if n != 1 {
			fail("cause %s appears %d times", c, n)
		}
	}
	// run.recovered at most once per epoch, as each epoch's first record.
	seen := map[uint64]bool{}
	var prevEpoch uint64
	for _, r := range o.recs {
		if r.Epoch != prevEpoch && prevEpoch != 0 && r.Type != engine.EventRunRecovered {
			fail("the first record of epoch %d is %s, not run.recovered", r.Epoch, r.Type)
		}
		prevEpoch = r.Epoch
		if r.Type == engine.EventRunRecovered {
			if seen[r.Epoch] {
				fail("two run.recovered in epoch %d", r.Epoch)
			}
			seen[r.Epoch] = true
		}
	}
	// Every answer to a command is the same.
	for cmd, rs := range o.replies {
		for _, r := range rs[1:] {
			if !reflect.DeepEqual(r, rs[0]) {
				fail("command %s answered %+v and %+v", cmd, rs[0], r)
			}
		}
		if !rs[0].OK {
			fail("command %s rejected: %+v", cmd, rs[0].Error)
		}
	}
}

func typesOf(recs []journal.Record) string {
	var ts []string
	for _, r := range recs {
		ts = append(ts, r.Type)
	}
	return strings.Join(ts, " ")
}

// TestModelCrash is the model crash test: for every write k the scenario
// makes, the store goes down right after write k is durable (its caller
// sees a failure), the engine is dropped and reopened in a new epoch, and
// the run must still complete with every side effect done exactly once.
func TestModelCrash(t *testing.T) {
	base := runCrashScenario(t, 0, crashMode{})
	checkCrashOutcome(t, base)
	if base.crashes != 0 {
		t.Fatalf("crashes without a crash point: %d", base.crashes)
	}
	total := base.writes
	t.Logf("the scenario makes %d writes", total)
	if total < 20 {
		t.Fatalf("only %d writes: the scenario is not exercising much", total)
	}
	var reconciled, redelivered, recovered int
	for k := 1; k <= total; k++ {
		for _, mode := range []crashMode{{false, false}, {false, true}, {true, false}, {true, true}} {
			t.Run(fmt.Sprintf("k=%d/durable=%v/linger=%v", k, mode.durable, mode.linger), func(t *testing.T) {
				o := runCrashScenario(t, k, mode)
				if o.crashes != 1 {
					t.Fatalf("crashes = %d, want 1", o.crashes)
				}
				checkCrashOutcome(t, o)
				redelivered += o.redelivered
				for _, r := range o.recs {
					switch r.Type {
					case engine.EventEffectSucceeded:
						var d engine.EffectSucceeded
						json.Unmarshal(r.Data, &d)
						if d.Reconciled {
							reconciled++
						}
					case engine.EventRunRecovered:
						recovered++
					}
				}
			})
		}
	}
	// The crash points must have exercised the paths that make recovery
	// hard: an effect done but not journaled (found by reconciling), a
	// command answered by its journaled outcome, a reopened run.
	t.Logf("reconciled effects %d, redelivered commands %d, recovered runs %d", reconciled, redelivered, recovered)
	if reconciled == 0 || redelivered == 0 || recovered == 0 {
		t.Fatal("the crash points never exercised reconciling, redelivery or recovery")
	}
}
