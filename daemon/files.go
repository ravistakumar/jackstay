package daemon

import (
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/workflow"
)

// Bounds on the files a run.create carries, as the CLI keeps them.
const (
	// MaxCreateFile is the largest prompt or script.
	MaxCreateFile = 256 << 10
	// MaxCreateFiles is the most all of them may hold together.
	MaxCreateFiles = 512 << 10
)

// supportedRunners are the runners a run can use now. Codex comes with its
// adapter.
var supportedRunners = []string{workflow.RunnerFake, workflow.RunnerClaude}

// runnerProblem says why runner cannot run with path, the PATH the run
// captured: it is not supported yet, or (Claude Code) its binary is not on
// that PATH, which is the one the shim will look it up on. Empty means it
// can run.
func runnerProblem(runner, path string) string {
	switch {
	case !slices.Contains(supportedRunners, runner):
		return "is not supported yet"
	case runner == workflow.RunnerClaude && !onPath(workflow.RunnerClaude, path):
		return "is not installed (no claude on the PATH jackstay run captured)"
	}
	return ""
}

// onPath reports whether an executable regular file named name is in one of
// the absolute directories of path. Relative entries are skipped: the
// shim's working directory is the worktree, not the daemon's.
func onPath(name, path string) bool {
	for _, dir := range filepath.SplitList(path) {
		if !filepath.IsAbs(dir) {
			continue
		}
		fi, err := os.Stat(filepath.Join(dir, name))
		if err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return true
		}
	}
	return false
}

// chooseRunners picks the runner of each agent an agent stage of wf uses:
// its runner if it can run with path (the PATH the run captured), else its
// fallback if that can. An agent with neither makes the run.create
// invalid.
func chooseRunners(wf *workflow.Workflow, path string) (map[string]string, error) {
	var out map[string]string
	for _, s := range wf.Stages {
		if s.Type != workflow.TypeAgent {
			continue
		}
		if _, done := out[s.Agent]; done {
			continue
		}
		a := wf.Agents[s.Agent]
		var chosen string
		why := runnerProblem(a.Runner, path)
		switch {
		case why == "":
			chosen = a.Runner
		case a.Fallback != "":
			fwhy := runnerProblem(a.Fallback, path)
			if fwhy != "" {
				return nil, invalidf("the workflow: agent %q: runner %q %s, and its fallback %q %s", s.Agent, a.Runner, why, a.Fallback, fwhy)
			}
			chosen = a.Fallback
		default:
			return nil, invalidf("the workflow: agent %q: runner %q %s", s.Agent, a.Runner, why)
		}
		if out == nil {
			out = map[string]string{}
		}
		out[s.Agent] = chosen
	}
	return out, nil
}

// checkFiles checks the files a run.create carries against wf: each prompt
// file an agent stage names is there, and every file is such a prompt or a
// *.json directly inside a scripts directory of wf's agents, within the
// size bounds.
func checkFiles(wf *workflow.Workflow, files map[string][]byte) error {
	for _, p := range wf.PromptFiles() {
		if _, ok := files[p]; !ok {
			stage := ""
			for _, s := range wf.Stages {
				if s.Type == workflow.TypeAgent && s.Prompt == p {
					stage = s.ID
					break
				}
			}
			return invalidf("the workflow: stage %q: prompt file %s was not sent", stage, p)
		}
	}
	prompts, dirs := wf.PromptFiles(), wf.ScriptDirs()
	total := 0
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if name == "" || !path.IsAbs("/"+name) || path.Clean(name) != name || strings.HasPrefix(name, "../") || name == ".." ||
			strings.Contains(name, `\`) || strings.HasPrefix(name, workflow.BuiltinPrefix) {
			return invalidf("file %q is not a path under .jackstay/", name)
		}
		dir, base := path.Split(name)
		script := strings.HasSuffix(base, ".json") && slices.Contains(dirs, strings.TrimSuffix(dir, "/"))
		if !slices.Contains(prompts, name) && !script {
			return invalidf("file %s is neither a prompt nor a script the workflow names", name)
		}
		if len(files[name]) > MaxCreateFile {
			return invalidf("file %s is larger than %d KiB", name, MaxCreateFile>>10)
		}
		total += len(files[name])
	}
	if total > MaxCreateFiles {
		return invalidf("the files are larger than %d KiB in all", MaxCreateFiles>>10)
	}
	return nil
}

// storeFiles stores each file, and each built-in prompt wf's agent stages
// use, as a blob, and returns their digests by path ("builtin:<name>" for a
// built-in prompt), or nil if there are none.
func storeFiles(blobs *blob.Store, wf *workflow.Workflow, files map[string][]byte) (map[string]string, error) {
	out := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		typ := "text/plain"
		if strings.HasSuffix(name, ".json") {
			typ = "application/json"
		}
		ref, err := blobs.PutBytes(files[name], typ)
		if err != nil {
			return nil, fmt.Errorf("daemon: run.create: storing %s: %w", name, err)
		}
		out[name] = ref.SHA256
	}
	for _, s := range wf.Stages {
		name, ok := strings.CutPrefix(s.Prompt, workflow.BuiltinPrefix)
		if s.Type != workflow.TypeAgent || !ok {
			continue
		}
		b, ok := workflow.BuiltinPrompt(name)
		if !ok {
			return nil, invalidf("the workflow: stage %q: no built-in prompt %q", s.ID, name)
		}
		ref, err := blobs.PutBytes(b, "text/plain")
		if err != nil {
			return nil, fmt.Errorf("daemon: run.create: storing %s: %w", s.Prompt, err)
		}
		out[s.Prompt] = ref.SHA256
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}
