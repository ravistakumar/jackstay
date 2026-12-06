package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/engine/enginetest"
	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/id"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/workflow"
)

// wfE2E is command → gate → command.
const wfE2E = `{"version": 1, "stages": [
  {"id": "build", "type": "command", "run": ["build"], "timeout": "10m"},
  {"id": "approve", "type": "gate", "show": ["diff", "build"], "on_reject": "build", "expires": "1h"},
  {"id": "ship", "type": "command", "run": ["ship"]}
]}`

var person = journal.Actor{Kind: "human", Principal: "uid:501", Auth: "file-owner"}

// harness is an engine over the in-memory fakes. The fakes outlive the
// engine, so a test can drop it ("crash") and open another.
type harness struct {
	t     *testing.T
	store *enginetest.MemStore
	sup   *enginetest.FakeSupervisor
	fx    *enginetest.FakeEffects
	eng   *engine.Engine
	opt   engine.Options
}

func newHarness(t *testing.T) *harness {
	h := &harness{
		t:     t,
		store: enginetest.NewMemStore(),
		sup:   enginetest.NewFakeSupervisor(),
		fx:    enginetest.NewFakeEffects(),
	}
	h.opt = engine.Options{Store: h.store, Supervisor: h.sup, Effects: h.fx, Logf: t.Logf}
	return h
}

func (h *harness) open() {
	h.t.Helper()
	eng, err := engine.Open(context.Background(), h.opt)
	if err != nil {
		h.t.Fatalf("Open: %v", err)
	}
	h.eng = eng
}

// crash drops the engine without any orderly stop of the runs.
func (h *harness) crash() {
	h.t.Helper()
	if err := h.eng.Close(); err != nil {
		h.t.Fatalf("Close: %v", err)
	}
}

// done closes everything the harness started.
func (h *harness) done() {
	h.eng.Close()
	h.sup.Close()
}

func (h *harness) submit(c engine.Command) engine.Reply {
	h.t.Helper()
	r, err := h.eng.Submit(context.Background(), c)
	if err != nil {
		h.t.Fatalf("Submit(%s): %v", c.Type, err)
	}
	if r.ID != c.ID {
		h.t.Fatalf("Reply.ID = %q, want %q", r.ID, c.ID)
	}
	return r
}

func (h *harness) state(run string) engine.RunState {
	h.t.Helper()
	s, ok := h.eng.State(run)
	if !ok {
		h.t.Fatalf("no run %s", run)
	}
	return s
}

func (h *harness) types(run string) []string {
	var out []string
	for _, r := range h.store.Records(run) {
		out = append(out, r.Type)
	}
	return out
}

func (h *harness) ofType(run, typ string) []journal.Record {
	var out []journal.Record
	for _, r := range h.store.Records(run) {
		if r.Type == typ {
			out = append(out, r)
		}
	}
	return out
}

