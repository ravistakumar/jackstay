package mcp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// When envTestMain is set, the test binary started as `<bin> mcp ...` is
// `jackstay mcp`. Without it, such a process exits 2 rather than run the
// tests again.
const envTestMain = "JACKSTAY_MCP_TEST_MAIN"

func TestMain(m *testing.M) {
	if len(os.Args) >= 2 && os.Args[1] == "mcp" {
		if os.Getenv(envTestMain) == "1" {
			os.Exit(Main(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
		}
		os.Exit(2)
	}
	os.Setenv(envTestMain, "1")
	os.Exit(m.Run())
}

// startMain starts the test binary as `jackstay mcp --attempt-dir att`.
func startMain(t *testing.T, env []string, args ...string) (*exec.Cmd, io.WriteCloser, *bufio.Reader, *bytes.Buffer) {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"mcp"}, args...)...)
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	})
	return cmd, in, bufio.NewReader(out), &stderr
}

// waitCmd waits for cmd to exit and returns its exit code.
func waitCmd(t *testing.T, cmd *exec.Cmd) int {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
		return cmd.ProcessState.ExitCode()
	case <-time.After(timeout):
		cmd.Process.Kill()
		<-done
		t.Fatal("the process did not exit")
	}
	return -1
}

// jackstay mcp as a real process: a handshake and a write over real
// pipes, and exit 0 when stdin closes.
func TestMainProcess(t *testing.T) {
	ctx := testContext()
	att := newAttempt(t, &ctx)
	cmd, in, out, stderr := startMain(t, os.Environ(), "--attempt-dir", att)
	roundTrip := func(line string) map[string]json.RawMessage {
		t.Helper()
		if _, err := io.WriteString(in, line+"\n"); err != nil {
			t.Fatal(err)
		}
		b, err := out.ReadBytes('\n')
		if err != nil {
			t.Fatalf("reading: %v; stderr %q", err, stderr.String())
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("%q: %v", b, err)
		}
		return m
	}
	m := roundTrip(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	if !strings.Contains(string(m["result"]), `"protocolVersion":"2025-06-18"`) {
		t.Fatalf("initialize: %s", m["result"])
	}
	io.WriteString(in, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n")
	m = roundTrip(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"jackstay_artifact_write","arguments":{"name":"review","content":"LGTM"}}}`)
	if !strings.Contains(string(m["result"]), `"isError":false`) || !strings.Contains(string(m["result"]), sum([]byte("LGTM"))) {
		t.Fatalf("write: %s", m["result"])
	}
	if reqs := spooled(t, att); len(reqs) != 1 || reqs[0].Tool != "jackstay_artifact_write" {
		t.Fatalf("spooled %+v", reqs)
	}
	in.Close()
	if code := waitCmd(t, cmd); code != 0 {
		t.Fatalf("exit %d; stderr %q", code, stderr.String())
	}
}

// A bad --attempt-dir, or a bad command line, exits 2 with the reason.
func TestMainBadAttemptDir(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	os.WriteFile(file, nil, 0o600)
	link := filepath.Join(dir, "link")
	os.Symlink(t.TempDir(), link)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--attempt-dir", filepath.Join(dir, "missing")}, "no such file or directory"},
		{[]string{"--attempt-dir", file}, "is not a directory"},
		{[]string{"--attempt-dir", link}, "is a symbolic link"},
		{nil, "--attempt-dir is required"},
		{[]string{"--attempt-dir", dir, "extra"}, `unexpected argument "extra"`},
		{[]string{"--bogus"}, "flag provided but not defined"},
	} {
		cmd, in, _, stderr := startMain(t, os.Environ(), tc.args...)
		in.Close()
		if code := waitCmd(t, cmd); code != 2 || !strings.Contains(stderr.String(), tc.want) {
			t.Errorf("%q: exit %d, stderr %q; want 2 and %q", tc.args, code, stderr.String(), tc.want)
		}
	}
}

// Started as `mcp` without the variable, the test binary exits 2 and never
// runs the tests.
func TestMainGuard(t *testing.T) {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, envTestMain+"=") {
			env = append(env, kv)
		}
	}
	cmd := exec.Command(os.Args[0], "mcp", "--attempt-dir", t.TempDir(), "-test.run", "TestMainGuard", "-test.v")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 2 || len(out) != 0 {
		t.Fatalf("exit %v, output %q", err, out)
	}
}
