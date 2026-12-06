package runner

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// readCodexFixture reads a transcript from testdata/codex. completed,
// mcp-denied, interrupted, killed, resumed and resume-unknown.stderr are
// recorded Codex CLI 0.167.0 streams with paths and thread IDs scrubbed and
// personal content dropped; the rest (limit*, auth, transient, failed,
// file-change) could not be recorded and are written by hand in the
// recorded shape, with the messages the binary holds.
func readCodexFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "codex", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// codexBriefOf is a one-line summary of an event for the tables below.
func codexBriefOf(e Event) string {
	first := func(s string) string {
		s, _, _ = strings.Cut(s, "\n")
		if r := []rune(s); len(r) > 40 {
			s = string(r[:40])
		}
		return s
	}
	switch e.Kind {
	case KindSessionBound:
		return strings.TrimSpace(fmt.Sprintf("session_bound %s %s %s", e.Session, e.Model, e.Version))
	case KindMessage:
		return "message " + first(e.Text)
	case KindToolCall:
		return fmt.Sprintf("tool_call %s %s %s", e.ToolID, e.Tool, e.Input)
	case KindToolResult:
		return strings.TrimSpace(fmt.Sprintf("tool_result %s %v [%s] %s", e.ToolID, e.IsError, e.Text, first(e.Output)))
	case KindUsage:
		u := e.Usage
		return fmt.Sprintf("usage in=%d out=%d read=%d write=%d cost=%v cumulative=%v", u.In, u.Out, u.CacheRead, u.CacheWrite, u.CostUSD, u.Cumulative)
	case KindTurnEnded:
		at := "-"
		if e.ResetAt != nil {
			at = e.ResetAt.Format(time.RFC3339)
		}
		return fmt.Sprintf("turn_ended %s %s %s", e.Reason, at, first(e.Text))
	case KindWarning:
		return "warning " + first(e.Text)
	}
	return e.Kind
}

// codexBrief is brief without space at the ends.
func codexBrief(e Event) string {
	return strings.TrimSpace(codexBriefOf(e))
}

// codexZone is the zone the tests' Codex prints local times in.
var codexZone = time.FixedZone("test", 2*3600)

func thread(n int) string { return fmt.Sprintf("019a0000-0000-7000-8000-%012d", n) }

