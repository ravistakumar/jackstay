package engine

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ravistakumar/jackstay/workflow"
)

// Feedback of agent stage visits after the first (design appendix B,
// "Sessions across visits"): why the run came back to the stage, as a
// feedback effect (EffectFeedback) whose executor reads the blobs it names
// and stores the text the agent reads.

// MaxFeedbackOutput is how much of a failed command stage's output, from
// its end, the feedback quotes.
const MaxFeedbackOutput = 16 << 10

// feedbackParams is the feedback of the current visit of agent stage st,
// from the journal: why the run entered it (s.From), or, entered in order
// after the run went back to an earlier stage, why it went back (s.Back,
// as origin FeedbackReturn).
func feedbackParams(s RunState, st workflow.Stage) Feedback {
	f := Feedback{Stage: st.ID, Visit: s.Visit}
	if s.From == nil {
		f.Origin = FeedbackReturn
		if s.Back != nil {
			back := *s.Back
			f.From, f.Class, f.Reason = &back, back.Class, back.Reason
		}
		return f
	}
	from := *s.From
	f.From = &from
	src, _, _ := s.Workflow.Stage(from.Stage)
	switch {
	case from.Reason == FromRetried:
		f.Origin = FeedbackRetry
		if from.Fresh {
			f.Reason = from.Failure
			f.Head = s.Head
		}
	case from.Reason == FromResult:
		f.Origin = FeedbackResult
		if a, ok := s.LatestAttempt(from.Stage, from.Visit); ok && a.Completion != nil {
			f.Result = maps.Clone(a.Completion.Result)
			f.Summary = a.Completion.Summary
		}
		f.Artifacts = slices.Clone(src.Produces)
	case from.Class == ClassRejected:
		f.Origin, f.Class, f.Reason = FeedbackReject, from.Class, from.Reason
	default:
		f.Origin, f.Class, f.Reason = FeedbackFail, from.Class, from.Reason
		if src.Type == workflow.TypeCommand {
			f.Commands = slices.Clone(src.Run)
			if a, ok := s.LatestAttempt(from.Stage, from.Visit); ok {
				f.Commands = slices.Clone(a.Spec.Commands)
				f.Attempt, f.Code, f.Signal = a.ID, a.Code, a.Signal
				if a.Stdout != nil {
					out := *a.Stdout
					f.Output = &out
				}
			}
		}
	}
	return f
}

// cloneFeedback copies f, sharing nothing.
func cloneFeedback(f *Feedback) *Feedback {
	if f == nil {
		return nil
	}
	c := *f
	if f.From != nil {
		from := *f.From
		c.From = &from
	}
	c.Commands = slices.Clone(f.Commands)
	if f.Output != nil {
		out := *f.Output
		c.Output = &out
	}
	c.Result = maps.Clone(f.Result)
	c.Artifacts = slices.Clone(f.Artifacts)
	return &c
}

// FeedbackText is the text of feedback f, which the agent of the visit
// reads (in context.json, and in the prompt of a continued session). tail
// is the end of the failed command stage's output (at most
// MaxFeedbackOutput bytes of it are quoted), or nil.
func FeedbackText(f Feedback, tail []byte) string {
	var b strings.Builder
	from := ""
	if f.From != nil {
		from = VisitID(f.From.Stage, f.From.Visit)
	}
	switch f.Origin {
	case FeedbackRetry:
		if f.From == nil || !f.From.Fresh {
			fmt.Fprintf(&b, "A person ran jackstay retry, which started this stage again (from %s).\n", from)
			break
		}
		fmt.Fprintf(&b, "A person ran jackstay retry --fresh, which started this stage again (from %s) in a new session.\n", from)
		if f.Reason != "" {
			fmt.Fprintf(&b, "\nThe run had failed: %s\n", f.Reason)
		}
		fmt.Fprintf(&b, "\nThe worktree was reset to %s, where this stage starts; untracked files were removed.\n", f.Head)
		if f.From.Snapshot != "" {
			fmt.Fprintf(&b, "The tree the failed attempt left is kept as the commit %s; read it with git (git show, git diff %s).\n", f.From.Snapshot, f.From.Snapshot)
		}
	case FeedbackResult:
		fmt.Fprintf(&b, "Stage visit %s sent the run back here with its result: %s.\n", from, resultWords(f.Result))
		if f.Summary != "" {
			fmt.Fprintf(&b, "\nIts summary:\n%s\n", f.Summary)
		}
		if len(f.Artifacts) > 0 {
			fmt.Fprintf(&b, "\nIt wrote the artifacts %s; read them with jackstay_context.\n", strings.Join(f.Artifacts, ", "))
		}
	case FeedbackReject:
		fmt.Fprintf(&b, "A person rejected gate %s, which sent the run back here.\n", from)
		if f.Reason != "" {
			fmt.Fprintf(&b, "\nTheir comment:\n%s\n", f.Reason)
		}
	case FeedbackFail:
		fmt.Fprintf(&b, "Stage visit %s failed (%s), which sent the run back here.\n", from, f.Class)
		if f.Reason != "" {
			fmt.Fprintf(&b, "\nWhy: %s\n", f.Reason)
		}
		if len(f.Commands) > 0 {
			fmt.Fprintf(&b, "\nIts commands:\n")
			for _, c := range f.Commands {
				fmt.Fprintf(&b, "  %s\n", c)
			}
			switch {
			case f.Signal != "":
				fmt.Fprintf(&b, "\n%s was killed by signal %s.\n", f.Attempt, f.Signal)
			case f.Attempt != "":
				fmt.Fprintf(&b, "\n%s exited with status %d.\n", f.Attempt, f.Code)
			}
		}
		if len(tail) > 0 {
			cut := ""
			if len(tail) > MaxFeedbackOutput {
				tail = tail[len(tail)-MaxFeedbackOutput:]
				for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
					tail = tail[1:]
				}
				cut = fmt.Sprintf(" (its last %d bytes)", len(tail))
			}
			fmt.Fprintf(&b, "\nIts output%s:\n%s", cut, strings.ToValidUTF8(string(tail), "\uFFFD"))
			if !strings.HasSuffix(b.String(), "\n") {
				b.WriteString("\n")
			}
		}
	default:
		switch {
		case f.From == nil:
			b.WriteString("The run came back to this stage.\n")
		case f.From.Reason == FromRetried:
			fmt.Fprintf(&b, "A person ran jackstay retry from %s, and the run has come forward to this stage again.\n", from)
		case f.From.Reason == FromResult:
			fmt.Fprintf(&b, "Stage visit %s sent the run back with its result, and the run has come forward to this stage again.\n", from)
		default:
			fmt.Fprintf(&b, "Stage visit %s failed (%s) and sent the run back, and the run has come forward to this stage again.\n", from, f.Class)
			if f.Reason != "" {
				fmt.Fprintf(&b, "\nWhy: %s\n", f.Reason)
			}
		}
	}
	return b.String()
}

// VisitPrompt is the whole prompt of the first turn of a later visit that
// continues the session of the stage's previous visit: where the agent is,
// and the visit's feedback text. The session already holds the preamble
// and the stage's instructions.
func VisitPrompt(run string, f Feedback, feedbackText string) string {
	return fmt.Sprintf(`You are back in jackstay run %s, stage %q, now visit %d.
The session holds your earlier work on this stage; the worktree may have
changed since.

%s
Do the stage again with this in mind. When you are finished call
jackstay_complete with status done, blocked or failed.
`, run, f.Stage, f.Visit, feedbackText)
}
