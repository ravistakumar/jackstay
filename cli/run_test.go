package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravistakumar/jackstay/daemon"
	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/workflow"
)

// The environment a run gets: the allow-list, the workflow's pass and
// secret names, and nothing else; secret names the workflow's secrets.
func TestCaptureEnv(t *testing.T) {
	wf, err := workflow.Parse("wf", []byte(wfBuildGate))
	if err != nil {
		t.Fatal(err)
	}
	environ := []string{
		"PATH=/bin", "HOME=/h", "USER=ada", "SHELL=/bin/sh", "LANG=C", "LC_ALL=C", "LC_CTYPE=UTF-8",
		"TMPDIR=/tmp", "TZ=UTC", "EXTRA=x1", "TOKEN=s3cret", "OTHER=no", "LCX=no", "JACKSTAY_HOME=/j",
	}
	env := captureEnv(environ, wf)
	want := map[string]string{
		"PATH": "/bin", "HOME": "/h", "USER": "ada", "SHELL": "/bin/sh", "LANG": "C", "LC_ALL": "C",
		"LC_CTYPE": "UTF-8", "TMPDIR": "/tmp", "TZ": "UTC", "EXTRA": "x1", "TOKEN": "s3cret",
	}
	if len(env.Vars) != len(want) {
		t.Fatalf("vars %v, want %v", env.Vars, want)
	}
	for k, v := range want {
		if env.Vars[k] != v {
			t.Fatalf("vars[%s] = %q, want %q (all %v)", k, env.Vars[k], v, env.Vars)
		}
	}
	if !slices.Equal(env.Secret, []string{"TOKEN"}) {
		t.Fatalf("secret %v", env.Secret)
	}
}

func TestRunRefusals(t *testing.T) {
	home := newHome(t)
	noRepo := t.TempDir()
	empty := filepath.Join(t.TempDir(), "empty")
	os.MkdirAll(empty, 0o755)
	gitT(t, empty, "init", "-q", "-b", "main", "--template=")
	noWF := initRepo(t, "")
	badWF := initRepo(t, `{"version": 1, "stages": []}`)
	// A workflow file committed as a symbolic link (to /dev/zero, or a
	// private file) is refused, not followed.
	linkWF := initRepo(t, "")
	os.MkdirAll(filepath.Join(linkWF, ".jackstay"), 0o755)
	os.Symlink("/dev/zero", filepath.Join(linkWF, ".jackstay", "workflow.json"))
	bothWF := initRepo(t, wfBuildGate)
	os.WriteFile(filepath.Join(bothWF, ".jackstay", "workflow.yaml"), []byte(wfBuildGateYAML), 0o644)
	badYAML := initRepoFile(t, "workflow.yaml", "version: 1\nstages:\n  - id: a\n    type: command\n    idempotent: no\n")
	// Prompt files must be regular files under .jackstay/.
	noPrompt := initRepoFile(t, "workflow.yaml", wfAgentYAML)
	linkPrompt := initRepoFile(t, "workflow.yaml", wfAgentYAML)
	os.MkdirAll(filepath.Join(linkPrompt, ".jackstay", "prompts"), 0o755)
	os.WriteFile(filepath.Join(linkPrompt, "elsewhere.md"), []byte("Review.\n"), 0o644)
	os.Symlink(filepath.Join(linkPrompt, "elsewhere.md"), filepath.Join(linkPrompt, ".jackstay", "prompts", "review.md"))
	noScripts := initRepoFile(t, "workflow.yaml", wfFakeYAML)
	for _, c := range []struct {
		name, dir string
		args      []string
		code      int
		want      string
	}{
		{"outside a repo", noRepo, []string{"run", "x"}, 1, "not inside a git repository"},
		{"no commits", empty, []string{"run", "x"}, 1, "no commits"},
		{"no workflow and no checks", noWF, []string{"run", "x"}, 1, "no workflow file and no checks detected in " + noWF},
		{"no workflow names the files", noWF, []string{"run", "x"}, 1, ".jackstay/workflow.yaml or .jackstay/workflow.json"},
		{"no workflow suggests init --check", noWF, []string{"run", "x"}, 1, "jackstay init --check CMD"},
		{"two workflows", bothWF, []string{"run", "x"}, 1, "keep one"},
		{"bad YAML workflow", badYAML, []string{"run", "x"}, 1, "workflow.yaml:5:17: stage \"a\": idempotent must be true or false"},
		{"bad workflow", badWF, []string{"run", "x"}, 1, "workflow"},
		{"linked workflow", linkWF, []string{"run", "x"}, 1, "symbolic link"},
		{"missing prompt file", noPrompt, []string{"run", "x"}, 1, `stage "review": prompt prompts/review.md: ` + filepath.Join(noPrompt, ".jackstay", "prompts", "review.md") + " does not exist"},
		{"missing scripts", noScripts, []string{"run", "x"}, 1, `agent "bot": scripts fake: ` + filepath.Join(noScripts, ".jackstay", "fake") + " does not exist"},
		{"linked prompt file", linkPrompt, []string{"run", "x"}, 1, `stage "review": prompt prompts/review.md: ` + filepath.Join(linkPrompt, ".jackstay", "prompts", "review.md") + " is a symbolic link"},
		{"missing --workflow file", noWF, []string{"run", "--workflow", "nope.json", "x"}, 1, "nope.json"},
		{"no intent", noWF, []string{"run"}, 2, "usage"},
	} {
		t.Run(c.name, func(t *testing.T) {
			env, _, _ := testEnv(t, home, c.dir)
			r := cliRun(t, env, c.args...)
			if r.code != c.code || !strings.Contains(r.errOut, c.want) {
				t.Fatalf("%+v, want code %d and %q", r, c.code, c.want)
			}
		})
	}
	assertNothingSent(t, home)
}

