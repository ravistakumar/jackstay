package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ravistakumar/jackstay/daemon"
	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/fsread"
	"github.com/ravistakumar/jackstay/internal/gitws"
	"github.com/ravistakumar/jackstay/internal/scrub"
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

// shortSecrets says which env.secret names in vars have a value too short
// to be masked in recorded output (scrub.MinLen), or "" if none.
func shortSecrets(vars map[string]string, names []string) string {
	short := scrub.Short(vars, names)
	if len(short) == 0 {
		return ""
	}
	return fmt.Sprintf("env.secret %s: under %d bytes, so not masked in what the run records",
		strings.Join(short, ", "), scrub.MinLen)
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
	root, code := repoRoot(c)
	if code != ExitOK {
		return code
	}
	// name is the workflow as you named it: it chooses YAML or JSON and
	// names the file in messages. path is the file read.
	var name string
	var src []byte
	path := *wfPath
	if path == "" {
		// .jackstay/workflow.yaml or .jackstay/workflow.json, not both.
		path, err = workflow.Find(root)
		if errors.Is(err, workflow.ErrNoWorkflow) {
			if src, code = builtinWorkflow(c, root); code != ExitOK {
				return code
			}
			name = "workflow.yaml"
		} else if err != nil {
			return c.fail("%v", err)
		} else {
			name = path
		}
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
	if src == nil {
		src, err = fsread.Read(path, maxWorkflow)
		if errors.Is(err, fs.ErrNotExist) && *wfPath == "" {
			return c.fail("no workflow: %s does not exist (run jackstay init to write the default one, write one yourself, or pass --workflow FILE)", path)
		} else if err != nil {
			return c.fail("reading the workflow: %v", err)
		}
	}
	wf, err := workflow.Parse(name, src)
	if err != nil {
		return c.fail("the workflow: %v", err)
	}
	files, err := collectFiles(root, wf)
	if err != nil {
		return c.fail("the workflow: %v", err)
	}
	format := daemon.FormatJSON
	if workflow.IsYAML(name) {
		format = daemon.FormatYAML
	}
	env := captureEnv(c.env.Environ(), wf)
	if w := shortSecrets(env.Vars, env.Secret); w != "" {
		c.note("%s", w)
	}
	m, reply, code := c.send(engine.CmdRunCreate, "", daemon.CreateArgs{
		Repo: root, Intent: intent, Workflow: src, Format: format, Env: env, Files: files,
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

// builtinWorkflow returns the workflow a run in the repository at root
// uses when it has no workflow file: the built-in default with the checks
// detected from the repository, which it names on stderr. With no checks
// detected it refuses, saying how to set them, and returns the exit code.
func builtinWorkflow(c *cmd, root string) ([]byte, int) {
	checks, err := workflow.DetectChecks(root)
	if errors.Is(err, workflow.ErrNoChecks) {
		return nil, c.fail("no workflow file and no checks detected in %s: neither .jackstay/workflow.yaml or .jackstay/workflow.json "+
			"exists, and the repository has no go.mod, package.json with a test script, Cargo.toml, pyproject.toml, pytest.ini "+
			"or Makefile with a test target. Name the checks with jackstay init --check CMD (once per command), which writes "+
			"the default workflow to edit, or write a workflow file yourself, or pass --workflow FILE", root)
	} else if err != nil {
		return nil, c.fail("%v", err)
	}
	c.note("no workflow file: using the built-in default pipeline, with the checks detected from the repository (%s): %s",
		checks.Kind, strings.Join(checks.Run, ", "))
	return workflow.BuiltinWorkflow(checks), ExitOK
}

// repoRoot returns the root of the git repository the command runs in, which
// must have a commit. When it cannot, it reports why and returns the exit
// code to return.
func repoRoot(c *cmd) (string, int) {
	root, err := gitws.RepoRoot(c.env.Dir)
	if errors.Is(err, gitws.ErrNotRepo) {
		return "", c.fail("%s is not inside a git repository", c.env.Dir)
	} else if err != nil {
		return "", c.fail("%v", err)
	}
	if _, err := gitws.HeadCommit(root); errors.Is(err, gitws.ErrNoCommits) {
		return "", c.fail("the repository %s has no commits yet: a run starts from a commit", root)
	} else if err != nil {
		return "", c.fail("%v", err)
	}
	return root, ExitOK
}

// sortedKeys returns m's keys in order.
func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

// regularUnder checks that path, below dir, is a regular file and that no
// directory between dir and it is a symbolic link.
func regularUnder(dir, path string) error {
	if err := noLinkAbove(dir, path); err != nil {
		return err
	}
	f, _, err := fsread.Open(path)
	if err != nil {
		return err
	}
	return f.Close()
}

// noLinkAbove checks that no directory between dir and path, which is below
// it, is a symbolic link. It stops at the first one that does not exist.
func noLinkAbove(dir, path string) error {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return err
	}
	parts := strings.Split(rel, string(filepath.Separator))
	for i := range parts[:len(parts)-1] {
		d := filepath.Join(dir, filepath.Join(parts[:i+1]...))
		fi, err := os.Lstat(d)
		if errors.Is(err, fs.ErrNotExist) {
			break // opening the file says it is missing
		} else if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symbolic link: %w", d, fsread.ErrNotRegular)
		}
	}
	return nil
}
