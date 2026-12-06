package shim

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestHappyPath(t *testing.T) {
	dir := newAttempt(t, Launch{Argv: []string{"sh", "-c", "echo hi; echo oops >&2; exit 3"}})
	if code := waitRun(t, runShim(t, dir), 10*time.Second); code != 0 {
		t.Fatalf("Run = %d, want 0", code)
	}
	e := readExit(t, dir)
	if e.V != Version || e.ExitCode != 3 || e.Signal != "" || e.Error != "" || e.Cancel.Requested {
		t.Fatalf("exit = %+v", e)
	}
	if e.StdoutBytes != 3 {
		t.Fatalf("stdout_bytes = %d, want 3", e.StdoutBytes)
	}
	if e.EndedAt.IsZero() {
		t.Fatal("ended_at not set")
	}
	if got := readFile(t, filepath.Join(dir, StdoutFile)); got != "hi\n" {
		t.Fatalf("stdout.log = %q", got)
	}
	if got := readFile(t, filepath.Join(dir, StderrFile)); got != "oops\n" {
		t.Fatalf("stderr.log = %q", got)
	}
	var s Started
	if err := ReadJSON(filepath.Join(dir, StartedFile), &s); err != nil {
		t.Fatal(err)
	}
	if s.V != Version || s.Attempt != "build.1.1" || s.ShimPID != os.Getpid() || len(s.ArgvSHA256) != 64 {
		t.Fatalf("started = %+v", s)
	}
	var c Child
	if err := ReadJSON(filepath.Join(dir, ChildFile), &c); err != nil {
		t.Fatal(err)
	}
	if c.ChildPID <= 0 || c.PGID != c.ChildPID {
		t.Fatalf("child = %+v", c)
	}
	v := probe(t, dir)
	if v.State != Exited || v.Exit == nil || v.Exit.ExitCode != 3 {
		t.Fatalf("verdict = %+v", v)
	}
	for _, name := range []string{StdoutFile, StderrFile, StartedFile, ChildFile, ExitFile, ShimLockFile, ChildLockFile} {
		fi, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("%s mode = %v, want 0600", name, fi.Mode().Perm())
		}
	}
}

