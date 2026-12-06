package cli

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/journal"
)

// attachCmd is `jackstay attach`.
func attachCmd(c *cmd, args []string) int {
	pos, err := c.parse(c.flags(), args)
	if err != nil || len(pos) != 1 {
		return c.usage("name one run")
	}
	return attachRun(c, pos[0])
}

// attachRun follows the run arg names: it prints its transitions so far,
// then each new one as the journal grows, until the run completes (exit 0),
// fails or is cancelled (exit 1), or waits at a gate. At a gate it prompts
// on a terminal with the gate's own options; without one (or inside an
// agent session) it prints the command that answers the gate and exits 0.
func attachRun(c *cmd, arg string) int {
	l, err := readLedger(c.env.Home)
	if err != nil {
		return c.fail("%v", err)
	}
	lr, err := l.resolve(arg)
	if err != nil {
		return c.fail("%v", err)
	}
	printed := 0
	prompted := map[string]bool{}
	waiting := map[string]bool{} // attempts already said to wait on a straggler
	for {
		v, err := lr.open(c.env.Home)
		if err != nil {
			return c.fail("%v", err)
		}
		if len(v.Records) < printed {
			// The journal was removed or replaced while attach followed it
			// (a data directory deleted by hand, say): what it showed no
			// longer matches, so it stops rather than guess.
			if len(v.Records) == 0 {
				return c.fail("run %s: its journal %s is gone", lr.ID, runPath(c.env.Home, lr.ID))
			}
			return c.fail("run %s: its journal %s now has %d records, fewer than the %d already shown; it was replaced", lr.ID, runPath(c.env.Home, lr.ID), len(v.Records), printed)
		}
		skipped := map[uint64]bool{}
		for _, r := range v.Skipped {
			skipped[r.Seq] = true
		}
		for _, r := range v.Records[printed:] {
			line := describe(r)
			if skipped[r.Seq] {
				line = "note " + skipNote(r)
			}
			if line != "" {
				c.out("%s", line)
			}
		}
		printed = len(v.Records)
		if v.FoldErr != nil {
			return c.fail("run %s: %v", lr.ID, v.FoldErr)
		}
		s := v.State
		// An attempt whose child has exited but whose child.lock a process
		// of its own still holds is not journaled as ended: say so once, so
		// a run that does not move is not a mystery.
		for _, w := range childLockWaits(c.env.Home, s) {
			if !waiting[w.Attempt] {
				waiting[w.Attempt] = true
				c.out("%s", w.line())
			}
		}
		switch s.Status {
		case engine.StatusCompleted:
			return ExitOK
		case engine.StatusCancelled:
			return ExitError
		case engine.StatusFailed:
			c.out("the run rests failed; to try again: jackstay retry %s", lr.ID)
			return ExitError
		}
		if id, ok := gateToPrompt(s); ok && !prompted[id] {
			prompted[id] = true
			g := s.Gates[id]
			if g.Prompt != "" {
				c.out("gate %s asks: %s", id, oneLine(g.Prompt))
			}
			if g.Kind == engine.GateQuestion {
				for i, o := range g.Options {
					c.out("  %d) %s", i+1, oneLine(o))
				}
			}
			if c.env.Term == nil || c.inAgentSession() {
				c.out("gate %s open: %s", id, gateCommand(id, g.Kind, g.Options))
				return ExitOK
			}
			if code, done := c.prompt(v, id); done {
				return code
			}
			continue
		}
		time.Sleep(c.env.Poll)
	}
}

// gateToPrompt returns the gate attach prompts at: the first open gate of
// a run that waits on gates, else an open question an agent waits on
// while its attempt still runs.
func gateToPrompt(s engine.RunState) (string, bool) {
	open := s.OpenGates()
	if len(open) == 0 {
		return "", false
	}
	if s.Blocked() {
		return open[0], true
	}
	for _, id := range open {
		if s.Gates[id].Kind == engine.GateQuestion {
			return id, true
		}
	}
	return "", false
}

// prompt asks what to do at gate id of v. done says attach should stop,
// with code; otherwise it goes on following the run.
func (c *cmd) prompt(v *runView, id string) (code int, done bool) {
	g := v.State.Gates[id]
	gj := gateJSON{Run: v.ID, Gate: id, Kind: g.Kind, Digest: g.Subject.Digest, Options: g.Options}
	if g.Kind == engine.GateQuestion {
		return c.promptQuestion(gj)
	}
	if !isApproval(g.Options) {
		return c.promptOptions(gj)
	}
	for {
		ans, err := c.env.Term.ReadLine(fmt.Sprintf("gate %s: [a]pprove [r]eject [v]iew [d]etach > ", id))
		if err != nil {
			return c.fail("reading the answer: %v", err), true
		}
		switch strings.ToLower(strings.TrimSpace(ans)) {
		case "a", "approve":
			if code := sendDecision(c, gj, engine.ChoiceApprove, ""); code != ExitOK {
				return code, true
			}
			return ExitOK, false
		case "r", "reject":
			reason, err := c.env.Term.ReadLine("why (sent as the comment) > ")
			if err != nil {
				return c.fail("reading the answer: %v", err), true
			}
			if strings.TrimSpace(reason) == "" {
				c.out("a rejection needs a reason")
				continue
			}
			if code := sendDecision(c, gj, engine.ChoiceReject, reason); code != ExitOK {
				return code, true
			}
			return ExitOK, false
		case "v", "view":
			if err := c.view(v, id); err != nil {
				c.out("cannot show gate %s: %v", id, err)
			}
		case "d", "detach":
			c.out("detached; gate %s stays open: %s", id, gateCommand(id, g.Kind, g.Options))
			return ExitOK, true
		default:
			c.out("answer a, r, v or d")
		}
	}
}

