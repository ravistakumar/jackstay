package daemon

import (
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/engine"
)

// An agent stage runs through the daemon: the supervisor starts the fake
// agent (this test binary, as `jackstay fake-agent`), which starts the tool
// server (as `jackstay mcp`), calls a tool and completes. TestMain
// dispatches both by their first argument, since a run's processes get the
// run's environment, not the test's.
func TestAgentStageRuns(t *testing.T) {
	home := newHome(t, true)
	repo, _ := initRepo(t)
	startInProc(t, home, nil)

	wf := `{"version": 1, "agents": {"bot": {"runner": "fake", "scripts": "fake"}},
  "stages": [{"id": "look", "type": "agent", "agent": "bot", "access": "read", "prompt": "builtin:spec", "produces": ["notes"]}]}`
	args := CreateArgs{Repo: repo, Intent: "Look around", Workflow: []byte(wf), Env: CreateEnv{Vars: testVars(nil)},
		Files: map[string][]byte{"fake/look.json": []byte(`[
  {"tool": {"name": "jackstay_artifact_write", "args": {"name": "notes", "content": "looked\n"}}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "looked"}}}
]`)}}
	c := send(t, home, engine.CmdRunCreate, "", args)
	if r := waitReply(t, home, c.ID, 20*time.Second); !r.OK {
		t.Fatalf("run.create reply: %+v %+v", r, r.Error)
	}
	run, _ := engine.RunIDFor(c.ID)
	eventually(t, 30*time.Second, "the run to end", func() bool {
		return runState(t, home, run).Status.Terminal()
	})
	s := runState(t, home, run)
	if s.Status != engine.StatusCompleted {
		t.Fatalf("run %s is %s, want completed: %s", run, s.Status, s.Reason)
	}
	if _, ok := s.Artifacts["notes"]; !ok {
		t.Fatalf("no notes artifact: %+v", s.Artifacts)
	}
}
