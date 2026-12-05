package journal

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// The crash tests run this test binary again as a child (TestHelperChild),
// with JACKSTAY_FAILPOINT set, and look at what the child left behind.

const childEnv = "JACKSTAY_TEST_CHILD"

// child runs TestHelperChild in a new process with mode and the extra
// environment, and returns how it ended.
func child(t *testing.T, mode string, env ...string) *os.ProcessState {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperChild$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), childEnv+"="+mode)
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("running the child: %v", err)
	}
	t.Logf("child output:\n%s", out)
	return cmd.ProcessState
}

func killed(ps *os.ProcessState) bool {
	ws, ok := ps.Sys().(syscall.WaitStatus)
	return ok && ws.Signaled() && ws.Signal() == syscall.SIGKILL
}

// mustBeKilled fails the test unless the child died by SIGKILL.
func mustBeKilled(t *testing.T, ps *os.ProcessState) {
	t.Helper()
	if !killed(ps) {
		t.Fatalf("child ended with %v, want death by SIGKILL", ps)
	}
}

// crashOptions are testOptions with fsync on, as crash tests keep it.
func crashOptions() Options {
	opt := testOptions()
	opt.NoSync = false
	return opt
}

// TestHelperChild is the child process of the crash tests. It does nothing
// unless JACKSTAY_TEST_CHILD names what to do.
func TestHelperChild(t *testing.T) {
	mode := os.Getenv(childEnv)
	if mode == "" {
		t.Skip("run as a child by the crash tests")
	}
	if err := runChild(mode); err != nil {
		t.Logf("child %s: %v", mode, err)
		os.Exit(4)
	}
	os.Exit(0)
}

// childModes are what TestHelperChild can do, by name. Each returns nil if it
// finished as the test expects a surviving child to.
var childModes = map[string]func() error{
	// append3 appends three records to JACKSTAY_TEST_PATH, one Append each.
	"append3": func() error {
		f, _, err := Open(os.Getenv("JACKSTAY_TEST_PATH"), crashOptions())
		if err != nil {
			return err
		}
		for i := range 3 {
			if _, err := f.Append(uint64(i), sampleDraft(i, t0)); err != nil {
				return err
			}
		}
		return errors.New("all three appends returned")
	},
	// enospc expects the third append to fail closed with ENOSPC.
	"enospc": func() error {
		f, _, err := Open(os.Getenv("JACKSTAY_TEST_PATH"), crashOptions())
		if err != nil {
			return err
		}
		for i := range 2 {
			if _, err := f.Append(uint64(i), sampleDraft(i, t0)); err != nil {
				return err
			}
		}
		_, err = f.Append(2, sampleDraft(2, t0))
		if !errors.Is(err, ErrFailed) || !errors.Is(err, syscall.ENOSPC) {
			return errors.New("third append: want ErrFailed wrapping ENOSPC, got " + errString(err))
		}
		if _, err := f.Append(2, sampleDraft(2, t0)); !errors.Is(err, ErrFailed) {
			return errors.New("append after ENOSPC: want ErrFailed, got " + errString(err))
		}
		return nil
	},
}

func errString(err error) string {
	if err == nil {
		return "nil"
	}
	return err.Error()
}

func runChild(mode string) error {
	fn, ok := childModes[mode]
	if !ok {
		return errors.New("unknown child mode " + mode)
	}
	return fn()
}

// crashAppend runs the append3 child with the failpoint spec and returns the
// journal's path and the failpoint log.
func crashAppend(t *testing.T, mode, spec string) (path, log string, ps *os.ProcessState) {
	t.Helper()
	dir := t.TempDir()
	path = filepath.Join(dir, "events.log")
	logPath := filepath.Join(dir, "hits")
	ps = child(t, mode,
		"JACKSTAY_TEST_PATH="+path,
		"JACKSTAY_FAILPOINT="+spec,
		"JACKSTAY_FAILPOINT_LOG="+logPath,
	)
	b, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("reading the failpoint log: %v", err)
	}
	return path, string(b), ps
}

// reopen opens the journal the child left and returns it and any repair.
func reopen(t *testing.T, path string) (*File, *Repair) {
	t.Helper()
	f, repair, err := Open(path, crashOptions())
	if err != nil {
		t.Fatalf("reopening after the crash: %v", err)
	}
	t.Cleanup(func() { f.Close() })
	return f, repair
}

var appendPoints = []string{
	"journal.append.before_write",
	"journal.append.torn",
	"journal.append.before_sync",
	"journal.append.after_sync",
}

func TestCrash(t *testing.T) {
	t.Run("append_before_write", func(t *testing.T) {
		path, log, ps := crashAppend(t, "append3", "journal.append.before_write@3")
		mustBeKilled(t, ps)
		f, repair := reopen(t, path)
		if repair != nil || f.Head().Seq != 2 {
			t.Errorf("after the crash: head %d, repair %+v; want 2 records and no repair", f.Head().Seq, repair)
		}
		want := strings.Repeat(strings.Join(appendPoints, "\n")+"\n", 2) + appendPoints[0] + "\n"
		if log != want {
			t.Errorf("failpoint log = %q, want %q", log, want)
		}
	})
	t.Run("append_torn", func(t *testing.T) {
		path, _, ps := crashAppend(t, "append3", "journal.append.torn@3:torn")
		mustBeKilled(t, ps)
		data := fileBytes(t, path)
		if data[len(data)-1] == '\n' {
			t.Fatalf("the child did not leave a torn tail")
		}
		f, repair := reopen(t, path)
		if repair == nil {
			t.Fatalf("reopen did not repair a torn tail")
		}
		if f.Head().Seq != 2 {
			t.Errorf("head after repair = %d, want the 2 records before the torn one", f.Head().Seq)
		}
		appendN(t, f, 1)
	})
	t.Run("append_before_sync", func(t *testing.T) {
		path, _, ps := crashAppend(t, "append3", "journal.append.before_sync@3")
		mustBeKilled(t, ps)
		f, repair := reopen(t, path)
		if repair != nil || f.Head().Seq != 3 {
			t.Errorf("after the crash: head %d, repair %+v; want 3 records (written, in the page cache) and no repair", f.Head().Seq, repair)
		}
	})
	t.Run("append_after_sync", func(t *testing.T) {
		path, log, ps := crashAppend(t, "append3", "journal.append.after_sync@3")
		mustBeKilled(t, ps)
		f, repair := reopen(t, path)
		if repair != nil || f.Head().Seq != 3 {
			t.Errorf("after the crash: head %d, repair %+v; want 3 records and no repair", f.Head().Seq, repair)
		}
		if want := strings.Repeat(strings.Join(appendPoints, "\n")+"\n", 3); log != want {
			t.Errorf("failpoint log = %q, want every point hit three times in order", log)
		}
	})
	t.Run("append_enospc", func(t *testing.T) {
		path, _, ps := crashAppend(t, "enospc", "journal.append.torn@3:enospc")
		if ps.ExitCode() != 0 {
			t.Fatalf("child ended with %v, want exit 0", ps)
		}
		f, repair := reopen(t, path)
		if repair != nil || f.Head().Seq != 2 {
			t.Errorf("after ENOSPC: head %d, repair %+v; want 2 records, nothing torn", f.Head().Seq, repair)
		}
	})
}
