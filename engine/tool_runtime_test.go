package engine_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/engine/enginetest"
	"github.com/ravistakumar/jackstay/internal/blob"
)

const wfOneCommand = `{"version": 1, "stages": [{"id": "build", "type": "command", "run": ["build"]}]}`

func noteCall(n int) engine.Observation {
	return engine.Observation{Tool: "jackstay_note", Args: json.RawMessage(fmt.Sprintf(`{"text":"note %d"}`, n)), CallID: fmt.Sprintf("toolu_%d", n)}
}

// Each spool file the supervisor reports becomes exactly one
// attempt.tool_requested with its cause, even when every observation comes
// twice; a bad file is journaled with its reason and passed; all of them
// before attempt.exited.
func TestToolObservationsJournaledOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.sup.DeliverTwice(true)
		h.sup.Script("build", enginetest.Script{Delay: time.Second, Tools: []engine.Observation{
			noteCall(1), {Reason: "out/0000000002.json: not a valid request"}, noteCall(3),
		}})
		h.open()
		defer h.done()
		run := h.create(wfOneCommand)
		synctest.Wait()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		s := h.state(run)
		if s.Status != engine.StatusCompleted {
			t.Fatalf("status %s; journal %v", s.Status, h.types(run))
		}
		recs := h.ofType(run, engine.EventAttemptToolRequested)
		if len(recs) != 3 {
			t.Fatalf("%d tool_requested; journal %v", len(recs), h.types(run))
		}
		for i, r := range recs {
			if want := fmt.Sprintf("out:build.1.a1/%d", i+1); r.Cause != want || r.Stage != "build" || r.Attempt != 1 {
				t.Fatalf("record %d: cause %q (want %q) at %s.%d.a%d", i, r.Cause, want, r.Stage, r.Visit, r.Attempt)
			}
		}
		want := []string{
			`{"out_seq":1,"tool":"jackstay_note","args":{"text":"note 1"},"call_id":"toolu_1"}`,
			`{"out_seq":2,"tool":"","error":"out/0000000002.json: not a valid request"}`,
			`{"out_seq":3,"tool":"jackstay_note","args":{"text":"note 3"},"call_id":"toolu_3"}`,
		}
		for i, r := range recs {
			if string(r.Data) != want[i] {
				t.Fatalf("record %d data %s, want %s", i, r.Data, want[i])
			}
		}
		types := h.types(run)
		if last, exit := slices.Index(types, engine.EventAttemptToolRequested)+2, slices.Index(types, engine.EventAttemptExited); exit < last {
			t.Fatalf("exited before the tool requests: %v", types)
		}
		if a := replay(t, h.store.Records(run)).Attempts["build.1.a1"]; a.Cursor.OutSeq != 3 || len(a.Tools) != 3 {
			t.Fatalf("attempt %+v", a)
		}
	})
}

// wfOneAgent is a single agent stage.
const wfOneAgent = `{"version": 1, "agents": {"bot": {"runner": "fake", "scripts": "fake"}}, "stages": [
  {"id": "spec", "type": "agent", "agent": "bot", "access": "read", "prompt": "builtin:spec", "produces": ["spec"], "timeout": "10m"}]}`

// writeSpec writes wfOneAgent's artifact, which a done completion needs.
func writeSpec() engine.Observation {
	return engine.Observation{Tool: "jackstay_artifact_write", Args: json.RawMessage(`{"name":"spec"}`),
		ContentBlob: &blob.Ref{SHA256: "d-spec", Size: 4}}
}

func askCall() engine.Observation {
	return engine.Observation{Tool: "jackstay_ask_human", Args: json.RawMessage(`{"question":"A or B?","wait_seconds":0}`)}
}

