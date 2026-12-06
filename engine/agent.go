package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/mcp"
	"github.com/ravistakumar/jackstay/workflow"
)

// The tools of an agent's tool server whose calls the engine records and
// answers (design appendix H).
const (
	ToolNote          = mcp.ToolNote
	ToolArtifactWrite = mcp.ToolArtifactWrite
	ToolComplete      = mcp.ToolComplete
	ToolAskHuman      = mcp.ToolAskHuman
)

// completeStatuses are the statuses attempt.completed takes.
var completeStatuses = mcp.Statuses

// presetSession lists the runners that take a session ID chosen before
// launch (runner.Capabilities.PresetSessionID), by name: the engine chooses
// it in Decide, which reads nothing but the state.
var presetSession = map[string]bool{workflow.RunnerFake: true, workflow.RunnerClaude: true}

// SessionID is the native session ID the engine gives visit visit of stage
// stage of run, for a runner that takes a preset one: the first 16 bytes of
// SHA-256 of them, shaped as a version 8 UUID. The same inputs always give
// the same ID, so Decide stays pure.
func SessionID(run, stage string, visit int) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "jackstay-session\x00%s\x00%s\x00%d", run, stage, visit))
	b := sum[:16]
	b[6] = b[6]&0x0f | 0x80 // version 8
	b[8] = b[8]&0x3f | 0x80 // RFC 9562 variant
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// Preamble is the text put before an agent stage's prompt in prompt.md: it
// names the run, the stage and its visit, and the intent, and tells the
// agent to call jackstay_context first. It is the same for every runner.
func Preamble(run, stage string, visit int, intent string) string {
	return fmt.Sprintf(`You are working in jackstay run %s, stage %q, visit %d.
The run's intent: %s

Call jackstay_context first: it tells you the intent, your workspace, the
artifacts you may read and write, and the notes left so far. Record what
this stage produces with jackstay_artifact_write, and when you are finished
call jackstay_complete with status done, blocked or failed.

The stage's instructions follow.

---

`, run, stage, visit, strings.TrimSpace(intent))
}

// PreambleDigest is the digest of Preamble's text: bare lowercase hex
// SHA-256.
func PreambleDigest(run, stage string, visit int, intent string) string {
	sum := sha256.Sum256([]byte(Preamble(run, stage, visit, intent)))
	return hex.EncodeToString(sum[:])
}

// ScriptCandidates returns the files, by their path under .jackstay/, that
// may hold the fake agent's script for attempt n of visit visit of stage
// stage, given the agent's scripts directory, in the order they are tried.
func ScriptCandidates(scripts, stage string, visit, n int) []string {
	return []string{
		path.Join(scripts, fmt.Sprintf("%s.%d.%d.json", stage, visit, n)),
		path.Join(scripts, fmt.Sprintf("%s.%d.json", stage, visit)),
		path.Join(scripts, stage+".json"),
	}
}

