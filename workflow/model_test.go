package workflow

import (
	"encoding/json"
	"strings"
	"testing"
)

const (
	wantModelRule     = `model must be letters, digits and . _ : / [ ] -, not start with -, and be at most 128 characters`
	wantClaudeEfforts = `(want low, medium, high, xhigh or max)`
	wantCodexEfforts  = `(want none, minimal, low, medium, high or xhigh)`
)

// An agent's model and effort: a model is a plain name, an effort one its
// runner accepts (and its fallback, when it has one).
func TestAgentModelEffortValidation(t *testing.T) {
	long := strings.Repeat("m", 129)
	cases := []struct {
		name string
		doc  string
		msgs []string
	}{
		{"model not a string", top(`"agents": {"b": {"runner": "claude", "model": §5}}`),
			[]string{`agents.b: model must be a string`}},
		{"model empty", top(`"agents": {"b": {"runner": "claude", "model": §""}}`),
			[]string{`agents.b: ` + wantModelRule}},
		{"model with a space", top(`"agents": {"b": {"runner": "claude", "model": §"claude haiku"}}`),
			[]string{`agents.b: ` + wantModelRule + ` (got "claude haiku")`}},
		{"model with a quote", top(`"agents": {"b": {"runner": "codex", "model": §"gpt\"5"}}`),
			[]string{`agents.b: ` + wantModelRule + ` (got "gpt\"5")`}},
		{"model with an equals sign", top(`"agents": {"b": {"runner": "codex", "model": §"a=b"}}`),
			[]string{`agents.b: ` + wantModelRule + ` (got "a=b")`}},
		{"model like an option", top(`"agents": {"b": {"runner": "claude", "model": §"--dangerously-skip-permissions"}}`),
			[]string{`agents.b: ` + wantModelRule + ` (got "--dangerously-skip-permissions")`}},
		{"model too long", top(`"agents": {"b": {"runner": "claude", "model": §"` + long + `"}}`),
			[]string{`agents.b: ` + wantModelRule + ` (got "` + long + `")`}},
		{"model with a fallback", top(`"agents": {"b": {"runner": "codex", "fallback": "claude", "model": §"gpt-5"}}`),
			[]string{`agents.b: model names a model of one runner, and the fallback "claude" would be given it too; set it on an agent without a fallback`}},

		{"effort not a string", top(`"agents": {"b": {"runner": "claude", "effort": §1}}`),
			[]string{`agents.b: effort must be a string ` + wantClaudeEfforts}},
		{"claude effort typo", top(`"agents": {"b": {"runner": "claude", "effort": §"hgh"}}`),
			[]string{`agents.b: effort "hgh" is not one claude accepts; did you mean "high"?`}},
		{"claude effort unknown", top(`"agents": {"b": {"runner": "claude", "effort": §"minimal"}}`),
			[]string{`agents.b: effort "minimal" is not one claude accepts ` + wantClaudeEfforts}},
		{"codex effort unknown", top(`"agents": {"b": {"runner": "codex", "effort": §"max"}}`),
			[]string{`agents.b: effort "max" is not one codex accepts ` + wantCodexEfforts}},
		{"effort the fallback refuses", top(`"agents": {"b": {"runner": "codex", "fallback": "claude", "effort": §"minimal"}}`),
			[]string{`agents.b: effort "minimal" is not one the fallback claude accepts ` + wantClaudeEfforts}},
		{"effort the runner refuses, with a fallback", top(`"agents": {"b": {"runner": "codex", "fallback": "claude", "effort": §"max"}}`),
			[]string{`agents.b: effort "max" is not one codex accepts ` + wantCodexEfforts}},
		{"fake effort unknown", top(`"agents": {"b": {"runner": "fake", "scripts": "fake", "effort": §"turbo"}}`),
			[]string{`agents.b: effort "turbo" is not one claude or codex accepts (want none, minimal, low, medium, high, xhigh or max)`}},
		{"effort upper case", top(`"agents": {"b": {"runner": "codex", "effort": §"LOW"}}`),
			[]string{`agents.b: effort "LOW" is not one codex accepts ` + wantCodexEfforts}},
		{"model and effort both wrong", top(`"agents": {"b": {"runner": "claude", "model": §"-x", "effort": §"none"}}`),
			[]string{`agents.b: ` + wantModelRule + ` (got "-x")`, `agents.b: effort "none" is not one claude accepts ` + wantClaudeEfforts}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { wantProblems(t, "wf.json", tc.doc, tc.msgs) })
	}
}

func TestAgentModelEffortValidationYAML(t *testing.T) {
	agent := func(a string) string {
		return "version: 1\nagents:\n  b: " + a + "\nstages:\n  - {id: a, type: command}\n"
	}
	for _, tc := range []struct {
		name, doc string
		msgs      []string
	}{
		{"model like an option", agent("{runner: claude, model: §-m}"), []string{`agents.b: ` + wantModelRule + ` (got "-m")`}},
		{"model with a space", agent("{runner: claude, model: §\"a b\"}"), []string{`agents.b: ` + wantModelRule + ` (got "a b")`}},
		{"codex effort", agent("{runner: codex, effort: §xhig}"), []string{`agents.b: effort "xhig" is not one codex accepts; did you mean "xhigh"?`}},
		{"fallback effort", agent("{runner: claude, fallback: codex, effort: §max}"),
			[]string{`agents.b: effort "max" is not one the fallback codex accepts ` + wantCodexEfforts}},
		{"model with a fallback", agent("{runner: claude, fallback: codex, model: §haiku}"),
			[]string{`agents.b: model names a model of one runner, and the fallback "codex" would be given it too; set it on an agent without a fallback`}},
	} {
		t.Run(tc.name, func(t *testing.T) { wantProblems(t, "wf.yaml", tc.doc, tc.msgs) })
	}
}

