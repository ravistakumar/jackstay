package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/internal/shim"
	"github.com/ravistakumar/jackstay/internal/standin"
)

// The agent rows of the recovery matrix (docs/design.md), each through the
// real daemon and shim with the fake agent. "Kill the daemon" is kill -9 of
// the daemon the data directory's lock names, and nothing else; `stopped`
// is written first, so no shim starts another daemon until the test runs
// jackstay up.

// wfMatrix is an agent stage that may write the report artifact, then a
// check that hello.txt says hello.
const wfMatrix = `{"version": 1,
  "agents": {"bot": {"runner": "fake", "scripts": "fake"}},
  "stages": [
    {"id": "implement", "type": "agent", "agent": "bot", "access": "write", "prompt": "builtin:implement", "produces": ["report"]},
    {"id": "verify", "type": "command", "run": ["grep -qx hello hello.txt"], "timeout": "10m"}
]}`

// matrixRun makes a repository with wfMatrix and the scripts, and starts
// its run. go is a file the scripts may wait for (as {{go}}).
func matrixRun(t *testing.T, scripts map[string]string) (p *pipeline, run, gofile string) {
	t.Helper()
	gofile = filepath.Join(t.TempDir(), "go")
	for k, v := range scripts {
		scripts[k] = strings.ReplaceAll(v, "{{go}}", gofile)
	}
	home, repo := agentRepo(t, wfMatrix, scripts)
	p = &pipeline{t: t, home: home, repo: repo, env: []string{"PATH=" + standin.PathWithoutAgents()}}
	code, out, errOut := p.js("run", "Add hello.txt")
	if code != 0 || !strings.HasPrefix(out, "run_") {
		t.Fatalf("run: %d %q %q", code, out, errOut)
	}
	return p, strings.Fields(out)[0], gofile
}