func createCommand(t *testing.T, src string) engine.Command {
	t.Helper()
	wf, err := workflow.Parse("workflow.json", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	// Agent stages get the fake runner, and pretend digests for their
	// prompts and for one script per stage.
	var files, runners map[string]string
	for _, st := range wf.Stages {
		if st.Type != workflow.TypeAgent {
			continue
		}
		if files == nil {
			files, runners = map[string]string{}, map[string]string{}
		}
		runners[st.Agent] = workflow.RunnerFake
		files[st.Prompt] = "prompt-" + st.ID
		files[wf.Agents[st.Agent].Scripts+"/"+st.ID+".json"] = "script-" + st.ID
	}
	args, err := json.Marshal(engine.RunCreated{
		Files:          files,
		Runners:        runners,
		Workflow:       wf,
		WorkflowDigest: workflow.Digest([]byte(src)),
		WorkflowBlob:   blob.Ref{SHA256: workflow.Digest([]byte(src)), Size: int64(len(src))},
		Repo:           "/repo",
		BaseCommit:     "base0000",
		Branch:         "jackstay/test",
		Worktree:       "/wt/test",
		Intent:         "do the thing",
	})
	if err != nil {
		t.Fatal(err)
	}
	return engine.Command{ID: id.New("cmd"), Type: engine.CmdRunCreate, Args: args, Actor: person}
}

func command(run, typ string, args any) engine.Command {
	b, _ := json.Marshal(args)
	return engine.Command{ID: id.New("cmd"), Type: typ, Run: run, Args: b, Actor: person}
}

func (h *harness) create(src string) string {
	h.t.Helper()
	c := createCommand(h.t, src)
	r := h.submit(c)
	if !r.OK {
		h.t.Fatalf("run.create rejected: %+v", r.Error)
	}
	run, _ := engine.RunIDFor(c.ID)
	return run
}

func wantOK(t *testing.T, r engine.Reply) {
	t.Helper()
	if !r.OK {
		t.Fatalf("command rejected: %+v", r.Error)
	}
}

func wantRejected(t *testing.T, r engine.Reply, code string) {
	t.Helper()
	if r.OK || r.Error == nil || r.Error.Code != code {
		t.Fatalf("reply = %+v (error %+v), want rejected with %s", r, r.Error, code)
	}
}

// replay folds a journal from scratch and fails unless every record is
// accepted.
func replay(t *testing.T, recs []journal.Record) engine.RunState {
	t.Helper()
	var s engine.RunState
	for _, r := range recs {
		var err error
		if s, err = engine.Evolve(s, r); err != nil {
			t.Fatalf("replaying the journal: %v", err)
		}
	}
	return s
}

func TestEndToEndGateApproval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.open()
		defer h.done()
		create := createCommand(t, wfE2E)
		first := h.submit(create)
		wantOK(t, first)
		run, _ := engine.RunIDFor(create.ID)
		synctest.Wait()

		s := h.state(run)
		g, ok := s.Gates["approve.1"]
		if !ok || g.Status != engine.GateStatusOpen {
			t.Fatalf("gate approve.1 = %+v; journal %v", g, h.types(run))
		}

		// A decision on something other than what the gate shows is
		// journaled as a rejection in the run.
		stale := h.submit(command(run, engine.CmdGateDecide, engine.GateDecideArgs{Gate: "approve.1", Choice: "approve", Seen: "nope"}))
		wantRejected(t, stale, "stale_subject")
		if n := len(h.ofType(run, engine.EventCommandRejected)); n != 1 {
			t.Fatalf("command.rejected records = %d", n)
		}

		approve := command(run, engine.CmdGateDecide, engine.GateDecideArgs{Gate: "approve.1", Choice: "approve", Seen: g.Subject.Digest})
		r1 := h.submit(approve)
		wantOK(t, r1)
		synctest.Wait()
		if !h.store.Sealed(run) {
			t.Fatalf("run not sealed; journal %v", h.types(run))
		}
		s = h.state(run)
		if s.Status != engine.StatusCompleted {
			t.Fatalf("status = %s", s.Status)
		}

		// Submitted again (a redelivered inbox file), each command gets the
		// same answer and nothing is appended.
		n := len(h.store.Records(run))
		for _, c := range []struct {
			c    engine.Command
			want engine.Reply
		}{{approve, r1}, {create, first}} {
			if again := h.submit(c.c); !reflect.DeepEqual(again, c.want) {
				t.Fatalf("again: %+v, first: %+v", again, c.want)
			}
		}
		if len(h.store.Records(run)) != n {
			t.Fatal("a repeated command appended a record")
		}
		causes := map[string]int{}
		for _, r := range h.store.Records(run) {
			if r.Cause != "" {
				causes[r.Cause]++
			}
		}
		for c, k := range causes {
			if k != 1 {
				t.Fatalf("cause %s appears %d times", c, k)
			}
		}
		replay(t, h.store.Records(run))

		// A gate.decided is followed by a ledger anchor.
		anchored := 0
		for _, r := range h.store.LedgerRecords() {
			if r.Type == journal.TypeRunAnchored {
				anchored++
			}
		}
		if anchored != 1 {
			t.Fatalf("run.anchored records = %d, want 1", anchored)
		}
	})
}

func TestCancelWhileAttemptHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.sup.Script("build", enginetest.Script{Hang: true})
		h.open()
		defer h.done()
		run := h.create(wfE2E)
		synctest.Wait()
		if a := h.state(run).Attempts["build.1.a1"]; a.Status != engine.AttemptStatusRunning {
			t.Fatalf("attempt = %+v", a)
		}
		wantOK(t, h.submit(command(run, engine.CmdRunCancel, engine.CancelArgs{Reason: "changed my mind"})))
		synctest.Wait()
		if !h.store.Sealed(run) || h.state(run).Status != engine.StatusCancelled {
			t.Fatalf("journal %v", h.types(run))
		}
		ex := h.ofType(run, engine.EventAttemptExited)
		if len(h.ofType(run, engine.EventAttemptCancelRequested)) != 1 || len(ex) != 1 {
			t.Fatalf("journal %v", h.types(run))
		}
		var d engine.AttemptExited
		json.Unmarshal(ex[0].Data, &d)
		if d.Signal != "SIGTERM" {
			t.Fatalf("exit = %+v", d)
		}
		// Cancelling a cancelled (sealed) run is rejected in the ledger.
		r := h.submit(command(run, engine.CmdRunCancel, engine.CancelArgs{}))
		wantRejected(t, r, "run_sealed")
	})
}

// A run cancelled before its attempt could start ends cancelled: the
// supervisor reports the never-started attempt lost.
func TestCancelBeforeStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.open()
		defer h.done()
		run := h.create(wfE2E)
		// Submit right away: the actor handles the cancel in its first
		// rounds, possibly before the start is dispatched.
		wantOK(t, h.submit(command(run, engine.CmdRunCancel, engine.CancelArgs{})))
		synctest.Wait()
		if s := h.state(run); s.Status != engine.StatusCancelled {
			t.Fatalf("status %s; journal %v", s.Status, h.types(run))
		}
		replay(t, h.store.Records(run))
	})
}

func TestRunRecoveredOncePerEpoch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.sup.Script("build", enginetest.Script{Hang: true})
		h.open()
		defer h.done()
		run := h.create(wfE2E)
		synctest.Wait()
		if n := len(h.ofType(run, engine.EventRunRecovered)); n != 0 {
			t.Fatalf("run.recovered in the creating epoch: %d", n)
		}
		for epoch := uint64(2); epoch <= 3; epoch++ {
			h.crash()
			h.store.Restart()
			h.open()
			synctest.Wait()
			// Reopening within the same epoch adds nothing.
			h.crash()
			h.open()
			synctest.Wait()
			rec := h.ofType(run, engine.EventRunRecovered)
			if len(rec) != int(epoch-1) {
				t.Fatalf("epoch %d: run.recovered records = %d", epoch, len(rec))
			}
			var d engine.RunRecovered
			json.Unmarshal(rec[len(rec)-1].Data, &d)
			if d.Epoch != epoch || rec[len(rec)-1].Epoch != epoch || d.LedgerSeq == 0 || d.LedgerHash == "" {
				t.Fatalf("run.recovered = %+v in epoch %d", d, rec[len(rec)-1].Epoch)
			}
		}
		// The hanging attempt was started once and reattached since.
		if n := h.sup.Starts(engine.AttemptRef{Run: run, Stage: "build", Visit: 1, N: 1}); n != 1 {
			t.Fatalf("starts = %d", n)
		}
		if a := h.state(run).Attempts["build.1.a1"]; a.Status != engine.AttemptStatusRunning {
			t.Fatalf("attempt = %+v", a)
		}
	})
}

// The attempt's timeout counts from the journaled attempt.started, so a
// restart in the middle does not restart the clock.
func TestTimeoutSurvivesRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.sup.Script("build", enginetest.Script{Hang: true})
		h.open()
		defer h.done()
		run := h.create(wfE2E) // build: timeout 10m
		synctest.Wait()
		started := h.ofType(run, engine.EventAttemptStarted)
		if len(started) != 1 {
			t.Fatalf("journal %v", h.types(run))
		}
		time.Sleep(4 * time.Minute)
		h.crash()
		h.store.Restart()
		h.open()
		time.Sleep(6*time.Minute - time.Second)
		synctest.Wait()
		if n := len(h.ofType(run, engine.EventAttemptCancelRequested)); n != 0 {
			t.Fatal("cancelled before the timeout")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		cr := h.ofType(run, engine.EventAttemptCancelRequested)
		if len(cr) != 1 || !cr[0].TS.Equal(started[0].TS.Add(10*time.Minute)) {
			t.Fatalf("cancel_requested = %v, want one at %s", cr, started[0].TS.Add(10*time.Minute))
		}
		s := h.state(run)
		if s.Status != engine.StatusFailed || s.FailClass != engine.ClassTimeout {
			t.Fatalf("status %s class %s; journal %v", s.Status, s.FailClass, h.types(run))
		}
	})
}

