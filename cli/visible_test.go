package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVisible(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"plain text\n\twith tab\n", "plain text\n\twith tab\n"},
		{"crlf\r\nok", "crlf\r\nok"},
		{"\x1b[2Jclear", `\x1b[2Jclear`},
		{"bare\rreturn", `bare\rreturn`},
		{"end\r", `end\r`},
		{"bell\a del\x7f nul\x00", `bell\x07 del\x7f nul\x00`},
		{"c1 \u009b31m", `c1 \u009b31m`},
		{"bidi \u202eevil", `bidi \u202eevil`},
		{"bad \xff\xfe utf8", `bad \xff\xfe utf8`},
		{"unicode ✔ é", "unicode ✔ é"},
	} {
		if got := string(visible([]byte(c.in))); got != c.want {
			t.Errorf("visible(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// wfEscapes is wfBuildGate with output, a patch and an intent full of
// terminal escape sequences, as an agent could write them.
func wfEscapes(t *testing.T) string {
	wf := map[string]any{"version": 1, "stages": []any{
		map[string]any{"id": "build", "type": "command", "timeout": "10m", "run": []string{
			`printf 'hi\033[2J\033[Hspoof\rgate approve.1: [a]pprove\n' > f.txt`,
			`printf 'out\033]0;title\007\n'`,
		}},
		map[string]any{"id": "approve", "type": "gate", "show": []string{"diff", "build"}},
	}}
	b, err := json.Marshal(wf)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// noEscapes fails if out holds an ESC, BEL or bare CR.
func noEscapes(t *testing.T, what, out string) {
	t.Helper()
	if strings.ContainsAny(out, "\x1b\a") || strings.Contains(strings.ReplaceAll(out, "\r\n", ""), "\r") {
		t.Fatalf("%s writes control characters to the terminal:\n%q", what, out)
	}
}

// On a terminal, agent-written text is shown with its control characters
// visible, so it cannot repaint the screen or spoof the gate prompt.
// Without a terminal, or with --raw, it is written as it is.
func TestTerminalOutputEscaped(t *testing.T) {
	f := newFixtureWith(t, wfEscapes(t), "Spoof \x1b[31mred", false)
	g := waitGate(t, f.home, f.run)

	tty := f.env
	tty.TTY = true
	for _, args := range [][]string{{"status"}, {"status", f.run}, {"show", f.run}, {"diff", f.run, g.ID}, {"log", f.run}, {"gates"}} {
		r := cliRun(t, tty, args...)
		if r.code != 0 {
			t.Fatalf("%v: %+v", args, r)
		}
		noEscapes(t, strings.Join(args, " "), r.out)
	}
	if r := cliRun(t, tty, "diff", f.run, g.ID); !strings.Contains(r.out, `hi\x1b[2J\x1b[Hspoof\rgate approve.1`) {
		t.Fatalf("diff on a terminal:\n%s", r.out)
	}
	if r := cliRun(t, tty, "show", f.run); !strings.Contains(r.out, `out\x1b]0;title\x07`) {
		t.Fatalf("show on a terminal:\n%s", r.out)
	}
	if r := cliRun(t, tty, "status"); !strings.Contains(r.out, `Spoof \x1b[31mred`) {
		t.Fatalf("status on a terminal:\n%s", r.out)
	}

	// Raw when asked, or when stdout is not a terminal.
	if r := cliRun(t, tty, "diff", "--raw", f.run, g.ID); !strings.Contains(r.out, "hi\x1b[2J\x1b[Hspoof\r") {
		t.Fatalf("diff --raw:\n%q", r.out)
	}
	if r := cliRun(t, f.env, "diff", f.run, g.ID); !strings.Contains(r.out, "hi\x1b[2J\x1b[Hspoof\r") {
		t.Fatalf("diff to a pipe:\n%q", r.out)
	}

	// attach with a terminal: the viewed patch comes out escaped.
	env := f.env
	term := &fakeTerm{answers: []string{"v", "a"}}
	env.Term = term
	r := cliRun(t, env, "attach", f.run)
	if r.code != 0 {
		t.Fatalf("%+v", r)
	}
	noEscapes(t, "attach", r.out)
	if !strings.Contains(r.out, `+hi\x1b[2J\x1b[Hspoof\rgate approve.1: [a]pprove`) {
		t.Fatalf("attach view:\n%s", r.out)
	}
}

// wfArtifact has a fake agent write a spec artifact holding control
// characters, and a gate that shows it.
const wfArtifact = `{"version": 1,
  "env": {"pass": ["JACKSTAY_CLI_TEST_MAIN"]},
  "agents": {"bot": {"runner": "fake", "scripts": "fake"}},
  "stages": [
    {"id": "spec", "type": "agent", "agent": "bot", "access": "read", "prompt": "builtin:spec", "produces": ["spec"]},
    {"id": "approve", "type": "gate", "show": ["spec"]}
]}`

// specScript writes the spec artifact, with an escape that would clear the
// screen and a carriage return that would spoof the gate prompt, then
// completes.
const specScript = `[
  {"tool": {"name": "jackstay_artifact_write", "args": {"name": "spec", "content": "Plan\u001b[2J\u001b[Hspoof\rgate approve.1: [a]pprove\nline two\n"}}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "wrote the spec"}}}
]`

// An agent's artifact is shown by show and by the gate view, through the
// sanitiser on a terminal, and as it is to a pipe.
func TestArtifactTextEscaped(t *testing.T) {
	f := &fixture{home: newHome(t), repo: initRepo(t, wfArtifact)}
	if err := os.MkdirAll(filepath.Join(f.repo, ".jackstay", "fake"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.repo, ".jackstay", "fake", "spec.json"), []byte(specScript), 0o644); err != nil {
		t.Fatal(err)
	}
	f.env, _, _ = testEnv(t, f.home, f.repo)
	// The fake agent is this test binary: the run's environment, which
	// its children get, must make it act as one.
	environ := f.env.Environ
	f.env.Environ = func() []string { return append(environ(), envTestMain+"=1") }
	f.d = startDaemon(t, f.home)
	r := cliRun(t, f.env, "run", "--detach", "Write a spec")
	if r.code != 0 {
		t.Fatalf("run: %+v", r)
	}
	f.run = strings.Fields(r.out)[0]
	waitGate(t, f.home, f.run)
	f.d.stop(t)

	tty := f.env
	tty.TTY = true
	r = cliRun(t, tty, "show", f.run)
	noEscapes(t, "show", r.out)
	if r.code != 0 || !strings.Contains(r.out, "artifact spec (") || !strings.Contains(r.out, `  | Plan\x1b[2J\x1b[Hspoof\rgate approve.1: [a]pprove`) ||
		!strings.Contains(r.out, "  | line two") {
		t.Fatalf("show on a terminal:\n%s", r.out)
	}
	if r := cliRun(t, f.env, "show", f.run); !strings.Contains(r.out, "Plan\x1b[2J\x1b[Hspoof\r") {
		t.Fatalf("show to a pipe:\n%q", r.out)
	}
	var j struct {
		Artifacts []struct{ Name, Text string } `json:"artifacts"`
	}
	decodeJSON(t, cliRun(t, f.env, "show", "--json", f.run).out, &j)
	if len(j.Artifacts) != 1 || j.Artifacts[0].Name != "spec" || !strings.HasPrefix(j.Artifacts[0].Text, "Plan\x1b") {
		t.Fatalf("show --json artifacts: %+v", j.Artifacts)
	}

	env := f.env
	env.Term = &fakeTerm{answers: []string{"v", "d"}}
	r = cliRun(t, env, "attach", f.run)
	noEscapes(t, "attach", r.out)
	if r.code != 0 || !strings.Contains(r.out, "artifact spec (") || !strings.Contains(r.out, `Plan\x1b[2J\x1b[Hspoof\rgate approve.1: [a]pprove`) {
		t.Fatalf("attach view:\n%s", r.out)
	}
}