// assertNothingSent fails if anything was ever sent to the daemon of home.
// An empty inbox proves nothing, because sending also starts a daemon that
// empties it; but a send creates the inbox, and starting a daemon creates
// daemon.lock, and neither is ever removed.
func assertNothingSent(t *testing.T, home string) {
	t.Helper()
	for _, name := range []string{"inbox", "daemon.lock", "runs", "replies"} {
		if _, err := os.Lstat(filepath.Join(home, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s exists (%v): a refused run was sent to the daemon", name, err)
		}
	}
}

// wfAgentYAML has an agent stage whose prompt is .jackstay/prompts/review.md.
const wfAgentYAML = `version: 1
agents:
  rev: {runner: codex}
stages:
  - id: build
    type: command
    run: ["true"]
  - id: review
    type: agent
    agent: rev
    access: read
    prompt: prompts/review.md
`

// designExampleBuiltin returns the example workflow of docs/design.md, the
// one source of it, with built-in prompts in place of its prompt files.
func designExampleBuiltin(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../docs/design.md")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(b), "### Workflow model")
	if ok {
		_, rest, ok = strings.Cut(rest, "```yaml\n")
	}
	doc, _, ok2 := strings.Cut(rest, "```")
	if !ok || !ok2 {
		t.Fatal("docs/design.md: no YAML example under \"### Workflow model\"")
	}
	for _, n := range []string{"spec", "implement", "review"} {
		doc = strings.ReplaceAll(doc, "prompts/"+n+".md", "builtin:"+n)
	}
	return doc
}

// collectFiles reads every prompt file and every fake agent's script under
// .jackstay/, accepts built-in prompts, and refuses a missing file, a
// symbolic link anywhere on the way, and anything too large to send.
func TestCollectFiles(t *testing.T) {
	parse := func(src string) *workflow.Workflow {
		t.Helper()
		wf, err := workflow.Parse("wf.yaml", []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		return wf
	}
	root := t.TempDir()
	if files, err := collectFiles(root, parse(designExampleBuiltin(t))); err != nil || len(files) != 0 {
		t.Errorf("built-in prompts: %v %v", files, err)
	}
	wf := parse(wfAgentYAML)
	prompt := filepath.Join(root, ".jackstay", "prompts", "review.md")
	if _, err := collectFiles(root, wf); err == nil || !strings.Contains(err.Error(), `stage "review": prompt prompts/review.md: `+prompt+" does not exist") {
		t.Errorf("missing prompt: %v", err)
	}
	os.MkdirAll(filepath.Dir(prompt), 0o755)
	os.WriteFile(prompt, []byte("Review.\n"), 0o644)
	if files, err := collectFiles(root, wf); err != nil || len(files) != 1 || string(files["prompts/review.md"]) != "Review.\n" {
		t.Errorf("a prompt file: %q %v", files, err)
	}
	// A prompt too large to send.
	os.WriteFile(prompt, bytes.Repeat([]byte("x"), maxSentFile+1), 0o644)
	if _, err := collectFiles(root, wf); err == nil || !strings.Contains(err.Error(), `stage "review": prompt prompts/review.md: `) ||
		!strings.Contains(err.Error(), "larger than") {
		t.Errorf("a prompt too large: %v", err)
	}
	os.WriteFile(prompt, []byte("Review.\n"), 0o644)
	// A directory on the way that is a link is refused too.
	other := filepath.Join(t.TempDir(), "prompts")
	os.Rename(filepath.Dir(prompt), other)
	os.Symlink(other, filepath.Dir(prompt))
	if _, err := collectFiles(root, wf); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("prompt under a linked directory: %v", err)
	}
	// So is a directory where the file should be.
	os.Remove(filepath.Dir(prompt))
	os.MkdirAll(prompt, 0o755)
	if _, err := collectFiles(root, wf); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Errorf("a directory as the prompt: %v", err)
	}
}

