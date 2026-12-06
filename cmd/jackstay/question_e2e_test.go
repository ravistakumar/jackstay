package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/internal/shim"
)

// attemptFile reads file name of attempt <stage>.<visit>.<n> of run.
func attemptFile(t *testing.T, home, run, attempt, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(home, "runs", run, "attempts", attempt, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// An agent asks a question and waits; a person answers it with jackstay
// answer from another process while the turn runs; the agent gets the
// answer in the same turn and completes.
func TestEndToEndQuestionAnsweredInTurn(t *testing.T) {
	home, repo := agentRepo(t, wfImplement, map[string]string{
		"implement.json": `[
  {"tool": {"name": "jackstay_ask_human", "args": {"question": "Lower case?", "options": ["yes", "no"], "wait_seconds": 600}}},
  {"write_file": {"path": "hello.txt", "content": "hello\n"}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "added hello.txt"}}}]`,
	})
	run := startRun(t, home, repo)
	waiting := waitRun(t, home, repo, run, "asks: Lower case?")
	if !strings.Contains(waiting, "jackstay answer implement.1.q1 yes|no") {
		t.Fatalf("status while asking:\n%s", waiting)
	}
	if code, out, errOut := jackstay(t, home, repo, nil, "answer", "implement.1.q1", "yes"); code != 0 || !strings.Contains(out, "answered implement.1.q1") {
		t.Fatalf("answer: %d %q %q", code, out, errOut)
	}
	status := waitRun(t, home, repo, run, "status completed")
	_, log, _ := jackstay(t, home, repo, nil, "log", run)
	for _, want := range []string{"gate.opened implement.1", "gate.decided implement.1", "attempt.tool_answered implement.1.a1"} {
		if !strings.Contains(log, want) {
			t.Fatalf("the journal has no %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, "attempt.parked") || strings.Contains(log, "implement.1.a2") {
		t.Fatalf("the turn did not take the answer:\n%s", log)
	}
	// The agent's stream holds the tool's answer.
	if events := attemptFile(t, home, run, "implement.1.1", "stdout.log"); !strings.Contains(events, `\"answer\":\"yes\"`) &&
		!strings.Contains(events, `"answer":"yes"`) {
		t.Fatalf("the agent never saw the answer:\n%s", events)
	}
	finish(t, home, repo, run, status)
}

// An agent asks and ends its turn: the attempt parks (no nudge); the
// answer resumes the same session with a prompt that carries it.
func TestEndToEndQuestionParkedThenResumed(t *testing.T) {
	home, repo := agentRepo(t, wfImplement, map[string]string{
		"implement.1.1.json": `[
  {"tool": {"name": "jackstay_ask_human", "args": {"question": "What should the file say?", "wait_seconds": 0}}}]`,
		"implement.1.2.json": `[{"write_file": {"path": "hello.txt", "content": "hello\n"}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "added hello.txt"}}}]`,
	})
	run := startRun(t, home, repo)
	waitRun(t, home, repo, run, "asks: What should the file say?")
	deadline := time.Now().Add(30 * time.Second)
	for {
		_, log, _ := jackstay(t, home, repo, nil, "log", run)
		if strings.Contains(log, "attempt.parked implement.1.a1") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("implement.1.a1 never parked:\n%s", log)
		}
		time.Sleep(50 * time.Millisecond)
	}
	_, gates, _ := jackstay(t, home, repo, nil, "gates")
	if !strings.Contains(gates, `jackstay answer implement.1.q1 "<answer>"`) {
		t.Fatalf("gates:\n%s", gates)
	}
	if code, out, errOut := jackstay(t, home, repo, nil, "answer", "implement.1.q1", "say hello"); code != 0 {
		t.Fatalf("answer: %d %q %q", code, out, errOut)
	}
	status := waitRun(t, home, repo, run, "status completed")
	a1, a2 := launchArgv(t, home, run, "implement", 1), launchArgv(t, home, run, "implement", 2)
	if s := flagValue(a1, "--session"); s == "" || flagValue(a2, "--resume") != s {
		t.Fatalf("a1 argv %q, a2 argv %q", a1, a2)
	}
	prompt := attemptFile(t, home, run, "implement.1.2", "prompt.md")
	if !strings.Contains(prompt, "Question: What should the file say?") || !strings.Contains(prompt, "Answer: say hello") {
		t.Fatalf("a2's prompt.md:\n%s", prompt)
	}
	// a1 was told its question is pending as q-implement.1.a1-1; a2's
	// context.json answers it under the same ID.
	if events := attemptFile(t, home, run, "implement.1.1", "stdout.log"); !strings.Contains(events, "pending") ||
		!strings.Contains(events, "q-implement.1.a1-1") {
		t.Fatalf("a1 was not told its question ID:\n%s", events)
	}
	var ctx struct {
		Answers []struct {
			QuestionID string `json:"question_id"`
			Gate       string `json:"gate"`
			Answer     string `json:"answer"`
		} `json:"answers"`
	}
	if err := json.Unmarshal([]byte(attemptFile(t, home, run, "implement.1.2", "context.json")), &ctx); err != nil {
		t.Fatal(err)
	}
	if len(ctx.Answers) != 1 || ctx.Answers[0].QuestionID != "q-implement.1.a1-1" || ctx.Answers[0].Gate != "implement.1.q1" ||
		ctx.Answers[0].Answer != "say hello" {
		t.Fatalf("a2's context.json answers %+v", ctx.Answers)
	}
	_, log, _ := jackstay(t, home, repo, nil, "log", run)
	if strings.Contains(log, "nudge") {
		t.Fatalf("nudged:\n%s", log)
	}
	finish(t, home, repo, run, status)
}

// A blocked completion asks a person; the answer resumes the session.
func TestEndToEndBlockedThenAnswered(t *testing.T) {
	home, repo := agentRepo(t, wfImplement, map[string]string{
		"implement.1.1.json": `[
  {"tool": {"name": "jackstay_complete", "args": {"status": "blocked", "summary": "which greeting?"}}}]`,
		"implement.1.2.json": `[{"write_file": {"path": "hello.txt", "content": "hello\n"}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "added hello.txt"}}}]`,
	})
	run := startRun(t, home, repo)
	waitRun(t, home, repo, run, "asks: blocked: which greeting?")
	if code, out, errOut := jackstay(t, home, repo, nil, "answer", "implement.1.q1", "hello"); code != 0 {
		t.Fatalf("answer: %d %q %q", code, out, errOut)
	}
	status := waitRun(t, home, repo, run, "status completed")
	if prompt := attemptFile(t, home, run, "implement.1.2", "prompt.md"); !strings.Contains(prompt, "Answer: hello") {
		t.Fatalf("a2's prompt.md:\n%s", prompt)
	}
	finish(t, home, repo, run, status)
}

// wfReviewLoop: implement, then a review in a fresh session whose
// changes_requested sends the run back to implement.
const wfReviewLoop = `{"version": 1,
  "env": {"pass": ["JACKSTAY_E2E_MAIN"]},
  "agents": {"bot": {"runner": "fake", "scripts": "fake"}},
  "stages": [
    {"id": "implement", "type": "agent", "agent": "bot", "access": "write", "prompt": "builtin:implement"},
    {"id": "review", "type": "agent", "agent": "bot", "access": "read", "prompt": "builtin:review", "session": "fresh",
     "produces": ["review"], "result": {"verdict": ["approve", "changes_requested"]},
     "on_result": {"changes_requested": "implement"}}
]}`

// A review that requests changes sends the run back to implement, whose
// next visit continues its session with the review as feedback; the
// second review approves and the run completes.
func TestEndToEndReviewLoop(t *testing.T) {
	home, repo := agentRepo(t, wfReviewLoop, map[string]string{
		"implement.1.json": `[{"write_file": {"path": "hello.txt", "content": "hel\n"}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "first try"}}}]`,
		"review.1.json": `[{"tool": {"name": "jackstay_artifact_write", "args": {"name": "review", "content": "hello.txt is cut short\n"}}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "cut short", "result": {"verdict": "changes_requested"}}}}]`,
		"implement.2.json": `[{"write_file": {"path": "hello.txt", "content": "hello\n"}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "fixed"}}}]`,
		"review.2.json": `[{"tool": {"name": "jackstay_artifact_write", "args": {"name": "review", "content": "fine\n"}}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "fine", "result": {"verdict": "approve"}}}}]`,
	})
	run := startRun(t, home, repo)
	status := waitRun(t, home, repo, run, "status completed")
	for _, want := range []string{"implement.2", "review.2"} {
		if !strings.Contains(status, want) {
			t.Fatalf("status lacks %q:\n%s", want, status)
		}
	}
	i1, i2 := launchArgvVisit(t, home, run, "implement", 1), launchArgvVisit(t, home, run, "implement", 2)
	if s := flagValue(i1, "--session"); s == "" || flagValue(i2, "--resume") != s {
		t.Fatalf("implement.1 argv %q, implement.2 argv %q", i1, i2)
	}
	r1, r2 := launchArgvVisit(t, home, run, "review", 1), launchArgvVisit(t, home, run, "review", 2)
	if flagValue(r2, "--resume") != "" || flagValue(r2, "--session") == flagValue(r1, "--session") {
		t.Fatalf("review.1 argv %q, review.2 argv %q", r1, r2)
	}
	prompt := attemptFile(t, home, run, "implement.2.1", "prompt.md")
	for _, want := range []string{"visit 2", "review.1", "verdict=changes_requested", "cut short"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("implement.2's prompt.md lacks %q:\n%s", want, prompt)
		}
	}
	if ctx := attemptFile(t, home, run, "implement.2.1", "context.json"); !strings.Contains(ctx, "verdict=changes_requested") {
		t.Fatalf("implement.2's context.json has no feedback:\n%s", ctx)
	}
	var branch string
	for _, l := range strings.Split(status, "\n") {
		if f := strings.Fields(l); len(f) == 2 && f[0] == "branch" {
			branch = f[1]
		}
	}
	if got := gitT(t, repo, "show", branch+":hello.txt"); got != "hello" {
		t.Fatalf("hello.txt on %s: %q", branch, got)
	}
	if code, out, errOut := jackstay(t, home, repo, nil, "verify", run); code != 0 || !strings.Contains(out, run+" ok") {
		t.Fatalf("verify: %d %q %q", code, out, errOut)
	}
	if code, out, _ := jackstay(t, home, repo, nil, "down"); code != 0 || !strings.Contains(out, "stopped") {
		t.Fatalf("down: %d %q", code, out)
	}
}

// launchArgvVisit returns the argv of attempt 1 of visit of stage.
func launchArgvVisit(t *testing.T, home, run, stage string, visit int) []string {
	t.Helper()
	var l shim.Launch
	dir := filepath.Join(home, "runs", run, "attempts", fmt.Sprintf("%s.%d.1", stage, visit))
	if err := shim.ReadJSON(filepath.Join(dir, shim.LaunchFile), &l); err != nil {
		t.Fatal(err)
	}
	return l.Argv
}
