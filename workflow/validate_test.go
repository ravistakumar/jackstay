package workflow

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

const (
	wantIDRule = `id must match ^[a-z][a-z0-9-]{0,31}$ (lowercase letters, digits and hyphens; start with a letter; at most 32 characters)`
	durHint    = `(use Go syntax such as "45m" or "1h30m")`
)

// stripMarkers removes every § from doc and returns the line:col of the
// character that followed each one, in order. A § marks where a test expects
// a problem to be reported, so the expected positions are read off the input
// rather than counted by hand.
func stripMarkers(doc string) (string, []string) {
	var (
		out       strings.Builder
		marks     []string
		line, col = 1, 1
	)
	for _, r := range doc {
		switch r {
		case '§':
			marks = append(marks, fmt.Sprintf("%d:%d", line, col))
			continue
		case '\n':
			line++
			col = 1
		default:
			col++
		}
		out.WriteRune(r)
	}
	return out.String(), marks
}

// one is a workflow with a single stage, which starts on line 4, column 5.
func one(stage string) string {
	return "{\n  \"version\": 1,\n  \"stages\": [\n    " + stage + "\n  ]\n}"
}

// two is a workflow with two stages on lines 4 and 5.
func two(a, b string) string {
	return "{\n  \"version\": 1,\n  \"stages\": [\n    " + a + ",\n    " + b + "\n  ]\n}"
}

// top is a valid workflow with extra added at the top level, on line 3.
func top(extra string) string {
	return "{\n  \"version\": 1,\n  " + extra + ",\n  \"stages\": [{\"id\": \"a\", \"type\": \"command\"}]\n}"
}

const (
	cmdA = `{"id": "a", "type": "command"}`
	gate = `{"id": "g", "type": "gate"}`
)

