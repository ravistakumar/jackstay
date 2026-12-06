package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/id"
	"github.com/ravistakumar/jackstay/workflow"
)

// prepareCreate turns the CLI's args into the RunCreated the engine takes,
// writes env.json and stores the workflow and the non-secret environment.
func TestPrepareCreate(t *testing.T) {
	home := newHome(t, true)
	repo, base := initRepo(t)
	blobs := blob.New(home)
	cmdID := id.New("cmd")
	args := CreateArgs{
		Repo: filepath.Join(repo, "."), Intent: "Fix the parser", Workflow: []byte(wfBuildGate),
		Env: CreateEnv{Vars: map[string]string{"PATH": "/bin", "A": "1", "KEY": "secret!"}, Secret: []string{"KEY", "ABSENT"}},
	}
	raw, _ := json.Marshal(args)
	out, err := prepareCreate(home, blobs, cmdID, raw, true)
	if err != nil {
		t.Fatal(err)
	}
	var rc engine.RunCreated
	if err := json.Unmarshal(out, &rc); err != nil {
		t.Fatal(err)
	}
	run, _ := engine.RunIDFor(cmdID)
	want := engine.RunCreated{
		WorkflowDigest: workflow.Digest([]byte(wfBuildGate)),
		Repo:           repo, BaseCommit: base,
		Branch:   "jackstay/fix-the-parser-" + strings.ToLower(cmdID[len(cmdID)-4:]),
		Worktree: filepath.Join(home, "worktrees", run),
		Intent:   "Fix the parser",
	}
	if rc.WorkflowDigest != want.WorkflowDigest || rc.Repo != want.Repo || rc.BaseCommit != want.BaseCommit ||
		rc.Branch != want.Branch || rc.Worktree != want.Worktree || rc.Intent != want.Intent {
		t.Fatalf("RunCreated %+v\nwant %+v", rc, want)
	}
	if rc.Workflow == nil || len(rc.Workflow.Stages) != 2 {
		t.Fatalf("workflow %+v", rc.Workflow)
	}
	// The workflow blob holds the file's exact bytes.
	if got := readBlob(t, blobs, rc.WorkflowBlob.SHA256); got != wfBuildGate {
		t.Fatalf("workflow blob %q", got)
	}
	// The env blob holds only the non-secret vars, and the digest names it.
	if rc.EnvDigest != sha(t, blobs, rc.EnvDigest) {
		t.Fatalf("env digest %q", rc.EnvDigest)
	}
	envBlob := readBlob(t, blobs, rc.EnvDigest)
	if envBlob != `{"A":"1","PATH":"/bin"}` {
		t.Fatalf("env blob %q", envBlob)
	}
	envPath := filepath.Join(home, "runs", run, "env.json")
	env1, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(env1) != "{\"A\":\"1\",\"KEY\":\"secret!\",\"PATH\":\"/bin\"}\n" {
		t.Fatalf("env.json %q", env1)
	}
	if fi, _ := os.Stat(envPath); fi.Mode().Perm() != 0o600 {
		t.Fatalf("env.json mode %v", fi.Mode().Perm())
	}

	// Again, as on redelivery: the same bytes everywhere.
	out2, err := prepareCreate(home, blobs, cmdID, raw, true)
	if err != nil {
		t.Fatal(err)
	}
	env2, _ := os.ReadFile(envPath)
	if !bytes.Equal(out, out2) || !bytes.Equal(env1, env2) {
		t.Fatalf("a second preparation differs:\n%s\n%s", out, out2)
	}
}