// wfFakeYAML has a fake agent whose scripts are in .jackstay/fake.
const wfFakeYAML = `version: 1
agents:
  bot: {runner: fake, scripts: fake}
stages:
  - id: spec
    type: agent
    agent: bot
    access: read
    prompt: builtin:spec
    produces: [spec]
`

// A fake agent's scripts are every regular *.json in its scripts
// directory; anything else there is left out, and a link, a missing
// directory or too much in all is refused.
func TestCollectFilesScripts(t *testing.T) {
	wf, err := workflow.Parse("wf.yaml", []byte(wfFakeYAML))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	dir := filepath.Join(root, ".jackstay", "fake")
	if _, err := collectFiles(root, wf); err == nil || !strings.Contains(err.Error(), `agent "bot": scripts fake: `+dir+" does not exist") {
		t.Errorf("missing scripts directory: %v", err)
	}
	os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	os.WriteFile(filepath.Join(dir, "spec.json"), []byte(`[]`), 0o644)
	os.WriteFile(filepath.Join(dir, "spec.2.json"), []byte(`[{"exit": 1}]`), 0o644)
	os.WriteFile(filepath.Join(dir, "README.md"), []byte("not a script"), 0o644)
	os.WriteFile(filepath.Join(dir, "sub", "x.json"), []byte(`[]`), 0o644)
	files, err := collectFiles(root, wf)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"fake/spec.json": "[]", "fake/spec.2.json": `[{"exit": 1}]`}; len(files) != len(want) ||
		string(files["fake/spec.json"]) != want["fake/spec.json"] || string(files["fake/spec.2.json"]) != want["fake/spec.2.json"] {
		t.Errorf("files = %q", files)
	}
	// A script that is a link is refused, not followed.
	os.Symlink("/dev/zero", filepath.Join(dir, "implement.json"))
	if _, err := collectFiles(root, wf); err == nil || !strings.Contains(err.Error(), `agent "bot": scripts fake: implement.json:`) ||
		!strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("linked script: %v", err)
	}
	os.Remove(filepath.Join(dir, "implement.json"))
	// Too much in all.
	big := bytes.Repeat([]byte(" "), maxSentFile)
	for i := range maxSentTotal/maxSentFile + 1 {
		os.WriteFile(filepath.Join(dir, fmt.Sprintf("big%d.json", i)), big, 0o644)
	}
	if _, err := collectFiles(root, wf); err == nil || !strings.Contains(err.Error(), "in all") {
		t.Errorf("too much in all: %v", err)
	}
	// The scripts directory itself as a link.
	other := t.TempDir()
	os.RemoveAll(dir)
	os.Symlink(other, dir)
	if _, err := collectFiles(root, wf); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("linked scripts directory: %v", err)
	}
}

