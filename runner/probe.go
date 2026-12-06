package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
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
// allow-listed environment only (ProbeVersion).
func probeVersion(ctx context.Context, runner, bin string) (Probe, error) {
	path, err := exec.LookPath(bin)
	if errors.Is(err, exec.ErrNotFound) {
		return Probe{}, nil
	}
	if err != nil {
		return Probe{}, fmt.Errorf("runner: %s: %w", runner, err)
	}
	return ProbeVersion(ctx, runner, path, ProbeEnv(os.Environ()))
}

// ProbeEnv returns the variables of environ (KEY=VALUE pairs) an agent's
// `--version` runs with: PATH, HOME, USER, SHELL, LANG, TMPDIR, TZ and
// LC_*, never jackstay's own CLAUDE_*, ANTHROPIC_*, CODEX_* or OPENAI_*
// ones.
func ProbeEnv(environ []string) []string {
	env := []string{}
	for _, kv := range environ {
		k, _, ok := strings.Cut(kv, "=")
		if ok && (slices.Contains(probeEnv, k) || strings.HasPrefix(k, "LC_")) {
			env = append(env, kv)
		}
	}
	return env
}

// ProbeVersion runs the agent CLI at path (an absolute path, found by the
// caller) as `path --version` and nothing else: no prompt (stdin is
// empty), no session, with only env for its environment, within ten
// seconds. The version is the first word of its output that starts with a
// digit; output with none is an error. It is how `jackstay doctor` reads
// an agent's version without starting a session.
func ProbeVersion(ctx context.Context, runner, path string, env []string) (Probe, error) {
	p := Probe{Path: path, Installed: true}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.Env = slices.Clone(env)
	if cmd.Env == nil {
		cmd.Env = []string{}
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

// TestedVersion is the range of an agent CLI's versions jackstay expects
// to work: the major.minor Series of Tested, the version it was tested
// against (design appendix G). Agent CLIs change their flags and streams
// between minor versions, so `jackstay doctor` warns outside the series.
type TestedVersion struct {
	Series string `json:"series"`
	Tested string `json:"tested"`
}

// TestedVersions are the tested ranges, by runner name.
var TestedVersions = map[string]TestedVersion{
	RunnerClaude: {Series: "2.1", Tested: "2.1.326"},
	RunnerCodex:  {Series: "0.167", Tested: "0.167.0"},
}

// Covers reports whether version v is in the series.
func (t TestedVersion) Covers(v string) bool {
	return v == t.Series || strings.HasPrefix(v, t.Series+".")
}

// String shows the range as "2.1.x (tested with 2.1.326)".
func (t TestedVersion) String() string {
	return t.Series + ".x (tested with " + t.Tested + ")"
}
