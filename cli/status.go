package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/workflow"
)

// recentFor is how long a sealed run stays in `status` without --all.
const recentFor = 24 * time.Hour

// statusJSON is one run in `status --json`.
type statusJSON struct {
	Run       string    `json:"run"`
	Status    string    `json:"status"`
	Stage     string    `json:"stage,omitempty"`
	Visit     int       `json:"visit,omitempty"`
	Blocked   bool      `json:"blocked"`
	OpenGates []string  `json:"open_gates"`
	Intent    string    `json:"intent,omitempty"`
	Repo      string    `json:"repo,omitempty"`
	Branch    string    `json:"branch,omitempty"`
	Base      string    `json:"base,omitempty"`
	Head      string    `json:"head,omitempty"`
	Created   time.Time `json:"created"`
	Sealed    bool      `json:"sealed"`
	Reason    string    `json:"reason,omitempty"`
	Error     string    `json:"error,omitempty"`
	// WaitingOnChildLock is set while an attempt of the run has exited but a
	// process it started still holds its child.lock (see childLockWait);
	// ChildLock is that file, of the first such attempt.
	WaitingOnChildLock bool   `json:"waiting_on_child_lock,omitempty"`
	ChildLock          string `json:"child_lock,omitempty"`
	// Retry is the wait before the next attempt of the current stage, an
	// agent stage whose attempt ended without done.
	Retry *retryJSON `json:"retry,omitempty"`
	// Skipped lists the records of a type this version does not know,
	// which the fold skipped (engine.Skip).
	Skipped []skippedJSON `json:"skipped,omitempty"`
	Stages  []stageJSON   `json:"stages,omitempty"`
	// waiting lists every such attempt, for the text output.
	waiting []childLockWait
}

// skippedJSON is a record status skipped.
type skippedJSON struct {
	Seq  uint64 `json:"seq"`
	Type string `json:"type"`
}

// note is the note status and show print for x, as verify words it.
func (x skippedJSON) note() string { return skipNote(journal.Record{Seq: x.Seq, Type: x.Type}) }

// stageJSON is one stage visit in `status --json <run>`.
type stageJSON struct {
	Stage string `json:"stage"`
	Visit int    `json:"visit,omitempty"`
	Kind  string `json:"kind"`
	// Result is succeeded, failed, active, cancelled (active when its run
	// was cancelled) or pending (never entered).
	Result   string `json:"result"`
	Reason   string `json:"reason,omitempty"`
	Attempt  string `json:"attempt,omitempty"`
	Code     *int   `json:"code,omitempty"`
	Duration string `json:"duration,omitempty"`
	Commit   string `json:"commit,omitempty"`
	Gate     string `json:"gate,omitempty"`
	GateStat string `json:"gate_status,omitempty"`
	Choice   string `json:"choice,omitempty"`
	// Question is what the visit's open question gate asks.
	Question string     `json:"question,omitempty"`
	Entered  *time.Time `json:"entered,omitempty"`
	// WaitingOnChildLock and ChildLock are as in statusJSON, for this
	// visit's latest attempt.
	WaitingOnChildLock bool   `json:"waiting_on_child_lock,omitempty"`
	ChildLock          string `json:"child_lock,omitempty"`
	// Retry is as in statusJSON, for this visit.
	Retry    *retryJSON `json:"retry,omitempty"`
	wait     *childLockWait
	options  []string // the gate's options, for the hint
	gateKind string
}

// summary describes v for status. home is the data directory, where the
// attempts' directories are looked at.
func summary(home string, v *runView, err error) statusJSON {
	s := v.State
	j := statusJSON{
		Run: v.ID, Status: statusWord(s), Blocked: s.Blocked(), OpenGates: s.OpenGates(),
		Intent: s.Created.Intent, Repo: s.Created.Repo, Branch: s.Created.Branch, Base: s.BaseCommit, Head: s.Head,
		Created: v.CreatedAt, Sealed: v.Sealed, Reason: s.Reason,
	}
	if j.OpenGates == nil {
		j.OpenGates = []string{}
	}
	if st, ok := s.CurrentStage(); ok {
		j.Stage, j.Visit = st.ID, s.Visit
		j.Retry = retryOf(s, st.ID, s.Visit)
	}
	for _, r := range v.Skipped {
		j.Skipped = append(j.Skipped, skippedJSON{Seq: r.Seq, Type: r.Type})
	}
	if j.waiting = childLockWaits(home, s); len(j.waiting) > 0 {
		j.WaitingOnChildLock, j.ChildLock = true, j.waiting[0].Lock
	}
	switch {
	case err != nil:
		j.Error = err.Error()
	case v.FoldErr != nil:
		j.Error = v.FoldErr.Error()
	}
	return j
}

