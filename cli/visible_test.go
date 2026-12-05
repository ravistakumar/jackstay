package cli

import (
	"encoding/json"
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
