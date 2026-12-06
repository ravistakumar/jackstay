package engine

import (
	"strings"
	"testing"
	"time"
)

// An agent's model and effort travel in every attempt's spec, and are
// repeated at the top of attempt.requested: the first attempt's, and a
// resumed one's, read from the workflow run.created fixed, so a replay or
// a resume uses the same values.
func TestAgentModelEffortInSpec(t *testing.T) {
	src := strings.Replace(wfAgent, `"bot": {"runner": "fake", "scripts": "fake"}`,
		`"bot": {"runner": "fake", "scripts": "fake", "model": "small-1", "effort": "low"}`, 1)
	if src == wfAgent {
		t.Fatal("test bug: the agent was not replaced")
	}
	m := newAgentSim(t, src, agentFiles, map[string]string{"bot": "fake"})
	m.prepare()
	m.wantIntents("start_attempt spec.1.a1")
	if in := Outbox(m.s)[0].Attempt; in.Model != "small-1" || in.Effort != "low" {
		t.Fatalf("the start intent's spec has model %q, effort %q", in.Model, in.Effort)
	}
	wantRequested := func(id string) {
		t.Helper()
		last := m.recs[len(m.recs)-1]
		var req AttemptRequested
		mustDecode(t, last, &req)
		if last.Type != EventAttemptRequested || req.Spec.Model != "small-1" || req.Spec.Effort != "low" ||
			req.Model != "small-1" || req.Effort != "low" {
			t.Fatalf("%s: %s %s", id, last.Type, last.Data)
		}
		for _, k := range []string{`"model":"small-1","effort":"low"`} {
			if strings.Count(string(last.Data), k) != 2 {
				t.Fatalf("%s: attempt.requested does not have %s in the spec and at the top: %s", id, k, last.Data)
			}
		}
	}
	wantRequested("spec.1.a1")

	m.start("spec.1.a1")
	m.bind("spec.1.a1", "sess-1")
	m.lose("spec.1.a1")
	m.settle()
	m.now = m.now.Add(10 * time.Second)
	m.settle()
	m.wantIntents("start_attempt spec.1.a2")
	a2 := m.attempt("spec.1.a2")
	if !a2.Spec.Resume || a2.Spec.Model != "small-1" || a2.Spec.Effort != "low" {
		t.Fatalf("the resumed attempt's spec %+v", a2.Spec)
	}
	wantRequested("spec.1.a2")
}

// An agent without a model or effort journals neither.
func TestAgentNoModelEffort(t *testing.T) {
	m := agentSim(t)
	m.prepare()
	last := m.recs[len(m.recs)-1]
	if last.Type != EventAttemptRequested || strings.Contains(string(last.Data), `"model"`) || strings.Contains(string(last.Data), `"effort"`) {
		t.Fatalf("%s %s", last.Type, last.Data)
	}
}
