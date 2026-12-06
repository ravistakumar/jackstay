package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// standInCodex puts a script named codex in a new directory, which becomes
// the whole PATH: it records its arguments and environment and prints out.
// The real codex is never on that PATH.
func standInCodex(t *testing.T, out string) (dir string) {
	t.Helper()
	dir = standInClaude(t, out)
	if err := os.Rename(filepath.Join(dir, "claude"), filepath.Join(dir, "codex")); err != nil {
		t.Fatal(err)
	}
	return dir
}

// Probe finds codex on PATH and runs `codex --version` alone, with the
// reduced environment: no CODEX_*, OPENAI_*, CLAUDE_* or ANTHROPIC_*
// variable of jackstay's own environment reaches it.
func TestCodexProbe(t *testing.T) {
	dir := standInCodex(t, `codex-cli 0.167.0\n`)
	for _, k := range []string{"OPENAI_API_KEY", "CODEX_HOME", "CODEX_API_KEY", "ANTHROPIC_API_KEY", "CLAUDECODE"} {
		t.Setenv(k, "planted")
	}
	p, err := NewCodex("/bin/jackstay").Probe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := Probe{Path: filepath.Join(dir, "codex"), Version: "0.167.0", Installed: true}
	if p != want {
		t.Fatalf("Probe = %+v, want %+v", p, want)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	if string(args) != "--version\n" {
		t.Fatalf("codex was run with %q", args)
	}
	env, _ := os.ReadFile(filepath.Join(dir, "env"))
	for _, l := range strings.Split(string(env), "\n") {
		for _, p := range []string{"CODEX", "OPENAI", "CLAUDE", "ANTHROPIC"} {
			if strings.HasPrefix(l, p) {
				t.Fatalf("codex --version saw %s", l)
			}
		}
	}
	if !strings.Contains(string(env), "PATH="+dir) {
		t.Fatalf("PATH not passed:\n%s", env)
	}
}

// Without codex on PATH the probe says so, without an error.
func TestCodexProbeNotInstalled(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	p, err := NewCodex("/bin/jackstay").Probe(context.Background())
	if err != nil || p.Installed {
		t.Fatalf("Probe = %+v, %v", p, err)
	}
}

// A codex whose --version prints nothing readable is an error, with the
// path found.
func TestCodexProbeBadVersion(t *testing.T) {
	for _, out := range []string{`\n`, `codex-cli\n`} {
		standInCodex(t, out)
		p, err := NewCodex("/bin/jackstay").Probe(context.Background())
		if err == nil || !p.Installed || p.Path == "" {
			t.Fatalf("%s: Probe = %+v, %v", out, p, err)
		}
	}
}
