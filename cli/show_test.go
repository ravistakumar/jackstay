package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravistakumar/jackstay/engine"
)

// show prints the run and each attempt with its exit code and the tail of
// its output; --json is valid JSON with the same.
func TestShow(t *testing.T) {
	f := newFixture(t, true)
	r := cliRun(t, f.env, "show", f.run)
	if r.code != 0 {
		t.Fatalf("%+v", r)
	}
	for _, want := range []string{"run " + f.run, "status completed", "attempt build.1.a1 exited 0", "built"} {
		if !strings.Contains(r.out, want) {
			t.Fatalf("no %q in\n%s", want, r.out)
		}
	}
	r = cliRun(t, f.env, "show", "--json", f.run)
	var v showJSON
	decodeJSON(t, r.out, &v)
	if v.Run != f.run || v.Status != "completed" || len(v.Attempts) != 1 || v.Attempts[0].Code != 0 || !strings.Contains(v.Attempts[0].StdoutTail, "built") {
		t.Fatalf("show --json %+v", v)
	}

	// A deleted stdout blob is shown as missing.
	s := state(t, f.home, f.run)
	ref := s.Attempts["build.1.a1"].Stdout
	os.Remove(filepath.Join(f.home, "blobs", "sha256", ref.SHA256[:2], ref.SHA256))
	r = cliRun(t, f.env, "show", f.run)
	if r.code != 0 || !strings.Contains(r.out, "missing") {
		t.Fatalf("%+v", r)
	}
}

// diff prints the patch stored for a gate, and with no gate the change
// base..head computed now.
func TestDiff(t *testing.T) {
	f := newFixture(t, true)
	g := "approve.1"
	r := cliRun(t, f.env, "diff", f.run, g)
	if r.code != 0 || !strings.Contains(r.out, "+++ b/f.txt") || !strings.Contains(r.out, "+hi") {
		t.Fatalf("%+v", r)
	}
	live := cliRun(t, f.env, "diff", f.run)
	if live.code != 0 || live.out != r.out {
		t.Fatalf("live diff %+v\nwant\n%s", live, r.out)
	}
	if r := cliRun(t, f.env, "diff", f.run, "nope.1"); r.code != 1 || !strings.Contains(r.errOut, "no gate") {
		t.Fatalf("%+v", r)
	}
}

// log prints one line per record; --raw prints the stored lines exactly.
func TestLog(t *testing.T) {
	f := newFixture(t, true)
	r := cliRun(t, f.env, "log", f.run)
	if r.code != 0 {
		t.Fatalf("%+v", r)
	}
	lines := strings.Split(strings.TrimSpace(r.out), "\n")
	n := len(state(t, f.home, f.run).Seen) // at least the causes
	if len(lines) < n || !strings.HasPrefix(lines[0], "1 ") || !strings.Contains(lines[0], "run.created") {
		t.Fatalf("log:\n%s", r.out)
	}
	if last := lines[len(lines)-1]; !strings.Contains(last, "run.completed") {
		t.Fatalf("last line %q", last)
	}
	raw := cliRun(t, f.env, "log", "--raw", f.run)
	file, err := os.ReadFile(filepath.Join(f.home, "runs", f.run, "events.log"))
	if err != nil {
		t.Fatal(err)
	}
	if raw.code != 0 || !bytes.Equal([]byte(raw.out), file) {
		t.Fatalf("--raw differs from the file (code %d)", raw.code)
	}
}

// A diff with no changes prints nothing on stdout, so a pipe stays empty,
// and says so on stderr, so a person is not left wondering.
func TestDiffEmptySaysSo(t *testing.T) {
	f := newFixtureWith(t, `{"version": 1, "stages": [
  {"id": "build", "type": "command", "run": ["echo nothing to change"]},
  {"id": "approve", "type": "gate", "show": ["diff"]}
]}`, "Change nothing", false)
	for _, args := range [][]string{{"diff", f.run, "approve.1"}, {"diff", f.run}} {
		r := cliRun(t, f.env, args...)
		if r.code != 0 || r.out != "" || !strings.Contains(r.errOut, "no changes") {
			t.Fatalf("%v: %+v", args, r)
		}
	}
	// attach's [v]iew says so too.
	env := f.env
	env.Term = &fakeTerm{answers: []string{"v", "d"}}
	if r := cliRun(t, env, "attach", f.run); !strings.Contains(r.out, "shows") || !strings.Contains(r.out, "  no changes\n") {
		t.Fatalf("attach view: %+v", r)
	}
}

// show prints the end of a failed attempt's stderr, where most tools say
// why they failed; status --json gives the reason once, without "exit exit".
func TestShowStderrOfFailedAttempt(t *testing.T) {
	home := newHome(t)
	repo := initRepo(t, `{"version": 1, "stages": [
  {"id": "build", "type": "command", "run": ["echo to-stdout", "echo why-it-failed >&2; exit 1"]}
]}`)
	env, _, _ := testEnv(t, home, repo)
	startDaemon(t, home)
	r := cliRun(t, env, "run", "--detach", "Fail loudly")
	if r.code != 0 {
		t.Fatalf("run: %+v", r)
	}
	run := strings.Fields(r.out)[0]
	waitStatus(t, home, run, engine.StatusFailed)
	r = cliRun(t, env, "show", run)
	if r.code != 0 || !strings.Contains(r.out, "  | to-stdout\n") || !strings.Contains(r.out, "  ! why-it-failed\n") {
		t.Fatalf("show: %+v", r)
	}
	var v showJSON
	decodeJSON(t, cliRun(t, env, "show", "--json", run).out, &v)
	if len(v.Attempts) != 1 || v.Attempts[0].StderrTail != "why-it-failed\n" {
		t.Fatalf("show --json attempts %+v", v.Attempts)
	}
	var s statusJSON
	decodeJSON(t, cliRun(t, env, "status", "--json", run).out, &s)
	if len(s.Stages) != 1 || s.Stages[0].Reason != "exit status 1" {
		t.Fatalf("status --json stages %+v", s.Stages)
	}
}