// The engine's answers are written through AnswerTool; after a restart
// every answered request is handed to AnswerTool again, so a lost in/ file
// is rewritten; pending requests are not. The reattach is given the
// journaled spec.
func TestToolAnswersResentAfterRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.sup.Script("spec", enginetest.Script{Hang: true, Tools: []engine.Observation{noteCall(1), askCall()}})
		h.open()
		defer h.done()
		run := h.create(wfOneAgent)
		synctest.Wait()
		ref := engine.AttemptRef{Run: run, Stage: "spec", Visit: 1, N: 1}
		if n := len(h.ofType(run, engine.EventAttemptToolRequested)); n != 2 {
			t.Fatalf("%d tool_requested; journal %v", n, h.types(run))
		}
		if got := h.sup.Answers(ref); len(got) != 1 || got[1] != `{"ok":true,"result":{"id":"note-1"}}` {
			t.Fatalf("answers %v", got)
		}
		if n := h.sup.AnswerCalls(ref, 1); n != 1 {
			t.Fatalf("AnswerTool calls for out 1: %d", n)
		}
		if p := h.state(run).PendingTools("spec.1.a1"); len(p) != 1 || p[0].OutSeq != 2 {
			t.Fatalf("pending %+v", p)
		}

		h.crash()
		h.store.Restart()
		h.open()
		synctest.Wait()
		if n := h.sup.AnswerCalls(ref, 1); n != 2 {
			t.Fatalf("AnswerTool calls for out 1 after the restart: %d", n)
		}
		if n := h.sup.AnswerCalls(ref, 2); n != 0 {
			t.Fatalf("AnswerTool calls for the pending out 2: %d", n)
		}
		// Reattached with the journaled spec, and the repeated observations
		// added nothing.
		specs := h.sup.ReattachSpecs(ref)
		if len(specs) == 0 || specs[0].Kind != engine.AttemptKindAgent || specs[0].Session != engine.SessionID(run, "spec", 1) {
			t.Fatalf("reattach specs %+v", specs)
		}
		if n := len(h.ofType(run, engine.EventAttemptToolRequested)); n != 2 {
			t.Fatalf("%d tool_requested after the restart", n)
		}
		if n := len(h.ofType(run, engine.EventNoteAdded)); n != 1 {
			t.Fatalf("%d note.added after the restart", n)
		}
	})
}

// A failed AnswerTool is tried again after a backoff, without waiting for
// the attempt to be followed again.
func TestToolAnswerRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.sup.AnswerFaults(2)
		h.sup.Script("spec", enginetest.Script{Hang: true, Tools: []engine.Observation{noteCall(1)}})
		h.open()
		defer h.done()
		run := h.create(wfOneAgent)
		synctest.Wait()
		ref := engine.AttemptRef{Run: run, Stage: "spec", Visit: 1, N: 1}
		if n := h.sup.AnswerCalls(ref, 1); n != 1 || len(h.sup.Answers(ref)) != 0 {
			t.Fatalf("calls %d answers %v", n, h.sup.Answers(ref))
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if n := h.sup.AnswerCalls(ref, 1); n != 2 {
			t.Fatalf("calls after 1s: %d", n)
		}
		time.Sleep(time.Second) // the backoff doubled: not yet
		synctest.Wait()
		if n := h.sup.AnswerCalls(ref, 1); n != 2 {
			t.Fatalf("calls after 2s: %d", n)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if n := h.sup.AnswerCalls(ref, 1); n != 3 || len(h.sup.Answers(ref)) != 1 {
			t.Fatalf("calls after 3s: %d, answers %v", n, h.sup.Answers(ref))
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if n := h.sup.AnswerCalls(ref, 1); n != 3 {
			t.Fatalf("written again after it succeeded: %d calls", n)
		}
	})
}

// putter is a blob store that checks each preamble is stored before the
// attempt.requested that names it.
type putter struct {
	h      *harness
	run    *string
	stored map[string]string
}

func (p *putter) PutBytes(b []byte, typ string) (blob.Ref, error) {
	for _, r := range p.h.store.Records(*p.run) {
		if r.Type == engine.EventAttemptRequested {
			p.h.t.Errorf("a preamble stored after attempt.requested at seq %d", r.Seq)
		}
	}
	sum := sha256.Sum256(b)
	d := hex.EncodeToString(sum[:])
	p.stored[d] = string(b)
	return blob.Ref{SHA256: d, Size: int64(len(b)), Type: typ}, nil
}

