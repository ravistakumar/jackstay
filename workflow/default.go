package workflow

import (
	"fmt"
	"strings"
)

// defaultTemplate is the built-in default workflow: the example of
// docs/design.md's "Workflow model", with {{run}} where the verify stage's
// checks go. TestDefaultWorkflow holds the two equal.
const defaultTemplate = `# .jackstay/workflow.yaml — the built-in default pipeline, written by jackstay init.
# Edit it to suit; the prompts it names are in .jackstay/prompts/.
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
    run: {{run}}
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

// DefaultWorkflow returns the built-in default workflow as a YAML file: spec,
// approve the spec, implement, verify, review, approve the result, ship. Its
// verify stage runs c.Run, and its agent stages' prompts are the files
// prompts/spec.md, prompts/implement.md and prompts/review.md under
// .jackstay/ (see [BuiltinPrompt] for their text). Each command is written
// as a double-quoted scalar, so any valid UTF-8 text reads back as it was.
func DefaultWorkflow(c Checks) []byte {
	var run strings.Builder
	run.WriteString("[")
	for i, cmd := range c.Run {
		if i > 0 {
			run.WriteString(", ")
		}
		run.WriteString(quote(cmd))
	}
	run.WriteString("]")
	switch {
	case c.Kind != "":
		run.WriteString("   # detected from the repo (" + c.Kind + ")")
	case len(c.Run) > 0:
		run.WriteString("   # the checks given to jackstay init")
	}
	return []byte(strings.Replace(defaultTemplate, "{{run}}", run.String(), 1))
}

// builtinHeader replaces the first two lines of the default workflow in
// [BuiltinWorkflow].
const builtinHeader = `# The built-in default pipeline, which jackstay run uses when the repository has no workflow file.
# Its prompts are the built-in ones; jackstay init writes it out, with them, for you to edit.
`

// BuiltinWorkflow returns the workflow `jackstay run` uses when the
// repository has no workflow file: [DefaultWorkflow] with checks c, its
// agent stages' prompts the built-in ones (builtin:spec, builtin:implement,
// builtin:review) instead of files under .jackstay/, and a first comment
// saying why it is used. The run stores these bytes as its workflow.
func BuiltinWorkflow(c Checks) []byte {
	src := string(DefaultWorkflow(c))
	_, rest, _ := strings.Cut(src, "\n")
	_, rest, _ = strings.Cut(rest, "\n")
	src = builtinHeader + rest
	for _, n := range builtins {
		src = strings.Replace(src, "prompt: prompts/"+n+".md", "prompt: "+BuiltinPrefix+n, 1)
	}
	return []byte(src)
}

// quote writes s as a double-quoted YAML scalar, escaping what
// internal/yamlite would refuse to read raw: control characters and U+FEFF.
// An invalid UTF-8 byte cannot be written and becomes U+FFFD.
func quote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x20 || r == 0x7f || r == 0xfeff:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r) // utf8.RuneError for an invalid byte
		}
	}
	b.WriteByte('"')
	return b.String()
}
