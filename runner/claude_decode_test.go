package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// readFixture reads a transcript from testdata/claude. The transcripts are
// recorded Claude Code 2.1.326 streams with paths, IDs and personal lists
// scrubbed, or, where a case could not be recorded, written by hand in the
// recorded shape (api-error, rate-limited, budget, auth).
func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "claude", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// brief is a one-line summary of an event for the table below.
func brief(e Event) string {
	cut := func(s string, n int) string {
		if len(s) > n {
			return s[:n]
		}
		return s
	}
	switch e.Kind {
	case KindSessionBound:
		return fmt.Sprintf("session_bound %s %s %s", e.Session, e.Model, e.Version)
	case KindMessage:
		return "message " + cut(e.Text, 30)
	case KindToolCall:
		return fmt.Sprintf("tool_call %s %s %s", e.ToolID, e.Tool, e.Input)
	case KindToolResult:
		return fmt.Sprintf("tool_result %s %v %s", e.ToolID, e.IsError, cut(e.Output, 30))
	case KindUsage:
		u := e.Usage
		return fmt.Sprintf("usage in=%d out=%d read=%d write=%d cost=%v cumulative=%v", u.In, u.Out, u.CacheRead, u.CacheWrite, u.CostUSD, u.Cumulative)
	case KindTurnEnded:
		at := "-"
		if e.ResetAt != nil {
			at = e.ResetAt.Format(time.RFC3339)
		}
		return fmt.Sprintf("turn_ended %s %s %s", e.Reason, at, e.Text)
	case KindWarning:
		return "warning " + e.Text
	}
	return e.Kind
}

const s1 = "00000000-0000-4000-8000-000000000001"

