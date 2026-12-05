package failpoint

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
)

var (
	fpA    = Declare("test.a")
	fpB    = Declare("test.b")
	fpKill = Declare("test.kill")
)

// configure replaces the failpoint settings for the rest of the test, as if
// the environment had said spec and log.
func configure(t *testing.T, spec, log string) {
	t.Helper()
	if err := setup(spec, log); err != nil {
		t.Fatalf("setup(%q): %v", spec, err)
	}
	t.Cleanup(func() { setup("", "") })
}

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		spec string
		want []rule
	}{
		{"", nil},
		{"a", []rule{{name: "a", n: 1, act: actKill}}},
		{"a:kill", []rule{{name: "a", n: 1, act: actKill}}},
		{"a@3", []rule{{name: "a", n: 3, act: actKill}}},
		{"a.b@2:torn", []rule{{name: "a.b", n: 2, act: Torn}}},
		{"a:enospc, b@4:torn", []rule{{name: "a", n: 1, act: ENOSPC}, {name: "b", n: 4, act: Torn}}},
	} {
		got, err := parse(tc.spec)
		if err != nil {
			t.Errorf("parse(%q): %v", tc.spec, err)
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("parse(%q) = %+v, want %+v", tc.spec, got, tc.want)
		}
	}
	for _, bad := range []string{"a:boom", "a@0", "a@-1", "a@x", "@2", ":kill", "a@2@3", "a,,b", "a:torn:kill"} {
		if _, err := parse(bad); err == nil {
			t.Errorf("parse(%q) succeeded, want an error", bad)
		}
	}
}

func TestHitFiresOnTheNthHit(t *testing.T) {
	configure(t, "test.a@3:torn,test.b:enospc", "")
	var got []Action
	for range 4 {
		got = append(got, fpA.Hit())
	}
	if want := []Action{None, None, Torn, None}; !slices.Equal(got, want) {
		t.Errorf("test.a hits = %v, want %v", got, want)
	}
	if a := fpB.Hit(); a != ENOSPC {
		t.Errorf("test.b first hit = %v, want ENOSPC", a)
	}
	if a := fpB.Hit(); a != None {
		t.Errorf("test.b second hit = %v, want None", a)
	}
}

func TestHitWithoutConfigurationDoesNothing(t *testing.T) {
	configure(t, "", "")
	for range 3 {
		if a := fpA.Hit(); a != None {
			t.Fatalf("Hit = %v, want None", a)
		}
	}
}

func TestHitLogsEveryHit(t *testing.T) {
	log := filepath.Join(t.TempDir(), "hits")
	configure(t, "test.b@2:torn", log)
	fpA.Hit()
	fpB.Hit()
	fpB.Hit()
	fpA.Hit()
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(b), "test.a\ntest.b\ntest.b\ntest.a\n"; got != want {
		t.Errorf("log = %q, want %q", got, want)
	}
}

func TestNames(t *testing.T) {
	got := Names()
	if !slices.IsSorted(got) {
		t.Errorf("Names() = %v, not sorted", got)
	}
	for _, n := range []string{"test.a", "test.b", "test.kill"} {
		if !slices.Contains(got, n) {
			t.Errorf("Names() = %v, missing %s", got, n)
		}
	}
	Declare("test.a") // declaring a name twice does not list it twice
	if n := len(slices.Compact(slices.Clone(Names()))); n != len(Names()) {
		t.Errorf("Names() has duplicates: %v", Names())
	}
	if p := Declare("test.a"); p.Name() != "test.a" {
		t.Errorf("Name() = %q", p.Name())
	}
}

func TestDeclareRejectsBadNames(t *testing.T) {
	for _, bad := range []string{"", "a,b", "a@b", "a:b", "a b"} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("Declare(%q) did not panic", bad)
				}
			}()
			Declare(bad)
		}()
	}
}

// TestHelperProcess is the child of the kill tests: it hits test.kill as many
// times as it is told and reports if it is still alive.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("JACKSTAY_TEST_HELPER") != "kill" {
		t.Skip("run as a child by the kill tests")
	}
	for range 5 {
		fpKill.Hit()
	}
	os.Exit(3) // survived: the parent sees an exit, not a signal
}

func runHelper(t *testing.T, spec string) (*os.ProcessState, string) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "hits")
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(),
		"JACKSTAY_TEST_HELPER=kill",
		"JACKSTAY_FAILPOINT="+spec,
		"JACKSTAY_FAILPOINT_LOG="+log,
	)
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("running the child: %v", err)
	}
	b, err := os.ReadFile(log)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return cmd.ProcessState, string(b)
}

func killedBySIGKILL(ps *os.ProcessState) bool {
	ws, ok := ps.Sys().(syscall.WaitStatus)
	return ok && ws.Signaled() && ws.Signal() == syscall.SIGKILL
}

func TestKillKillsTheProcess(t *testing.T) {
	ps, log := runHelper(t, "test.kill")
	if !killedBySIGKILL(ps) {
		t.Fatalf("child ended with %v, want death by SIGKILL", ps)
	}
	if log != "test.kill\n" {
		t.Errorf("log = %q, want one hit of test.kill", log)
	}
}

func TestKillOnTheNthHit(t *testing.T) {
	ps, log := runHelper(t, "test.kill@3:kill")
	if !killedBySIGKILL(ps) {
		t.Fatalf("child ended with %v, want death by SIGKILL", ps)
	}
	if log != strings.Repeat("test.kill\n", 3) {
		t.Errorf("log = %q, want three hits of test.kill", log)
	}
}

func TestNoKillWhenAnotherPointIsNamed(t *testing.T) {
	ps, log := runHelper(t, "test.a")
	if killedBySIGKILL(ps) || ps.ExitCode() != 3 {
		t.Fatalf("child ended with %v, want exit status 3", ps)
	}
	if log != strings.Repeat("test.kill\n", 5) {
		t.Errorf("log = %q, want five hits of test.kill", log)
	}
}
