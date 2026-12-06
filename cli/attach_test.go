package cli

import (
	"os"
	"strings"
	"testing"

	"github.com/ravistakumar/jackstay/engine"
)

// Without a terminal, attach prints the run's transitions so far and, at
// an open gate, how to approve it, and exits 0.
func TestAttachWithoutTerminal(t *testing.T) {
	f := newFixture(t, false)
	g := waitGate(t, f.home, f.run)
	r := cliRun(t, f.env, "attach", f.run)
	if r.code != 0 {
		t.Fatalf("%+v", r)
	}
	for _, want := range []string{"stage build.1 entered", "attempt build.1.a1 exited 0", "stage build.1 succeeded", "gate " + g.ID + " opened",
		"gate " + g.ID + " open: jackstay approve " + g.ID} {
		if !strings.Contains(r.out, want) {
			t.Fatalf("no %q in\n%s", want, r.out)
		}
	}
}

// On a terminal, attach prompts at the gate: view shows the change, then
// approve sends the decision and attach follows the run to its end.
func TestAttachPromptsOnTerminal(t *testing.T) {
	f := newFixture(t, false)
	g := waitGate(t, f.home, f.run)
	term := &fakeTerm{answers: []string{"v", "a"}}
	env := f.env
	env.Term = term
	r := cliRun(t, env, "attach", f.run)
	if r.code != 0 {
		t.Fatalf("%+v", r)
	}
	if len(term.prompts) != 2 || !strings.Contains(term.prompts[0], "[a]pprove") {
		t.Fatalf("prompts %q", term.prompts)
	}
	for _, want := range []string{"+hi", "f.txt", "approved " + g.ID, "run completed"} {
		if !strings.Contains(r.out, want) {
			t.Fatalf("no %q in\n%s", want, r.out)
		}
	}
	if st := state(t, f.home, f.run).Status; st != engine.StatusCompleted {
		t.Fatalf("status %s", st)
	}
}

// Detach leaves the gate open; reject asks for a reason first.
func TestAttachDetachAndReject(t *testing.T) {
	f := newFixture(t, false)
	g := waitGate(t, f.home, f.run)
	env := f.env
	env.Term = &fakeTerm{answers: []string{"d"}}
	if r := cliRun(t, env, "attach", f.run); r.code != 0 || !strings.Contains(r.out, "detached") {
		t.Fatalf("%+v", r)
	}
	if st := state(t, f.home, f.run).Gates[g.ID].Status; st != engine.GateStatusOpen {
		t.Fatalf("gate %s after detach", st)
	}
	term := &fakeTerm{answers: []string{"r", "try again"}}
	env.Term = term
	r := cliRun(t, env, "attach", f.run)
	if r.code != 1 || !strings.Contains(r.out, "rejected "+g.ID) || !strings.Contains(r.out, "run failed") {
		t.Fatalf("%+v", r)
	}
	if c := state(t, f.home, f.run).Gates[g.ID].Comment; c != "try again" {
		t.Fatalf("comment %q", c)
	}
}

// hookTerm runs hook before giving each answer.
type hookTerm struct {
	fakeTerm
	hook func()
}

func (h *hookTerm) ReadLine(prompt string) (string, error) {
	h.hook()
	return h.fakeTerm.ReadLine(prompt)
}

// A journal that vanishes (or shrinks) while attach follows it is reported,
// not sliced past its end.
func TestAttachJournalVanishes(t *testing.T) {
	f := newFixture(t, false)
	waitGate(t, f.home, f.run)
	startDaemon(t, f.home)
	path := runPath(f.home, f.run)
	away := path + ".away"
	env := f.env
	env.Term = &hookTerm{fakeTerm: fakeTerm{answers: []string{"a"}}, hook: func() {
		if err := os.Rename(path, away); err != nil {
			t.Error(err)
		}
	}}
	t.Cleanup(func() { os.Rename(away, path) })
	r := cliRun(t, env, "attach", f.run)
	if r.code != ExitError || !strings.Contains(r.errOut, "journal") {
		t.Fatalf("%+v", r)
	}
}