// killDaemon kills the daemon with SIGKILL, after writing `stopped` so that
// no shim starts another, and waits for its lock to be free.
func (p *pipeline) killDaemon() {
	p.t.Helper()
	held, info, err := journal.ProbeLock(p.home)
	if err != nil || !held || info.PID <= 1 {
		p.t.Fatalf("no daemon to kill: %v %v %+v", held, err, info)
	}
	os.WriteFile(filepath.Join(p.home, "stopped"), nil, 0o600)
	syscall.Kill(info.PID, syscall.SIGKILL)
	deadline := time.Now().Add(10 * time.Second)
	for {
		if held, _, _ := journal.ProbeLock(p.home); !held {
			return
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("the daemon (pid %d) still holds its lock", info.PID)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// attemptDir is the directory of attempt <stage>.<visit>.<n> of run.
func (p *pipeline) attemptDir(run, attempt string) string {
	return filepath.Join(p.home, "runs", run, "attempts", attempt)
}

// waitFile waits for the file name to exist.
func (p *pipeline) waitFile(name string) {
	p.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(name); err == nil {
			return
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("%s never appeared", name)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// childAlive reports whether attempt dir's child is still running.
func (p *pipeline) childAlive(run, attempt string) bool {
	p.t.Helper()
	var ch shim.Child
	if err := shim.ReadJSON(filepath.Join(p.attemptDir(run, attempt), shim.ChildFile), &ch); err != nil {
		p.t.Fatal(err)
	}
	return syscall.Kill(ch.ChildPID, 0) == nil
}

// once checks that run's journal has exactly one record of each type
// naming attempt.
func (p *pipeline) once(run, attempt string, types ...string) {
	p.t.Helper()
	for _, typ := range types {
		if n := p.count(run, typ, attempt); n != 1 {
			p.t.Errorf("%d %s records for %s, want 1", n, typ, attempt)
		}
	}
}

// noSecondAttempt checks that implement ran as one attempt.
func (p *pipeline) noSecondAttempt(run string) {
	p.t.Helper()
	if n := p.count(run, "attempt.requested", ""); n != 2 { // implement.1.a1 and verify.1.a1
		_, log, _ := p.js("log", run)
		p.t.Fatalf("%d attempts were requested, want 2:\n%s", n, log)
	}
}

const matrixDone = `{"tool": {"name": "jackstay_artifact_write", "args": {"name": "report", "content": "done\n"}}},
  {"write_file": {"path": "hello.txt", "content": "hello\n"}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "added hello.txt"}}}`

// Daemon dies, child alive: the agent keeps running; a restarted daemon
// follows it from the journaled offsets and ingests what it does after;
// nothing re-runs.
func TestMatrixDaemonDiesAgentRuns(t *testing.T) {
	p, run, gofile := matrixRun(t, map[string]string{"implement.json": `[
  {"tool": {"name": "jackstay_note", "args": {"text": "before"}}},
  {"wait_file": "{{go}}"},
  {"tool": {"name": "jackstay_note", "args": {"text": "after"}}},
  ` + matrixDone + `]`})
	p.waitLog(run, "note.added implement.1.a1")
	p.killDaemon()
	if !p.childAlive(run, "implement.1.1") {
		t.Fatal("the agent died with the daemon")
	}
	p.ok("started", "up")
	os.WriteFile(gofile, nil, 0o644)
	p.finish(run, 1)
	p.noSecondAttempt(run)
	p.once(run, "implement.1.a1", "attempt.started", "attempt.session_bound", "attempt.completed", "attempt.exited")
	if n := p.count(run, "note.added", "implement.1.a1"); n != 2 {
		t.Fatalf("%d notes, want 2", n)
	}
}

// Child finished while the daemon was down, with its last tool calls (a
// note, the completion) spooled then: a restarted daemon ingests them and
// the exit, and the stage completes without a new attempt.
func TestMatrixAgentFinishedWhileDaemonDown(t *testing.T) {
	p, run, gofile := matrixRun(t, map[string]string{"implement.json": `[
  {"wait_file": "{{go}}"},
  {"tool": {"name": "jackstay_note", "args": {"text": "while down"}}},
  ` + matrixDone + `]`})
	p.waitLog(run, "attempt.started implement.1.a1")
	p.killDaemon()
	os.WriteFile(gofile, nil, 0o644)
	p.waitFile(filepath.Join(p.attemptDir(run, "implement.1.1"), shim.ExitFile))
	if held, _, _ := journal.ProbeLock(p.home); held {
		t.Fatal("a daemon started while the test kept it down")
	}
	p.ok("started", "up")
	p.finish(run, 1)
	p.noSecondAttempt(run)
	p.once(run, "implement.1.a1", "note.added", "attempt.completed", "attempt.exited")
}

// Tool calls spooled while the daemon was down (an artifact write, a
// question) are applied once by a restarted daemon; the answer given
// after the restart reaches the waiting agent in its turn.
func TestMatrixToolCallsSpooledWhileDaemonDown(t *testing.T) {
	p, run, gofile := matrixRun(t, map[string]string{"implement.json": `[
  {"wait_file": "{{go}}"},
  {"tool": {"name": "jackstay_artifact_write", "args": {"name": "report", "content": "written while the daemon was down\n"}}},
  {"tool": {"name": "jackstay_ask_human", "args": {"question": "Proceed?", "options": ["yes", "no"], "wait_seconds": 600}}},
  {"write_file": {"path": "hello.txt", "content": "hello\n"}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "added hello.txt"}}}]`})
	p.waitLog(run, "attempt.started implement.1.a1")
	p.killDaemon()
	os.WriteFile(gofile, nil, 0o644)
	p.waitFile(filepath.Join(p.attemptDir(run, "implement.1.1"), "out", "0000000002.json"))
	p.ok("started", "up")
	p.wait(run, "asks: Proceed?")
	p.ok("answered implement.1.q1", "answer", "implement.1.q1", "yes")
	p.finish(run, 1)
	p.noSecondAttempt(run)
	p.once(run, "implement.1.a1", "artifact.recorded", "gate.opened", "attempt.completed")
	if out := p.file(run, "implement.1.1", "stdout.log"); !strings.Contains(out, `\"answer\":\"yes\"`) {
		t.Fatalf("the agent never got the answer:\n%s", out)
	}
	// Each of the three tool calls (the write, the question, the
	// completion) was journaled once and answered once: the spooled ones
	// were not answered again by the restarted daemon.
	for _, typ := range []string{"attempt.tool_requested", "attempt.tool_answered"} {
		seen := map[uint64]int{}
		for _, r := range p.records(run, typ) {
			var d struct {
				OutSeq uint64 `json:"out_seq"`
			}
			json.Unmarshal(r.Data, &d)
			seen[d.OutSeq]++
		}
		if len(seen) != 3 || seen[1] != 1 || seen[2] != 1 || seen[3] != 1 {
			t.Errorf("%s by out_seq: %v, want each of 1, 2 and 3 once", typ, seen)
		}
	}
}

// The agent is killed (its shim and its process group, by the pids the
// shim recorded): the attempt is lost and a new attempt resumes the same
// session, counted; the fourth loss fails the run, which rests.
func TestMatrixAgentKilled(t *testing.T) {
	p, run, _ := matrixRun(t, map[string]string{"implement.json": `[{"wait_file": "never"}]`})
	var session string
	for n := 1; n <= 4; n++ {
		att := fmt.Sprintf("implement.1.a%d", n)
		p.waitLog(run, "attempt.started "+att)
		dir := p.attemptDir(run, fmt.Sprintf("implement.1.%d", n))
		p.waitFile(filepath.Join(dir, shim.ChildFile))
		argv := p.argv(run, fmt.Sprintf("implement.1.%d", n))
		if n == 1 {
			session = flagValue(argv, "--session")
		} else if flagValue(argv, "--resume") != session || session == "" {
			t.Fatalf("%s did not resume session %q: %q", att, session, argv)
		}
		var st shim.Started
		var ch shim.Child
		if shim.ReadJSON(filepath.Join(dir, shim.StartedFile), &st) != nil || shim.ReadJSON(filepath.Join(dir, shim.ChildFile), &ch) != nil {
			t.Fatalf("%s: no started.json or child.json", att)
		}
		syscall.Kill(st.ShimPID, syscall.SIGKILL)
		syscall.Kill(-ch.PGID, syscall.SIGKILL)
		p.waitLog(run, "attempt.lost "+att)
	}
	failed := p.wait(run, "status failed")
	for _, want := range []string{"resumes are used up", "implement.1.a4", "jackstay retry"} {
		if !strings.Contains(failed, want) {
			t.Fatalf("status lacks %q:\n%s", want, failed)
		}
	}
	if n := p.count(run, "attempt.retry_scheduled", ""); n != 3 {
		t.Fatalf("%d resumes were scheduled, want 3", n)
	}
	if n := p.count(run, "attempt.requested", ""); n != 4 {
		t.Fatalf("%d attempts were requested, want 4", n)
	}
	p.ok(run+" ok", "verify", run)
	p.ok("stopped", "down")
}

// The daemon dies while an attempt is parked on its question: a restarted
// daemon neither opens the gate again nor resumes before the answer; the
// answer resumes the session once.
func TestMatrixDaemonDiesWhileParked(t *testing.T) {
	p, run, _ := matrixRun(t, map[string]string{
		"implement.1.1.json": `[{"tool": {"name": "jackstay_ask_human", "args": {"question": "Which file?", "wait_seconds": 0}}}]`,
		"implement.1.2.json": `[` + matrixDone + `]`,
	})
	p.waitLog(run, "attempt.parked implement.1.a1")
	p.killDaemon()
	p.ok("started", "up")
	p.wait(run, "asks: Which file?")
	p.ok("answered implement.1.q1", "answer", "implement.1.q1", "hello.txt")
	p.finish(run, 1)
	p.once(run, "implement.1.a1", "gate.opened", "attempt.parked", "attempt.retry_scheduled")
	if n := p.count(run, "attempt.requested", ""); n != 3 { // implement a1, a2; verify
		t.Fatalf("%d attempts were requested, want 3", n)
	}
	if prompt := p.file(run, "implement.1.2", "prompt.md"); !strings.Contains(prompt, "Answer: hello.txt") {
		t.Fatalf("a2's prompt.md:\n%s", prompt)
	}
}

// The daemon dies while the stage waits for the agent's usage limit to
// reset: a restarted daemon keeps the journaled reset time, starting the
// next attempt neither before it nor again. The reset is an hour away, so
// no machine is slow enough to pass it first; the last daemon runs with
// its clock past it, and starts the attempt then.
func TestMatrixDaemonDiesDuringLimitWait(t *testing.T) {
	reset := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	p, run, _ := matrixRun(t, map[string]string{
		"implement.1.1.json": `[{"emit": {"kind": "turn_ended", "reason": "limit", "text": "limit reached", "reset_at": "` +
			reset.Format(time.RFC3339) + `"}}, {"exit": 1}]`,
		"implement.1.2.json": `[` + matrixDone + `]`,
	})
	p.waitLog(run, "attempt.retry_scheduled implement.1.a1")
	p.killDaemon()
	// Before the reset, a restarted daemon waits: no attempt is requested.
	p.ok("started", "up")
	p.wait(run, "waiting for the usage limit until "+reset.Format(time.RFC3339))
	time.Sleep(2 * time.Second)
	if n := p.count(run, "attempt.requested", "implement.1.a2"); n != 0 {
		t.Fatalf("implement.1.a2 was requested before the reset")
	}
	p.killDaemon()
	// Past it (the daemon's clock is), the attempt starts, once.
	p.env = append(p.env, envClock+"=61m")
	p.ok("started", "up")
	p.finish(run, 1)
	p.once(run, "implement.1.a1", "attempt.retry_scheduled")
	for _, r := range p.records(run, "attempt.requested") {
		if r.Stage == "implement" && r.Attempt == 2 && r.TS.Before(reset) {
			t.Fatalf("implement.1.a2 was requested at %v, before the reset %v", r.TS, reset)
		}
	}
	if n := p.count(run, "attempt.requested", ""); n != 3 {
		t.Fatalf("%d attempts were requested, want 3", n)
	}
}

// stragglerScript is an agent script that leaves a process behind, in a
// session of its own and holding child.lock, until release is written (or
// tmp is gone), then does rest.
func stragglerScript(tmp, release, rest string) string {
	insession := filepath.Join(tmp, "insession")
	return `[{"spawn": "touch ` + insession + `; while [ ! -e ` + release + ` ] && [ -d ` + tmp + ` ]; do sleep 0.05; done"},
  {"wait_file": "` + insession + `"}, ` + rest + `]`
}

// waitGates polls `jackstay gates run` until it lists want.
func (p *pipeline) waitGates(run, want string) string {
	p.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		_, out, _ := p.js("gates", run)
		if strings.Contains(out, want) {
			return out
		}
		if time.Now().After(deadline) {
			_, log, _ := p.js("log", run)
			p.t.Fatalf("gates never listed %q:\n%s\n%s", want, out, log)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// An agent stage whose agent completed but left a process holding
// child.lock: past the stage timeout its straggler gate opens, naming the
// lock, and the attempt is asked to stop for the timeout; once the process
// is stopped, recheck lets the end be reported, and the stage fails as
// timed out, as a command stage's does (the stage timeout applies to an
// end reported after it), so the run rests failed.
//
// The timeout is passed by the daemon's clock, not by waiting: once the
// attempt is held, the daemon is restarted with its clock past it. A short
// real timeout raced the agent: on a loaded machine it fired before the
// agent completed, and the attempt was stopped instead.
func TestMatrixAgentStraggler(t *testing.T) {
	tmp := t.TempDir()
	release := filepath.Join(tmp, "release")
	t.Cleanup(func() { os.WriteFile(release, nil, 0o600) })
	wf := strings.Replace(wfMatrix, `"produces": ["report"]}`, `"produces": ["report"], "timeout": "10m"}`, 1)
	home, repo := agentRepo(t, wf, map[string]string{"implement.json": stragglerScript(tmp, release, matrixDone)})
	p := &pipeline{t: t, home: home, repo: repo, env: []string{"PATH=" + standin.PathWithoutAgents()}}
	code, out, errOut := p.js("run", "Add hello.txt")
	if code != 0 || !strings.HasPrefix(out, "run_") {
		t.Fatalf("run: %d %q %q", code, out, errOut)
	}
	run := strings.Fields(out)[0]
	lock := filepath.Join(p.attemptDir(run, "implement.1.1"), shim.ChildLockFile)
	p.waitLog(run, "attempt.held implement.1.a1")
	p.killDaemon()
	p.env = append(p.env, envClock+"=11m")
	p.ok("started", "up")
	gates := p.waitGates(run, "implement.1.a1.straggler")
	if !strings.Contains(gates, "lsof "+lock) {
		t.Fatalf("gates does not name the lock:\n%s", gates)
	}
	os.WriteFile(release, nil, 0o600)
	if code, _, errOut := p.js("decide", "implement.1.a1.straggler", "recheck"); code != 0 && !strings.Contains(errOut, "superseded") {
		t.Fatalf("recheck: %d %q", code, errOut)
	}
	failed := p.wait(run, "status failed")
	if !strings.Contains(failed, "timeout") {
		t.Fatalf("status:\n%s", failed)
	}
	p.once(run, "implement.1.a1", "attempt.held", "attempt.completed", "attempt.exited")
	if n := p.count(run, "gate.opened", "implement.1.a1"); n != 1 {
		t.Fatalf("%d straggler gates opened, want 1", n)
	}
}

// A cancel held up by a process the agent left behind: the straggler gate
// opens at once, and fail gives the attempt up so the run is cancelled.
func TestMatrixAgentStragglerCancel(t *testing.T) {
	tmp := t.TempDir()
	release := filepath.Join(tmp, "release")
	t.Cleanup(func() { os.WriteFile(release, nil, 0o600) })
	home, repo := agentRepo(t, wfMatrix, map[string]string{"implement.json": stragglerScript(tmp, release, `{"wait_file": "never"}`)})
	p := &pipeline{t: t, home: home, repo: repo, env: []string{"PATH=" + standin.PathWithoutAgents()}}
	code, out, errOut := p.js("run", "Add hello.txt")
	if code != 0 || !strings.HasPrefix(out, "run_") {
		t.Fatalf("run: %d %q %q", code, out, errOut)
	}
	run := strings.Fields(out)[0]
	p.waitFile(filepath.Join(tmp, "insession"))
	p.ok("cancel requested", "cancel", run)
	gates := p.waitGates(run, "implement.1.a1.straggler")
	if !strings.Contains(gates, "cancel") {
		t.Fatalf("the gate does not say the cancel waits on it:\n%s", gates)
	}
	p.ok("", "decide", "implement.1.a1.straggler", "fail")
	p.wait(run, "status cancelled")
	if n := p.count(run, "attempt.lost", "implement.1.a1"); n != 1 {
		t.Fatalf("%d attempt.lost, want 1", n)
	}
	os.WriteFile(release, nil, 0o600)
}
