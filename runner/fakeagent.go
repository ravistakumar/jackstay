package runner

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// crashSelf kills the fake agent with SIGKILL. Tests that run FakeMain in
// process replace it.
var crashSelf = func() { syscall.Kill(os.Getpid(), syscall.SIGKILL) }

// waitFilePoll is how often a wait_file step looks for its file.
const waitFilePoll = 20 * time.Millisecond

// errUsage marks errors in the command line, which flag reports itself.
var errUsage = errors.New("runner: fake agent: bad usage")

// FakeMain runs the fake agent, `jackstay fake-agent --script FILE
// [--attempt-dir DIR] [--session ID | --resume ID]`, and returns its exit
// code. It reads the prompt on stdin to the end (nil or /dev/null is fine),
// reports the session given by --session or --resume as a session_bound
// event, then follows the script: a JSON list of steps, each an object with
// one key.
//
//	{"emit": {...}}            write the event (an object) as one line of the stream
//	{"emit_raw": "text"}       write text, which must not hold a newline, as one line
//	{"sleep": "200ms"}         wait that long
//	{"wait_file": "path"}      wait until the file exists, looking every 20 ms
//	{"write_file": {"path": "p", "content": "c"}}
//	                           write a file, making its directories
//	{"exit": 3}                exit with that code (0 to 255)
//	{"crash": true}            kill itself with SIGKILL
//	{"tool": {"name": "jackstay_note", "args": {...}}}
//	                           call a jackstay tool (args default to {})
//
// Relative paths are relative to the working directory: this is how a fake
// agent edits code. The stream goes to stdout, an event per line, as the
// fake runner's decoder reads it. After the last step the agent exits 0.
// Its own errors, such as a bad script or a step that fails, go to stderr
// and exit 2; the whole script is checked before any step runs, and an
// unknown step is an error.
//
// A tool step needs --attempt-dir. At the first one the agent starts
// `<its own executable> mcp --attempt-dir DIR` with pipes and does the
// MCP handshake; each tool step then writes a tool_call event, calls the
// tool, and writes a tool_result event whose output is the tool's
// structured result as JSON, with is_error. A JSON-RPC error from the
// server is a tool_result with is_error and the error as output; a server
// that cannot be started or stops answering is the agent's own error. The
// tool server's stdin is closed and the server reaped before the agent
// exits (unless it crashes, when the server sees its stdin end).
func FakeMain(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	code, err := fakeMain(args, stdin, stdout, stderr)
	if err != nil {
		if !errors.Is(err, errUsage) {
			fmt.Fprintln(stderr, err)
		}
		return 2
	}
	return code
}

func fakeMain(args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	fs := flag.NewFlagSet("jackstay fake-agent", flag.ContinueOnError)
	fs.SetOutput(stderr)
	script := fs.String("script", "", "the script to follow")
	attemptDir := fs.String("attempt-dir", "", "the attempt directory, for tool steps")
	session := fs.String("session", "", "the new session's ID")
	resume := fs.String("resume", "", "the ID of the session to resume")
	if err := fs.Parse(args); err != nil {
		return 0, errUsage
	}
	switch {
	case fs.NArg() > 0:
		return 0, fmt.Errorf("runner: fake agent: unexpected argument %q", fs.Arg(0))
	case *script == "":
		return 0, errors.New("runner: fake agent: --script is required")
	case *session != "" && *resume != "":
		return 0, errors.New("runner: fake agent: --session and --resume cannot both be given")
	}
	b, err := os.ReadFile(*script)
	if err != nil {
		return 0, fmt.Errorf("runner: fake agent: reading the script: %w", err)
	}
	steps, err := parseScript(b)
	if err != nil {
		return 0, err
	}
	if *attemptDir == "" {
		for i, s := range steps {
			if s.kind == stepTool {
				return 0, fmt.Errorf("runner: fake agent: step %d: a tool step needs --attempt-dir", i+1)
			}
		}
	}
	if stdin != nil {
		if _, err := io.Copy(io.Discard, stdin); err != nil {
			return 0, fmt.Errorf("runner: fake agent: reading the prompt: %w", err)
		}
	}
	if id := *session + *resume; id != "" {
		line, _ := json.Marshal(struct {
			Kind    string `json:"kind"`
			Session string `json:"session"`
		}{KindSessionBound, id})
		if err := writeLine(stdout, line); err != nil {
			return 0, fmt.Errorf("runner: fake agent: %w", err)
		}
	}
	a := &fakeAgent{stdout: stdout, stderr: stderr, attemptDir: *attemptDir}
	code, err := a.runSteps(steps)
	if cerr := a.closeTools(); cerr != nil && err == nil {
		err = fmt.Errorf("runner: fake agent: %w", cerr)
	}
	return code, err
}

