package supervisor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/shim"
	"github.com/ravistakumar/jackstay/workflow"
)

var ref = engine.AttemptRef{Run: "run_01TEST", Stage: "build", Visit: 1, N: 1}

func cmdSpec(workdir string, cmds ...string) engine.AttemptSpec {
	return engine.AttemptSpec{Kind: engine.AttemptKindCommand, Commands: cmds, Workdir: workdir, Idempotent: true}
}

func TestAttemptDir(t *testing.T) {
	got := AttemptDir("/h", engine.AttemptRef{Run: "run_X", Stage: "verify", Visit: 2, N: 3})
	if want := "/h/runs/run_X/attempts/verify.2.3"; got != want {
		t.Fatalf("AttemptDir = %q, want %q", got, want)
	}
}

func TestStartHappyPath(t *testing.T) {
	s, home := newSupervisor(t)
	work := t.TempDir()
	env := filepath.Join(home, "runs", ref.Run, "env.json")
	if err := os.MkdirAll(filepath.Dir(env), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env, []byte(`{"PATH":"/usr/bin:/bin","FROM_ENV_FILE":"yes"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var k sink
	gate := filepath.Join(t.TempDir(), "go")
	done := result(func() error {
		return s.StartAttempt(context.Background(), ref, cmdSpec(work,
			"echo one", waitFile(gate), `echo "$FROM_ENV_FILE $JACKSTAY_RUN $JACKSTAY_IDEMPOTENCY_KEY $(pwd)"`), &k)
	})
	// The child waits for the gate, so progress must come while it runs.
	k.wait(t, engine.ObsProgress, 10*time.Second)
	open(t, gate)
	if err := await(t, done, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	obs := k.all()
	if len(obs) < 3 || obs[0].Kind != engine.ObsStarted || obs[0].ShimPID <= 0 {
		t.Fatalf("observations = %+v", obs)
	}
	sawProgress := false
	for _, o := range obs {
		if o.Run != ref.Run || o.Ref != ref {
			t.Fatalf("observation %+v names the wrong attempt", o)
		}
		if o.Kind == engine.ObsProgress {
			sawProgress = true
		}
	}
	if !sawProgress {
		t.Fatalf("no progress in %v", k.kinds())
	}
	dir := AttemptDir(home, ref)
	stdout := readFile(t, filepath.Join(dir, shim.StdoutFile))
	realWork, err := filepath.EvalSymlinks(work)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "yes "+ref.Run+" build.1.a1 "+realWork+"\n") {
		t.Fatalf("stdout.log = %q", stdout)
	}
	end := k.last(t)
	if end.Kind != engine.ObsExited || end.Code != 0 || end.Signal != "" || end.Offset != int64(len(stdout)) || end.Stdout == nil {
		t.Fatalf("end = %+v", end)
	}
	if end.Stdout.Type != "text/plain" || end.Stdout.Size != int64(len(stdout)) {
		t.Fatalf("stdout ref = %+v", end.Stdout)
	}
	f, err := s.opt.Blobs.Open(end.Stdout.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b := make([]byte, len(stdout)+1)
	n, _ := f.Read(b)
	if string(b[:n]) != stdout {
		t.Fatalf("blob = %q, want %q", b[:n], stdout)
	}
	// Progress offsets end whole lines, rise strictly and stay within the
	// output.
	var last int64
	for _, o := range obs {
		if o.Kind != engine.ObsProgress {
			continue
		}
		if o.Offset <= last || o.Offset > int64(len(stdout)) || stdout[o.Offset-1] != '\n' {
			t.Fatalf("progress offset %d (after %d) in %q", o.Offset, last, stdout)
		}
		last = o.Offset
	}
	var l shim.Launch
	if err := shim.ReadJSON(filepath.Join(dir, shim.LaunchFile), &l); err != nil {
		t.Fatal(err)
	}
	if l.Interrupt != "INT" || l.Home != home || l.Attempt != "build.1.a1" || l.EnvFile != env || l.MaxWallMS != 0 ||
		len(l.Argv) != 3 || l.Argv[0] != "/bin/sh" || l.Argv[1] != "-c" || l.Stdin != "" {
		t.Fatalf("launch = %+v", l)
	}
	fi, err := os.Stat(dir)
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("attempt dir mode: %v, %v", fi, err)
	}
}

// The values launch.json gets in production.
func TestLaunchDefaults(t *testing.T) {
	home := t.TempDir()
	s := New(Options{Home: home, Exe: "/nonexistent"})
	if s.opt.Poll != 250*time.Millisecond || s.opt.ProgressEvery != 15*time.Second || s.grace != [2]int{5000, 10000} {
		t.Fatalf("defaults: %+v grace %v", s.opt, s.grace)
	}
	spec := cmdSpec("/w", "true")
	spec.Timeout = workflow.Duration(1500 * time.Millisecond)
	l := s.launchFor(ref, spec)
	if l.MaxWallMS != 1500 || l.GraceMS != [2]int{5000, 10000} || l.EnvFile != "" || l.Cwd != "/w" ||
		l.EnvSet["JACKSTAY_IDEMPOTENCY_KEY"] != "build.1.a1" || l.EnvSet["JACKSTAY_RUN"] != ref.Run || len(l.EnvSet) != 2 {
		t.Fatalf("launch = %+v", l)
	}
}

func TestNonZeroExit(t *testing.T) {
	s, _ := newSupervisor(t)
	var k sink
	if err := s.StartAttempt(context.Background(), ref, cmdSpec(t.TempDir(), "echo x", "exit 7", "echo never"), &k); err != nil {
		t.Fatal(err)
	}
	if end := k.last(t); end.Kind != engine.ObsExited || end.Code != 7 || end.Signal != "" {
		t.Fatalf("end = %+v", end)
	}
}

func TestSignalledChild(t *testing.T) {
	s, _ := newSupervisor(t)
	var k sink
	// The command kills the script's shell, its parent.
	if err := s.StartAttempt(context.Background(), ref, cmdSpec(t.TempDir(), "kill -KILL $PPID; sleep 5"), &k); err != nil {
		t.Fatal(err)
	}
	if end := k.last(t); end.Kind != engine.ObsExited || end.Signal != "KILL" || end.Code != 137 {
		t.Fatalf("end = %+v", end)
	}
}

// Two StartAttempt calls for one ref start one shim and one child; both
// report the end.
func TestStartTwiceConcurrently(t *testing.T) {
	s, _ := newSupervisor(t)
	count := filepath.Join(t.TempDir(), "count")
	spec := cmdSpec(t.TempDir(), "echo run >> "+count, "sleep 0.3")
	var a, b sink
	ea := result(func() error { return s.StartAttempt(context.Background(), ref, spec, &a) })
	eb := result(func() error { return s.StartAttempt(context.Background(), ref, spec, &b) })
	for _, ch := range []<-chan error{ea, eb} {
		if err := await(t, ch, 10*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	if got := readFile(t, count); got != "run\n" {
		t.Fatalf("child ran %d times", strings.Count(got, "run"))
	}
	for _, k := range []*sink{&a, &b} {
		if obs := k.all(); obs[0].Kind != engine.ObsStarted || k.last(t).Kind != engine.ObsExited {
			t.Fatalf("observations %v", k.kinds())
		}
	}
	// A third call after the end reports the end again, without running
	// anything.
	var c sink
	if err := s.StartAttempt(context.Background(), ref, spec, &c); err != nil {
		t.Fatal(err)
	}
	if got := c.kinds(); len(got) != 2 || got[0] != engine.ObsStarted || got[1] != engine.ObsExited {
		t.Fatalf("third call observed %v", got)
	}
	if got := readFile(t, count); got != "run\n" {
		t.Fatal("the third call ran the child")
	}
}

// The daemon dies mid-run (its ctx is cancelled): the child keeps running,
// and a Reattach from the last journaled offset reports only what came
// after, then the exit.
func TestDaemonCrashAndReattach(t *testing.T) {
	s, home := newSupervisor(t)
	count := filepath.Join(t.TempDir(), "count")
	gate := filepath.Join(t.TempDir(), "go")
	spec := cmdSpec(t.TempDir(), "echo run >> "+count+"; echo first", waitFile(gate), "echo second", "echo third")
	ctx, cancel := context.WithCancel(context.Background())
	var k1 sink
	done := result(func() error { return s.StartAttempt(ctx, ref, spec, &k1) })
	p := k1.wait(t, engine.ObsProgress, 5*time.Second)
	cancel()
	if err := await(t, done, 5*time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("StartAttempt after cancel = %v", err)
	}
	dir := AttemptDir(home, ref)
	if v, err := shim.Probe(dir); err != nil || v.State != shim.Running {
		t.Fatalf("verdict after the daemon died = %+v, %v", v, err)
	}
	var k2 sink
	re := result(func() error {
		return s.Reattach(context.Background(), ref, engine.AttemptSpec{Kind: engine.AttemptKindCommand}, engine.Cursor{Offset: p.Offset}, &k2)
	})
	k2.wait(t, engine.ObsStarted, 5*time.Second)
	open(t, gate)
	if err := await(t, re, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	obs := k2.all()
	if obs[0].Kind != engine.ObsStarted {
		t.Fatalf("first observation after reattach = %+v", obs[0])
	}
	for _, o := range obs[1:] {
		if o.Kind == engine.ObsStarted || (o.Kind == engine.ObsProgress && o.Offset <= p.Offset) {
			t.Fatalf("reattach repeated %+v (from %d)", o, p.Offset)
		}
	}
	stdout := readFile(t, filepath.Join(dir, shim.StdoutFile))
	if end := k2.last(t); end.Kind != engine.ObsExited || end.Code != 0 || end.Offset != int64(len(stdout)) {
		t.Fatalf("end = %+v", end)
	}
	if !strings.HasSuffix(stdout, "third\n") || readFile(t, count) != "run\n" {
		t.Fatalf("stdout %q, count %q", stdout, readFile(t, count))
	}
}

// The shim is killed while its child runs: Reattach waits while child.lock
// is held, then reports lost once the child has finished, which it does
// exactly once.
func TestShimKilledReattachWaitsForChild(t *testing.T) {
	s, home := newSupervisor(t)
	count := filepath.Join(t.TempDir(), "count")
	finished := filepath.Join(t.TempDir(), "finished")
	gate := filepath.Join(t.TempDir(), "go")
	spec := cmdSpec(t.TempDir(), "echo run >> "+count, waitFile(gate), "echo done > "+finished)
	ctx, cancel := context.WithCancel(context.Background())
	var k1 sink
	done := result(func() error { return s.StartAttempt(ctx, ref, spec, &k1) })
	started := k1.wait(t, engine.ObsStarted, 5*time.Second)
	dir := AttemptDir(home, ref)
	waitFor(t, 5*time.Second, "child.json", func() bool {
		_, err := os.Stat(filepath.Join(dir, shim.ChildFile))
		return err == nil
	})
	cancel()
	if err := await(t, done, 5*time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("StartAttempt after cancel = %v", err)
	}
	if err := syscall.Kill(started.ShimPID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	var k2 sink
	re := result(func() error {
		return s.Reattach(context.Background(), ref, engine.AttemptSpec{Kind: engine.AttemptKindCommand}, engine.Cursor{}, &k2)
	})
	// While the orphaned child waits for the gate, Reattach must wait too.
	k2.wait(t, engine.ObsStarted, 5*time.Second)
	time.Sleep(200 * time.Millisecond) // ten polls
	for _, o := range k2.all() {
		if o.Kind == engine.ObsLost || o.Kind == engine.ObsExited {
			t.Fatalf("end reported while the child still runs: %+v", o)
		}
	}
	open(t, gate)
	if err := await(t, re, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	end := k2.last(t)
	if end.Kind != engine.ObsLost || end.Reason != "shim died" {
		t.Fatalf("end = %+v", end)
	}
	if readFile(t, finished) != "done\n" {
		t.Fatal("lost was reported before the child finished")
	}
	if got := readFile(t, count); got != "run\n" {
		t.Fatalf("count = %q", got)
	}
}

func TestCancelRunning(t *testing.T) {
	s, home := newSupervisor(t)
	var k sink
	done := result(func() error {
		return s.StartAttempt(context.Background(), ref, cmdSpec(t.TempDir(), "echo up", "sleep 30"), &k)
	})
	k.wait(t, engine.ObsProgress, 5*time.Second)
	if err := s.CancelAttempt(context.Background(), ref); err != nil {
		t.Fatal(err)
	}
	if err := await(t, done, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	end := k.last(t)
	if end.Kind != engine.ObsExited || (end.Signal == "" && end.Code == 0) {
		t.Fatalf("end = %+v", end)
	}
	var e shim.Exit
	if err := shim.ReadJSON(filepath.Join(AttemptDir(home, ref), shim.ExitFile), &e); err != nil || !e.Cancel.Requested {
		t.Fatalf("exit.json = %+v, %v", e, err)
	}
}

// A cancel before the start means the child never runs, and the attempt
// is reported lost, both to a StartAttempt that comes after and to a
// Reattach.
func TestCancelBeforeStart(t *testing.T) {
	s, _ := newSupervisor(t)
	count := filepath.Join(t.TempDir(), "count")
	spec := cmdSpec(t.TempDir(), "echo run >> "+count)

	var k0 sink
	if err := s.CancelAttempt(context.Background(), ref); err != nil {
		t.Fatal(err)
	}
	if err := s.Reattach(context.Background(), ref, engine.AttemptSpec{Kind: engine.AttemptKindCommand}, engine.Cursor{}, &k0); err != nil {
		t.Fatal(err)
	}
	if end := k0.last(t); end.Kind != engine.ObsLost || end.Reason != "never started" {
		t.Fatalf("reattach after cancel: %+v", end)
	}

	var k sink
	if err := s.StartAttempt(context.Background(), ref, spec, &k); err != nil {
		t.Fatal(err)
	}
	end := k.last(t)
	if end.Kind != engine.ObsLost || end.Reason != "cancelled before start" {
		t.Fatalf("end = %+v (%v)", end, k.kinds())
	}
	for _, o := range k.all() {
		if o.Kind == engine.ObsExited {
			t.Fatalf("exited reported for an attempt that never ran: %+v", o)
		}
	}
	if _, err := os.Stat(count); err == nil {
		t.Fatal("the child ran")
	}
}

// CancelAttempt and StartAttempt race: whichever wins, the child runs at
// most once and the end is reported.
func TestCancelRacesStart(t *testing.T) {
	for i := range 3 {
		s, _ := newSupervisor(t)
		r := ref
		r.N = i + 1
		count := filepath.Join(t.TempDir(), "count")
		var k sink
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.CancelAttempt(context.Background(), r); err != nil {
				t.Error(err)
			}
		}()
		err := s.StartAttempt(context.Background(), r, cmdSpec(t.TempDir(), "echo run >> "+count, "sleep 30"), &k)
		wg.Wait()
		if err != nil {
			t.Fatal(err)
		}
		end := k.last(t)
		switch {
		case end.Kind == engine.ObsLost && end.Reason == "cancelled before start":
			if _, err := os.Stat(count); err == nil {
				t.Fatal("lost before start, but the child ran")
			}
		case end.Kind == engine.ObsExited:
			if got := readFile(t, count); got != "run\n" {
				t.Fatalf("count = %q", got)
			}
		default:
			t.Fatalf("end = %+v", end)
		}
	}
}

func TestReattachMissing(t *testing.T) {
	s, home := newSupervisor(t)
	var k sink
	if err := s.Reattach(context.Background(), ref, engine.AttemptSpec{Kind: engine.AttemptKindCommand}, engine.Cursor{Offset: 10}, &k); err != nil {
		t.Fatal(err)
	}
	if got := k.all(); len(got) != 1 || got[0].Kind != engine.ObsLost || got[0].Reason != "never started" || got[0].Ref != ref {
		t.Fatalf("observations = %+v", got)
	}
	if _, err := os.Stat(AttemptDir(home, ref)); err == nil {
		t.Fatal("Reattach created the attempt dir")
	}
}

func TestTimeout(t *testing.T) {
	s, home := newSupervisor(t)
	spec := cmdSpec(t.TempDir(), "sleep 30")
	spec.Timeout = workflow.Duration(300 * time.Millisecond)
	var k sink
	begin := time.Now()
	if err := s.StartAttempt(context.Background(), ref, spec, &k); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(begin); d > 5*time.Second {
		t.Fatalf("a 300ms timeout took %v", d)
	}
	if end := k.last(t); end.Kind != engine.ObsExited || end.Signal == "" {
		t.Fatalf("end = %+v", end)
	}
	var l shim.Launch
	if err := shim.ReadJSON(filepath.Join(AttemptDir(home, ref), shim.LaunchFile), &l); err != nil || l.MaxWallMS != 300 {
		t.Fatalf("launch = %+v, %v", l, err)
	}
}

// A shim that cannot start its child gives lost with the shim's error.
func TestSpawnFailureIsLost(t *testing.T) {
	s, _ := newSupervisor(t)
	var k sink
	if err := s.StartAttempt(context.Background(), ref, cmdSpec("/nonexistent/workdir", "true"), &k); err != nil {
		t.Fatal(err)
	}
	if end := k.last(t); end.Kind != engine.ObsLost || end.Reason == "" {
		t.Fatalf("end = %+v", end)
	}
}

// A shim binary that never claims the attempt makes StartAttempt fail with
// an error (the engine retries), not report lost.
func TestStartFailsWhenShimNeverClaims(t *testing.T) {
	s, _ := newSupervisor(t)
	s.opt.Exe = "/usr/bin/true"
	s.startWait = 300 * time.Millisecond
	var k sink
	err := s.StartAttempt(context.Background(), ref, cmdSpec(t.TempDir(), "true"), &k)
	if err == nil || !strings.HasPrefix(err.Error(), "supervisor: ") {
		t.Fatalf("err = %v", err)
	}
	if got := k.all(); len(got) != 0 {
		t.Fatalf("observations = %+v", got)
	}
}

func TestBlobsDefaultToHome(t *testing.T) {
	home := t.TempDir()
	s := New(Options{Home: home, Exe: os.Args[0]})
	r, err := s.opt.Blobs.PutBytes([]byte("x"), "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	if err := blob.New(home).Check(r); err != nil {
		t.Fatal(err)
	}
}

// waitFile is a command that waits until the file gate exists.
//
// It also stops once the gate's directory is gone. A test's clean-up opens
// the gate and then t.TempDir removes it, often before a loaded machine lets
// the loop look again; a child whose attempt directory was removed has no
// supervisor left to reap it, so it would poll forever.
func waitFile(gate string) string {
	return "while [ ! -e " + gate + " ] && [ -d " + filepath.Dir(gate) + " ]; do sleep 0.02; done"
}

// open creates the file gate, letting a waitFile command go on.
func open(t *testing.T, gate string) {
	t.Helper()
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Reattach reports started first when the attempt has a claim, so that an
// engine that never journaled the start accepts what follows.
func TestReattachReportsStarted(t *testing.T) {
	s, _ := newSupervisor(t)
	var k1 sink
	if err := s.StartAttempt(context.Background(), ref, cmdSpec(t.TempDir(), "echo hi"), &k1); err != nil {
		t.Fatal(err)
	}
	var k2 sink
	if err := s.Reattach(context.Background(), ref, engine.AttemptSpec{Kind: engine.AttemptKindCommand}, engine.Cursor{}, &k2); err != nil {
		t.Fatal(err)
	}
	got := k2.all()
	if len(got) != 2 || got[0].Kind != engine.ObsStarted || got[0].ShimPID != k1.all()[0].ShimPID || got[1].Kind != engine.ObsExited {
		t.Fatalf("observations = %+v", got)
	}
}

// Reattach on a directory with no claim fences off any shim still on its
// way: it requests cancel before it reports never started, so a shim that
// arrives afterwards never runs the child.
func TestReattachNeverStartedFencesLateShim(t *testing.T) {
	s, home := newSupervisor(t)
	count := filepath.Join(t.TempDir(), "count")
	dir := AttemptDir(home, ref)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := shim.WriteJSONAtomic(dir, shim.LaunchFile, s.launchFor(ref, cmdSpec(t.TempDir(), "echo run >> "+count))); err != nil {
		t.Fatal(err)
	}
	var k sink
	if err := s.Reattach(context.Background(), ref, engine.AttemptSpec{Kind: engine.AttemptKindCommand}, engine.Cursor{}, &k); err != nil {
		t.Fatal(err)
	}
	if got := k.all(); len(got) != 1 || got[0].Kind != engine.ObsLost || got[0].Reason != "never started" {
		t.Fatalf("observations = %+v", got)
	}
	// The late shim.
	if _, err := shim.Start(os.Args[0], dir); err != nil {
		t.Fatal(err)
	}
	var e shim.Exit
	waitFor(t, 10*time.Second, "exit.json", func() bool {
		return shim.ReadJSON(filepath.Join(dir, shim.ExitFile), &e) == nil
	})
	if e.ExitCode != -1 || e.Error != "cancelled before start" {
		t.Fatalf("exit = %+v", e)
	}
	if _, err := os.Stat(count); err == nil {
		t.Fatal("the late shim ran the child")
	}
}

// An exit code -1 from a child that did run (its Wait failed) is reported
// lost only once child.lock is free.
func TestFailedWaitLostWaitsForChildLock(t *testing.T) {
	s, home := newSupervisor(t)
	dir := AttemptDir(home, ref)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, v := range map[string]any{
		shim.StartedFile: shim.Started{V: shim.Version, ShimPID: 1},
		shim.ChildFile:   shim.Child{}, // pids 0: nothing a cleanup could signal
		shim.ExitFile:    shim.Exit{V: shim.Version, ExitCode: -1, Error: "shim: waiting for the child: boom"},
	} {
		if err := shim.WriteJSONAtomic(dir, name, v); err != nil {
			t.Fatal(err)
		}
	}
	lock, err := os.OpenFile(filepath.Join(dir, shim.ChildLockFile), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	var k sink
	re := result(func() error {
		return s.Reattach(context.Background(), ref, engine.AttemptSpec{Kind: engine.AttemptKindCommand}, engine.Cursor{}, &k)
	})
	// held comes once the supervisor has looked at the locks: wait for it,
	// not for a fixed time a loaded machine can outrun; then nothing more
	// may follow while child.lock is held.
	k.wait(t, engine.ObsHeld, 10*time.Second)
	time.Sleep(200 * time.Millisecond) // ten polls
	// Only the wait itself (held) is reported, for the straggler gate.
	if got := k.kinds(); len(got) != 2 || got[1] != engine.ObsHeld {
		t.Fatalf("observed %v while child.lock is held", got)
	}
	syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	if err := await(t, re, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if end := k.last(t); end.Kind != engine.ObsLost || end.Reason != "shim: waiting for the child: boom" {
		t.Fatalf("end = %+v", end)
	}
}

// An attempt directory that disappears while it is followed is reported
// lost with a reason of its own: the attempt did start.
func TestDirectoryRemovedMidFollow(t *testing.T) {
	s, home := newSupervisor(t)
	gate := filepath.Join(t.TempDir(), "go")
	t.Cleanup(func() { os.WriteFile(gate, nil, 0o600) }) // lets the child end
	var k sink
	done := result(func() error {
		return s.StartAttempt(context.Background(), ref, cmdSpec(t.TempDir(), waitFile(gate)), &k)
	})
	k.wait(t, engine.ObsStarted, 5*time.Second)
	dir := AttemptDir(home, ref)
	waitFor(t, 5*time.Second, "child.json", func() bool {
		_, err := os.Stat(filepath.Join(dir, shim.ChildFile))
		return err == nil
	})
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := await(t, done, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if end := k.last(t); end.Kind != engine.ObsLost || end.Reason != "attempt directory removed" {
		t.Fatalf("end = %+v", end)
	}
}

// A descendant that left the child's process group outlives the shim's
// sweep and keeps child.lock: exited is reported only once it has ended,
// since harness git must not run while anything from the attempt does. A
// cancel meanwhile (the engine's stage timeout) changes nothing about that.
func TestExitWaitsForChildLock(t *testing.T) {
	s, home := newSupervisor(t)
	gate := filepath.Join(t.TempDir(), "go")
	finished := filepath.Join(t.TempDir(), "finished")
	t.Cleanup(func() { os.WriteFile(gate, nil, 0o600) }) // lets the straggler end
	insession := filepath.Join(t.TempDir(), "insession")
	bg := "touch " + insession + "; " + waitFile(gate) + "; echo done > " + finished
	// The parent waits until the straggler is in its own session: before
	// that it is in the child's process group, which the shim's sweep
	// would kill.
	spec := cmdSpec(t.TempDir(), envTestMain+"=1 '"+os.Args[0]+"' setsid '"+bg+"' &", waitFile(insession)+"; echo parent done")
	var k sink
	done := result(func() error { return s.StartAttempt(context.Background(), ref, spec, &k) })
	dir := AttemptDir(home, ref)
	waitFor(t, 10*time.Second, "exit.json", func() bool {
		_, err := os.Stat(filepath.Join(dir, shim.ExitFile))
		return err == nil
	})
	if err := s.CancelAttempt(context.Background(), ref); err != nil {
		t.Fatal(err)
	}
	// held comes only once the shim has let go of shim.lock, which may
	// take a while after exit.json on a loaded machine: wait for it, then
	// give an end the time to be (wrongly) reported.
	k.wait(t, engine.ObsHeld, 10*time.Second)
	time.Sleep(300 * time.Millisecond) // fifteen polls
	held := 0
	for _, o := range k.all() {
		if o.Kind == engine.ObsLost || o.Kind == engine.ObsExited {
			t.Fatalf("end reported while a descendant holds child.lock: %+v", o)
		}
		if o.Kind == engine.ObsHeld {
			held++
			if o.Code != 0 || o.ChildLock != filepath.Join(dir, shim.ChildLockFile) {
				t.Fatalf("held = %+v", o)
			}
		}
	}
	// That the exit waits on a straggler is reported, once per follow,
	// for the engine's straggler gate.
	if held != 1 {
		t.Fatalf("held reported %d times, want 1", held)
	}
	open(t, gate)
	if err := await(t, done, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if end := k.last(t); end.Kind != engine.ObsExited || end.Code != 0 {
		t.Fatalf("end = %+v", end)
	}
	if readFile(t, finished) != "done\n" {
		t.Fatal("exited was reported before the descendant finished")
	}
}

// Two launches of one attempt in quick succession start one shim. A shim
// that has been started but has not yet taken shim.lock looks "not started"
// to Probe; launching again then rewrote launch.json under the first shim
// and left a second shim to lose the claim and exit late.
func TestLaunchTwiceStartsOneShim(t *testing.T) {
	s, home := newSupervisor(t)
	var mu sync.Mutex
	starts := 0
	s.opt.Logf = func(format string, args ...any) {
		if strings.HasPrefix(format, "supervisor: started shim") {
			mu.Lock()
			starts++
			mu.Unlock()
		}
		t.Logf(format, args...)
	}
	spec := cmdSpec(t.TempDir(), "sleep 0.3")
	dir := AttemptDir(home, ref)
	for range 2 {
		if err := s.launch(ref, spec, dir); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.awaitClaim(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if starts != 1 {
		t.Fatalf("started %d shims, want 1", starts)
	}
}

// A step that replaces its stdout.log with a link to another file does not
// get that file copied into the blob store as its output.
func TestStdoutLinkIsNotFollowed(t *testing.T) {
	s, home := newSupervisor(t)
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("do not copy me\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(AttemptDir(home, ref), shim.StdoutFile)
	var k sink
	if err := s.StartAttempt(context.Background(), ref, cmdSpec(t.TempDir(), "rm "+out+" && ln -s "+secret+" "+out), &k); err != nil {
		t.Fatal(err)
	}
	end := k.last(t)
	if end.Kind != engine.ObsExited {
		t.Fatalf("end = %+v", end)
	}
	if end.Stdout != nil && end.Stdout.Size == int64(len("do not copy me\n")) {
		t.Fatal("the link's target was stored as the step's output")
	}
}

// A shim that died with no exit.json while a process from the attempt
// still holds child.lock: the wait is reported as held, once, marked as a
// dead shim's (its exit is unknown), so the engine's straggler gate can
// open; the attempt is lost once child.lock is free.
func TestDeadShimWithStragglerIsHeld(t *testing.T) {
	s, home := newSupervisor(t)
	dir := AttemptDir(home, ref)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, v := range map[string]any{
		shim.StartedFile: shim.Started{V: shim.Version, ShimPID: 1},
		shim.ChildFile:   shim.Child{},
	} {
		if err := shim.WriteJSONAtomic(dir, name, v); err != nil {
			t.Fatal(err)
		}
	}
	lock, err := os.OpenFile(filepath.Join(dir, shim.ChildLockFile), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	var k sink
	re := result(func() error {
		return s.Reattach(context.Background(), ref, engine.AttemptSpec{Kind: engine.AttemptKindCommand}, engine.Cursor{}, &k)
	})
	k.wait(t, engine.ObsHeld, 5*time.Second)
	time.Sleep(200 * time.Millisecond) // ten polls
	held := 0
	for _, o := range k.all() {
		if o.Kind == engine.ObsHeld {
			held++
			if !o.ShimDied || o.ChildLock != filepath.Join(dir, shim.ChildLockFile) {
				t.Fatalf("held = %+v", o)
			}
		}
	}
	if held != 1 {
		t.Fatalf("held reported %d times, want 1", held)
	}
	syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	if err := await(t, re, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if end := k.last(t); end.Kind != engine.ObsLost || end.Reason != ReasonShimDied {
		t.Fatalf("end = %+v", end)
	}
}