func TestValidation(t *testing.T) {
	long := strings.Repeat("a", 33)
	cases := []struct {
		name string
		doc  string   // § marks each expected problem, in file order
		msgs []string // the message for each §
	}{
		// Syntax.
		{"trailing comma", `{"version": 1,§}`,
			[]string{`invalid JSON: invalid character '}' looking for beginning of object key string`}},
		{"unexpected end", `{"version": 1§`,
			[]string{`invalid JSON: unexpected end of JSON input`}},
		{"empty file", `§`,
			[]string{`invalid JSON: unexpected end of JSON input`}},
		{"only whitespace", "  \n §",
			[]string{`invalid JSON: unexpected end of JSON input`}},
		{"text after the document", `{"version": 1} §x`,
			[]string{`invalid JSON: invalid character 'x' after top-level value`}},
		{"missing comma on a later line", "{\n  \"version\": 1\n  §\"stages\": []\n}",
			[]string{`invalid JSON: invalid character '"' after object key:value pair`}},
		{"a list is not a workflow", `§[]`,
			[]string{`a workflow must be a JSON object`}},
		{"a string is not a workflow", `§"version"`,
			[]string{`a workflow must be a JSON object`}},

		// Top level.
		{"missing version", "§{\n  \"stages\": [" + cmdA + "]\n}",
			[]string{`missing "version" (it must be 1)`}},
		{"null version", "§{\n  \"version\": null,\n  \"stages\": [" + cmdA + "]\n}",
			[]string{`missing "version" (it must be 1)`}},
		{"version 2", "{\n  \"version\": §2,\n  \"stages\": [" + cmdA + "]\n}",
			[]string{`version must be 1`}},
		{"version 0", "{\n  \"version\": §0,\n  \"stages\": [" + cmdA + "]\n}",
			[]string{`version must be 1`}},
		{"version as a string", "{\n  \"version\": §\"1\",\n  \"stages\": [" + cmdA + "]\n}",
			[]string{`version must be 1`}},
		{"version as 1.0", "{\n  \"version\": §1.0,\n  \"stages\": [" + cmdA + "]\n}",
			[]string{`version must be 1`}},
		{"version as a list", "{\n  \"version\": §[1],\n  \"stages\": [" + cmdA + "]\n}",
			[]string{`version must be 1`}},
		{"no stages key", "§{\"version\": 1}",
			[]string{`at least one stage is required`}},
		{"empty stages", "{\"version\": 1, \"stages\": §[]}",
			[]string{`at least one stage is required`}},
		{"stages is not a list", "{\"version\": 1, \"stages\": §{}}",
			[]string{`stages must be a list`}},
		{"stage is not an object", "{\n  \"version\": 1,\n  \"stages\": [\n    §1\n  ]\n}",
			[]string{`stage #1 must be an object`}},
		{"second stage is not an object", two(cmdA, "§\"b\""),
			[]string{`stage #2 must be an object`}},
		{"unknown top-level key with a suggestion", top(`§"stagse": []`),
			[]string{`unknown key "stagse"; did you mean "stages"?`}},
		{"unknown top-level key without one", top(`§"frobnicate": 1`),
			[]string{`unknown key "frobnicate"`}},

		// defaults, workspace, env.
		{"defaults is not an object", top(`"defaults": §[]`),
			[]string{`defaults must be an object`}},
		{"unknown defaults key", top(`"defaults": {§"timout": "5m"}`),
			[]string{`defaults: unknown key "timout"; did you mean "timeout"?`}},
		{"defaults timeout not a duration", top(`"defaults": {"timeout": §"soon"}`),
			[]string{`defaults.timeout: "soon" is not a duration ` + durHint}},
		{"defaults timeout zero", top(`"defaults": {"timeout": §"0s"}`),
			[]string{`defaults.timeout: "0s" must be greater than zero`}},
		{"defaults timeout negative", top(`"defaults": {"timeout": §"-5m"}`),
			[]string{`defaults.timeout: "-5m" must be greater than zero`}},
		{"defaults timeout a number", top(`"defaults": {"timeout": §45}`),
			[]string{`defaults.timeout must be a duration string such as "45m"`}},
		{"workspace is not an object", top(`"workspace": §"data"`),
			[]string{`workspace must be an object`}},
		{"unknown workspace key", top(`"workspace": {§"rot": "data"}`),
			[]string{`workspace: unknown key "rot"; did you mean "root"?`}},
		{"workspace root not allowed", top(`"workspace": {"root": §"elsewhere"}`),
			[]string{`workspace.root must be "data" or "sibling" (got "elsewhere")`}},
		{"workspace root not a string", top(`"workspace": {"root": §1}`),
			[]string{`workspace.root must be "data" or "sibling"`}},
		{"workspace setup not a list", top(`"workspace": {"setup": §"make deps"}`),
			[]string{`workspace.setup must be a list of strings`}},
		{"workspace setup item not a string", top(`"workspace": {"setup": ["make deps", §1]}`),
			[]string{`workspace.setup[1] must be a string`}},
		{"workspace root sibling not yet", top(`"workspace": {"root": §"sibling"}`),
			[]string{`workspace.root "sibling" is not supported until M2: worktrees live under the data dir ("data")`}},
		{"workspace setup not yet", top(`"workspace": {"setup": §["make deps"]}`),
			[]string{`workspace.setup is not supported until M2: run setup commands in a command stage`}},
		{"env is not an object", top(`"env": §[]`),
			[]string{`env must be an object`}},
		{"unknown env key", top(`"env": {§"pas": []}`),
			[]string{`env: unknown key "pas"; did you mean "pass"?`}},
		{"env pass not a list", top(`"env": {"pass": §"GOFLAGS"}`),
			[]string{`env.pass must be a list of strings`}},
		{"env pass bad name", top(`"env": {"pass": ["GOFLAGS", §"BAD NAME"]}`),
			[]string{`env.pass[1]: "BAD NAME" is not an environment variable name`}},
		{"env secret bad name", top(`"env": {"secret": [§"1TOKEN"]}`),
			[]string{`env.secret[0]: "1TOKEN" is not an environment variable name`}},
		{"env secret with an equals sign", top(`"env": {"secret": [§"A=B"]}`),
			[]string{`env.secret[0]: "A=B" is not an environment variable name`}},

		// Stage ids and types.
		{"missing id", one(`§{"type": "command"}`),
			[]string{`stage #1: missing "id"`}},
		{"id not a string", one(`{"id": §5, "type": "command"}`),
			[]string{`stage #1: id must be a string`}},
		{"id with capitals", one(`{"id": §"Build", "type": "command"}`),
			[]string{`stage "Build": ` + wantIDRule}},
		{"id starting with a digit", one(`{"id": §"1st", "type": "command"}`),
			[]string{`stage "1st": ` + wantIDRule}},
		{"id with an underscore", one(`{"id": §"run_tests", "type": "command"}`),
			[]string{`stage "run_tests": ` + wantIDRule}},
		{"empty id", one(`{"id": §"", "type": "command"}`),
			[]string{`stage #1: ` + wantIDRule}},
		{"id of 33 characters", one(`{"id": §"` + long + `", "type": "command"}`),
			[]string{`stage "` + long + `": ` + wantIDRule}},
		{"duplicate id", two(cmdA, `{"id": §"a", "type": "command"}`),
			[]string{`stage "a": duplicate id (stage #1 on line 4 already uses it)`}},
		{"missing type", one(`§{"id": "a"}`),
			[]string{`stage "a": missing "type" (command, gate or agent)`}},
		{"type not a string", one(`{"id": "a", "type": §5}`),
			[]string{`stage "a": type must be a string`}},
		{"type typo", one(`{"id": "a", "type": §"comand"}`),
			[]string{`stage "a": unknown type "comand"; did you mean "command"?`}},
		{"unknown type", one(`{"id": "a", "type": §"banana"}`),
			[]string{`stage "a": unknown type "banana" (want "command", "gate" or "agent")`}},
		{"agent stage with nothing", one(`§§§{"id": "x", "type": "agent"}`),
			[]string{
				`stage "x": no agent: set "agent" on the stage or defaults.agent`,
				`stage "x": missing "access" (read, write or full)`,
				`stage "x": missing "prompt" (a file under .jackstay/, or builtin:spec, builtin:implement or builtin:review)`,
			}},
		{"missing type and an unknown key", one(`§{"id": "a", §"colour": "red"}`),
			[]string{`stage "a": missing "type" (command, gate or agent)`, `stage "a": unknown key "colour"`}},
		{"unknown type does not hide gate keys", one(`{"id": "a", "type": §"banana", "show": []}`),
			[]string{`stage "a": unknown type "banana" (want "command", "gate" or "agent")`}},

		// Keys that do not belong to the stage type.
		{"gate with run", two(cmdA, `{"id": "g", "type": "gate", §"run": []}`),
			[]string{`stage "g": key "run" is only valid on command stages`}},
		{"gate with on_fail", two(cmdA, `{"id": "g", "type": "gate", §"on_fail": "a"}`),
			[]string{`stage "g": key "on_fail" is only valid on command and agent stages`}},
		{"gate with max_loops", two(cmdA, `{"id": "g", "type": "gate", §"max_loops": 2}`),
			[]string{`stage "g": key "max_loops" is only valid on command and agent stages`}},
		{"gate with idempotent", two(cmdA, `{"id": "g", "type": "gate", §"idempotent": true}`),
			[]string{`stage "g": key "idempotent" is only valid on command stages`}},
		{"gate with timeout", two(cmdA, `{"id": "g", "type": "gate", §"timeout": "5m"}`),
			[]string{`stage "g": key "timeout" is only valid on command and agent stages`}},
		{"command with show", one(`{"id": "a", "type": "command", §"show": ["diff"]}`),
			[]string{`stage "a": key "show" is only valid on gate stages`}},
		{"command with on_reject", two(cmdA, `{"id": "b", "type": "command", §"on_reject": "a"}`),
			[]string{`stage "b": key "on_reject" is only valid on gate stages`}},
		{"command with expires", one(`{"id": "a", "type": "command", §"expires": "1h"}`),
			[]string{`stage "a": key "expires" is only valid on gate stages`}},

		// Unknown keys and did-you-mean.
		{"on_fial", one(`{"id": "build", "type": "command", §"on_fial": "x"}`),
			[]string{`stage "build": unknown key "on_fial"; did you mean "on_fail"?`}},
		{"timout", one(`{"id": "build", "type": "command", §"timout": "5m"}`),
			[]string{`stage "build": unknown key "timout"; did you mean "timeout"?`}},
		{"idempotnt", one(`{"id": "build", "type": "command", §"idempotnt": true}`),
			[]string{`stage "build": unknown key "idempotnt"; did you mean "idempotent"?`}},
		{"shwo on a gate", one(`{"id": "g", "type": "gate", §"shwo": ["diff"]}`),
			[]string{`stage "g": unknown key "shwo"; did you mean "show"?`}},
		{"on_rejct on a gate", two(cmdA, `{"id": "g", "type": "gate", §"on_rejct": "a"}`),
			[]string{`stage "g": unknown key "on_rejct"; did you mean "on_reject"?`}},
		{"unknown stage key, no suggestion", one(`{"id": "a", "type": "command", §"frobnicate": 1}`),
			[]string{`stage "a": unknown key "frobnicate"`}},
		{"a null value is still an unknown key", one(`{"id": "a", "type": "command", §"on_fial": null}`),
			[]string{`stage "a": unknown key "on_fial"; did you mean "on_fail"?`}},
		{"columns count characters", one(`{"id": "a", "type": "command", "run": ["café ☕"], §"on_fial": null}`),
			[]string{`stage "a": unknown key "on_fial"; did you mean "on_fail"?`}},

		// Duplicate keys.
		{"duplicate version", "{\n  \"version\": 1,\n  §\"version\": 1,\n  \"stages\": [" + cmdA + "]\n}",
			[]string{`duplicate key "version" (first at line 2)`}},
		{"duplicate stage key", one(`{"id": "a", "type": "command", §"id": "b"}`),
			[]string{`duplicate key "id" (first at line 4)`}},
		{"duplicate key spelled with an escape", one(`{"id": "a", "type": "command", §"id": "b"}`),
			[]string{`duplicate key "id" (first at line 4)`}},
		{"duplicate nested key", top(`"env": {"pass": [], §"pass": []}`),
			[]string{`duplicate key "pass" (first at line 3)`}},

		// Stage fields.
		{"run not a list", one(`{"id": "a", "type": "command", "run": §"make"}`),
			[]string{`stage "a": run must be a list of strings`}},
		{"run item not a string", one(`{"id": "a", "type": "command", "run": ["make", §1]}`),
			[]string{`stage "a": run[1] must be a string`}},
		{"max_loops zero", one(`{"id": "a", "type": "command", "max_loops": §0}`),
			[]string{`stage "a": max_loops must be an integer from 1 to 20`}},
		{"max_loops 21", one(`{"id": "a", "type": "command", "max_loops": §21}`),
			[]string{`stage "a": max_loops must be an integer from 1 to 20`}},
		{"max_loops negative", one(`{"id": "a", "type": "command", "max_loops": §-1}`),
			[]string{`stage "a": max_loops must be an integer from 1 to 20`}},
		{"max_loops fractional", one(`{"id": "a", "type": "command", "max_loops": §2.5}`),
			[]string{`stage "a": max_loops must be an integer from 1 to 20`}},
		{"max_loops a string", one(`{"id": "a", "type": "command", "max_loops": §"3"}`),
			[]string{`stage "a": max_loops must be an integer from 1 to 20`}},
		{"max_loops too large for an int", one(`{"id": "a", "type": "command", "max_loops": §99999999999999999999}`),
			[]string{`stage "a": max_loops must be an integer from 1 to 20`}},
		{"idempotent not a bool", one(`{"id": "a", "type": "command", "idempotent": §"yes"}`),
			[]string{`stage "a": idempotent must be true or false`}},
		{"stage timeout not a duration", one(`{"id": "a", "type": "command", "timeout": §"soon"}`),
			[]string{`stage "a": timeout: "soon" is not a duration ` + durHint}},
		{"stage timeout zero", one(`{"id": "a", "type": "command", "timeout": §"0s"}`),
			[]string{`stage "a": timeout: "0s" must be greater than zero`}},
		{"stage timeout a number", one(`{"id": "a", "type": "command", "timeout": §90}`),
			[]string{`stage "a": timeout must be a duration string such as "45m"`}},
		{"gate expires not a duration", two(cmdA, `{"id": "g", "type": "gate", "expires": §"never"}`),
			[]string{`stage "g": expires: "never" is not a duration ` + durHint}},
		{"gate expires negative", two(cmdA, `{"id": "g", "type": "gate", "expires": §"-1h"}`),
			[]string{`stage "g": expires: "-1h" must be greater than zero`}},
		{"gate show not a list", two(cmdA, `{"id": "g", "type": "gate", "show": §"diff"}`),
			[]string{`stage "g": show must be a list of strings`}},
		{"gate show item not a string", two(cmdA, `{"id": "g", "type": "gate", "show": ["diff", §2]}`),
			[]string{`stage "g": show[1] must be a string`}},
		{"on_fail not a string", two(cmdA, `{"id": "b", "type": "command", "on_fail": §5}`),
			[]string{`stage "b": on_fail must be the id of an earlier stage`}},
		{"on_fail empty", two(cmdA, `{"id": "b", "type": "command", "on_fail": §""}`),
			[]string{`stage "b": on_fail must be the id of an earlier stage`}},
		{"on_reject not a string", two(cmdA, `{"id": "g", "type": "gate", "on_reject": §["a"]}`),
			[]string{`stage "g": on_reject must be the id of an earlier stage`}},

		// Links between stages.
		{"on_fail names no stage", two(`{"id": "build", "type": "command"}`, `{"id": "test", "type": "command", "on_fail": §"bild"}`),
			[]string{`stage "test": on_fail "bild" is not an earlier stage; did you mean "build"?`}},
		{"on_fail names no stage, nothing close", two(cmdA, `{"id": "b", "type": "command", "on_fail": §"zzzzzz"}`),
			[]string{`stage "b": on_fail "zzzzzz" is not an earlier stage`}},
		{"on_fail names itself", one(`{"id": "build", "type": "command", "on_fail": §"build"}`),
			[]string{`stage "build": on_fail "build" is the stage itself; it must name an earlier stage`}},
		{"on_fail names a later stage", two(`{"id": "a", "type": "command", "on_fail": §"b"}`, `{"id": "b", "type": "command"}`),
			[]string{`stage "a": on_fail "b" is a later stage; it must name an earlier stage`}},
		{"on_reject names no stage", two(`{"id": "build", "type": "command"}`, `{"id": "g", "type": "gate", "on_reject": §"biuld"}`),
			[]string{`stage "g": on_reject "biuld" is not an earlier stage; did you mean "build"?`}},
		{"on_reject names itself", two(cmdA, `{"id": "g", "type": "gate", "on_reject": §"g"}`),
			[]string{`stage "g": on_reject "g" is the stage itself; it must name an earlier stage`}},
		{"on_reject names a later stage", two(`{"id": "g", "type": "gate", "on_reject": §"a"}`, cmdA),
			[]string{`stage "g": on_reject "a" is a later stage; it must name an earlier stage`}},
		{"show names no stage", two(`{"id": "build", "type": "command"}`, `{"id": "g", "type": "gate", "show": ["diff", §"bild"]}`),
			[]string{`stage "g": show item "bild" is not "diff", an artifact of an earlier stage or an earlier command stage; did you mean "build"?`}},
		{"show suggests diff", two(cmdA, `{"id": "g", "type": "gate", "show": [§"dif"]}`),
			[]string{`stage "g": show item "dif" is not "diff", an artifact of an earlier stage or an earlier command stage; did you mean "diff"?`}},
		{"show names no stage, nothing close", two(cmdA, `{"id": "g", "type": "gate", "show": [§"zzzzzz"]}`),
			[]string{`stage "g": show item "zzzzzz" is not "diff", an artifact of an earlier stage or an earlier command stage`}},
		{"show names a later stage", two(`{"id": "g", "type": "gate", "show": [§"a"]}`, cmdA),
			[]string{`stage "g": show item "a" is not an earlier stage; it must be "diff", an artifact of an earlier stage or an earlier command stage`}},
		{"show names the gate itself", two(cmdA, `{"id": "g", "type": "gate", "show": [§"g"]}`),
			[]string{`stage "g": show item "g" is not an earlier stage; it must be "diff", an artifact of an earlier stage or an earlier command stage`}},
		{"show names an earlier gate", `{"version": 1, "stages": [` + gate + `, {"id": "h", "type": "gate", "show": [§"g"]}]}`,
			[]string{`stage "h": show item "g" is not a command stage; it must be "diff", an artifact of an earlier stage or an earlier command stage`}},

		// Several problems at once, reported in file order.
		{"all problems are collected",
			"{\n  \"version\": §3,\n  §\"stagse\": 1,\n  \"stages\": [\n" +
				"    {\"id\": \"a\", \"type\": \"command\", §\"on_fial\": \"a\", \"max_loops\": §0},\n" +
				"    {\"id\": §\"a\", \"type\": \"gate\", \"show\": [§\"nope\"], \"on_reject\": §\"later\"},\n" +
				"    {\"id\": \"later\", \"type\": \"agent\", \"access\": §\"none\", \"agent\": §\"x\", \"prompt\": \"builtin:spec\"}\n  ]\n}",
			[]string{
				`version must be 1`,
				`unknown key "stagse"; did you mean "stages"?`,
				`stage "a": unknown key "on_fial"; did you mean "on_fail"?`,
				`stage "a": max_loops must be an integer from 1 to 20`,
				`stage "a": duplicate id (stage #1 on line 5 already uses it)`,
				`stage "a": show item "nope" is not "diff", an artifact of an earlier stage or an earlier command stage`,
				`stage "a": on_reject "later" is a later stage; it must name an earlier stage`,
				`stage "later": access must be "read", "write" or "full" (got "none")`,
				`stage "later": agent "x" is not in agents`,
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { wantProblems(t, "wf.json", tc.doc, tc.msgs) })
	}
}

// wantProblems parses doc, in which § marks where each problem is expected,
// as a file called file, and checks that Parse refuses it with exactly msgs
// at the marked places, in order.
func wantProblems(t *testing.T, file, doc string, msgs []string) {
	t.Helper()
	doc, marks := stripMarkers(doc)
	if len(marks) != len(msgs) {
		t.Fatalf("test bug: %d markers but %d messages", len(marks), len(msgs))
	}
	wf, err := Parse(file, []byte(doc))
	if err == nil {
		t.Fatalf("Parse succeeded: %+v", wf)
	}
	if wf != nil {
		t.Errorf("Parse returned a workflow with its error: %+v", wf)
	}
	var perr *Error
	if !errors.As(err, &perr) {
		t.Fatalf("error is %T, want *Error: %v", err, err)
	}
	var got, want, lines []string
	for _, p := range perr.Problems {
		if p.File != file {
			t.Errorf("problem %+v: File = %q, want %s", p, p.File, file)
		}
		got = append(got, fmt.Sprintf("%d:%d: %s", p.Line, p.Col, p.Msg))
		lines = append(lines, fmt.Sprintf("%s:%d:%d: %s", file, p.Line, p.Col, p.Msg))
	}
	for i, m := range marks {
		want = append(want, m+": "+msgs[i])
	}
	if !slices.Equal(got, want) {
		t.Errorf("problems:\n got  %q\n want %q", got, want)
	}
	if s := err.Error(); s != strings.Join(lines, "\n") {
		t.Errorf("Error() =\n%s\nwant one problem per line:\n%s", s, strings.Join(lines, "\n"))
	}
}

func TestProblemPositions(t *testing.T) {
	// Absolute positions, written out by hand, as a check on the markers.
	for _, tc := range []struct {
		doc  string
		want string
	}{
		{`{"version": 1,}`, `wf.json:1:15: invalid JSON: invalid character '}' looking for beginning of object key string`},
		{`{"version": 1`, `wf.json:1:14: invalid JSON: unexpected end of JSON input`},
		{"", `wf.json:1:1: invalid JSON: unexpected end of JSON input`},
		{"{\n  \"version\": 2,\n  \"stages\": [{\"id\": \"a\", \"type\": \"command\"}]\n}", `wf.json:2:14: version must be 1`},
		{top(`"stagse": []`), `wf.json:3:3: unknown key "stagse"; did you mean "stages"?`},
		{"{\n  \"version\": 1,\n  \"stages\": []\n}", `wf.json:3:13: at least one stage is required`},
		{"{\n\t\"version\": 1\n}", `wf.json:1:1: at least one stage is required`},
		{"{\r\n  \"version\": 7,\r\n  \"stages\": []\r\n}", `wf.json:2:14: version must be 1`},
	} {
		_, err := Parse("wf.json", []byte(tc.doc))
		if err == nil {
			t.Errorf("Parse(%q) succeeded", tc.doc)
			continue
		}
		if first, _, _ := strings.Cut(err.Error(), "\n"); first != tc.want {
			t.Errorf("Parse(%q) first problem = %q, want %q", tc.doc, first, tc.want)
		}
	}
}

func TestProblemString(t *testing.T) {
	if got := (Problem{File: "a.json", Line: 3, Col: 9, Msg: "bad"}).String(); got != "a.json:3:9: bad" {
		t.Errorf("String() = %q", got)
	}
	if got := (Problem{File: "a.json", Msg: "bad"}).String(); got != "a.json: bad" {
		t.Errorf("String() without a position = %q", got)
	}
	e := &Error{Problems: []Problem{{File: "a.json", Line: 1, Col: 2, Msg: "x"}, {File: "a.json", Msg: "y"}}}
	if got, want := e.Error(), "a.json:1:2: x\na.json: y"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

func TestValidWorkflowsParse(t *testing.T) {
	for name, doc := range map[string]string{
		"on_fail may be null":                one(`{"id": "a", "type": "command", "on_fail": null}`),
		"on_fail may name an earlier gate":   two(gate, `{"id": "b", "type": "command", "on_fail": "g"}`),
		"on_reject may name an earlier gate": two(gate, `{"id": "h", "type": "gate", "on_reject": "g"}`),
		"show may be empty":                  two(cmdA, `{"id": "g", "type": "gate", "show": []}`),
		"show diff and an earlier command":   two(cmdA, `{"id": "g", "type": "gate", "show": ["diff", "a", "a"]}`),
		"max_loops at both limits":           two(`{"id": "a", "type": "command", "max_loops": 1}`, `{"id": "b", "type": "command", "max_loops": 20}`),
		"a 32 character id":                  one(`{"id": "` + strings.Repeat("a", 32) + `", "type": "command"}`),
		"hyphens and digits in an id":        one(`{"id": "a-1-b", "type": "command"}`),
		"empty run":                          one(`{"id": "a", "type": "command", "run": []}`),
		"leading and trailing whitespace":    " \n\t" + one(cmdA) + "\n\n",
		"env names":                          top(`"env": {"pass": ["GOFLAGS", "_X1"], "secret": ["NPM_TOKEN"]}`),
		"escaped characters in strings":      one(`{"id": "a", "type": "command", "run": ["echo \"hi\"\n", "é"]}`),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse("wf.json", []byte(doc)); err != nil {
				t.Errorf("Parse: %v", err)
			}
		})
	}
}

