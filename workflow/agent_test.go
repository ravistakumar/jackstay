package workflow

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

// designExampleYAML is the example workflow of docs/design.md.
const designExampleYAML = `# .jackstay/workflow.yaml — this is also the built-in default
version: 1
defaults: {agent: builder, timeout: 45m, budget_usd: 5}
agents:
  builder:  {runner: claude}
  reviewer: {runner: codex, fallback: claude}   # a fresh claude session if codex is not installed
stages:
  - id: spec
    type: agent
    access: read
    prompt: prompts/spec.md
    produces: [spec]
  - id: approve-spec                   # you approve the spec before any code is written
    type: gate
    show: [spec]
    on_reject: spec
  - id: implement
    type: agent
    access: write
    prompt: prompts/implement.md
    needs: [spec]
  - id: verify
    type: command
    run: ["go build ./...", "go test ./..."]   # detected from the repo: Go, npm, Cargo, pytest, make
    on_fail: implement
    max_loops: 3
  - id: review
    type: agent
    agent: reviewer
    access: read
    session: fresh                     # each pass reads the code cold; other stages continue their session
    prompt: prompts/review.md
    needs: [spec]
    produces: [review]
    result:
      verdict: [approve, changes_requested]
    on_result:
      changes_requested: implement
    max_loops: 2
  - id: approve-ship                   # you approve the final diff at an exact commit
    type: gate
    show: [diff, verify, review]
    on_reject: implement
  - id: ship
    type: command
    idempotent: false                  # never re-run blindly after a crash; ask instead
    run: []                            # default leaves the branch ready; set to push, open a PR or deploy
`

// designExample is designExampleYAML in JSON.
const designExample = `{
  "version": 1,
  "defaults": {"agent": "builder", "timeout": "45m", "budget_usd": 5},
  "agents": {
    "builder": {"runner": "claude"},
    "reviewer": {"runner": "codex", "fallback": "claude"}
  },
  "stages": [
    {"id": "spec", "type": "agent", "access": "read", "prompt": "prompts/spec.md", "produces": ["spec"]},
    {"id": "approve-spec", "type": "gate", "show": ["spec"], "on_reject": "spec"},
    {"id": "implement", "type": "agent", "access": "write", "prompt": "prompts/implement.md", "needs": ["spec"]},
    {"id": "verify", "type": "command", "run": ["go build ./...", "go test ./..."], "on_fail": "implement", "max_loops": 3},
    {"id": "review", "type": "agent", "agent": "reviewer", "access": "read", "session": "fresh",
     "prompt": "prompts/review.md", "produces": ["review"], "needs": ["spec"],
     "result": {"verdict": ["approve", "changes_requested"]},
     "on_result": {"changes_requested": "implement"}, "max_loops": 2},
    {"id": "approve-ship", "type": "gate", "show": ["diff", "verify", "review"], "on_reject": "implement"},
    {"id": "ship", "type": "command", "idempotent": false, "run": []}
  ]
}`

func designExampleWant() *Workflow {
	m45 := Duration(45 * time.Minute)
	return &Workflow{
		Version:   1,
		Defaults:  Defaults{Agent: "builder", Timeout: m45, BudgetUSD: 500},
		Agents:    map[string]Agent{"builder": {Runner: RunnerClaude}, "reviewer": {Runner: RunnerCodex, Fallback: RunnerClaude}},
		Workspace: Workspace{Root: RootData},
		Stages: []Stage{
			{ID: "spec", Type: TypeAgent, Agent: "builder", Access: AccessRead, Prompt: "prompts/spec.md",
				Produces: []string{"spec"}, Session: SessionContinue, Network: NetworkOff, BudgetUSD: 500,
				MaxLoops: 3, Timeout: m45},
			{ID: "approve-spec", Type: TypeGate, Show: []string{"spec"}, OnReject: "spec"},
			{ID: "implement", Type: TypeAgent, Agent: "builder", Access: AccessWrite, Prompt: "prompts/implement.md",
				Needs: []string{"spec"}, Session: SessionContinue, Network: NetworkOff, BudgetUSD: 500,
				MaxLoops: 3, Timeout: m45},
			{ID: "verify", Type: TypeCommand, Run: []string{"go build ./...", "go test ./..."}, OnFail: "implement",
				MaxLoops: 3, Idempotent: true, Timeout: m45},
			{ID: "review", Type: TypeAgent, Agent: "reviewer", Access: AccessRead, Prompt: "prompts/review.md",
				Produces: []string{"review"}, Needs: []string{"spec"}, Session: SessionFresh, Network: NetworkOff, BudgetUSD: 500,
				Result:   map[string][]string{"verdict": {"approve", "changes_requested"}},
				OnResult: map[string]string{"changes_requested": "implement"}, MaxLoops: 2, Timeout: m45},
			{ID: "approve-ship", Type: TypeGate, Show: []string{"diff", "verify", "review"}, OnReject: "implement"},
			{ID: "ship", Type: TypeCommand, Run: []string{}, MaxLoops: 3, Idempotent: false, Timeout: m45},
		},
	}
}

