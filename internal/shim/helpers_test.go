package shim

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// When envTestMain is set, the test binary acts as the jackstay binary, so
// that Start(os.Args[0], ...) runs a real detached shim.
const (
	envTestMain  = "JACKSTAY_SHIM_TEST_MAIN"
	envDaemonLog = "JACKSTAY_SHIM_TEST_DAEMON_LOG"
)

func TestMain(m *testing.M) {
	if os.Getenv(envTestMain) == "1" {
		os.Exit(fakeJackstay(os.Args[1:]))
	}
	// No test may start a real daemon by accident.
	StartDaemon = func(string) error { return nil }
	os.Exit(m.Run())
}

// fakeJackstay is the test binary's stand-in for cmd/jackstay.
func fakeJackstay(args []string) int {
	switch {
	case len(args) == 2 && args[0] == "shim":
		StartDaemon = func(home string) error {
			if p := os.Getenv(envDaemonLog); p != "" {
				f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
				if err != nil {
					return err
				}
				defer f.Close()
				_, err = f.WriteString(home + "\n")
				return err
			}
			return nil
		}
		return Run(args[1])
	case len(args) == 1 && args[0] == "daemon":
		// Record that a daemon was started, and with which home.
		home := os.Getenv("JACKSTAY_HOME")
		if err := os.WriteFile(filepath.Join(home, "daemon-started"), []byte(home), 0o600); err != nil {
			return 1
		}
		fmt.Fprintln(os.Stderr, "fake daemon: started")
		return 0
	}
	return 2
}

// testEnv is the environment for a shim started by a test.
func testEnv(extra ...string) []string {
	return append(append(os.Environ(), envTestMain+"=1"), extra...)
}

// newAttempt makes an attempt directory holding launch.json built from l,
// with defaults filled in: a home holding a stopped marker (so no daemon is
// started), cwd the attempt directory, interrupt INT and short grace periods.
func newAttempt(t *testing.T, l Launch) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "att")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	l.V = Version
	if l.Cwd == "" {
		l.Cwd = dir
	}
	if l.Interrupt == "" {
		l.Interrupt = "INT"
	}
	if l.GraceMS == [2]int{} {
		l.GraceMS = [2]int{200, 200}
	}
	if l.Home == "" {
		l.Home = t.TempDir()
		touch(t, filepath.Join(l.Home, "stopped"))
	}
	if l.Attempt == "" {
		l.Attempt = "build.1.1"
	}
	if err := WriteJSONAtomic(dir, LaunchFile, l); err != nil {
		t.Fatal(err)
	}
	return dir
}

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// waitFor polls cond every 10 ms until it holds or timeout passes.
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

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(b)
}

func readExit(t *testing.T, dir string) Exit {
	t.Helper()
	var e Exit
	if err := ReadJSON(filepath.Join(dir, ExitFile), &e); err != nil {
		t.Fatal(err)
	}
	return e
}

func probe(t *testing.T, dir string) Verdict {
	t.Helper()
	v, err := Probe(dir)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// reapGroups kills, at cleanup, the process group recorded in child.json and
// the one whose leader wrote its pid to child.pid, so that no test leaves a
// process behind whatever happens to it.
func reapGroups(t *testing.T, dir string) {
	t.Helper()
	t.Cleanup(func() {
		var c Child
		if err := ReadJSON(filepath.Join(dir, ChildFile), &c); err == nil && c.PGID > 0 {
			syscall.Kill(-c.PGID, syscall.SIGKILL)
		}
		if b, err := os.ReadFile(filepath.Join(dir, "child.pid")); err == nil {
			if pid, err := strconv.Atoi(string(bytes.TrimSpace(b))); err == nil && pid > 0 {
				syscall.Kill(-pid, syscall.SIGKILL)
			}
		}
	})
}

// startShim starts a detached shim (the test binary in shim mode) for dir and
// kills it and its child's group at cleanup.
func startShim(t *testing.T, dir string, extraEnv ...string) int {
	t.Helper()
	reapGroups(t, dir)
	pid, err := start(os.Args[0], dir, testEnv(extraEnv...))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

// runShim runs Run(dir) in this process on a goroutine and returns a channel
// that delivers its result. At cleanup it kills the child's group and waits
// for Run to return.
func runShim(t *testing.T, dir string) <-chan int {
	t.Helper()
	reapGroups(t, dir)
	done := make(chan int, 1)
	var finished atomic.Bool
	go func() {
		done <- Run(dir)
		finished.Store(true)
	}()
	t.Cleanup(func() {
		deadline := time.Now().Add(10 * time.Second)
		for !finished.Load() && time.Now().Before(deadline) {
			var c Child
			if err := ReadJSON(filepath.Join(dir, ChildFile), &c); err == nil && c.PGID > 0 {
				syscall.Kill(-c.PGID, syscall.SIGKILL)
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
	return done
}

func waitRun(t *testing.T, done <-chan int, timeout time.Duration) int {
	t.Helper()
	select {
	case code := <-done:
		return code
	case <-time.After(timeout):
		t.Fatalf("Run did not return within %v", timeout)
	}
	return 0
}

// alive reports whether a process with this pid exists and is not a zombie
// we could see; kill(pid, 0) succeeding is taken as alive.
func alive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

// stubDaemon replaces StartDaemon with a counter for the test.
func stubDaemon(t *testing.T) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	old := StartDaemon
	StartDaemon = func(string) error { n.Add(1); return nil }
	t.Cleanup(func() { StartDaemon = old })
	return &n
}
