package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/mailbox"
)

// wfAsk is one agent stage whose fake agent asks two questions, waiting
// for each, then completes.
const wfAsk = `{"version": 1, "agents": {"bot": {"runner": "fake", "scripts": "fake"}}, "stages": [
  {"id": "spec", "type": "agent", "agent": "bot", "access": "read", "prompt": "builtin:spec"}
]}`

const askScript = `[
  {"tool": {"name": "jackstay_ask_human", "args": {"question": "Which colour?", "options": ["red", "blue"], "wait_seconds": 600}}},
  {"tool": {"name": "jackstay_ask_human", "args": {"question": "And its name?", "wait_seconds": 600}}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "asked"}}}
]`

// askFixture starts a run of wfAsk against a daemon in this process and
// waits for its first question.
func askFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{home: newHome(t), repo: initRepo(t, wfAsk)}
	os.MkdirAll(filepath.Join(f.repo, ".jackstay", "fake"), 0o755)
	if err := os.WriteFile(filepath.Join(f.repo, ".jackstay", "fake", "spec.json"), []byte(askScript), 0o644); err != nil {
		t.Fatal(err)
	}
	f.env, _, _ = testEnv(t, f.home, f.repo)
	f.d = startDaemon(t, f.home)
	r := cliRun(t, f.env, "run", "--detach", "Ask away")
	if r.code != 0 {
		t.Fatalf("run: %+v", r)
	}
	f.run = strings.Fields(r.out)[0]
	waitGate(t, f.home, f.run)
	return f
}

// jackstay answer answers an agent's questions while it waits: by option,
// by number, and as free text from stdin; gates and status show the
// question, its options and the command. Mistakes are usage errors that
// send nothing.
func TestAnswer(t *testing.T) {
	f := askFixture(t)
	r := cliRun(t, f.env, "gates")
	for _, want := range []string{"spec.1.q1  " + f.run + "  question", "asks: Which colour?", "1) red", "2) blue",
		"jackstay answer spec.1.q1 red|blue"} {
		if !strings.Contains(r.out, want) {
			t.Fatalf("gates lacks %q:\n%s", want, r.out)
		}
	}
	r = cliRun(t, f.env, "status", f.run)
	for _, want := range []string{"open: jackstay answer spec.1.q1 red|blue", "asks: Which colour?", "1) red"} {
		if !strings.Contains(r.out, want) {
			t.Fatalf("status lacks %q:\n%s", want, r.out)
		}
	}
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"answer", "spec.1.q1"}, 2, "name one gate and the answer"},
		{[]string{"answer", "spec.1.q1", "green"}, 2, `takes red or blue (or its number), not "green"`},
		{[]string{"answer", "spec.1.q1", "--choice", "3"}, 2, "options 1 to 2, not 3"},
		{[]string{"answer", "nope.1.q1", "red"}, 1, "no open gate"},
		{[]string{"decide", "spec.1.q1", "red"}, 2, "is a question: jackstay answer spec.1.q1 red|blue"},
	} {
		if r := cliRun(t, f.env, c.args...); r.code != c.code || !strings.Contains(r.errOut, c.want) {
			t.Fatalf("%v: %+v, want %d and %q", c.args, r, c.code, c.want)
		}
	}
	// A stale subject is refused by the daemon.
	g := state(t, f.home, f.run).Gates["spec.1.q1"]
	var out, errb strings.Builder
	senv := f.env
	senv.Stdout, senv.Stderr = &out, &errb
	c := &cmd{name: "answer", env: senv}
	if code := sendDecision(c, gateJSON{Run: f.run, Gate: g.ID, Kind: g.Kind, Digest: "stale", Options: g.Options}, "red", ""); code == ExitOK {
		t.Fatalf("a stale answer was taken: %s %s", out.String(), errb.String())
	}
	r = cliRun(t, f.env, "answer", "spec.1.q1", "--choice", "2")
	if r.code != 0 || !strings.Contains(r.out, "answered spec.1.q1") {
		t.Fatalf("answer: %+v", r)
	}
	eventually(t, 30*time.Second, "the second question", func() bool {
		_, ok := state(t, f.home, f.run).Gates["spec.1.q2"]
		return ok
	})
	if r := cliRun(t, f.env, "answer", "spec.1.q2", "  "); r.code != 2 || !strings.Contains(r.errOut, "empty") {
		t.Fatalf("blank answer: %+v", r)
	}
	env := f.env
	env.Stdin = strings.NewReader("call it teal\n")
	if r := cliRun(t, env, "answer", "spec.1.q2", "-"); r.code != 0 {
		t.Fatalf("answer from stdin: %+v", r)
	}
	waitStatus(t, f.home, f.run, engine.StatusCompleted)
	s := state(t, f.home, f.run)
	if s.Gates["spec.1.q1"].Choice != "blue" || s.Gates["spec.1.q2"].Choice != "call it teal" {
		t.Fatalf("gates %+v", s.Gates)
	}
	// The agent's own tool server saw both answers.
	for _, id := range []string{"spec.1.q1", "spec.1.q2"} {
		if g := s.Gates[id]; g.Seen != g.Subject.Digest {
			t.Fatalf("gate %s seen %q", id, g.Seen)
		}
	}
}

