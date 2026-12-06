package runner

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/workflow"
)

// decodeAll feeds d every whole line of data and returns the events, as
// the engine's tailer will.
func decodeAll(d Decoder, data []byte) []Event {
	var out []Event
	var start int64
	for {
		i := strings.IndexByte(string(data[start:]), '\n')
		if i < 0 {
			return out
		}
		end := start + int64(i) + 1
		out = append(out, d.Decode(data[start:end-1], end)...)
		start = end
	}
}

func TestFakeDecoder(t *testing.T) {
	long := strings.Repeat("y", MaxRawBytes+10)
	reset := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		line string
		want []Event
	}{
		{"session_bound", `{"kind":"session_bound","session":"s-1","model":"m","version":"v"}`,
			[]Event{{Kind: KindSessionBound, Session: "s-1", Model: "m", Version: "v"}}},
		{"message", `{"kind":"message","text":"hello"}`,
			[]Event{{Kind: KindMessage, Text: "hello"}}},
		{"tool_call input compacted", `{"kind":"tool_call","tool_id":"c1","tool":"jackstay_note","input":{ "text" : "x" }}`,
			[]Event{{Kind: KindToolCall, ToolID: "c1", Tool: "jackstay_note", Input: json.RawMessage(`{"text":"x"}`)}}},
		{"tool_result", `{"kind":"tool_result","tool_id":"c1","output":"ok","is_error":true}`,
			[]Event{{Kind: KindToolResult, ToolID: "c1", Output: "ok", IsError: true}}},
		{"usage", `{"kind":"usage","usage":{"in":1,"out":2,"cache_read":3,"cache_write":4,"cost_usd":0.5,"cumulative":true}}`,
			[]Event{{Kind: KindUsage, Usage: &Usage{In: 1, Out: 2, CacheRead: 3, CacheWrite: 4, CostUSD: 0.5, Cumulative: true}}}},
		{"turn_ended ok", `{"kind":"turn_ended","reason":"ok"}`,
			[]Event{{Kind: KindTurnEnded, Reason: ReasonOK}}},
		{"tool_call input in json.Marshal's form", "{\"kind\":\"tool_call\",\"tool\":\"t\",\"input\":{\"a\": \"<b>&\u2028\u2029\"}}",
			[]Event{{Kind: KindToolCall, Tool: "t", Input: json.RawMessage(`{"a":"\u003cb\u003e\u0026\u2028\u2029"}`)}}},
		{"reset time past year 9999 dropped", `{"kind":"turn_ended","reason":"limit","reset_at":"9999-12-31T23:00:00-02:00"}`,
			[]Event{{Kind: KindTurnEnded, Reason: ReasonLimit}}},
		{"reset time before year 0 dropped", `{"kind":"turn_ended","reason":"limit","reset_at":"0000-01-01T00:30:00+01:00"}`,
			[]Event{{Kind: KindTurnEnded, Reason: ReasonLimit}}},
		{"turn_ended limit, reset time made UTC", `{"kind":"turn_ended","reason":"limit","reset_at":"2026-12-06T10:00:00+02:00","text":"5-hour limit"}`,
			[]Event{{Kind: KindTurnEnded, Reason: ReasonLimit, ResetAt: &reset, Text: "5-hour limit"}}},
		{"warning", `{"kind":"warning","text":"careful"}`,
			[]Event{{Kind: KindWarning, Text: "careful"}}},
		{"fields of other kinds dropped", `{"kind":"message","text":"hi","tool":"x","usage":{"in":1},"reason":"ok"}`,
			[]Event{{Kind: KindMessage, Text: "hi"}}},
		{"offset in the line ignored", `{"kind":"message","text":"hi","offset":5}`,
			[]Event{{Kind: KindMessage, Text: "hi"}}},

		// Everything else is raw.
		{"unknown kind", `{"kind":"thinking","text":"hm"}`, raw(`{"kind":"thinking","text":"hm"}`)},
		{"no kind", `{"text":"hm"}`, raw(`{"text":"hm"}`)},
		{"raw kind in the stream", `{"kind":"raw","raw":"x","raw_len":1}`, raw(`{"kind":"raw","raw":"x","raw_len":1}`)},
		{"invalid JSON", `not json`, raw(`not json`)},
		{"truncated JSON", `{"kind":"message","text":"hi`, raw(`{"kind":"message","text":"hi`)},
		{"not an object", `["message"]`, raw(`["message"]`)},
		{"trailing data", `{"kind":"message"} {"kind":"message"}`, raw(`{"kind":"message"} {"kind":"message"}`)},
		{"trailing brace", `{"kind":"message"}}`, raw(`{"kind":"message"}}`)},
		{"wrong field type", `{"kind":"message","text":5}`, raw(`{"kind":"message","text":5}`)},
		{"empty line", ``, raw(``)},
		{"session_bound without a session", `{"kind":"session_bound"}`, raw(`{"kind":"session_bound"}`)},
		{"tool_call without a tool", `{"kind":"tool_call","tool_id":"c"}`, raw(`{"kind":"tool_call","tool_id":"c"}`)},
		{"usage without usage", `{"kind":"usage"}`, raw(`{"kind":"usage"}`)},
		{"turn_ended without a reason", `{"kind":"turn_ended"}`, raw(`{"kind":"turn_ended"}`)},
		{"turn_ended unknown reason", `{"kind":"turn_ended","reason":"tired"}`, raw(`{"kind":"turn_ended","reason":"tired"}`)},
		{"overlong line", long, []Event{{Kind: KindRaw, Raw: long[:MaxRawBytes], RawLen: len(long)}}},
		{"invalid UTF-8", "\xff\xfe", []Event{{Kind: KindRaw, Raw: "�", RawLen: 2}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			const off = 1234
			for i := range c.want {
				c.want[i].Offset = off
			}
			got := NewFake("jackstay", nil).NewDecoder().Decode([]byte(c.line), off)
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("Decode(%.80q):\n got %+v\nwant %+v", c.line, got, c.want)
			}
			for _, e := range got {
				b, err := json.Marshal(e)
				var back Event
				if err != nil || json.Unmarshal(b, &back) != nil || !reflect.DeepEqual(back, e) {
					t.Fatalf("%+v does not round-trip: %s, %v", e, b, err)
				}
			}
		})
	}
}