func TestStdinFromFile(t *testing.T) {
	dir := newAttempt(t, Launch{Argv: []string{"cat"}, Stdin: "prompt.md"})
	if err := os.WriteFile(filepath.Join(dir, "prompt.md"), []byte("do the thing\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitRun(t, runShim(t, dir), 10*time.Second)
	if got := readFile(t, filepath.Join(dir, StdoutFile)); got != "do the thing\n" {
		t.Fatalf("stdout.log = %q", got)
	}
}

func TestStdinDefaultsToDevNull(t *testing.T) {
	dir := newAttempt(t, Launch{Argv: []string{"cat"}})
	waitRun(t, runShim(t, dir), 10*time.Second)
	if e := readExit(t, dir); e.ExitCode != 0 {
		t.Fatalf("exit = %+v", e)
	}
}

// The shim hands the child files, not pipes: when the shim is killed
// outright the child keeps writing, and child.lock tells the prober that
// something from the attempt is still running.
func TestChildOutlivesKilledShim(t *testing.T) {
	dir := newAttempt(t, Launch{Argv: []string{"sh", "-c", "echo start; sleep 0.5; echo done"}})
	pid := startShim(t, dir)
	waitFor(t, 5*time.Second, "child.json", func() bool { return exists(filepath.Join(dir, ChildFile)) })
	waitFor(t, 5*time.Second, "running verdict", func() bool { return probe(t, dir).State == Running })
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "lost verdict", func() bool { return probe(t, dir).State == Lost })
	if v := probe(t, dir); !v.ChildLockHeld {
		t.Fatalf("verdict = %+v, want child lock held while the child runs", v)
	}
	waitFor(t, 5*time.Second, "child lock free", func() bool { return !probe(t, dir).ChildLockHeld })
	if got := readFile(t, filepath.Join(dir, StdoutFile)); got != "start\ndone\n" {
		t.Fatalf("stdout.log = %q", got)
	}
	v := probe(t, dir)
	if v.State != Lost || v.Exit != nil {
		t.Fatalf("verdict = %+v", v)
	}
	if exists(filepath.Join(dir, ExitFile)) {
		t.Fatal("exit.json written by a killed shim")
	}
}

func TestClaimSequential(t *testing.T) {
	dir := newAttempt(t, Launch{Argv: []string{"sh", "-c", "echo ran >> runs"}})
	waitRun(t, runShim(t, dir), 10*time.Second)
	before := readFile(t, filepath.Join(dir, ExitFile))
	if code := waitRun(t, runShim(t, dir), 10*time.Second); code != 0 {
		t.Fatalf("second Run = %d, want 0", code)
	}
	if got := readFile(t, filepath.Join(dir, "runs")); got != "ran\n" {
		t.Fatalf("runs = %q, want one run", got)
	}
	if after := readFile(t, filepath.Join(dir, ExitFile)); after != before {
		t.Fatal("second Run rewrote exit.json")
	}
}

func TestClaimConcurrent(t *testing.T) {
	dir := newAttempt(t, Launch{Argv: []string{"sh", "-c", "echo ran >> runs; sleep 0.3"}})
	a, b := runShim(t, dir), runShim(t, dir)
	if ca, cb := waitRun(t, a, 10*time.Second), waitRun(t, b, 10*time.Second); ca != 0 || cb != 0 {
		t.Fatalf("Run = %d, %d", ca, cb)
	}
	if got := readFile(t, filepath.Join(dir, "runs")); got != "ran\n" {
		t.Fatalf("runs = %q, want one run", got)
	}
}

func TestClaimedButNoExitDoesNotStart(t *testing.T) {
	// A claim left by a shim that died: a new shim must not start the child.
	dir := newAttempt(t, Launch{Argv: []string{"sh", "-c", "echo ran >> runs"}})
	if err := WriteJSONAtomic(dir, StartedFile, Started{V: Version}); err != nil {
		t.Fatal(err)
	}
	if code := waitRun(t, runShim(t, dir), 5*time.Second); code != 0 {
		t.Fatalf("Run = %d", code)
	}
	if exists(filepath.Join(dir, "runs")) || exists(filepath.Join(dir, ExitFile)) {
		t.Fatal("shim acted on an attempt already claimed")
	}
	if v := probe(t, dir); v.State != Lost {
		t.Fatalf("verdict = %+v", v)
	}
}

func TestCancel(t *testing.T) {
	dir := newAttempt(t, Launch{Argv: []string{"sleep", "30"}, GraceMS: [2]int{5000, 5000}})
	done := runShim(t, dir)
	waitFor(t, 5*time.Second, "child.json", func() bool { return exists(filepath.Join(dir, ChildFile)) })
	if err := RequestCancel(dir); err != nil {
		t.Fatal(err)
	}
	if err := RequestCancel(dir); err != nil {
		t.Fatalf("second RequestCancel: %v", err)
	}
	asked := time.Now()
	waitRun(t, done, 5*time.Second)
	if d := time.Since(asked); d > 1500*time.Millisecond {
		t.Fatalf("cancel took %v", d)
	}
	e := readExit(t, dir)
	if !e.Cancel.Requested || e.Signal != "INT" {
		t.Fatalf("exit = %+v", e)
	}
}

func TestCancelTermInterrupt(t *testing.T) {
	dir := newAttempt(t, Launch{Argv: []string{"sleep", "30"}, Interrupt: "TERM", GraceMS: [2]int{5000, 5000}})
	done := runShim(t, dir)
	waitFor(t, 5*time.Second, "child.json", func() bool { return exists(filepath.Join(dir, ChildFile)) })
	if err := RequestCancel(dir); err != nil {
		t.Fatal(err)
	}
	waitRun(t, done, 5*time.Second)
	if e := readExit(t, dir); !e.Cancel.Requested || e.Signal != "TERM" {
		t.Fatalf("exit = %+v", e)
	}
}

// A child that ignores INT and TERM is killed, with everything in its
// process group.
func TestLadderEscalatesToKill(t *testing.T) {
	script := `trap '' INT TERM; echo $$ > child.pid; sleep 30 & echo $! > grandchild.pid; wait`
	dir := newAttempt(t, Launch{Argv: []string{"sh", "-c", script}, GraceMS: [2]int{200, 200}})
	done := runShim(t, dir)
	waitFor(t, 5*time.Second, "grandchild.pid", func() bool {
		return strings.HasSuffix(readFile(t, filepath.Join(dir, "grandchild.pid")), "\n")
	})
	grandchild, err := strconv.Atoi(strings.TrimSpace(readFile(t, filepath.Join(dir, "grandchild.pid"))))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(grandchild, syscall.SIGKILL) })
	if err := RequestCancel(dir); err != nil {
		t.Fatal(err)
	}
	asked := time.Now()
	waitRun(t, done, 5*time.Second)
	if d := time.Since(asked); d > 2*time.Second {
		t.Fatalf("ladder took %v", d)
	}
	if d := time.Since(asked); d < 400*time.Millisecond {
		t.Fatalf("ladder took %v, less than the grace periods", d)
	}
	if e := readExit(t, dir); e.Signal != "KILL" || !e.Cancel.Requested {
		t.Fatalf("exit = %+v", e)
	}
	// The orphaned grandchild is reaped by init, which may take a moment.
	waitFor(t, 3*time.Second, "grandchild gone", func() bool { return !alive(grandchild) })
}

