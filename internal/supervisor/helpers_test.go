package supervisor

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackstay-run/jackstay/engine"
	"github.com/jackstay-run/jackstay/internal/blob"
	"github.com/jackstay-run/jackstay/internal/shim"
)

// When envTestMain is set, the test binary acts as the jackstay binary, so
// that a Supervisor with Exe set to os.Args[0] starts real detached shims.
const envTestMain = "JACKSTAY_SUPERVISOR_TEST_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(envTestMain) == "1" {
		if len(os.Args) == 3 && os.Args[1] == "shim" {
			// No shim started by a test may start a daemon.
			shim.StartDaemon = func(string) error { return nil }
			os.Exit(shim.Run(os.Args[2]))
		}
		if len(os.Args) == 3 && os.Args[1] == "setsid" {
			// A descendant that leaves the child's process group (and
			// session), keeping the descriptors it inherited, child.lock
			// among them: what an agent's tool shell may do.
			if _, err := syscall.Setsid(); err != nil {
				os.Exit(3)
			}
			syscall.Exec("/bin/sh", []string{"sh", "-c", os.Args[2]}, os.Environ())
			os.Exit(4)
		}
		os.Exit(2)
	}
	// Shims inherit this process's environment.
	os.Setenv(envTestMain, "1")
	os.Exit(m.Run())
}

// sink records observations.
type sink struct {
	mu  sync.Mutex
	obs []engine.Observation
}

func (s *sink) Observe(o engine.Observation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.obs = append(s.obs, o)
}

func (s *sink) all() []engine.Observation {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]engine.Observation(nil), s.obs...)
}

func (s *sink) kinds() []string {
	var k []string
	for _, o := range s.all() {
		k = append(k, o.Kind)
	}
	return k
}

// wait polls until an observation of kind arrives and returns the first one.
func (s *sink) wait(t *testing.T, kind string, timeout time.Duration) engine.Observation {
	t.Helper()
	var got engine.Observation
	waitFor(t, timeout, "a "+kind+" observation", func() bool {
		for _, o := range s.all() {
			if o.Kind == kind {
				got = o
				return true
			}
		}
		return false
	})
	return got
}

// last returns the last observation, failing if there is none.
func (s *sink) last(t *testing.T) engine.Observation {
	t.Helper()
	all := s.all()
	if len(all) == 0 {
		t.Fatal("no observations")
	}
	return all[len(all)-1]
}

// newSupervisor returns a Supervisor over a fresh home whose shims are the
// test binary, with fast polling and short grace periods, and reaps every
// process its attempts start at cleanup.
func newSupervisor(t *testing.T) (*Supervisor, string) {
	t.Helper()
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "stopped"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(Options{
		Home:          home,
		Exe:           os.Args[0],
		Blobs:         blob.New(home),
		Poll:          20 * time.Millisecond,
		ProgressEvery: 50 * time.Millisecond,
		Logf:          t.Logf,
	})
	s.grace = [2]int{200, 200}
	reapAll(t, home)
	return s, home
}

// reapAll kills, at cleanup, every shim and child group under home whose
// lock is still held, using only the pids the attempt directories record.
func reapAll(t *testing.T, home string) {
	t.Helper()
	t.Cleanup(func() {
		dirs, _ := filepath.Glob(filepath.Join(home, "runs", "*", "attempts", "*"))
		for _, dir := range dirs {
			if held(filepath.Join(dir, shim.ShimLockFile)) {
				var s shim.Started
				if shim.ReadJSON(filepath.Join(dir, shim.StartedFile), &s) == nil && s.ShimPID > 1 {
					syscall.Kill(s.ShimPID, syscall.SIGKILL)
				}
			}
			// A free child.lock means the group may be gone and its id
			// reused: never signal it then. A pgid of 0 or 1 would make
			// kill(-pgid) hit our own group or every process we own.
			var c shim.Child
			if held(filepath.Join(dir, shim.ChildLockFile)) &&
				shim.ReadJSON(filepath.Join(dir, shim.ChildFile), &c) == nil && c.PGID > 1 {
				syscall.Kill(-c.PGID, syscall.SIGKILL)
			}
		}
	})
}

// held reports whether someone holds a lock on the file at path.
func held(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		return errors.Is(err, syscall.EWOULDBLOCK)
	}
	syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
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

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(b)
}

// result runs fn on a goroutine and returns a channel with its error.
func result(fn func() error) <-chan error {
	ch := make(chan error, 1)
	go func() { ch <- fn() }()
	return ch
}

func await(t *testing.T, ch <-chan error, timeout time.Duration) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(timeout):
		t.Fatalf("no return within %v", timeout)
	}
	return nil
}
