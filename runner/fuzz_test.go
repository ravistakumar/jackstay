package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// FuzzFakeDecoder feeds the fake decoder arbitrary streams, line by line.
// It must not panic; every event's offset ends a whole line of the input,
// never goes down and stays within it; a raw event keeps at most
// MaxRawBytes; every event survives a JSON round trip; and Replay followed
// by Finish agrees with decoding the same lines.
func FuzzFakeDecoder(f *testing.F) {
	for _, s := range []string{
		"",
		"\n",
		"{\"kind\":\"message\",\"text\":\"hi\"}\n",
		"{\"kind\":\"session_bound\",\"session\":\"s\"}\n{\"kind\":\"turn_ended\",\"reason\":\"limit\",\"reset_at\":\"2026-12-06T10:00:00+02:00\"}\n",
		"{\"kind\":\"tool_call\",\"tool\":\"t\",\"input\":{ \"a\" : [1, 2] }}\npartial",
		"{\"kind\":\"usage\",\"usage\":{\"in\":1,\"cost_usd\":1e308}}\n\xff\xfe\n",
		"{\"kind\":\"turn_ended\",\"reason\":\"ok\",\"reset_at\":\"0001-01-01T00:00:00Z\"}\n",
		"{\"kind\":\"tool_call\",\"tool\":\"t\",\"input\":{\"a\":\"<b>&\u2028\u2029\"}}\n",
		"{\"kind\":\"turn_ended\",\"reason\":\"limit\",\"reset_at\":\"9999-12-31T23:00:00-02:00\"}\n",
		"{\"kind\":\"turn_ended\",\"reason\":\"limit\",\"reset_at\":\"0000-01-01T00:30:00+01:00\"}\n",
		strings.Repeat("a\xff", MaxRawBytes) + "\n",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		d := NewFake("jackstay", nil).NewDecoder()
		events := decodeAll(d, data)
		end := d.Finish(Exit{Code: 1})
		var last int64
		for _, e := range append(events, end...) {
			if e.Offset < last || e.Offset < 0 || e.Offset > int64(len(data)) {
				t.Fatalf("offset %d after %d in %d bytes", e.Offset, last, len(data))
			}
			if e.Offset > 0 && data[e.Offset-1] != '\n' {
				t.Fatalf("offset %d does not end a line", e.Offset)
			}
			last = e.Offset
			if e.Kind == KindRaw && len(e.Raw) > MaxRawBytes+len("�") {
				t.Fatalf("raw event keeps %d bytes", len(e.Raw))
			}
			b, err := json.Marshal(e)
			if err != nil {
				t.Fatalf("marshal %+v: %v", e, err)
			}
			var back Event
			if err := json.Unmarshal(b, &back); err != nil || !reflect.DeepEqual(back, e) {
				t.Fatalf("round trip of %s: %+v, %v", b, back, err)
			}
		}
		// Finish ends the turn exactly when the stream did not.
		ended := false
		for _, e := range events {
			ended = ended || e.Kind == KindTurnEnded
		}
		if ended != (len(end) == 0) {
			t.Fatalf("turn ended in the stream: %v; Finish returned %+v", ended, end)
		}
		r := NewFake("jackstay", nil).NewDecoder()
		Replay(r, data, int64(len(data)))
		if again := r.Finish(Exit{Code: 1}); !reflect.DeepEqual(again, end) {
			t.Fatalf("Finish after Replay = %+v, after decoding = %+v", again, end)
		}
	})
}

// FuzzClaudeDecoder feeds Claude's decoder arbitrary streams, seeded with
// the recorded transcripts. It must not panic; every event's offset ends a
// whole line, never goes down and stays within the input; a raw event
// keeps at most MaxRawBytes; every event survives a JSON round trip; and
// Replay followed by Finish agrees with decoding the same lines.
func FuzzClaudeDecoder(f *testing.F) {
	files, _ := filepath.Glob(filepath.Join("testdata", "claude", "*.jsonl"))
	for _, name := range files {
		if b, err := os.ReadFile(name); err == nil {
			f.Add(b)
		}
	}
	for _, s := range []string{
		"",
		"{\"type\":\"result\",\"is_error\":true,\"total_cost_usd\":1e308,\"usage\":{\"input_tokens\":-1}}\n",
		"{\"type\":\"rate_limit_event\",\"rate_limit_info\":{\"status\":\"rejected\",\"resetsAt\":9223372036854775807}}\n",
		"{\"type\":\"assistant\",\"message\":{\"content\":[{\"type\":\"tool_use\",\"name\":\"x\",\"input\":{\"a\":\"< >\"}}]}}\n",
		"{\"type\":\"user\",\"message\":\"text\"}\n{\"type\":\"system\",\"subtype\":\"permission_denied\",\"message\":{}}\n",
		strings.Repeat("{\xff", MaxRawBytes) + "\n",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		d := NewClaude("jackstay").NewDecoder()
		events := decodeAll(d, data)
		exit := Exit{Code: -1, Error: "exec failed"}
		end := d.Finish(exit)
		var last int64
		for _, e := range append(events, end...) {
			if e.Offset < last || e.Offset < 0 || e.Offset > int64(len(data)) {
				t.Fatalf("offset %d after %d in %d bytes", e.Offset, last, len(data))
			}
			if e.Offset > 0 && data[e.Offset-1] != '\n' {
				t.Fatalf("offset %d does not end a line", e.Offset)
			}
			last = e.Offset
			if e.Kind == KindRaw && len(e.Raw) > MaxRawBytes+len("�") {
				t.Fatalf("raw event keeps %d bytes", len(e.Raw))
			}
			b, err := json.Marshal(e)
			if err != nil {
				t.Fatalf("marshal %+v: %v", e, err)
			}
			var back Event
			if err := json.Unmarshal(b, &back); err != nil || !reflect.DeepEqual(back, e) {
				t.Fatalf("round trip of %s: %+v, %v", b, back, err)
			}
		}
		r := NewClaude("jackstay").NewDecoder()
		Replay(r, data, int64(len(data)))
		if again := r.Finish(exit); !reflect.DeepEqual(again, end) {
			t.Fatalf("Finish after Replay = %+v, after decoding = %+v", again, end)
		}
	})
}

