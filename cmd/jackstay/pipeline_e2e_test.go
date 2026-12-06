package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/shim"
	"github.com/ravistakumar/jackstay/internal/standin"
	"github.com/ravistakumar/jackstay/internal/supervisor"
	"github.com/ravistakumar/jackstay/runner"
	"github.com/ravistakumar/jackstay/workflow"
)

// envScripts names a directory of fake agent scripts. A daemon started
// with it (the test binary, re-executed) runs every claude and codex agent
// as the scripted fake agent, following the script it finds there for the
// attempt: the test-only seam that runs the default workflow, whose agents
// are claude and codex, with the fake agent (daemon.Options.Runners). The
// claude and codex the run finds installed are stand-ins that never run.
const envScripts = "JACKSTAY_E2E_SCRIPTS"

// scriptedRunners is the runner registry of a daemon whose claude and
// codex agents follow the scripts in dir.
func scriptedRunners(dir string) map[string]supervisor.RunnerFor {
	exe, err := os.Executable()
	if err != nil {
		panic(err)
	}
	scripted := func(engine.AttemptSpec, []byte) (runner.Runner, error) {
		return scriptedFake{Fake: runner.NewFake(exe, nil), exe: exe, dir: dir}, nil
	}
	return map[string]supervisor.RunnerFor{
		workflow.RunnerFake: func(_ engine.AttemptSpec, script []byte) (runner.Runner, error) {
			return runner.NewFake(exe, script), nil
		},
		workflow.RunnerClaude: scripted,
		workflow.RunnerCodex:  scripted,
	}
}

// scriptedFake is the fake runner with its script read, at launch, from
// dir: the first of <stage>.<visit>.<n>.json, <stage>.<visit>.json and
// <stage>.json there (engine.ScriptCandidates), by the attempt's
// directory name.
type scriptedFake struct {
	*runner.Fake
	exe, dir string
}

// Launch launches the fake agent with the attempt's script.
func (f scriptedFake) Launch(t runner.Turn) (runner.Launch, error) {
	parts := strings.Split(filepath.Base(t.AttemptDir), ".")
	if len(parts) != 3 {
		return runner.Launch{}, fmt.Errorf("scripted fake: attempt directory %s", t.AttemptDir)
	}
	visit, err1 := strconv.Atoi(parts[1])
	n, err2 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil {
		return runner.Launch{}, fmt.Errorf("scripted fake: attempt directory %s", t.AttemptDir)
	}
	for _, p := range engine.ScriptCandidates(".", parts[0], visit, n) {
		if b, err := os.ReadFile(filepath.Join(f.dir, p)); err == nil {
			return runner.NewFake(f.exe, b).Launch(t)
		}
	}
	return runner.Launch{}, fmt.Errorf("scripted fake: no script in %s for %s", f.dir, filepath.Base(t.AttemptDir))
}

// pipeline is a repository with no workflow file, whose checks are
// detected from its Makefile, and the data directory, the scripts
// directory and the environment to run the built-in default pipeline in
// it with the scripted fake agent.
type pipeline struct {
	t                  *testing.T
	home, repo, script string
	env                []string
}

// makefile is the repository's Makefile: its test target, which detection
// finds and the verify stage runs, checks that hello.txt says hello.
const makefile = "test:\n\t@grep -qx hello hello.txt || { echo \"hello.txt does not say hello\"; exit 1; }\n"

