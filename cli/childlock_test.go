package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/engine/enginetest"
	"github.com/ravistakumar/jackstay/internal/id"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/internal/shim"
)

// stranded is a run whose build attempt the journal calls running, in a
// data directory the test controls: the attempt's directory is made, and
// its exit.json and child.lock are set by the methods below, so a test can
// give it the state a straggler leaves: the child exited, the shim is gone,
// and a process that left the child's process group (`setsid server &`)
// still holds the inherited child.lock.
type stranded struct {
	*engineRun
	env  Env
	dir  string // the attempt's directory
	lock string // its child.lock
}

// newStranded starts a run whose build command never ends (a pretend
// supervisor), in a data directory called homeName, and waits until the
// journal says the attempt runs.
func newStranded(t *testing.T, homeName string) *stranded {
	t.Helper()
	x := &engineRun{home: newHomeNamed(t, homeName), repo: initRepo(t, wfBuildGate)}
	x.open(t, nil)
	x.sup.Script("echo hi > f.txt", enginetest.Script{Hang: true})
	x.create(t, "")
	eventually(t, 30*time.Second, "the build attempt to run", func() bool {
		v, err := loadRun(x.home, x.run)
		return err == nil && v.State.Attempts["build.1.a1"].Status == engine.AttemptStatusRunning
	})
	s := &stranded{engineRun: x, dir: filepath.Join(x.home, "runs", x.run, "attempts", "build.1.1")}
	s.lock = filepath.Join(s.dir, shim.ChildLockFile)
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	s.env, _, _ = testEnv(t, x.home, x.repo)
	return s
}

// writeExit writes the attempt's exit.json, as a shim does when its child
// exits.
func (s *stranded) writeExit(t *testing.T, code int) {
	t.Helper()
	e := shim.Exit{V: shim.Version, ExitCode: code, EndedAt: time.Now().UTC()}
	if err := shim.WriteJSONAtomic(s.dir, shim.ExitFile, e); err != nil {
		t.Fatal(err)
	}
}

// hold takes the named lock file of the attempt (child.lock or shim.lock)
// on a descriptor of its own, as the process that kept it would, and
// returns the function that lets it go (it also runs when the test ends).
func (s *stranded) hold(t *testing.T, name string) (release func()) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(s.dir, name), os.O_RDWR|os.O_CREATE|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		t.Fatalf("locking %s: %v", name, err)
	}
	release = sync.OnceFunc(func() { f.Close() })
	t.Cleanup(release)
	return release
}

// strand gives the attempt the state a straggler leaves: exit.json with
// code, child.lock held.
func (s *stranded) strand(t *testing.T, code int) (release func()) {
	t.Helper()
	s.writeExit(t, code)
	return s.hold(t, shim.ChildLockFile)
}

// text is what the CLI says of the stranded attempt, with the exact words
// of the design.
func (s *stranded) text(code string) string {
	return "exited (code " + code + "); waiting for a process still holding " + s.lock +
		" — find it with: lsof " + s.lock
}

// cancel asks the engine to cancel the run, and reports whether it took the
// command (it does not once the run is over).
func (s *stranded) cancel(reason string) bool {
	args, _ := json.Marshal(engine.CancelArgs{Reason: reason})
	reply, err := s.eng.Submit(context.Background(), engine.Command{ID: id.New("cmd"), Type: engine.CmdRunCancel, Run: s.run,
		Args: args, Actor: journal.Actor{Kind: "human", Principal: "uid:1"}})
	return err == nil && reply.OK
}

// cancelRun cancels the run and waits until it is over.
func (s *stranded) cancelRun(t *testing.T) {
	t.Helper()
	if !s.cancel("test") {
		t.Fatal("the engine refused the cancel")
	}
	waitStatus(t, s.home, s.run, engine.StatusCancelled)
}

