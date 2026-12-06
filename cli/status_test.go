package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/journal"
)

// With a gate open and no daemon: status lists the run as blocked on it,
// status <run> lists the stages, gates lists the gate with its digest, and
// --json gives the same as valid JSON.
func TestStatusAndGatesWithoutDaemon(t *testing.T) {
	f := newFixture(t, false)
	g := waitGate(t, f.home, f.run)

	r := cliRun(t, f.env, "status")
	if r.code != 0 {
		t.Fatalf("%+v", r)
	}
	lines := strings.Split(strings.TrimSpace(r.out), "\n")
	if len(lines) != 1 {
		t.Fatalf("status lines %q", lines)
	}
	fields := strings.Fields(lines[0])
	if fields[0] != f.run || fields[1] != "running" || fields[2] != "approve.1" || fields[3] != "blocked:"+g.ID {
		t.Fatalf("status line %q", lines[0])
	}

	r = cliRun(t, f.env, "status", f.run)
	if r.code != 0 {
		t.Fatalf("%+v", r)
	}
	for _, want := range []string{"run " + f.run, "status running", "intent Add the f file", "build.1", "succeeded", "approve.1", "jackstay approve " + g.ID} {
		if !strings.Contains(r.out, want) {
			t.Fatalf("status %s: no %q in\n%s", f.run, want, r.out)
		}
	}

	r = cliRun(t, f.env, "status", "--json")
	var list []statusJSON
	decodeJSON(t, r.out, &list)
	if len(list) != 1 || list[0].Run != f.run || list[0].Status != "running" || !list[0].Blocked || len(list[0].OpenGates) != 1 {
		t.Fatalf("status --json %+v", list)
	}
	r = cliRun(t, f.env, "status", "--json", f.run)
	var one statusJSON
	decodeJSON(t, r.out, &one)
	if one.Run != f.run || len(one.Stages) != 2 || one.Stages[0].Stage != "build" || one.Stages[0].Result != "succeeded" || one.Stages[1].Gate != g.ID {
		t.Fatalf("status --json run %+v", one)
	}

	r = cliRun(t, f.env, "gates")
	if r.code != 0 {
		t.Fatalf("%+v", r)
	}
	fields = strings.Fields(strings.TrimSpace(r.out))
	if len(fields) < 4 || fields[0] != g.ID || fields[1] != f.run || fields[2] != "approval" || fields[3] != g.Subject.Digest {
		t.Fatalf("gates %q, want %s %s approval %s", r.out, g.ID, f.run, g.Subject.Digest)
	}
	r = cliRun(t, f.env, "gates", "--json", f.run)
	var gates []gateJSON
	decodeJSON(t, r.out, &gates)
	if len(gates) != 1 || gates[0].Gate != g.ID || gates[0].Digest != g.Subject.Digest || gates[0].Run != f.run {
		t.Fatalf("gates --json %+v", gates)
	}

	// Unknown runs are an error; a prefix that names one run is enough.
	if r := cliRun(t, f.env, "status", "run_nope"); r.code != 1 || !strings.Contains(r.errOut, "no run") {
		t.Fatalf("%+v", r)
	}
	if r := cliRun(t, f.env, "status", f.run[:12]); r.code != 0 || !strings.Contains(r.out, f.run) {
		t.Fatalf("%+v", r)
	}
}

// A completed run shows as completed in status; with no runs at all status
// prints nothing and gates says there are none.
func TestStatusCompletedAndEmpty(t *testing.T) {
	home := newHome(t)
	env, _, _ := testEnv(t, home, t.TempDir())
	// stdout stays empty for scripts; stderr says how to start.
	if r := cliRun(t, env, "status"); r.code != 0 || r.out != "" || !strings.Contains(r.errOut, `no runs yet; start one with: jackstay run "<intent>"`) {
		t.Fatalf("%+v", r)
	}
	if r := cliRun(t, env, "status", "--json"); r.code != 0 || strings.TrimSpace(r.out) != "[]" {
		t.Fatalf("%+v", r)
	}
	if r := cliRun(t, env, "gates", "--json"); r.code != 0 || strings.TrimSpace(r.out) != "[]" {
		t.Fatalf("%+v", r)
	}
	if r := cliRun(t, env, "gates"); r.code != 0 || r.out != "" || !strings.Contains(r.errOut, "no open gates") {
		t.Fatalf("%+v", r)
	}
}

// A failed command stage shows its exit code once, not "exit 1 … exit exit
// status 1"; a stage still active when its run ended is shown as cancelled.
func TestPrintRunStageResults(t *testing.T) {
	var out bytes.Buffer
	c := &cmd{name: "status", env: Env{Stdout: &out, Stderr: &out}}
	one, term := 1, 143
	c.printRun(statusJSON{Run: "run_x", Status: "cancelled", Stages: []stageJSON{
		{Stage: "test", Visit: 1, Kind: "command", Result: "failed", Reason: "exit exit status 1", Code: &one},
		{Stage: "slow", Visit: 1, Kind: "command", Result: "cancelled", Code: &term},
	}})
	got := out.String()
	if strings.Contains(got, "exit exit") {
		t.Errorf("redundant exit reason:\n%s", got)
	}
	if !strings.Contains(got, "✖ test.1         command  failed    exit 1") {
		t.Errorf("failed row:\n%s", got)
	}
	if !strings.Contains(got, "■ slow.1         command  cancelled exit 143") {
		t.Errorf("cancelled row:\n%s", got)
	}
}

// A stage still active when its run failed (an effect after the decision
// failed, such as the gate check) is shown as failed, not active.
func TestStagesOfFailedRunAreNotActive(t *testing.T) {
	v := &runView{State: engine.RunState{Status: engine.StatusFailed}}
	v.Records = []journal.Record{{Type: engine.EventStageEntered, Stage: "review", Visit: 1, Data: []byte(`{"kind":"gate"}`)}}
	got := stages(v, nil)
	if len(got) != 1 || got[0].Result != "failed" {
		t.Fatalf("stages = %+v", got)
	}
}
