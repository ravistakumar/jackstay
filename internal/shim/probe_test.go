package shim

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestProbeNotStartedCreatesNothing(t *testing.T) {
	dir := t.TempDir()
	v := probe(t, dir)
	if v.State != NotStarted || v.Exit != nil || v.ChildLockHeld {
		t.Fatalf("verdict = %+v", v)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("Probe created %v", entries)
	}
}

func TestProbeMissingDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "absent")
	if v := probe(t, dir); v.State != NotStarted {
		t.Fatalf("verdict = %+v", v)
	}
	if exists(dir) {
		t.Fatal("Probe created the attempt directory")
	}
}

func TestProbeLockedIsRunning(t *testing.T) {
	dir := t.TempDir()
	f := lockFile(t, filepath.Join(dir, ShimLockFile))
	if v := probe(t, dir); v.State != Running {
		t.Fatalf("verdict = %+v", v)
	}
	// A claim does not change that.
	touch(t, filepath.Join(dir, StartedFile))
	if v := probe(t, dir); v.State != Running {
		t.Fatalf("verdict = %+v", v)
	}
	f.Close()
	if v := probe(t, dir); v.State != Lost || v.ChildLockHeld {
		t.Fatalf("verdict after unlock = %+v", v)
	}
}

func TestProbeLostReportsChildLock(t *testing.T) {
	dir := t.TempDir()
	touch(t, filepath.Join(dir, StartedFile))
	touch(t, filepath.Join(dir, ShimLockFile))
	f := lockFile(t, filepath.Join(dir, ChildLockFile))
	if v := probe(t, dir); v.State != Lost || !v.ChildLockHeld {
		t.Fatalf("verdict = %+v", v)
	}
	f.Close()
	if v := probe(t, dir); v.State != Lost || v.ChildLockHeld {
		t.Fatalf("verdict = %+v", v)
	}
}

func TestProbeExitWins(t *testing.T) {
	dir := t.TempDir()
	f := lockFile(t, filepath.Join(dir, ShimLockFile))
	defer f.Close()
	if err := WriteJSONAtomic(dir, ExitFile, Exit{V: Version, ExitCode: 7}); err != nil {
		t.Fatal(err)
	}
	v := probe(t, dir)
	if v.State != Exited || v.Exit == nil || v.Exit.ExitCode != 7 {
		t.Fatalf("verdict = %+v", v)
	}
}

func TestProbeCorruptExit(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ExitFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Probe(dir); err == nil {
		t.Fatal("Probe accepted a corrupt exit.json")
	}
}

func TestStateString(t *testing.T) {
	for s, want := range map[State]string{NotStarted: "not started", Running: "running", Exited: "exited", Lost: "lost", State(9): "State(9)"} {
		if s.String() != want {
			t.Errorf("%d.String() = %q, want %q", int(s), s.String(), want)
		}
	}
}

// Probes holding LOCK_SH for an instant must never make a starting shim
// think another shim owns the attempt.
func TestProbeLoopDuringStart(t *testing.T) {
	for i := range 5 {
		dir := newAttempt(t, Launch{Argv: []string{"sh", "-c", "echo ran"}})
		var stop atomic.Bool
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for !stop.Load() {
					Probe(dir)
				}
			}()
		}
		startShim(t, dir)
		waitFor(t, 10*time.Second, "exit.json", func() bool { return exists(filepath.Join(dir, ExitFile)) })
		stop.Store(true)
		wg.Wait()
		if got := readFile(t, filepath.Join(dir, StdoutFile)); got != "ran\n" {
			t.Fatalf("round %d: stdout.log = %q", i, got)
		}
	}
}

func TestRequestCancel(t *testing.T) {
	dir := t.TempDir()
	if err := RequestCancel(dir); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(dir, CancelFile)) {
		t.Fatal("no cancel file")
	}
	if err := RequestCancel(filepath.Join(dir, "absent")); err == nil {
		t.Fatal("RequestCancel in a missing directory succeeded")
	}
}

func lockFile(t *testing.T, path string) *os.File {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}