// stages lists v's stage visits in the order they were entered, then the
// stages never entered. waits are the attempts of v that wait on a
// straggler.
func stages(v *runView, waits []childLockWait) []stageJSON {
	s := v.State
	var out []stageJSON
	index := map[string]int{} // visit ID -> index in out
	for _, r := range v.Records {
		key := engine.VisitID(r.Stage, r.Visit)
		switch r.Type {
		case engine.EventStageEntered:
			var d engine.StageEntered
			json.Unmarshal(r.Data, &d)
			ts := r.TS
			index[key] = len(out)
			out = append(out, stageJSON{Stage: r.Stage, Visit: r.Visit, Kind: d.Kind, Result: "active", Entered: &ts})
		case engine.EventStageSucceeded:
			if i, ok := index[key]; ok {
				var d engine.StageSucceeded
				json.Unmarshal(r.Data, &d)
				out[i].Result, out[i].Commit = "succeeded", d.OutputCommit
			}
		case engine.EventStageFailed:
			if i, ok := index[key]; ok {
				var d engine.StageFailed
				json.Unmarshal(r.Data, &d)
				// "exit" + "exit status 1" would say exit twice.
				reason := d.Reason
				if !strings.HasPrefix(reason, d.Class) {
					reason = strings.TrimSpace(d.Class + " " + reason)
				}
				out[i].Result, out[i].Reason = "failed", reason
			}
		}
	}
	for i := range out {
		x := &out[i]
		if a, ok := s.LatestAttempt(x.Stage, x.Visit); ok {
			x.Attempt = a.ID
			if a.Status == engine.AttemptStatusExited {
				code := a.Code
				x.Code = &code
			}
			if !a.StartedAt.IsZero() && !a.EndedAt.IsZero() {
				x.Duration = duration(a.EndedAt.Sub(a.StartedAt))
			}
			if w, ok := findWait(waits, a.ID); ok {
				x.WaitingOnChildLock, x.ChildLock, x.wait = true, w.Lock, w
			}
			x.Retry = retryOf(s, x.Stage, x.Visit)
		}
		if g, ok := visitGate(s, x.Stage, x.Visit); ok {
			x.Gate, x.GateStat, x.Choice, x.options, x.gateKind = g.ID, string(g.Status), g.Choice, g.Options, g.Kind
			if g.Kind == engine.GateQuestion && g.Status == engine.GateStatusOpen {
				x.Question = g.Prompt
			}
		}
		// A stage still active when its run ended was cut short: by a
		// cancel, or by a failure after its own work (a gate's check).
		switch {
		case x.Result == "active" && s.Status == engine.StatusCancelled:
			x.Result = "cancelled"
		case x.Result == "active" && s.Status == engine.StatusFailed:
			x.Result = "failed"
		}
	}
	if s.Workflow != nil && !s.Status.Terminal() {
		for _, st := range s.Workflow.Stages {
			if s.Visits[st.ID] == 0 {
				out = append(out, stageJSON{Stage: st.ID, Kind: st.Type, Result: "pending"})
			}
		}
	}
	return out
}

// visitGate returns the gate of a stage visit: its approval gate, or the
// ambiguity gate of one of its attempts. An open gate wins over a closed
// one, and a later one over an earlier one.
func visitGate(s engine.RunState, stage string, visit int) (engine.Gate, bool) {
	var best engine.Gate
	found := false
	for _, g := range s.Gates {
		if g.Stage != stage || g.Visit != visit {
			continue
		}
		open := g.Status == engine.GateStatusOpen
		bestOpen := found && best.Status == engine.GateStatusOpen
		if !found || (open && !bestOpen) || (open == bestOpen && g.OpenedAt.After(best.OpenedAt)) {
			best, found = g, true
		}
	}
	return best, found
}