// Inside an agent session answer refuses and sends nothing.
func TestAnswerRefusedInAgentSession(t *testing.T) {
	home := newHome(t)
	env, _, _ := testEnv(t, home, t.TempDir())
	env.Getenv = func(k string) string {
		if k == "JACKSTAY_AGENT" {
			return "1"
		}
		return ""
	}
	r := cliRun(t, env, "answer", "spec.1.q1", "red")
	if r.code != 3 || !strings.Contains(r.errOut, "agent session") {
		t.Fatalf("%+v", r)
	}
	if names, _ := mailbox.Inbox(home).List(); len(names) != 0 {
		t.Fatalf("sent %v", names)
	}
}

// gateCommand names the command for each kind of gate.
func TestGateCommand(t *testing.T) {
	for _, c := range []struct {
		kind    string
		options []string
		want    string
	}{
		{engine.GateQuestion, nil, `jackstay answer g "<answer>"`},
		{engine.GateQuestion, []string{"a", "b"}, "jackstay answer g a|b"},
		{engine.GateApproval, []string{"approve", "reject"}, "jackstay approve g"},
		{engine.GateBudget, []string{"extend", "stop"}, "jackstay decide g extend|stop"},
		{engine.GateAmbiguous, []string{"succeeded", "failed", "rerun"}, "jackstay decide g succeeded|failed|rerun"},
	} {
		if got := gateCommand("g", c.kind, c.options); got != c.want {
			t.Errorf("%s %v: %q, want %q", c.kind, c.options, got, c.want)
		}
	}
}

// attach prompts at an agent's question while the agent waits: an option
// by number, then free text; the run completes.
func TestAttachAnswersQuestions(t *testing.T) {
	f := askFixture(t)
	term := &fakeTerm{answers: []string{"7", "2", "call it teal"}}
	env := f.env
	env.Term = term
	r := cliRun(t, env, "attach", f.run)
	if r.code != 0 {
		t.Fatalf("attach: %+v", r)
	}
	for _, want := range []string{"gate spec.1.q1 asks: Which colour?", "1) red", "answer one of red or blue, or 1 to 2",
		"gate spec.1.q2 asks: And its name?", "run completed"} {
		if !strings.Contains(r.out, want) {
			t.Fatalf("attach output lacks %q:\n%s", want, r.out)
		}
	}
	if len(term.prompts) != 3 || !strings.Contains(term.prompts[0], "with an option or its number") {
		t.Fatalf("prompts %q", term.prompts)
	}
	s := state(t, f.home, f.run)
	if s.Gates["spec.1.q1"].Choice != "blue" || s.Gates["spec.1.q2"].Choice != "call it teal" {
		t.Fatalf("gates %+v", s.Gates)
	}
}