// Once the child exits, the shim kills whatever is left in its group.
func TestSweepAfterChildExits(t *testing.T) {
	script := `sleep 30 & echo $! > grandchild.pid; exit 0`
	dir := newAttempt(t, Launch{Argv: []string{"sh", "-c", script}})
	waitRun(t, runShim(t, dir), 5*time.Second)
	grandchild, err := strconv.Atoi(strings.TrimSpace(readFile(t, filepath.Join(dir, "grandchild.pid"))))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(grandchild, syscall.SIGKILL) })
	if e := readExit(t, dir); e.ExitCode != 0 || e.Signal != "" {
		t.Fatalf("exit = %+v", e)
	}
	waitFor(t, 3*time.Second, "grandchild gone", func() bool { return !alive(grandchild) })
}

func TestMaxWall(t *testing.T) {
	dir := newAttempt(t, Launch{Argv: []string{"sleep", "30"}, MaxWallMS: 300})
	started := time.Now()
	waitRun(t, runShim(t, dir), 5*time.Second)
	if d := time.Since(started); d > 2*time.Second {
		t.Fatalf("max_wall_ms 300 took %v", d)
	}
	if e := readExit(t, dir); e.Signal != "INT" || e.Cancel.Requested {
		t.Fatalf("exit = %+v", e)
	}
}

func TestSpawnFailure(t *testing.T) {
	dir := newAttempt(t, Launch{Argv: []string{"/nonexistent/jackstay-no-such-binary"}})
	if code := waitRun(t, runShim(t, dir), 5*time.Second); code != 0 {
		t.Fatalf("Run = %d", code)
	}
	e := readExit(t, dir)
	if e.ExitCode != -1 || e.Error == "" {
		t.Fatalf("exit = %+v", e)
	}
	if !exists(filepath.Join(dir, StartedFile)) {
		t.Fatal("no claim")
	}
	if v := probe(t, dir); v.State != Exited || v.Exit.ExitCode != -1 {
		t.Fatalf("verdict = %+v", v)
	}
}

func TestSpawnFailureNotOnPath(t *testing.T) {
	// The program is looked up on the child's PATH, not the shim's.
	dir := newAttempt(t, Launch{Argv: []string{"sh", "-c", "exit 0"}, EnvSet: map[string]string{"PATH": t.TempDir()}})
	waitRun(t, runShim(t, dir), 5*time.Second)
	if e := readExit(t, dir); e.ExitCode != -1 || !strings.Contains(e.Error, "sh") {
		t.Fatalf("exit = %+v", e)
	}
}

