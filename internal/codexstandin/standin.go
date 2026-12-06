// Package codexstandin is a stand-in for the Codex CLI's `codex` binary,
// for tests: a test binary that finds itself started as "codex" runs Main
// instead of its tests. It never talks to a model and never uses the
// network.
//
// Main checks the parts of the command line jackstay's runner must give
// (exec, --json, the user's configuration and rules ignored, the working
// directory, the prompt on stdin, the tool server's configuration, and for
// a resume the thread), records its argv and environment in the attempt
// directory, writes a file in its working directory, calls
// jackstay_complete through the tool server its -c overrides name, and
// prints a transcript in the shape Codex CLI 0.167 prints (thread.started,
// turn.started, item.*, turn.completed). Like Codex, it writes noise on
// stderr that is no failure.
//
// A prompt (stdin) holding CrashMarker makes a new thread print its first
// lines and exit 3 with no end of turn, as a crashed agent would; a
// resumed one always completes, except UnknownThread, which it does not
// have: it prints what Codex prints for that, on stderr alone, and exits 1.
package codexstandin

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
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

// CrashMarker in the prompt makes a new thread crash.
const CrashMarker = "STANDIN-CRASH-FIRST-TURN"

// UnknownThread is a thread the stand-in does not have.
const UnknownThread = "019a0000-0000-7000-8000-00000000dead"

// Version is the version `--version` prints: the one jackstay was tested
// against.
const Version = "0.167.0"

// Main runs the stand-in with the arguments after argv[0] and returns its
// exit code. `--version` alone prints the version as the Codex CLI does,
// and nothing else happens.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 1 && args[0] == "--version" {
		fmt.Fprintf(stdout, "codex-cli %s\n", Version)
		return 0
	}
	fmt.Fprintln(stderr, "2026-12-05 23:46:51.571 xcodebuild[1:1]  DVTFilePathFSEvents: Failed to start fs event stream.")
	err := run(args, stdin, stdout)
	var plain plainError
	switch {
	case errors.Is(err, errCrash):
		return 3
	case errors.As(err, &plain):
		fmt.Fprintln(stderr, string(plain))
		return 1
	case err != nil:
		fmt.Fprintln(stderr, "codex stand-in:", err)
		return 1
	}
	return 0
}

// errCrash is the crash CrashMarker asks for.
var errCrash = errors.New("crashing as asked")

// plainError is an error printed as Codex prints it.
type plainError string

func (e plainError) Error() string { return string(e) }

var threadRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func run(args []string, stdin io.Reader, stdout io.Writer) error {
	att := os.Getenv("JACKSTAY_ATTEMPT_DIR")
	if att == "" {
		return errors.New("JACKSTAY_ATTEMPT_DIR is not set")
	}
	if err := standin.WriteJSON(filepath.Join(att, ArgvFile), append([]string{"codex"}, args...)); err != nil {
		return err
	}
	env := os.Environ()
	slices.Sort(env)
	if err := standin.WriteJSON(filepath.Join(att, EnvFile), env); err != nil {
		return err
	}
	if len(args) < 2 || args[0] != "exec" || args[len(args)-1] != "-" {
		return fmt.Errorf("not `exec ... -`: %q", args)
	}
	for _, f := range []string{"--json", "--ignore-user-config", "--ignore-rules", "--skip-git-repo-check"} {
		if !slices.Contains(args, f) {
			return fmt.Errorf("no %s: %q", f, args)
		}
	}
	// `exec resume` takes neither -C nor -s: both come before it.
	thread, resume := "", false
	if i := slices.Index(args, "resume"); i >= 0 {
		thread, resume = args[len(args)-2], true
		if !threadRE.MatchString(thread) {
			return fmt.Errorf("resume without a thread: %q", args)
		}
		for _, f := range []string{"-C", "-s"} {
			if j := slices.Index(args, f); j > i {
				return fmt.Errorf("%s after resume: %q", f, args)
			}
		}
	}
	dir := ""
	if i := slices.Index(args, "-C"); i >= 0 && i+1 < len(args) {
		dir = args[i+1]
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(dir); err != nil || real != mustReal(cwd) {
		return fmt.Errorf("-C %q is not the working directory %s", dir, cwd)
	}
	// The -c overrides: key=value, the value TOML. The strings and arrays
	// of strings jackstay writes read as JSON too.
	conf := map[string]string{}
	for i, a := range args[:len(args)-1] {
		if a == "-c" {
			if k, v, ok := strings.Cut(args[i+1], "="); ok {
				conf[k] = v
			}
		}
	}
	var command string
	var srvArgs []string
	if err := json.Unmarshal([]byte(conf["mcp_servers.jackstay.command"]), &command); err != nil {
		return fmt.Errorf("the tool server's command: %w", err)
	}
	if err := json.Unmarshal([]byte(conf["mcp_servers.jackstay.args"]), &srvArgs); err != nil {
		return fmt.Errorf("the tool server's args: %w", err)
	}
	if conf["mcp_servers.jackstay.default_tools_approval_mode"] != `"approve"` {
		return errors.New("the tool server's tools are not approved: exec would refuse each call")
	}
	if !slices.Contains(args, "danger-full-access") && conf["default_permissions"] == "" {
		return errors.New("neither a permissions profile nor full access")
	}
	prompt, err := io.ReadAll(stdin)
	if err != nil {
		return err
	}
	if resume && thread == UnknownThread {
		return plainError("Error: thread/resume: thread/resume failed: no rollout found for thread id " + thread + " (code -32600)")
	}
	if !resume {
		var b [16]byte
		if _, err := rand.Read(b[:]); err != nil {
			return err
		}
		thread = fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
	}
	w := json.NewEncoder(stdout)
	w.SetEscapeHTML(false)
	emit := func(v any) error { return w.Encode(v) }
	if err := emit(map[string]any{"type": "thread.started", "thread_id": thread}); err != nil {
		return err
	}
	if err := emit(map[string]any{"type": "turn.started"}); err != nil {
		return err
	}
	if !resume && strings.Contains(string(prompt), CrashMarker) {
		return errCrash
	}
	if err := os.WriteFile(WorkFile, []byte("written by the codex stand-in\n"), 0o644); err != nil {
		return err
	}
	input := map[string]any{"status": "done", "summary": "the stand-in did it"}
	item := func(result, status any) map[string]any {
		return map[string]any{"id": "item_1", "type": "mcp_tool_call", "server": "jackstay", "tool": "jackstay_complete",
			"arguments": input, "result": result, "error": nil, "status": status}
	}
	if err := emit(map[string]any{"type": "item.completed", "item": map[string]any{"id": "item_0", "type": "agent_message", "text": "I’ll do it."}}); err != nil {
		return err
	}
	if err := emit(map[string]any{"type": "item.started", "item": item(nil, "in_progress")}); err != nil {
		return err
	}
	out, err := standin.CallTool(command, srvArgs, "codex-stand-in", nil, "jackstay_complete", input)
	if err != nil {
		return err
	}
	res := map[string]any{"content": []any{map[string]any{"type": "text", "text": out}}, "structured_content": nil}
	if err := emit(map[string]any{"type": "item.completed", "item": item(res, "completed")}); err != nil {
		return err
	}
	return emit(map[string]any{"type": "turn.completed", "usage": map[string]any{"input_tokens": 106, "cached_input_tokens": 5,
		"cache_write_input_tokens": 1, "output_tokens": 20, "reasoning_output_tokens": 0}})
}

// mustReal is path with links resolved, or path.
func mustReal(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return path
}
