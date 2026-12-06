package workflow

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

// fullExample is the example from the design, with every key present.
const fullExample = `{
  "version": 1,
  "defaults": {"timeout": "45m"},
  "workspace": {"root": "data", "setup": []},
  "env": {"pass": ["GOFLAGS"], "secret": ["NPM_TOKEN"]},
  "stages": [
    {"id": "build", "type": "command", "run": ["go build ./...", "go test ./..."],
     "on_fail": null, "max_loops": 3, "idempotent": true, "timeout": "10m"},
    {"id": "approve", "type": "gate", "show": ["diff", "build"], "on_reject": "build", "expires": "24h"},
    {"id": "ship", "type": "command", "idempotent": false, "run": []}
  ]
}`

func fullExampleWant() *Workflow {
	return &Workflow{
		Version:   1,
		Defaults:  Defaults{Timeout: Duration(45 * time.Minute)},
		Workspace: Workspace{Root: "data", Setup: []string{}},
		Env:       Env{Pass: []string{"GOFLAGS"}, Secret: []string{"NPM_TOKEN"}},
		Stages: []Stage{
			{ID: "build", Type: "command", Run: []string{"go build ./...", "go test ./..."},
				MaxLoops: 3, Idempotent: true, Timeout: Duration(10 * time.Minute)},
			{ID: "approve", Type: "gate", Show: []string{"diff", "build"}, OnReject: "build",
				Expires: Duration(24 * time.Hour)},
			{ID: "ship", Type: "command", Run: []string{}, MaxLoops: 3, Idempotent: false,
				Timeout: Duration(45 * time.Minute)},
		},
	}
}

func TestParseFullExample(t *testing.T) {
	got, err := Parse("workflow.json", []byte(fullExample))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if want := fullExampleWant(); !reflect.DeepEqual(got, want) {
		t.Errorf("Parse =\n%+v\nwant\n%+v", got, want)
	}
}

