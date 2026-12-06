package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// probeEnv are the variables an agent's `--version` runs with: the run's
// allow-list (cli's), never jackstay's own CLAUDE_*, ANTHROPIC_*, CODEX_*
// or OPENAI_* ones.
var probeEnv = []string{"PATH", "HOME", "USER", "SHELL", "LANG", "TMPDIR", "TZ"}

// Probe finds claude on PATH and runs `claude --version` with the
// allow-listed environment only (no prompt, no session), within ten
// seconds. Not found is Installed false and no error; found but with a
// version it cannot read is an error. How Claude is logged in is not
// probed (Auth is empty).
func (c *Claude) Probe(ctx context.Context) (Probe, error) {
	// "2.1.326 (Claude Code)"
	return probeVersion(ctx, RunnerClaude, ClaudeBin)
}

// Probe finds codex on PATH and runs `codex --version`, as Claude's Probe
// does for claude. How Codex is logged in is not probed (Auth is empty).
func (c *Codex) Probe(ctx context.Context) (Probe, error) {
	// "codex-cli 0.167.0"
	return probeVersion(ctx, RunnerCodex, CodexBin)
}

// probeVersion finds bin on PATH and runs `bin --version` with the
// allow-listed environment only, within ten seconds. The version is the
// first word of its output that starts with a digit.
func probeVersion(ctx context.Context, runner, bin string) (Probe, error) {
	path, err := exec.LookPath(bin)
	if errors.Is(err, exec.ErrNotFound) {
		return Probe{}, nil
	}
	if err != nil {
		return Probe{}, fmt.Errorf("runner: %s: %w", runner, err)
	}
	p := Probe{Path: path, Installed: true}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.Env = []string{}
	for _, k := range probeEnv {
		if v, ok := os.LookupEnv(k); ok {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "LC_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return p, fmt.Errorf("runner: %s: %s --version: %w", runner, path, err)
	}
	for _, f := range strings.Fields(out.String()) {
		if f[0] >= '0' && f[0] <= '9' {
			p.Version = f
			return p, nil
		}
	}
	return p, fmt.Errorf("runner: %s: %s --version printed %q", runner, path, strings.TrimSpace(out.String()))
}