// answerBody is the body of attempt.tool_answered.
type answerBody struct {
	OK     *bool           `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *mcp.ReplyError `json:"error,omitempty"`
}

// CheckAnswer checks the shape of attempt.tool_answered's answer: one JSON
// object with ok, and an error exactly when ok is false. Evolve and the
// supervisor's AnswerTool both check answers with it.
func CheckAnswer(answer json.RawMessage) error {
	var a answerBody
	dec := json.NewDecoder(bytes.NewReader(answer))
	dec.DisallowUnknownFields()
	t := bytes.TrimSpace(answer)
	if len(t) == 0 || t[0] != '{' {
		return errors.New("the answer is not a JSON object")
	}
	if err := dec.Decode(&a); err != nil || dec.More() {
		return fmt.Errorf("the answer is not a JSON object with ok, result and error: %v", err)
	}
	switch {
	case a.OK == nil:
		return errors.New("the answer has no ok")
	case !*a.OK && a.Error == nil:
		return errors.New("a refusal needs an error")
	case *a.OK && a.Error != nil:
		return errors.New("an answer with ok has no error")
	}
	return nil
}

// answerOK and answerRefused make answers in json.Marshal's fixed-point
// form.
func answerOK(result any) json.RawMessage {
	r, err := json.Marshal(result)
	if err != nil {
		panic(err) // results are maps and structs of strings and numbers
	}
	ok := true
	b, _ := json.Marshal(answerBody{OK: &ok, Result: r})
	return b
}

func answerRefused(format string, args ...any) json.RawMessage {
	ok := false
	b, _ := json.Marshal(answerBody{OK: &ok, Error: &mcp.ReplyError{Code: "refused", Message: fmt.Sprintf(format, args...)}})
	return b
}

// decideAgent decides an active agent stage visit:
//
//   - no attempt yet: request one, with the runner chosen at creation, the
//     prompt, preamble and (fake) script blobs, and the session the engine
//     chooses; the run fails if any of them is missing;
//   - live: record and answer its pending tool calls (see answerCalls),
//     and ask it to stop once it runs past its timeout;
//   - ended after an accepted jackstay_complete: commit and succeed after
//     done and exit 0, else fail the stage with a class naming why (see
//     completedOutcome);
//   - ended without one: the resume policy (see agentEnded): resume the
//     session, nudge it, wait for a usage limit, start afresh, or fail.
func decideAgent(s RunState, st workflow.Stage, now time.Time, p RetryPolicy) []journal.Draft {
	a, ok := s.LatestAttempt(st.ID, s.Visit)
	if !ok {
		spec, fail := agentSpec(s, st, 1)
		if fail != nil {
			return fail
		}
		return requestAgent(st, s.Visit, 1, spec, "")
	}
	switch a.Status {
	case AttemptStatusRunning, AttemptStatusCompleted, AttemptStatusCancelling:
		if ds := answerCalls(s, st, a); len(ds) > 0 {
			return ds
		}
		if a.Status == AttemptStatusCancelling {
			return nil
		}
		if dl, ok := attemptDeadline(a); ok && !now.Before(dl) {
			return []journal.Draft{attemptDraft(EventAttemptCancelRequested, a.Stage, a.Visit, a.N,
				AttemptCancelRequested{Reason: ReasonTimeout})}
		}
	case AttemptStatusExited, AttemptStatusLost:
		if a.Completion != nil {
			return completedOutcome(s, st, a, now)
		}
		return agentEnded(s, st, a, now, p)
	}
	return nil
}

// completedOutcome decides an ended agent attempt whose jackstay_complete
// was accepted: done and a clean exit commit; anything else fails the
// stage (a resume would only be told it already completed).
func completedOutcome(s RunState, st workflow.Stage, a Attempt, now time.Time) []journal.Draft {
	c := a.Completion
	switch {
	case a.CancelReason == ReasonTimeout:
		return stageFailed(s, st, ClassTimeout, "timed out after "+a.Spec.Timeout.String())
	case c.Status == mcp.StatusFailed:
		return stageFailed(s, st, ClassAgentFailed, "the agent failed: "+c.Summary)
	case c.Status == mcp.StatusBlocked:
		return stageFailed(s, st, ClassAgentBlocked, "the agent is blocked: "+c.Summary)
	case a.Status == AttemptStatusLost:
		return stageFailed(s, st, ClassLost, "the agent was lost: "+a.LostReason)
	case a.Signal != "":
		return stageFailed(s, st, ClassExit, "killed by signal "+a.Signal)
	case a.Code != 0:
		return stageFailed(s, st, ClassExit, fmt.Sprintf("exit status %d", a.Code))
	}
	return commitStep(s, st, now)
}

// agentSpec is the spec of attempt n of the current visit of agent stage
// st, as a first turn: the stage's prompt after the preamble, in the
// session the engine chooses (a new one for n > 1, see FreshSessionID).
// fail, if not nil, fails the run: something the agent needs was not
// stored when the run was created.
func agentSpec(s RunState, st workflow.Stage, n int) (spec AttemptSpec, fail []journal.Draft) {
	runner := s.Created.Runners[st.Agent]
	if runner == "" {
		return spec, runFailed(fmt.Sprintf("stage %s: no runner was chosen for agent %q when the run was created", st.ID, st.Agent))
	}
	prompt := s.Created.Files[st.Prompt]
	if prompt == "" {
		return spec, runFailed(fmt.Sprintf("stage %s: prompt %s was not stored when the run was created", st.ID, st.Prompt))
	}
	spec = AttemptSpec{
		Kind:     AttemptKindAgent,
		Workdir:  s.Worktree,
		Timeout:  st.Timeout,
		Agent:    st.Agent,
		Runner:   runner,
		Prompt:   prompt,
		Preamble: PreambleDigest(s.Run, st.ID, s.Visit, s.Created.Intent),
		Policy: &AgentPolicy{
			Access:    st.Access,
			Network:   st.Network,
			Shell:     slices.Clone(s.Workflow.Shell.Allow),
			BudgetUSD: st.BudgetUSD,
		},
		Produces: slices.Clone(st.Produces),
		Result:   cloneSchema(st.Result),
	}
	if runner == workflow.RunnerFake {
		dir := s.Workflow.Agents[st.Agent].Scripts
		for _, p := range ScriptCandidates(dir, st.ID, s.Visit, n) {
			if d := s.Created.Files[p]; d != "" {
				spec.Script = d
				break
			}
		}
		if spec.Script == "" {
			return spec, runFailed(fmt.Sprintf("stage %s: the fake agent has no script for attempt %s: none of %s",
				st.ID, AttemptID(st.ID, s.Visit, n), strings.Join(ScriptCandidates(dir, st.ID, s.Visit, n), ", ")))
		}
	}
	if presetSession[runner] {
		spec.Session = FreshSessionID(s.Run, st.ID, s.Visit, n)
	}
	for _, name := range slices.Concat(st.Needs, st.Produces) {
		if ref, ok := s.Artifacts[name]; ok {
			if spec.Artifacts == nil {
				spec.Artifacts = map[string]blob.Ref{}
			}
			spec.Artifacts[name] = ref
		}
	}
	return spec, nil
}

// requestAgent requests attempt n of visit visit of agent stage st with
// spec, after attempt resumeOf, if any.
func requestAgent(st workflow.Stage, visit, n int, spec AttemptSpec, resumeOf string) []journal.Draft {
	return []journal.Draft{attemptDraft(EventAttemptRequested, st.ID, visit, n, AttemptRequested{
		Spec: spec, Runner: spec.Runner, Prompt: spec.Prompt, Preamble: spec.Preamble,
		ResumePrompt: spec.ResumePrompt, ResumeOf: resumeOf,
	})}
}

func cloneSchema(m map[string][]string) map[string][]string {
	if m == nil {
		return nil
	}
	out := make(map[string][]string, len(m))
	for k, v := range m {
		out[k] = slices.Clone(v)
	}
	return out
}

// answerCalls records and answers the pending tool calls of live agent
// attempt a, in order, in one batch: for each, the record it asks for
// (unless already journaled) and attempt.tool_answered.
//
//   - jackstay_note: note.added, answered {"id": "note-<out seq>"};
//   - jackstay_artifact_write: refused unless the stage produces the
//     artifact and its content was stored; else artifact.recorded,
//     answered {"sha256", "bytes"};
//   - jackstay_complete: checked again (status, summary, result schema)
//     and refused after an accepted one; else attempt.completed, answered
//     {"accepted": true};
//   - jackstay_ask_human: left pending (questions come later);
//   - a spool file that was not a valid request, arguments too long to
//     journal, or any other tool: refused.
func answerCalls(s RunState, st workflow.Stage, a Attempt) []journal.Draft {
	var ds []journal.Draft
	completed := a.Completion != nil
	draft := func(typ string, data any) {
		ds = append(ds, attemptDraft(typ, a.Stage, a.Visit, a.N, data))
	}
	answer := func(c ToolCall, body json.RawMessage) {
		draft(EventAttemptToolAnswered, AttemptToolAnswered{OutSeq: c.OutSeq, Answer: body})
	}
	for _, c := range a.Tools {
		if c.Answered {
			continue
		}
		switch {
		case c.Tool == ToolAskHuman:
			continue
		case c.Error != "":
			answer(c, answerRefused("not a valid request: %s", c.Error))
			continue
		case c.ArgsBlob != nil:
			answer(c, answerRefused("the arguments are too long"))
			continue
		}
		switch c.Tool {
		case ToolNote:
			var in struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal(c.Args, &in); err != nil || in.Text == "" {
				answer(c, answerRefused("a note needs its text"))
				continue
			}
			if !c.Applied {
				draft(EventNoteAdded, NoteAdded{Text: in.Text, OutSeq: c.OutSeq})
			}
			answer(c, answerOK(map[string]string{"id": fmt.Sprintf("note-%d", c.OutSeq)}))
		case ToolArtifactWrite:
			var in struct {
				Name string `json:"name"`
			}
			switch err := json.Unmarshal(c.Args, &in); {
			case err != nil || in.Name == "":
				answer(c, answerRefused("an artifact write needs a name"))
			case !slices.Contains(st.Produces, in.Name):
				answer(c, answerRefused("artifact %q is not one stage %s produces", in.Name, st.ID))
			case c.ContentBlob == nil:
				answer(c, answerRefused("the content of artifact %q was not stored", in.Name))
			default:
				if !c.Applied {
					draft(EventArtifactRecorded, ArtifactRecorded{Name: in.Name, Blob: *c.ContentBlob, OutSeq: c.OutSeq})
				}
				answer(c, answerOK(struct {
					SHA256 string `json:"sha256"`
					Bytes  int64  `json:"bytes"`
				}{c.ContentBlob.SHA256, c.ContentBlob.Size}))
			}
		case ToolComplete:
			if c.Applied {
				answer(c, answerOK(map[string]bool{"accepted": true}))
				continue
			}
			var in struct {
				Status  string                     `json:"status"`
				Summary string                     `json:"summary"`
				Result  map[string]json.RawMessage `json:"result"`
			}
			if err := json.Unmarshal(c.Args, &in); err != nil {
				answer(c, answerRefused("jackstay_complete's arguments do not decode: %v", err))
				continue
			}
			if completed {
				answer(c, answerRefused("already completed: this stage's jackstay_complete was accepted earlier"))
				continue
			}
			if p := mcp.CheckComplete(st.Result, in.Status, in.Summary, in.Result); len(p) > 0 {
				answer(c, answerRefused("jackstay_complete refused: %s", strings.Join(p, "; ")))
				continue
			}
			result := map[string]string{}
			for k, v := range in.Result {
				var str string
				json.Unmarshal(v, &str) // checked by CheckComplete
				result[k] = str
			}
			if len(result) == 0 {
				result = nil
			}
			completed = true
			draft(EventAttemptCompleted, AttemptCompleted{OutSeq: c.OutSeq, Status: in.Status, Summary: in.Summary, Result: result})
			answer(c, answerOK(map[string]bool{"accepted": true}))
		default:
			answer(c, answerRefused("the engine does not answer %s calls", c.Tool))
		}
	}
	return ds
}

// gateArtifacts returns, for each item of show that names an artifact the
// run has, its latest version.
func gateArtifacts(s RunState, show []string) map[string]blob.Ref {
	var out map[string]blob.Ref
	for _, name := range show {
		if ref, ok := s.Artifacts[name]; ok {
			if out == nil {
				out = map[string]blob.Ref{}
			}
			out[name] = ref
		}
	}
	return out
}

// agentContext is what Outbox tells the supervisor beyond an agent
// attempt's spec.
func agentContext(s RunState) *AgentContext {
	return &AgentContext{Intent: s.Created.Intent, Notes: slices.Clone(s.Notes)}
}

// cloneSpec copies an attempt spec, sharing nothing Evolve or a caller
// might write.
func cloneSpec(spec AttemptSpec) AttemptSpec {
	spec.Commands = slices.Clone(spec.Commands)
	spec.Produces = slices.Clone(spec.Produces)
	spec.Artifacts = maps.Clone(spec.Artifacts)
	spec.Result = cloneSchema(spec.Result)
	if spec.Policy != nil {
		p := *spec.Policy
		p.Shell = slices.Clone(p.Shell)
		spec.Policy = &p
	}
	return spec
}
