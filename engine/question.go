package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/workflow"
)

// Questions, blocked completions and budget gates of agent stages (design
// appendix B): each is a gate a person decides, which the stage visit
// waits on; its decision resumes the agent's session.

// QuestionDigest is the subject digest of question gate gate of run: the
// SHA-256, as bare lowercase hex, of "question", the run, the gate, the
// question and each option, each followed by a NUL byte. A decision echoes
// it as seen, so an answer is bound to the question it answers.
func QuestionDigest(run, gate, question string, options []string) string {
	h := sha256.New()
	for _, part := range append([]string{"question", run, gate, question}, options...) {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// BudgetDigest is the subject digest of budget gate gate of run, whose
// turn ended on limit (cents; 0 for none): the SHA-256 of "budget", the
// run, the gate and the limit, each followed by a NUL byte.
func BudgetDigest(run, gate string, limit workflow.USD) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "budget\x00%s\x00%s\x00%d\x00", run, gate, int64(limit)))
	return hex.EncodeToString(sum[:])
}

// blockedPrompt is the question a blocked completion puts to a person.
func blockedPrompt(summary string) string { return "blocked: " + summary }

// questionDraft opens question gate id for tool call outSeq of attempt a.
func questionDraft(run string, a Attempt, id string, outSeq uint64, prompt string, options []string) journal.Draft {
	return attemptDraft(EventGateOpened, a.Stage, a.Visit, a.N, GateOpened{
		Gate: id, Kind: GateQuestion,
		Subject: GateSubject{Kind: GateQuestion, Digest: QuestionDigest(run, id, prompt, options)},
		Options: slices.Clone(options), Prompt: prompt, OutSeq: outSeq,
	})
}

// visitGatesOf returns the gates of kind of a stage visit, sorted by when
// they were opened (then by ID).
func visitGatesOf(s RunState, stage string, visit int, kind string) []Gate {
	var out []Gate
	for _, g := range s.Gates {
		if g.Stage == stage && g.Visit == visit && g.Kind == kind {
			out = append(out, g)
		}
	}
	slices.SortFunc(out, func(x, y Gate) int {
		if c := x.OpenedAt.Compare(y.OpenedAt); c != 0 {
			return c
		}
		return strings.Compare(x.ID, y.ID)
	})
	return out
}

// questionOf returns the question gate tool call outSeq of attempt a
// opened.
func questionOf(s RunState, a Attempt, outSeq uint64) (Gate, bool) {
	for _, g := range s.Gates {
		if g.Kind == GateQuestion && g.Stage == a.Stage && g.Visit == a.Visit && g.Attempt == a.N && g.OutSeq == outSeq {
			return g, true
		}
	}
	return Gate{}, false
}

// supersedeOpen supersedes every open gate of the run.
func supersedeOpen(s RunState) []journal.Draft {
	var ds []journal.Draft
	for _, id := range s.OpenGates() {
		g := s.Gates[id]
		ds = append(ds, journal.Draft{Type: EventGateSuperseded, Stage: g.Stage, Visit: g.Visit, Attempt: g.Attempt,
			Data: GateSuperseded{Gate: id}})
	}
	return ds
}

// superseding puts the supersession of the open gates of the current visit
// of st before ds when ds ends the visit or the run (a stage outcome, a
// commit, run.failed): a question nobody needs answered any more is
// closed, not left open.
func superseding(s RunState, st workflow.Stage, ds []journal.Draft) []journal.Draft {
	ends := slices.ContainsFunc(ds, func(d journal.Draft) bool {
		switch d.Type {
		case EventStageSucceeded, EventStageFailed, EventRunFailed:
			return true
		case EventEffectRequested:
			return d.Effect == CommitEffectID(st.ID, s.Visit)
		}
		return false
	})
	open := s.OpenVisitGates(st.ID, s.Visit)
	if !ends || len(open) == 0 {
		return ds
	}
	var out []journal.Draft
	for _, id := range open {
		g := s.Gates[id]
		out = append(out, journal.Draft{Type: EventGateSuperseded, Stage: g.Stage, Visit: g.Visit, Attempt: g.Attempt,
			Data: GateSuperseded{Gate: id}})
	}
	return append(out, ds...)
}

// park parks ended attempt a on gate id, unless it is parked already.
func park(a Attempt, id string) []journal.Draft {
	if a.Gate != "" {
		return nil
	}
	return []journal.Draft{attemptDraft(EventAttemptParked, a.Stage, a.Visit, a.N, AttemptParked{Gate: id})}
}

// blockedOutcome decides ended attempt a, which completed blocked: its
// question gate (opened when the completion was accepted, or now) is
// waited on, and its answer resumes the session (RetryAnswer, not
// counted), whatever the exit.
func blockedOutcome(s RunState, a Attempt, now time.Time) []journal.Draft {
	g, ok := questionOf(s, a, a.Completion.OutSeq)
	if !ok {
		n := len(visitGatesOf(s, a.Stage, a.Visit, GateQuestion)) + 1
		return []journal.Draft{questionDraft(s.Run, a, QuestionGateID(a.Stage, a.Visit, n), a.Completion.OutSeq,
			blockedPrompt(a.Completion.Summary), nil)}
	}
	switch g.Status {
	case GateStatusOpen:
		return park(a, g.ID)
	case GateStatusDecided:
		return []journal.Draft{retryDraft(a, AttemptRetryScheduled{Mode: RetryAnswer, At: now, Count: 1,
			Class: "blocked", Reason: "a person answered: " + g.Prompt, Fresh: freshAfter(a), Gate: g.ID})}
	}
	return nil // superseded: the run is being cancelled
}