// statusCmd is `jackstay status`.
func statusCmd(c *cmd, args []string) int {
	fs := c.flags()
	all := fs.Bool("all", false, "")
	asJSON := fs.Bool("json", false, "")
	pos, err := c.parse(fs, args)
	if err != nil || len(pos) > 1 {
		return c.usage("%v", orExtra(err, pos))
	}
	l, err := readLedger(c.env.Home)
	if err != nil {
		return c.fail("%v", err)
	}
	if len(pos) == 1 {
		lr, err := l.resolve(pos[0])
		if err != nil {
			return c.fail("%v", err)
		}
		v, err := lr.open(c.env.Home)
		j := summary(c.env.Home, v, err)
		j.Stages = stages(v, j.waiting)
		if *asJSON {
			return c.printJSON(j)
		}
		c.printRun(j)
		if err != nil {
			return ExitError
		}
		return ExitOK
	}
	list := []statusJSON{}
	for _, lr := range l.Runs {
		if lr.Sealed && !*all && time.Since(lr.SealedAt) > recentFor {
			continue
		}
		v, err := lr.open(c.env.Home)
		list = append(list, summary(c.env.Home, v, err))
	}
	if *asJSON {
		return c.printJSON(list)
	}
	switch {
	case len(l.Runs) == 0:
		c.note(`no runs yet; start one with: jackstay run "<intent>"`)
	case len(list) == 0:
		c.note("no runs in progress or ended in the last day; jackstay status --all lists every run")
	}
	for _, j := range list {
		stage, gate := "-", "-"
		if j.Stage != "" {
			stage = engine.VisitID(j.Stage, j.Visit)
		}
		if j.Blocked {
			gate = "blocked:" + strings.Join(j.OpenGates, ",")
		} else if len(j.OpenGates) > 0 {
			gate = "gate:" + strings.Join(j.OpenGates, ",")
		}
		status := j.Status
		if j.Error != "" {
			status = "unreadable"
		}
		c.out("%s  %s  %s  %s  %s", j.Run, status, stage, gate, oneLine(j.Intent))
		for _, x := range j.Skipped {
			c.out("%s note %s", j.Run, x.note())
		}
		for _, w := range j.waiting {
			c.out("%s %s", j.Run, w.line())
		}
		if j.Retry != nil {
			c.out("%s %s %s", j.Run, engine.VisitID(j.Stage, j.Visit), j.Retry.line(time.Now()))
		}
	}
	return ExitOK
}

// printRun prints one run's status and its stages, one per line.
func (c *cmd) printRun(j statusJSON) {
	c.out("run %s", j.Run)
	if j.Blocked && len(j.OpenGates) > 0 {
		c.out("status %s, waiting on %s", j.Status, strings.Join(j.OpenGates, ", "))
	} else {
		c.out("status %s", j.Status)
	}
	if j.Reason != "" {
		c.out("reason %s", oneLine(j.Reason))
	}
	if j.Error != "" {
		c.out("error %s", oneLine(j.Error))
	}
	for _, x := range j.Skipped {
		c.out("note %s", x.note())
	}
	c.out("intent %s", oneLine(j.Intent))
	c.out("repo %s", j.Repo)
	c.out("branch %s", j.Branch)
	c.out("base %s", j.Base)
	c.out("head %s", j.Head)
	for _, x := range j.Stages {
		name := x.Stage
		if x.Visit > 0 {
			name = engine.VisitID(x.Stage, x.Visit)
		}
		mark := map[string]string{"succeeded": "✔", "failed": "✖", "active": "▶", "cancelled": "■", "pending": "·"}[x.Result]
		var extra []string
		if x.Code != nil {
			extra = append(extra, fmt.Sprintf("exit %d", *x.Code))
		}
		if x.Duration != "" {
			extra = append(extra, x.Duration)
		}
		if x.Commit != "" {
			extra = append(extra, "commit "+short(x.Commit))
		}
		// A failed command's reason is "exit exit status N", which the
		// exit code already says.
		if x.Reason != "" && (x.Code == nil || !strings.HasPrefix(x.Reason, "exit ")) {
			extra = append(extra, oneLine(x.Reason))
		}
		if x.Gate != "" {
			switch x.GateStat {
			case "open":
				mark = "⏸"
				extra = append(extra, "open: "+gateCommand(x.Gate, x.gateKind, x.options))
			case "decided":
				extra = append(extra, x.Choice)
			default:
				extra = append(extra, x.GateStat)
			}
		}
		kind := x.Kind
		if kind == "" {
			kind = workflow.TypeCommand
		}
		c.out(" %s %-14s %-8s %-9s %s", mark, name, kind, x.Result, strings.Join(extra, "  "))
		if x.GateStat == "open" && x.Question != "" {
			c.out("   asks: %s", oneLine(x.Question))
			for i, o := range x.options {
				c.out("     %d) %s", i+1, oneLine(o))
			}
		}
		if x.wait != nil {
			c.out("   %s", x.wait.line())
		}
		if x.Retry != nil {
			c.out("   %s", x.Retry.line(time.Now()))
		}
	}
}

