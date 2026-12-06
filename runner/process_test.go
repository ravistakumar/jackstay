package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/internal/shim"
	"github.com/ravistakumar/jackstay/mcp"
)

// When envTestMain is set, the test binary acts as the jackstay binary:
// `shim <dir>` runs a real shim, `fake-agent ...` the fake agent, `mcp ...`
// the tool server. So the fake agent runs as a real subprocess of a real
// detached shim, and starts a real tool server.
const envTestMain = "JACKSTAY_RUNNER_TEST_MAIN"

func TestMain(m *testing.M) {
	// A process started as the jackstay binary never runs the tests: without
	// the variable, it exits 2 rather than start more shims.
	if len(os.Args) >= 2 && (os.Args[1] == "shim" || os.Args[1] == "fake-agent" || os.Args[1] == "mcp") {
		switch {
		case os.Getenv(envTestMain) != "1":
		case os.Args[1] == "shim" && len(os.Args) == 3:
			// No shim started by a test may start a daemon.
			shim.StartDaemon = func(string) error { return nil }
			os.Exit(shim.Run(os.Args[2]))
		case os.Args[1] == "fake-agent":
			os.Exit(FakeMain(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
		case os.Args[1] == "mcp":
			os.Exit(mcp.Main(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
		}
		os.Exit(2)
	}
	// Shims inherit this process's environment.
	os.Setenv(envTestMain, "1")
	os.Exit(m.Run())
}

// startFake writes what the fake runner's Launch gives for a turn into a new
// attempt directory, as the engine will, starts a detached shim on it and
// returns the attempt directory and the working directory.
func startFake(t *testing.T, script string, turn Turn) (dir, work string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "implement.1.a1")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return startFakeIn(t, dir, script, turn)
}

// startFakeIn is startFake in an attempt directory that exists.
func startFakeIn(t *testing.T, dir, script string, turn Turn) (string, string) {
	t.Helper()
	work := t.TempDir()
	home := t.TempDir()
	// A stopped marker: the shim does not look for a daemon.
	if err := os.WriteFile(filepath.Join(home, "stopped"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "prompt.md"), []byte("Do the thing.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	turn.AttemptDir, turn.Workdir, turn.PromptFile = dir, work, "prompt.md"
	l, err := NewFake(os.Args[0], []byte(script)).Launch(turn)
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range l.Files {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{envTestMain: "1"}
	for k, v := range l.EnvSet {
		env[k] = v
	}
	if err := shim.WriteJSONAtomic(dir, shim.LaunchFile, shim.Launch{
		V:         shim.Version,
		Argv:      l.Argv,
		Cwd:       work,
		Stdin:     turn.PromptFile,
		EnvSet:    env,
		Interrupt: strings.TrimPrefix(signalName(l.Interrupt), "SIG"),
		GraceMS:   [2]int{200, 200},
		MaxWallMS: 30000,
		Home:      home,
		Attempt:   "implement.1.a1",
	}); err != nil {
		t.Fatal(err)
	}
	reap(t, dir)
	if _, err := shim.Start(os.Args[0], dir); err != nil {
		t.Fatal(err)
	}
	return dir, work
}

func signalName(s syscall.Signal) string {
	if s == syscall.SIGINT {
		return "INT"
	}
	return "TERM"
}

// reap kills, at cleanup, the attempt's shim and child group if their locks
// are still held, using only the pids the attempt directory records.
func reap(t *testing.T, dir string) {
	t.Cleanup(func() {
		if held, _ := shim.LockHeld(filepath.Join(dir, shim.ShimLockFile)); held {
			var s shim.Started
			if shim.ReadJSON(filepath.Join(dir, shim.StartedFile), &s) == nil && s.ShimPID > 1 {
				syscall.Kill(s.ShimPID, syscall.SIGKILL)
			}
		}
		var c shim.Child
		if held, _ := shim.LockHeld(filepath.Join(dir, shim.ChildLockFile)); held &&
			shim.ReadJSON(filepath.Join(dir, shim.ChildFile), &c) == nil && c.PGID > 1 {
			syscall.Kill(-c.PGID, syscall.SIGKILL)
		}
	})
}

// waitExit waits for exit.json and returns it as the decoder's Exit.
func waitExit(t *testing.T, dir string) Exit {
	t.Helper()
	var e shim.Exit
	waitFor(t, 20*time.Second, "exit.json", func() bool {
		err := shim.ReadJSON(filepath.Join(dir, shim.ExitFile), &e)
		return err == nil
	})
	return Exit{Code: e.ExitCode, Signal: e.Signal, Error: e.Error}
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", timeout, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func readStdout(t *testing.T, dir string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, shim.StdoutFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return b
}

// The fake agent through the shim: its stdout.log decodes to the script's
// events, after the session it was given, and the file it wrote is in its
// working directory.
func TestFakeAgentThroughShim(t *testing.T) {
	script := `[
		{"emit": {"kind": "message", "text": "editing"}},
		{"write_file": {"path": "pkg/new.go", "content": "package pkg\n"}},
		{"emit": {"kind": "tool_call", "tool_id": "c1", "tool": "jackstay_complete", "input": {"status": "done"}}},
		{"emit": {"kind": "turn_ended", "reason": "ok"}},
		{"exit": 0}
	]`
	dir, work := startFake(t, script, Turn{Session: "sess-shim"})
	exit := waitExit(t, dir)
	if exit != (Exit{}) {
		t.Fatalf("exit = %+v; stderr.log %q", exit, readFile(t, filepath.Join(dir, shim.StderrFile)))
	}
	data := readStdout(t, dir)
	d := NewFake(os.Args[0], nil).NewDecoder()
	got := append(decodeAll(d, data), d.Finish(exit)...)
	var lines []string
	for _, l := range strings.SplitAfter(string(data), "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	end := func(i int) int64 { return int64(len(strings.Join(lines[:i+1], ""))) }
	want := []Event{
		{Kind: KindSessionBound, Offset: end(0), Session: "sess-shim"},
		{Kind: KindMessage, Offset: end(1), Text: "editing"},
		{Kind: KindToolCall, Offset: end(2), ToolID: "c1", Tool: "jackstay_complete", Input: []byte(`{"status":"done"}`)},
		{Kind: KindTurnEnded, Offset: end(3), Reason: ReasonOK},
	}
	if len(lines) != 4 || !reflect.DeepEqual(got, want) {
		t.Fatalf("stdout.log %q decodes to\n%+v\nwant\n%+v", data, got, want)
	}
	if b := readFile(t, filepath.Join(work, "pkg", "new.go")); b != "package pkg\n" {
		t.Fatalf("pkg/new.go = %q", b)
	}
}

// Resuming, the agent reports the resumed session first.
func TestFakeAgentResumeThroughShim(t *testing.T) {
	dir, _ := startFake(t, `[]`, Turn{Session: "sess-old", Resume: true})
	if exit := waitExit(t, dir); exit != (Exit{}) {
		t.Fatalf("exit = %+v", exit)
	}
	if got := string(readStdout(t, dir)); got != `{"kind":"session_bound","session":"sess-old"}`+"\n" {
		t.Fatalf("stdout.log = %q", got)
	}
}

// crash kills the agent with SIGKILL, which the shim records; what it
// emitted before stays, and the decoder ends the turn as an error.
func TestFakeAgentCrashThroughShim(t *testing.T) {
	dir, _ := startFake(t, `[{"emit": {"kind": "message", "text": "about to crash"}}, {"crash": true}, {"emit": {"kind": "message", "text": "never"}}]`, Turn{})
	exit := waitExit(t, dir)
	if exit.Signal != "KILL" || exit.Code != 128+int(syscall.SIGKILL) {
		t.Fatalf("exit = %+v", exit)
	}
	data := readStdout(t, dir)
	d := NewFake(os.Args[0], nil).NewDecoder()
	got := append(decodeAll(d, data), d.Finish(exit)...)
	want := []Event{
		{Kind: KindMessage, Offset: int64(len(data)), Text: "about to crash"},
		{Kind: KindTurnEnded, Offset: int64(len(data)), Reason: ReasonError, Text: "the fake agent was killed by SIGKILL"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

// wait_file keeps the agent alive at a known point until the file appears.
func TestFakeAgentWaitFileThroughShim(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "go")
	script := `[{"emit": {"kind": "message", "text": "waiting"}}, {"wait_file": "` + gate + `"}, {"emit": {"kind": "message", "text": "went"}}]`
	dir, _ := startFake(t, script, Turn{})
	waitFor(t, 20*time.Second, "the first line", func() bool { return strings.Contains(string(readStdout(t, dir)), "waiting") })
	// Parked at the wait: alive, and nothing after it written.
	time.Sleep(100 * time.Millisecond)
	if v, err := shim.Probe(dir); err != nil || v.State != shim.Running {
		t.Fatalf("verdict = %+v, %v; want running", v, err)
	}
	if strings.Contains(string(readStdout(t, dir)), "went") {
		t.Fatal("the agent went on before the file existed")
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if exit := waitExit(t, dir); exit != (Exit{}) {
		t.Fatalf("exit = %+v", exit)
	}
	if !strings.Contains(string(readStdout(t, dir)), `"went"`) {
		t.Fatalf("stdout.log = %q", readStdout(t, dir))
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(b)
}

// Started as the jackstay binary without the variable, the test binary
// exits 2 and never runs the tests.
func TestTestMainGuard(t *testing.T) {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, envTestMain+"=") {
			env = append(env, kv)
		}
	}
	for _, args := range [][]string{{"mcp", "--attempt-dir", t.TempDir()}, {"fake-agent", "--script", "x"}, {"shim", t.TempDir()}} {
		cmd := exec.Command(os.Args[0], append(args, "-test.run", "TestTestMainGuard", "-test.v")...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 2 || len(out) != 0 {
			t.Fatalf("%s: %v, output %q", args[0], err, out)
		}
	}
}

// The fake agent's tool steps through the shim: the agent starts a real
// `jackstay mcp`, its stream has a tool_call and a tool_result per step,
// the calls are spooled in out/ with the agent's call IDs, and nothing of
// the agent is left running once it has exited.
func TestFakeAgentToolsThroughShim(t *testing.T) {
	script := `[
		{"tool": {"name": "jackstay_artifact_write", "args": {"name": "spec", "content": "# Spec\n"}}},
		{"tool": {"name": "jackstay_artifact_write", "args": {"name": "nope", "content": "x"}}},
		{"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "wrote the spec"}}},
		{"emit": {"kind": "turn_ended", "reason": "ok"}}
	]`
	dir := filepath.Join(t.TempDir(), "implement.1.a1")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := mcp.WriteContext(dir, mcp.Context{RunID: "run_1", Stage: "spec", Produces: []string{"spec"}}); err != nil {
		t.Fatal(err)
	}
	dir, _ = startFakeIn(t, dir, script, Turn{Session: "s-tools"})
	exit := waitExit(t, dir)
	if exit != (Exit{}) {
		t.Fatalf("exit = %+v; stderr.log %q", exit, readFile(t, filepath.Join(dir, shim.StderrFile)))
	}
	// The shim lets go of child.lock as it exits, just after exit.json; a
	// tool server left running would hold it for good.
	waitFor(t, 20*time.Second, "child.lock to be free (a process of the agent still running?)", func() bool {
		held, err := shim.LockHeld(filepath.Join(dir, shim.ChildLockFile))
		return err == nil && !held
	})
	data := readStdout(t, dir)
	d := NewFake(os.Args[0], nil).NewDecoder()
	events := decodeAll(d, data)
	var got []string
	for _, e := range events {
		e.Offset = 0
		b, _ := json.Marshal(e)
		got = append(got, string(b))
	}
	sha := sha256.Sum256([]byte("# Spec\n"))
	want := []string{
		`{"kind":"session_bound","offset":0,"session":"s-tools"}`,
		`{"kind":"tool_call","offset":0,"tool_id":"fake-1","tool":"jackstay_artifact_write","input":{"name":"spec","content":"# Spec\n"}}`,
		`{"kind":"tool_result","offset":0,"tool_id":"fake-1","output":"{\"sha256\":\"` + hex.EncodeToString(sha[:]) + `\",\"bytes\":7}"}`,
		`{"kind":"tool_call","offset":0,"tool_id":"fake-2","tool":"jackstay_artifact_write","input":{"name":"nope","content":"x"}}`,
		`{"kind":"tool_result","offset":0,"tool_id":"fake-2","output":"{\"error\":\"artifact \\\"nope\\\" is not one this stage produces: it produces spec\"}","is_error":true}`,
		`{"kind":"tool_call","offset":0,"tool_id":"fake-3","tool":"jackstay_complete","input":{"status":"done","summary":"wrote the spec"}}`,
		`{"kind":"tool_result","offset":0,"tool_id":"fake-3","output":"{\"accepted\":true}"}`,
		`{"kind":"turn_ended","offset":0,"reason":"ok"}`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	var tools, ids []string
	for _, name := range []string{"0000000001.json", "0000000002.json"} {
		var r mcp.Request
		if err := shim.ReadJSON(filepath.Join(dir, mcp.OutDir, name), &r); err != nil {
			t.Fatal(err)
		}
		tools, ids = append(tools, r.Tool), append(ids, r.CallID)
	}
	if !reflect.DeepEqual(tools, []string{"jackstay_artifact_write", "jackstay_complete"}) || !reflect.DeepEqual(ids, []string{"fake-1", "fake-3"}) {
		t.Fatalf("spooled %v %v", tools, ids)
	}
	if _, err := os.Stat(filepath.Join(dir, mcp.OutDir, "0000000003.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a third request was spooled: %v", err)
	}
}
