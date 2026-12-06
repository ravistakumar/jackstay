package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/id"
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

// A run uses an agent's runner when its CLI (claude, codex) is on the PATH
// it captured, else the agent's fallback if that can run.
func TestChooseRunners(t *testing.T) {
	withClaude, plainClaude := binWith(t, "claude")
	withCodex, plainCodex := binWith(t, "codex")
	both := withCodex + string(os.PathListSeparator) + withClaude
	empty, home := t.TempDir(), t.TempDir()
	inData := filepath.Join(home, "worktrees", "run_x")
	mustMkdirT(t, inData)
	os.WriteFile(filepath.Join(inData, "claude"), []byte("#!/bin/sh\n"), 0o755)
	// A link in a PATH directory outside the data directory that leads
	// into it.
	linkDir := t.TempDir()
	os.Symlink(filepath.Join(inData, "claude"), filepath.Join(linkDir, "claude"))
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
		{"claude missing, codex fallback missing", "claude", "codex", empty,
			`agent "rev": runner "claude" is not installed (no claude on the PATH jackstay run captured), and its fallback "codex" is not installed (no codex on the PATH jackstay run captured)`},
		{"claude missing, codex fallback", "claude", "codex", withCodex, "codex"},
		{"codex installed", "codex", "", withCodex, "codex"},
		{"codex installed, claude too", "codex", "claude", both, "codex"},
		{"codex not installed", "codex", "", withClaude, `agent "rev": runner "codex" is not installed (no codex on the PATH jackstay run captured)`},
		{"codex not executable", "codex", "", plainCodex, `runner "codex" is not installed`},
		{"codex missing, claude fallback", "codex", "claude", withClaude, "claude"},
		{"codex not executable, claude fallback", "codex", "claude", plainCodex + string(os.PathListSeparator) + withClaude, "claude"},
		{"codex missing, claude fallback missing", "codex", "claude", empty,
			`agent "rev": runner "codex" is not installed (no codex on the PATH jackstay run captured), and its fallback "claude" is not installed (no claude on the PATH jackstay run captured)`},
		{"claude in the data directory skipped", "claude", "", inData + ":" + withClaude, "claude"},
		{"claude only in the data directory", "claude", "", inData, `runner "claude" is not installed`},
		{"claude a link into the data directory", "claude", "", linkDir, `runner "claude" is not installed`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.path == "." {
				t.Chdir(withClaude)
			}
			got, paths, err := chooseRunners(wf(t, tc.runner, tc.fallback), tc.path, "", home)
			if strings.Contains(tc.want, " ") {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("chooseRunners = %v, %v; want an error with %q", got, err, tc.want)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, map[string]string{"rev": tc.want}) {
				t.Fatalf("chooseRunners = %v, %v; want %s", got, err, tc.want)
			}
			// The executable is resolved once, to the real path of the
			// first absolute match outside the data directory; the fake
			// runner has none.
			wantPaths := map[string]string(nil)
			switch tc.want {
			case "claude":
				wantPaths = map[string]string{"claude": realPath(t, filepath.Join(withClaude, "claude"))}
			case "codex":
				wantPaths = map[string]string{"codex": realPath(t, filepath.Join(withCodex, "codex"))}
			}
			if !reflect.DeepEqual(paths, wantPaths) {
				t.Fatalf("paths %v, want %v", paths, wantPaths)
			}
		})
	}
}

