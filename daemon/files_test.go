package daemon

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ravistakumar/jackstay/workflow"
)

// binWith returns a directory holding an executable named name (a script
// that is never run) and one holding a file of that name that is not
// executable.
func binWith(t *testing.T, name string) (exe, plain string) {
	t.Helper()
	exe, plain = t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(exe, name), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plain, name), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	return exe, plain
}

// A run uses Claude Code when claude is on the PATH it captured, else the
// agent's fallback if that can run; Codex is not supported yet.
func TestChooseRunners(t *testing.T) {
	withClaude, plainClaude := binWith(t, "claude")
	empty := t.TempDir()
	wf := func(t *testing.T, runner, fallback string) *workflow.Workflow {
		src := `{"version": 1, "agents": {"rev": {"runner": "` + runner + `"`
		if fallback != "" {
			src += `, "fallback": "` + fallback + `"`
		}
		if fallback == "fake" {
			src += `, "scripts": "fake"`
		}
		src += `}}, "stages": [{"id": "review", "type": "agent", "agent": "rev", "access": "read", "prompt": "builtin:review"}]}`
		w, err := workflow.Parse("workflow", []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	for _, tc := range []struct {
		name, runner, fallback, path string
		want                         string // the runner chosen, or the error's text
	}{
		{"claude installed", "claude", "", withClaude, "claude"},
		{"claude later on PATH", "claude", "codex", empty + string(os.PathListSeparator) + "relative" + string(os.PathListSeparator) + withClaude, "claude"},
		{"claude not installed", "claude", "", empty, `agent "rev": runner "claude" is not installed (no claude on the PATH jackstay run captured)`},
		{"claude not executable", "claude", "", plainClaude, `runner "claude" is not installed`},
		{"claude only on a relative PATH entry", "claude", "", ".", `runner "claude" is not installed`},
		{"no PATH", "claude", "", "", `runner "claude" is not installed`},
		{"claude missing, fake fallback", "claude", "fake", empty, "fake"},
		{"claude missing, codex fallback", "claude", "codex", empty,
			`agent "rev": runner "claude" is not installed (no claude on the PATH jackstay run captured), and its fallback "codex" is not supported yet`},
		{"codex", "codex", "", withClaude, `agent "rev": runner "codex" is not supported yet`},
		{"codex, claude fallback", "codex", "claude", withClaude, "claude"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.path == "." {
				t.Chdir(withClaude)
			}
			got, err := chooseRunners(wf(t, tc.runner, tc.fallback), tc.path)
			if strings.Contains(tc.want, " ") {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("chooseRunners = %v, %v; want an error with %q", got, err, tc.want)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, map[string]string{"rev": tc.want}) {
				t.Fatalf("chooseRunners = %v, %v; want %s", got, err, tc.want)
			}
		})
	}
}
