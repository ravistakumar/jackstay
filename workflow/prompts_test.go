package workflow

import (
	"bytes"
	"strings"
	"testing"
)

func TestBuiltinPrompt(t *testing.T) {
	for _, name := range builtins {
		p, ok := BuiltinPrompt(name)
		if !ok || len(bytes.TrimSpace(p)) == 0 {
			t.Errorf("BuiltinPrompt(%q) = %d bytes, %v; want a prompt", name, len(p), ok)
			continue
		}
		if n := bytes.Count(p, []byte("\n")); n > 45 {
			t.Errorf("BuiltinPrompt(%q) has %d lines; keep it short", name, n)
		}
		if !bytes.HasSuffix(p, []byte("\n")) {
			t.Errorf("BuiltinPrompt(%q) does not end with a line feed", name)
		}
		// Every prompt finishes its stage the one way there is, with the
		// statuses jackstay_complete takes (done, blocked, failed).
		if !bytes.Contains(p, []byte("jackstay_complete")) {
			t.Errorf("BuiltinPrompt(%q) does not say to call jackstay_complete", name)
		}
		if !bytes.Contains(p, []byte("status `done`")) || bytes.Contains(p, []byte("succeeded")) {
			t.Errorf("BuiltinPrompt(%q) does not complete with status `done`, or names `succeeded`", name)
		}
	}
	for _, name := range []string{"", "Spec", "builtin:spec", "spec.md", "preamble", "../spec"} {
		if p, ok := BuiltinPrompt(name); ok || p != nil {
			t.Errorf("BuiltinPrompt(%q) = %q, %v; want nothing", name, p, ok)
		}
	}
}

// Each prompt carries what appendix J says it must.
func TestBuiltinPromptContent(t *testing.T) {
	for name, want := range map[string][]string{
		BuiltinSpec:      {"jackstay_artifact_write", "`spec`", "jackstay_ask_human", "Non-goals", "Test plan", "Risks"},
		BuiltinImplement: {"`spec`", "commit", "push", "jackstay_note", "test"},
		BuiltinReview: {"`spec`", "jackstay_artifact_write", "`review`", "file:line",
			// The result field as jackstay_complete takes it.
			"`result` `{\"verdict\": \"approve\"}`", "`{\"verdict\": \"changes_requested\"}`"},
	} {
		p, _ := BuiltinPrompt(name)
		for _, w := range want {
			if !strings.Contains(string(p), w) {
				t.Errorf("BuiltinPrompt(%q) does not mention %s", name, w)
			}
		}
	}
}

// The caller's copy is its own.
func TestBuiltinPromptIsACopy(t *testing.T) {
	p, _ := BuiltinPrompt(BuiltinSpec)
	p[0] ^= 0xff
	q, _ := BuiltinPrompt(BuiltinSpec)
	if p[0] == q[0] {
		t.Error("changing what BuiltinPrompt returned changed the next result")
	}
}