// A gate's expiry counts from the journaled gate.opened, across a restart.
func TestGateExpirySurvivesRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.open()
		defer h.done()
		run := h.create(wfE2E) // approve: expires 1h
		synctest.Wait()
		opened := h.ofType(run, engine.EventGateOpened)
		if len(opened) != 1 {
			t.Fatalf("journal %v", h.types(run))
		}
		time.Sleep(30 * time.Minute)
		h.crash()
		h.store.Restart()
		h.open()
		time.Sleep(30 * time.Minute)
		synctest.Wait()
		ex := h.ofType(run, engine.EventGateExpired)
		if len(ex) != 1 || !ex[0].TS.Equal(opened[0].TS.Add(time.Hour)) {
			t.Fatalf("gate.expired = %v, want one at %s", ex, opened[0].TS.Add(time.Hour))
		}
		if s := h.state(run); s.Status != engine.StatusFailed {
			t.Fatalf("status = %s", s.Status)
		}
	})
}

// A decision that arrives after the gate's deadline, before the timer has
// fired, finds the gate expired: Decide runs before the command.
func TestOverdueGateExpiresBeforeDecision(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		var skew time.Duration
		h.opt.Now = func() time.Time { return time.Now().Add(skew) }
		h.open()
		defer h.done()
		run := h.create(wfE2E)
		synctest.Wait()
		g := h.state(run).Gates["approve.1"]
		skew = 2 * time.Hour
		r := h.submit(command(run, engine.CmdGateDecide, engine.GateDecideArgs{Gate: "approve.1", Choice: "approve", Seen: g.Subject.Digest}))
		wantRejected(t, r, "expired")
		types := h.types(run)
		if i, j := slices.Index(types, engine.EventGateExpired), slices.Index(types, engine.EventCommandRejected); i < 0 || j < i {
			t.Fatalf("journal %v", types)
		}
	})
}

// A command past its NotAfter is rejected, in the run's journal.
func TestStaleCommandRejected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.open()
		defer h.done()
		run := h.create(wfE2E)
		synctest.Wait()
		c := command(run, engine.CmdRunCancel, engine.CancelArgs{})
		c.NotAfter = time.Now().Add(-time.Second)
		wantRejected(t, h.submit(c), "command_expired")
		if n := len(h.ofType(run, engine.EventCommandRejected)); n != 1 {
			t.Fatalf("journal %v", h.types(run))
		}
	})
}

// Commands for runs that are not open are rejected in the ledger.
func TestUnknownRunRejectedInLedger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.open()
		defer h.done()
		c := command(id.New("run"), engine.CmdRunCancel, engine.CancelArgs{})
		wantRejected(t, h.submit(c), "not_found")
		var found bool
		for _, r := range h.store.LedgerRecords() {
			if r.Type == engine.EventCommandRejected && r.Cause == "cmd:"+c.ID {
				found = true
			}
		}
		if !found {
			t.Fatal("no ledger command.rejected")
		}
		bad := createCommand(t, wfE2E)
		bad.Args = json.RawMessage(`{"repo": "/r", "nonsense": 1}`)
		wantRejected(t, h.submit(bad), "bad_command")
	})
}

// A retryable effect failure is retried after 2s, then 10s, by the actor's
// timer.
func TestEffectBackoffDrivenByTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.fx.FailRetryable(engine.EffectWorktree, 2)
		h.open()
		defer h.done()
		run := h.create(wfE2E)
		synctest.Wait()
		time.Sleep(time.Minute)
		synctest.Wait()
		var failed, requested []journal.Record
		for _, r := range h.store.Records(run) {
			if r.Effect != engine.WorktreeEffectID {
				continue
			}
			switch r.Type {
			case engine.EventEffectFailed:
				failed = append(failed, r)
			case engine.EventEffectRequested:
				requested = append(requested, r)
			}
		}
		if len(failed) != 2 || len(requested) != 3 {
			t.Fatalf("journal %v", h.types(run))
		}
		for i, wait := range []time.Duration{2 * time.Second, 10 * time.Second} {
			if !requested[i+1].TS.Equal(failed[i].TS.Add(wait)) {
				t.Fatalf("try %d requested at %s, failure at %s", i+2, requested[i+1].TS, failed[i].TS)
			}
		}
		if _, ok := h.state(run).Gates["approve.1"]; !ok {
			t.Fatalf("journal %v", h.types(run))
		}
	})
}