// An agent stage runs to completion through the engine: session bound,
// tool calls recorded and answered once each though every observation
// comes twice, the turn's end and usage journaled with the exit, the work
// committed. The preamble's blob is stored before the request names it.
func TestAgentRunsThroughEngine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		var run string
		p := &putter{h: h, run: &run, stored: map[string]string{}}
		h.opt.Blobs = p
		h.sup.DeliverTwice(true)
		content := &blob.Ref{SHA256: "d-spec", Size: 4}
		h.sup.Script("spec", enginetest.Script{Delay: time.Second, BindSession: true, TurnEnded: "ok",
			Usage: engine.Usage{InputTokens: 10, OutputTokens: 5, CostUSD: 0.25},
			Tools: []engine.Observation{
				noteCall(1),
				{Tool: "jackstay_artifact_write", Args: json.RawMessage(`{"name":"spec"}`), ContentBlob: content},
				{Tool: "jackstay_complete", Args: json.RawMessage(`{"status":"done","summary":"specced"}`)},
			}})
		h.open()
		defer h.done()
		create := createCommand(t, wfOneAgent)
		run, _ = engine.RunIDFor(create.ID)
		h.submit(create)
		synctest.Wait()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		s := h.state(run)
		if s.Status != engine.StatusCompleted {
			t.Fatalf("status %s (%s); journal %v", s.Status, s.Reason, h.types(run))
		}
		want := []string{engine.EventAttemptRequested, engine.EventAttemptStarted, engine.EventAttemptSessionBound,
			engine.EventAttemptToolRequested, engine.EventNoteAdded, engine.EventAttemptToolAnswered,
			engine.EventAttemptToolRequested, engine.EventArtifactRecorded, engine.EventAttemptToolAnswered,
			engine.EventAttemptToolRequested, engine.EventAttemptCompleted, engine.EventAttemptToolAnswered,
			engine.EventAttemptExited, engine.EventEffectRequested, engine.EventEffectSucceeded, engine.EventStageSucceeded}
		types := h.types(run)
		i := slices.Index(types, engine.EventAttemptRequested)
		if i < 0 || !slices.Equal(types[i:i+len(want)], want) {
			t.Fatalf("journal %v", types)
		}
		var sb engine.AttemptSessionBound
		json.Unmarshal(h.ofType(run, engine.EventAttemptSessionBound)[0].Data, &sb)
		if sb.NativeSession != engine.SessionID(run, "spec", 1) || sb.Warning != "" {
			t.Fatalf("session_bound %+v", sb)
		}
		var ex engine.AttemptExited
		json.Unmarshal(h.ofType(run, engine.EventAttemptExited)[0].Data, &ex)
		if ex.TurnEnded != "ok" || ex.Usage.CostUSD != 0.25 {
			t.Fatalf("exited %+v", ex)
		}
		a := s.Attempts["spec.1.a1"]
		if s.Artifacts["spec"] != *content || len(s.Notes) != 1 || a.Completion == nil || a.TurnEnded != "ok" {
			t.Fatalf("state: artifacts %v notes %v attempt %+v", s.Artifacts, s.Notes, a)
		}
		var req engine.AttemptRequested
		json.Unmarshal(h.ofType(run, engine.EventAttemptRequested)[0].Data, &req)
		if got := p.stored[req.Preamble]; got != engine.Preamble(run, "spec", 1, "do the thing") {
			t.Fatalf("preamble blob %q", got)
		}
		spec, _ := h.sup.Spec(engine.AttemptRef{Run: run, Stage: "spec", Visit: 1, N: 1})
		if spec.Context == nil || spec.Context.Intent != "do the thing" || spec.Script != "script-spec" {
			t.Fatalf("started with %+v", spec)
		}
	})
}

// A session the agent bound that is not the one asked for is journaled
// with a warning, and the run goes on.
func TestAgentSessionMismatchWarns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.sup.Script("spec", enginetest.Script{Session: "other-session", Tools: []engine.Observation{
			writeSpec(),
			{Tool: "jackstay_complete", Args: json.RawMessage(`{"status":"done","summary":"ok"}`)}}})
		h.open()
		defer h.done()
		run := h.create(wfOneAgent)
		synctest.Wait()
		var sb engine.AttemptSessionBound
		recs := h.ofType(run, engine.EventAttemptSessionBound)
		if len(recs) != 1 {
			t.Fatalf("journal %v", h.types(run))
		}
		json.Unmarshal(recs[0].Data, &sb)
		if sb.NativeSession != "other-session" || !strings.Contains(sb.Warning, engine.SessionID(run, "spec", 1)) {
			t.Fatalf("session_bound %+v", sb)
		}
		if s := h.state(run); s.Status != engine.StatusCompleted {
			t.Fatalf("status %s", s.Status)
		}
	})
}

// What the supervisor warns of when it reports an attempt started is
// journaled with attempt.started and kept on the attempt; a start with no
// warning has no such member.
func TestAttemptStartedWarnings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.sup.DeliverTwice(true)
		warning := "/home/user/.claude has more than 4096 directories below its top level"
		h.sup.Script("spec", enginetest.Script{PerStart: []enginetest.Script{
			{Delay: time.Second, BindSession: true, Codes: []int{1}, TurnEnded: "error", Warnings: []string{warning}},
			{CannotStart: "stop here"},
		}})
		h.open()
		defer h.done()
		run := h.create(wfOneAgent)
		synctest.Wait()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		started := h.ofType(run, engine.EventAttemptStarted)
		if len(started) != 1 {
			t.Fatalf("journal %v", h.types(run))
		}
		var d engine.AttemptStarted
		json.Unmarshal(started[0].Data, &d)
		if !slices.Equal(d.Warnings, []string{warning}) || !slices.Equal(h.state(run).Attempts["spec.1.a1"].Warnings, []string{warning}) {
			t.Fatalf("attempt.started %s; attempt %+v", started[0].Data, h.state(run).Attempts["spec.1.a1"])
		}
	})
}
