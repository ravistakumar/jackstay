package engine

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strconv"
	"testing"

	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/journal"
)

// toolReq is the draft of attempt.tool_requested for build.1.a1, with its
// cause.
func toolReq(d AttemptToolRequested) journal.Draft {
	r := onAttempt(dr(EventAttemptToolRequested, d), "build", 1, 1)
	r.Cause = "out:build.1.a1/" + strconv.FormatUint(d.OutSeq, 10)
	return r
}

func toolAns(n uint64, answer string) journal.Draft {
	d := AttemptToolAnswered{OutSeq: n}
	if answer != "" {
		d.Answer = json.RawMessage(answer)
	}
	return onAttempt(dr(EventAttemptToolAnswered, d), "build", 1, 1)
}

// A tool request advances the attempt's OutSeq cursor and stays in state,
// pending, until it is answered; a bad spool file is journaled with its
// error and advances the cursor too.
func TestToolRequestedKeepsThePendingCall(t *testing.T) {
	c := startedChain(t, wfMain)
	buildAttempt(c)
	c.must(toolReq(AttemptToolRequested{OutSeq: 1, Tool: "jackstay_note", Args: json.RawMessage(`{"text":"hi"}`), CallID: "toolu_1"}))
	ref := &blob.Ref{SHA256: "big", Size: 9}
	c.must(toolReq(AttemptToolRequested{OutSeq: 2, Tool: "jackstay_artifact_write", ArgsBlob: ref}))
	c.must(toolReq(AttemptToolRequested{OutSeq: 3, Error: "not a valid request"}))
	a := c.s.Attempts["build.1.a1"]
	if a.Cursor.OutSeq != 3 || len(a.Tools) != 3 {
		t.Fatalf("attempt = %+v", a)
	}
	t1, t2, t3 := a.Tools[0], a.Tools[1], a.Tools[2]
	if t1.OutSeq != 1 || t1.Tool != "jackstay_note" || string(t1.Args) != `{"text":"hi"}` || t1.CallID != "toolu_1" || t1.Answered {
		t.Fatalf("call 1 = %+v", t1)
	}
	if t2.OutSeq != 2 || t2.ArgsBlob == nil || t2.ArgsBlob.SHA256 != "big" || t2.Args != nil {
		t.Fatalf("call 2 = %+v", t2)
	}
	if t3.OutSeq != 3 || t3.Tool != "" || t3.Error != "not a valid request" {
		t.Fatalf("call 3 = %+v", t3)
	}
	if got := c.s.PendingTools("build.1.a1"); len(got) != 3 {
		t.Fatalf("pending = %+v", got)
	}

	c.must(toolAns(1, `{"ok":true,"result":{"id":"note-1"}}`))
	a = c.s.Attempts["build.1.a1"]
	if !a.Tools[0].Answered || string(a.Tools[0].Answer) != `{"ok":true,"result":{"id":"note-1"}}` || a.Tools[1].Answered {
		t.Fatalf("after the answer: %+v", a.Tools)
	}
	if got := c.s.PendingTools("build.1.a1"); len(got) != 2 || got[0].OutSeq != 2 {
		t.Fatalf("pending = %+v", got)
	}
}

// The illegal pairs of the tool records.
func TestToolRecordsIllegalPairs(t *testing.T) {
	c := startedChain(t, wfMain)
	c.must(onAttempt(dr(EventAttemptRequested, AttemptRequested{Spec: AttemptSpec{Kind: AttemptKindCommand}}), "build", 1, 1))
	// Not started yet.
	c.illegal(toolReq(AttemptToolRequested{OutSeq: 1, Tool: "t", Args: json.RawMessage(`{}`)}))
	c.must(onAttempt(dr(EventAttemptStarted, AttemptStarted{}), "build", 1, 1))
	// Nothing was requested yet.
	c.illegal(toolAns(1, `{"ok":true}`))
	// Out of order: a gap, a zero.
	c.illegal(toolReq(AttemptToolRequested{OutSeq: 2, Tool: "t"}))
	c.illegal(toolReq(AttemptToolRequested{OutSeq: 0, Tool: "t"}))
	c.must(toolReq(AttemptToolRequested{OutSeq: 1, Tool: "t", Args: json.RawMessage(`{}`)}))
	// The same request again: the same cause, and the same out_seq.
	c.illegal(toolReq(AttemptToolRequested{OutSeq: 1, Tool: "t"}))
	d := onAttempt(dr(EventAttemptToolRequested, AttemptToolRequested{OutSeq: 1, Tool: "t"}), "build", 1, 1)
	c.illegal(d)
	// A request with neither a tool nor an error says nothing.
	c.illegal(toolReq(AttemptToolRequested{OutSeq: 2}))
	// Answers: to an out_seq never requested, without an answer, twice.
	c.illegal(toolAns(0, `{"ok":true}`))
	c.illegal(toolAns(2, `{"ok":true}`))
	c.illegal(toolAns(1, ""))
	c.illegal(toolAns(1, "null"))
	c.must(toolAns(1, `{"ok":true}`))
	c.illegal(toolAns(1, `{"ok":true}`))
	// A cancelling attempt still has its spool ingested and answered.
	c.must(toolReq(AttemptToolRequested{OutSeq: 2, Tool: "t", Args: json.RawMessage(`{}`)}))
	c.must(onAttempt(dr(EventAttemptCancelRequested, AttemptCancelRequested{Reason: ReasonTimeout}), "build", 1, 1))
	c.must(toolReq(AttemptToolRequested{OutSeq: 3, Tool: "t", Args: json.RawMessage(`{}`)}))
	c.must(toolAns(2, `{"ok":true}`))
	// Nothing after the end.
	c.must(onAttempt(dr(EventAttemptExited, AttemptExited{Code: 0}), "build", 1, 1))
	c.illegal(toolReq(AttemptToolRequested{OutSeq: 4, Tool: "t", Args: json.RawMessage(`{}`)}))
	c.illegal(toolAns(3, `{"ok":true}`))
}

// A tool record decodes and marshals back to the bytes it was journaled
// with: its raw arguments and answer are in json.Marshal's fixed-point form.
func TestToolRecordsRoundTrip(t *testing.T) {
	c := startedChain(t, wfMain)
	buildAttempt(c)
	c.must(toolReq(AttemptToolRequested{OutSeq: 1, Tool: "jackstay_note", Args: json.RawMessage(`{"z":"<&>","a":[1,2]}`), CallID: "x"}))
	c.must(toolAns(1, `{"ok":true,"result":{"b":1,"a":"<"}}`))
	for _, r := range c.recs[len(c.recs)-2:] {
		typ, _ := PayloadType(r.Type)
		v := reflect.New(typ).Interface()
		if err := json.Unmarshal(r.Data, v); err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(b, r.Data) {
			t.Fatalf("%s does not round-trip:\n got %s\nwant %s", r.Type, b, r.Data)
		}
	}
}
