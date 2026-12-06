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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ravistakumar/jackstay/internal/standin"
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

// Version is the version `--version` prints: the one jackstay was tested
// against.
const Version = "2.1.326"

// Main runs the stand-in with the arguments after argv[0] and returns its
// exit code. `--version` alone prints the version as Claude Code does, and
// nothing else happens.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 1 && args[0] == "--version" {
		fmt.Fprintf(stdout, "%s (Claude Code)\n", Version)
		return 0
	}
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
	if err := standin.WriteJSON(filepath.Join(att, ArgvFile), append([]string{"claude"}, args...)); err != nil {
		return err
	}
	env := os.Environ()
	slices.Sort(env)
	if err := standin.WriteJSON(filepath.Join(att, EnvFile), env); err != nil {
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
	out, err := standin.CallTool(srv.Command, srv.Args, "claude-stand-in", map[string]any{"claudecode/toolUseId": toolID}, "jackstay_complete", input)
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