// questionAfterClean decides ended attempt a, whose turn ended cleanly
// without jackstay_complete, when its visit has a question in play: a
// question still open parks it (no nudge, nothing counted); a question it
// asked that was answered and has not resumed the session yet (answered
// after the tool server stopped waiting, say) resumes it with the answer
// (RetryAnswer, not counted). ok is false when neither applies.
func questionAfterClean(s RunState, a Attempt, now time.Time) (ds []journal.Draft, ok bool) {
	if open := s.OpenVisitGates(a.Stage, a.Visit); len(open) > 0 {
		return park(a, open[0]), true
	}
	used := map[string]bool{}
	for _, x := range s.Attempts {
		if x.Stage == a.Stage && x.Visit == a.Visit && x.Retry != nil && x.Retry.Gate != "" {
			used[x.Retry.Gate] = true
		}
	}
	for _, g := range visitGatesOf(s, a.Stage, a.Visit, GateQuestion) {
		if g.Attempt == a.N && g.Status == GateStatusDecided && !used[g.ID] {
			return []journal.Draft{retryDraft(a, AttemptRetryScheduled{Mode: RetryAnswer, At: now, Count: 1,
				Class: "question", Reason: "a person answered: " + g.Prompt, Fresh: freshAfter(a), Gate: g.ID})}, true
		}
	}
	return nil, false
}

// visitBudget is the budget of the current visit of agent stage st: the
// stage's, or what a person extended it to.
func visitBudget(s RunState, st workflow.Stage) workflow.USD {
	if b, ok := s.Budgets[VisitID(st.ID, s.Visit)]; ok {
		return b
	}
	return st.BudgetUSD
}

// visitSpent is what attempts 1 to n-1 of visit visit of stage stage cost,
// as their agents reported it. Agents report each invocation's own cost
// (runner.Usage.Cumulative is false for Claude Code), so the visit's spend
// is the sum.
func visitSpent(s RunState, stage string, visit, n int) float64 {
	var sum float64
	for k := 1; k < n; k++ {
		if a, ok := s.Attempts[AttemptID(stage, visit, k)]; ok {
			sum += a.Usage.CostUSD
		}
	}
	return sum
}

// budgetSpent says the visit of ended attempt a has a budget and its
// attempts, a included, have spent it.
func budgetSpent(s RunState, st workflow.Stage, a Attempt) bool {
	limit := visitBudget(s, st)
	return limit > 0 && visitSpent(s, a.Stage, a.Visit, a.N+1)*100 >= float64(limit)
}

// budgetOutcome decides ended attempt a, whose turn ended on its budget or
// whose visit has spent its budget:
// it opens the attempt's budget gate (extend or stop) and waits on it;
// stop fails the stage, class budget (on_fail, or the run rests); extend
// journals the new budget, twice the old (at most workflow.MaxUSD), and
// resumes the session with it (RetryBudget, not counted).
func budgetOutcome(s RunState, st workflow.Stage, a Attempt, now time.Time) []journal.Draft {
	id := BudgetGateID(a.Stage, a.Visit, a.N)
	limit := visitBudget(s, st)
	if a.Spec.Policy != nil {
		limit = a.Spec.Policy.BudgetUSD
	}
	g, ok := s.Gates[id]
	if !ok {
		used := ""
		if spent := visitSpent(s, a.Stage, a.Visit, a.N+1); spent > 0 {
			used = fmt.Sprintf(" (the visit reports $%.2f used)", spent)
		}
		prompt := fmt.Sprintf("%s's turn ended on its budget of $%s%s: extend it to $%s and resume, or stop the stage?",
			a.ID, limit, used, extended(limit))
		if limit == 0 {
			prompt = fmt.Sprintf("%s's turn ended on its budget%s, though the stage sets none: resume, or stop the stage?",
				a.ID, used)
		}
		return []journal.Draft{attemptDraft(EventGateOpened, a.Stage, a.Visit, a.N, GateOpened{
			Gate: id, Kind: GateBudget,
			Subject: GateSubject{Kind: GateBudget, Digest: BudgetDigest(s.Run, id, limit)},
			Options: []string{ChoiceExtend, ChoiceStop}, Prompt: prompt,
		})}
	}
	switch {
	case g.Status == GateStatusOpen:
		return park(a, id)
	case g.Status != GateStatusDecided:
		return nil // superseded: the run is being cancelled
	case g.Choice == ChoiceStop:
		return stageFailed(s, st, ClassBudget, fmt.Sprintf("the agent's turn ended on its budget of $%s and %s chose stop", limit, id))
	case !g.Extended:
		return []journal.Draft{stageDraft(EventBudgetExtended, a.Stage, a.Visit, BudgetExtended{Limit: extended(limit), Gate: id})}
	}
	return []journal.Draft{retryDraft(a, AttemptRetryScheduled{Mode: RetryBudget, At: now, Count: 1,
		Class: ClassBudget, Reason: "a person extended the budget to $" + visitBudget(s, st).String(),
		Fresh: freshAfter(a), Gate: id})}
}

// extended is the budget an extend gives after limit: twice it, at most
// workflow.MaxUSD; none stays none.
func extended(limit workflow.USD) workflow.USD { return min(2*limit, workflow.MaxUSD) }