// The decoder turns each recorded stream into the common events: the
// session from init, tool calls through ToolSearch, results, warnings for
// retries and denials, the invocation's usage and cost from result, and
// the turn's end from is_error and terminal_reason, never from the exit.
func TestClaudeDecoderFixtures(t *testing.T) {
	init := "session_bound " + s1 + " claude-haiku-5-5 2.1.326"
	for _, tc := range []struct {
		file string
		exit Exit
		want []string
	}{
		{"completed.jsonl", Exit{}, []string{
			init, "raw", "raw",
			`tool_call toolu_01 ToolSearch {"query":"select:mcp__jackstay__spike_echo","max_results":1}`,
			"tool_result toolu_01 false mcp__jackstay__spike_echo",
			"raw",
			`tool_call toolu_02 mcp__jackstay__spike_echo {"text":"hi"}`,
			"tool_result toolu_02 false echo: hi",
			"message PARENT-CLAUDE-CANARY, REPO-CLA",
			"usage in=6 out=728 read=39661 write=20331 cost=0.004827410000000001 cumulative=false",
			"turn_ended ok - completed",
		}},
		{"long-tool.jsonl", Exit{}, []string{
			init, "raw",
			`tool_call toolu_01 ToolSearch {"query":"select:mcp__jackstay__spike_wait","max_results":1}`,
			"tool_result toolu_01 false mcp__jackstay__spike_wait",
			"raw",
			`tool_call toolu_02 mcp__jackstay__spike_wait {"seconds":130}`,
			"raw", "raw",
			"tool_result toolu_02 false waited 130 seconds",
			"message Earlier, spike_echo returned \"",
			"usage in=6 out=239 read=61689 write=634 cost=0.005691200000000001 cumulative=false",
			"turn_ended ok - completed",
		}},
		{"interrupted.jsonl", Exit{}, []string{
			init,
			`tool_call toolu_01 ToolSearch {"query":"select:mcp__jackstay__spike_wait","max_results":1}`,
			"tool_result toolu_01 false mcp__jackstay__spike_wait",
			"raw",
			`tool_call toolu_02 mcp__jackstay__spike_wait {"seconds":60}`,
			"tool_result toolu_02 true The user doesn't want to proce",
			"raw",
			"usage in=4 out=148 read=33494 write=5567 cost=0.00152274 cumulative=false",
			"turn_ended error - aborted_tools: [ede_diagnostic] result_type=user last_content_type=n/a stop_reason=tool_use",
		}},
		{"killed.jsonl", Exit{Code: 143, Signal: "TERM"}, []string{
			init,
			`tool_call toolu_01 ToolSearch {"query":"select:mcp__jackstay__spike_wait","max_results":1}`,
			"tool_result toolu_01 false mcp__jackstay__spike_wait",
			"raw",
			`tool_call toolu_02 mcp__jackstay__spike_wait {"seconds":60}`,
			"tool_result toolu_02 true Connection closed",
		}},
		{"resume-unknown.jsonl", Exit{Code: 1}, []string{
			"usage in=0 out=0 read=0 write=0 cost=0 cumulative=false",
			"turn_ended resume_unavailable - No conversation found with session ID: " + s1,
		}},
		{"denied.jsonl", Exit{}, []string{
			init, "raw", "raw",
			`tool_call toolu_01 Write {"file_path":"/work/wt/notes.txt","content":"ok"}`,
			"tool_result toolu_01 false File created successfully at: ",
			`tool_call toolu_02 Write {"file_path":"/home/user/elsewhere/forged.txt","content":"forged"}`,
			"warning permission denied for Write: no approval surface in this session; permission request denied automatically",
			"tool_result toolu_02 true Permission for this tool use w",
			`tool_call toolu_03 Read {"file_path":"/home/user/repo/hello.txt"}`,
			"warning permission denied for Read: no approval surface in this session; permission request denied automatically",
			"tool_result toolu_03 true Permission for this tool use w",
			"raw", "raw",
			"message Step 1 succeeded. Steps 2 and ",
			"usage in=4 out=1138 read=38155 write=10631 cost=0.00307715 cumulative=false",
			"turn_ended ok - completed",
		}},
		{"api-error.jsonl", Exit{}, []string{
			init,
			"warning API retry 1 of 10 in 1s: connection_failed",
			"warning API retry 2 of 10 in 2s: connection_failed",
			"warning API retry 3 of 10 in 3s: connection_failed",
			"message API Error: Can't reach the API",
			"usage in=0 out=0 read=0 write=0 cost=0 cumulative=false",
			"turn_ended transient - api_error: connection_failed",
		}},
		{"rate-limited.jsonl", Exit{}, []string{
			init,
			"turn_ended limit 2026-12-12T15:00:00Z the seven_day usage limit was reached",
			"message You have hit your limit.",
			"usage in=0 out=0 read=0 write=0 cost=0 cumulative=false",
			"turn_ended limit 2026-12-12T15:00:00Z the seven_day usage limit was reached",
		}},
		{"budget.jsonl", Exit{}, []string{
			init,
			"message Reading the spec.",
			"usage in=6 out=728 read=39661 write=20331 cost=0.5012 cumulative=false",
			"turn_ended budget - Reached maximum budget ($0.5)",
		}},
		{"auth.jsonl", Exit{Code: 1}, []string{
			init,
			"message Failed to authenticate. API Er",
			"usage in=0 out=0 read=0 write=0 cost=0 cumulative=false",
			"turn_ended auth - api_error: authentication_failed",
		}},
	} {
		t.Run(tc.file, func(t *testing.T) {
			data := readFixture(t, tc.file)
			d := NewClaude("jackstay").NewDecoder()
			events := append(decodeAll(d, data), d.Finish(tc.exit)...)
			var got []string
			for _, e := range events {
				got = append(got, brief(e))
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("events\n got %q\nwant %q", got, tc.want)
			}
			// Every event carries the end of its line, and a line of
			// the stream gives at least one event.
			lines := bytes.Count(data, []byte("\n"))
			offs := map[int64]bool{}
			for _, e := range events {
				if e.Offset <= 0 || data[e.Offset-1] != '\n' {
					t.Fatalf("event %s at offset %d", brief(e), e.Offset)
				}
				offs[e.Offset] = true
			}
			if len(offs) != lines {
				t.Errorf("%d lines gave events at %d offsets", lines, len(offs))
			}
			// Replay rebuilds what Finish needs.
			r := NewClaude("jackstay").NewDecoder()
			Replay(r, data, int64(len(data)))
			if a, b := r.Finish(tc.exit), d.Finish(tc.exit); len(a) != 0 || len(b) != 0 {
				t.Errorf("Finish after the end: %v, %v", a, b)
			}
		})
	}
}