// startAttach runs `jackstay attach` on run in a goroutine and returns what
// it prints so far (read at any time) and a channel that gets its exit code.
// When the test ends, whatever way, it calls end, which must make the run
// end, and waits for attach to return, so none polls a data directory the
// test is removing.
func startAttach(t *testing.T, env Env, run string, end func()) (out *lockedBuffer, code <-chan int) {
	t.Helper()
	out = &lockedBuffer{}
	env.Stdout = out
	exit, finished := make(chan int, 1), make(chan struct{})
	go func() {
		exit <- Main([]string{"attach", run}, env)
		close(finished)
	}()
	t.Cleanup(func() {
		end()
		select {
		case <-finished:
		case <-time.After(30 * time.Second):
			t.Error("attach did not stop when the run ended")
		}
	})
	return out, exit
}

// An attempt whose exit.json exists while a process holds its child.lock
// is shown by status (the run list and the stage list), show and attach as
// exited, waiting for that process, with the command that finds it.
func TestWaitingOnChildLockIsShown(t *testing.T) {
	s := newStranded(t, "jackstay")
	s.strand(t, 3)
	want := s.text("3")

	// The run list: one line for the run, one for the attempt.
	r := cliRun(t, s.env, "status")
	if line := s.run + " attempt build.1.a1 " + want; r.code != 0 || !slices.Contains(strings.Split(r.out, "\n"), line) {
		t.Fatalf("status:\n%+v\nwant the line %q", r, line)
	}
	// The stage list.
	r = cliRun(t, s.env, "status", s.run)
	if r.code != 0 || !strings.Contains(r.out, "attempt build.1.a1 "+want+"\n") {
		t.Fatalf("status <run>:\n%+v\nwant %q", r, want)
	}
	// show: under the attempt's own line.
	r = cliRun(t, s.env, "show", s.run)
	if r.code != 0 || !strings.Contains(r.out, "attempt build.1.a1 running\n  "+want+"\n") {
		t.Fatalf("show:\n%+v\nwant %q", r, want)
	}
	// The journal does not know the exit yet: the attempt is still running.
	if st := state(t, s.home, s.run).Attempts["build.1.a1"].Status; st != engine.AttemptStatusRunning {
		t.Fatalf("attempt %s", st)
	}
}