// The decoder turns each stream into the common events: the thread from
// thread.started, messages, shell commands and tool server calls with
// their results (a failed status or exit code carried), tokens from
// turn.completed, and the turn's end from turn.completed, turn.failed and
// error, never from the exit alone.
func TestCodexDecoderFixtures(t *testing.T) {
	ended := time.Date(2026, 12, 6, 10, 30, 0, 0, time.UTC) // 12:30 in codexZone
	limitText := "You've hit your usage limit. Upgrade to"
	authText := "Your access token could not be refreshed"
	streamText := "stream disconnected before completion: e"
	for _, tc := range []struct {
		file string
		exit Exit
		want []string
	}{
		{"completed.jsonl", Exit{}, []string{
			"session_bound " + thread(1), "raw",
			"message I’ll run the commands separately in orde",
			`tool_call item_2 shell {"command":"/bin/zsh -c 'touch inside.txt \u0026\u0026 echo created'"}`,
			"tool_result item_2 false [] created",
			`tool_call item_3 shell {"command":"/bin/zsh -c 'git status --short'"}`,
			// xcrun and xcodebuild noise in a command's output is no failure.
			"tool_result item_3 false [] git: warning: confstr() failed with code",
			`tool_call item_4 shell {"command":"/bin/zsh -c 'git add inside.txt \u0026\u0026 echo staged'"}`,
			"tool_result item_4 true [exit status 128] git: warning: confstr() failed with code",
			`tool_call item_5 shell {"command":"/bin/zsh -c 'echo x | git hash-object -w --stdin'"}`,
			"tool_result item_5 true [exit status 128] git: warning: confstr() failed with code",
			`tool_call item_6 shell {"command":"/bin/zsh -c \"curl -sS -m 5 -o /dev/null -w '%{http_code}' https://example.com\""}`,
			"tool_result item_6 true [exit status 6] curl: (6) Could not resolve host: exampl",
			`tool_call item_7 shell {"command":"/bin/zsh -c \"env | sort | cut -d= -f1 | tr '\\\\n' ' '\""}`,
			"tool_result item_7 false [] CODEX_APPLY_PATCH_PRESERVE_LINE_ENDINGS",
			"message All eight commands have returned. I’ll n",
			`tool_call item_9 mcp__jackstay__spike_wait {"seconds":130}`,
			"tool_result item_9 false [] waited 130 seconds",
			"message | # | Command | Exit status |",
			"usage in=32403 out=777 read=179840 write=0 cost=0 cumulative=false",
			"turn_ended ok -",
		}},
		{"mcp-denied.jsonl", Exit{}, []string{
			"session_bound " + thread(2), "raw",
			"message REPO-AGENTS-CANARY. I’ll check the avail",
			`tool_call item_1 mcp__jackstay__spike_echo {"text":"hi"}`,
			"tool_result item_1 true [failed] MCP tool call requires approval, but app",
			`tool_call item_2 shell {"command":"/bin/zsh -lc 'git status --short'"}`,
			"tool_result item_2 false [] 2026-12-05 23:46:51.571 xcodebuild[14859",
			"message `spike_echo` was blocked because it requ",
			"message DONE",
			"usage in=15235 out=145 read=70272 write=0 cost=0 cumulative=false",
			"turn_ended ok -",
		}},
		{"resumed.jsonl", Exit{}, []string{
			"session_bound " + thread(3), "raw",
			"message I was waiting for the Jackstay `spike_wa",
			"usage in=15334 out=111 read=29952 write=0 cost=0 cumulative=false",
			"turn_ended ok -",
		}},
		// SIGINT: exit 1 with no turn.failed. SIGTERM: 143. Neither ends
		// the turn in the stream; the engine decides from the exit.
		{"interrupted.jsonl", Exit{Code: 1, EndedAt: ended}, []string{
			"session_bound " + thread(3), "raw",
			"message I’ll call `spike_wait` for 60 seconds an",
			`tool_call item_1 mcp__jackstay__spike_wait {"seconds":60}`,
		}},
		{"killed.jsonl", Exit{Code: 143, Signal: "TERM", EndedAt: ended}, []string{
			"session_bound " + thread(4), "raw",
			"message I’ll call Jackstay’s `spike_wait` for 60",
			`tool_call item_1 mcp__jackstay__spike_wait {"seconds":60}`,
		}},
		// A dated reset is read in Codex's zone: 3:15 PM at +02:00.
		{"limit.jsonl", Exit{Code: 1, EndedAt: ended}, []string{
			"session_bound " + thread(5), "raw",
			"message I’ll start with the tests.",
			"turn_ended limit 2026-12-09T13:15:00Z " + limitText,
			"turn_ended limit 2026-12-09T13:15:00Z " + limitText,
		}},
		// A reset later today has no date: it is today where and when the
		// agent exited, known once it has.
		{"limit-today.jsonl", Exit{Code: 1, EndedAt: ended}, []string{
			"session_bound " + thread(5), "raw",
			"turn_ended limit - You've hit your usage limit. Try again a",
			"turn_ended limit - You've hit your usage limit. Try again a",
			"turn_ended limit 2026-12-06T13:15:00Z You've hit your usage limit. Try again a",
		}},
		{"limit-no-reset.jsonl", Exit{Code: 1, EndedAt: ended}, []string{
			"session_bound " + thread(5), "raw",
			"turn_ended limit - You've hit your usage limit. To get more",
		}},
		{"auth.jsonl", Exit{Code: 1}, []string{
			"session_bound " + thread(5), "raw",
			"turn_ended auth - " + authText,
			"turn_ended auth - " + authText,
		}},
		{"transient.jsonl", Exit{Code: 1}, []string{
			"session_bound " + thread(5), "raw",
			"message I’ll read the code first.",
			"warning Reconnecting... 1/5",
			"warning Reconnecting... 2/5",
			"turn_ended transient - " + streamText,
			"turn_ended transient - " + streamText,
		}},
		{"failed.jsonl", Exit{Code: 1}, []string{
			"session_bound " + thread(5), "raw",
			"turn_ended error - unexpected status 400 Bad Request: {\"err",
		}},
		{"file-change.jsonl", Exit{}, []string{
			"session_bound " + thread(5), "raw", "raw", "raw",
			`tool_call item_2 file_change {"changes":[{"path":"/work/wt/hello.txt","kind":"add"}]}`,
			"tool_result item_2 false []",
			// One that completes without having started is a call and its
			// result at once.
			`tool_call item_3 file_change {"changes":[{"path":"/work/outside.txt","kind":"add"}]}`,
			"tool_result item_3 true [failed]",
			"warning command output truncated",
			"message Added hello.txt.",
			"usage in=150 out=40 read=1000 write=50 cost=0 cumulative=false",
			"turn_ended ok -",
		}},
	} {
		t.Run(tc.file, func(t *testing.T) {
			data := readCodexFixture(t, tc.file)
			d := &codexDecoder{loc: codexZone}
			events := append(decodeAll(d, data), d.Finish(tc.exit)...)
			var got []string
			for _, e := range events {
				got = append(got, strings.TrimSpace(codexBrief(e)))
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("events:\n got %s\nwant %s", strings.Join(got, "\n     "), strings.Join(tc.want, "\n     "))
			}
			var last int64
			for _, e := range events {
				if e.Offset < last || e.Offset > int64(len(data)) || e.Offset > 0 && data[e.Offset-1] != '\n' {
					t.Fatalf("offset %d after %d in %d bytes", e.Offset, last, len(data))
				}
				last = e.Offset
			}
			// A decoder rebuilt from the stream on a reattach ends the same
			// way.
			r := &codexDecoder{loc: codexZone}
			Replay(r, data, int64(len(data)))
			if again, first := r.Finish(tc.exit), (&codexDecoder{loc: codexZone}); !reflect.DeepEqual(again, func() []Event {
				decodeAll(first, data)
				return first.Finish(tc.exit)
			}()) {
				t.Errorf("Finish after Replay = %+v", again)
			}
		})
	}
}

