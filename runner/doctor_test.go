package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The tested range of each agent CLI is its tested version's major.minor
// series.
func TestTestedVersions(t *testing.T) {
	for _, c := range []struct {
		runner, version string
		want            bool
	}{
		{RunnerClaude, "2.1.326", true},
		{RunnerClaude, "2.1.400", true},
		{RunnerClaude, "2.1", true},
		{RunnerClaude, "2.10.1", false},
		{RunnerClaude, "2.2.0", false},
		{RunnerClaude, "1.0.0", false},
		{RunnerCodex, "0.167.0", true},
		{RunnerCodex, "0.167.3", true},
		{RunnerCodex, "0.168.0", false},
		{RunnerCodex, "0.16", false},
	} {
		tv, ok := TestedVersions[c.runner]
		if !ok {
			t.Fatalf("no tested version for %s", c.runner)
		}
		if got := tv.Covers(c.version); got != c.want {
			t.Errorf("%s %s: Covers = %v, want %v", c.runner, c.version, got, c.want)
		}
	}
	if got := TestedVersions[RunnerClaude].String(); got != "2.1.x (tested with 2.1.326)" {
		t.Fatalf("String = %q", got)
	}
}

// ProbeVersion runs the executable it is given, `--version` alone, with
// only the environment it is given, and reads the version.
func TestProbeVersion(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" > " + filepath.Join(dir, "args") + "\n" +
		"cat > " + filepath.Join(dir, "stdin") + "\n" +
		"/usr/bin/env > " + filepath.Join(dir, "env") + "\n" +
		"printf 'codex-cli 0.167.0\\n'\n"
	exe := filepath.Join(dir, "codex")
	if err := os.WriteFile(exe, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENAI_API_KEY", "planted")
	p, err := ProbeVersion(context.Background(), RunnerCodex, exe, []string{"PATH=/usr/bin:/bin", "HOME=" + dir})
	if err != nil {
		t.Fatal(err)
	}
	if want := (Probe{Path: exe, Version: "0.167.0", Installed: true}); p != want {
		t.Fatalf("ProbeVersion = %+v, want %+v", p, want)
	}
	if args, _ := os.ReadFile(filepath.Join(dir, "args")); string(args) != "--version\n" {
		t.Fatalf("run with %q", args)
	}
	if in, _ := os.ReadFile(filepath.Join(dir, "stdin")); len(in) != 0 {
		t.Fatalf("stdin held %q", in)
	}
	env, _ := os.ReadFile(filepath.Join(dir, "env"))
	if strings.Contains(string(env), "OPENAI") {
		t.Fatalf("the probe saw the caller's environment:\n%s", env)
	}
}

// CheckTree is a runner's worktree check run on a checkout: its own .git
// directory is skipped, and so is whatever keep leaves out (what is not
// committed, for doctor); anything else is checked as at launch.
func TestCheckTree(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git", "objects"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(root, "src"), 0o755)
	os.WriteFile(filepath.Join(root, "src", "a.go"), nil, 0o644)
	all := func(string) bool { return true }
	if err := CheckTree(RunnerClaude, root, all); err != nil {
		t.Fatalf("a clean checkout: %v", err)
	}
	// An untracked .claude (a person's local settings) is not in a run's
	// worktree.
	os.MkdirAll(filepath.Join(root, ".claude"), 0o755)
	os.WriteFile(filepath.Join(root, ".claude", "settings.local.json"), nil, 0o644)
	tracked := func(rel string) bool { return !strings.HasPrefix(rel, ".claude") }
	if err := CheckTree(RunnerClaude, root, tracked); err != nil {
		t.Fatalf("an untracked .claude: %v", err)
	}
	if err := CheckTree(RunnerClaude, root, all); err == nil || !strings.Contains(err.Error(), ".claude") {
		t.Fatalf("a tracked .claude: %v", err)
	}
	if err := CheckTree(RunnerCodex, root, all); err != nil {
		t.Fatalf("codex and a .claude: %v", err)
	}
	os.MkdirAll(filepath.Join(root, "docs", ".agents"), 0o755)
	if err := CheckTree(RunnerCodex, root, all); err == nil || !strings.Contains(err.Error(), ".agents") {
		t.Fatalf("a nested .agents: %v", err)
	}
	os.RemoveAll(filepath.Join(root, "docs"))
	if err := os.Symlink("/etc", filepath.Join(root, "src", "out")); err != nil {
		t.Fatal(err)
	}
	if err := CheckTree(RunnerCodex, root, all); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("a link out of the checkout: %v", err)
	}
	if err := CheckTree("fake", root, all); err != nil {
		t.Fatalf("the fake runner checks nothing: %v", err)
	}
}
