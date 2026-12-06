package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Claude's project settings (.claude/settings.json and settings.local.json
// in the worktree) would be loaded with the settings jackstay gives it, and
// could undo them (hooks, permission rules, the sandbox). An attempt whose
// worktree holds one, or whose .claude is a link, is refused before launch.
func TestClaudePreflight(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, wt string)
		want  string // empty: no error
	}{
		{"no .claude", func(*testing.T, string) {}, ""},
		{"a .claude without settings", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, ".claude", "commands", "x.md"), "x")
			mustWrite(t, filepath.Join(wt, "CLAUDE.md"), "x")
		}, ""},
		{"settings.json", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, ".claude", "settings.json"), `{"hooks":{}}`)
		}, ".claude/settings.json"},
		{"settings.local.json", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, ".claude", "settings.local.json"), `{}`)
		}, ".claude/settings.local.json"},
		{"settings.json a directory", func(t *testing.T, wt string) {
			if err := os.MkdirAll(filepath.Join(wt, ".claude", "settings.json"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, ".claude/settings.json"},
		{"settings.json a dangling link", func(t *testing.T, wt string) {
			mustMkdir(t, filepath.Join(wt, ".claude"))
			if err := os.Symlink(filepath.Join(wt, "nowhere"), filepath.Join(wt, ".claude", "settings.json")); err != nil {
				t.Fatal(err)
			}
		}, ".claude/settings.json"},
		{".claude a link", func(t *testing.T, wt string) {
			other := t.TempDir()
			if err := os.Symlink(other, filepath.Join(wt, ".claude")); err != nil {
				t.Fatal(err)
			}
		}, "link"},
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
