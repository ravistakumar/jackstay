package crashtest

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravistakumar/jackstay/daemon"
	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/standin"
)

// agentSecretScript has the fake agent repeat a secret value in a note, an
// artifact and its completion summary, as an agent that read it from the
// environment might.
var agentSecretScript = []byte(`[
  {"tool": {"name": "jackstay_note", "args": {"text": "token ` + secretValue + `"}}},
  {"tool": {"name": "jackstay_artifact_write", "args": {"name": "notes", "content": "the token is ` + secretValue + `\n"}}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "used ` + secretValue + `"}}}
]`)

// TestAgentSecretsScrubbed: what an agent sends through its tools reaches
// the journal and the blob store with the env.secret value replaced, and
// once the run is sealed no file under the data directory holds it but the
// fake agent's own script, which the run stores as written.
func TestAgentSecretsScrubbed(t *testing.T) {
	if testing.Short() {
		t.Skip("runs a real daemon; skipped with -short")
	}
	w := newWorld(t)
	w.waitStarted(w.startDaemon())
	wf := `{"version": 1, "env": {"secret": ["TOKEN"]},
  "agents": {"bot": {"runner": "fake", "scripts": "fake"}},
  "stages": [
  {"id": "ask", "type": "agent", "agent": "bot", "access": "read", "prompt": "builtin:spec", "produces": ["notes"], "timeout": "10m"}
]}`
	args := daemon.CreateArgs{Repo: w.repo, Intent: "secret agent", Workflow: []byte(wf),
		Files: map[string][]byte{"fake/ask.1.1.json": agentSecretScript},
		Env: daemon.CreateEnv{Vars: map[string]string{"PATH": standin.PathWithoutAgents(), "TOKEN": secretValue},
			Secret: []string{"TOKEN"}}}
	c := w.send(engine.CmdRunCreate, "", args)
	run, err := engine.RunIDFor(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	w.eventually(driveTimeout, run+" sealed", func() bool { return w.sealed(run) })
	env := filepath.Join(w.home, "runs", run, daemon.EnvFile)
	w.eventually(driveTimeout, "env.json removed", func() bool {
		_, err := os.Stat(env)
		return os.IsNotExist(err)
	})
	s := w.state(run)
	if s.Status != engine.StatusCompleted {
		t.Fatalf("%s is %s\n%s", run, s.Status, w.diag(run))
	}
	filepath.WalkDir(w.home, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		b, _ := os.ReadFile(path)
		if bytes.Contains(b, []byte(secretValue)) && !bytes.Equal(b, agentSecretScript) {
			t.Errorf("%s holds the secret value:\n%s", path, b)
		}
		return nil
	})
	journal, err := os.ReadFile(filepath.Join(w.home, "runs", run, "events.log"))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(journal), "[env.secret TOKEN]"); n < 2 { // the note and the summary
		t.Errorf("the journal has %d placeholders, want the note's and the summary's\n%s", n, journal)
	}
	if code, out, errOut := w.jackstay("show", run); code != 0 || !strings.Contains(out, "secret value") {
		t.Errorf("jackstay show: exit %d, no masked count\n%s%s", code, out, errOut)
	}
	if code, out, errOut := w.jackstay("verify", run); code != 0 {
		t.Errorf("jackstay verify: exit %d\n%s%s", code, out, errOut)
	}
}