// run sends a run.create with the repo root, the workflow's bytes and the
// captured environment, prints the run, its branch and base, and with
// --detach returns.
func TestRunDetach(t *testing.T) {
	home := newHome(t)
	repo := initRepo(t, wfBuildGate)
	startDaemon(t, home)
	sub := filepath.Join(repo, "sub")
	os.MkdirAll(sub, 0o755)
	env, _, _ := testEnv(t, home, sub)
	r := cliRun(t, env, "run", "--detach", "Add", "the f file")
	if r.code != 0 {
		t.Fatalf("%+v", r)
	}
	f := strings.Fields(r.out)
	if len(f) < 5 || !strings.HasPrefix(f[0], "run_") || f[1] != "branch" || !strings.HasPrefix(f[2], "jackstay/add-the-f-file-") || f[3] != "from" {
		t.Fatalf("output %q", r.out)
	}
	run := f[0]
	s := state(t, home, run)
	base := gitT(t, repo, "rev-parse", "HEAD")
	if s.Created.Repo != repo || s.BaseCommit != base || s.Created.Intent != "Add the f file" || !strings.HasPrefix(base, f[4]) {
		t.Fatalf("created %+v, output %q", s.Created, r.out)
	}
	if s.Created.Branch != f[2] {
		t.Fatalf("branch %s, printed %s", s.Created.Branch, f[2])
	}
	// The workflow went as its exact bytes, and the env blob holds the
	// non-secret part.
	if s.Created.WorkflowDigest != workflow.Digest([]byte(wfBuildGate)) {
		t.Fatalf("workflow digest %s", s.Created.WorkflowDigest)
	}
	b, err := os.ReadFile(filepath.Join(home, "blobs", "sha256", s.Created.EnvDigest[:2], s.Created.EnvDigest))
	if err != nil {
		t.Fatal(err)
	}
	var pub map[string]string
	json.Unmarshal(b, &pub)
	if pub["EXTRA"] != "x1" || pub["TOKEN"] != "" || pub["OTHER"] != "" || pub["PATH"] == "" {
		t.Fatalf("env blob %s", b)
	}
	waitGate(t, home, run)
}

// A YAML workflow works end to end: found at .jackstay/workflow.yaml, or
// named with --workflow; the run records the YAML file's exact bytes.
func TestRunYAMLWorkflow(t *testing.T) {
	home := newHome(t)
	startDaemon(t, home)
	check := func(t *testing.T, env Env, args ...string) {
		t.Helper()
		r := cliRun(t, env, args...)
		if r.code != 0 {
			t.Fatalf("%+v", r)
		}
		f := strings.Fields(r.out)
		if len(f) < 1 || !strings.HasPrefix(f[0], "run_") {
			t.Fatalf("output %q", r.out)
		}
		s := state(t, home, f[0])
		if s.Created.WorkflowDigest != workflow.Digest([]byte(wfBuildGateYAML)) {
			t.Fatalf("workflow digest %s", s.Created.WorkflowDigest)
		}
		if len(s.Workflow.Stages) != 2 || s.Workflow.Stages[0].Run[1] != "echo built" {
			t.Fatalf("workflow %+v", s.Workflow)
		}
		waitGate(t, home, f[0])
	}
	t.Run("found", func(t *testing.T) {
		repo := initRepoFile(t, "workflow.yaml", wfBuildGateYAML)
		env, _, _ := testEnv(t, home, repo)
		check(t, env, "run", "--detach", "yaml found")
	})
	t.Run("named", func(t *testing.T) {
		repo := initRepo(t, "")
		wf := filepath.Join(t.TempDir(), "flow.yml")
		os.WriteFile(wf, []byte(wfBuildGateYAML), 0o644)
		env, _, _ := testEnv(t, home, repo)
		check(t, env, "run", "--detach", "--workflow", wf, "yaml named")
	})
	// The format comes from the name you give, not from the file a link
	// leads to.
	t.Run("named through a link", func(t *testing.T) {
		repo := initRepo(t, "")
		dir := t.TempDir()
		target := filepath.Join(dir, "flow.txt")
		os.WriteFile(target, []byte(wfBuildGateYAML), 0o644)
		link := filepath.Join(dir, "flow.yaml")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		env, _, _ := testEnv(t, home, repo)
		check(t, env, "run", "--detach", "--workflow", link, "yaml linked")
	})
}

