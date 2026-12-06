package mcp

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// Every tool needs context.json; without it each says so.
func TestNoContext(t *testing.T) {
	c := startServer(t, newAttempt(t, nil))
	for _, tl := range tools {
		c.refused(tl.Name, map[string]any{}, "no context for this attempt")
	}
}

// Arguments the schema does not allow are refused, naming the problem.
func TestBadArguments(t *testing.T) {
	ctx := testContext()
	c := startServer(t, newAttempt(t, &ctx))
	c.refused("jackstay_context", map[string]any{"x": 1}, `unknown argument "x"`, "no arguments")
	c.refused("jackstay_note", map[string]any{"text": "a", "tag": "b"}, `unknown argument "tag"`, "takes text")
	c.refused("jackstay_note", map[string]any{"text": 5}, `argument "text" must be a string`)
	c.refused("jackstay_artifact_read", map[string]any{"name": "spec", "offset": 1.5}, `argument "offset" must be an integer`)
	c.refused("jackstay_note", []string{"a"}, "must be a JSON object")
	// No arguments at all is {}.
	r := c.request(1, "tools/call", map[string]any{"name": "jackstay_context"})
	if cr := decodeCall(t, r); cr.IsError {
		t.Fatalf("context without arguments: %s", cr.text())
	}
}

func TestContextTool(t *testing.T) {
	ctx := testContext()
	att := newAttempt(t, &ctx)
	spec := placeArtifact(t, att, "spec", "# Spec\n")
	ctx.Artifacts = []Artifact{spec}
	if err := WriteContext(att, ctx); err != nil {
		t.Fatal(err)
	}
	c := startServer(t, att)
	var got Context
	c.ok("jackstay_context", map[string]any{}, &got)
	want := ctx
	want.V = 1
	if b1, b2 := mustJSON(got), mustJSON(want); b1 != b2 {
		t.Fatalf("context\n got %s\nwant %s", b1, b2)
	}

	// What the attempt adds itself shows up.
	c.ok("jackstay_note", map[string]any{"text": "chose B"}, nil)
	c.ok("jackstay_artifact_write", map[string]any{"name": "review", "content": "v1"}, nil)
	c.ok("jackstay_artifact_write", map[string]any{"name": "review", "content": "v2!"}, nil)
	var ask askResult
	c.ok("jackstay_ask_human", map[string]any{"question": "A or B?", "wait_seconds": 0}, &ask)
	c.ok("jackstay_ask_human", map[string]any{"question": "Unanswered?", "wait_seconds": 0}, nil)
	if err := WriteReply(att, Reply{Seq: 4, OK: true, Result: json.RawMessage(`{"answer":"B"}`)}); err != nil {
		t.Fatal(err)
	}
	c.ok("jackstay_context", nil, &got)
	want.Notes = append(want.Notes, Note{ID: "note-1", Stage: "review", Text: "chose B"})
	want.Artifacts = append(want.Artifacts, Artifact{Name: "review", SHA256: sum([]byte("v2!")), Bytes: 3})
	want.Answers = []Answer{{QuestionID: "q-review.2.a1-4", Question: "A or B?", Answer: "B"}}
	if ask.QuestionID != "q-review.2.a1-4" {
		t.Fatalf("question id %q", ask.QuestionID)
	}
	if b1, b2 := mustJSON(got), mustJSON(want); b1 != b2 {
		t.Fatalf("context\n got %s\nwant %s", b1, b2)
	}
}

