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
	"github.com/ravistakumar/jackstay/runner"
	"github.com/ravistakumar/jackstay/workflow"
)

// Bounds on the files a run.create carries, as the CLI keeps them.
const (
	// MaxCreateFile is the largest prompt or script.
	MaxCreateFile = 256 << 10
	// MaxCreateFiles is the most all of them may hold together.
	MaxCreateFiles = 512 << 10
)

// runnerBins names the CLI each runner starts: the runners a run can use
// besides the fake one, which jackstay itself runs.
var runnerBins = map[string]string{workflow.RunnerClaude: "claude", workflow.RunnerCodex: "codex"}

// runnerProblem says why runner cannot run, or "" when it can, with the
// executable it runs ("" for the fake runner). path is the run's PATH and
// home the data directory.
func runnerProblem(runner, path, home string) (problem, exe string) {
	if runner == workflow.RunnerFake {
		return "", ""
	}
	bin, ok := runnerBins[runner]
	if !ok {
		return "is not supported", ""
	}
	if exe = findExecutable(bin, path, home); exe == "" {
		return "is not installed (no " + bin + " on the PATH jackstay run captured)", ""
	}
	return "", exe
}

// RunnerProblem is the rule run.create applies to a runner, for `jackstay
// doctor`: why runner cannot run with the PATH path and the data directory
// home, or "" and the executable it would launch ("" for the fake runner).
// Only absolute PATH directories count, and an executable inside home is
// skipped.
func RunnerProblem(runner, path, home string) (problem, exe string) {
	return runnerProblem(runner, path, home)
}

// findExecutable returns the first regular executable file named name in
// an absolute directory of path, skipping one that is, or leads through a
// link to, a file inside home (where the agents' worktrees are); "" when
// there is none. Relative and empty entries are skipped: they would be
// looked up from the agent's worktree.
func findExecutable(name, path, home string) string {
	realHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		realHome = home
	}
	for _, dir := range filepath.SplitList(path) {
		if !filepath.IsAbs(dir) {
			continue
		}
		exe := filepath.Join(dir, name)
		fi, err := os.Stat(exe)
		if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
			continue
		}
		real, err := filepath.EvalSymlinks(exe)
		if err != nil || within(exe, home) || within(real, home) || within(real, realHome) {
			continue
		}
		return exe
	}
	return ""
}

// within reports whether path is dir or inside it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// absolutePath keeps the absolute entries of a PATH, in order: the PATH a
// run's processes get, so that no command or agent is looked up from its
// working directory, which an agent can write.
func absolutePath(path string) string {
	var keep []string
	for _, dir := range filepath.SplitList(path) {
		if filepath.IsAbs(dir) {
			keep = append(keep, dir)
		}
	}
	return strings.Join(keep, string(os.PathListSeparator))
}

// RunnerExposed checks the agent CLI exe that run.create found for runner
// (RunnerProblem) and returns the path to launch: its real path, links
// resolved. It is an error, naming the directory, when the CLI lies, or is
// reached through a link that lies, where a sandboxed agent may write
// (runner.WritableAreas of tmpdir, the run's TMPDIR, and home, the data
// directory): the agent could replace it, and the next launch, which runs
// outside the sandbox, would run the agent's code with the user's rights.
func RunnerExposed(runnerName, exe, tmpdir, home string) (string, error) {
	bin := runnerBins[runnerName]
	if err := runner.CheckNotExposed(bin, exe, runner.WritableAreas(tmpdir, home)); err != nil {
		return "", fmt.Errorf("%v; install %s outside temporary directories and jackstay's data directory, or put a directory holding one outside them earlier on the PATH you run jackstay run with", err, bin)
	}
	real, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return "", fmt.Errorf("%s %s: %v", bin, exe, err)
	}
	return real, nil
}

// chooseRunners picks the runner of each agent an agent stage of wf uses:
// its runner if it can run with path (the PATH the run captured), else its
// fallback if that can. An agent with neither makes the run.create
// invalid, as does a chosen CLI an agent could replace (RunnerExposed,
// with tmpdir the run's TMPDIR): that is not a reason to fall back. paths
// holds the real path of each chosen runner's executable that has one.
func chooseRunners(wf *workflow.Workflow, path, tmpdir, home string) (runners, paths map[string]string, err error) {
	for _, s := range wf.Stages {
		if s.Type != workflow.TypeAgent {
			continue
		}
		if _, done := runners[s.Agent]; done {
			continue
		}
		a := wf.Agents[s.Agent]
		chosen := a.Runner
		why, exe := runnerProblem(a.Runner, path, home)
		switch {
		case why == "":
		case a.Fallback != "":
			fwhy, fexe := runnerProblem(a.Fallback, path, home)
			if fwhy != "" {
				return nil, nil, invalidf("the workflow: agent %q: runner %q %s, and its fallback %q %s", s.Agent, a.Runner, why, a.Fallback, fwhy)
			}
			chosen, exe = a.Fallback, fexe
		default:
			return nil, nil, invalidf("the workflow: agent %q: runner %q %s", s.Agent, a.Runner, why)
		}
		if runners == nil {
			runners = map[string]string{}
		}
		runners[s.Agent] = chosen
		if exe != "" {
			if exe, err = RunnerExposed(chosen, exe, tmpdir, home); err != nil {
				return nil, nil, invalidf("the workflow: agent %q: runner %q: %v", s.Agent, chosen, err)
			}
			if paths == nil {
				paths = map[string]string{}
			}
			paths[chosen] = exe
		}
	}
	return runners, paths, nil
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
