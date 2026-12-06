package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravistakumar/jackstay/daemon"
	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/mailbox"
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
	for _, c := range []struct {
		name, dir string
		args      []string
		code      int
		want      string
	}{
		{"outside a repo", noRepo, []string{"run", "x"}, 1, "not inside a git repository"},
		{"no commits", empty, []string{"run", "x"}, 1, "no commits"},
		{"no workflow", noWF, []string{"run", "x"}, 1, ".jackstay/workflow.json"},
		{"no workflow names YAML too", noWF, []string{"run", "x"}, 1, ".jackstay/workflow.yaml"},
		{"two workflows", bothWF, []string{"run", "x"}, 1, "keep one"},
		{"bad YAML workflow", badYAML, []string{"run", "x"}, 1, "workflow.yaml:5:17: stage \"a\": idempotent must be true or false"},
		{"bad workflow", badWF, []string{"run", "x"}, 1, "workflow"},
		{"linked workflow", linkWF, []string{"run", "x"}, 1, "symbolic link"},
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
	if names, _ := mailbox.Inbox(home).List(); len(names) != 0 {
		t.Fatalf("a refused run sent %v", names)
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
