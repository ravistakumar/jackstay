package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ravistakumar/jackstay/daemon"
	"github.com/ravistakumar/jackstay/internal/fsread"
	"github.com/ravistakumar/jackstay/internal/gitws"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/internal/scrub"
	"github.com/ravistakumar/jackstay/runner"
	"github.com/ravistakumar/jackstay/workflow"
)

// The statuses of a doctor line. Only fail changes doctor's exit status.
const (
	doctorOK   = "ok"
	doctorWarn = "warn"
	doctorFail = "fail"
	doctorInfo = "info"
)

// doctorCheck is one line of `jackstay doctor`.
type doctorCheck struct {
	// Name is what the line is about: "git", "data dir", "claude",
	// "agent builder", "worktree (claude)".
	Name string `json:"name"`
	// Status is ok, warn, fail or info.
	Status string `json:"status"`
	Detail string `json:"detail"`
	// Fix says what to do about a warn or a fail.
	Fix string `json:"fix,omitempty"`
	// Path and Version are an agent CLI's executable and version.
	Path    string `json:"path,omitempty"`
	Version string `json:"version,omitempty"`
	// Tested is an agent CLI's tested range.
	Tested *runner.TestedVersion `json:"tested,omitempty"`
}

// doctorRunners are the agent CLIs doctor looks for, in its order.
var doctorRunners = []string{workflow.RunnerClaude, workflow.RunnerCodex}

// doctorCmd is `jackstay doctor`: it checks the setup and reports each
// check as a line, ok, warn, fail or info, with a fix for what is not ok.
// It only reads: it never starts the daemon, sends no command, and runs
// each agent CLI with `--version` alone (no prompt, so no session; logins
// are not checked, since that would start one). It exits 1 when a line
// fails, else 0.
func doctorCmd(c *cmd, args []string) int {
	fs := c.flags()
	asJSON := fs.Bool("json", false, "")
	if pos, err := c.parse(fs, args); err != nil || len(pos) != 0 {
		return c.usage("%v", orExtra(err, pos))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	d := &doctor{c: c, ctx: ctx, path: c.env.Getenv("PATH")}
	d.jackstay()
	d.git()
	d.dataDir()
	d.runners()
	d.repo()
	d.homeSecrets()

	failed := slices.ContainsFunc(d.checks, func(k doctorCheck) bool { return k.Status == doctorFail })
	if *asJSON {
		// The same filter as the text: a reader that decodes the JSON and
		// prints a field gets no control sequence from daemon.err or an
		// agent's --version.
		out := make([]doctorCheck, len(d.checks))
		for i, k := range d.checks {
			k.Detail, k.Fix, k.Path, k.Version = visibleString(k.Detail), visibleString(k.Fix), visibleString(k.Path), visibleString(k.Version)
			out[i] = k
		}
		b, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return c.fail("%v", err)
		}
		c.write(append(b, '\n'))
	} else {
		// What doctor shows comes from files (daemon.err) and programs (an
		// agent's --version), so its control characters are made visible
		// whether or not stdout is a terminal.
		for _, k := range d.checks {
			c.env.Stdout.Write(visible(fmt.Appendf(nil, "%-4s  %-17s  %s\n", k.Status, k.Name, oneLine(k.Detail))))
			if k.Fix != "" {
				c.env.Stdout.Write(visible(fmt.Appendf(nil, "      fix: %s\n", oneLine(k.Fix))))
			}
		}
	}
	if failed {
		return ExitError
	}
	return ExitOK
}

// doctor collects the lines of one `jackstay doctor`.
type doctor struct {
	c      *cmd
	ctx    context.Context
	path   string // the PATH a run would capture
	checks []doctorCheck
	// installed maps each agent CLI found to its executable.
	installed map[string]string
	// used are the runners the repository's workflow would run, in order.
	used []string
}

func (d *doctor) add(k doctorCheck) { d.checks = append(d.checks, k) }

func (d *doctor) jackstay() {
	v := d.c.env.Version
	if v == "" {
		v = "(version unknown)"
	}
	d.add(doctorCheck{Name: "jackstay", Status: doctorOK,
		Detail: fmt.Sprintf("jackstay %s (%s %s/%s)", v, runtime.Version(), runtime.GOOS, runtime.GOARCH)})
}