// builtinPrompts is doc with every prompts/<name>.md replaced by
// builtin:<name>.
func builtinPrompts(doc string) string {
	for _, n := range []string{BuiltinSpec, BuiltinImplement, BuiltinReview} {
		doc = strings.ReplaceAll(doc, "prompts/"+n+".md", BuiltinPrefix+n)
	}
	return doc
}

// The design's example parses, in YAML and in JSON, to the same workflow.
func TestDesignExample(t *testing.T) {
	want := designExampleWant()
	for _, tc := range []struct{ name, doc string }{
		{"wf.json", designExample},
		{"wf.yaml", designExampleYAML},
	} {
		got, err := Parse(tc.name, []byte(tc.doc))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s =\n%+v\nwant\n%+v", tc.name, got, want)
		}
		if files := got.PromptFiles(); !reflect.DeepEqual(files, []string{"prompts/spec.md", "prompts/implement.md", "prompts/review.md"}) {
			t.Errorf("%s: PromptFiles = %q", tc.name, files)
		}
		b, err := Parse(tc.name, []byte(builtinPrompts(tc.doc)))
		if err != nil {
			t.Fatalf("%s with built-in prompts: %v", tc.name, err)
		}
		if b.Stages[4].Prompt != "builtin:review" || len(b.PromptFiles()) != 0 {
			t.Errorf("%s with built-in prompts: review prompt %q, files %q", tc.name, b.Stages[4].Prompt, b.PromptFiles())
		}
	}
}

// designExampleYAML is the design's example, not a variant of it.
func TestDesignExampleIsTheDesigns(t *testing.T) {
	d := readDoc(t, "../docs/design.md")
	doc := block(t, "design.md", d, "### Workflow model", "```yaml\n", "```")
	if doc != designExampleYAML {
		t.Errorf("designExampleYAML differs from the example in docs/design.md:\n%s", doc)
	}
}