func TestBadLaunch(t *testing.T) {
	for name, l := range map[string]Launch{
		"no argv":          {},
		"bad interrupt":    {Argv: []string{"true"}, Interrupt: "HUP"},
		"stdin escapes":    {Argv: []string{"true"}, Stdin: "../x"},
		"missing env":      {Argv: []string{"true"}, EnvFile: "/nonexistent/env.json"},
		"missing stdin":    {Argv: []string{"true"}, Stdin: "nope.md"},
		"negative grace":   {Argv: []string{"true"}, GraceMS: [2]int{-1, 0}},
		"bad cwd":          {Argv: []string{"true"}, Cwd: "/nonexistent/cwd"},
		"relative envfile": {Argv: []string{"true"}, EnvFile: "env.json"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := newAttempt(t, l)
			waitRun(t, runShim(t, dir), 5*time.Second)
			if e := readExit(t, dir); e.ExitCode != -1 || e.Error == "" {
				t.Fatalf("exit = %+v", e)
			}
		})
	}
}

func TestMissingLaunchFile(t *testing.T) {
	dir := t.TempDir()
	waitRun(t, runShim(t, dir), 5*time.Second)
	if e := readExit(t, dir); e.ExitCode != -1 || !strings.Contains(e.Error, LaunchFile) {
		t.Fatalf("exit = %+v", e)
	}
}

func TestEnvironment(t *testing.T) {
	t.Setenv("JACKSTAY_SHIM_TEST_LEAK", "leaked")
	envFile := filepath.Join(t.TempDir(), "env.json")
	if err := WriteJSONAtomic(filepath.Dir(envFile), filepath.Base(envFile), map[string]string{
		"PATH":           "/usr/bin:/bin",
		"FOO":            "from-file",
		"OVER":           "file",
		"JACKSTAY_AGENT": "0",
	}); err != nil {
		t.Fatal(err)
	}
	dir := newAttempt(t, Launch{
		Argv:    []string{"env"},
		EnvFile: envFile,
		EnvSet:  map[string]string{"OVER": "set", "JACKSTAY_AGENT": "no", "JACKSTAY_ATTEMPT_DIR": "/elsewhere"},
	})
	waitRun(t, runShim(t, dir), 5*time.Second)
	env := parseEnv(readFile(t, filepath.Join(dir, StdoutFile)))
	want := map[string]string{
		"PATH":                 "/usr/bin:/bin",
		"FOO":                  "from-file",
		"OVER":                 "set",
		"JACKSTAY_AGENT":       "1",
		"JACKSTAY_ATTEMPT_DIR": dir,
	}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("child %s = %q, want %q", k, env[k], v)
		}
	}
	for _, k := range []string{"JACKSTAY_SHIM_TEST_LEAK", "HOME"} {
		if _, ok := env[k]; ok {
			t.Errorf("child has %s from the shim's environment", k)
		}
	}
}

func TestEnvironmentWithoutEnvFile(t *testing.T) {
	t.Setenv("JACKSTAY_SHIM_TEST_LEAK", "leaked")
	dir := newAttempt(t, Launch{Argv: []string{"env"}})
	waitRun(t, runShim(t, dir), 5*time.Second)
	env := parseEnv(readFile(t, filepath.Join(dir, StdoutFile)))
	if env["PATH"] != os.Getenv("PATH") {
		t.Errorf("child PATH = %q, want the shim's", env["PATH"])
	}
	if env["JACKSTAY_ATTEMPT_DIR"] != dir {
		t.Errorf("child JACKSTAY_ATTEMPT_DIR = %q", env["JACKSTAY_ATTEMPT_DIR"])
	}
	// Every child is an agent as far as the CLI is concerned: it may not
	// record a gate decision.
	if env["JACKSTAY_AGENT"] != "1" {
		t.Errorf("child JACKSTAY_AGENT = %q, want 1", env["JACKSTAY_AGENT"])
	}
	for _, k := range []string{"JACKSTAY_SHIM_TEST_LEAK", "HOME"} {
		if _, ok := env[k]; ok {
			t.Errorf("child has %s", k)
		}
	}
}

