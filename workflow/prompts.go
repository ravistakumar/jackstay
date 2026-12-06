package workflow

import (
	"embed"
	"slices"
)

// promptFS holds the built-in prompts, one Markdown file per name.
//
//go:embed prompts/*.md
var promptFS embed.FS

// BuiltinPrompt returns the text of the built-in prompt name ([BuiltinSpec],
// [BuiltinImplement] or [BuiltinReview], without [BuiltinPrefix]) and true,
// or nil and false for any other name. The caller may change what it gets.
//
// The text is the stage's instructions alone: the preamble naming the run,
// stage and intent is not part of it.
func BuiltinPrompt(name string) ([]byte, bool) {
	if !slices.Contains(builtins, name) {
		return nil, false
	}
	b, err := promptFS.ReadFile("prompts/" + name + ".md")
	if err != nil {
		panic("workflow: built-in prompt " + name + " is not embedded: " + err.Error())
	}
	return b, true
}