// What is valid parses into the agent, and survives being written out and
// read again.
func TestAgentModelEffortParse(t *testing.T) {
	for name, tc := range map[string]struct {
		file, doc     string
		agent         string
		model, effort string
	}{
		"claude":            {"w.json", top(`"agents": {"b": {"runner": "claude", "model": "haiku", "effort": "low"}}`), "b", "haiku", "low"},
		"claude max":        {"w.json", top(`"agents": {"b": {"runner": "claude", "effort": "max"}}`), "b", "", "max"},
		"claude full name":  {"w.json", top(`"agents": {"b": {"runner": "claude", "model": "claude-sonnet-4-5[1m]"}}`), "b", "claude-sonnet-4-5[1m]", ""},
		"codex":             {"w.json", top(`"agents": {"b": {"runner": "codex", "model": "gpt-5.1-codex-mini", "effort": "minimal"}}`), "b", "gpt-5.1-codex-mini", "minimal"},
		"codex none":        {"w.json", top(`"agents": {"b": {"runner": "codex", "effort": "none"}}`), "b", "", "none"},
		"provider and tag":  {"w.json", top(`"agents": {"b": {"runner": "codex", "model": "openai/gpt_oss:20b"}}`), "b", "openai/gpt_oss:20b", ""},
		"longest model":     {"w.json", top(`"agents": {"b": {"runner": "codex", "model": "` + strings.Repeat("m", 128) + `"}}`), "b", strings.Repeat("m", 128), ""},
		"effort both take":  {"w.json", top(`"agents": {"b": {"runner": "codex", "fallback": "claude", "effort": "high"}}`), "b", "", "high"},
		"fake ignores them": {"w.json", top(`"agents": {"b": {"runner": "fake", "scripts": "fake", "model": "anything", "effort": "xhigh"}}`), "b", "anything", "xhigh"},
		"fake fallback":     {"w.json", top(`"agents": {"b": {"runner": "claude", "fallback": "fake", "scripts": "fake", "model": "opus", "effort": "max"}}`), "b", "opus", "max"},
		"null is not given": {"w.json", top(`"agents": {"b": {"runner": "claude", "model": null, "effort": null}}`), "b", "", ""},
		"yaml":              {"w.yaml", "version: 1\nagents:\n  b:\n    runner: codex\n    model: gpt-5.1-codex-mini\n    effort: low\nstages:\n  - {id: a, type: command}\n", "b", "gpt-5.1-codex-mini", "low"},
		"yaml quoted":       {"w.yaml", "version: 1\nagents:\n  b: {runner: claude, model: 'claude-haiku-4-5', effort: \"medium\"}\nstages:\n  - {id: a, type: command}\n", "b", "claude-haiku-4-5", "medium"},
	} {
		t.Run(name, func(t *testing.T) {
			wf, err := Parse(tc.file, []byte(tc.doc))
			if err != nil {
				t.Fatal(err)
			}
			if a := wf.Agents[tc.agent]; a.Model != tc.model || a.Effort != tc.effort {
				t.Fatalf("agent %+v: want model %q, effort %q", a, tc.model, tc.effort)
			}
			checkParse(t, tc.file, []byte(tc.doc))
			b, err := json.Marshal(wf)
			if err != nil {
				t.Fatal(err)
			}
			for _, k := range []string{`"model"`, `"effort"`} {
				want := (k == `"model"` && tc.model != "") || (k == `"effort"` && tc.effort != "")
				if strings.Contains(string(b), k) != want {
					t.Errorf("the stored workflow has %s: %v, want %v\n%s", k, !want, want, b)
				}
			}
		})
	}
}

// The workflow's digest, and the parsed workflow a run stores, change when
// an agent's model or effort does.
func TestAgentModelEffortStored(t *testing.T) {
	docs := []string{
		top(`"agents": {"b": {"runner": "claude"}}`),
		top(`"agents": {"b": {"runner": "claude", "model": "haiku"}}`),
		top(`"agents": {"b": {"runner": "claude", "model": "sonnet"}}`),
		top(`"agents": {"b": {"runner": "claude", "model": "haiku", "effort": "low"}}`),
	}
	digests, stored := map[string]bool{}, map[string]bool{}
	for _, d := range docs {
		wf, err := Parse("w.json", []byte(d))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(wf)
		digests[Digest([]byte(d))], stored[string(b)] = true, true
	}
	if len(digests) != len(docs) || len(stored) != len(docs) {
		t.Fatalf("%d digests and %d stored workflows for %d workflows", len(digests), len(stored), len(docs))
	}
}
