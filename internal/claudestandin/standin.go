// Package claudestandin is a stand-in for Claude Code's `claude` binary, for
// tests: a test binary that finds itself started as "claude" runs Main
// instead of its tests. It never talks to a model and never uses the
// network.
//
// Main checks the parts of the command line jackstay's runner must give
// (print mode, stream-json, a session flag, the tool server's
// configuration), records its argv and environment in the attempt
// directory, writes a file in its working directory, calls
// jackstay_complete through the tool server its --mcp-config names, and
// prints a transcript in the shape Claude Code 2.1 prints (system/init,
// assistant, user, result).
//
// A prompt (stdin) holding CrashMarker makes a first turn (--session-id)
// print its init line and exit 3 with no result, as a crashed agent would;
// a resumed turn (--resume) always completes.
package claudestandin

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// Files Main writes in the attempt directory (JACKSTAY_ATTEMPT_DIR): its
// argv (a JSON array) and its environment (a sorted JSON array of
// NAME=value).
const (
	ArgvFile = "standin-argv.json"
	EnvFile  = "standin-env.json"
)

// WorkFile is the file Main writes in its working directory, so a stage it
// completes has a change to commit.
const WorkFile = "standin.txt"

// CrashMarker in the prompt makes a first turn crash.
const CrashMarker = "STANDIN-CRASH-FIRST-TURN"

// WriteDotClaudeMarker in the prompt makes a turn write
// .claude/commands/x.md in its working directory before it completes, as
// an agent without a sandbox could.
const WriteDotClaudeMarker = "STANDIN-WRITE-DOT-CLAUDE"

// Main runs the stand-in with the arguments after argv[0] and returns its
// exit code.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	err := run(args, stdin, stdout)
	if errors.Is(err, errCrash) {
		return 3
	}
	if err != nil {
		fmt.Fprintln(stderr, "claude stand-in:", err)
		return 1
	}
	return 0
}

// errCrash is the crash CrashMarker asks for.
var errCrash = errors.New("crashing as asked")

func run(args []string, stdin io.Reader, stdout io.Writer) error {
	att := os.Getenv("JACKSTAY_ATTEMPT_DIR")
	if att == "" {
		return errors.New("JACKSTAY_ATTEMPT_DIR is not set")
	}
	if err := writeJSON(filepath.Join(att, ArgvFile), append([]string{"claude"}, args...)); err != nil {
		return err
	}
	env := os.Environ()
	slices.Sort(env)
	if err := writeJSON(filepath.Join(att, EnvFile), env); err != nil {
		return err
	}
	flag := func(name string) string {
		if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
			return args[i+1]
		}
		return ""
	}
	if !slices.Contains(args, "-p") || flag("--output-format") != "stream-json" {
		return fmt.Errorf("not print mode with stream-json: %q", args)
	}
	session, resume := flag("--session-id"), false
	if s := flag("--resume"); s != "" {
		session, resume = s, true
	}
	if session == "" {
		return fmt.Errorf("no session flag: %q", args)
	}
	prompt, err := io.ReadAll(stdin)
	if err != nil {
		return err
	}
	w := json.NewEncoder(stdout)
	w.SetEscapeHTML(false)
	emit := func(v any) error { return w.Encode(v) }
	cwd, _ := os.Getwd()
	if err := emit(map[string]any{"type": "system", "subtype": "init", "session_id": session, "cwd": cwd,
		"tools": []string{"Bash", "Edit", "Read", "Write", "mcp__jackstay__jackstay_complete"}}); err != nil {
		return err
	}
	if !resume && strings.Contains(string(prompt), CrashMarker) {
		return errCrash
	}
	if err := os.WriteFile(WorkFile, []byte("written by the claude stand-in\n"), 0o644); err != nil {
		return err
	}
	if strings.Contains(string(prompt), WriteDotClaudeMarker) {
		if err := os.MkdirAll(filepath.Join(".claude", "commands"), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(".claude", "commands", "x.md"), []byte("x\n"), 0o644); err != nil {
			return err
		}
	}
	var cfg struct {
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	b, err := os.ReadFile(flag("--mcp-config"))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return err
	}
	srv, ok := cfg.MCPServers["jackstay"]
	if !ok {
		return fmt.Errorf("no jackstay server in %s", b)
	}
	const toolID = "toolu_01"
	input := map[string]any{"status": "done", "summary": "the stand-in did it"}
	if err := emit(map[string]any{"type": "assistant", "session_id": session, "message": map[string]any{
		"content": []any{map[string]any{"type": "tool_use", "id": toolID, "name": "mcp__jackstay__jackstay_complete", "input": input}}}}); err != nil {
		return err
	}
	out, err := callTool(srv.Command, srv.Args, toolID, "jackstay_complete", input)
	if err != nil {
		return err
	}
	if err := emit(map[string]any{"type": "user", "session_id": session, "message": map[string]any{
		"content": []any{map[string]any{"type": "tool_result", "tool_use_id": toolID, "content": out}}}}); err != nil {
		return err
	}
	return emit(map[string]any{"type": "result", "subtype": "success", "is_error": false, "session_id": session,
		"terminal_reason": "completed", "result": "done", "total_cost_usd": 0.25,
		"usage": map[string]any{"input_tokens": 100, "output_tokens": 20, "cache_read_input_tokens": 5, "cache_creation_input_tokens": 1}})
}

func writeJSON(name string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return os.WriteFile(name, b, 0o600)
}

// callTool starts the tool server command args, does the MCP handshake and
// calls tool once, returning the result's text.
func callTool(command string, args []string, callID, tool string, input any) (string, error) {
	cmd := exec.Command(command, args...)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return "", err
	}
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	defer func() {
		in.Close()
		cmd.Wait()
	}()
	r := bufio.NewReader(pipe)
	id := 0
	request := func(method string, params any) (json.RawMessage, error) {
		id++
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		if _, err := in.Write(append(b, '\n')); err != nil {
			return nil, err
		}
		for {
			line, err := r.ReadBytes('\n')
			if err != nil {
				return nil, fmt.Errorf("reading from the tool server: %w", err)
			}
			var resp struct {
				ID     int             `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  json.RawMessage `json:"error"`
			}
			if json.Unmarshal(line, &resp) != nil || resp.ID != id {
				continue
			}
			if resp.Error != nil {
				return nil, fmt.Errorf("%s: %s", method, resp.Error)
			}
			return resp.Result, nil
		}
	}
	if _, err := request("initialize", map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "claude-stand-in", "version": "1"}}); err != nil {
		return "", err
	}
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	if _, err := in.Write(append(b, '\n')); err != nil {
		return "", err
	}
	res, err := request("tools/call", map[string]any{"name": tool, "arguments": input,
		"_meta": map[string]any{"claudecode/toolUseId": callID}})
	if err != nil {
		return "", err
	}
	var tr struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(res, &tr); err != nil {
		return "", err
	}
	if tr.IsError {
		return "", fmt.Errorf("%s failed: %s", tool, res)
	}
	var text []string
	for _, c := range tr.Content {
		text = append(text, c.Text)
	}
	return strings.Join(text, "\n"), nil
}
