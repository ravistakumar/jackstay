package shim

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A cancel file that exists before the child starts stops the shim from
// starting it: exit.json says so with exit code -1.
func TestCancelBeforeStart(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	dir := newAttempt(t, Launch{Argv: []string{"sh", "-c", "echo ran > " + marker}})
	if err := RequestCancel(dir); err != nil {
		t.Fatal(err)
	}
	if code := waitRun(t, runShim(t, dir), 5*time.Second); code != 0 {
		t.Fatalf("Run = %d", code)
	}
	e := readExit(t, dir)
	if e.ExitCode != -1 || e.Error != "cancelled before start" || !e.Cancel.Requested {
		t.Fatalf("exit = %+v", e)
	}
	if exists(marker) {
		t.Fatal("the child ran although the cancel came first")
	}
	if exists(filepath.Join(dir, ChildFile)) {
		t.Fatal("child.json written for a child that never started")
	}
	if !exists(filepath.Join(dir, StartedFile)) {
		t.Fatal("no claim")
	}
}

// A Wait that fails without a process state gives exit code -1 and the
// error, not a panic.
func TestExitRecordWithoutProcessState(t *testing.T) {
	e := exitRecord(nil, errors.New("wait: no child processes"))
	if e.ExitCode != -1 || !strings.Contains(e.Error, "no child processes") || e.Signal != "" {
		t.Fatalf("exit = %+v", e)
	}
	if e := exitRecord(nil, nil); e.ExitCode != -1 || e.Error == "" {
		t.Fatalf("exit with neither = %+v", e)
	}
}

// On a filesystem without hard links the claim falls back to O_EXCL, and
// stays exclusive.
func TestClaimWithoutHardLinks(t *testing.T) {
	old := linkFn
	linkFn = func(oldname, newname string) error {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: syscall.ENOTSUP}
	}
	t.Cleanup(func() { linkFn = old })

	dir := t.TempDir()
	if err := claim(dir, Started{V: Version, Attempt: "a"}); err != nil {
		t.Fatal(err)
	}
	if err := claim(dir, Started{V: Version, Attempt: "b"}); !errors.Is(err, errClaimed) {
		t.Fatalf("second claim err = %v, want errClaimed", err)
	}
	var s Started
	if err := ReadJSON(filepath.Join(dir, StartedFile), &s); err != nil || s.Attempt != "a" {
		t.Fatalf("started = %+v, %v", s, err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("temp files left: %v", entries)
	}
}

// Temporary files left by a crash mid-write never change the verdict.
func TestProbeIgnoresTempResidue(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{".exit.json.tmp-123", ".started.json.tmp-9", ".child.json.tmp-1"} {
		touch(t, filepath.Join(dir, name))
	}
	if v := probe(t, dir); v.State != NotStarted {
		t.Fatalf("verdict = %+v, want not started", v)
	}
	if err := claim(dir, Started{V: Version, Attempt: "a"}); err != nil {
		t.Fatal(err)
	}
	if v := probe(t, dir); v.State != Lost {
		t.Fatalf("verdict = %+v, want lost", v)
	}
}

// LockHeld tells held from free and a missing file, and returns errors
// other than contention instead of calling them "not held".
func TestLockHeld(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.lock")
	if held, err := LockHeld(path); held || err != nil {
		t.Fatalf("missing: %v, %v", held, err)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if held, err := LockHeld(path); held || err != nil {
		t.Fatalf("free: %v, %v", held, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if held, err := LockHeld(path); !held || err != nil {
		t.Fatalf("held: %v, %v", held, err)
	}
	if _, err := LockHeld(filepath.Join(path, "below-a-file")); err == nil {
		t.Fatal("no error for a path below a regular file")
	}
}