func TestParseKeepsTheStringsItIsGiven(t *testing.T) {
	wf, err := Parse("wf.json", []byte(one(`{"id": "a", "type": "command", "run": ["echo \"hi\"\n", "é 😀"]}`)))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	want := []string{"echo \"hi\"\n", "é 😀"}
	if !slices.Equal(wf.Stages[0].Run, want) {
		t.Errorf("Run = %q, want %q", wf.Stages[0].Run, want)
	}
}

func TestSuggest(t *testing.T) {
	for _, tc := range []struct {
		in   string
		from []string
		want string
	}{
		{"on_fial", []string{"on_fail", "max_loops"}, "on_fail"},
		{"on_fail", []string{"on_fail"}, ""}, // an exact match is not a typo
		{"stagse", []string{"version", "stages"}, "stages"},
		{"abc", []string{"abd", "abe"}, "abd"}, // the first of equally close ones
		{"abc", []string{"axe", "abd"}, "abd"}, // the closer one wins
		{"abcd", []string{"abxx", "wxyz"}, "abxx"},
		{"abcdef", []string{"abcxyz"}, ""}, // three edits is too far
		{"é", []string{"e"}, "e"},          // one edit, counted in characters
		{"", []string{"a"}, "a"},           // an empty key is one insertion away from "a"
		{"anything", nil, ""},
		{strings.Repeat("x", 5000), []string{"id", "type"}, ""},
	} {
		if got := suggest(tc.in, tc.from); got != tc.want {
			t.Errorf("suggest(%.20q, %v) = %q, want %q", tc.in, tc.from, got, tc.want)
		}
	}
}

func TestErrorWithoutProblemsStillSaysSomething(t *testing.T) {
	if got := (&Error{}).Error(); !strings.HasPrefix(got, "workflow: ") {
		t.Errorf("Error() = %q, want a message prefixed with the package name", got)
	}
}

func TestDeeplyNestedInput(t *testing.T) {
	for _, depth := range []int{100, 5000, 9990, 20000} {
		nest := strings.Repeat("[", depth) + strings.Repeat("]", depth)
		doc := `{"version": 1, "stages": [{"id": "a", "type": "command", "run": ` + nest + `}]}`
		_, err := Parse("deep.json", []byte(doc))
		var perr *Error
		if !errors.As(err, &perr) || len(perr.Problems) == 0 {
			t.Errorf("depth %d: Parse error = %v, want problems", depth, err)
		}
	}
}