// gateJSON is one gate in `gates --json`.
type gateJSON struct {
	Run     string    `json:"run"`
	Gate    string    `json:"gate"`
	Kind    string    `json:"kind"`
	Digest  string    `json:"digest"`
	Stage   string    `json:"stage"`
	Visit   int       `json:"visit"`
	Options []string  `json:"options"`
	Prompt  string    `json:"prompt,omitempty"`
	Opened  time.Time `json:"opened"`
}

// openGates lists the open gates of the runs in l that are not sealed, or
// of run alone if it is not empty.
func openGates(home string, l *ledgerView, run string) ([]gateJSON, error) {
	runs := l.Runs
	if run != "" {
		lr, err := l.resolve(run)
		if err != nil {
			return nil, err
		}
		runs = []*ledgerRun{lr}
	}
	out := []gateJSON{}
	for _, lr := range runs {
		if lr.Sealed {
			continue
		}
		v, err := lr.open(home)
		if err != nil {
			if run != "" {
				return nil, err
			}
			continue
		}
		for _, id := range v.State.OpenGates() {
			g := v.State.Gates[id]
			out = append(out, gateJSON{Run: lr.ID, Gate: id, Kind: g.Kind, Digest: g.Subject.Digest,
				Stage: g.Stage, Visit: g.Visit, Options: g.Options, Prompt: g.Prompt, Opened: g.OpenedAt})
		}
	}
	return out, nil
}

// gatesCmd is `jackstay gates`.
func gatesCmd(c *cmd, args []string) int {
	fs := c.flags()
	asJSON := fs.Bool("json", false, "")
	pos, err := c.parse(fs, args)
	if err != nil || len(pos) > 1 {
		return c.usage("%v", orExtra(err, pos))
	}
	l, err := readLedger(c.env.Home)
	if err != nil {
		return c.fail("%v", err)
	}
	run := ""
	if len(pos) == 1 {
		run = pos[0]
	}
	gates, err := openGates(c.env.Home, l, run)
	if err != nil {
		return c.fail("%v", err)
	}
	if *asJSON {
		return c.printJSON(gates)
	}
	if len(gates) == 0 {
		c.note("no open gates")
	}
	for _, g := range gates {
		c.out("%s  %s  %s  %s  %s", g.Gate, g.Run, g.Kind, g.Digest, strings.Join(g.Options, ","))
		// A person reads an agent's question, its budget gate's, and what
		// a straggler gate asks them to stop.
		if g.Kind == engine.GateQuestion || g.Kind == engine.GateBudget || g.Kind == engine.GateStraggler {
			c.out("  asks: %s", oneLine(g.Prompt))
			if g.Kind == engine.GateQuestion {
				for i, o := range g.Options {
					c.out("    %d) %s", i+1, oneLine(o))
				}
			}
			c.out("  %s", gateCommand(g.Gate, g.Kind, g.Options))
		}
	}
	return ExitOK
}

// printJSON writes v as indented JSON.
func (c *cmd) printJSON(v any) int {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return c.fail("%v", err)
	}
	c.out("%s", b)
	return ExitOK
}

// duration shows d to the millisecond under a second, else to a tenth.
func duration(d time.Duration) string {
	if d < time.Second {
		return d.Round(time.Millisecond).String()
	}
	return d.Round(100 * time.Millisecond).String()
}

// oneLine replaces line breaks so a value stays on its line.
func oneLine(s string) string {
	return strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ").Replace(s)
}

// orExtra is err, or an error naming the extra positional arguments.
func orExtra(err error, pos []string) error {
	if err != nil {
		return err
	}
	return fmt.Errorf("unexpected arguments %q", pos)
}