// realPath is p with its links resolved.
func realPath(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func mustMkdirT(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

// A run's captured PATH keeps only its absolute entries (an empty or
// relative one would be looked up from the agent's worktree), and the
// claude it resolved is journaled in run.created runner_paths.
func TestPrepareCreateClaude(t *testing.T) {
	home := newHome(t, true)
	repo, _ := initRepo(t)
	bin, _ := binWith(t, "claude")
	wf := strings.Replace(wfAgent, `"codex"`, `"claude"`, 1)
	path := strings.Join([]string{".", "", "rel/bin", bin, "/usr/bin"}, string(os.PathListSeparator))
	args := CreateArgs{Repo: repo, Intent: "x", Workflow: []byte(wf), Env: CreateEnv{Vars: map[string]string{"PATH": path}}}
	cmdID := id.New("cmd")
	out, err := prepareCreate(home, blob.New(home), cmdID, mustJSON(args), true)
	if err != nil {
		t.Fatal(err)
	}
	var rc engine.RunCreated
	if err := json.Unmarshal(out, &rc); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rc.Runners, map[string]string{"rev": "claude"}) ||
		!reflect.DeepEqual(rc.RunnerPaths, map[string]string{"claude": realPath(t, filepath.Join(bin, "claude"))}) {
		t.Fatalf("runners %v, paths %v", rc.Runners, rc.RunnerPaths)
	}
	run, _ := engine.RunIDFor(cmdID)
	var env map[string]string
	b, err := os.ReadFile(filepath.Join(home, "runs", run, "env.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &env); err != nil || env["PATH"] != bin+string(os.PathListSeparator)+"/usr/bin" {
		t.Fatalf("env.json PATH %q, %v", env["PATH"], err)
	}
}

// The codex a run resolved is journaled in run.created runner_paths, as
// claude is.
func TestPrepareCreateCodex(t *testing.T) {
	home := newHome(t, true)
	repo, _ := initRepo(t)
	bin, _ := binWith(t, "codex")
	path := strings.Join([]string{".", bin, "/usr/bin"}, string(os.PathListSeparator))
	args := CreateArgs{Repo: repo, Intent: "x", Workflow: []byte(wfAgent), Env: CreateEnv{Vars: map[string]string{"PATH": path}}}
	out, err := prepareCreate(home, blob.New(home), id.New("cmd"), mustJSON(args), true)
	if err != nil {
		t.Fatal(err)
	}
	var rc engine.RunCreated
	if err := json.Unmarshal(out, &rc); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rc.Runners, map[string]string{"rev": "codex"}) ||
		!reflect.DeepEqual(rc.RunnerPaths, map[string]string{"codex": realPath(t, filepath.Join(bin, "codex"))}) {
		t.Fatalf("runners %v, paths %v", rc.Runners, rc.RunnerPaths)
	}
}

// A run launches the agent CLI by its real path, and refuses one that an
// agent could replace: whose named path, a link on the way to it, or real
// path lies in the run's TMPDIR or the data directory. The refusal names
// the directory and is not a reason to fall back.
func TestChooseRunnersRealPathAndExposure(t *testing.T) {
	home, tmp := t.TempDir(), t.TempDir()
	realTmp, _ := filepath.EvalSymlinks(tmp)
	installed, _ := binWith(t, "claude")
	realInstalled, _ := filepath.EvalSymlinks(filepath.Join(installed, "claude"))
	// A version manager's link: bin/claude -> <installed>/claude.
	linked := t.TempDir()
	os.Symlink(filepath.Join(installed, "claude"), filepath.Join(linked, "claude"))
	// One kept in the run's TMPDIR.
	inTmp := filepath.Join(tmp, "bin")
	mustMkdirT(t, inTmp)
	os.WriteFile(filepath.Join(inTmp, "claude"), []byte("#!/bin/sh\n"), 0o755)
	// A per-shell link under TMPDIR on the way: hop/claude -> <tmp>/shell/claude -> <installed>/claude.
	mustMkdirT(t, filepath.Join(tmp, "shell"))
	os.Symlink(filepath.Join(installed, "claude"), filepath.Join(tmp, "shell", "claude"))
	hop := t.TempDir()
	os.Symlink(filepath.Join(tmp, "shell", "claude"), filepath.Join(hop, "claude"))
	wf := func(t *testing.T) *workflow.Workflow {
		w, err := workflow.Parse("workflow", []byte(`{"version": 1, "agents": {"rev": {"runner": "claude", "fallback": "codex"}},
  "stages": [{"id": "review", "type": "agent", "agent": "rev", "access": "read", "prompt": "builtin:review"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	withCodex, _ := binWith(t, "codex")
	for _, tc := range []struct {
		name, path string
		want       string // the path journaled, or the error's text
	}{
		{"a plain file", installed, realInstalled},
		{"a link, launched by its real path", linked, realInstalled},
		{"in the run's TMPDIR", inTmp + ":" + withCodex, "claude " + filepath.Join(inTmp, "claude") + " lies in " + tmp},
		{"through a link in the run's TMPDIR", hop + ":" + withCodex, "is reached through " + filepath.Join(realTmp, "shell", "claude") + ", which lies in " + realTmp},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, paths, err := chooseRunners(wf(t), tc.path, tmp, home)
			if !strings.HasPrefix(tc.want, "/") {
				if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), `agent "rev": runner "claude"`) {
					t.Fatalf("chooseRunners = %v, %v; want an error with %q", paths, err, tc.want)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(paths, map[string]string{"claude": tc.want}) {
				t.Fatalf("chooseRunners = %v, %v; want %s", paths, err, tc.want)
			}
		})
	}
}
