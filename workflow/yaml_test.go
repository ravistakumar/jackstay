package workflow

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// fullExampleYAML is fullExample written as YAML.
const fullExampleYAML = `# The example from the design, with every key present.
version: 1
defaults:
  timeout: 45m
workspace:
  root: data
  setup: []
env:
  pass: [GOFLAGS]
  secret:
    - NPM_TOKEN
stages:
  - id: build
    type: command
    run:
      - go build ./...
      - "go test ./..."
    max_loops: 3
    idempotent: true
    timeout: 10m
  - id: approve
    type: gate
    show: [diff, build]
    on_reject: build
    expires: 24h
  - id: ship
    type: command
    idempotent: false
    run: []
`

// Each JSON workflow and the same workflow in YAML parse to equal values.
func TestYAMLParsesLikeJSON(t *testing.T) {
	for _, tc := range []struct{ name, json, yaml string }{
		{"full example", fullExample, fullExampleYAML},
		{"defaults applied", `{
  "version": 1,
  "stages": [
    {"id": "build", "type": "command", "run": ["make"]},
    {"id": "quick", "type": "command", "timeout": "5m", "max_loops": 20, "idempotent": false},
    {"id": "approve", "type": "gate"}
  ]
}`, `version: 1
stages:
- id: build
  type: command
  run: [make]
- id: quick
  type: command
  timeout: 5m
  max_loops: 20
  idempotent: false
- id: approve
  type: gate
`},
		{"workflow default timeout", `{
  "version": 1,
  "defaults": {"timeout": "2h"},
  "workspace": {"root": "data"},
  "stages": [
    {"id": "a", "type": "command"},
    {"id": "b", "type": "command", "timeout": "1m"}
  ]
}`, `version: "1"
defaults: {timeout: 2h}
workspace:
  root: 'data'
stages:
  - {id: a, type: command}
  - id: b
    type: command
    timeout: "1m"
`},
		{"on_fail and quoted numbers", `{"version": 1, "stages": [
  {"id": "a", "type": "command", "max_loops": 1},
  {"id": "b", "type": "command", "on_fail": "a", "max_loops": 3, "idempotent": true},
  {"id": "g", "type": "gate", "show": ["diff", "a"], "on_reject": "a"}
]}`, `version: 1
stages:
  - id: a
    type: command
    max_loops: "1"
  - id: b
    type: command
    on_fail: a
    max_loops: '3'
    idempotent: "true"
  - id: g
    type: gate
    show:
      - diff
      - a
    on_reject: a
`},
		{"env and empty lists", `{"version": 1,
  "env": {"pass": ["GOFLAGS", "_X1"], "secret": []},
  "stages": [{"id": "a", "type": "command", "run": []}, {"id": "g", "type": "gate", "show": []}]}`,
			`version: 1
env:
  pass: [GOFLAGS, _X1]
  secret: []
stages:
  - id: a
    type: command
    run: []
  - id: g
    type: gate
    show: []
`},
		{"strings with escapes and blocks", `{"version": 1, "stages": [{"id": "a", "type": "command",
  "run": ["echo \"hi\"\n", "é 😀", "set -e\nmake\nmake test\n", "no", "1.10", "~"]}]}`,
			`version: 1
stages:
  - id: a
    type: command
    run:
      - "echo \"hi\"\n"
      - é 😀
      - |
        set -e
        make
        make test
      - no
      - 1.10
      - ~
`},
		// The cases of TestValidWorkflowsParse that YAML can say (it has no
		// null).
		{"on_fail may name an earlier gate",
			two(gate, `{"id": "b", "type": "command", "on_fail": "g"}`),
			"version: 1\nstages:\n  - {id: g, type: gate}\n  - {id: b, type: command, on_fail: g}\n"},
		{"on_reject may name an earlier gate",
			two(gate, `{"id": "h", "type": "gate", "on_reject": "g"}`),
			"version: 1\nstages:\n  - {id: g, type: gate}\n  - {id: h, type: gate, on_reject: g}\n"},
		{"show diff and an earlier command, repeated",
			two(cmdA, `{"id": "g", "type": "gate", "show": ["diff", "a", "a"]}`),
			"version: 1\nstages:\n  - {id: a, type: command}\n  - id: g\n    type: gate\n    show: [diff, a, a]\n"},
		{"max_loops at both limits",
			two(`{"id": "a", "type": "command", "max_loops": 1}`, `{"id": "b", "type": "command", "max_loops": 20}`),
			"version: 1\nstages:\n  - {id: a, type: command, max_loops: 1}\n  - {id: b, type: command, max_loops: 20}\n"},
		{"a 32 character id",
			one(`{"id": "` + strings.Repeat("a", 32) + `", "type": "command"}`),
			"version: 1\nstages:\n  - id: " + strings.Repeat("a", 32) + "\n    type: command\n"},
		{"hyphens and digits in an id",
			one(`{"id": "a-1-b", "type": "command"}`),
			"version: 1\nstages:\n  - id: a-1-b\n    type: command\n"},
		{"leading and trailing whitespace",
			" \n\t" + one(cmdA) + "\n\n",
			" \n\t\n# a comment\n\nversion: 1\nstages:\n  - {id: a, type: command}\n\n  \n\t\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, err := Parse("wf.json", []byte(tc.json))
			if err != nil {
				t.Fatalf("JSON: %v", err)
			}
			for _, name := range []string{"wf.yaml", "wf.yml"} {
				got, err := Parse(name, []byte(tc.yaml))
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s =\n%+v\nwant\n%+v", name, got, want)
				}
			}
		})
	}
}