// An agent stage takes its agent, timeout and budget from defaults, and
// session, network and max_loops from the built-in defaults.
func TestAgentStageDefaults(t *testing.T) {
	got, err := Parse("wf.yaml", []byte(`version: 1
defaults:
  agent: b
  timeout: 2h
  budget_usd: 0.05
agents:
  b: {runner: codex}
  c: {runner: claude}
stages:
  - {id: x, type: agent, access: read, prompt: builtin:spec}
  - id: y
    type: agent
    agent: c
    access: write
    prompt: p/y.md
    session: fresh
    network: on
    budget_usd: "12.5"
    timeout: 5m
    max_loops: 20
`))
	if err != nil {
		t.Fatal(err)
	}
	want := []Stage{
		{ID: "x", Type: TypeAgent, Agent: "b", Access: AccessRead, Prompt: "builtin:spec",
			Session: SessionContinue, Network: NetworkOff, BudgetUSD: 5, MaxLoops: DefaultMaxLoops, Timeout: Duration(2 * time.Hour)},
		{ID: "y", Type: TypeAgent, Agent: "c", Access: AccessWrite, Prompt: "p/y.md",
			Session: SessionFresh, Network: NetworkOn, BudgetUSD: 1250, MaxLoops: 20, Timeout: Duration(5 * time.Minute)},
	}
	if !reflect.DeepEqual(got.Stages, want) {
		t.Errorf("stages =\n%+v\nwant\n%+v", got.Stages, want)
	}
	// Without a default timeout or budget: DefaultTimeout, and no budget.
	got, err = Parse("wf.json", []byte(`{"version": 1, "agents": {"a": {"runner": "claude"}},
  "stages": [{"id": "x", "type": "agent", "agent": "a", "access": "read", "prompt": "builtin:spec"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if s := got.Stages[0]; s.Timeout != DefaultTimeout || s.BudgetUSD != 0 || s.MaxLoops != DefaultMaxLoops {
		t.Errorf("stage %+v", s)
	}
}

func TestPromptFiles(t *testing.T) {
	w := &Workflow{Stages: []Stage{
		{ID: "a", Type: TypeAgent, Prompt: "b.md"},
		{ID: "c", Type: TypeCommand},
		{ID: "d", Type: TypeAgent, Prompt: "builtin:spec"},
		{ID: "e", Type: TypeAgent, Prompt: "a/x.md"},
		{ID: "f", Type: TypeAgent, Prompt: "b.md"},
	}}
	if got := w.PromptFiles(); !reflect.DeepEqual(got, []string{"b.md", "a/x.md"}) {
		t.Errorf("PromptFiles = %q", got)
	}
	if got := (&Workflow{}).PromptFiles(); len(got) != 0 {
		t.Errorf("PromptFiles of no stages = %q", got)
	}
}

// agentsLine declares two agents; it is line 3 of every workflow agentWF
// builds.
const agentsLine = `  "agents": {"builder": {"runner": "claude"}, "reviewer": {"runner": "codex", "fallback": "claude"}},` + "\n"

// agentWF is a workflow with the agents of agentsLine, the top-level lines
// extra (each ending in ",\n"), and the stages, one per line.
func agentWF(extra string, stages ...string) string {
	return "{\n  \"version\": 1,\n" + agentsLine + extra + "  \"stages\": [\n    " + strings.Join(stages, ",\n    ") + "\n  ]\n}"
}

// ag is an agent stage with id, the builder agent and read access, plus
// the keys in more (each with a leading comma).
func ag(id, more string) string {
	return `{"id": "` + id + `", "type": "agent", "agent": "builder", "access": "read", "prompt": "builtin:spec"` + more + `}`
}

// agp is an agent stage x with the given prompt value, as JSON text.
func agp(prompt string) string {
	return `{"id": "x", "type": "agent", "agent": "builder", "access": "read", "prompt": ` + prompt + `}`
}

const (
	wantBudgetRule  = `budget_usd must be an amount of US dollars greater than 0 and at most 10000, with at most two decimal places, such as 5 or 0.50`
	wantNameRule    = `must match ^[a-z][a-z0-9-]{0,31}$ (lowercase letters, digits and hyphens; start with a letter; at most 32 characters)`
	wantResultRule  = `must match ^[a-z][a-z0-9_]{0,31}$ (lowercase letters, digits and underscores; start with a letter; at most 32 characters)`
	wantShowOptions = `"diff", an artifact of an earlier stage or an earlier command stage`
)

func TestAgentValidation(t *testing.T) {
	cases := []struct {
		name string
		doc  string
		msgs []string
	}{
		// agents.
		{"agents not an object", top(`"agents": §[]`),
			[]string{`agents must be an object`}},
		{"agent name", top(`"agents": {§"Builder": {"runner": "claude"}}`),
			[]string{`agents: agent name "Builder" ` + wantNameRule}},
		{"agent not an object", top(`"agents": {"b": §"claude"}`),
			[]string{`agents.b must be an object`}},
		{"unknown agent key", top(`"agents": {"b": {"runner": "claude", §"fallbak": "codex"}}`),
			[]string{`agents.b: unknown key "fallbak"; did you mean "fallback"?`}},
		{"missing runner", top(`"agents": {"b": §{}}`),
			[]string{`agents.b: missing "runner" (claude or codex)`}},
		{"runner typo", top(`"agents": {"b": {"runner": §"claud"}}`),
			[]string{`agents.b: unknown runner "claud"; did you mean "claude"?`}},
		{"unknown runner", top(`"agents": {"b": {"runner": §"gpt-x"}}`),
			[]string{`agents.b: unknown runner "gpt-x" (want "claude" or "codex")`}},
		{"runner not a string", top(`"agents": {"b": {"runner": §5}}`),
			[]string{`agents.b: runner must be "claude" or "codex"`}},
		{"unknown fallback", top(`"agents": {"b": {"runner": "claude", "fallback": §"gemini"}}`),
			[]string{`agents.b: unknown fallback runner "gemini" (want "claude" or "codex")`}},
		{"fallback is the runner", top(`"agents": {"b": {"runner": "claude", "fallback": §"claude"}}`),
			[]string{`agents.b: fallback "claude" is the runner itself; it must be another runner`}},

		// scripts: the fake agent's, and nobody else's.
		{"scripts on a claude agent", top(`"agents": {"b": {"runner": "claude", "scripts": §"fake"}}`),
			[]string{`agents.b: scripts is only for the fake runner, and neither runner "claude" nor a fallback is fake`}},
		{"fake agent without scripts", top(`"agents": {"b": §{"runner": "fake"}}`),
			[]string{`agents.b: missing "scripts" (a directory under .jackstay/ holding the fake agent's scripts)`}},
		{"fake fallback without scripts", top(`"agents": {"b": §{"runner": "claude", "fallback": "fake"}}`),
			[]string{`agents.b: missing "scripts" (a directory under .jackstay/ holding the fake agent's scripts)`}},
		{"scripts not a string", top(`"agents": {"b": {"runner": "fake", "scripts": §5}}`),
			[]string{`agents.b: scripts must be a directory under .jackstay/`}},
		{"scripts absolute", top(`"agents": {"b": {"runner": "fake", "scripts": §"/etc"}}`),
			[]string{`agents.b: scripts "/etc" must be a path relative to .jackstay/`}},
		{"scripts escapes", top(`"agents": {"b": {"runner": "fake", "scripts": §"a/../.."}}`),
			[]string{`agents.b: scripts "a/../.." must stay inside .jackstay/: it has a ".." part`}},
		{"scripts empty", top(`"agents": {"b": {"runner": "fake", "scripts": §""}}`),
			[]string{`agents.b: scripts must not be empty`}},
		{"scripts trailing slash", top(`"agents": {"b": {"runner": "fake", "scripts": §"fake/"}}`),
			[]string{`agents.b: scripts "fake/" has an empty part (a doubled or trailing /)`}},

		// defaults.
		{"defaults.agent names no agent", agentWF(`  "defaults": {"agent": §"buider"},`+"\n", cmdA),
			[]string{`defaults.agent "buider" names no agent in agents; did you mean "builder"?`}},
		{"defaults.agent without agents", top(`"defaults": {"agent": §"builder"}`),
			[]string{`defaults.agent "builder" names no agent in agents`}},
		{"defaults.agent not a string", agentWF(`  "defaults": {"agent": §5},`+"\n", cmdA),
			[]string{`defaults.agent must be the name of an agent in agents`}},
		{"a malformed defaults.agent is reported once", agentWF(`  "defaults": {"agent": §5},`+"\n",
			`{"id": "x", "type": "agent", "access": "read", "prompt": "builtin:spec"}`),
			[]string{`defaults.agent must be the name of an agent in agents`}},
		{"defaults.agent empty", agentWF(`  "defaults": {"agent": §""},`+"\n",
			`{"id": "x", "type": "agent", "access": "read", "prompt": "builtin:spec"}`),
			[]string{`defaults.agent must be the name of an agent in agents`}},
		{"defaults.budget_usd zero", top(`"defaults": {"budget_usd": §0}`),
			[]string{`defaults.` + wantBudgetRule}},
		{"defaults.budget_usd a string", top(`"defaults": {"budget_usd": §"5"}`),
			[]string{`defaults.` + wantBudgetRule}},
		{"inherited agent with no agents", "{\n  \"version\": 1,\n  \"defaults\": {\"agent\": §\"builder\"},\n  \"stages\": [\n    " +
			`§{"id": "x", "type": "agent", "access": "read", "prompt": "builtin:spec"}` + "\n  ]\n}",
			[]string{`defaults.agent "builder" names no agent in agents`, `stage "x": no agent: defaults.agent "builder" is not in agents`}},

		// shell and allow_full_access.
		{"shell not an object", top(`"shell": §[]`),
			[]string{`shell must be an object`}},
		{"unknown shell key", top(`"shell": {§"alow": []}`),
			[]string{`shell: unknown key "alow"; did you mean "allow"?`}},
		{"shell.allow not a list", top(`"shell": {"allow": §"go test"}`),
			[]string{`shell.allow must be a list of strings`}},
		{"shell.allow empty string", top(`"shell": {"allow": ["go test", §""]}`),
			[]string{`shell.allow[1] must not be empty`}},
		{"shell.allow repeated", top(`"shell": {"allow": ["go test", "make", §"go test"]}`),
			[]string{`shell.allow[2]: "go test" is listed twice`}},
		{"allow_full_access a string", top(`"allow_full_access": §"true"`),
			[]string{`allow_full_access must be true or false`}},

		// Keys and types.
		{"agent key on a command stage", one(`{"id": "a", "type": "command", §"prompt": "x.md"}`),
			[]string{`stage "a": unknown key "prompt"`}},
		{"agent key on a gate", one(`{"id": "g", "type": "gate", §"access": "read"}`),
			[]string{`stage "g": unknown key "access"`}},
		{"run on an agent stage", agentWF("", ag("x", `, §"run": []`)),
			[]string{`stage "x": key "run" is only valid on command stages`}},
		{"idempotent on an agent stage", agentWF("", ag("x", `, §"idempotent": true`)),
			[]string{`stage "x": key "idempotent" is only valid on command stages`}},
		{"show on an agent stage", agentWF("", ag("x", `, §"show": ["diff"]`)),
			[]string{`stage "x": key "show" is only valid on gate stages`}},
		{"unknown key on an agent stage", agentWF("", ag("x", `, §"promt": "x.md"`)),
			[]string{`stage "x": unknown key "promt"; did you mean "prompt"?`}},
		{"type typo", one(`{"id": "a", "type": §"agnet"}`),
			[]string{`stage "a": unknown type "agnet"; did you mean "agent"?`}},

		// agent.
		{"stage agent not in agents", agentWF("", `{"id": "x", "type": "agent", "agent": §"buildr", "access": "read", "prompt": "builtin:spec"}`),
			[]string{`stage "x": agent "buildr" is not in agents; did you mean "builder"?`}},
		{"stage agent not a string", agentWF("", `{"id": "x", "type": "agent", "agent": §5, "access": "read", "prompt": "builtin:spec"}`),
			[]string{`stage "x": agent must be the name of an agent in agents`}},
		{"no agent", agentWF("", `§{"id": "x", "type": "agent", "access": "read", "prompt": "builtin:spec"}`),
			[]string{`stage "x": no agent: set "agent" on the stage or defaults.agent`}},

		// access.
		{"missing access", agentWF("", `§{"id": "x", "type": "agent", "agent": "builder", "prompt": "builtin:spec"}`),
			[]string{`stage "x": missing "access" (read, write or full)`}},
		{"unknown access", agentWF("", `{"id": "x", "type": "agent", "agent": "builder", "access": §"admin", "prompt": "builtin:spec"}`),
			[]string{`stage "x": access must be "read", "write" or "full" (got "admin")`}},
		{"full access not allowed", agentWF("", `{"id": "x", "type": "agent", "agent": "builder", "access": §"full", "prompt": "builtin:spec"}`),
			[]string{`stage "x": access "full" needs "allow_full_access": true at the top of the workflow`}},
		{"full access refused by false", agentWF(`  "allow_full_access": false,`+"\n", `{"id": "x", "type": "agent", "agent": "builder", "access": §"full", "prompt": "builtin:spec"}`),
			[]string{`stage "x": access "full" needs "allow_full_access": true at the top of the workflow`}},

		// prompt.
		{"missing prompt", agentWF("", `§{"id": "x", "type": "agent", "agent": "builder", "access": "read"}`),
			[]string{`stage "x": missing "prompt" (a file under .jackstay/, or builtin:spec, builtin:implement or builtin:review)`}},
		{"prompt not a string", agentWF("", agp(`§5`)),
			[]string{`stage "x": prompt must be a string`}},
		{"built-in prompt typo", agentWF("", agp(`§"builtin:specs"`)),
			[]string{`stage "x": prompt: unknown built-in prompt "specs"; did you mean "builtin:spec"?`}},
		{"unknown built-in prompt", agentWF("", agp(`§"builtin:zzzzzz"`)),
			[]string{`stage "x": prompt: unknown built-in prompt "zzzzzz" (want builtin:spec, builtin:implement or builtin:review)`}},
		{"empty prompt", agentWF("", agp(`§""`)),
			[]string{`stage "x": prompt must not be empty`}},
		{"absolute prompt", agentWF("", agp(`§"/etc/passwd"`)),
			[]string{`stage "x": prompt "/etc/passwd" must be a path relative to .jackstay/`}},
		{"prompt with ..", agentWF("", agp(`§"../x.md"`)),
			[]string{`stage "x": prompt "../x.md" must stay inside .jackstay/: it has a ".." part`}},
		{"prompt with .. later", agentWF("", agp(`§"a/../../x.md"`)),
			[]string{`stage "x": prompt "a/../../x.md" must stay inside .jackstay/: it has a ".." part`}},
		{"prompt with an empty part", agentWF("", agp(`§"a//b.md"`)),
			[]string{`stage "x": prompt "a//b.md" has an empty part (a doubled or trailing /)`}},
		{"prompt ending in /", agentWF("", agp(`§"a/"`)),
			[]string{`stage "x": prompt "a/" has an empty part (a doubled or trailing /)`}},
		{"prompt with a backslash", agentWF("", agp(`§"a\\b.md"`)),
			[]string{`stage "x": prompt "a\\b.md" must separate its parts with /, not \`}},

		// produces and needs.
		{"produces not a list", agentWF("", ag("x", `, "produces": §"spec"`)),
			[]string{`stage "x": produces must be a list of strings`}},
		{"artifact name", agentWF("", ag("x", `, "produces": [§"Spec"]`)),
			[]string{`stage "x": artifact name "Spec" ` + wantNameRule}},
		{"artifact twice in a stage", agentWF("", ag("x", `, "produces": ["spec", §"spec"]`)),
			[]string{`stage "x": produces "spec" twice`}},
		{"artifact called diff", agentWF("", ag("x", `, "produces": [§"diff"]`)),
			[]string{`stage "x": an artifact cannot be called "diff": in show that name means the diff`}},
		{"artifact from two stages", agentWF("", ag("x", `, "produces": ["spec"]`), ag("y", `, "produces": [§"spec"]`)),
			[]string{`stage "y": artifact "spec" is already produced by stage "x"`}},
		{"artifact named like a command stage", agentWF("", cmdA, ag("x", `, "produces": [§"a"]`)),
			[]string{`stage "x": artifact "a" has the id of command stage "a"; show could not tell them apart`}},
		{"artifact named like a later command stage", agentWF("", ag("x", `, "produces": [§"a"]`), cmdA),
			[]string{`stage "x": artifact "a" has the id of command stage "a"; show could not tell them apart`}},
		{"needs nothing produced", agentWF("", ag("x", `, "produces": ["spec"]`), ag("y", `, "needs": [§"spce"]`)),
			[]string{`stage "y": needs "spce" is not produced by an earlier stage; did you mean "spec"?`}},
		{"needs a later artifact", agentWF("", ag("x", `, "needs": [§"spec"]`), ag("y", `, "produces": ["spec"]`)),
			[]string{`stage "x": needs "spec" is produced by stage "y", which does not come earlier`}},
		{"needs its own artifact", agentWF("", ag("x", `, "produces": ["spec"], "needs": [§"spec"]`)),
			[]string{`stage "x": needs "spec" is produced by stage "x", which does not come earlier`}},
		{"needs item not a string", agentWF("", ag("x", `, "needs": [§1]`)),
			[]string{`stage "x": needs[0] must be a string`}},

		// show and artifacts.
		{"show a later artifact", agentWF("", `{"id": "g", "type": "gate", "show": [§"spec"]}`, ag("x", `, "produces": ["spec"]`)),
			[]string{`stage "g": show item "spec" is produced by stage "x", which does not come earlier`}},
		{"show suggests an artifact", agentWF("", ag("x", `, "produces": ["spec"]`), `{"id": "g", "type": "gate", "show": [§"spce"]}`),
			[]string{`stage "g": show item "spce" is not ` + wantShowOptions + `; did you mean "spec"?`}},
		{"show an agent stage", agentWF("", ag("x", ""), `{"id": "g", "type": "gate", "show": [§"x"]}`),
			[]string{`stage "g": show item "x" is not a command stage; it must be ` + wantShowOptions}},

		// session, network, budget_usd.
		{"unknown session", agentWF("", ag("x", `, "session": §"new"`)),
			[]string{`stage "x": session must be "continue" or "fresh" (got "new")`}},
		{"session not a string", agentWF("", ag("x", `, "session": §true`)),
			[]string{`stage "x": session must be "continue" or "fresh"`}},
		{"unknown network", agentWF("", ag("x", `, "network": §"yes"`)),
			[]string{`stage "x": network must be "on" or "off" (got "yes")`}},
		{"network a boolean", agentWF("", ag("x", `, "network": §true`)),
			[]string{`stage "x": network must be "on" or "off"`}},
		{"budget 0", agentWF("", ag("x", `, "budget_usd": §0`)), []string{`stage "x": ` + wantBudgetRule}},
		{"budget -1", agentWF("", ag("x", `, "budget_usd": §-1`)), []string{`stage "x": ` + wantBudgetRule}},
		{"budget 1e2", agentWF("", ag("x", `, "budget_usd": §1e2`)), []string{`stage "x": ` + wantBudgetRule}},
		{"budget 0.001", agentWF("", ag("x", `, "budget_usd": §0.001`)), []string{`stage "x": ` + wantBudgetRule}},
		{"budget 10001", agentWF("", ag("x", `, "budget_usd": §10001`)), []string{`stage "x": ` + wantBudgetRule}},
		{"budget a string", agentWF("", ag("x", `, "budget_usd": §"5"`)), []string{`stage "x": ` + wantBudgetRule}},

		// result and on_result.
		{"result not an object", agentWF("", ag("x", `, "result": §["approve"]`)),
			[]string{`stage "x": result must be an object of one field to its values`}},
		{"two result fields", agentWF("", ag("x", `, "result": {"verdict": ["ok"], §"mood": ["calm"]}`)),
			[]string{`stage "x": result may have only one field for now`}},
		{"result field name", agentWF("", ag("x", `, "result": {§"Verdict": ["ok"]}`)),
			[]string{`stage "x": result field "Verdict" ` + wantResultRule}},
		{"result values empty", agentWF("", ag("x", `, "result": {"verdict": §[]}`)),
			[]string{`stage "x": result.verdict must be a non-empty list of values`}},
		{"result values not a list", agentWF("", ag("x", `, "result": {"verdict": §"ok"}`)),
			[]string{`stage "x": result.verdict must be a non-empty list of values`}},
		{"result value name", agentWF("", ag("x", `, "result": {"verdict": ["ok", §"Approve"]}`)),
			[]string{`stage "x": result value "Approve" ` + wantResultRule}},
		{"result value repeated", agentWF("", ag("x", `, "result": {"verdict": ["ok", §"ok"]}`)),
			[]string{`stage "x": result value "ok" is listed twice`}},
		{"result value not a string", agentWF("", ag("x", `, "result": {"verdict": [§1]}`)),
			[]string{`stage "x": result.verdict[0] must be a string`}},
		{"on_result without result", agentWF("", cmdA, ag("x", `, "on_result": §{"ok": "a"}`)),
			[]string{`stage "x": on_result needs "result"`}},
		{"on_result not an object", agentWF("", cmdA, ag("x", `, "result": {"verdict": ["ok"]}, "on_result": §["a"]`)),
			[]string{`stage "x": on_result must be an object of result values to earlier stages`}},
		{"on_result key not a value", agentWF("", cmdA, ag("x", `, "result": {"verdict": ["approve"]}, "on_result": {§"aprove": "a"}`)),
			[]string{`stage "x": on_result key "aprove" is not a value of result.verdict; did you mean "approve"?`}},
		{"on_result target later", agentWF("", ag("x", `, "result": {"verdict": ["no"]}, "on_result": {"no": §"a"}`), cmdA),
			[]string{`stage "x": on_result.no "a" is a later stage; it must name an earlier stage`}},
		{"on_result target itself", agentWF("", ag("x", `, "result": {"verdict": ["no"]}, "on_result": {"no": §"x"}`)),
			[]string{`stage "x": on_result.no "x" is the stage itself; it must name an earlier stage`}},
		{"on_result target unknown", agentWF("", cmdA, ag("x", `, "result": {"verdict": ["no"]}, "on_result": {"no": §"b"}`)),
			[]string{`stage "x": on_result.no "b" is not an earlier stage; did you mean "a"?`}},
		{"on_result target not a string", agentWF("", cmdA, ag("x", `, "result": {"verdict": ["no"]}, "on_result": {"no": §1}`)),
			[]string{`stage "x": on_result.no must be the id of an earlier stage`}},

		// on_fail, max_loops, timeout: as on a command stage.
		{"on_fail later", agentWF("", ag("x", `, "on_fail": §"a"`), cmdA),
			[]string{`stage "x": on_fail "a" is a later stage; it must name an earlier stage`}},
		{"max_loops 0", agentWF("", ag("x", `, "max_loops": §0`)),
			[]string{`stage "x": max_loops must be an integer from 1 to 20`}},
		{"max_loops 21", agentWF("", ag("x", `, "max_loops": §21`)),
			[]string{`stage "x": max_loops must be an integer from 1 to 20`}},
		{"timeout", agentWF("", ag("x", `, "timeout": §"soon"`)),
			[]string{`stage "x": timeout: "soon" is not a duration ` + durHint}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { wantProblems(t, "wf.json", tc.doc, tc.msgs) })
	}
}

// What only YAML can say: budgets and booleans written as plain or quoted
// scalars.
func TestAgentValidationYAML(t *testing.T) {
	const head = "version: 1\nagents:\n  b: {runner: claude}\n"
	stage := func(more string) string {
		return head + "stages:\n  - id: x\n    type: agent\n    agent: b\n    access: read\n    prompt: builtin:spec\n" + more
	}
	for _, tc := range []struct {
		name, doc string
		msgs      []string
	}{
		{"budget 1e2", stage("    budget_usd: §1e2\n"), []string{`stage "x": ` + wantBudgetRule}},
		{"budget quoted 0.001", stage("    budget_usd: §\"0.001\"\n"), []string{`stage "x": ` + wantBudgetRule}},
		{"budget with a sign", stage("    budget_usd: §+5\n"), []string{`stage "x": ` + wantBudgetRule}},
		{"budget 0", stage("    budget_usd: §0\n"), []string{`stage "x": ` + wantBudgetRule}},
		{"network yes", stage("    network: §yes\n"), []string{`stage "x": network must be "on" or "off" (got "yes")`}},
		{"allow_full_access yes", head + "allow_full_access: §yes\nstages:\n  - {id: a, type: command}\n",
			[]string{`allow_full_access must be true or false`}},
		{"defaults.budget_usd", head + "defaults: {budget_usd: §10001}\nstages:\n  - {id: a, type: command}\n",
			[]string{`defaults.` + wantBudgetRule}},
		{"agents not a mapping", "version: 1\nagents: §[]\nstages:\n  - {id: a, type: command}\n",
			[]string{`agents must be a mapping`}},
		{"prompt with a backslash", strings.Replace(stage(""), "prompt: builtin:spec", `prompt: §a\b.md`, 1),
			[]string{`stage "x": prompt "a\\b.md" must separate its parts with /, not \`}},
		{"prompt with a quoted backslash", strings.Replace(stage(""), "prompt: builtin:spec", `prompt: §"p\\b.md"`, 1),
			[]string{`stage "x": prompt "p\\b.md" must separate its parts with /, not \`}},
		{"bad access", strings.Replace(stage(""), "access: read", "access: §admin", 1),
			[]string{`stage "x": access must be "read", "write" or "full" (got "admin")`}},
		{"access as a boolean-looking word", strings.Replace(stage(""), "access: read", "access: §true", 1),
			[]string{`stage "x": access must be "read", "write" or "full" (got "true")`}},
		{"result value pattern", stage("    result:\n      verdict: [ok, §Approve, §changes-requested]\n"),
			[]string{`stage "x": result value "Approve" ` + wantResultRule, `stage "x": result value "changes-requested" ` + wantResultRule}},
		{"result not a mapping", stage("    result: §[ok]\n"),
			[]string{`stage "x": result must be a mapping of one field to its values`}},
	} {
		t.Run(tc.name, func(t *testing.T) { wantProblems(t, "wf.yaml", tc.doc, tc.msgs) })
	}
}

func TestValidAgentWorkflowsParse(t *testing.T) {
	for name, doc := range map[string]string{
		"full access when allowed": agentWF(`  "allow_full_access": true,`+"\n",
			`{"id": "x", "type": "agent", "agent": "builder", "access": "full", "prompt": "builtin:implement"}`),
		"agents nobody uses":   agentWF("", cmdA),
		"no agents at all":     top(`"agents": {}`),
		"an agent set to null": top(`"agents": {"b": null}`),
		"an empty result":      agentWF("", ag("x", `, "result": {}`)),
		"null is not given": agentWF("", cmdA, ag("x", `, "result": {"verdict": ["ok"], "mood": null}, "on_result": {"ok": "a", "no": null}`),
			ag("y", `, "result": {"verdict": null}`)),
		"empty lists":         agentWF(`  "shell": {"allow": []},`+"\n", ag("x", `, "produces": [], "needs": []`)),
		"shell.allow":         agentWF(`  "shell": {"allow": ["go test ./...", "make *"]},`+"\n", cmdA),
		"budgets at the ends": agentWF(`  "defaults": {"budget_usd": 0.01},`+"\n", ag("x", `, "budget_usd": 10000`)),
		"show an earlier artifact, a command and the diff": agentWF("", cmdA, ag("x", `, "produces": ["spec", "plan"]`),
			`{"id": "g", "type": "gate", "show": ["plan", "diff", "a", "spec"]}`),
		"an artifact named like an agent or gate stage": agentWF("", `{"id": "g", "type": "gate"}`,
			ag("x", `, "produces": ["x", "g"]`), ag("y", `, "needs": ["x", "g"]`)),
		"on_fail and on_result back": agentWF("", cmdA, `{"id": "g", "type": "gate"}`,
			ag("x", `, "on_fail": "a", "result": {"verdict": ["ok", "redo"]}, "on_result": {"redo": "g"}, "max_loops": 1`)),
		"prompt paths": agentWF("", agp(`"p.md"`), strings.Replace(agp(`"a/b/c.md"`), `"x"`, `"y"`, 1),
			strings.Replace(agp(`"./a/.hidden/c"`), `"x"`, `"z"`, 1)),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse("wf.json", []byte(doc)); err != nil {
				t.Fatalf("Parse: %v", err)
			}
			// What parses survives being written out and read again, nulls
			// included.
			checkParse(t, "wf.json", []byte(doc))
		})
	}
}

// The fake runner, a test stand-in, is a runner like the others, as runner
// or as fallback.
func TestFakeRunnerAccepted(t *testing.T) {
	doc := top(`"agents": {"t": {"runner": "fake", "scripts": "fake"}, "u": {"runner": "claude", "fallback": "fake", "scripts": "fake"}}`)
	wf, err := Parse("w.json", []byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if wf.Agents["t"].Runner != RunnerFake || wf.Agents["u"].Fallback != RunnerFake || RunnerFake != "fake" {
		t.Fatalf("agents = %+v", wf.Agents)
	}
}

// A fake agent names its scripts directory, which ScriptDirs lists; an
// agent whose fallback is fake may name one too.
func TestFakeScripts(t *testing.T) {
	got, err := Parse("wf.yaml", []byte(`version: 1
agents:
  a: {runner: fake, scripts: fake}
  b: {runner: claude, fallback: fake, scripts: tests/scripts}
  c: {runner: fake, scripts: fake}
  d: {runner: codex}
stages:
  - {id: x, type: agent, agent: a, access: read, prompt: builtin:spec}
`))
	if err != nil {
		t.Fatal(err)
	}
	if a := got.Agents["a"]; a.Runner != RunnerFake || a.Scripts != "fake" {
		t.Errorf("agent a = %+v", a)
	}
	if b := got.Agents["b"]; b.Fallback != RunnerFake || b.Scripts != "tests/scripts" {
		t.Errorf("agent b = %+v", b)
	}
	if dirs := got.ScriptDirs(); !reflect.DeepEqual(dirs, []string{"fake", "tests/scripts"}) {
		t.Errorf("ScriptDirs = %q", dirs)
	}
	// The key round-trips through JSON.
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	again, err := Parse("wf.json", b)
	if err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	if !reflect.DeepEqual(again, got) {
		t.Errorf("round trip:\n%+v\n%+v", again, got)
	}
}