// A YAML workflow says so in Format; the daemon reads it as YAML and stores
// its exact bytes.
func TestPrepareCreateYAML(t *testing.T) {
	home := newHome(t, true)
	repo, _ := initRepo(t)
	blobs := blob.New(home)
	const wf = "version: 1\nstages:\n  - id: build\n    type: command\n    run: [make]\n    max_loops: \"2\"\n"
	args := CreateArgs{Repo: repo, Intent: "x", Workflow: []byte(wf), Format: FormatYAML, Env: CreateEnv{Vars: testVars(nil)}}
	out, err := prepareCreate(home, blobs, id.New("cmd"), mustJSON(args), true)
	if err != nil {
		t.Fatal(err)
	}
	var rc engine.RunCreated
	if err := json.Unmarshal(out, &rc); err != nil {
		t.Fatal(err)
	}
	if rc.Workflow == nil || len(rc.Workflow.Stages) != 1 || rc.Workflow.Stages[0].MaxLoops != 2 {
		t.Fatalf("workflow %+v", rc.Workflow)
	}
	if rc.WorkflowDigest != workflow.Digest([]byte(wf)) || readBlob(t, blobs, rc.WorkflowBlob.SHA256) != wf {
		t.Fatalf("digest %s, blob %+v", rc.WorkflowDigest, rc.WorkflowBlob)
	}
	// The same bytes sent without the format are read as JSON and refused.
	args.Format = ""
	if _, err := prepareCreate(home, blobs, id.New("cmd"), mustJSON(args), true); !errors.Is(err, errInvalid) || !strings.Contains(err.Error(), "invalid JSON") {
		t.Fatalf("YAML sent as JSON: %v", err)
	}
}

// sha checks that digest, bare hex, names a stored blob and returns it.
func sha(t *testing.T, blobs *blob.Store, digest string) string {
	t.Helper()
	if _, err := os.Stat(blobs.Path(digest)); err != nil {
		t.Fatalf("blob %s: %v", digest, err)
	}
	return digest
}

func readBlob(t *testing.T, blobs *blob.Store, h string) string {
	t.Helper()
	b, err := os.ReadFile(blobs.Path(h))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Invalid run.create arguments are an invalid-command error that says why,
// and leave no env.json behind.
func TestPrepareCreateInvalid(t *testing.T) {
	home := newHome(t, true)
	repo, _ := initRepo(t)
	empty := filepath.Join(t.TempDir(), "empty")
	os.MkdirAll(empty, 0o755)
	gitT(t, empty, "init", "-q", "--template=")
	notRepo := t.TempDir()
	ok := CreateArgs{Repo: repo, Intent: "x", Workflow: []byte(wfBuildGate), Env: CreateEnv{Vars: testVars(nil)}}
	cases := map[string]struct {
		raw  func() []byte
		want string
	}{
		"not a repo":     {func() []byte { a := ok; a.Repo = notRepo; return mustJSON(a) }, "not a git repository"},
		"no commits":     {func() []byte { a := ok; a.Repo = empty; return mustJSON(a) }, "no commits"},
		"bad workflow":   {func() []byte { a := ok; a.Workflow = []byte(`{"version": 1, "stages": []}`); return mustJSON(a) }, "workflow"},
		"no repo":        {func() []byte { a := ok; a.Repo = ""; return mustJSON(a) }, "repo"},
		"relative repo":  {func() []byte { a := ok; a.Repo = "repo"; return mustJSON(a) }, "absolute"},
		"bad env name":   {func() []byte { a := ok; a.Env.Vars = map[string]string{"A=B": "x"}; return mustJSON(a) }, "environment"},
		"unknown field":  {func() []byte { return []byte(`{"repo":"/x","bogus":1}`) }, "bogus"},
		"unknown format": {func() []byte { a := ok; a.Format = "toml"; return mustJSON(a) }, "format"},
		"not JSON":       {func() []byte { return []byte(`[`) }, "arguments"},
		"codex agent, not installed": {func() []byte { a := ok; a.Workflow = []byte(wfAgent); return mustJSON(a) },
			`agent "rev": runner "codex" is not installed (no codex on the PATH jackstay run captured)`},
		"claude agent, not installed": {func() []byte {
			a := ok
			a.Workflow = []byte(strings.Replace(wfAgent, `"codex"`, `"claude", "fallback": "codex"`, 1))
			a.Env.Vars = map[string]string{"PATH": notRepo}
			return mustJSON(a)
		}, `agent "rev": runner "claude" is not installed (no claude on the PATH jackstay run captured), and its fallback "codex" is not installed (no codex on the PATH jackstay run captured)`},
		"prompt not sent": {func() []byte { a := fakeArgs(ok); delete(a.Files, "prompts/spec.md"); return mustJSON(a) }, `stage "spec": prompt file prompts/spec.md was not sent`},
		"file not named":  {func() []byte { a := fakeArgs(ok); a.Files["prompts/other.md"] = []byte("x"); return mustJSON(a) }, `file prompts/other.md is neither a prompt nor a script the workflow names`},
		"not a script":    {func() []byte { a := fakeArgs(ok); a.Files["fake/notes.md"] = []byte("x"); return mustJSON(a) }, `file fake/notes.md is neither a prompt nor a script the workflow names`},
		"script nested":   {func() []byte { a := fakeArgs(ok); a.Files["fake/sub/x.json"] = []byte("[]"); return mustJSON(a) }, `file fake/sub/x.json is neither`},
		"file too large": {func() []byte {
			a := fakeArgs(ok)
			a.Files["fake/spec.json"] = make([]byte, MaxCreateFile+1)
			return mustJSON(a)
		}, `file fake/spec.json is larger than`},
		"bad file name": {func() []byte { a := fakeArgs(ok); a.Files["../x.json"] = []byte("[]"); return mustJSON(a) }, `file "../x.json"`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			cmdID := id.New("cmd")
			_, err := prepareCreate(home, blob.New(home), cmdID, c.raw(), true)
			if !errors.Is(err, errInvalid) {
				t.Fatalf("err = %v, want errInvalid", err)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want it to mention %q", err, c.want)
			}
			run, _ := engine.RunIDFor(cmdID)
			if _, err := os.Stat(filepath.Join(home, "runs", run)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("the run dir exists: %v", err)
			}
		})
	}
}

