package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ravistakumar/jackstay/cli"
)

func TestHelpExitsZero(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"help"}, &out, &errOut); code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if !strings.Contains(out.String(), "usage: jackstay") {
		t.Fatalf("help output missing usage line: %q", out.String())
	}
}

func TestUnknownCommandExitsTwo(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"frobnicate"}, &out, &errOut); code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), `unknown command "frobnicate"`) {
		t.Fatalf("stderr = %q", errOut.String())
	}
}

func TestShimNeedsOneArgument(t *testing.T) {
	for _, args := range [][]string{{"shim"}, {"shim", "a", "b"}} {
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != 2 {
			t.Fatalf("run(%q) = %d, want 2", args, code)
		}
		if !strings.Contains(errOut.String(), "usage: jackstay shim <attempt-dir>") {
			t.Fatalf("stderr = %q", errOut.String())
		}
	}
}

// With no launch.json the shim claims the attempt and records a spawn
// failure, which shows the subcommand reaches shim.Run.
func TestShimRunsTheShim(t *testing.T) {
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	if code := run([]string{"shim", dir}, &out, &errOut); code != 0 {
		t.Fatalf("exit code = %d, stderr %q", code, errOut.String())
	}
	b, err := os.ReadFile(filepath.Join(dir, "exit.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"exit_code":-1`) {
		t.Fatalf("exit.json = %s", b)
	}
	if out.Len() != 0 || errOut.Len() != 0 {
		t.Fatalf("shim wrote to the terminal: %q %q", out.String(), errOut.String())
	}
}

func TestDaemonTakesNoArguments(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"daemon", "x"}, &out, &errOut); code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), "usage: jackstay daemon") {
		t.Fatalf("stderr = %q", errOut.String())
	}
}

// A daemon that cannot start exits 1 and leaves daemon.err, which shows
// the subcommand reaches the daemon with JACKSTAY_HOME.
func TestDaemonStartFailureExitsOne(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "ledger.log"), []byte("garbage\nmore\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JACKSTAY_HOME", home)
	var out, errOut bytes.Buffer
	if code := run([]string{"daemon"}, &out, &errOut); code != 1 {
		t.Fatalf("exit code = %d, want 1; stderr %q", code, errOut.String())
	}
	if _, err := os.Stat(filepath.Join(home, "daemon.err")); err != nil {
		t.Fatalf("daemon.err: %v", err)
	}
	if !strings.Contains(errOut.String(), "ledger") {
		t.Fatalf("stderr = %q", errOut.String())
	}
}

// version and --version print one line naming the build; help lists them.
func TestVersion(t *testing.T) {
	for _, arg := range []string{"version", "--version"} {
		var out, errOut bytes.Buffer
		if code := run([]string{arg}, &out, &errOut); code != 0 {
			t.Fatalf("%s: exit %d, stderr %q", arg, code, errOut.String())
		}
		got := out.String()
		if !strings.HasPrefix(got, "jackstay ") || strings.Count(got, "\n") != 1 || !strings.Contains(got, runtime.Version()) {
			t.Fatalf("%s printed %q", arg, got)
		}
	}
	var out, errOut bytes.Buffer
	run([]string{"help"}, &out, &errOut)
	if !strings.Contains(out.String(), "version") {
		t.Fatalf("help does not mention version:\n%s", out.String())
	}
}

// fake-agent reaches runner.FakeMain (here, its check of the command line,
// which comes before it reads stdin) and is in neither the usage text nor
// the CLI's commands.
func TestFakeAgentHidden(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"fake-agent"}, &out, &errOut); code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), "runner: fake agent: --script is required") || out.Len() != 0 {
		t.Fatalf("stdout %q, stderr %q", out.String(), errOut.String())
	}
	if strings.Contains(usage, "fake") || cli.Has("fake-agent") || slices.Contains(cli.Names, "fake-agent") {
		t.Fatal("fake-agent is listed")
	}
}

// mcp reaches mcp.Main (here, its checks of the command line and the
// attempt directory, which come before it reads stdin) and is in neither
// the usage text nor the CLI's commands.
func TestMCPHidden(t *testing.T) {
	file := filepath.Join(t.TempDir(), "f")
	os.WriteFile(file, nil, 0o600)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"mcp"}, "jackstay mcp: --attempt-dir is required"},
		{[]string{"mcp", "--attempt-dir", file}, "is not a directory"},
	} {
		var out, errOut bytes.Buffer
		if code := run(tc.args, &out, &errOut); code != 2 || out.Len() != 0 || !strings.Contains(errOut.String(), tc.want) {
			t.Fatalf("run(%q) = %d, stdout %q, stderr %q", tc.args, code, out.String(), errOut.String())
		}
	}
	if strings.Contains(usage, "mcp") || cli.Has("mcp") || slices.Contains(cli.Names, "mcp") {
		t.Fatal("mcp is listed")
	}
}