func TestYAMLProblems(t *testing.T) {
	for _, tc := range []struct {
		name string
		doc  string // § marks each expected problem, in file order
		msgs []string
	}{
		{"unknown key with a suggestion", "version: 1\n§stagse: []\nstages:\n  - {id: a, type: command}\n",
			[]string{`unknown key "stagse"; did you mean "stages"?`}},
		{"unknown stage key with a suggestion", "version: 1\nstages:\n  - id: a\n    type: command\n    §on_fial: a\n",
			[]string{`stage "a": unknown key "on_fial"; did you mean "on_fail"?`}},
		{"idempotent: no", "version: 1\nstages:\n  - id: a\n    type: command\n    idempotent: §no\n",
			[]string{`stage "a": idempotent must be true or false`}},
		{"idempotent: True", "version: 1\nstages:\n  - id: a\n    type: command\n    idempotent: §True\n",
			[]string{`stage "a": idempotent must be true or false`}},
		{"max_loops not an integer", "version: 1\nstages:\n  - id: a\n    type: command\n    max_loops: §3.0\n",
			[]string{`stage "a": max_loops must be an integer from 1 to 20`}},
		{"max_loops with a plus", "version: 1\nstages:\n  - id: a\n    type: command\n    max_loops: §+3\n",
			[]string{`stage "a": max_loops must be an integer from 1 to 20`}},
		{"max_loops too big", "version: 1\nstages:\n  - id: a\n    type: command\n    max_loops: §\"21\"\n",
			[]string{`stage "a": max_loops must be an integer from 1 to 20`}},
		{"version 2", "version: §2\nstages:\n  - {id: a, type: command}\n",
			[]string{`version must be 1`}},
		{"null is a string", "version: 1\nstages:\n  - id: a\n    type: command\n    on_fail: §null\n",
			[]string{`stage "a": on_fail "null" is not an earlier stage`}},
		{"a list is not a workflow", "§- a\n",
			[]string{`a workflow must be a mapping of keys to values`}},
		{"stages is a string", "version: 1\nstages: §none\n",
			[]string{`stages must be a list`}},
		{"timeout as a block", "version: 1\ndefaults:\n  timeout: §|\n    5m\nstages: [§a]\n",
			[]string{`defaults.timeout: "5m\n" is not a duration ` + durHint, `stage #1 must be a mapping`}},
		{"defaults is not a mapping", "version: 1\ndefaults: §[]\nstages:\n  - {id: a, type: command}\n",
			[]string{`defaults must be a mapping`}},
		{"env is not a mapping", "version: 1\nenv: §GOFLAGS\nstages:\n  - {id: a, type: command}\n",
			[]string{`env must be a mapping`}},
		{"syntax error", "version: 1\nstages:\n  - id: a\n    type: §&x command\n",
			[]string{`invalid YAML: anchors (&) are not supported`}},
		{"duplicate key", "version: 1\nstages: []\n§version: 1\n",
			[]string{`invalid YAML: duplicate key "version" (first at line 1)`}},
		{"tab indentation", "version: 1\nstages:\n§\t- a\n",
			[]string{`invalid YAML: tabs are not allowed for indentation; use spaces`}},
		{"empty file", "§",
			[]string{`invalid YAML: empty document: there is nothing but comments and blank lines`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, marks := stripMarkers(tc.doc)
			_, err := Parse("wf.yaml", []byte(doc))
			var perr *Error
			if !errors.As(err, &perr) {
				t.Fatalf("Parse error = %T %v, want *Error", err, err)
			}
			var want []string
			for i, m := range tc.msgs {
				want = append(want, "wf.yaml:"+marks[i]+": "+m)
			}
			if got := strings.Split(err.Error(), "\n"); !reflect.DeepEqual(got, want) {
				t.Errorf("problems:\n got  %q\n want %q", got, want)
			}
		})
	}
}

// YAML has no types, so a quoted number is still a number; JSON keeps its
// types, so a JSON string is not.
func TestQuotedNumbersOnlyInYAML(t *testing.T) {
	y := "version: 1\nstages:\n  - id: a\n    type: command\n    max_loops: \"3\"\n"
	if wf, err := Parse("wf.yaml", []byte(y)); err != nil || wf.Stages[0].MaxLoops != 3 {
		t.Errorf("YAML max_loops \"3\": %+v, %v", wf, err)
	}
	j := `{"version": 1, "stages": [{"id": "a", "type": "command", "max_loops": "3", "idempotent": "false"}]}`
	_, err := Parse("wf.json", []byte(j))
	for _, want := range []string{"max_loops must be an integer", "idempotent must be true or false"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("JSON string where a number or boolean belongs: %v, want %q", err, want)
		}
	}
	if _, err := Parse("wf.json", []byte(`{"version": "1", "stages": [{"id": "a", "type": "command"}]}`)); err == nil {
		t.Errorf("JSON version \"1\" accepted")
	}
}

// The extension chooses the reader; anything that is not .yaml or .yml is
// JSON.
func TestParseChoosesByExtension(t *testing.T) {
	y := []byte("version: 1\nstages:\n  - {id: a, type: command}\n")
	for _, name := range []string{"wf.yaml", "wf.yml", "dir.json/WF.YAML"} {
		if _, err := Parse(name, y); err != nil {
			t.Errorf("Parse(%s): %v", name, err)
		}
	}
	for _, name := range []string{"wf.json", "workflow", "wf.yaml.txt"} {
		if _, err := Parse(name, y); err == nil || !strings.Contains(err.Error(), "invalid JSON") {
			t.Errorf("Parse(%s) = %v, want a JSON error", name, err)
		}
	}
	if !IsYAML("a/b.yml") || !IsYAML("x.YAML") || IsYAML("x.json") || IsYAML("yaml") {
		t.Errorf("IsYAML is wrong")
	}
}