// sendCommand waits for the daemon's answer and returns it: here a
// run.create the daemon refuses, with its reason.
func TestSendCommandReturnsTheReply(t *testing.T) {
	home := newHome(t)
	repo := initRepo(t, wfBuildGate)
	startDaemon(t, home)
	env, _, _ := testEnv(t, home, repo)
	c, reply, err := sendCommand(env, engine.CmdRunCreate, "", daemon.CreateArgs{Repo: "/nonexistent", Intent: "x", Workflow: []byte(wfBuildGate)}, true)
	if err != nil {
		t.Fatal(err)
	}
	if reply == nil || reply.OK || reply.Error.Code != "bad_command" || !strings.Contains(reply.Error.Message, "/nonexistent") {
		t.Fatalf("command %s reply %+v", c.ID, reply)
	}
}

// run sends the fake agent's scripts with the run.create, and the daemon
// stores them: run.created names each by its path with its blob's digest.
func TestRunSendsFiles(t *testing.T) {
	home := newHome(t)
	repo := initRepoFile(t, "workflow.yaml", wfFakeYAML)
	os.MkdirAll(filepath.Join(repo, ".jackstay", "fake"), 0o755)
	script := `[{"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "ok"}}}]`
	os.WriteFile(filepath.Join(repo, ".jackstay", "fake", "spec.json"), []byte(script), 0o644)
	startDaemon(t, home)
	env, _, _ := testEnv(t, home, repo)
	r := cliRun(t, env, "run", "--detach", "Write a spec")
	if r.code != 0 {
		t.Fatalf("%+v", r)
	}
	s := state(t, home, strings.Fields(r.out)[0])
	d, ok := s.Created.Files["fake/spec.json"]
	if !ok || s.Created.Runners["bot"] != workflow.RunnerFake {
		t.Fatalf("created %+v", s.Created)
	}
	b, err := os.ReadFile(filepath.Join(home, "blobs", "sha256", d[:2], d))
	if err != nil || string(b) != script {
		t.Fatalf("script blob %q %v", b, err)
	}
	if _, ok := s.Created.Files["builtin:spec"]; !ok {
		t.Fatalf("no built-in prompt in %v", s.Created.Files)
	}
}

// With no workflow file, run uses the built-in default with the checks
// detected from the repository, and says so; its agents are claude and
// codex, so with neither installed the daemon refuses the run, naming the
// runner.
func TestRunWithoutWorkflowFile(t *testing.T) {
	home := newHome(t)
	repo := initRepo(t, "")
	os.WriteFile(filepath.Join(repo, "Makefile"), []byte("test:\n\ttrue\n"), 0o644)
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "commit", "-q", "-m", "make")
	env, _, _ := testEnv(t, home, repo)
	r := cliRun(t, env, "run", "x")
	if r.code != ExitRefused || !strings.Contains(r.errOut, `runner "claude" is not installed (no claude on the PATH jackstay run captured)`) {
		t.Fatalf("%+v, want the claude runner refused", r)
	}
	if !strings.Contains(r.errOut, "no workflow file: using the built-in default pipeline, with the checks detected from the repository (make): make test") {
		t.Fatalf("run does not say it uses the built-in default:\n%s", r.errOut)
	}
}
