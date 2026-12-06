package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/daemon"
	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/shim"
)

// stragglerRun starts a run whose one command stage leaves a straggler
// holding its child.lock (the setsid helper) until the returned file is
// written, and waits for its straggler gate. The gate opens only past the
// stage timeout, and only if the straggler is in its own session by then
// (a timeout that fires first kills it with the child). So the timeout is
// long, and once the attempt is held the daemon is restarted with its
// clock past it (stragglerClock): a short real timeout would race the
// straggler's start on a loaded machine. A test that restarts the daemon
// again passes stragglerClock too.
func stragglerRun(t *testing.T) (env Env, home, run, release string, d *inProc) {
	t.Helper()
	tmp := t.TempDir()
	release, insession := filepath.Join(tmp, "go"), filepath.Join(tmp, "insession")
	t.Cleanup(func() { os.WriteFile(release, nil, 0o600) })
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmds, _ := json.Marshal([]string{
		envTestMain + "=1 '" + exe + "' setsid 'touch " + insession + "; while [ ! -e " + release + " ] && [ -d " + tmp + " ]; do sleep 0.02; done' &",
		"while [ ! -e " + insession + " ]; do sleep 0.02; done",
	})
	wf := `{"version": 1, "stages": [{"id": "serve", "type": "command", "run": ` + string(cmds) + `, "timeout": "10m"}]}`
	home = newHome(t)
	repo := initRepo(t, wf)
	env, _, _ = testEnv(t, home, repo)
	d = startDaemon(t, home)
	r := cliRun(t, env, "run", "--detach", "serve")
	if r.code != 0 {
		t.Fatalf("run: %+v", r)
	}
	run = strings.Fields(r.out)[0]
	eventually(t, 30*time.Second, "the attempt to be held by the straggler", func() bool {
		return countType(t, home, run, engine.EventAttemptHeld) > 0
	})
	d.stop(t)
	d = startDaemon(t, home, stragglerClock)
	eventually(t, 30*time.Second, "the straggler gate", func() bool {
		return state(t, home, run).Gates["serve.1.a1.straggler"].Status == engine.GateStatusOpen
	})
	return env, home, run, release, d
}

// stragglerClock runs a daemon with its clock past stragglerRun's stage
// timeout.
func stragglerClock(o *daemon.Options) {
	o.Now = func() time.Time { return time.Now().Add(11 * time.Minute) }
}

// Past the stage timeout an attempt whose child exited while a straggler
// holds child.lock opens a straggler gate, which gates shows with the lsof
// command; a restarted daemon opens no second one; recheck with the
// straggler still there opens the gate again; once it is stopped, recheck
// lets the run go on.
func TestStragglerGate(t *testing.T) {
	env, home, run, release, d := stragglerRun(t)
	lock := filepath.Join(home, "runs", run, "attempts", "serve.1.1", shim.ChildLockFile)
	r := cliRun(t, env, "gates", run)
	for _, want := range []string{"serve.1.a1.straggler  " + run + "  straggler", "lsof " + lock,
		"jackstay decide serve.1.a1.straggler recheck|fail"} {
		if !strings.Contains(r.out, want) {
			t.Fatalf("gates lacks %q:\n%s", want, r.out)
		}
	}
	d.stop(t)
	startDaemon(t, home, stragglerClock)
	time.Sleep(300 * time.Millisecond)
	if n := countType(t, home, run, engine.EventGateOpened); n != 1 {
		t.Fatalf("%d gates opened after a restart, want 1", n)
	}
	if r := cliRun(t, env, "decide", "serve.1.a1.straggler", "recheck"); r.code != 0 {
		t.Fatalf("recheck: %+v", r)
	}
	eventually(t, 30*time.Second, "the gate to open again", func() bool {
		return state(t, home, run).Gates["serve.1.a1.straggler.2"].Status == engine.GateStatusOpen
	})
	os.WriteFile(release, nil, 0o600)
	if r := cliRun(t, env, "decide", "serve.1.a1.straggler.2", "recheck"); r.code != 0 {
		// The end may already have superseded it.
		if !strings.Contains(r.errOut, "superseded") {
			t.Fatalf("recheck: %+v", r)
		}
	}
	// Exited after its timeout, the idempotent stage fails as timed out.
	waitStatus(t, home, run, engine.StatusFailed)
	s := state(t, home, run)
	if a := s.Attempts["serve.1.a1"]; a.Status != engine.AttemptStatusExited || s.FailClass != engine.ClassTimeout {
		t.Fatalf("attempt %+v, class %q", a, s.FailClass)
	}
	if open := s.OpenGates(); len(open) != 0 {
		t.Fatalf("open gates %v", open)
	}
}

// fail at a straggler gate fails the stage and the run at once, the
// straggler still running.
func TestStragglerGateFail(t *testing.T) {
	env, home, run, _, _ := stragglerRun(t)
	if r := cliRun(t, env, "decide", "serve.1.a1.straggler", "fail"); r.code != 0 {
		t.Fatalf("fail: %+v", r)
	}
	waitStatus(t, home, run, engine.StatusFailed)
	s := state(t, home, run)
	if s.FailClass != engine.ClassStraggler || !strings.Contains(s.Reason, "straggler") {
		t.Fatalf("class %q, reason %q", s.FailClass, s.Reason)
	}
	if a := s.Attempts["serve.1.a1"]; a.Status != engine.AttemptStatusLost {
		t.Fatalf("attempt %+v", a)
	}
	if held, _ := shim.LockHeld(filepath.Join(home, "runs", run, "attempts", "serve.1.1", shim.ChildLockFile)); !held {
		t.Fatal("the straggler is gone: the test proves nothing")
	}
}

// countType counts run's records of type typ.
func countType(t *testing.T, home, run, typ string) int {
	t.Helper()
	v, err := loadRun(home, run)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range v.Records {
		if r.Type == typ {
			n++
		}
	}
	return n
}
