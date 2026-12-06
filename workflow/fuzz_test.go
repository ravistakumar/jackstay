package workflow

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

// FuzzParse checks that Parse never panics, that every failure is an *Error
// with at least one positioned problem, and that every workflow it accepts
// survives being written out and read again.
func FuzzParse(f *testing.F) {
	for _, seed := range []string{
		fullExample,
		designExample,
		builtinPrompts(designExample),
		agentWF(`  "allow_full_access": true, "shell": {"allow": ["make", "make"]},`+"\n",
			`{"id": "x", "type": "agent", "agent": "reviewer", "access": "full", "prompt": "../p", "budget_usd": 0.05, "network": "on", "result": {"v": ["a", "b"]}, "on_result": {"a": "x"}}`),
		// null inside agents, result and on_result is not given.
		`{"version": 1, "agents": {"b": null, "c": {"runner": "claude", "fallback": null}}, "stages": [{"id": "a", "type": "command"}, {"id": "x", "type": "agent", "agent": "c", "access": "read", "prompt": "p", "result": {"v": ["ok"], "w": null}, "on_result": {"ok": "a", "no": null}}]}`,
		``,
		`{}`,
		`[]`,
		`{"version": 1}`,
		`{"version": 1, "stages": []}`,
		`{"version": 1, "stages": [{"id": "a", "type": "command"}]}`,
		`{"version": 1, "stages": [{"id": "a", "type": "command", "on_fial": 1}]}`,
		`{"version": 1, "version": 1}`,
		`{"version": 1, "stages": [{"id": "a", "type": "agent"}]}`,
		`{"version": 1, "stages": [{"id": "g", "type": "gate", "show": ["diff", "x"], "on_reject": "g"}]}`,
		`{"version": 1, "defaults": {"timeout": "1h"}, "stages": [{"id": "a", "type": "command", "timeout": "-1s"}]}`,
		`{"version": 1, "workspace": {"root": "sibling", "setup": []}, "env": {"pass": ["A"], "secret": ["B"]}, "stages": [{"id": "a", "type": "command", "run": []}]}`,
		"{\"version\": 1,\n\t\"stages\": [{\"id\": \"é\", \"type\": 5}]}",
		`{"version": 1.5e3, "stages": [null, 1, "x", [], {}]}`,
		`{"a":`, `{"a" 1}`, `{"a":1,}`, "\xef\xbb\xbf{}", "\x00", `"\ud800"`, `[[[[[[[[[[[[`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) { checkParse(t, "fuzz.json", data) })
}

// FuzzParseYAML is FuzzParse for YAML workflow files.
func FuzzParseYAML(f *testing.F) {
	for _, seed := range []string{
		fullExampleYAML,
		designExampleYAML,
		builtinPrompts(designExampleYAML),
		"version: 1\nagents:\n  b: {runner: codex, fallback: claude}\ndefaults: {agent: b, budget_usd: 0.5}\nstages:\n  - {id: x, type: agent, access: write, prompt: a/b.md, produces: [p], network: on}\n  - {id: g, type: gate, show: [p, diff]}\n",
		``,
		"version: 1\n",
		"version: 1\nstages: []\n",
		"version: 1\nstages:\n  - {id: a, type: command}\n",
		"version: \"1\"\nstages:\n  - id: a\n    type: command\n    max_loops: '3'\n    idempotent: no\n",
		"version: 1\nstages:\n  - id: a\n    type: command\n    on_fial: a\n",
		"version: 1\nversion: 1\n",
		"- a\n- b\n",
		"version: 1\nstages:\n  - id: a\n    type: command\n    run:\n      - |\n        make\n        make test\n",
		"version: 1\ndefaults: {timeout: -1s}\nstages: [x, [y]]\n",
		"version: &a 1\n", "---\nversion: 1\n", "version:\n\t1\n", "\xef\xbb\xbfversion: 1\n", "\xff",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) { checkParse(t, "fuzz.yaml", data) })
}

// checkParse checks Parse(name, data) for the fuzz targets: no panic, an
// *Error with positioned problems on failure, and a workflow that survives
// being written out as JSON and read again on success.
func checkParse(t *testing.T, name string, data []byte) {
	t.Helper()
	wf, err := Parse(name, data)
	if err != nil {
		if wf != nil {
			t.Fatalf("Parse returned a workflow and an error: %v", err)
		}
		var perr *Error
		if !errors.As(err, &perr) || len(perr.Problems) == 0 {
			t.Fatalf("error is not an *Error with problems: %T %v", err, err)
		}
		for _, p := range perr.Problems {
			if p.File != name || p.Line < 1 || p.Col < 1 || p.Msg == "" {
				t.Fatalf("bad problem %+v", p)
			}
		}
		_ = err.Error()
		return
	}
	out, err := json.Marshal(wf)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var viaJSON Workflow
	if err := json.Unmarshal(out, &viaJSON); err != nil {
		t.Fatalf("Unmarshal(%s): %v", out, err)
	}
	if !reflect.DeepEqual(&viaJSON, wf) {
		t.Fatalf("json round trip of %s changed the workflow:\n%+v\n%+v", out, &viaJSON, wf)
	}
	again, err := Parse("again.json", out)
	if err != nil {
		t.Fatalf("Parse(Marshal(w)) = %v\n%s", err, out)
	}
	if !reflect.DeepEqual(again, wf) {
		t.Fatalf("Parse(Marshal(w)) changed the workflow:\n%+v\n%+v", again, wf)
	}
}
