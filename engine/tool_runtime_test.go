package engine_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/engine/enginetest"
	"github.com/ravistakumar/jackstay/internal/journal"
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

// An answer journaled while the attempt runs is written through AnswerTool;
// after a restart every answered request is handed to AnswerTool again, so
// a lost in/ file is rewritten; pending requests are not.
func TestToolAnswersResentAfterRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.sup.Script("build", enginetest.Script{Hang: true, Tools: []engine.Observation{noteCall(1), noteCall(2)}})
		h.open()
		defer h.done()
		run := h.create(wfOneCommand)
		synctest.Wait()
		ref := engine.AttemptRef{Run: run, Stage: "build", Visit: 1, N: 1}
		if n := len(h.ofType(run, engine.EventAttemptToolRequested)); n != 2 {
			t.Fatalf("%d tool_requested; journal %v", n, h.types(run))
		}
		answer := func(n uint64, body string) error {
			return engine.AppendForTest(h.eng, run, journal.Draft{Type: engine.EventAttemptToolAnswered,
				Stage: "build", Visit: 1, Attempt: 1,
				Data: engine.AttemptToolAnswered{OutSeq: n, Answer: json.RawMessage(body)}})
		}
		if err := answer(1, `{"ok":true,"result":{"id":"note-1"}}`); err != nil {
			t.Fatal(err)
		}
		if err := answer(1, `{"ok":true}`); err == nil {
			t.Fatal("a second answer to out 1 was accepted")
		}
		if err := answer(3, `{"ok":true}`); err == nil {
			t.Fatal("an answer to a request never made was accepted")
		}
		synctest.Wait()
		if got := h.sup.Answers(ref); len(got) != 1 || got[1] != `{"ok":true,"result":{"id":"note-1"}}` {
			t.Fatalf("answers %v", got)
		}
		if n := h.sup.AnswerCalls(ref, 1); n != 1 {
			t.Fatalf("AnswerTool calls for out 1: %d", n)
		}
		if p := h.state(run).PendingTools("build.1.a1"); len(p) != 1 || p[0].OutSeq != 2 {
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
		// Reattached, and the repeated observations added nothing.
		if n := len(h.ofType(run, engine.EventAttemptToolRequested)); n != 2 {
			t.Fatalf("%d tool_requested after the restart", n)
		}
	})
}