// FuzzCodexDecoder feeds Codex's decoder arbitrary streams, seeded with
// the transcripts, and ends each with an arbitrary stderr. It must not
// panic; every event's offset ends a whole line, never goes down and
// stays within the input; a raw event keeps at most MaxRawBytes; every
// event survives a JSON round trip; a thread is bound only by a UUID; and
// Replay followed by Finish agrees with decoding the same lines.
func FuzzCodexDecoder(f *testing.F) {
	files, _ := filepath.Glob(filepath.Join("testdata", "codex", "*.jsonl"))
	for _, name := range files {
		if b, err := os.ReadFile(name); err == nil {
			f.Add(b, "")
		}
	}
	unknown, _ := os.ReadFile(filepath.Join("testdata", "codex", "resume-unknown.stderr"))
	f.Add([]byte(""), string(unknown))
	for _, s := range []string{
		"{\"type\":\"turn.completed\",\"usage\":{\"input_tokens\":-1,\"cached_input_tokens\":9223372036854775807}}\n",
		"{\"type\":\"error\",\"message\":\"usage limit. Try again at Dec 32nd, 99999 13:99 PM.\"}\n",
		"{\"type\":\"error\",\"message\":\"usage limit. try again at 12:00 AM\"}\n",
		"{\"type\":\"turn.failed\",\"error\":{\"message\":\"usage limit. Try again at Jan 1st, 0000 1:00 AM.\"}}\n",
		"{\"type\":\"item.completed\",\"item\":{\"type\":\"mcp_tool_call\",\"server\":\"s\",\"tool\":\"t\",\"arguments\":{\"a\":\"< >\"},\"result\":{\"content\":7}}}\n",
		"{\"type\":\"item.started\",\"item\":{\"type\":\"file_change\",\"changes\":\"\\ud800\"}}\n{\"type\":\"thread.started\",\"thread_id\":\"x\"}\n",
		"{\"type\":\"error\",\"message\":\"" + strings.Repeat("\u00e9", 3000) + "\"}\n",
		strings.Repeat("{\xff", MaxRawBytes) + "\n",
	} {
		f.Add([]byte(s), "Not logged in\n")
	}
	f.Fuzz(func(t *testing.T, data []byte, stderr string) {
		d := &codexDecoder{loc: time.UTC}
		events := decodeAll(d, data)
		exit := Exit{Code: 1, Stderr: stderr, EndedAt: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)}
		end := d.Finish(exit)
		var last int64
		for _, e := range append(events, end...) {
			if e.Offset < last || e.Offset < 0 || e.Offset > int64(len(data)) {
				t.Fatalf("offset %d after %d in %d bytes", e.Offset, last, len(data))
			}
			if e.Offset > 0 && data[e.Offset-1] != '\n' {
				t.Fatalf("offset %d does not end a line", e.Offset)
			}
			last = e.Offset
			if e.Kind == KindRaw && len(e.Raw) > MaxRawBytes+len("�") {
				t.Fatalf("raw event keeps %d bytes", len(e.Raw))
			}
			if e.Kind == KindSessionBound && !uuidRE.MatchString(e.Session) {
				t.Fatalf("bound the thread %q", e.Session)
			}
			if e.Kind == KindTurnEnded && len(e.Text) > codexMaxText {
				t.Fatalf("a turn's end keeps %d bytes of text", len(e.Text))
			}
			b, err := json.Marshal(e)
			if err != nil {
				t.Fatalf("marshal %+v: %v", e, err)
			}
			var back Event
			if err := json.Unmarshal(b, &back); err != nil || !reflect.DeepEqual(back, e) {
				t.Fatalf("round trip of %s: %+v, %v", b, back, err)
			}
		}
		r := &codexDecoder{loc: time.UTC}
		Replay(r, data, int64(len(data)))
		if again := r.Finish(exit); !reflect.DeepEqual(again, end) {
			t.Fatalf("Finish after Replay = %+v, after decoding = %+v", again, end)
		}
	})
}
