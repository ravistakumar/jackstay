package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// standInClaude puts a script named claude in a new directory, which
// becomes the whole PATH: it records its arguments and environment and
// prints out. The real claude is never on that PATH.
func standInClaude(t *testing.T, out string) (dir string) {
	t.Helper()
	dir = t.TempDir()
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" > " + filepath.Join(dir, "args") + "\n" +
		"/usr/bin/env > " + filepath.Join(dir, "env") + "\n" +
		"printf '" + out + "'\n"
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return dir
}

// Probe finds claude on PATH and runs `claude --version` alone, with the
// reduced environment: no CLAUDE_* or ANTHROPIC_* variable of jackstay's
// own environment reaches it.
func TestClaudeProbe(t *testing.T) {
	dir := standInClaude(t, `2.1.326 (Claude Code)\n`)
	t.Setenv("ANTHROPIC_API_KEY", "planted")
	t.Setenv("CLAUDE_CODE_ENTRYPOINT", "planted")
	t.Setenv("CLAUDECODE", "1")
	p, err := NewClaude("/bin/jackstay").Probe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := Probe{Path: filepath.Join(dir, "claude"), Version: "2.1.326", Installed: true}
	if p != want {
		t.Fatalf("Probe = %+v, want %+v", p, want)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	if string(args) != "--version\n" {
		t.Fatalf("claude was run with %q", args)
	}
	env, _ := os.ReadFile(filepath.Join(dir, "env"))
	for _, l := range strings.Split(string(env), "\n") {
		if strings.HasPrefix(l, "CLAUDE") || strings.HasPrefix(l, "ANTHROPIC") {
			t.Fatalf("claude --version saw %s", l)
		}
	}
	if !strings.Contains(string(env), "PATH="+dir) {
		t.Fatalf("PATH not passed:\n%s", env)
	}
}

// Without claude on PATH the probe says so, without an error.
func TestClaudeProbeNotInstalled(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	p, err := NewClaude("/bin/jackstay").Probe(context.Background())
	if err != nil || p.Installed {
		t.Fatalf("Probe = %+v, %v", p, err)
	}
}

// A claude whose --version fails or prints nothing readable is an error,
// with the path found.
func TestClaudeProbeBadVersion(t *testing.T) {
	standInClaude(t, `\n`)
	p, err := NewClaude("/bin/jackstay").Probe(context.Background())
	if err == nil || !p.Installed || p.Path == "" {
		t.Fatalf("Probe = %+v, %v", p, err)
	}
}