// fakeAgent is the state of a running fake agent.
type fakeAgent struct {
	stdout, stderr io.Writer
	attemptDir     string
	tools          *mcpClient // started by the first tool step
	calls          int
}

func (a *fakeAgent) runSteps(steps []fakeStep) (int, error) {
	for i, s := range steps {
		code, done, err := a.run(s)
		if err != nil {
			return 0, fmt.Errorf("runner: fake agent: step %d: %w", i+1, err)
		}
		if done {
			return code, nil
		}
	}
	return 0, nil
}

// closeTools closes the tool server, if one was started, and reaps it.
func (a *fakeAgent) closeTools() error {
	if a.tools == nil {
		return nil
	}
	t := a.tools
	a.tools = nil
	return t.close()
}

// Step kinds of a fake agent's script.
const (
	stepEmit      = "emit"
	stepEmitRaw   = "emit_raw"
	stepSleep     = "sleep"
	stepWaitFile  = "wait_file"
	stepWriteFile = "write_file"
	stepExit      = "exit"
	stepCrash     = "crash"
	stepTool      = "tool"
	stepSpawn     = "spawn"
)

// fakeStep is one checked step of a script; kind says which fields count.
type fakeStep struct {
	kind    string
	line    []byte        // emit, emit_raw
	dur     time.Duration // sleep
	path    string        // wait_file, write_file
	content string        // write_file
	code    int           // exit
	tool    string        // tool: the tool's name
	args    []byte        // tool: its arguments, a JSON object
	command string        // spawn: a shell command
}

// parseScript checks a whole script and returns its steps.
func parseScript(b []byte) ([]fakeStep, error) {
	var raw []json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil || raw == nil {
		return nil, errors.New("runner: fake agent: the script must be a JSON list of steps")
	}
	steps := make([]fakeStep, len(raw))
	for i, r := range raw {
		s, err := parseStep(r)
		if err != nil {
			return nil, fmt.Errorf("runner: fake agent: step %d: %w", i+1, err)
		}
		steps[i] = s
	}
	return steps, nil
}

func parseStep(r json.RawMessage) (fakeStep, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(r, &m); err != nil || len(m) != 1 {
		return fakeStep{}, errors.New("a step must be an object with one key")
	}
	var s fakeStep
	var v json.RawMessage
	for k, val := range m { // the only key
		s.kind, v = k, val
	}
	switch s.kind {
	case stepEmit:
		var obj map[string]json.RawMessage
		var b bytes.Buffer
		if json.Unmarshal(v, &obj) != nil || obj == nil || json.Compact(&b, v) != nil {
			return s, errors.New("emit must be a JSON object")
		}
		s.line = b.Bytes()
	case stepEmitRaw:
		var text string
		if json.Unmarshal(v, &text) != nil || strings.Contains(text, "\n") {
			return s, errors.New("emit_raw must be a string without newlines")
		}
		s.line = []byte(text)
	case stepSleep:
		var d string
		var err error
		if json.Unmarshal(v, &d) == nil {
			s.dur, err = time.ParseDuration(d)
		}
		if d == "" || err != nil || s.dur < 0 {
			return s, errors.New(`sleep must be a duration such as "200ms"`)
		}
	case stepWaitFile:
		if json.Unmarshal(v, &s.path) != nil || s.path == "" {
			return s, errors.New("wait_file must be a path")
		}
	case stepWriteFile:
		var w struct{ Path, Content string }
		dec := json.NewDecoder(bytes.NewReader(v))
		dec.DisallowUnknownFields()
		if dec.Decode(&w) != nil || w.Path == "" {
			return s, errors.New(`write_file must be {"path": ..., "content": ...} with a path`)
		}
		s.path, s.content = w.Path, w.Content
	case stepExit:
		if json.Unmarshal(v, &s.code) != nil || s.code < 0 || s.code > 255 {
			return s, errors.New("exit must be an integer from 0 to 255")
		}
	case stepSpawn:
		if json.Unmarshal(v, &s.command) != nil || strings.TrimSpace(s.command) == "" {
			return s, errors.New("spawn must be a shell command")
		}
	case stepCrash:
		var crash bool
		if json.Unmarshal(v, &crash) != nil || !crash {
			return s, errors.New("crash must be true")
		}
	case stepTool:
		var t struct {
			Name string          `json:"name"`
			Args json.RawMessage `json:"args"`
		}
		dec := json.NewDecoder(bytes.NewReader(v))
		dec.DisallowUnknownFields()
		var obj map[string]json.RawMessage
		if dec.Decode(&t) != nil || t.Name == "" ||
			t.Args != nil && (json.Unmarshal(t.Args, &obj) != nil || obj == nil) {
			return s, errors.New(`tool must be {"name": ..., "args": {...}} with a name, and args an object if given`)
		}
		s.tool, s.args = t.Name, []byte("{}")
		if t.Args != nil {
			// json.Marshal's form, as the decoder keeps a tool call's input.
			s.args, _ = json.Marshal(t.Args)
		}
	default:
		return s, fmt.Errorf("unknown step %q", s.kind)
	}
	return s, nil
}