// promptOptions asks for one of the options of a gate that is not an
// approval, such as the succeeded, failed or rerun of an ambiguity gate.
func (c *cmd) promptOptions(g gateJSON) (code int, done bool) {
	for {
		ans, err := c.env.Term.ReadLine(fmt.Sprintf("gate %s: %s or [d]etach > ", g.Gate, strings.Join(g.Options, ", ")))
		if err != nil {
			return c.fail("reading the answer: %v", err), true
		}
		ans = strings.ToLower(strings.TrimSpace(ans))
		switch {
		case slices.Contains(g.Options, ans):
			if code := sendDecision(c, g, ans, ""); code != ExitOK {
				return code, true
			}
			return ExitOK, false
		case ans == "d" || ans == "detach":
			c.out("detached; gate %s stays open: %s", g.Gate, gateCommand(g.Gate, g.Kind, g.Options))
			return ExitOK, true
		default:
			c.out("answer %s or d", strings.Join(g.Options, ", "))
		}
	}
}

// promptQuestion asks for the answer to an agent's question: one of its
// options (or the option's number), or any text when it has none. An
// empty line detaches.
func (c *cmd) promptQuestion(g gateJSON) (code int, done bool) {
	ask := fmt.Sprintf("answer %s (empty line detaches) > ", g.Gate)
	if len(g.Options) > 0 {
		ask = fmt.Sprintf("answer %s with an option or its number (empty line detaches) > ", g.Gate)
	}
	for {
		ans, err := c.env.Term.ReadLine(ask)
		if err != nil {
			return c.fail("reading the answer: %v", err), true
		}
		if strings.TrimSpace(ans) == "" {
			c.out("detached; gate %s stays open: %s", g.Gate, gateCommand(g.Gate, g.Kind, g.Options))
			return ExitOK, true
		}
		if len(g.Options) > 0 {
			trimmed := strings.TrimSpace(ans)
			n, err := strconv.Atoi(trimmed)
			switch {
			case slices.Contains(g.Options, trimmed):
				ans = trimmed
			case err == nil && n >= 1 && n <= len(g.Options):
				ans = g.Options[n-1]
			default:
				c.out("answer one of %s, or 1 to %d", orList(g.Options), len(g.Options))
				continue
			}
		} else if p := answerProblem(ans); p != "" {
			c.out("%s", p)
			continue
		}
		if code := sendDecision(c, g, ans, ""); code != ExitOK {
			return code, true
		}
		return ExitOK, false
	}
}

// view prints what gate id shows: its manifest summary, then the patch.
func (c *cmd) view(v *runView, id string) error {
	m, patch, err := gateMaterial(c.env.Home, v.State, id)
	if err != nil {
		return err
	}
	c.out("gate %s shows %s..%s", id, short(m.Base), short(m.Head))
	if m.Diff != nil {
		if len(m.Diff.Numstat) == 0 {
			c.out("  no changes")
		}
		for _, f := range m.Diff.Numstat {
			name := f.Path
			if f.OldPath != "" {
				name = f.OldPath + " => " + f.Path
			}
			if f.Binary {
				c.out("  %s (binary)", name)
			} else {
				c.out("  %s +%d -%d", name, f.Added, f.Deleted)
			}
		}
	}
	for _, name := range sortedKeys(m.Results) {
		r := m.Results[name]
		c.out("  result %s: %s exited %d", name, r.Attempt, r.Code)
	}
	for _, name := range m.Missing {
		c.out("artifact %s (not written)", name)
	}
	for _, name := range sortedKeys(m.Artifacts) {
		ref := m.Artifacts[name]
		b, err := readBlob(blob.New(c.env.Home), ref)
		if err != nil {
			return fmt.Errorf("gate %s's artifact %s: %w", id, name, err)
		}
		c.out("artifact %s (%d bytes)", name, ref.Size)
		if len(b) > 0 && b[len(b)-1] != '\n' {
			b = append(b, '\n')
		}
		c.write(b)
	}
	if patch != nil {
		c.write(patch)
	}
	return nil
}