func parseEnv(s string) map[string]string {
	env := map[string]string{}
	for line := range strings.Lines(s) {
		k, v, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
		env[k] = v
	}
	return env
}

// The child gets fds 0, 1, 2 and child.lock only.
func TestChildInheritsOnlyChildLock(t *testing.T) {
	dir := newAttempt(t, Launch{Argv: []string{"sh", "-c", "for fd in 3 4 5 6 7 8 9; do if { true >&$fd; } 2>/dev/null; then echo $fd; fi; done"}})
	waitRun(t, runShim(t, dir), 5*time.Second)
	if got := readFile(t, filepath.Join(dir, StdoutFile)); got != "3\n" {
		t.Fatalf("open fds above 2 in the child = %q, want only 3", got)
	}
}

func TestDaemonLivenessStartsDaemon(t *testing.T) {
	n := stubDaemon(t)
	home := t.TempDir()
	dir := newAttempt(t, Launch{Argv: []string{"sleep", "0.5"}, Home: home})
	waitRun(t, runShim(t, dir), 5*time.Second)
	if n.Load() != 1 {
		t.Fatalf("StartDaemon called %d times, want 1", n.Load())
	}
}

func TestDaemonLivenessRespectsMarkers(t *testing.T) {
	for _, marker := range []string{"stopped", "daemon.err"} {
		t.Run(marker, func(t *testing.T) {
			n := stubDaemon(t)
			home := t.TempDir()
			touch(t, filepath.Join(home, marker))
			dir := newAttempt(t, Launch{Argv: []string{"sleep", "0.5"}, Home: home})
			waitRun(t, runShim(t, dir), 5*time.Second)
			if n.Load() != 0 {
				t.Fatalf("StartDaemon called %d times, want 0", n.Load())
			}
		})
	}
}

func TestDaemonLivenessLockHeld(t *testing.T) {
	n := stubDaemon(t)
	home := t.TempDir()
	f, err := os.OpenFile(filepath.Join(home, "daemon.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	dir := newAttempt(t, Launch{Argv: []string{"sleep", "0.5"}, Home: home})
	waitRun(t, runShim(t, dir), 5*time.Second)
	if n.Load() != 0 {
		t.Fatalf("StartDaemon called %d times, want 0", n.Load())
	}
}

func TestDaemonLivenessDetachedShim(t *testing.T) {
	home := t.TempDir()
	log := filepath.Join(t.TempDir(), "daemon.log")
	dir := newAttempt(t, Launch{Argv: []string{"sleep", "0.3"}, Home: home})
	startShim(t, dir, envDaemonLog+"="+log)
	waitFor(t, 5*time.Second, "exit.json", func() bool { return exists(filepath.Join(dir, ExitFile)) })
	if got := readFile(t, log); got != home+"\n" {
		t.Fatalf("daemon starts = %q", got)
	}
}

func TestDefaultStartDaemon(t *testing.T) {
	home := t.TempDir()
	if err := startDaemon(os.Args[0], home, testEnv("JACKSTAY_HOME=/wrong")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "daemon started", func() bool { return readFile(t, filepath.Join(home, "daemon-started")) == home })
	// A daemon the shim restarts logs where any other daemon does: lines it
	// writes must not vanish into /dev/null.
	waitFor(t, 5*time.Second, "daemon.log", func() bool {
		return readFile(t, filepath.Join(home, "daemon.log")) == "fake daemon: started\n"
	})
}

func TestBackoff(t *testing.T) {
	d := daemonBackoffMin
	var got []time.Duration
	for range 9 {
		got = append(got, d)
		d = nextBackoff(d)
	}
	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second, 160 * time.Second, 5 * time.Minute, 5 * time.Minute, 5 * time.Minute}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("backoff = %v, want %v", got, want)
		}
	}
}