// What only Codex's stderr says, when it printed nothing on stdout: an
// unknown thread on resume, and a missing login. Noise there, or the same
// words after the thread started, end no turn.
func TestCodexDecoderFinish(t *testing.T) {
	unknown := string(readCodexFixture(t, "resume-unknown.stderr"))
	started := `{"type":"thread.started","thread_id":"` + thread(1) + `"}` + "\n"
	noise := "2026-12-05 23:46:51.571 xcodebuild[14859:101703257]  DVTFilePathFSEvents: Failed to start fs event stream.\n" +
		"git: error: couldn't create cache file '/tmp/xcrun_db-qNxzf6bJ' (errno=Operation not permitted)\n"
	for _, tc := range []struct {
		name   string
		stream string
		exit   Exit
		want   []string
	}{
		{"unknown thread", "", Exit{Code: 1, Stderr: unknown},
			[]string{"turn_ended resume_unavailable - Error: thread/resume: thread/resume fail"}},
		{"unknown thread after noise", "", Exit{Code: 1, Stderr: noise + unknown},
			[]string{"turn_ended resume_unavailable - Error: thread/resume: thread/resume fail"}},
		{"the words after the thread started", started, Exit{Code: 1, Stderr: unknown}, nil},
		{"the words with a clean exit", "", Exit{Code: 0, Stderr: unknown}, nil},
		{"the words, killed", "", Exit{Code: 137, Signal: "KILL", Stderr: unknown}, nil},
		{"not logged in", "", Exit{Code: 1, Stderr: "Error: no Codex credentials were found\nRun codex login or provide an API key through a supported auth env var.\n"},
			[]string{"turn_ended auth - Error: no Codex credentials were found"}},
		{"stderr noise only", "", Exit{Code: 1, Stderr: noise}, nil},
		{"noise, started, exit 1 (SIGINT)", started, Exit{Code: 1, Stderr: noise}, nil},
		{"could not start", "", Exit{Code: -1, Error: "exec: no such file"},
			[]string{"turn_ended error - codex could not start: exec: no such fil"}},
		{"nothing at all", "", Exit{Code: 1}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := NewCodex("jackstay").NewDecoder()
			decodeAll(d, []byte(tc.stream))
			var got []string
			for _, e := range d.Finish(tc.exit) {
				if e.Offset != int64(len(tc.stream)) {
					t.Errorf("offset %d, want %d", e.Offset, len(tc.stream))
				}
				got = append(got, codexBrief(e))
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Finish = %q, want %q", got, tc.want)
			}
		})
	}
}