// describe returns the line attach prints for r, or "" for a record that
// is not a transition worth showing. A record of a type this version does
// not know, which the fold skips, gets a note.
func describe(r journal.Record) string {
	if !engine.IsKnownType(r.Type) {
		return "note " + skipNote(r)
	}
	where := engine.VisitID(r.Stage, r.Visit)
	switch r.Type {
	case engine.EventStageEntered:
		var d engine.StageEntered
		json.Unmarshal(r.Data, &d)
		line := fmt.Sprintf("stage %s entered (%s)", where, d.Kind)
		if d.From != nil {
			line += fmt.Sprintf(" from %s: %s", engine.VisitID(d.From.Stage, d.From.Visit), oneLine(d.From.Reason))
		}
		return line
	case engine.EventStageSucceeded:
		var d engine.StageSucceeded
		json.Unmarshal(r.Data, &d)
		if d.OutputCommit != "" {
			return fmt.Sprintf("stage %s succeeded, commit %s", where, short(d.OutputCommit))
		}
		return fmt.Sprintf("stage %s succeeded", where)
	case engine.EventStageFailed:
		var d engine.StageFailed
		json.Unmarshal(r.Data, &d)
		return fmt.Sprintf("stage %s failed (%s): %s", where, d.Class, oneLine(d.Reason))
	case engine.EventAttemptExited:
		var d engine.AttemptExited
		json.Unmarshal(r.Data, &d)
		if d.Signal != "" {
			return fmt.Sprintf("attempt %s exited %d (%s)", engine.AttemptID(r.Stage, r.Visit, r.Attempt), d.Code, d.Signal)
		}
		return fmt.Sprintf("attempt %s exited %d", engine.AttemptID(r.Stage, r.Visit, r.Attempt), d.Code)
	case engine.EventAttemptLost:
		var d engine.AttemptLost
		json.Unmarshal(r.Data, &d)
		return fmt.Sprintf("attempt %s lost: %s", engine.AttemptID(r.Stage, r.Visit, r.Attempt), oneLine(d.Reason))
	case engine.EventAttemptRetryScheduled:
		var d engine.AttemptRetryScheduled
		json.Unmarshal(r.Data, &d)
		x := retryJSON{Mode: d.Mode, At: d.At, Count: d.Count, Fresh: d.Fresh}
		if d.Mode == engine.RetryResume {
			x.Max = engine.MaxAgentResumes
		}
		return fmt.Sprintf("attempt %s ended (%s: %s); %s", engine.AttemptID(r.Stage, r.Visit, r.Attempt), d.Class, oneLine(d.Reason), x.next(r.TS))
	case engine.EventGateOpened:
		var d engine.GateOpened
		json.Unmarshal(r.Data, &d)
		return fmt.Sprintf("gate %s opened (%s)", d.Gate, d.Kind)
	case engine.EventAttemptParked:
		var d engine.AttemptParked
		json.Unmarshal(r.Data, &d)
		return fmt.Sprintf("attempt %s parked: waiting on gate %s", engine.AttemptID(r.Stage, r.Visit, r.Attempt), d.Gate)
	case engine.EventBudgetExtended:
		var d engine.BudgetExtended
		json.Unmarshal(r.Data, &d)
		if d.Limit == 0 {
			return fmt.Sprintf("stage %s goes on past its budget (%s)", where, d.Gate)
		}
		return fmt.Sprintf("stage %s budget extended to $%s (%s)", where, d.Limit, d.Gate)
	case engine.EventGateDecided:
		var d engine.GateDecided
		json.Unmarshal(r.Data, &d)
		line := fmt.Sprintf("gate %s decided: %s by %s", d.Gate, d.Choice, actorName(r.Actor))
		if d.Comment != "" {
			line += ": " + oneLine(d.Comment)
		}
		return line
	case engine.EventGateExpired, engine.EventGateSuperseded:
		var d engine.GateExpired
		json.Unmarshal(r.Data, &d)
		return fmt.Sprintf("gate %s %s", d.Gate, strings.TrimPrefix(r.Type, "gate."))
	case engine.EventRunCompleted:
		var d engine.RunCompleted
		json.Unmarshal(r.Data, &d)
		if d.Head != "" {
			return "run completed at " + short(d.Head)
		}
		return "run completed"
	case engine.EventRunFailed:
		var d engine.RunFailed
		json.Unmarshal(r.Data, &d)
		return "run failed: " + oneLine(d.Reason)
	case engine.EventRunRetried:
		var d engine.RunRetried
		json.Unmarshal(r.Data, &d)
		line := "run retried"
		if d.Fresh {
			line = "run retried fresh"
		}
		if d.Stage != "" {
			line += " from stage " + d.Stage
		}
		return line
	case engine.EventRunCancelRequested:
		return "run cancel requested by " + actorName(r.Actor)
	case engine.EventRunCancelled:
		return "run cancelled"
	case engine.EventCommandRejected:
		var d engine.CommandRejected
		json.Unmarshal(r.Data, &d)
		return fmt.Sprintf("command %s rejected: %s", d.Command, oneLine(d.Reason))
	}
	return ""
}

// actorName is how a record's actor is shown.
func actorName(a journal.Actor) string {
	name := a.Principal
	if name == "" {
		name = a.Kind
	}
	if a.Via != "" {
		name += " via " + a.Via
	}
	return name
}