func (d *doctor) git() {
	major, minor, err := gitws.Version(d.ctx)
	switch {
	case err != nil:
		d.add(doctorCheck{Name: "git", Status: doctorFail, Detail: fmt.Sprintf("cannot run git: %v", err),
			Fix: "install git 2.40 or later and put it on PATH"})
	case gitws.CheckVersion(d.ctx) != nil:
		d.add(doctorCheck{Name: "git", Status: doctorFail, Detail: fmt.Sprintf("git %d.%d is too old: 2.40 or later is needed", major, minor),
			Fix: "install git 2.40 or later (the first with GIT_ATTR_SOURCE, which gates rely on)"})
	default:
		d.add(doctorCheck{Name: "git", Status: doctorOK, Detail: fmt.Sprintf("git %d.%d (2.40 or later is needed)", major, minor)})
	}
}

// dataDir reports the data directory: where it is, whether it can be
// written, whether it is in the OS temp directory, and the daemon's state.
func (d *doctor) dataDir() {
	home := d.c.env.Home
	if abs, err := filepath.Abs(home); err == nil {
		home = abs
	}
	fi, err := os.Stat(home)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		parent := nearestDir(home)
		if parent == "" || syscall.Access(parent, 2|1) != nil { // W_OK|X_OK
			d.add(doctorCheck{Name: "data dir", Status: doctorFail, Detail: fmt.Sprintf("%s does not exist, and %s cannot be written to make it", home, parent),
				Fix: "set JACKSTAY_HOME to a directory you can write"})
			return
		}
		d.add(doctorCheck{Name: "data dir", Status: doctorOK, Detail: home + " does not exist yet; the first command makes it"})
	case err != nil:
		d.add(doctorCheck{Name: "data dir", Status: doctorFail, Detail: fmt.Sprintf("%s: %v", home, err), Fix: "set JACKSTAY_HOME to a directory you can write"})
		return
	case !fi.IsDir():
		d.add(doctorCheck{Name: "data dir", Status: doctorFail, Detail: home + " is not a directory", Fix: "set JACKSTAY_HOME to a directory you can write"})
		return
	case syscall.Access(home, 2|1) != nil:
		d.add(doctorCheck{Name: "data dir", Status: doctorFail, Detail: home + " cannot be written", Fix: "make it writable by you, or set JACKSTAY_HOME to a directory you can write"})
		return
	default:
		d.add(doctorCheck{Name: "data dir", Status: doctorOK, Detail: home + " (writable)"})
	}
	if tmp := inTempDir(home); tmp != "" {
		d.add(doctorCheck{Name: "data dir location", Status: doctorWarn,
			Detail: fmt.Sprintf("%s is inside the OS temp directory %s, which the OS may empty and agent sandboxes may write", home, tmp),
			Fix:    "set JACKSTAY_HOME to a directory outside it, such as ~/.jackstay (the default)"})
	}
	held, info, err := journal.ProbeLock(home)
	switch {
	case err != nil:
		d.add(doctorCheck{Name: "daemon", Status: doctorWarn, Detail: fmt.Sprintf("cannot tell whether it runs: %v", err)})
	case held:
		d.add(doctorCheck{Name: "daemon", Status: doctorOK, Detail: fmt.Sprintf("running (pid %d, version %s)", info.PID, info.Version)})
	default:
		d.add(doctorCheck{Name: "daemon", Status: doctorOK, Detail: "not running (any command that needs it starts it)"})
	}
	if _, err := os.Lstat(filepath.Join(home, StoppedFile)); err == nil {
		d.add(doctorCheck{Name: "daemon stopped", Status: doctorInfo,
			Detail: "stopped by jackstay down: shims do not restart it, and the next command that needs it starts it"})
	}
	if b, err := fsread.Read(filepath.Join(home, daemon.ErrFile), 4096); err == nil {
		d.add(doctorCheck{Name: "daemon.err", Status: doctorWarn,
			Detail: "the last daemon start failed: " + strings.TrimSpace(string(b)),
			Fix:    "fix the cause, then run jackstay up (shims do not restart the daemon until a command clears daemon.err)"})
	}
}

// nearestDir returns the nearest directory at or above p that exists, or
// "".
func nearestDir(p string) string {
	for dir := filepath.Dir(p); ; dir = filepath.Dir(dir) {
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			return dir
		}
		if dir == filepath.Dir(dir) {
			return ""
		}
	}
}