// Single lines: what is not a known event, or lacks what its type needs,
// is raw; a thread ID that is not a UUID is not bound (it would become an
// argument of a later resume).
func TestCodexDecoderLines(t *testing.T) {
	for _, tc := range []struct {
		line string
		want string
	}{
		{`not json`, "raw"},
		{`[1,2]`, "raw"},
		{`{"type":"thread.started"}`, "raw"},
		{`{"type":"thread.started","thread_id":"--last"}`, "raw"},
		{`{"type":"thread.started","thread_id":"019A0000-0000-7000-8000-000000000001"}`, "raw"},
		{`{"type":"thread.started","thread_id":"` + thread(1) + `","model":"gpt-6.2-sol","cli_version":"0.167.0"}`,
			"session_bound " + thread(1) + " gpt-6.2-sol 0.167.0"},
		{`{"type":"item.completed","item":{"id":"i","type":"agent_message","text":""}}`, "raw"},
		{`{"type":"item.completed","item":"text"}`, "raw"},
		{`{"type":"item.updated","item":{"id":"i","type":"todo_list"}}`, "raw"},
		{`{"type":"item.updated","item":{"id":"i","type":"command_execution","command":"x","status":"in_progress"}}`, "raw"},
		{`{"type":"item.completed","item":{"id":"i","type":"web_search","query":"x"}}`, "raw"},
		{`{"type":"something.new","x":1}`, "raw"},
		{`{"type":"turn.completed"}`, "turn_ended ok -"},
		{`{"type":"turn.failed"}`, "turn_ended error - the turn failed"},
		{`{"type":"turn.failed","error":"text"}`, "turn_ended error - the turn failed"},
		{`{"type":"error","message":"rate limit exceeded: too many requests"}`, "turn_ended limit - rate limit exceeded: too many requests"},
		{`{"type":"error","message":"exceeded retry limit, last status: 401 Unauthorized"}`, "turn_ended auth - exceeded retry limit, last status: 401 U"},
		{`{"type":"error","message":"exceeded retry limit, last status: 503 Service Unavailable"}`, "turn_ended transient - exceeded retry limit, last status: 503 S"},
		{`{"type":"error","message":"You're out of credits."}`, "turn_ended error - You're out of credits."},
		{`{"type":"turn.failed","error":{"message":"You've hit your usage limit. Try again at Feb 30th, 2026 3:15 PM."}}`,
			"turn_ended limit - You've hit your usage limit. Try again a"},
		{`{"type":"turn.failed","error":{"message":"You've hit your usage limit. Try again at Jan 1st, 2027 12:05 AM."}}`,
			"turn_ended limit 2026-12-31T22:05:00Z You've hit your usage limit. Try again a"},
	} {
		d := &codexDecoder{loc: codexZone}
		events := d.Decode([]byte(tc.line), int64(len(tc.line))+1)
		if len(events) != 1 || codexBrief(events[0]) != tc.want || events[0].Offset != int64(len(tc.line))+1 {
			t.Errorf("%s:\n got %+v\nwant %s", tc.line, events, tc.want)
		}
	}
}

// A turn that completes after an error line ended it (a retry that worked)
// has completed: the last end stands, and a reset time waiting for the
// exit is dropped.
func TestCodexDecoderEndsOnTheLastLine(t *testing.T) {
	stream := `{"type":"error","message":"You've hit your usage limit. Try again at 3:15 PM."}` + "\n" +
		`{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":2}}` + "\n"
	d := &codexDecoder{loc: codexZone}
	events := decodeAll(d, []byte(stream))
	if n := len(events); n != 3 || events[2].Reason != ReasonOK {
		t.Fatalf("events %+v", events)
	}
	if end := d.Finish(Exit{EndedAt: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)}); end != nil {
		t.Fatalf("Finish = %+v, want nothing", end)
	}
}