func raw(line string) []Event {
	return []Event{{Kind: KindRaw, Raw: line, RawLen: len(line)}}
}

// A valid event in a line longer than MaxRawBytes still decodes: the cap is
// on what a raw event keeps, not on lines.
func TestFakeDecoderLongValidLine(t *testing.T) {
	text := strings.Repeat("z", 3*MaxRawBytes)
	line, _ := json.Marshal(Event{Kind: KindMessage, Text: text})
	got := NewFake("jackstay", nil).NewDecoder().Decode(line, int64(len(line)+1))
	if len(got) != 1 || got[0].Kind != KindMessage || got[0].Text != text {
		t.Fatalf("got %d events, first %.60v", len(got), got)
	}
}

// The decoder does not keep the line: the caller may reuse its buffer.
func TestFakeDecoderCopiesInput(t *testing.T) {
	line := []byte(`{"kind":"tool_call","tool":"t","input":{"a":1}}`)
	got := NewFake("jackstay", nil).NewDecoder().Decode(line, 1)
	for i := range line {
		line[i] = ' '
	}
	if len(got) != 1 || string(got[0].Input) != `{"a":1}` {
		t.Fatalf("got %+v", got)
	}
}

func TestFakeDecoderFinish(t *testing.T) {
	lines := "{\"kind\":\"message\",\"text\":\"a\"}\n"
	end := int64(len(lines))
	cases := []struct {
		name  string
		ended bool
		exit  Exit
		want  []Event
	}{
		{"turn already ended", true, Exit{Code: 1}, nil},
		{"clean exit", false, Exit{}, []Event{{Kind: KindTurnEnded, Offset: end, Reason: ReasonOK}}},
		{"non-zero exit", false, Exit{Code: 3},
			[]Event{{Kind: KindTurnEnded, Offset: end, Reason: ReasonError, Text: "the fake agent exited with code 3"}}},
		{"killed", false, Exit{Code: 137, Signal: "KILL"},
			[]Event{{Kind: KindTurnEnded, Offset: end, Reason: ReasonError, Text: "the fake agent was killed by SIGKILL"}}},
		{"never started", false, Exit{Code: -1, Error: "fork: no"},
			[]Event{{Kind: KindTurnEnded, Offset: end, Reason: ReasonError, Text: "the fake agent could not start: fork: no"}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			data := lines
			if c.ended {
				data += "{\"kind\":\"turn_ended\",\"reason\":\"error\"}\n"
			}
			d := NewFake("jackstay", nil).NewDecoder()
			decodeAll(d, []byte(data))
			if got := d.Finish(c.exit); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("Finish:\n got %+v\nwant %+v", got, c.want)
			}
		})
	}
}

// recorder is a Decoder that records what it is fed.
type recorder struct {
	lines []string
	offs  []int64
}

func (r *recorder) Decode(line []byte, off int64) []Event {
	r.lines = append(r.lines, string(line))
	r.offs = append(r.offs, off)
	return []Event{{Kind: KindRaw}}
}

func (r *recorder) Finish(Exit) []Event { return nil }

func TestReplay(t *testing.T) {
	data := []byte("one\n\nthree\npart")
	cases := []struct {
		name  string
		upTo  int64
		lines []string
		offs  []int64
	}{
		{"everything: the partial line waits", int64(len(data)), []string{"one", "", "three"}, []int64{4, 5, 11}},
		{"beyond the data", 1000, []string{"one", "", "three"}, []int64{4, 5, 11}},
		{"at a line end", 5, []string{"one", ""}, []int64{4, 5}},
		{"inside a line", 8, []string{"one", ""}, []int64{4, 5}},
		{"just before a newline", 3, nil, nil},
		{"zero", 0, nil, nil},
		{"negative", -1, nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var r recorder
			Replay(&r, data, c.upTo)
			if !reflect.DeepEqual(r.lines, c.lines) || !reflect.DeepEqual(r.offs, c.offs) {
				t.Fatalf("Replay fed %q at %v, want %q at %v", r.lines, r.offs, c.lines, c.offs)
			}
		})
	}
}