// inTempDir returns the OS temp directory home is inside, or "".
func inTempDir(home string) string {
	real := home
	if r, err := filepath.EvalSymlinks(home); err == nil {
		real = r
	}
	for _, tmp := range []string{os.TempDir(), "/tmp", "/var/tmp"} {
		for _, t := range []string{tmp, resolved(tmp)} {
			if t != "" && (within(home, t) || within(real, t)) {
				return tmp
			}
		}
	}
	return ""
}

// resolved is p with its links resolved, or "" if that fails.
func resolved(p string) string {
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		return ""
	}
	return r
}

// within reports whether path is dir or inside it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// runners reports each agent CLI: found by the rule `jackstay run` uses
// (absolute PATH directories only, nothing inside the data directory),
// failed when jackstay run would refuse it as one an agent could replace
// (daemon.RunnerExposed), then asked its version, which is set against
// the tested range.
func (d *doctor) runners() {
	d.installed = map[string]string{}
	env := runner.ProbeEnv(d.c.env.Environ())
	for _, r := range doctorRunners {
		tv := runner.TestedVersions[r]
		problem, exe := daemon.RunnerProblem(r, d.path, d.c.env.Home)
		if problem != "" {
			d.add(doctorCheck{Name: r, Status: doctorWarn, Tested: &tv,
				Detail: fmt.Sprintf("not installed: no %s in an absolute directory of PATH (relative entries are skipped)", r),
				Fix:    fmt.Sprintf("install %s %s if a workflow uses it, or give its agents a fallback", r, tv)})
			continue
		}
		if _, err := daemon.RunnerExposed(r, exe, d.c.env.Getenv("TMPDIR"), d.c.env.Home); err != nil {
			d.add(doctorCheck{Name: r, Status: doctorFail, Path: exe, Tested: &tv,
				Detail: "jackstay run refuses it: " + err.Error()})
			continue
		}
		p, err := runner.ProbeVersion(d.ctx, r, exe, env)
		if err != nil {
			d.add(doctorCheck{Name: r, Status: doctorFail, Path: exe, Tested: &tv,
				Detail: fmt.Sprintf("%s: its version cannot be read: %v", exe, err),
				Fix:    fmt.Sprintf("check that %s --version works; jackstay is tested with %s", exe, tv)})
			continue
		}
		d.installed[r] = exe
		k := doctorCheck{Name: r, Status: doctorOK, Path: exe, Version: p.Version, Tested: &tv,
			Detail: fmt.Sprintf("%s %s, in the tested range %s", exe, p.Version, tv)}
		if !tv.Covers(p.Version) {
			k.Status = doctorWarn
			k.Detail = fmt.Sprintf("%s %s, outside the tested range %s", exe, p.Version, tv)
			k.Fix = fmt.Sprintf("agent CLIs change their flags and output between versions: install %s %s, or expect breakage", r, tv)
		}
		d.add(k)
	}
	d.add(doctorCheck{Name: "logins", Status: doctorInfo,
		Detail: "logins are not checked: that would start an agent session; a stage that finds an agent logged out fails and asks you to log in"})
}

// repo reports the repository the command runs in, if any: the workflow a
// run would use, each agent's runner, the committed tree as an agent
// stage's worktree check sees it, and what Claude reads of CLAUDE.md.
func (d *doctor) repo() {
	root, err := gitws.RepoRoot(d.c.env.Dir)
	if errors.Is(err, gitws.ErrNotRepo) {
		d.add(doctorCheck{Name: "repository", Status: doctorInfo, Detail: d.c.env.Dir + " is not in a git repository: run doctor in one to check its workflow"})
		return
	} else if err != nil {
		d.add(doctorCheck{Name: "repository", Status: doctorFail, Detail: err.Error()})
		return
	}
	if _, err := gitws.HeadCommit(root); err != nil {
		d.add(doctorCheck{Name: "repository", Status: doctorFail, Detail: fmt.Sprintf("%s: %v", root, err), Fix: "commit something: a run starts from a commit"})
		return
	}
	d.add(doctorCheck{Name: "repository", Status: doctorOK, Detail: root})
	wf := d.workflow(root)
	if wf == nil {
		return
	}
	d.agents(wf)
	d.secrets(wf)
	d.worktree(root)
	if slices.Contains(d.used, workflow.RunnerClaude) {
		d.claudeMD(root)
	}
}

