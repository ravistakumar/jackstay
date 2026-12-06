package engine

import (
	"strings"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/runner"
	"github.com/ravistakumar/jackstay/workflow"
)

// endAgentCost ends attempt id with an exit code, a turn end and what the
// invocation cost.
func (m *sim) endAgentCost(id string, code int, turn string, cost float64) {
	m.t.Helper()
	a := m.attempt(id)
	m.must(m.at(onAttempt(dr(EventAttemptExited, AttemptExited{Code: code, Offset: 10,
		Stdout: &blob.Ref{SHA256: "out-" + id, Size: 10}, TurnEnded: turn, Usage: Usage{CostUSD: cost}}), a.Stage, a.Visit, a.N)))
}

// spendSim is wfBudget (implement has $2) up to implement.1.a1, started in
// session sess-1.
func spendSim(t *testing.T) *sim {
	m := newAgentSim(t, wfBudget, map[string]string{"builtin:implement": "d", "fake/implement.json": "s"}, map[string]string{"bot": "fake"})
	m.prepare()
	m.runAttempt("plan.1.a1", 0)
	m.start("implement.1.a1")
	m.bind("implement.1.a1", "sess-1")
	return m
}

// waitAndSettle moves the clock past any scheduled wait.
func (m *sim) waitAndSettle() {
	m.settle()
	m.now = m.now.Add(time.Hour)
	m.settle()
}

// Each invocation reports its own cost, so the visit's spend is the sum,
// and a later attempt of the visit is told the budget and what is spent
// (runner.Policy.SpentUSD), so it can cap itself at what is left.
func TestBudgetSpentAcrossAttempts(t *testing.T) {
	m := spendSim(t)
	if p := m.attempt("implement.1.a1").Spec.Policy; p.BudgetUSD != 200 || p.SpentUSD != 0 {
		t.Fatalf("a1 policy %+v", p)
	}
	m.endAgentCost("implement.1.a1", 1, runner.ReasonTransient, 0.75)
	m.waitAndSettle()
	if p := m.attempt("implement.1.a2").Spec.Policy; p.BudgetUSD != 200 || p.SpentUSD != 0.75 {
		t.Fatalf("a2 policy %+v", p)
	}
	m.start("implement.1.a2")
	m.endAgentCost("implement.1.a2", 1, runner.ReasonError, 0.5)
	m.waitAndSettle()
	if p := m.attempt("implement.1.a3").Spec.Policy; p.BudgetUSD != 200 || p.SpentUSD != 1.25 {
		t.Fatalf("a3 policy %+v", p)
	}
}

// When the visit's attempts together have spent the budget, an attempt
// that ends without completing opens the budget gate instead of being
// resumed, whatever its own turn end; stop fails the stage and a new
// visit starts its spend again.
func TestBudgetSpentOpensGate(t *testing.T) {
	m := spendSim(t)
	m.endAgentCost("implement.1.a1", 1, runner.ReasonTransient, 1.5)
	m.waitAndSettle()
	m.start("implement.1.a2")
	m.endAgentCost("implement.1.a2", 1, runner.ReasonError, 0.6)
	m.settle()
	g, ok := m.s.Gates["implement.1.a2.budget"]
	if !ok || g.Kind != GateBudget || g.Status != GateStatusOpen || !strings.Contains(g.Prompt, "$2.10 used") {
		t.Fatalf("gate %+v; journal %v", g, m.types(0))
	}
	if m.attempt("implement.1.a2").Retry != nil {
		t.Fatal("a2 was scheduled for a resume past its budget")
	}
	m.decideGate(g.ID, ChoiceStop, "")
	m.settle()
	m.runAttempt("plan.2.a1", 0)
	m.effects() // implement's visit 2 feedback
	m.settle()
	if p := m.attempt("implement.2.a1").Spec.Policy; p.SpentUSD != 0 || p.BudgetUSD != 200 {
		t.Fatalf("implement.2.a1 policy %+v", p)
	}
}

// A stage without a budget is never stopped by spend.
func TestNoBudgetNoSpendGate(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	m.start("spec.1.a1")
	m.bind("spec.1.a1", "sess-1")
	m.endAgentCost("spec.1.a1", 1, runner.ReasonTransient, 50)
	m.settle()
	if r := m.scheduled("spec.1.a1"); r.Mode != RetryResume {
		t.Fatalf("scheduled %+v", r)
	}
	m.now = m.now.Add(time.Hour)
	m.settle()
	if p := m.attempt("spec.1.a2").Spec.Policy; p.SpentUSD != 50 || p.BudgetUSD != 0 {
		t.Fatalf("a2 policy %+v", p)
	}
}

// The engine's choices of a preset session and of a resume come from the
// runner's capability table, for every runner.
func TestCapabilitiesFromRunner(t *testing.T) {
	for _, name := range []string{workflow.RunnerFake, workflow.RunnerClaude, workflow.RunnerCodex, "cursor"} {
		caps, _ := runner.CapabilitiesOf(name)
		if presetSession(name) != caps.PresetSessionID || canResume(name) != caps.Resume {
			t.Errorf("%s: preset %v resume %v, the runner says %+v", name, presetSession(name), canResume(name), caps)
		}
	}
}