// Replay rebuilds the fake decoder's state: after replaying a stream whose
// turn ended, Finish adds nothing; replaying only up to before that line,
// Finish ends the turn at the replayed offset.
func TestReplayRebuildsFakeDecoder(t *testing.T) {
	first := "{\"kind\":\"message\",\"text\":\"a\"}\n"
	data := []byte(first + "{\"kind\":\"turn_ended\",\"reason\":\"ok\"}\n")
	d := NewFake("jackstay", nil).NewDecoder()
	Replay(d, data, int64(len(data)))
	if got := d.Finish(Exit{}); got != nil {
		t.Fatalf("Finish after a replayed turn_ended = %+v", got)
	}
	d = NewFake("jackstay", nil).NewDecoder()
	Replay(d, data, int64(len(data))-1)
	want := []Event{{Kind: KindTurnEnded, Offset: int64(len(first)), Reason: ReasonOK}}
	if got := d.Finish(Exit{}); !reflect.DeepEqual(got, want) {
		t.Fatalf("Finish = %+v, want %+v", got, want)
	}
}

func TestFakeRunner(t *testing.T) {
	var r Runner = NewFake("/opt/bin/jackstay", nil)
	if r.Name() != "fake" || RunnerFake != workflow.RunnerFake {
		t.Fatalf("Name = %q", r.Name())
	}
	if c := r.Capabilities(); c != (Capabilities{PresetSessionID: true, Resume: true, CostUSD: true}) {
		t.Fatalf("Capabilities = %+v", c)
	}
	p, err := r.Probe(context.Background())
	if err != nil || p != (Probe{Path: "/opt/bin/jackstay", Version: "fake", Auth: "none", Installed: true}) {
		t.Fatalf("Probe = %+v, %v", p, err)
	}
}

// Launch golden tests: the same Turn gives the same Launch.
func TestFakeLaunch(t *testing.T) {
	script := []byte(`[{"emit":{"kind":"message","text":"hi"}},{"exit":0}]`)
	turn := Turn{
		AttemptDir: "/home/u/.jackstay/runs/run_1/attempts/implement.1.a1",
		Workdir:    "/home/u/.jackstay/worktrees/run_1",
		PromptFile: "prompt.md",
		Session:    "0b6a2c1e-session",
		Policy:     Policy{Access: workflow.AccessWrite, Network: workflow.NetworkOff, Shell: []string{"go test ./..."}, BudgetUSD: 500},
		Model:      "fake-model",
		Effort:     "high",
	}
	cases := []struct {
		name string
		turn func(Turn) Turn
		argv []string
	}{
		{"new session", func(t Turn) Turn { return t },
			[]string{"/opt/bin/jackstay", "fake-agent", "--script", turn.AttemptDir + "/fake-script.json", "--attempt-dir", turn.AttemptDir, "--session", "0b6a2c1e-session"}},
		{"resume", func(t Turn) Turn { t.Resume = true; return t },
			[]string{"/opt/bin/jackstay", "fake-agent", "--script", turn.AttemptDir + "/fake-script.json", "--attempt-dir", turn.AttemptDir, "--resume", "0b6a2c1e-session"}},
		{"no session", func(t Turn) Turn { t.Session = ""; return t },
			[]string{"/opt/bin/jackstay", "fake-agent", "--script", turn.AttemptDir + "/fake-script.json", "--attempt-dir", turn.AttemptDir}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := NewFake("/opt/bin/jackstay", script)
			want := Launch{
				Argv:      c.argv,
				Files:     map[string][]byte{"fake-script.json": script},
				Interrupt: syscall.SIGINT,
			}
			got, err := f.Launch(c.turn(turn))
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("Launch = %+v, %v\nwant %+v", got, err, want)
			}
			// Pure: a second call gives the same, even after the caller
			// changed what the first returned.
			got.Files["fake-script.json"][0] = 'X'
			got.Argv[0] = "changed"
			again, err := f.Launch(c.turn(turn))
			if err != nil || !reflect.DeepEqual(again, want) {
				t.Fatalf("second Launch = %+v, %v\nwant %+v", again, err, want)
			}
		})
	}
}

func TestFakeLaunchRefuses(t *testing.T) {
	f := NewFake("/opt/bin/jackstay", []byte(`[]`))
	cases := []struct {
		name string
		turn Turn
		msg  string
	}{
		{"no attempt dir", Turn{Session: "s"}, "runner: fake: the turn has no attempt directory"},
		{"relative attempt dir", Turn{AttemptDir: "att", Session: "s"}, `runner: fake: attempt directory "att" is not absolute`},
		{"resume without a session", Turn{AttemptDir: "/a", Resume: true}, "runner: fake: resume needs a session"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := f.Launch(c.turn); err == nil || err.Error() != c.msg {
				t.Fatalf("Launch error = %v, want %q", err, c.msg)
			}
		})
	}
}