// With a process holding child.lock and the shim gone, attach says so once,
// not at every poll, and goes on following the run.
func TestAttachSaysWaitingOnce(t *testing.T) {
	s := newStranded(t, "jackstay")
	s.strand(t, 3)
	want := "attempt build.1.a1 " + s.text("3") + "\n"

	out, done := startAttach(t, s.env, s.run, func() { s.cancel("the test ended") })

	eventually(t, 30*time.Second, "attach to say it waits", func() bool { return strings.Contains(out.String(), want) })
	time.Sleep(25 * s.env.Poll) // far more polls than one
	select {
	case code := <-done:
		t.Fatalf("attach returned %d while the run is waiting:\n%s", code, out.String())
	default:
	}
	if n := strings.Count(out.String(), "waiting for a process"); n != 1 {
		t.Fatalf("attach said it %d times:\n%s", n, out.String())
	}

	// The run ends (cancelled through the engine): attach follows it, says
	// nothing more about the straggler, and the status no longer lists it.
	s.cancelRun(t)
	select {
	case code := <-done:
		if code != ExitError {
			t.Fatalf("attach exited %d, want %d for a cancelled run:\n%s", code, ExitError, out.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("attach did not end with the run:\n%s", out.String())
	}
	if n := strings.Count(out.String(), "waiting for a process"); n != 1 {
		t.Fatalf("attach said it %d times:\n%s", n, out.String())
	}
	if r := cliRun(t, s.env, "status", "--all"); strings.Contains(r.out, "waiting for a process") {
		t.Fatalf("an ended attempt is shown as waiting:\n%s", r.out)
	}
}

// --json carries waiting_on_child_lock and the path, on the run, on its
// stage and, for show, on the attempt; and omits both when nothing waits.
func TestWaitingOnChildLockJSON(t *testing.T) {
	s := newStranded(t, "jackstay")

	var none []map[string]any
	decodeJSON(t, cliRun(t, s.env, "status", "--json").out, &none)
	if len(none) != 1 || none[0]["waiting_on_child_lock"] != nil || none[0]["child_lock"] != nil {
		t.Fatalf("status --json before: %v", none)
	}

	s.strand(t, 3)
	var list []map[string]any
	decodeJSON(t, cliRun(t, s.env, "status", "--json").out, &list)
	if len(list) != 1 || list[0]["waiting_on_child_lock"] != true || list[0]["child_lock"] != s.lock {
		t.Fatalf("status --json: %v", list)
	}

	var one struct {
		Waiting  any              `json:"waiting_on_child_lock"`
		Lock     any              `json:"child_lock"`
		Stages   []map[string]any `json:"stages"`
		Attempts []map[string]any `json:"attempts"`
	}
	decodeJSON(t, cliRun(t, s.env, "status", "--json", s.run).out, &one)
	if one.Waiting != true || one.Lock != s.lock || len(one.Stages) != 2 ||
		one.Stages[0]["waiting_on_child_lock"] != true || one.Stages[0]["child_lock"] != s.lock ||
		one.Stages[1]["waiting_on_child_lock"] != nil {
		t.Fatalf("status --json <run>: %+v", one)
	}

	one.Stages = nil
	decodeJSON(t, cliRun(t, s.env, "show", "--json", s.run).out, &one)
	if one.Waiting != true || one.Lock != s.lock || len(one.Attempts) != 1 ||
		one.Attempts[0]["waiting_on_child_lock"] != true || one.Attempts[0]["child_lock"] != s.lock {
		t.Fatalf("show --json: %+v", one)
	}
}

// Nothing is said unless all three hold: the journal calls the attempt
// live, exit.json exists, the shim has let go of shim.lock, and child.lock
// is still held. Each of these is an ordinary moment of a healthy attempt.
func TestNotWaitingUnlessStranded(t *testing.T) {
	waiting := func(t *testing.T, s *stranded) {
		t.Helper()
		for _, args := range [][]string{{"status"}, {"status", s.run}, {"show", s.run}, {"status", "--json"}, {"show", "--json", s.run}} {
			r := cliRun(t, s.env, args...)
			if r.code != 0 || strings.Contains(r.out, "waiting for a process") || strings.Contains(r.out, "waiting_on_child_lock") {
				t.Fatalf("%v says an attempt waits:\n%+v", args, r)
			}
		}
	}
	t.Run("the child runs: child.lock held, no exit.json", func(t *testing.T) {
		s := newStranded(t, "jackstay")
		s.hold(t, shim.ChildLockFile)
		waiting(t, s)
	})
	t.Run("exit.json, child.lock free: the daemon is about to journal the exit", func(t *testing.T) {
		s := newStranded(t, "jackstay")
		s.writeExit(t, 0)
		waiting(t, s)
	})
	t.Run("exit.json, but the shim still holds both locks", func(t *testing.T) {
		s := newStranded(t, "jackstay")
		s.writeExit(t, 0)
		s.hold(t, shim.ShimLockFile)
		s.hold(t, shim.ChildLockFile)
		waiting(t, s)
	})
	t.Run("the straggler let go", func(t *testing.T) {
		s := newStranded(t, "jackstay")
		release := s.strand(t, 0)
		if r := cliRun(t, s.env, "status"); !strings.Contains(r.out, "waiting for a process") {
			t.Fatalf("the straggler is not shown: %+v", r)
		}
		release()
		waiting(t, s)
	})
}

// The line is written through the terminal sanitiser like all output: a
// control character in the path (the data directory is the user's to name)
// is shown, not obeyed. Piped output keeps the bytes.
func TestWaitingLineIsSanitisedOnATerminal(t *testing.T) {
	s := newStranded(t, "jack\x1b[31mstay")
	s.strand(t, 3)
	tty := s.env
	tty.TTY = true
	for _, args := range [][]string{{"status"}, {"status", s.run}, {"show", s.run}} {
		r := cliRun(t, tty, args...)
		if r.code != 0 || !strings.Contains(r.out, "waiting for a process") || strings.Contains(r.out, "\x1b") ||
			!strings.Contains(r.out, `jack\x1b[31mstay`) {
			t.Fatalf("%v on a terminal:\n%+v", args, r)
		}
	}
	if r := cliRun(t, s.env, "status"); !strings.Contains(r.out, "jack\x1b[31mstay") {
		t.Fatalf("piped status changed the bytes:\n%+v", r)
	}
}

// A data directory whose name needs quoting still gives a command that can
// be pasted.
func TestWaitingLsofCommandIsQuoted(t *testing.T) {
	s := newStranded(t, "jack stay's")
	s.strand(t, 0)
	r := cliRun(t, s.env, "status")
	want := "find it with: lsof '" + strings.ReplaceAll(s.lock, "'", `'\''`) + "'"
	if r.code != 0 || !strings.Contains(r.out, want) {
		t.Fatalf("no %q in\n%+v", want, r)
	}
}

// The real thing, with nothing made by hand: a command leaves a process in
// a session of its own that keeps child.lock, and the shim, the daemon and
// the supervisor do the rest. The CLI says the attempt waits, attach says it
// once, and when the process ends the line goes and the run goes on.
func TestWaitingOnARealStraggler(t *testing.T) {
	tmp := t.TempDir()
	gate, insession := filepath.Join(tmp, "go"), filepath.Join(tmp, "insession")
	// Lets the straggler end, whatever happens. It also ends once tmp is
	// gone: t.TempDir removes the gate right after this, often before a
	// loaded machine lets the loop look again, and nothing else reaps it.
	t.Cleanup(func() { os.WriteFile(gate, nil, 0o600) })
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmds, _ := json.Marshal([]string{
		// The straggler: in its own session once it has touched insession.
		envTestMain + "=1 '" + exe + "' setsid 'touch " + insession + "; while [ ! -e " + gate + " ] && [ -d " + tmp + " ]; do sleep 0.02; done' &",
		// The child waits for that, so the shim's sweep of its process
		// group cannot take the straggler with it.
		"while [ ! -e " + insession + " ]; do sleep 0.02; done",
	})
	wf := `{"version": 1, "stages": [{"id": "serve", "type": "command", "run": ` + string(cmds) + `, "timeout": "10m"}]}`
	home, repo := newHome(t), initRepo(t, wf)
	env, _, _ := testEnv(t, home, repo)
	startDaemon(t, home)
	r := cliRun(t, env, "run", "--detach", "serve")
	if r.code != 0 {
		t.Fatalf("run: %+v", r)
	}
	run := strings.Fields(r.out)[0]
	lock := filepath.Join(home, "runs", run, "attempts", "serve.1.1", shim.ChildLockFile)
	want := "exited (code 0); waiting for a process still holding " + lock + " — find it with: lsof " + lock

	eventually(t, 30*time.Second, "status to say the attempt waits", func() bool {
		return strings.Contains(cliRun(t, env, "status", run).out, want)
	})
	// The journal has not recorded an end (it may not even have recorded
	// the start yet: the attempt is that short).
	if st := state(t, home, run).Attempts["serve.1.a1"].Status; !st.Live() {
		t.Fatalf("the journal calls the attempt %s while a process holds child.lock", st)
	}
	for _, args := range [][]string{{"status"}, {"show", run}} {
		if r := cliRun(t, env, args...); r.code != 0 || !strings.Contains(r.out, want) {
			t.Fatalf("%v: %+v", args, r)
		}
	}
	var j struct {
		Waiting bool   `json:"waiting_on_child_lock"`
		Lock    string `json:"child_lock"`
	}
	decodeJSON(t, cliRun(t, env, "status", "--json", run).out, &j)
	if !j.Waiting || j.Lock != lock {
		t.Fatalf("status --json: %+v", j)
	}

	// attach says it once and keeps following; the process ends, the run
	// completes, and attach ends with it.
	out, _ := startAttach(t, env, run, func() { os.WriteFile(gate, nil, 0o600) })
	eventually(t, 30*time.Second, "attach to say it waits", func() bool { return strings.Contains(out.String(), want) })
	time.Sleep(25 * env.Poll)
	if n := strings.Count(out.String(), "waiting for a process"); n != 1 {
		t.Fatalf("attach said it %d times:\n%s", n, out.String())
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, home, run, engine.StatusCompleted)
	if r := cliRun(t, env, "status", "--all"); r.code != 0 || strings.Contains(r.out, "waiting for a process") {
		t.Fatalf("after the straggler ended: %+v", r)
	}
}

// lockedBuffer is a bytes.Buffer that a test can read while a command
// writes to it.
type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