// secrets reports whether the workflow's env.secret values, as set in this
// shell, are long enough to be masked in what a run records.
func (d *doctor) secrets(wf *workflow.Workflow) {
	if len(wf.Env.Secret) == 0 {
		return
	}
	vars := map[string]string{}
	for _, k := range wf.Env.Secret {
		vars[k] = d.c.env.Getenv(k)
	}
	if w := shortSecrets(vars, wf.Env.Secret); w != "" {
		d.add(doctorCheck{Name: "secrets", Status: doctorWarn, Detail: w,
			Fix: fmt.Sprintf("use values of %d bytes or more, or keep them out of what the stages print", scrub.MinLen)})
		return
	}
	d.add(doctorCheck{Name: "secrets", Status: doctorOK,
		Detail: fmt.Sprintf("env.secret %s: masked in what a run records", strings.Join(wf.Env.Secret, ", "))})
}

// workflow reports the workflow a run in root would use, and returns it
// (nil when there is none to check further).
func (d *doctor) workflow(root string) *workflow.Workflow {
	path, err := workflow.Find(root)
	var name string
	var src []byte
	switch {
	case errors.Is(err, workflow.ErrNoWorkflow):
		checks, err := workflow.DetectChecks(root)
		if errors.Is(err, workflow.ErrNoChecks) {
			d.add(doctorCheck{Name: "workflow", Status: doctorFail,
				Detail: "none, and no checks detected: jackstay run refuses here",
				Fix:    "name the checks with jackstay init --check CMD (once per command), or write .jackstay/workflow.yaml"})
			return nil
		} else if err != nil {
			d.add(doctorCheck{Name: "workflow", Status: doctorFail, Detail: err.Error()})
			return nil
		}
		d.add(doctorCheck{Name: "workflow", Status: doctorOK,
			Detail: fmt.Sprintf("none: the built-in default, with the checks detected (%s): %s", checks.Kind, strings.Join(checks.Run, ", "))})
		name, src = "workflow.yaml", workflow.BuiltinWorkflow(checks)
	case err != nil:
		d.add(doctorCheck{Name: "workflow", Status: doctorFail, Detail: err.Error()})
		return nil
	default:
		name = path
		if src, err = fsread.Read(path, maxWorkflow); err != nil {
			d.add(doctorCheck{Name: "workflow", Status: doctorFail, Detail: fmt.Sprintf("reading %s: %v", path, err)})
			return nil
		}
	}
	wf, err := workflow.Parse(name, src)
	if err == nil {
		_, err = collectFiles(root, wf)
	}
	if err != nil {
		d.add(doctorCheck{Name: "workflow", Status: doctorFail, Detail: fmt.Sprintf("%s: %v", name, err), Fix: "fix the workflow file: jackstay run refuses it"})
		return nil
	}
	if path != "" {
		rel, _ := filepath.Rel(root, path)
		d.add(doctorCheck{Name: "workflow", Status: doctorOK, Detail: fmt.Sprintf("%s: %d stages, valid", rel, len(wf.Stages))})
	}
	return wf
}

// agents reports, for each agent an agent stage of wf uses, the runner a
// run would choose: its own, else its fallback.
func (d *doctor) agents(wf *workflow.Workflow) {
	seen := map[string]bool{}
	for _, st := range wf.Stages {
		if st.Type != workflow.TypeAgent || seen[st.Agent] {
			continue
		}
		seen[st.Agent] = true
		a := wf.Agents[st.Agent]
		name := "agent " + st.Agent
		why, _ := daemon.RunnerProblem(a.Runner, d.path, d.c.env.Home)
		switch {
		case why == "":
			d.use(a.Runner)
			d.add(doctorCheck{Name: name, Status: doctorOK, Detail: "runs " + a.Runner})
		case a.Fallback != "":
			fwhy, _ := daemon.RunnerProblem(a.Fallback, d.path, d.c.env.Home)
			if fwhy != "" {
				d.add(doctorCheck{Name: name, Status: doctorFail,
					Detail: fmt.Sprintf("runner %s %s, and its fallback %s %s: jackstay run refuses", a.Runner, why, a.Fallback, fwhy),
					Fix:    fmt.Sprintf("install %s or %s", a.Runner, a.Fallback)})
				continue
			}
			d.use(a.Fallback)
			d.add(doctorCheck{Name: name, Status: doctorWarn,
				Detail: fmt.Sprintf("runner %s %s, so it falls back to %s", a.Runner, why, a.Fallback),
				Fix:    fmt.Sprintf("install %s to run it as the workflow says", a.Runner)})
		default:
			d.add(doctorCheck{Name: name, Status: doctorFail,
				Detail: fmt.Sprintf("runner %s %s: jackstay run refuses", a.Runner, why),
				Fix:    fmt.Sprintf("install %s, or give the agent a fallback", a.Runner)})
		}
	}
}