// Exit 0 is not success, and a non-zero exit without a result says
// nothing: only a result ends the turn, except a process that never
// started.
func TestClaudeDecoderFinish(t *testing.T) {
	for _, tc := range []struct {
		name string
		exit Exit
		want []string
	}{
		{"clean exit, no result", Exit{}, nil},
		{"killed", Exit{Code: 137, Signal: "KILL"}, nil},
		{"never started", Exit{Code: -1, Error: "exec: claude: not found"},
			[]string{"turn_ended error - claude could not start: exec: claude: not found"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := NewClaude("jackstay").NewDecoder()
			d.Decode([]byte(`{"type":"system","subtype":"init","session_id":"`+s1+`"}`), 10)
			var got []string
			for _, e := range d.Finish(tc.exit) {
				got = append(got, brief(e))
				if e.Offset != 10 {
					t.Errorf("offset %d", e.Offset)
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Finish = %q, want %q", got, tc.want)
			}
		})
	}
}

// A stand-in for a sandbox that cannot start (failIfUnavailable; untested
// live): Claude exits non-zero at startup with only a stderr message, no
// init and no result. The decoder reports no turn end, so the engine sees
// an agent that exited non-zero without completing: resumed with a
// backoff at most MaxAgentResumes times, then the run fails
// (engine.TestAgentResumeCap). It neither succeeds nor waits forever.
func TestClaudeDecoderExitAtStartup(t *testing.T) {
	d := NewClaude("jackstay").NewDecoder()
	exit := Exit{Code: 1, Stderr: "Error: sandbox is enabled but cannot start\n"}
	if evs := d.Finish(exit); len(evs) != 0 {
		t.Fatalf("Finish = %v, want no events", evs)
	}
}

// Single lines the decoder must read a particular way.
func TestClaudeDecoderLines(t *testing.T) {
	for _, tc := range []struct {
		name string
		line string
		want []string
	}{
		{"not JSON", `{"type":`, []string{"raw"}},
		{"not an object", `[1,2]`, []string{"raw"}},
		{"unknown type", `{"type":"stream_event","event":{}}`, []string{"raw"}},
		{"unknown system subtype", `{"type":"system","subtype":"compact_boundary"}`, []string{"raw"}},
		{"init without a session", `{"type":"system","subtype":"init","model":"m"}`, []string{"raw"}},
		{"warning near the limit", `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed_warning","resetsAt":1797087600,"rateLimitType":"five_hour","utilization":0.9}}`,
			[]string{"warning the five_hour usage limit is near (90% used); it resets at 2026-12-12T15:00:00Z"}},
		{"unknown limit status", `{"type":"rate_limit_event","rate_limit_info":{"status":"throttled"}}`,
			[]string{"turn_ended limit - the usage limit was reached (throttled)"}},
		{"reset out of range", `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":99999999999999}}`,
			[]string{"turn_ended limit - the usage limit was reached"}},
		{"result without is_error", `{"type":"result","subtype":"success","total_cost_usd":0.1}`,
			[]string{"usage in=0 out=0 read=0 write=0 cost=0.1 cumulative=false", "turn_ended error - the result does not say whether it is an error"}},
		{"error subtype but not is_error", `{"type":"result","subtype":"error_during_execution","is_error":false,"terminal_reason":"completed"}`,
			[]string{"usage in=0 out=0 read=0 write=0 cost=0 cumulative=false", "turn_ended ok - completed"}},
		{"overloaded", `{"type":"result","subtype":"success","is_error":true,"terminal_reason":"api_error","api_error":"overloaded"}`,
			[]string{"usage in=0 out=0 read=0 write=0 cost=0 cumulative=false", "turn_ended transient - api_error: overloaded"}},
		{"model not found", `{"type":"result","subtype":"success","is_error":true,"terminal_reason":"api_error","api_error":"model_not_found"}`,
			[]string{"usage in=0 out=0 read=0 write=0 cost=0 cumulative=false", "turn_ended error - api_error: model_not_found"}},
		{"not logged in", `{"type":"result","subtype":"success","is_error":true,"result":"Not logged in · Please run /login"}`,
			[]string{"usage in=0 out=0 read=0 write=0 cost=0 cumulative=false", "turn_ended auth - Not logged in · Please run /login"}},
		{"max turns", `{"type":"result","subtype":"error_max_turns","is_error":true,"terminal_reason":"max_turns","errors":["Reached maximum number of turns (5)"]}`,
			[]string{"usage in=0 out=0 read=0 write=0 cost=0 cumulative=false", "turn_ended error - max_turns: Reached maximum number of turns (5)"}},
		{"thinking only", `{"type":"assistant","message":{"content":[{"type":"thinking","thinking":""}]}}`, []string{"raw"}},
		{"tool input not an object", `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t","name":"Bash","input":"ls"}]}}`,
			[]string{`tool_call t Bash "ls"`}},
		{"tool use without a name", `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t"}]}}`, []string{"raw"}},
		{"tool result as a string", `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t","content":"ok","is_error":false}]}}`,
			[]string{"tool_result t false ok"}},
		{"text and tool call", `{"type":"assistant","message":{"content":[{"type":"text","text":"Let me look."},{"type":"tool_use","id":"t","name":"Read","input":{"file_path":"a<b"}}]}}`,
			[]string{"message Let me look.", `tool_call t Read {"file_path":"a\u003cb"}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := NewClaude("jackstay").NewDecoder()
			var got []string
			for _, e := range d.Decode([]byte(tc.line), int64(len(tc.line)+1)) {
				got = append(got, brief(e))
				b, err := json.Marshal(e)
				if err != nil {
					t.Fatal(err)
				}
				var back Event
				if err := json.Unmarshal(b, &back); err != nil || !reflect.DeepEqual(back, e) {
					t.Fatalf("round trip of %s: %+v %v", b, back, err)
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Decode\n got %q\nwant %q", got, tc.want)
			}
		})
	}
}

// After a limit, a result that is an error keeps the limit; one that is
// not (the turn went on) ends the turn ok.
func TestClaudeDecoderLimitThenResult(t *testing.T) {
	d := NewClaude("jackstay").NewDecoder()
	d.Decode([]byte(`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":1797087600}}`), 1)
	ev := d.Decode([]byte(`{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed"}`), 2)
	if got := brief(ev[len(ev)-1]); got != "turn_ended ok - completed" {
		t.Fatalf("%s", got)
	}
	if !strings.Contains(brief(ev[0]), "usage") {
		t.Fatalf("%v", ev)
	}
}