func TestFailpointAfterFork(t *testing.T) {
	dir := newAttempt(t, Launch{Argv: []string{"sh", "-c", "echo $$ > child.pid; sleep 0.5; echo done"}})
	fplog := filepath.Join(t.TempDir(), "fp.log")
	startShim(t, dir, "JACKSTAY_FAILPOINT=attempt.spawn.after_fork", "JACKSTAY_FAILPOINT_LOG="+fplog)
	waitFor(t, 5*time.Second, "failpoint hit", func() bool { return readFile(t, fplog) == "attempt.spawn.after_fork\n" })
	waitFor(t, 5*time.Second, "lost verdict", func() bool { return probe(t, dir).State == Lost })
	if v := probe(t, dir); !v.ChildLockHeld {
		t.Fatalf("verdict = %+v, want child lock held", v)
	}
	waitFor(t, 5*time.Second, "child finished", func() bool { return !probe(t, dir).ChildLockHeld })
	if got := readFile(t, filepath.Join(dir, StdoutFile)); got != "done\n" {
		t.Fatalf("stdout.log = %q", got)
	}
	if exists(filepath.Join(dir, ExitFile)) || exists(filepath.Join(dir, ChildFile)) {
		t.Fatal("shim wrote past the failpoint")
	}
}

func TestStartDetaches(t *testing.T) {
	dir := newAttempt(t, Launch{Argv: []string{"sh", "-c", "echo hi"}})
	pid := startShim(t, dir)
	waitFor(t, 5*time.Second, "exit.json", func() bool { return exists(filepath.Join(dir, ExitFile)) })
	if e := readExit(t, dir); e.ExitCode != 0 {
		t.Fatalf("exit = %+v", e)
	}
	var s Started
	if err := ReadJSON(filepath.Join(dir, StartedFile), &s); err != nil {
		t.Fatal(err)
	}
	if s.ShimPID != pid {
		t.Fatalf("shim_pid = %d, Start returned %d", s.ShimPID, pid)
	}
	sid, err := syscall.Getpgid(pid) // Setsid makes the shim leader of a new session and group
	if err == nil && sid != pid {
		t.Fatalf("shim process group = %d, want its own (%d)", sid, pid)
	}
}

func TestStartRelativeDir(t *testing.T) {
	dir := newAttempt(t, Launch{Argv: []string{"sh", "-c", "echo hi"}})
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(wd, dir)
	if err != nil {
		t.Skip("no relative path to the temp dir")
	}
	startShim(t, rel)
	reapGroups(t, dir)
	waitFor(t, 5*time.Second, "exit.json", func() bool { return exists(filepath.Join(dir, ExitFile)) })
}

func TestStartMissingExe(t *testing.T) {
	if _, err := Start("/nonexistent/jackstay", t.TempDir()); err == nil {
		t.Fatal("Start with a missing binary succeeded")
	}
}

func TestReadJSONMissing(t *testing.T) {
	var e Exit
	if err := ReadJSON(filepath.Join(t.TempDir(), "nope.json"), &e); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("err = %v, want ErrNotExist", err)
	}
}

// An attempt file that is a FIFO or a symbolic link is refused, and reading
// it never blocks: a process in the attempt can put either there.
func TestReadJSONRefusesAFIFOAndALink(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, ExitFile)
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip("mkfifo:", err)
	}
	done := make(chan error, 1)
	go func() { var e Exit; done <- ReadJSON(fifo, &e) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("ReadJSON of a FIFO succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ReadJSON blocked on a FIFO")
	}
	target := filepath.Join(dir, "target.json")
	os.WriteFile(target, []byte(`{"exit_code":0}`), 0o600)
	link := filepath.Join(dir, StartedFile)
	os.Symlink(target, link)
	var e Exit
	if err := ReadJSON(link, &e); err == nil {
		t.Fatal("ReadJSON followed a symbolic link")
	}
}
