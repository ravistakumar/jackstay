package cli

import (
	"slices"
	"strings"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/shim"
)

// AgentVar is the variable the harness sets in an agent's environment.
// With it set to 1, approve, reject and decide refuse.
const AgentVar = shim.AgentVar

// inAgentSession reports whether the CLI runs inside an agent session.
func (c *cmd) inAgentSession() bool { return c.env.Getenv(AgentVar) == "1" }

// refuseAgent reports the refusal of a decision inside an agent session.
func (c *cmd) refuseAgent() int {
	return c.refuse("refusing to record a decision from inside an agent session (%s=1): gates are for people", AgentVar)
}

func approveCmd(c *cmd, args []string) int { return decideGateCmd(c, args, engine.ChoiceApprove) }
func rejectCmd(c *cmd, args []string) int  { return decideGateCmd(c, args, engine.ChoiceReject) }

// decideCmd is `jackstay decide <gate> <choice>`: it sends any one of the
// gate's own options, such as succeeded, failed or rerun for the ambiguity
// gate a lost run-once stage opens.
func decideCmd(c *cmd, args []string) int { return decideGateCmd(c, args, "") }

// decideGateCmd is `jackstay approve`, `reject` and `decide`. choice is the
// fixed choice of approve and reject; "" (decide) takes it from the second
// positional argument.
func decideGateCmd(c *cmd, args []string, choice string) int {
	fs := c.flags()
	run := fs.String("run", "", "")
	comment := fs.String("comment", "", "")
	pos, err := c.parse(fs, args)
	if err != nil {
		return c.usage("%v", err)
	}
	if c.inAgentSession() {
		return c.refuseAgent()
	}
	switch {
	case choice != "" && len(pos) != 1:
		return c.usage("name one gate")
	case choice == "" && len(pos) != 2:
		return c.usage("name one gate and one of its options")
	case choice == "":
		choice = pos[1]
	}
	if choice == engine.ChoiceReject && strings.TrimSpace(*comment) == "" {
		return c.usage("a rejection needs --comment saying why")
	}
	g, code := findGate(c, pos[0], *run)
	if code != ExitOK {
		return code
	}
	if g.Kind == engine.GateQuestion {
		return c.usage("gate %s is a question: %s", g.Gate, gateCommand(g.Gate, g.Kind, g.Options))
	}
	if !slices.Contains(g.Options, choice) {
		if c.name == "decide" {
			return c.usage("gate %s takes %s, not %q", g.Gate, orList(g.Options), choice)
		}
		return c.usage("gate %s takes %s, not %s: %s", g.Gate, orList(g.Options), choice, gateCommand(g.Gate, g.Kind, g.Options))
	}
	return sendDecision(c, g, choice, *comment)
}

// sendDecision sends gate.decide for g, echoing its digest as seen.
func sendDecision(c *cmd, g gateJSON, choice, comment string) int {
	if c.inAgentSession() {
		return c.refuseAgent()
	}
	_, reply, code := c.send(engine.CmdGateDecide, g.Run, engine.GateDecideArgs{
		Gate: g.Gate, Choice: choice, Comment: comment, Seen: g.Digest,
	})
	if reply == nil {
		return code
	}
	if !reply.OK {
		return c.rejected(reply)
	}
	switch {
	case g.Kind == engine.GateQuestion:
		c.out("answered %s (run %s)", g.Gate, g.Run)
	case choice == engine.ChoiceApprove:
		c.out("approved %s (run %s)", g.Gate, g.Run)
	case choice == engine.ChoiceReject:
		c.out("rejected %s (run %s)", g.Gate, g.Run)
	default:
		c.out("decided %s: %s (run %s)", g.Gate, choice, g.Run)
	}
	return ExitOK
}

// isApproval reports whether options are those of an approval gate, which
// approve and reject answer.
func isApproval(options []string) bool {
	return slices.Equal(options, []string{engine.ChoiceApprove, engine.ChoiceReject})
}

// orList joins options as "a, b or c".
func orList(options []string) string {
	switch len(options) {
	case 0:
		return "no options"
	case 1:
		return options[0]
	}
	return strings.Join(options[:len(options)-1], ", ") + " or " + options[len(options)-1]
}