func (d *doctor) use(r string) {
	if !slices.Contains(d.used, r) {
		d.used = append(d.used, r)
	}
}

// worktree runs each used runner's worktree check, the one every launch
// runs, on the committed tree of root (a run's worktree starts as HEAD):
// what is not committed is not checked.
func (d *doctor) worktree(root string) {
	checked := slices.DeleteFunc(slices.Clone(d.used), func(r string) bool { return r == workflow.RunnerFake })
	if len(checked) == 0 {
		return
	}
	tracked, err := gitws.TrackedPaths(d.ctx, root)
	if err != nil {
		d.add(doctorCheck{Name: "worktree", Status: doctorWarn, Detail: fmt.Sprintf("cannot list HEAD's files: %v", err)})
		return
	}
	keep := map[string]bool{}
	for _, p := range tracked {
		for ; p != "." && p != "/" && p != ""; p = filepath.ToSlash(filepath.Dir(p)) {
			keep[p] = true
		}
	}
	for _, r := range checked {
		name := "worktree (" + r + ")"
		if err := runner.CheckTree(r, root, func(rel string) bool { return keep[rel] }); err != nil {
			d.add(doctorCheck{Name: name, Status: doctorFail,
				Detail: fmt.Sprintf("a run's worktree (HEAD's files) would refuse %s stages: %v", r, err),
				Fix:    "remove it from the branch, commit, and check again"})
			continue
		}
		d.add(doctorCheck{Name: name, Status: doctorOK,
			Detail: fmt.Sprintf("HEAD's files hold nothing %s stages refuse (a run's worktree is checked again at each launch)", r)})
	}
}

// claudeMD says what Claude stages read of CLAUDE.md files: nothing, since
// they load no setting source, and names those in root and above it.
func (d *doctor) claudeMD(root string) {
	var found []string
	for dir := root; ; dir = filepath.Dir(dir) {
		for _, n := range []string{"CLAUDE.md", "CLAUDE.local.md"} {
			if _, err := os.Lstat(filepath.Join(dir, n)); err == nil {
				found = append(found, filepath.Join(dir, n))
			}
		}
		if dir == filepath.Dir(dir) {
			break
		}
	}
	detail := "Claude stages load no setting source (--setting-sources=), so CLAUDE.md files in the repository and the directories above it are not read; put what agents need in the stage prompts"
	if len(found) > 0 {
		detail += " (found, not read: " + strings.Join(found, ", ") + ")"
	}
	d.add(doctorCheck{Name: "CLAUDE.md", Status: doctorInfo, Detail: detail})
}

// homeSecrets runs the walk of the home secret directories every agent
// launch runs, and reports a walk the bound cut short (its links below are
// not denied where they lead) or one that fails (sandboxed agent stages
// would refuse to start).
func (d *doctor) homeSecrets() {
	home := d.c.env.Getenv("HOME")
	if home == "" {
		return
	}
	_, warnings, err := runner.ResolveHomeLinks(home)
	if err != nil {
		d.add(doctorCheck{Name: "home secrets", Status: doctorFail,
			Detail: fmt.Sprintf("sandboxed agent stages would refuse to start: %v", err)})
		return
	}
	for _, w := range warnings {
		d.add(doctorCheck{Name: "home secrets", Status: doctorWarn, Detail: w,
			Fix: "move what the directory holds below its top level elsewhere, or accept that its deeper links are not denied"})
	}
	if len(warnings) == 0 {
		d.add(doctorCheck{Name: "home secrets", Status: doctorOK,
			Detail: fmt.Sprintf("the secret directories under %s are walked in full; agent shells are denied them and where their links lead", home)})
	}
}

// visibleString is visible for a string.
func visibleString(s string) string { return string(visible([]byte(s))) }