// newPipeline makes a pipeline whose scripts are scripts, by file name.
// The PATH the run captures holds stand-ins for claude and codex (this
// test binary, linked; they never run) and no installed agent CLI.
func newPipeline(t *testing.T, scripts map[string]string) *pipeline {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := &pipeline{t: t, home: filepath.Join(tmp, "home"), repo: filepath.Join(tmp, "repo"), script: filepath.Join(tmp, "scripts")}
	t.Cleanup(func() { reap(t, p.home); settle(p.home) })
	os.MkdirAll(p.repo, 0o755)
	os.MkdirAll(p.script, 0o755)
	gitT(t, p.repo, "init", "-q", "-b", "main", "--template=")
	os.WriteFile(filepath.Join(p.repo, "README.md"), []byte("hello\n"), 0o644)
	os.WriteFile(filepath.Join(p.repo, "Makefile"), []byte(makefile), 0o644)
	gitT(t, p.repo, "add", "-A")
	gitT(t, p.repo, "commit", "-q", "-m", "initial")
	for name, s := range scripts {
		p.write(name, s)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(tmp, "bin")
	os.MkdirAll(bin, 0o755)
	for _, name := range []string{"claude", "codex"} {
		if err := os.Symlink(exe, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	p.env = []string{"PATH=" + bin + string(os.PathListSeparator) + standin.PathWithoutAgents(), envScripts + "=" + p.script}
	return p
}

// write writes the script name.
func (p *pipeline) write(name, script string) {
	p.t.Helper()
	if err := os.WriteFile(filepath.Join(p.script, name), []byte(script), 0o644); err != nil {
		p.t.Fatal(err)
	}
}

// js runs jackstay in the repository with the pipeline's environment.
func (p *pipeline) js(args ...string) (int, string, string) {
	p.t.Helper()
	return jackstay(p.t, p.home, p.repo, p.env, args...)
}

// ok runs jackstay and fails the test unless it exits 0 and its stdout
// holds want.
func (p *pipeline) ok(want string, args ...string) string {
	p.t.Helper()
	code, out, errOut := p.js(args...)
	if code != 0 || !strings.Contains(out, want) {
		p.t.Fatalf("jackstay %q: %d %q %q", args, code, out, errOut)
	}
	return out
}

// start starts the run and returns it.
func (p *pipeline) start() string {
	p.t.Helper()
	code, out, errOut := p.js("run", "Add hello.txt")
	if code != 0 || !strings.HasPrefix(out, "run_") {
		p.t.Fatalf("run: %d %q %q", code, out, errOut)
	}
	if !strings.Contains(errOut, "no workflow file: using the built-in default pipeline") {
		p.t.Fatalf("run does not say it uses the built-in default: %q", errOut)
	}
	return strings.Fields(out)[0]
}

// wait polls status until it holds want.
func (p *pipeline) wait(run, want string) string {
	p.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		_, out, _ := p.js("status", run)
		if strings.Contains(out, want) {
			return out
		}
		if time.Now().After(deadline) {
			_, show, _ := p.js("show", run)
			_, log, _ := p.js("log", run)
			p.t.Fatalf("run %s never showed %q:\n%s\n%s", run, want, show, log)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// waitLog polls the run's journal until it holds want.
func (p *pipeline) waitLog(run, want string) string {
	p.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		_, out, _ := p.js("log", run)
		if strings.Contains(out, want) {
			return out
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("run %s's journal never had %q:\n%s", run, want, out)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// approve waits for gate to open and approves it.
func (p *pipeline) approve(run, gate string) {
	p.t.Helper()
	p.wait(run, "waiting on "+gate)
	p.ok("approved "+gate, "approve", gate)
}

// file reads file name of attempt dir (<stage>.<visit>.<n>) of run.
func (p *pipeline) file(run, attempt, name string) string {
	p.t.Helper()
	return attemptFile(p.t, p.home, run, attempt, name)
}

// argv is the launch argv of attempt dir of run.
func (p *pipeline) argv(run, attempt string) []string {
	p.t.Helper()
	var l shim.Launch
	if err := shim.ReadJSON(filepath.Join(p.home, "runs", run, "attempts", attempt, shim.LaunchFile), &l); err != nil {
		p.t.Fatal(err)
	}
	return l.Argv
}

// record is a journal record as the tests read it.
type record struct {
	Seq     uint64          `json:"seq"`
	TS      time.Time       `json:"ts"`
	Type    string          `json:"type"`
	Stage   string          `json:"stage"`
	Visit   int             `json:"visit"`
	Attempt int             `json:"attempt"`
	Data    json.RawMessage `json:"data"`
}

// records returns run's journal records of type typ ("" for all), read
// from events.log whole (jackstay log shortens data).
func (p *pipeline) records(run, typ string) []record {
	p.t.Helper()
	b, err := os.ReadFile(filepath.Join(p.home, "runs", run, "events.log"))
	if err != nil {
		p.t.Fatal(err)
	}
	var out []record
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var r record
		_, body, _ := strings.Cut(l, " ") // <hash> <record>
		if err := json.Unmarshal([]byte(body), &r); err != nil {
			p.t.Fatalf("events.log: %v: %q", err, l)
		}
		if typ == "" || r.Type == typ {
			out = append(out, r)
		}
	}
	return out
}

// count is how many of run's records have type typ and name attempt
// (<stage>.<visit>.a<n>; "" for any).
func (p *pipeline) count(run, typ, attempt string) int {
	p.t.Helper()
	n := 0
	for _, r := range p.records(run, typ) {
		if attempt == "" || fmt.Sprintf("%s.%d.a%d", r.Stage, r.Visit, r.Attempt) == attempt {
			n++
		}
	}
	return n
}

// feedback is the feedback in attempt dir's context.json.
func (p *pipeline) feedback(run, attempt string) string {
	p.t.Helper()
	var c struct {
		Feedback string `json:"feedback"`
	}
	if err := json.Unmarshal([]byte(p.file(run, attempt, "context.json")), &c); err != nil {
		p.t.Fatal(err)
	}
	return c.Feedback
}

// finish checks that the completed run is sealed, that its branch changes
// only hello.txt, to hello, in commits harness commits, that verify
// passes, and stops the daemon.
func (p *pipeline) finish(run string, commits int) {
	p.t.Helper()
	status := p.wait(run, "status completed")
	var j struct {
		Sealed bool `json:"sealed"`
	}
	deadline := time.Now().Add(30 * time.Second)
	for !j.Sealed {
		if time.Now().After(deadline) {
			p.t.Fatalf("run %s is not sealed", run)
		}
		_, out, _ := p.js("status", "--json", run)
		json.Unmarshal([]byte(out), &j)
		time.Sleep(50 * time.Millisecond)
	}
	var branch string
	for _, l := range strings.Split(status, "\n") {
		if f := strings.Fields(l); len(f) == 2 && f[0] == "branch" {
			branch = f[1]
		}
	}
	if got := gitT(p.t, p.repo, "show", branch+":hello.txt"); got != "hello" {
		p.t.Fatalf("hello.txt on %s: %q", branch, got)
	}
	if files := gitT(p.t, p.repo, "diff", "--name-only", "main", branch); files != "hello.txt" {
		p.t.Fatalf("the branch changes %q", files)
	}
	if n := gitT(p.t, p.repo, "rev-list", "--count", "main.."+branch); n != strconv.Itoa(commits) {
		p.t.Fatalf("%s harness commits on %s, want %d", n, branch, commits)
	}
	p.ok(run+" ok", "verify", run)
	p.ok("stopped", "down")
}

// Scripts of the default pipeline's agents.
const (
	pipeSpec = `[
  {"tool": {"name": "jackstay_artifact_write", "args": {"name": "spec", "content": "# Spec\n\nAdd hello.txt saying hello.\n"}}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "wrote the spec"}}}]`
	pipeImplement = `[{"write_file": {"path": "hello.txt", "content": "hello\n"}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "added hello.txt"}}}]`
	pipeImplementBad = `[{"write_file": {"path": "hello.txt", "content": "hel\n"}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "added hello.txt"}}}]`
	pipeReviewApprove = `[
  {"tool": {"name": "jackstay_artifact_write", "args": {"name": "review", "content": "No findings.\n"}}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "looks right", "result": {"verdict": "approve"}}}}]`
	pipeReviewChanges = `[
  {"tool": {"name": "jackstay_artifact_write", "args": {"name": "review", "content": "hello.txt: add a second line.\n"}}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "one finding", "result": {"verdict": "changes_requested"}}}}]`
)

// The built-in default pipeline, with no workflow file, end to end
// through the real daemon with the fake agent in place of claude and
// codex: the spec agent asks a question, answered from another process,
// and writes the spec; the spec is approved; implement writes hello.txt;
// the detected check passes; review approves; the change is approved and
// ship (no commands) succeeds. The run completes and seals, verify passes
// and the branch holds the one harness commit.
func TestEndToEndDefaultPipeline(t *testing.T) {
	p := newPipeline(t, map[string]string{
		"spec.json": `[
  {"tool": {"name": "jackstay_ask_human", "args": {"question": "Which greeting?", "options": ["hello", "hi"], "wait_seconds": 600}}},
  {"tool": {"name": "jackstay_artifact_write", "args": {"name": "spec", "content": "# Spec\n\nAdd hello.txt saying hello.\n"}}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "wrote the spec"}}}]`,
		"implement.json": pipeImplement,
		"review.json":    pipeReviewApprove,
	})
	run := p.start()
	p.wait(run, "asks: Which greeting?")
	p.ok("answered spec.1.q1", "answer", "spec.1.q1", "hello")
	p.approve(run, "approve-spec.1")
	p.approve(run, "approve-ship.1")
	p.finish(run, 1)

	// The run stored the built-in default, with the detected check, and
	// the built-in prompts; its agents chose the stand-ins.
	journal, err := os.ReadFile(filepath.Join(p.home, "runs", run, "events.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"builtin:spec":"`, `"builtin:implement":"`, `"builtin:review":"`,
		`"runners":{"builder":"claude","reviewer":"codex"}`, `"workflow_digest":"` + workflow.Digest(workflow.BuiltinWorkflow(workflow.Checks{Kind: "make", Run: []string{"make test"}}))} {
		if !strings.Contains(string(journal), want) {
			t.Errorf("run.created has no %s", want)
		}
	}
	_, log, _ := p.js("log", run)
	for _, want := range []string{"attempt.tool_answered spec.1.a1", "gate.decided spec.1", "stage.succeeded approve-spec.1",
		"stage.succeeded implement.1", "stage.succeeded verify.1", "stage.succeeded review.1", "stage.succeeded approve-ship.1",
		"stage.succeeded ship.1", "run.completed"} {
		if !strings.Contains(log, want) {
			t.Errorf("the journal has no %q:\n%s", want, log)
		}
	}
	// One attempt per agent stage: nothing was resumed or nudged.
	if strings.Contains(log, ".a2") {
		t.Errorf("an agent stage took a second attempt:\n%s", log)
	}
}

// The verify stage fails, which sends the run back to implement: the
// implement session continues (--resume) with the failing check's output
// as feedback, and the second pass is verified.
func TestEndToEndDefaultPipelineVerifyLoop(t *testing.T) {
	p := newPipeline(t, map[string]string{
		"spec.json": pipeSpec, "implement.1.json": pipeImplementBad, "implement.2.json": pipeImplement, "review.json": pipeReviewApprove,
	})
	run := p.start()
	p.approve(run, "approve-spec.1")
	p.approve(run, "approve-ship.1")
	p.finish(run, 2)
	s := flagValue(p.argv(run, "implement.1.1"), "--session")
	if a := p.argv(run, "implement.2.1"); s == "" || flagValue(a, "--resume") != s {
		t.Fatalf("implement.2 did not continue implement.1's session %q: %q", s, a)
	}
	if fb := p.feedback(run, "implement.2.1"); !strings.Contains(fb, "hello.txt does not say hello") {
		t.Fatalf("implement.2's feedback lacks the check's output:\n%s", fb)
	}
	_, log, _ := p.js("log", run)
	for _, want := range []string{"stage.failed verify.1", "stage.entered implement.2", "stage.succeeded verify.2"} {
		if !strings.Contains(log, want) {
			t.Errorf("the journal has no %q:\n%s", want, log)
		}
	}
}

// Review asks for changes, which sends the run back to implement in the
// same session; review then runs again in a fresh session (session:
// fresh) and approves.
func TestEndToEndDefaultPipelineReviewLoop(t *testing.T) {
	p := newPipeline(t, map[string]string{
		"spec.json": pipeSpec, "implement.json": pipeImplement,
		"review.1.json": pipeReviewChanges, "review.2.json": pipeReviewApprove,
	})
	run := p.start()
	p.approve(run, "approve-spec.1")
	p.approve(run, "approve-ship.1")
	p.finish(run, 1)
	s := flagValue(p.argv(run, "implement.1.1"), "--session")
	if a := p.argv(run, "implement.2.1"); s == "" || flagValue(a, "--resume") != s {
		t.Fatalf("implement.2 did not continue implement.1's session %q: %q", s, a)
	}
	// The feedback names the verdict and the summary, and points at the
	// review, which implement.2 can read.
	if fb := p.feedback(run, "implement.2.1"); !strings.Contains(fb, "verdict=changes_requested") || !strings.Contains(fb, "one finding") ||
		!strings.Contains(fb, "review") {
		t.Fatalf("implement.2's feedback lacks the review:\n%s", fb)
	}
	if got := p.file(run, "implement.2.1", "artifacts/review"); got != "hello.txt: add a second line.\n" {
		t.Fatalf("implement.2 cannot read the review: %q", got)
	}
	// The reviewer runs on codex (here the fake in its place), which takes
	// no preset session: a fresh session is a turn without --resume, and
	// an attempt that resumes nothing.
	if r2 := p.argv(run, "review.2.1"); slices.Contains(r2, "--resume") {
		t.Fatalf("review.2 resumed a session: %q", r2)
	}
	for _, r := range p.records(run, "attempt.requested") {
		resumes := strings.Contains(string(r.Data), `"resume_of":"implement.1.a1"`)
		if r.Stage == "review" && r.Visit == 2 && strings.Contains(string(r.Data), `"resume_of"`) ||
			r.Stage == "implement" && r.Visit == 2 && !resumes {
			t.Fatalf("%s.%d.a%d: %s", r.Stage, r.Visit, r.Attempt, r.Data)
		}
	}
}

// Rejecting the spec with a comment sends the run back to spec, whose
// next visit gets the comment as feedback; the run then completes.
func TestEndToEndDefaultPipelineSpecRejected(t *testing.T) {
	p := newPipeline(t, map[string]string{"spec.json": pipeSpec, "implement.json": pipeImplement, "review.json": pipeReviewApprove})
	run := p.start()
	p.wait(run, "waiting on approve-spec.1")
	p.ok("rejected approve-spec.1", "reject", "approve-spec.1", "--comment", "Say why hello.")
	p.approve(run, "approve-spec.2")
	if fb := p.feedback(run, "spec.2.1"); !strings.Contains(fb, "Say why hello.") {
		t.Fatalf("spec.2's feedback lacks the rejection's comment:\n%s", fb)
	}
	p.approve(run, "approve-ship.1")
	p.finish(run, 1)
}

// Cancelling while implement runs stops the agent and cancels and seals
// the run.
func TestEndToEndDefaultPipelineCancel(t *testing.T) {
	p := newPipeline(t, map[string]string{"spec.json": pipeSpec,
		"implement.json": `[{"write_file": {"path": "hello.txt", "content": "hel"}}, {"wait_file": "never"}]`})
	run := p.start()
	p.approve(run, "approve-spec.1")
	p.waitLog(run, "attempt.started implement.1.a1")
	p.ok("", "cancel", run)
	p.wait(run, "status cancelled")
	dir := filepath.Join(p.home, "runs", run, "attempts", "implement.1.1")
	var e shim.Exit
	if err := shim.ReadJSON(filepath.Join(dir, shim.ExitFile), &e); err != nil {
		t.Fatalf("the agent has no exit.json: %v", err)
	}
	if held, _ := shim.LockHeld(filepath.Join(dir, shim.ChildLockFile)); held {
		t.Fatal("the agent's child.lock is still held")
	}
	var j struct {
		Sealed bool `json:"sealed"`
	}
	deadline := time.Now().Add(30 * time.Second)
	for !j.Sealed {
		if time.Now().After(deadline) {
			t.Fatalf("run %s is not sealed", run)
		}
		_, out, _ := p.js("status", "--json", run)
		json.Unmarshal([]byte(out), &j)
		time.Sleep(50 * time.Millisecond)
	}
	p.ok(run+" ok", "verify", run)
	p.ok("stopped", "down")
}

// Verify keeps failing: once implement's three loops are used up the run
// fails and rests, with a reason naming the loop; jackstay retry takes it
// up again, and with the check passing it completes.
func TestEndToEndDefaultPipelineLoopCap(t *testing.T) {
	p := newPipeline(t, map[string]string{
		"spec.json": pipeSpec, "implement.json": pipeImplementBad, "implement.5.json": pipeImplement, "review.json": pipeReviewApprove,
	})
	run := p.start()
	p.approve(run, "approve-spec.1")
	failed := p.wait(run, "status failed")
	if !strings.Contains(failed, "verify.4 failed (exit) and its 3 loops are used up") {
		t.Fatalf("the reason does not name the loop:\n%s", failed)
	}
	p.ok("", "retry", run)
	p.approve(run, "approve-ship.1")
	p.finish(run, 2)
}
