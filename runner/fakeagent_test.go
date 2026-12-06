package runner

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/mcp"
)

// writeScript writes script to a file in a new directory and returns its
// path.
func writeScript(t *testing.T, script string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), FakeScriptFile)
	if err := os.WriteFile(p, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// fakeRun runs FakeMain in process, in a new working directory, and
// returns its exit code, stdout, stderr and the directory.
func fakeRun(t *testing.T, stdin string, args ...string) (int, string, string, string) {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	var out, errOut bytes.Buffer
	code := FakeMain(args, strings.NewReader(stdin), &out, &errOut)
	return code, out.String(), errOut.String(), dir
}

// A script that emits every kind of event, a raw line, writes files and
// exits: its stream decodes to the script's events.
func TestFakeAgentScript(t *testing.T) {
	script := writeScript(t, `[
		{"emit": {"kind": "message", "text": "planning"}},
		{"emit": {"kind": "tool_call", "tool_id": "c1", "tool": "jackstay_note", "input": {"text": "x"}}},
		{"emit": {"kind": "tool_result", "tool_id": "c1", "output": "ok"}},
		{"sleep": "1ms"},
		{"write_file": {"path": "main.go", "content": "package main\n"}},
		{"write_file": {"path": "sub/dir/notes.txt", "content": "hi"}},
		{"emit_raw": "plain text, not JSON"},
		{"emit": {"kind": "usage", "usage": {"in": 10, "out": 5, "cost_usd": 0.01, "cumulative": true}}},
		{"emit": {"kind": "warning", "text": "careful"}},
		{"emit": {"kind": "turn_ended", "reason": "ok"}},
		{"exit": 3},
		{"emit": {"kind": "message", "text": "never"}}
	]`)
	code, stdout, stderr, dir := fakeRun(t, "the prompt", "--script", script)
	if code != 3 || stderr != "" {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	got := decodeAll(NewFake("jackstay", nil).NewDecoder(), []byte(stdout))
	var kinds []string
	for _, e := range got {
		kinds = append(kinds, e.Kind)
	}
	want := []string{KindMessage, KindToolCall, KindToolResult, KindRaw, KindUsage, KindWarning, KindTurnEnded}
	if !reflect.DeepEqual(kinds, want) {
		t.Fatalf("kinds = %v, want %v\nstdout:\n%s", kinds, want, stdout)
	}
	if got[0].Text != "planning" || string(got[1].Input) != `{"text":"x"}` || got[3].Raw != "plain text, not JSON" ||
		got[4].Usage.In != 10 || got[6].Reason != ReasonOK {
		t.Fatalf("events = %+v", got)
	}
	if !strings.HasSuffix(stdout, "\n") || strings.Count(stdout, "\n") != 7 {
		t.Fatalf("stdout = %q", stdout)
	}
	for name, content := range map[string]string{"main.go": "package main\n", "sub/dir/notes.txt": "hi"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(b) != content {
			t.Fatalf("%s = %q, %v", name, b, err)
		}
	}
}

// With --session or --resume the agent first reports that session.
func TestFakeAgentSession(t *testing.T) {
	script := writeScript(t, `[{"emit": {"kind": "message", "text": "hi"}}]`)
	for _, flag := range []string{"--session", "--resume"} {
		t.Run(flag, func(t *testing.T) {
			code, stdout, stderr, _ := fakeRun(t, "", "--script", script, flag, "sess-42")
			if code != 0 || stderr != "" {
				t.Fatalf("exit %d, stderr %q", code, stderr)
			}
			got := decodeAll(NewFake("jackstay", nil).NewDecoder(), []byte(stdout))
			if len(got) != 2 || got[0].Kind != KindSessionBound || got[0].Session != "sess-42" || got[1].Kind != KindMessage {
				t.Fatalf("events = %+v", got)
			}
		})
	}
	// Without either, no session_bound unless the script emits one.
	code, stdout, _, _ := fakeRun(t, "", "--script", script)
	if code != 0 || stdout != "{\"kind\":\"message\",\"text\":\"hi\"}\n" {
		t.Fatalf("exit %d, stdout %q", code, stdout)
	}
}

// The agent reads its prompt from stdin to the end, and an empty stdin
// (/dev/null) does not block it.
func TestFakeAgentStdin(t *testing.T) {
	script := writeScript(t, `[]`)
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devnull.Close()
	var out, errOut bytes.Buffer
	if code := FakeMain([]string{"--script", script}, devnull, &out, &errOut); code != 0 || out.Len() != 0 || errOut.Len() != 0 {
		t.Fatalf("exit %d, %q, %q", code, out.String(), errOut.String())
	}
	r := strings.NewReader(strings.Repeat("prompt ", 10000))
	if code := FakeMain([]string{"--script", script}, r, &out, &errOut); code != 0 || r.Len() != 0 {
		t.Fatalf("exit %d, %d bytes of stdin unread", code, r.Len())
	}
	if code := FakeMain([]string{"--script", script}, nil, &out, &errOut); code != 0 {
		t.Fatalf("nil stdin: exit %d", code)
	}
}

// wait_file returns once the file exists (here, at once); its path is
// relative to the working directory.
func TestFakeAgentWaitFileExisting(t *testing.T) {
	script := writeScript(t, `[{"write_file": {"path": "go", "content": ""}}, {"wait_file": "go"}, {"emit": {"kind": "message", "text": "went"}}]`)
	code, stdout, stderr, _ := fakeRun(t, "", "--script", script)
	if code != 0 || stderr != "" || !strings.Contains(stdout, "went") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}

// spawn starts a shell command in a session of its own and goes on without
// waiting for it: a process the agent leaves behind.
func TestFakeAgentSpawn(t *testing.T) {
	dir := t.TempDir()
	started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
	t.Cleanup(func() { os.WriteFile(release, nil, 0o600) })
	script := writeScript(t, `[{"spawn": "touch `+started+`; while [ ! -e `+release+` ]; do sleep 0.02; done; touch `+release+`.seen"},
	  {"wait_file": "`+started+`"}, {"emit": {"kind": "message", "text": "left it"}}]`)
	code, stdout, stderr, _ := fakeRun(t, "", "--script", script)
	if code != 0 || stderr != "" || !strings.Contains(stdout, "left it") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if _, err := os.Stat(release + ".seen"); err == nil {
		t.Fatal("the agent waited for what it spawned")
	}
	os.WriteFile(release, nil, 0o600)
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(release + ".seen"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the spawned process never ended")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// crash kills the agent; in process the kill is replaced.
func TestFakeAgentCrashInProcess(t *testing.T) {
	crashed := 0
	old := crashSelf
	crashSelf = func() { crashed++ }
	t.Cleanup(func() { crashSelf = old })
	script := writeScript(t, `[{"emit": {"kind": "message", "text": "a"}}, {"crash": true}, {"emit": {"kind": "message", "text": "b"}}]`)
	code, stdout, _, _ := fakeRun(t, "", "--script", script)
	if crashed != 1 || strings.Contains(stdout, `"b"`) || code == 0 {
		t.Fatalf("crashed %d times, exit %d, stdout %q", crashed, code, stdout)
	}
}

// A bad script or command line is the agent's own error: a message on
// stderr, exit 2, and nothing on stdout (the script is checked before any
// step runs).
func TestFakeAgentErrors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.json")
	cases := []struct {
		name   string
		args   []string
		script string
		msg    string
	}{
		{"no script flag", []string{}, "", "runner: fake agent: --script is required"},
		{"extra argument", []string{"x"}, `[]`, `runner: fake agent: unexpected argument "x"`},
		{"unknown flag", []string{"--bogus"}, `[]`, "flag provided but not defined: -bogus"},
		{"session and resume", []string{"--session", "a", "--resume", "b"}, `[]`, "runner: fake agent: --session and --resume cannot both be given"},
		{"missing file", []string{"--script", missing}, "", "runner: fake agent: reading the script: open " + missing},
		{"not JSON", nil, `nope`, "runner: fake agent: the script must be a JSON list of steps"},
		{"not a list", nil, `{"emit": {}}`, "runner: fake agent: the script must be a JSON list of steps"},
		{"step not an object", nil, `[1]`, "runner: fake agent: step 1: a step must be an object with one key"},
		{"two keys", nil, `[{"exit": 0, "sleep": "1s"}]`, "runner: fake agent: step 1: a step must be an object with one key"},
		{"no keys", nil, `[{}]`, "runner: fake agent: step 1: a step must be an object with one key"},
		{"unknown step", nil, `[{"exit": 0}, {"dance": true}]`, `runner: fake agent: step 2: unknown step "dance"`},
		{"tool step without --attempt-dir", nil, `[{"emit": {"kind": "message"}}, {"tool": {"name": "jackstay_note"}}]`, "runner: fake agent: step 2: a tool step needs --attempt-dir"},
		{"tool step no name", []string{"--attempt-dir", "/a"}, `[{"tool": {"args": {}}}]`, `runner: fake agent: step 1: tool must be {"name": ..., "args": {...}}`},
		{"tool step args not an object", []string{"--attempt-dir", "/a"}, `[{"tool": {"name": "x", "args": [1]}}]`, `runner: fake agent: step 1: tool must be {"name": ..., "args": {...}}`},
		{"tool step unknown key", []string{"--attempt-dir", "/a"}, `[{"tool": {"name": "x", "id": 1}}]`, `runner: fake agent: step 1: tool must be {"name": ..., "args": {...}}`},
		{"tool step not an object", []string{"--attempt-dir", "/a"}, `[{"tool": "jackstay_note"}]`, `runner: fake agent: step 1: tool must be {"name": ..., "args": {...}}`},
		{"emit not an object", nil, `[{"emit": "hi"}]`, "runner: fake agent: step 1: emit must be a JSON object"},
		{"emit_raw not a string", nil, `[{"emit_raw": 5}]`, "runner: fake agent: step 1: emit_raw must be a string without newlines"},
		{"emit_raw newline", nil, `[{"emit_raw": "a\nb"}]`, "runner: fake agent: step 1: emit_raw must be a string without newlines"},
		{"sleep bad", nil, `[{"sleep": "soon"}]`, `runner: fake agent: step 1: sleep must be a duration such as "200ms"`},
		{"sleep negative", nil, `[{"sleep": "-1s"}]`, `runner: fake agent: step 1: sleep must be a duration such as "200ms"`},
		{"sleep number", nil, `[{"sleep": 200}]`, `runner: fake agent: step 1: sleep must be a duration such as "200ms"`},
		{"wait_file empty", nil, `[{"wait_file": ""}]`, "runner: fake agent: step 1: wait_file must be a path"},
		{"write_file no path", nil, `[{"write_file": {"content": "x"}}]`, `runner: fake agent: step 1: write_file must be {"path": ..., "content": ...} with a path`},
		{"write_file unknown key", nil, `[{"write_file": {"path": "a", "mode": 1}}]`, `runner: fake agent: step 1: write_file must be {"path": ..., "content": ...} with a path`},
		{"exit not an integer", nil, `[{"exit": 1.5}]`, "runner: fake agent: step 1: exit must be an integer from 0 to 255"},
		{"exit out of range", nil, `[{"exit": 256}]`, "runner: fake agent: step 1: exit must be an integer from 0 to 255"},
		{"crash false", nil, `[{"crash": false}]`, "runner: fake agent: step 1: crash must be true"},
		{"spawn empty", nil, `[{"spawn": ""}]`, "runner: fake agent: step 1: spawn must be a shell command"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			args := c.args
			if c.script != "" {
				args = append([]string{"--script", writeScript(t, c.script)}, args...)
			}
			code, stdout, stderr, _ := fakeRun(t, "", args...)
			if code != 2 || stdout != "" || !strings.Contains(stderr, c.msg) {
				t.Fatalf("exit %d, stdout %q, stderr %q; want 2 and %q", code, stdout, stderr, c.msg)
			}
		})
	}
}

// A step that fails while running (here, writing where a directory is) is
// also the agent's own error, after the steps before it ran.
func TestFakeAgentWriteFails(t *testing.T) {
	script := writeScript(t, `[{"emit": {"kind": "message", "text": "a"}}, {"write_file": {"path": ".", "content": "x"}}]`)
	code, stdout, stderr, _ := fakeRun(t, "", "--script", script)
	if code != 2 || stdout != "{\"kind\":\"message\",\"text\":\"a\"}\n" || !strings.Contains(stderr, "runner: fake agent: step 2: write_file:") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}

// Tool steps in process: the agent starts the test binary as `mcp`, reports
// each call and its result (a JSON-RPC error as a failed call), and has
// reaped the tool server by the time it returns: the server's end of the
// stderr pipe is closed.
func TestFakeAgentToolSteps(t *testing.T) {
	att := t.TempDir()
	if err := mcp.WriteContext(att, mcp.Context{RunID: "r", Stage: "spec", Produces: []string{"spec"}}); err != nil {
		t.Fatal(err)
	}
	script := writeScript(t, `[
		{"tool": {"name": "jackstay_note", "args": {"text": "a <note>"}}},
		{"tool": {"name": "jackstay_context"}},
		{"tool": {"name": "no_such_tool", "args": {}}},
		{"exit": 4}
	]`)
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	var out bytes.Buffer
	code := FakeMain([]string{"--script", script, "--attempt-dir", att}, nil, &out, pw)
	pw.Close()
	pr.SetReadDeadline(time.Now().Add(2 * time.Second))
	rest, err := io.ReadAll(pr)
	if err != nil {
		t.Fatalf("the tool server still holds stderr open: %v", err)
	}
	if code != 4 {
		t.Fatalf("exit %d, stderr %q", code, rest)
	}
	events := decodeAll(NewFake("jackstay", nil).NewDecoder(), out.Bytes())
	if len(events) != 6 {
		t.Fatalf("%d events:\n%s", len(events), out.String())
	}
	for i, want := range []Event{
		{Kind: KindToolCall, ToolID: "fake-1", Tool: "jackstay_note", Input: json.RawMessage(`{"text":"a \u003cnote\u003e"}`)},
		{Kind: KindToolResult, ToolID: "fake-1", Output: `{"id":"note-1"}`},
		{Kind: KindToolCall, ToolID: "fake-2", Tool: "jackstay_context", Input: json.RawMessage(`{}`)},
		{},
		{Kind: KindToolCall, ToolID: "fake-3", Tool: "no_such_tool", Input: json.RawMessage(`{}`)},
		{Kind: KindToolResult, ToolID: "fake-3", Output: `"error -32602: unknown tool: no_such_tool"`, IsError: true},
	} {
		e := events[i]
		e.Offset = 0
		if i == 3 {
			if e.Kind != KindToolResult || e.IsError || !strings.Contains(e.Output, `"notes":[{"id":"note-1","stage":"spec","text":"a \u003cnote\u003e"}]`) {
				t.Errorf("event 4 = %+v", e)
			}
			continue
		}
		if !reflect.DeepEqual(e, want) {
			t.Errorf("event %d = %+v\nwant %+v", i+1, e, want)
		}
	}
}

// A tool server that cannot start is the agent's own error.
func TestFakeAgentToolServerFails(t *testing.T) {
	script := writeScript(t, `[{"tool": {"name": "jackstay_note", "args": {"text": "x"}}}]`)
	code, stdout, stderr, _ := fakeRun(t, "", "--script", script, "--attempt-dir", filepath.Join(t.TempDir(), "missing"))
	if code != 2 || stdout != "" || !strings.Contains(stderr, "runner: fake agent: step 1: tool jackstay_note:") ||
		!strings.Contains(stderr, "jackstay mcp: attempt directory") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}
