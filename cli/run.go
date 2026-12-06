package cli

import (
	"errors"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ravistakumar/jackstay/daemon"
	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/fsread"
	"github.com/ravistakumar/jackstay/internal/gitws"
	"github.com/ravistakumar/jackstay/workflow"
)

// maxWorkflow bounds the workflow file run reads: it travels in a command,
// which the inbox caps at 1 MiB anyway.
const maxWorkflow = 1 << 20

// allowEnv is the environment every run captures: the variables a shell
// command needs to behave as it does in the caller's shell. LC_* is
// matched by prefix.
var allowEnv = []string{"PATH", "HOME", "USER", "SHELL", "LANG", "TMPDIR", "TZ"}

// captureEnv returns the environment a run of wf gets from environ
// (KEY=VALUE pairs): the allow-list, LC_*, and the workflow's env.pass and
// env.secret names that are set. Secret is the workflow's env.secret.
func captureEnv(environ []string, wf *workflow.Workflow) daemon.CreateEnv {
	want := map[string]bool{}
	for _, k := range slices.Concat(allowEnv, wf.Env.Pass, wf.Env.Secret) {
		want[k] = true
	}
	vars := map[string]string{}
	for _, kv := range environ {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		if want[k] || strings.HasPrefix(k, "LC_") {
			vars[k] = v
		}
	}
	return daemon.CreateEnv{Vars: vars, Secret: slices.Clone(wf.Env.Secret)}
}

// runCmd is `jackstay run`.
func runCmd(c *cmd, args []string) int {
	flags := c.flags()
	wfPath := flags.String("workflow", "", "")
	detach := flags.Bool("detach", false, "")
	pos, err := c.parse(flags, args)
	if err != nil {
		return c.usage("%v", err)
	}
	intent := strings.TrimSpace(strings.Join(pos, " "))
	if intent == "" {
		return c.usage("say what the run is for")
	}
	root, err := gitws.RepoRoot(c.env.Dir)
	if errors.Is(err, gitws.ErrNotRepo) {
		return c.fail("%s is not inside a git repository", c.env.Dir)
	} else if err != nil {
		return c.fail("%v", err)
	}
	if _, err := gitws.HeadCommit(root); errors.Is(err, gitws.ErrNoCommits) {
		return c.fail("the repository %s has no commits yet: a run starts from a commit", root)
	} else if err != nil {
		return c.fail("%v", err)
	}
	// name is the workflow as you named it: it chooses YAML or JSON and
	// names the file in messages. path is the file read.
	var name string
	path := *wfPath
	if path == "" {
		// .jackstay/workflow.yaml or .jackstay/workflow.json, not both.
		path, err = workflow.Find(root)
		if errors.Is(err, workflow.ErrNoWorkflow) {
			return c.fail("no workflow: neither %s nor %s exists (write one, or pass --workflow FILE)",
				filepath.Join(root, ".jackstay", "workflow.yaml"), filepath.Join(root, ".jackstay", "workflow.json"))
		} else if err != nil {
			return c.fail("%v", err)
		}
		name = path
	} else {
		if !filepath.IsAbs(path) {
			path = filepath.Join(c.env.Dir, path)
		}
		name = path
		// A file you name may be reached through a link; the repository's
		// own may not (a hostile repository could link it to /dev/zero or a
		// private file).
		if p, err := filepath.EvalSymlinks(path); err == nil {
			path = p
		}
	}
	src, err := fsread.Read(path, maxWorkflow)
	if errors.Is(err, fs.ErrNotExist) && *wfPath == "" {
		return c.fail("no workflow: %s does not exist (write one, or pass --workflow FILE)", path)
	} else if err != nil {
		return c.fail("reading the workflow: %v", err)
	}
	wf, err := workflow.Parse(name, src)
	if err != nil {
		return c.fail("the workflow: %v", err)
	}
	format := daemon.FormatJSON
	if workflow.IsYAML(name) {
		format = daemon.FormatYAML
	}
	m, reply, code := c.send(engine.CmdRunCreate, "", daemon.CreateArgs{
		Repo: root, Intent: intent, Workflow: src, Format: format, Env: captureEnv(c.env.Environ(), wf),
	})
	run, _ := engine.RunIDFor(m.ID)
	if reply == nil {
		if code == ExitOK {
			c.out("%s  queued", run)
		}
		return code
	}
	if !reply.OK {
		return c.rejected(reply)
	}
	v, err := loadRun(c.env.Home, run)
	if err != nil {
		return c.fail("%v", err)
	}
	s := v.State
	c.out("%s  branch %s  from %s", run, s.Created.Branch, short(s.BaseCommit))
	if *detach || c.env.Term == nil {
		return ExitOK
	}
	return attachRun(c, run)
}

// sortedKeys returns m's keys in order.
func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
