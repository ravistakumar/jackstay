package supervisor

import (
	"bytes"
	"errors"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// runScript runs Script(cmds) with /bin/sh and returns its stdout and exit
// code.
func runScript(t *testing.T, cmds []string) (string, int) {
	t.Helper()
	var out bytes.Buffer
	cmd := exec.Command("/bin/sh", "-c", Script(cmds))
	cmd.Stdout = &out
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return out.String(), 0
	case errors.As(err, &ee):
		return out.String(), ee.ExitCode()
	}
	t.Fatal(err)
	return "", 0
}

func TestScriptMarkers(t *testing.T) {
	out, code := runScript(t, []string{"echo a", "echo b"})
	want := "### jackstay: [1/2] echo a\na\n### jackstay: [2/2] echo b\nb\n"
	if out != want || code != 0 {
		t.Fatalf("out = %q, code %d; want %q, 0", out, code, want)
	}
}

func TestScriptStopsAtFirstFailure(t *testing.T) {
	out, code := runScript(t, []string{"echo a", "echo b; exit 3", "echo c"})
	want := "### jackstay: [1/3] echo a\na\n### jackstay: [2/3] echo b; exit 3\nb\n"
	if out != want || code != 3 {
		t.Fatalf("out = %q, code %d; want %q, 3", out, code, want)
	}
}

func TestScriptEmpty(t *testing.T) {
	if s := Script(nil); s != "exit 0" {
		t.Fatalf("Script(nil) = %q", s)
	}
	if out, code := runScript(t, nil); out != "" || code != 0 {
		t.Fatalf("out = %q, code %d", out, code)
	}
}

// Quotes, dollars, semicolons and newlines reach sh -c as they were written
// and are never interpreted by the script itself.
func TestScriptQuoting(t *testing.T) {
	cmds := []string{
		`echo "it's"`,
		"v='a;$HOME'\necho \"$v\"",
		`echo '$(echo injected)' ; echo "'"`,
		`printf '%s\n' 'end'`,
	}
	out, code := runScript(t, cmds)
	want := "### jackstay: [1/4] echo \"it's\"\nit's\n" +
		"### jackstay: [2/4] v='a;$HOME' echo \"$v\"\na;$HOME\n" +
		"### jackstay: [3/4] echo '$(echo injected)' ; echo \"'\"\n$(echo injected)\n'\n" +
		"### jackstay: [4/4] printf '%s\\n' 'end'\nend\n"
	if out != want || code != 0 {
		t.Fatalf("out =\n%s\ncode %d; want\n%s", out, code, want)
	}
	// A command that starts with a dash is a command, not options of sh:
	// "-n" is looked up (and not found, 127), rather than rejected as an
	// invalid option (2).
	out, code = runScript(t, []string{"-n echo hi"})
	if out != "### jackstay: [1/1] -n echo hi\n" || code != 127 {
		t.Fatalf("leading dash: out %q, code %d; want the marker and 127", out, code)
	}
}

// An interrupt to the script's shell stops it after the running command:
// the next command never starts.
func TestScriptInterruptStopsBeforeNextCommand(t *testing.T) {
	var out bytes.Buffer
	cmd := exec.Command("/bin/sh", "-c", Script([]string{"echo one; sleep 1", "echo two"}))
	cmd.Stdout = &out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	time.Sleep(300 * time.Millisecond)
	cmd.Process.Signal(syscall.SIGINT)
	cmd.Wait()
	if strings.Contains(out.String(), "two") {
		t.Fatalf("the next command ran after an interrupt: %q", out.String())
	}
	if code := cmd.ProcessState.ExitCode(); code == 0 {
		t.Fatalf("exit code 0 after an interrupt; out %q", out.String())
	}
}