// Lists the daemon left out are [] in jackstay_context, never null.
func TestContextToolEmptyLists(t *testing.T) {
	att := newAttempt(t, &Context{RunID: "r", Stage: "s"})
	c := startServer(t, att)
	r := c.call("jackstay_context", nil)
	for _, w := range []string{`"produces":[]`, `"artifacts":[]`, `"notes":[]`, `"answers":[]`, `"result_schema":{}`} {
		if !strings.Contains(string(r.StructuredContent), w) {
			t.Errorf("%s lacks %s", r.StructuredContent, w)
		}
	}
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

type readResult struct {
	Content    string `json:"content"`
	SHA256     string `json:"sha256"`
	NextOffset *int64 `json:"next_offset"`
}

// Paging an artifact with multi-byte characters: every page is whole
// characters, and the pages make up the artifact.
func TestArtifactReadPaging(t *testing.T) {
	content := "aé€😀b" + strings.Repeat("ü", 10) + "z"
	ctx := testContext()
	att := newAttempt(t, &ctx)
	ctx.Artifacts = []Artifact{placeArtifact(t, att, "spec", content)}
	WriteContext(att, ctx)
	c := startServer(t, att)
	for _, limit := range []int{1, 2, 3, 5, 7, len(content), MaxReadLimit} {
		var got strings.Builder
		off := int64(0)
		for pages := 0; ; pages++ {
			if pages > len(content) {
				t.Fatalf("limit %d: no end", limit)
			}
			var r readResult
			c.ok("jackstay_artifact_read", map[string]any{"name": "spec", "offset": off, "limit": limit}, &r)
			if !utf8.ValidString(r.Content) || r.Content == "" || r.SHA256 != sum([]byte(content)) {
				t.Fatalf("limit %d offset %d: %+v", limit, off, r)
			}
			if len(r.Content) > limit && utf8.RuneCountInString(r.Content) != 1 {
				t.Fatalf("limit %d: page %q too long", limit, r.Content)
			}
			got.WriteString(r.Content)
			if r.NextOffset == nil {
				break
			}
			if *r.NextOffset != off+int64(len(r.Content)) {
				t.Fatalf("next_offset %d after %d+%d", *r.NextOffset, off, len(r.Content))
			}
			off = *r.NextOffset
		}
		if got.String() != content {
			t.Fatalf("limit %d: pages make %q", limit, got.String())
		}
	}
	// Default limit: the whole small artifact, no next_offset.
	var r readResult
	c.ok("jackstay_artifact_read", map[string]any{"name": "spec"}, &r)
	if r.Content != content || r.NextOffset != nil {
		t.Fatalf("%+v", r)
	}
	// At the end: empty, no next_offset.
	c.ok("jackstay_artifact_read", map[string]any{"name": "spec", "offset": len(content)}, &r)
	if r.Content != "" || r.NextOffset != nil {
		t.Fatalf("%+v", r)
	}
	c.refused("jackstay_artifact_read", map[string]any{"name": "spec", "offset": 2}, "inside a UTF-8 character")
	c.refused("jackstay_artifact_read", map[string]any{"name": "spec", "offset": len(content) + 1}, "past the end")
	c.refused("jackstay_artifact_read", map[string]any{"name": "spec", "offset": -1}, "offset must not be negative")
	c.refused("jackstay_artifact_read", map[string]any{"name": "spec", "limit": 0}, "limit must be from 1 to 1048576")
	c.refused("jackstay_artifact_read", map[string]any{"name": "spec", "limit": MaxReadLimit + 1}, "limit must be from 1")
}

// The default page is DefaultReadLimit bytes.
func TestArtifactReadDefaultLimit(t *testing.T) {
	content := strings.Repeat("é", DefaultReadLimit) // twice the limit in bytes
	ctx := testContext()
	att := newAttempt(t, &ctx)
	ctx.Artifacts = []Artifact{placeArtifact(t, att, "spec", content)}
	WriteContext(att, ctx)
	c := startServer(t, att)
	var r readResult
	c.ok("jackstay_artifact_read", map[string]any{"name": "spec"}, &r)
	if len(r.Content) != DefaultReadLimit || r.NextOffset == nil || *r.NextOffset != DefaultReadLimit {
		t.Fatalf("%d bytes, next %v", len(r.Content), r.NextOffset)
	}
}

func TestArtifactReadRefusals(t *testing.T) {
	ctx := testContext()
	att := newAttempt(t, &ctx)
	good := placeArtifact(t, att, "spec", "right")
	tampered := placeArtifact(t, att, "plan", "wrong")
	tampered.SHA256 = sum([]byte("right"))
	grown := placeArtifact(t, att, "grown", "longer than listed")
	grown.Bytes = 3
	missing := Artifact{Name: "gone", SHA256: sum(nil), Bytes: 0}
	escape := Artifact{Name: "../context.json", SHA256: sum(nil), Bytes: 10}
	ctx.Artifacts = []Artifact{good, tampered, grown, missing, escape}
	WriteContext(att, ctx)
	c := startServer(t, att)
	c.ok("jackstay_artifact_read", map[string]any{"name": "spec"}, nil)
	c.refused("jackstay_artifact_read", map[string]any{"name": "plan"}, `artifact "plan" cannot be read`, "sha256")
	c.refused("jackstay_artifact_read", map[string]any{"name": "grown"}, `artifact "grown" cannot be read`, "size")
	c.refused("jackstay_artifact_read", map[string]any{"name": "gone"}, `artifact "gone" cannot be read`)
	c.refused("jackstay_artifact_read", map[string]any{"name": "../context.json"}, `no artifact "../context.json"`)
	c.refused("jackstay_artifact_read", map[string]any{"name": "other"}, `no artifact "other"`, "spec, plan")
	c.refused("jackstay_artifact_read", map[string]any{}, "name is required")
}

// An artifact the attempt wrote is read back at its latest version, ahead
// of one of the same name in the context.
func TestArtifactReadOwnWrite(t *testing.T) {
	ctx := testContext()
	att := newAttempt(t, &ctx)
	ctx.Artifacts = []Artifact{placeArtifact(t, att, "review", "earlier visit")}
	WriteContext(att, ctx)
	c := startServer(t, att)
	var r readResult
	c.ok("jackstay_artifact_read", map[string]any{"name": "review"}, &r)
	if r.Content != "earlier visit" {
		t.Fatalf("%+v", r)
	}
	c.ok("jackstay_artifact_write", map[string]any{"name": "review", "content": "first"}, nil)
	c.ok("jackstay_artifact_write", map[string]any{"name": "review", "content": "second"}, nil)
	c.ok("jackstay_artifact_read", map[string]any{"name": "review"}, &r)
	if r.Content != "second" || r.SHA256 != sum([]byte("second")) {
		t.Fatalf("%+v", r)
	}
}

func TestArtifactWrite(t *testing.T) {
	ctx := testContext()
	att := newAttempt(t, &ctx)
	c := startServer(t, att)
	var w struct {
		SHA256 string `json:"sha256"`
		Bytes  int    `json:"bytes"`
	}
	c.ok("jackstay_artifact_write", map[string]any{"name": "review", "content": "héllo"}, &w)
	if w.SHA256 != sum([]byte("héllo")) || w.Bytes != 6 {
		t.Fatalf("%+v", w)
	}
	big := strings.Repeat("x", MaxArtifactBytes)
	c.ok("jackstay_artifact_write", map[string]any{"name": "review", "content": big}, &w)
	if w.Bytes != MaxArtifactBytes {
		t.Fatalf("%+v", w)
	}
	c.refused("jackstay_artifact_write", map[string]any{"name": "review", "content": big + "x"}, "1048577 bytes", "at most 1048576")
	c.refused("jackstay_artifact_write", map[string]any{"name": "spec", "content": "x"}, `artifact "spec" is not one this stage produces: it produces review`)
	c.refused("jackstay_artifact_write", map[string]any{"content": "x"}, "name is required")
	c.refused("jackstay_artifact_write", map[string]any{"name": "review"}, "content is required")
	reqs := spooled(t, att)
	if len(reqs) != 2 || mustJSON(json.RawMessage(reqs[0].Args)) != `{"name":"review","content":"héllo"}` {
		t.Fatalf("spooled %d: %s", len(reqs), reqs[0].Args)
	}

	none := testContext()
	none.Produces = nil
	c2 := startServer(t, newAttempt(t, &none))
	c2.refused("jackstay_artifact_write", map[string]any{"name": "review", "content": "x"}, "this stage produces no artifacts")
}

func TestNote(t *testing.T) {
	ctx := testContext()
	att := newAttempt(t, &ctx)
	c := startServer(t, att)
	var n struct{ ID string }
	c.ok("jackstay_note", map[string]any{"text": "first"}, &n)
	if n.ID != "note-1" {
		t.Fatalf("id %q", n.ID)
	}
	c.ok("jackstay_note", map[string]any{"text": strings.Repeat("n", MaxNoteBytes)}, &n)
	if n.ID != "note-2" {
		t.Fatalf("id %q", n.ID)
	}
	c.refused("jackstay_note", map[string]any{"text": " \n"}, "text is required")
	c.refused("jackstay_note", map[string]any{}, "text is required")
	c.refused("jackstay_note", map[string]any{"text": strings.Repeat("n", MaxNoteBytes+1)}, "16385 bytes", "at most 16384")
	if n := len(spooled(t, att)); n != 2 {
		t.Fatalf("%d spooled", n)
	}
}

func TestAskHuman(t *testing.T) {
	ctx := testContext()
	att := newAttempt(t, &ctx)
	c := startServer(t, att)

	// Answered while waiting.
	go func() {
		waitFor(t, "the question", func() bool { return len(spooled(t, att)) == 1 })
		WriteReply(att, Reply{Seq: 1, OK: true, Result: json.RawMessage(`{"answer":"yes"}`)})
	}()
	var a askResult
	c.ok("jackstay_ask_human", map[string]any{"question": "Go?", "options": []string{"yes", "no"}}, &a)
	if a != (askResult{Status: "answered", Answer: "yes", QuestionID: "q-review.2.a1-1"}) {
		t.Fatalf("%+v", a)
	}
	r := spooled(t, att)[0]
	if r.Tool != "jackstay_ask_human" || r.Deadline == nil || r.Deadline.Sub(r.At) < 59*time.Second || r.Deadline.Sub(r.At) > 61*time.Second ||
		string(r.Args) != `{"question":"Go?","options":["yes","no"],"wait_seconds":60}` {
		t.Fatalf("spooled %+v %s", r, r.Args)
	}

	// No answer in time: pending.
	start := time.Now()
	r2 := c.call("jackstay_ask_human", map[string]any{"question": "Later?", "wait_seconds": 1})
	if d := time.Since(start); d < time.Second {
		t.Fatalf("returned after %v", d)
	}
	if r2.IsError || string(r2.StructuredContent) != `{"status":"pending","question_id":"q-review.2.a1-2"}` {
		t.Fatalf("%s", r2.StructuredContent)
	}
	a = askResult{}
	c.ok("jackstay_ask_human", map[string]any{"question": "Now?", "wait_seconds": 0}, &a)
	if a != (askResult{Status: "pending", QuestionID: "q-review.2.a1-3"}) {
		t.Fatalf("%+v", a)
	}

	// The daemon refuses the question.
	go func() {
		waitFor(t, "the question", func() bool { return len(spooled(t, att)) == 4 })
		WriteReply(att, Reply{Seq: 4, OK: false, Error: &ReplyError{Code: "gone", Message: "the run was cancelled"}})
	}()
	c.refused("jackstay_ask_human", map[string]any{"question": "Still?"}, "the question was refused: the run was cancelled")

	c.refused("jackstay_ask_human", map[string]any{}, "question is required")
	c.refused("jackstay_ask_human", map[string]any{"question": strings.Repeat("q", MaxQuestionBytes+1)}, "4097 bytes")
	c.refused("jackstay_ask_human", map[string]any{"question": "x", "wait_seconds": 601}, "wait_seconds must be from 0 to 600")
	c.refused("jackstay_ask_human", map[string]any{"question": "x", "wait_seconds": -1}, "wait_seconds must be from 0 to 600")
	c.refused("jackstay_ask_human", map[string]any{"question": "x", "options": []string{"a", "", "a"}}, "option 2 is empty", `option 3 repeats "a"`)
	many := make([]string, MaxOptions+1)
	for i := range many {
		many[i] = fmt.Sprint(i)
	}
	c.refused("jackstay_ask_human", map[string]any{"question": "x", "options": many}, "21 options; at most 20")
	c.refused("jackstay_ask_human", map[string]any{"question": "x", "options": []string{strings.Repeat("o", MaxOptionBytes+1)}}, "option 1 is 257 bytes")
	if n := len(spooled(t, att)); n != 4 {
		t.Fatalf("%d spooled", n)
	}
}

func TestComplete(t *testing.T) {
	cases := []struct {
		name   string
		schema map[string][]string
		args   map[string]any
		errs   []string // nil: accepted
	}{
		{"done, no schema", nil, map[string]any{"status": "done", "summary": "wrote it"}, nil},
		{"done with verdict", verdict, map[string]any{"status": "done", "summary": "ok", "result": map[string]any{"verdict": "approve"}}, nil},
		{"failed without result", verdict, map[string]any{"status": "failed", "summary": "could not"}, nil},
		{"blocked without result", verdict, map[string]any{"status": "blocked", "summary": "need a decision"}, nil},
		{"done without verdict", verdict, map[string]any{"status": "done", "summary": "ok"},
			[]string{"result.verdict is required when status is done: one of approve, changes_requested"}},
		{"wrong verdict", verdict, map[string]any{"status": "done", "summary": "ok", "result": map[string]any{"verdict": "lgtm"}},
			[]string{`result.verdict "lgtm" is not one of approve, changes_requested`}},
		{"verdict not a string", verdict, map[string]any{"status": "done", "summary": "ok", "result": map[string]any{"verdict": true}},
			[]string{"result.verdict must be a string"}},
		{"extra field", verdict, map[string]any{"status": "done", "summary": "ok", "result": map[string]any{"verdict": "approve", "mood": "calm"}},
			[]string{"result.mood is not a field of this stage's result: its fields are verdict"}},
		{"result with no schema", nil, map[string]any{"status": "done", "summary": "ok", "result": map[string]any{"verdict": "approve"}},
			[]string{"result.verdict is not a field of this stage's result: this stage takes no result"}},
		{"bad status", nil, map[string]any{"status": "succeeded", "summary": "ok"},
			[]string{`status "succeeded" is not one of done, blocked, failed`}},
		{"everything wrong", verdict, map[string]any{"summary": strings.Repeat("s", MaxSummaryBytes+1), "result": map[string]any{"x": "y"}},
			[]string{"status is required", "summary is 4097 bytes", "result.x is not a field"}},
		{"empty summary", nil, map[string]any{"status": "done", "summary": ""}, []string{"summary is required"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testContext()
			ctx.ResultSchema = tc.schema
			ctx.Produces = nil // TestCompleteNeedsProduced
			att := newAttempt(t, &ctx)
			c := startServer(t, att)
			r := c.call("jackstay_complete", tc.args)
			if tc.errs == nil {
				if r.IsError || string(r.StructuredContent) != `{"accepted":true}` {
					t.Fatalf("%s", r.text())
				}
				if reqs := spooled(t, att); len(reqs) != 1 || reqs[0].Tool != "jackstay_complete" {
					t.Fatalf("spooled %+v", reqs)
				}
				c.refused("jackstay_complete", tc.args, "already completed")
				return
			}
			if !r.IsError {
				t.Fatalf("accepted: %s", r.text())
			}
			var sc struct {
				Accepted bool     `json:"accepted"`
				Errors   []string `json:"errors"`
			}
			json.Unmarshal(r.StructuredContent, &sc)
			if sc.Accepted || len(sc.Errors) != len(tc.errs) {
				t.Fatalf("structured %s, want %d errors", r.StructuredContent, len(tc.errs))
			}
			for i, w := range tc.errs {
				if !strings.Contains(sc.Errors[i], w) || !strings.Contains(r.text(), w) {
					t.Errorf("error %d %q (text %q) lacks %q", i, sc.Errors[i], r.text(), w)
				}
			}
			if n := len(spooled(t, att)); n != 0 {
				t.Fatalf("a refused completion was spooled")
			}
		})
	}
}

var verdict = map[string][]string{"verdict": {"approve", "changes_requested"}}

// The completion is spooled with its result as strings; a second server
// on the same attempt refuses another.
func TestCompleteSpooledAndOnce(t *testing.T) {
	ctx := testContext()
	ctx.Produces = nil
	att := newAttempt(t, &ctx)
	c := startServer(t, att)
	c.ok("jackstay_complete", map[string]any{"status": "done", "summary": "fine", "result": map[string]any{"verdict": "approve"}}, nil)
	if got := string(spooled(t, att)[0].Args); got != `{"status":"done","summary":"fine","result":{"verdict":"approve"}}` {
		t.Fatalf("args %s", got)
	}
	c.close()
	c2 := startServer(t, att)
	c2.refused("jackstay_complete", map[string]any{"status": "failed", "summary": "again"}, "already completed")
}

// A done completion is refused until every artifact the stage produces is
// written, in this attempt or (listed in the context) earlier; failed and
// blocked need none.
func TestCompleteNeedsProduced(t *testing.T) {
	ctx := testContext()
	ctx.ResultSchema = nil
	att := newAttempt(t, &ctx)
	c := startServer(t, att)
	c.refused("jackstay_complete", map[string]any{"status": "done", "summary": "ok"}, `artifact "review" is not written`)
	c.ok("jackstay_artifact_write", map[string]any{"name": "review", "content": "fine\n"}, nil)
	c.ok("jackstay_complete", map[string]any{"status": "done", "summary": "ok"}, nil)

	ctx = testContext()
	ctx.ResultSchema = nil
	ctx.Artifacts = []Artifact{{Name: "review", SHA256: "ab", Bytes: 2}}
	c = startServer(t, newAttempt(t, &ctx))
	c.ok("jackstay_complete", map[string]any{"status": "done", "summary": "ok"}, nil)

	ctx = testContext()
	c = startServer(t, newAttempt(t, &ctx))
	c.ok("jackstay_complete", map[string]any{"status": "blocked", "summary": "which?"}, nil)
	if p := CheckProduced(StatusFailed, []string{"x"}, func(string) bool { return false }); p != nil {
		t.Fatalf("failed: %v", p)
	}
}