// wfAgent is a valid workflow with an agent stage whose runner is Codex,
// which no test's PATH holds unless the test puts a stand-in there.
const wfAgent = `{"version": 1, "agents": {"rev": {"runner": "codex"}}, "stages": [
  {"id": "build", "type": "command", "run": ["true"]},
  {"id": "review", "type": "agent", "agent": "rev", "access": "read", "prompt": "builtin:review"}
]}`

// A run.create whose workflow has an agent whose runner is not installed
// (and has no fallback) is refused with a reply that names it, and no run
// is created.
func TestCreateRefusesMissingRunners(t *testing.T) {
	home := newHome(t, true)
	repo, _ := initRepo(t)
	startInProc(t, home, nil)
	c := sendCreate(t, home, repo, "x", wfAgent, testVars(nil), nil)
	r := waitReply(t, home, c.ID, 10*time.Second)
	if r.OK || r.Error == nil || r.Error.Code != "bad_command" || !strings.Contains(r.Error.Message, `agent "rev"`) ||
		!strings.Contains(r.Error.Message, `runner "codex" is not installed (no codex on the PATH`) {
		t.Fatalf("reply %+v %+v", r, r.Error)
	}
	run, _ := engine.RunIDFor(c.ID)
	if _, err := os.Stat(filepath.Join(home, "runs", run)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the run dir of a refused run: %v", err)
	}
	if n := len(ledgerRecords(t, home, engine.EventCommandRejected)); n != 1 {
		t.Fatalf("%d ledger rejections, want 1", n)
	}
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// A run.create the daemon refuses is rejected in the ledger, with a reply
// that says why, and a redelivery gets the same rejection.
func TestCreateRejectedThroughTheLedger(t *testing.T) {
	home := newHome(t, true)
	startInProc(t, home, nil)
	c := sendCreate(t, home, t.TempDir(), "x", wfBuildGate, testVars(nil), nil)
	r := waitReply(t, home, c.ID, 10*time.Second)
	if r.OK || r.Error == nil || r.Error.Code != "bad_command" || !strings.Contains(r.Error.Message, "not a git repository") {
		t.Fatalf("reply %+v %+v", r, r.Error)
	}
	rej := ledgerRecords(t, home, engine.EventCommandRejected)
	if len(rej) != 1 || rej[0].Cause != "cmd:"+c.ID {
		t.Fatalf("ledger rejections %v", rej)
	}
	// The ledger has the daemon's real reason, not the engine's verdict on
	// an empty create, and the command's via.
	var d engine.CommandRejected
	if err := json.Unmarshal(rej[0].Data, &d); err != nil {
		t.Fatal(err)
	}
	if d.Reason != r.Error.Message || !strings.Contains(d.Reason, "not a git repository") || d.Code != "bad_command" || d.Command != engine.CmdRunCreate {
		t.Fatalf("ledger rejection %+v, reply %q", d, r.Error.Message)
	}
	if rej[0].Actor.Via != "cli" || rej[0].Actor.Kind != "human" {
		t.Fatalf("ledger rejection actor %+v", rej[0].Actor)
	}
	run, _ := engine.RunIDFor(c.ID)
	if _, err := os.Stat(filepath.Join(home, "runs", run, "env.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("env.json of a rejected run: %v", err)
	}
	os.Remove(filepath.Join(home, "replies", c.ID+".json"))
	resend(t, home, c)
	again := waitReply(t, home, c.ID, 10*time.Second)
	if again.OK || again.Error.Code != "bad_command" || again.Error.Message != r.Error.Message {
		t.Fatalf("redelivered reply %+v", again.Error)
	}
	if n := len(ledgerRecords(t, home, engine.EventCommandRejected)); n != 1 {
		t.Fatalf("%d rejections after redelivery, want 1", n)
	}
}

// wfFake has a fake agent with a prompt file and a built-in prompt, and an
// agent whose runner, not installed, falls back to fake.
const wfFake = `{"version": 1,
  "agents": {"bot": {"runner": "fake", "scripts": "fake"}, "alt": {"runner": "codex", "fallback": "fake", "scripts": "fake"}},
  "stages": [
    {"id": "spec", "type": "agent", "agent": "bot", "access": "read", "prompt": "prompts/spec.md", "produces": ["spec"]},
    {"id": "implement", "type": "agent", "agent": "alt", "access": "write", "prompt": "builtin:implement", "needs": ["spec"]}
]}`

// fakeArgs is a with wfFake and the files it needs.
func fakeArgs(a CreateArgs) CreateArgs {
	a.Workflow = []byte(wfFake)
	a.Files = map[string][]byte{
		"prompts/spec.md":  []byte("Write the spec.\n"),
		"fake/spec.json":   []byte(`[{"exit": 0}]`),
		"fake/spec.2.json": []byte(`[{"exit": 1}]`),
	}
	return a
}

// The prompt files and scripts a run.create carries, and the built-in
// prompts its workflow uses, are stored as blobs and journaled as digests by
// path; the runner chosen for each agent is journaled, a fallback to fake
// included.
func TestPrepareCreateAgentFiles(t *testing.T) {
	home := newHome(t, true)
	repo, _ := initRepo(t)
	blobs := blob.New(home)
	args := fakeArgs(CreateArgs{Repo: repo, Intent: "x", Env: CreateEnv{Vars: testVars(nil)}})
	out, err := prepareCreate(home, blobs, id.New("cmd"), mustJSON(args), true)
	if err != nil {
		t.Fatal(err)
	}
	var rc engine.RunCreated
	if err := json.Unmarshal(out, &rc); err != nil {
		t.Fatal(err)
	}
	builtin, _ := workflow.BuiltinPrompt("implement")
	want := map[string]string{
		"prompts/spec.md":   "Write the spec.\n",
		"fake/spec.json":    `[{"exit": 0}]`,
		"fake/spec.2.json":  `[{"exit": 1}]`,
		"builtin:implement": string(builtin),
	}
	if len(rc.Files) != len(want) {
		t.Fatalf("files %v", rc.Files)
	}
	for path, content := range want {
		d, ok := rc.Files[path]
		if !ok {
			t.Fatalf("no file %s in %v", path, rc.Files)
		}
		if got := readBlob(t, blobs, d); got != content {
			t.Errorf("blob of %s = %q, want %q", path, got, content)
		}
	}
	if len(rc.Runners) != 2 || rc.Runners["bot"] != workflow.RunnerFake || rc.Runners["alt"] != workflow.RunnerFake {
		t.Fatalf("runners %v", rc.Runners)
	}
}