// run does the step. done reports that the agent is to exit with code.
func (a *fakeAgent) run(s fakeStep) (code int, done bool, err error) {
	stdout := a.stdout
	switch s.kind {
	case stepEmit, stepEmitRaw:
		return 0, false, writeLine(stdout, s.line)
	case stepSleep:
		time.Sleep(s.dur)
	case stepWaitFile:
		for {
			if _, err := os.Stat(s.path); err == nil {
				break
			}
			time.Sleep(waitFilePoll)
		}
	case stepWriteFile:
		if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
			return 0, false, fmt.Errorf("write_file: %w", err)
		}
		if err := os.WriteFile(s.path, []byte(s.content), 0o644); err != nil {
			return 0, false, fmt.Errorf("write_file: %w", err)
		}
	case stepExit:
		return s.code, true, nil
	case stepCrash:
		crashSelf()
		return 128 + int(syscall.SIGKILL), true, nil
	case stepTool:
		return 0, false, a.callTool(s)
	case stepSpawn:
		// Left behind in a session of its own, as a background tool would
		// be: it keeps the descriptors it inherits (child.lock among them)
		// and outlives the shim's sweep of the agent's process group.
		cmd := exec.Command("/bin/sh", "-c", s.command)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			return 0, false, fmt.Errorf("spawn: %w", err)
		}
		go cmd.Wait() // reaped if it ends while the agent runs
	}
	return 0, false, nil
}

// callTool does a tool step: tool_call event, the call, tool_result event.
func (a *fakeAgent) callTool(s fakeStep) error {
	if a.tools == nil {
		t, err := startMCP(a.attemptDir, a.stderr)
		if err != nil {
			return fmt.Errorf("tool %s: %w", s.tool, err)
		}
		a.tools = t
	}
	a.calls++
	id := fmt.Sprintf("fake-%d", a.calls)
	line, _ := json.Marshal(struct {
		Kind   string          `json:"kind"`
		ToolID string          `json:"tool_id"`
		Tool   string          `json:"tool"`
		Input  json.RawMessage `json:"input"`
	}{KindToolCall, id, s.tool, s.args})
	if err := writeLine(a.stdout, line); err != nil {
		return err
	}
	res, err := a.tools.call(id, s.tool, s.args)
	if err != nil {
		return fmt.Errorf("tool %s: %w", s.tool, err)
	}
	line, _ = json.Marshal(struct {
		Kind    string `json:"kind"`
		ToolID  string `json:"tool_id"`
		Output  string `json:"output"`
		IsError bool   `json:"is_error"`
	}{KindToolResult, id, string(res.StructuredContent), res.IsError})
	return writeLine(a.stdout, line)
}

// writeLine writes line and a newline to w in one write, so that a line is
// never split by a crash between two writes.
func writeLine(w io.Writer, line []byte) error {
	if _, err := w.Write(append(line[:len(line):len(line)], '\n')); err != nil {
		return fmt.Errorf("writing the stream: %w", err)
	}
	return nil
}
