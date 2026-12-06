package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Anything at .claude in the worktree, whatever its case, is refused
// before every launch: Claude reads project settings, commands, skills,
// agents and hooks from there, and any of them could change what the next
// invocation may do. Nothing in it is allowed. A link at the top of the
// worktree that leads to a .claude is refused too, as is a worktree that
// is itself a link; CLAUDE.md and other files are fine.
func TestClaudePreflight(t *testing.T) {
	link := func(target, name string) func(*testing.T, string) {
		return func(t *testing.T, wt string) {
			if err := os.Symlink(target, filepath.Join(wt, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, wt string)
		want  string // empty: no error
	}{
		{"no .claude", func(*testing.T, string) {}, ""},
		{"CLAUDE.md and other files", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, "CLAUDE.md"), "x")
			mustWrite(t, filepath.Join(wt, "src", ".claude-notes"), "x")
			mustWrite(t, filepath.Join(wt, "docs", "claude", "x.md"), "x")
		}, ""},
		{"an empty .claude", func(t *testing.T, wt string) { mustMkdir(t, filepath.Join(wt, ".claude")) }, ".claude"},
		{"settings.json", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, ".claude", "settings.json"), `{"hooks":{}}`)
		}, ".claude"},
		{"settings.local.json", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, ".claude", "settings.local.json"), `{}`)
		}, ".claude"},
		{"commands", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, ".claude", "commands", "x.md"), "x")
		}, ".claude"},
		{"skills", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, ".claude", "skills", "x", "SKILL.md"), "---\nallowed-tools: Bash\n---\n")
		}, ".claude"},
		{"agents", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, ".claude", "agents", "x.md"), "---\ntools: Bash\n---\n")
		}, ".claude"},
		{"a file named .claude", func(t *testing.T, wt string) { mustWrite(t, filepath.Join(wt, ".claude"), "x") }, ".claude"},
		{"a case variant", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, ".Claude", "settings.json"), "{}")
		}, ".Claude"},
		{"another case variant", func(t *testing.T, wt string) { mustMkdir(t, filepath.Join(wt, ".CLAUDE")) }, ".CLAUDE"},
		{".claude a link", func(t *testing.T, wt string) {
			link(t.TempDir(), ".claude")(t, wt)
		}, ".claude"},
		{".claude a dangling link", link("/nowhere", ".claude"), ".claude"},
		{"a link to .claude", link(".claude", "x"), "x"},
		{"a link to .Claude/settings.json", link(".Claude/settings.json", "s.json"), "s.json"},
		{"a link elsewhere", link("README.md", "x"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wt := t.TempDir()
			tc.setup(t, wt)
			turn := claudeTurn()
			turn.Workdir = wt
			err := NewClaude("/opt/jackstay/bin/jackstay").Preflight(turn)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("Preflight: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("Preflight: %v, want an error naming %s", err, tc.want)
			}
		})
	}
}

// A worktree that is itself a link is refused.
func TestClaudePreflightWorktreeLink(t *testing.T) {
	wt := filepath.Join(t.TempDir(), "wt")
	if err := os.Symlink(t.TempDir(), wt); err != nil {
		t.Fatal(err)
	}
	turn := claudeTurn()
	turn.Workdir = wt
	if err := NewClaude("jackstay").Preflight(turn); err == nil || !strings.Contains(err.Error(), "link") {
		t.Fatalf("Preflight: %v", err)
	}
}

// The fake runner has no settings to check: it is not a Preflighter.
func TestFakeIsNoPreflighter(t *testing.T) {
	var r Runner = NewFake("jackstay", nil)
	if _, ok := r.(Preflighter); ok {
		t.Fatal("the fake runner checks its worktree")
	}
	var c Runner = NewClaude("jackstay")
	if _, ok := c.(Preflighter); !ok {
		t.Fatal("Claude's runner does not check its worktree")
	}
}

func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, name, s string) {
	t.Helper()
	mustMkdir(t, filepath.Dir(name))
	if err := os.WriteFile(name, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}
