package workflow

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

// designWithRun is the design's example workflow, parsed, with the verify
// stage's run set to run.
func designWithRun(t *testing.T, run []string) *Workflow {
	t.Helper()
	d := readDoc(t, "../docs/design.md")
	doc := block(t, "design.md", d, "### Workflow model", "```yaml\n", "```")
	wf, err := Parse("design.yaml", []byte(doc))
	if err != nil {
		t.Fatalf("the design's example: %v", err)
	}
	_, i, ok := wf.Stage("verify")
	if !ok {
		t.Fatal("the design's example has no verify stage")
	}
	wf.Stages[i].Run = run
	return wf
}

// The default workflow is the design's example with the checks in its
// verify stage, for every kind detection finds and for commands that need
// quoting.
func TestDefaultWorkflow(t *testing.T) {
	for _, c := range []Checks{
		{Kind: "go", Run: []string{"go build ./...", "go test ./..."}},
		{Kind: "node", Run: []string{"npm test"}},
		{Kind: "node", Run: []string{"pnpm test"}},
		{Kind: "node", Run: []string{"yarn test"}},
		{Kind: "node", Run: []string{"bun run test"}},
		{Kind: "cargo", Run: []string{"cargo build", "cargo test"}},
		{Kind: "python", Run: []string{"pytest"}},
		{Kind: "make", Run: []string{"make test"}},
		{Run: []string{
			`go test ./... # all of it`,
			`echo "a: b" 'c' \ done`,
			`a, b] {c}: d`,
			"tab\there\nnew line <&> \u2028 é \x01\x7f \ufeff \u0085",
			`- x`, `'`, `"`, `#`, `:`, `*`, `&a`, `!t`, `|`, `>`, `%`, `@`, "`",
			``,
		}},
		{Run: []string{}},
	} {
		src := DefaultWorkflow(c)
		got, err := Parse("workflow.yaml", src)
		if err != nil {
			t.Errorf("DefaultWorkflow(%q) does not parse: %v\n%s", c.Run, err, src)
			continue
		}
		if want := designWithRun(t, slices.Clone(c.Run)); !reflect.DeepEqual(got, want) {
			t.Errorf("DefaultWorkflow(%q) =\n%+v\nwant\n%+v\n%s", c.Run, got, want, src)
		}
		if files := got.PromptFiles(); !reflect.DeepEqual(files, []string{"prompts/spec.md", "prompts/implement.md", "prompts/review.md"}) {
			t.Errorf("DefaultWorkflow(%q): PromptFiles = %q", c.Run, files)
		}
	}
}

// Each agent stage of the default needs every artifact its built-in prompt
// tells the agent to read, or the tool server does not offer it: the first
// live run's review stage failed for want of the spec.
func TestDefaultStagesNeedWhatTheirPromptsRead(t *testing.T) {
	wf, err := Parse("workflow.yaml", DefaultWorkflow(Checks{Kind: "go", Run: []string{"go test ./..."}}))
	if err != nil {
		t.Fatal(err)
	}
	for id, needs := range map[string][]string{"implement": {"spec"}, "review": {"spec"}} {
		st, _, ok := wf.Stage(id)
		if !ok || !reflect.DeepEqual(st.Needs, needs) {
			t.Errorf("stage %s needs %q, want %q", id, st.Needs, needs)
		}
	}
}

// The workflow a run uses when the repository has no workflow file is the
// default with the checks in its verify stage and the built-in prompts in
// place of the prompt files: it names no file, so it needs none.
func TestBuiltinWorkflow(t *testing.T) {
	for _, c := range []Checks{
		{Kind: "go", Run: []string{"go build ./...", "go test ./..."}},
		{Kind: "make", Run: []string{"make test"}},
		{Run: []string{`echo "a: b" # c`, "tab\there"}},
	} {
		src := BuiltinWorkflow(c)
		got, err := Parse("workflow.yaml", src)
		if err != nil {
			t.Fatalf("BuiltinWorkflow(%q) does not parse: %v\n%s", c.Run, err, src)
		}
		want := designWithRun(t, slices.Clone(c.Run))
		for i, st := range want.Stages {
			if st.Type == TypeAgent {
				want.Stages[i].Prompt = BuiltinPrefix + st.ID
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("BuiltinWorkflow(%q) =\n%+v\nwant\n%+v\n%s", c.Run, got, want, src)
		}
		if files := got.PromptFiles(); len(files) != 0 {
			t.Errorf("BuiltinWorkflow(%q): PromptFiles = %q", c.Run, files)
		}
		if first, _, _ := strings.Cut(string(src), "\n"); !strings.Contains(first, "no workflow file") {
			t.Errorf("BuiltinWorkflow's first line does not say why it is used: %q", first)
		}
	}
}
