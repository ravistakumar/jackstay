package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Codex reads project configuration, hooks, rules, agents and skills from
// .codex and skills and plugin marketplaces from .agents. Either name
// anywhere in the worktree, whatever its case, is refused before every
// launch, by the walk Claude's Preflight uses, as is a link that could
// lead to one. AGENTS.md is what the repository tells the agent, and
// stays.
func TestCodexPreflight(t *testing.T) {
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
		{"nothing of Codex's", func(*testing.T, string) {}, ""},
		{"AGENTS.md and other files", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, "AGENTS.md"), "x")
			mustWrite(t, filepath.Join(wt, "sub", "AGENTS.override.md"), "x")
			mustWrite(t, filepath.Join(wt, "docs", "codex", "agents.md"), "x")
			mustWrite(t, filepath.Join(wt, ".codex-notes"), "x")
		}, ""},
		// Claude's directory is Claude's runner's to refuse.
		{"a .claude", func(t *testing.T, wt string) { mustMkdir(t, filepath.Join(wt, ".claude")) }, ""},
		{"an empty .codex", func(t *testing.T, wt string) { mustMkdir(t, filepath.Join(wt, ".codex")) }, ".codex"},
		{"config.toml", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, ".codex", "config.toml"), `sandbox_mode = "danger-full-access"`)
		}, ".codex"},
		{"hooks", func(t *testing.T, wt string) { mustWrite(t, filepath.Join(wt, ".codex", "hooks.json"), `{}`) }, ".codex"},
		{"rules", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, ".codex", "rules", "default.rules"), "x")
		}, ".codex"},
		{"a file named .codex", func(t *testing.T, wt string) { mustWrite(t, filepath.Join(wt, ".codex"), "x") }, ".codex"},
		{"a case variant", func(t *testing.T, wt string) { mustMkdir(t, filepath.Join(wt, ".Codex")) }, ".Codex"},
		{"skills in .agents", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, ".agents", "skills", "x", "SKILL.md"), "x")
		}, ".agents"},
		{"a plugin marketplace in .agents", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, ".agents", "plugins", "marketplace.json"), "{}")
		}, ".agents"},
		{"a nested .AGENTS", func(t *testing.T, wt string) {
			mustMkdir(t, filepath.Join(wt, "pkg", ".AGENTS", "skills"))
		}, filepath.Join("pkg", ".AGENTS")},
		{"a nested .codex", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, "src", "deep", ".codex", "config.toml"), "x")
		}, filepath.Join("src", "deep", ".codex")},
		{".codex a dangling link", link("/nowhere", ".codex"), ".codex"},
		{"a link to .codex", link(".codex", "x"), "x"},
		{"a link into an .agents elsewhere", link("/elsewhere/.Agents/skills", "s"), "s"},
		{"a link elsewhere", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, "README.md"), "x")
			link("README.md", "x")(t, wt)
		}, ""},
		{"a link to a directory outside that holds a .codex", func(t *testing.T, wt string) {
			outside := t.TempDir()
			mustMkdir(t, filepath.Join(outside, ".codex"))
			link(outside, "vendor")(t, wt)
		}, "outside the worktree"},
		{"a dangling link", link("missing/file", "m"), "cannot be resolved"},
		{"a link to the gitfile", link(".git", "g"), "the worktree's .git"},
		{"the worktree's .git a directory", func(t *testing.T, wt string) {
			mustRemove(t, filepath.Join(wt, ".git"))
			mustMkdir(t, filepath.Join(wt, ".git", "objects"))
		}, "linked worktree"},
		{"a .codex inside a nested .git", func(t *testing.T, wt string) {
			mustMkdir(t, filepath.Join(wt, "sub", ".git", ".codex"))
		}, filepath.Join("sub", ".git", ".codex")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wt := gitfileWorktree(t)
			tc.setup(t, wt)
			turn := codexTurn()
			turn.Workdir = wt
			err := NewCodex("/opt/jackstay/bin/jackstay").Preflight(turn)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("Preflight: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "runner: codex:")):
				t.Fatalf("Preflight: %v, want an error naming %s", err, tc.want)
			}
		})
	}
}

// A worktree that is itself a link is refused, and Codex's runner is a
// whole Runner that checks its worktree.
func TestCodexPreflightWorktreeLink(t *testing.T) {
	wt := filepath.Join(t.TempDir(), "wt")
	if err := os.Symlink(t.TempDir(), wt); err != nil {
		t.Fatal(err)
	}
	turn := codexTurn()
	turn.Workdir = wt
	var r Runner = NewCodex("jackstay")
	if err := r.(Preflighter).Preflight(turn); err == nil || !strings.Contains(err.Error(), "link") {
		t.Fatalf("Preflight: %v", err)
	}
}