func TestParseAppliesDefaults(t *testing.T) {
	got, err := Parse("workflow.json", []byte(`{
  "version": 1,
  "stages": [
    {"id": "build", "type": "command", "run": ["make"]},
    {"id": "quick", "type": "command", "timeout": "5m", "max_loops": 20, "idempotent": false},
    {"id": "approve", "type": "gate"}
  ]
}`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	want := &Workflow{
		Version:   1,
		Defaults:  Defaults{Timeout: Duration(45 * time.Minute)},
		Workspace: Workspace{Root: "data"},
		Stages: []Stage{
			{ID: "build", Type: "command", Run: []string{"make"}, MaxLoops: 3, Idempotent: true,
				Timeout: Duration(45 * time.Minute)},
			{ID: "quick", Type: "command", MaxLoops: 20, Idempotent: false,
				Timeout: Duration(5 * time.Minute)},
			{ID: "approve", Type: "gate"},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Parse =\n%+v\nwant\n%+v", got, want)
	}
}

func TestStageTimeoutFollowsTheWorkflowDefault(t *testing.T) {
	got, err := Parse("workflow.json", []byte(`{
  "version": 1,
  "defaults": {"timeout": "2h"},
  "workspace": {"root": "data"},
  "stages": [
    {"id": "a", "type": "command"},
    {"id": "b", "type": "command", "timeout": "1m"}
  ]
}`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got.Defaults.Timeout != Duration(2*time.Hour) {
		t.Errorf("Defaults.Timeout = %v, want 2h", got.Defaults.Timeout)
	}
	if got.Workspace.Root != "data" {
		t.Errorf("Workspace.Root = %q, want data", got.Workspace.Root)
	}
	if got.Stages[0].Timeout != Duration(2*time.Hour) {
		t.Errorf("stage a Timeout = %v, want the 2h default", got.Stages[0].Timeout)
	}
	if got.Stages[1].Timeout != Duration(time.Minute) {
		t.Errorf("stage b Timeout = %v, want its own 1m", got.Stages[1].Timeout)
	}
}

func TestNullMeansTheKeyIsAbsent(t *testing.T) {
	got, err := Parse("workflow.json", []byte(`{
  "version": 1,
  "defaults": null,
  "workspace": null,
  "env": null,
  "stages": [
    {"id": "a", "type": "command", "run": null, "on_fail": null, "max_loops": null,
     "idempotent": null, "timeout": null},
    {"id": "g", "type": "gate", "show": null, "on_reject": null, "expires": null}
  ]
}`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	want := &Workflow{
		Version:   1,
		Defaults:  Defaults{Timeout: Duration(45 * time.Minute)},
		Workspace: Workspace{Root: "data"},
		Stages: []Stage{
			{ID: "a", Type: "command", MaxLoops: 3, Idempotent: true, Timeout: Duration(45 * time.Minute)},
			{ID: "g", Type: "gate"},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Parse =\n%+v\nwant\n%+v", got, want)
	}
}

func TestJSONRoundTrip(t *testing.T) {
	parsed, err := Parse("workflow.json", []byte(fullExample))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	agents, err := Parse("workflow.yaml", []byte(designExampleYAML))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	for name, w := range map[string]*Workflow{
		"parsed example":        parsed,
		"parsed agent workflow": agents,
		"agent keys, empty and not": {
			Version:         1,
			Defaults:        Defaults{Agent: "a", BudgetUSD: 1},
			Agents:          map[string]Agent{},
			Shell:           Shell{Allow: []string{}},
			AllowFullAccess: true,
			Stages: []Stage{
				{ID: "x", Type: TypeAgent, Agent: "a", Access: AccessFull, Prompt: "p/x.md", Produces: []string{},
					Needs: nil, Session: SessionFresh, Network: NetworkOn, BudgetUSD: MaxUSD,
					Result: map[string][]string{"v": {}}, OnResult: map[string]string{}, MaxLoops: 1, Timeout: 1},
				{ID: "y", Type: TypeAgent, Produces: []string{"a", "b"}, Needs: []string{"a"}, BudgetUSD: 1230,
					OnResult: map[string]string{"ok": "x"}},
			},
		},
		"empty slices stay empty, absent ones stay nil": {
			Version:   1,
			Defaults:  Defaults{Timeout: Duration(time.Hour)},
			Workspace: Workspace{Root: "sibling", Setup: []string{}},
			Env:       Env{Pass: []string{}, Secret: nil},
			Stages: []Stage{
				{ID: "a", Type: "command", Run: []string{}, MaxLoops: 1, Idempotent: true, Timeout: 1},
				{ID: "b", Type: "command", Run: nil, MaxLoops: 20, Timeout: Duration(time.Nanosecond)},
				{ID: "g", Type: "gate", Show: []string{}, Expires: Duration(1500 * time.Millisecond)},
				{ID: "h", Type: "gate", Show: []string{"diff"}, OnReject: "a"},
			},
		},
		"zero workflow": {},
	} {
		t.Run(name, func(t *testing.T) {
			b, err := json.Marshal(w)
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			var got Workflow
			if err := json.Unmarshal(b, &got); err != nil {
				t.Fatalf("Unmarshal(%s): %v", b, err)
			}
			if !reflect.DeepEqual(&got, w) {
				t.Errorf("round trip through %s =\n%+v\nwant\n%+v", b, &got, w)
			}
		})
	}
}

// What Marshal writes for a parsed workflow is itself a valid workflow file
// that parses back to the same value.
func TestMarshalledWorkflowParsesBack(t *testing.T) {
	for name, doc := range map[string]string{
		"workflow.json":       fullExample,
		"agents.yaml":         designExampleYAML,
		"builtin-agents.json": builtinPrompts(designExample),
		"full-access.json": agentWF(`  "allow_full_access": true, "shell": {"allow": ["make"]},`+"\n",
			`{"id": "x", "type": "agent", "agent": "reviewer", "access": "full", "prompt": "builtin:review", "budget_usd": 0.05, "network": "on"}`),
	} {
		want, err := Parse(name, []byte(doc))
		if err != nil {
			t.Fatalf("Parse(%s): %v", name, err)
		}
		b, err := json.Marshal(want)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		got, err := Parse("again.json", b)
		if err != nil {
			t.Fatalf("Parse(%s): %v", b, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: Parse(Marshal(w)) =\n%+v\nwant\n%+v", name, got, want)
		}
	}
}

func TestMarshalKeepsTheKeysThatApplyToTheStageType(t *testing.T) {
	w, err := Parse("workflow.json", []byte(fullExample))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	a, err := Parse("workflow.yaml", []byte(designExampleYAML))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	// Stages 3 to 5 are the design example's verify, review and
	// approve-ship.
	w.Stages = append(w.Stages, a.Stages[3:6]...)
	b, err := json.Marshal(w)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var out struct {
		Stages []map[string]any `json:"stages"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	keys := func(m map[string]any) []string {
		var ks []string
		for k := range m {
			ks = append(ks, k)
		}
		return ks
	}
	for _, tc := range []struct {
		stage int
		has   []string
		not   []string
	}{
		// ship is not idempotent and says so; it has no on_fail.
		{2, []string{"id", "type", "run", "max_loops", "idempotent", "timeout"}, []string{"on_fail", "show", "on_reject", "expires"}},
		{1, []string{"id", "type", "show", "on_reject", "expires"}, []string{"run", "on_fail", "max_loops", "idempotent", "timeout"}},
		{3, []string{"run", "on_fail", "idempotent"}, agentOnlyKeys},
		{4, []string{"id", "type", "agent", "access", "prompt", "produces", "needs", "session", "network", "budget_usd",
			"result", "on_result", "max_loops", "timeout"}, []string{"run", "idempotent", "show", "on_reject", "expires", "on_fail"}},
		{5, []string{"show", "on_reject"}, append([]string{"run", "on_fail", "max_loops", "idempotent", "timeout"}, agentOnlyKeys...)},
	} {
		st := out.Stages[tc.stage]
		for _, k := range tc.has {
			if _, ok := st[k]; !ok {
				t.Errorf("stage %d: key %q missing from %v", tc.stage, k, keys(st))
			}
		}
		for _, k := range tc.not {
			if _, ok := st[k]; ok {
				t.Errorf("stage %d: key %q should be absent, have %v", tc.stage, k, keys(st))
			}
		}
	}
	if v := out.Stages[2]["idempotent"]; v != false {
		t.Errorf("ship idempotent = %v, want false", v)
	}
	if v := out.Stages[0]["idempotent"]; v != true {
		t.Errorf("build idempotent = %v, want true", v)
	}
}

// agentOnlyKeys are the keys only an agent stage has.
var agentOnlyKeys = []string{"agent", "access", "prompt", "produces", "needs", "session", "network", "budget_usd", "result", "on_result"}

func TestStageLookup(t *testing.T) {
	w := fullExampleWant()
	for _, tc := range []struct {
		id  string
		idx int
		ok  bool
	}{
		{"build", 0, true},
		{"approve", 1, true},
		{"ship", 2, true},
		{"nope", 0, false},
		{"", 0, false},
	} {
		st, idx, ok := w.Stage(tc.id)
		if ok != tc.ok {
			t.Errorf("Stage(%q) ok = %v, want %v", tc.id, ok, tc.ok)
			continue
		}
		if !ok {
			if idx != -1 || !reflect.DeepEqual(st, Stage{}) {
				t.Errorf("Stage(%q) = %+v, %d for a miss, want the zero Stage and -1", tc.id, st, idx)
			}
			continue
		}
		if idx != tc.idx || st.ID != tc.id {
			t.Errorf("Stage(%q) = %q at %d, want index %d", tc.id, st.ID, idx, tc.idx)
		}
	}
	// The stage is returned by value.
	st, _, _ := w.Stage("build")
	st.ID = "changed"
	if w.Stages[0].ID != "build" {
		t.Errorf("changing the returned stage changed the workflow")
	}
}
