package standin

import (
	"os"
	"path/filepath"
	"testing"
)

// A directory that holds an agent CLI beside git is left out of the PATH,
// but what else it holds stays reachable through a directory of links that
// has no agent CLI: git is still found, and no claude or codex is.
func TestPathWithoutAgentsKeepsGit(t *testing.T) {
	both, other := t.TempDir(), t.TempDir()
	for _, name := range []string{"claude", "git", "codex"} {
		if err := os.WriteFile(filepath.Join(both, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(other, "make"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", both+string(os.PathListSeparator)+other)
	path := PathWithoutAgents()
	find := func(name string) string {
		for _, dir := range filepath.SplitList(path) {
			if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
				return filepath.Join(dir, name)
			}
		}
		return ""
	}
	for _, name := range []string{"claude", "codex"} {
		if p := find(name); p != "" {
			t.Errorf("%s is on the PATH at %s", name, p)
		}
	}
	g := find("git")
	if g == "" {
		t.Fatalf("git is not on %s", path)
	}
	if real, err := filepath.EvalSymlinks(g); err != nil || real != filepath.Join(both, "git") {
		if r2, _ := filepath.EvalSymlinks(filepath.Join(both, "git")); real != r2 {
			t.Errorf("git at %s leads to %s (%v)", g, real, err)
		}
	}
	if find("make") != filepath.Join(other, "make") {
		t.Errorf("make is not found in its own directory on %s", path)
	}
}
