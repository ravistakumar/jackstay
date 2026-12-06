package workflow

import (
	"reflect"
	"slices"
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
