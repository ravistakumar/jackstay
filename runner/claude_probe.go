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

// probeEnv are the variables `claude --version` runs with: the run's
// allow-list (cli's), never jackstay's CLAUDE_* or ANTHROPIC_* ones.
var probeEnv = []string{"PATH", "HOME", "USER", "SHELL", "LANG", "TMPDIR", "TZ"}

// Probe finds claude on PATH and runs `claude --version` with the
// allow-listed environment only (no prompt, no session), within ten
// seconds. Not found is Installed false and no error; found but with a
// version it cannot read is an error. How Claude is logged in is not
// probed (Auth is empty).
func (c *Claude) Probe(ctx context.Context) (Probe, error) {
	path, err := exec.LookPath(ClaudeBin)
	if errors.Is(err, exec.ErrNotFound) {
		return Probe{}, nil
	}
	if err != nil {
		return Probe{}, fmt.Errorf("runner: claude: %w", err)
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
		return p, fmt.Errorf("runner: claude: %s --version: %w", path, err)
	}
	// "2.1.326 (Claude Code)"
	f := strings.Fields(out.String())
	if len(f) == 0 || !strings.ContainsAny(f[0], "0123456789") {
		return p, fmt.Errorf("runner: claude: %s --version printed %q", path, strings.TrimSpace(out.String()))
	}
	p.Version = f[0]
	return p, nil
}