// A slow actor slows its supervisor down; no observation is dropped.
func TestBackpressureDropsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.opt.InboxSize = 1
		h.store.SetAppendDelay(time.Millisecond)
		h.sup.Script("build", enginetest.Script{Progress: 200, Codes: []int{1}})
		h.open()
		defer h.done()
		run := h.create(wfE2E)
		time.Sleep(time.Minute) // the slow appends take fake time
		synctest.Wait()
		prog := h.ofType(run, engine.EventAttemptProgress)
		if len(prog) != 200 {
			t.Fatalf("progress records = %d, want 200; journal %v", len(prog), h.types(run))
		}
		var last engine.AttemptProgress
		json.Unmarshal(prog[199].Data, &last)
		if last.Offset != 2000 || len(h.ofType(run, engine.EventAttemptExited)) != 1 {
			t.Fatalf("last progress %+v; journal tail %v", last, h.types(run)[len(h.types(run))-3:])
		}
	})
}

// A run whose journal cannot be folded is poisoned: it keeps answering
// State and refuses commands (see TestPoisonedRunCommandNotJournaled).
func TestPoisonedRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.sup.Script("build", enginetest.Script{Hang: true})
		h.open()
		run := h.create(wfE2E)
		synctest.Wait()
		h.crash()
		// Something else wrote a record the engine cannot fold.
		recs := h.store.Records(run)
		if _, err := h.store.Append(run, uint64(len(recs)), []journal.Draft{{
			Type: engine.EventAttemptExited, Actor: journal.SystemActor, Stage: "build", Visit: 1, Attempt: 9,
		}}); err != nil {
			t.Fatal(err)
		}
		h.open()
		defer h.done()
		synctest.Wait()
		if err := h.eng.Poisoned(run); err == nil || !errors.Is(err, engine.ErrIllegal) {
			t.Fatalf("Poisoned = %v", err)
		}
		if s := h.state(run); s.Attempts["build.1.a1"].Status != engine.AttemptStatusRunning {
			t.Fatalf("state = %+v", s.Attempts)
		}
		if _, err := h.eng.Submit(context.Background(), command(run, engine.CmdRunCancel, engine.CancelArgs{})); !errors.Is(err, engine.ErrPoisoned) {
			t.Fatalf("Submit = %v, want ErrPoisoned", err)
		}
		if !h.eng.Idle() {
			t.Fatal("a poisoned run keeps the engine busy")
		}
	})
}

func TestIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.sup.Script("build", enginetest.Script{Delay: time.Minute})
		h.open()
		defer h.done()
		if !h.eng.Idle() {
			t.Fatal("an empty engine is busy")
		}
		run := h.create(wfE2E)
		synctest.Wait()
		if h.eng.Idle() {
			t.Fatal("idle with an attempt running")
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		// Waiting at the gate, which expires in an hour: the timer is
		// pending.
		if _, ok := h.state(run).Gates["approve.1"]; !ok || h.eng.Idle() {
			t.Fatalf("idle = %v; journal %v", h.eng.Idle(), h.types(run))
		}
	})
}

func TestDaemonStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.open()
		defer h.done()
		r := h.submit(engine.Command{ID: id.New("cmd"), Type: engine.CmdDaemonStop, Actor: person})
		wantOK(t, r)
		select {
		case <-h.eng.Stopping():
		default:
			t.Fatal("Stopping not closed")
		}
		last := h.store.LedgerRecords()
		if l := last[len(last)-1]; l.Type != engine.EventDaemonStopping || l.Cause != "cmd:"+r.ID {
			t.Fatalf("ledger tail = %s", l.Type)
		}
	})
}
