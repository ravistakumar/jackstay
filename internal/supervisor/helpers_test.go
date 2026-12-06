package supervisor

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/claudestandin"
	"github.com/ravistakumar/jackstay/internal/codexstandin"
	"github.com/ravistakumar/jackstay/internal/mailbox"
	"github.com/ravistakumar/jackstay/internal/shim"
	"github.com/ravistakumar/jackstay/mcp"
	"github.com/ravistakumar/jackstay/runner"
)

// When envTestMain is set, the test binary acts as the jackstay binary, so
// that a Supervisor with Exe set to os.Args[0] starts real detached shims.
const envTestMain = "JACKSTAY_SUPERVISOR_TEST_MAIN"

func TestMain(m *testing.M) {
	// The test's temporary directories (data directories, stand-ins, this
	// binary) may lie under /tmp: no system temporary directory is
	// refused here, in this process or a re-executed one. The run's own
	// TMPDIR and data directory still are; runner's tests pin the list.
	runner.SystemTempDirs = nil
	// The fake agent and the tool server are dispatched by argv alone: a
	// child whose environment lacks the guard must not run the tests.
	if len(os.Args) >= 2 && (os.Args[1] == "fake-agent" || os.Args[1] == "mcp") {
		os.Setenv(envTestMain, "1")
	}
	if os.Getenv(envTestMain) == "1" {
		if filepath.Base(os.Args[0]) == runner.ClaudeBin {
			// The stand-in claude: this binary, linked as "claude".
			os.Exit(claudestandin.Main(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
		}
		if filepath.Base(os.Args[0]) == runner.CodexBin {
			// The stand-in codex: this binary, linked as "codex".
			os.Exit(codexstandin.Main(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
		}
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
		if len(os.Args) >= 2 && os.Args[1] == "fake-agent" {
			// The fake agent of an agent attempt, and the tool server its
			// tool steps start (the test binary is its os.Executable).
			os.Exit(runner.FakeMain(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
		}
		if len(os.Args) >= 2 && os.Args[1] == "mcp" {
			os.Exit(mcp.Main(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
		}
		if len(os.Args) == 5 && os.Args[1] == "spool" {
			// A tool server's spooled call: out/<seq> in attempt dir
			// os.Args[2], published as the tool server publishes it.
			os.Exit(spoolMain(os.Args[2], os.Args[3], os.Args[4]))
		}
		os.Exit(2)
	}
	// Shims inherit this process's environment.
	os.Setenv(envTestMain, "1")
	os.Exit(m.Run())
}

// spoolMain publishes the tool call seq (a decimal) for tool in att's out/,
// with arguments {"text":"note <seq>"} and call ID toolu_<seq>. The tool
// "!bad" publishes a file that is not JSON instead.
func spoolMain(att, seq, tool string) int {
	n, err := strconv.ParseInt(seq, 10, 64)
	if err != nil {
		return 5
	}
	if err := publishCall(att, n, tool); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 6
	}
	return 0
}

// publishCall is what spoolMain does, for tests that write the spool
// themselves.
func publishCall(att string, n int64, tool string) error {
	b := []byte("this is not a request")
	if tool != "!bad" {
		var err error
		b, err = json.Marshal(mcp.Request{V: mcp.SpoolVersion, Seq: n, Tool: tool, At: time.Now().UTC(),
			CallID: fmt.Sprintf("toolu_%d", n), Args: json.RawMessage(fmt.Sprintf(`{"text":"note %d"}`, n))})
		if err != nil {
			return err
		}
	}
	return mailbox.PublishFlat(filepath.Join(att, mcp.OutDir), mcp.SpoolName(n), b)
}

// spoolCmd is a shell command that spools call seq for tool in att.
func spoolCmd(att string, seq int, tool string) string {
	return fmt.Sprintf("%s=1 '%s' spool '%s' %d '%s'", envTestMain, os.Args[0], att, seq, tool)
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

// tools returns the ObsTool observations.
func (s *sink) tools() []engine.Observation {
	var out []engine.Observation
	for _, o := range s.all() {
		if o.Kind == engine.ObsTool {
			out = append(out, o)
		}
	}
	return out
}

// waitTools waits until n ObsTool observations have arrived.
func (s *sink) waitTools(t *testing.T, n int, timeout time.Duration) []engine.Observation {
	t.Helper()
	waitFor(t, timeout, fmt.Sprintf("%d tool observations", n), func() bool { return len(s.tools()) >= n })
	return s.tools()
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
	return newSupervisorAt(t, t.TempDir())
}

// newSupervisorAt is newSupervisor over the home directory home, which
// exists: a test that needs a particular one (a link, say) makes it.
func newSupervisorAt(t *testing.T, home string) (*Supervisor, string) {
	t.Helper()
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
