package cli

import (
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ravistakumar/jackstay/engine"
)

// answerCmd is `jackstay answer <gate> <text|-> [--run RUN] [--choice N]`:
// it answers an agent's question gate (a jackstay_ask_human question, or a
// blocked completion). A question with options takes one of them, by its
// text or by its number (--choice N, from 1); one without takes any
// non-blank text of at most engine.MaxAnswerBytes, "-" reading it from
// stdin.
func answerCmd(c *cmd, args []string) int {
	fs := c.flags()
	run := fs.String("run", "", "")
	choice := fs.Int("choice", 0, "")
	pos, err := c.parse(fs, args)
	if err != nil {
		return c.usage("%v", err)
	}
	if c.inAgentSession() {
		return c.refuseAgent()
	}
	switch {
	case *choice != 0 && len(pos) != 1:
		return c.usage("name one gate; --choice gives the answer")
	case *choice == 0 && len(pos) != 2:
		return c.usage("name one gate and the answer (- reads it from stdin)")
	}
	g, code := findGate(c, pos[0], *run)
	if code != ExitOK {
		return code
	}
	if g.Kind != engine.GateQuestion {
		return c.usage("gate %s is not a question: %s", g.Gate, gateCommand(g.Gate, g.Kind, g.Options))
	}
	var text string
	switch {
	case *choice != 0:
		if len(g.Options) == 0 {
			return c.usage("gate %s takes a free answer, not --choice", g.Gate)
		}
		if *choice < 1 || *choice > len(g.Options) {
			return c.usage("gate %s has options 1 to %d, not %d", g.Gate, len(g.Options), *choice)
		}
		text = g.Options[*choice-1]
	case pos[1] == "-":
		if c.env.Stdin == nil {
			return c.fail("no stdin to read the answer from")
		}
		b, err := io.ReadAll(io.LimitReader(c.env.Stdin, engine.MaxAnswerBytes+2))
		if err != nil {
			return c.fail("reading the answer: %v", err)
		}
		text = strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	default:
		text = pos[1]
	}
	if len(g.Options) > 0 {
		if !slices.Contains(g.Options, text) {
			n, err := strconv.Atoi(text)
			if err != nil || n < 1 || n > len(g.Options) {
				return c.usage("gate %s takes %s (or its number), not %q", g.Gate, orList(g.Options), text)
			}
			text = g.Options[n-1]
		}
	} else if p := answerProblem(text); p != "" {
		return c.usage("%s", p)
	}
	return sendDecision(c, g, text, "")
}

// answerProblem says what is wrong with a free answer, or "".
func answerProblem(text string) string {
	switch {
	case strings.TrimSpace(text) == "":
		return "the answer is empty"
	case len(text) > engine.MaxAnswerBytes:
		return fmt.Sprintf("the answer is %d bytes; at most %d", len(text), engine.MaxAnswerBytes)
	case !utf8.ValidString(text):
		return "the answer is not valid UTF-8"
	}
	return ""
}

// findGate finds open gate id, in run if it is not empty. code is not
// ExitOK when it is reported missing or ambiguous.
func findGate(c *cmd, id, run string) (g gateJSON, code int) {
	l, err := readLedger(c.env.Home)
	if err != nil {
		return g, c.fail("%v", err)
	}
	gates, err := openGates(c.env.Home, l, run)
	if err != nil {
		return g, c.fail("%v", err)
	}
	var found []gateJSON
	var runs []string
	for _, x := range gates {
		if x.Gate == id {
			found = append(found, x)
			runs = append(runs, x.Run)
		}
	}
	switch len(found) {
	case 0:
		if why := closedGate(c.env.Home, l, run, id); why != "" {
			return g, c.fail("%s", why)
		}
		if run != "" {
			return g, c.fail("no open gate %q in run %s", id, run)
		}
		return g, c.fail("no open gate %q (see: jackstay gates)", id)
	case 1:
		return found[0], ExitOK
	}
	return g, c.usage("gate %s is open in %d runs (%s): say which with --run", id, len(found), strings.Join(runs, ", "))
}

// closedGate says why gate id is not open, if a run (run, or else any
// unsealed run) has a gate of that id that was open once: decided,
// superseded (the engine closed it, as a straggler gate is closed when the
// process holding the worktree exits) or expired. It returns "" when no
// run has such a gate. A decision racing the engine's own close is
// therefore told what happened, not that the gate does not exist.
func closedGate(home string, l *ledgerView, run, id string) string {
	runs := l.Runs
	if run != "" {
		lr, err := l.resolve(run)
		if err != nil {
			return ""
		}
		runs = []*ledgerRun{lr}
	}
	for _, lr := range runs {
		if lr.Sealed && run == "" {
			continue
		}
		v, err := lr.open(home)
		if err != nil {
			continue
		}
		g, ok := v.State.Gates[id]
		if !ok || g.Status == engine.GateStatusOpen {
			continue
		}
		how := string(g.Status)
		if g.Status == engine.GateStatusDecided {
			how = fmt.Sprintf("decided (%s)", g.Choice)
		}
		return fmt.Sprintf("gate %q in run %s is no longer open: %s (see: jackstay status %s)", id, lr.ID, how, lr.ID)
	}
	return ""
}

// gateCommand is the command that answers open gate id of kind with
// options: `jackstay answer` for a question, `jackstay approve` for an
// approval, else `jackstay decide <id> <a|b|c>` (a budget gate's extend
// or stop, an ambiguity gate's succeeded, failed or rerun).
func gateCommand(id, kind string, options []string) string {
	switch {
	case kind == engine.GateQuestion && len(options) == 0:
		return "jackstay answer " + id + ` "<answer>"`
	case kind == engine.GateQuestion:
		return "jackstay answer " + id + " " + strings.Join(options, "|")
	case isApproval(options) || len(options) == 0:
		return "jackstay approve " + id
	}
	return "jackstay decide " + id + " " + strings.Join(options, "|")
}
