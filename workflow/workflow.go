package workflow

import (
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// Stage types.
const (
	// TypeCommand is a stage the harness runs: shell commands, in order.
	TypeCommand = "command"
	// TypeGate is a stage that waits for a person to approve or reject.
	TypeGate = "gate"
	// TypeAgent is a stage a coding agent does, in a session the harness
	// starts. The daemon refuses a run whose agents' runners, and their
	// fallbacks, are not supported yet.
	TypeAgent = "agent"
)

// Runners: the coding agents a workflow's agents can be.
const (
	// RunnerClaude is Claude Code.
	RunnerClaude = "claude"
	// RunnerCodex is the Codex CLI.
	RunnerCodex = "codex"
	// RunnerFake is jackstay's scripted fake agent (package runner), a
	// stand-in for tests that drives a script instead of a model.
	RunnerFake = "fake"
)

// Access levels of an agent stage: what the agent may change.
const (
	// AccessRead lets the agent read the worktree but edit nothing.
	AccessRead = "read"
	// AccessWrite lets the agent edit files inside the worktree.
	AccessWrite = "write"
	// AccessFull leaves the agent unrestricted. A workflow must set
	// allow_full_access for a stage to use it.
	AccessFull = "full"
)

// Sessions: what an agent stage does when the run comes back to it.
const (
	// SessionContinue resumes the stage's earlier session (the default).
	SessionContinue = "continue"
	// SessionFresh starts a new session on every visit.
	SessionFresh = "fresh"
)

// Network settings of an agent stage's shell.
const (
	// NetworkOn lets the agent's shell reach the network.
	NetworkOn = "on"
	// NetworkOff keeps the agent's shell off the network (the default).
	NetworkOff = "off"
)

// Built-in prompts. A stage's prompt is either a file under .jackstay/ or
// BuiltinPrefix followed by one of these names.
const (
	// BuiltinPrefix starts a prompt that names a built-in one.
	BuiltinPrefix = "builtin:"
	// BuiltinSpec turns the intent into a spec.
	BuiltinSpec = "spec"
	// BuiltinImplement implements the spec.
	BuiltinImplement = "implement"
	// BuiltinReview reviews the change against the spec.
	BuiltinReview = "review"
)

// Workspace roots: where a run's working copy of the repository lives.
const (
	// RootData puts the worktree under the jackstay data directory.
	RootData = "data"
	// RootSibling puts the worktree next to the repository.
	RootSibling = "sibling"
)

// Defaults for keys a workflow file leaves out.
const (
	// DefaultTimeout is how long a command or agent stage may run when
	// neither the stage nor the workflow's defaults say.
	DefaultTimeout = Duration(45 * time.Minute)
	// DefaultMaxLoops is how many times a command or agent stage may send
	// the run back to an earlier stage.
	DefaultMaxLoops = 3
)

// A Workflow is a parsed workflow file with its defaults filled in.
//
// A Workflow that came from [Parse] has been checked; one built by hand has
// not. Either marshals to JSON and back to an equal value, and the JSON a
// parsed Workflow marshals to is itself a valid workflow file that parses to
// the same Workflow.
type Workflow struct {
	// Version is the file format version. It is always 1.
	Version int `json:"version"`
	// Defaults holds settings that stages inherit.
	Defaults Defaults `json:"defaults"`
	// Agents are the agents stages can name, by name. Each name matches
	// ^[a-z][a-z0-9-]{0,31}$.
	Agents map[string]Agent `json:"agents,omitzero"`
	// Workspace says where the run's working copy lives and how to prepare it.
	Workspace Workspace `json:"workspace"`
	// Env names the environment variables the stages may see.
	Env Env `json:"env"`
	// Shell limits an agent's shell where the agent cannot sandbox it.
	Shell Shell `json:"shell,omitzero"`
	// AllowFullAccess lets agent stages use [AccessFull].
	AllowFullAccess bool `json:"allow_full_access,omitempty"`
	// Stages are the stages in the order they run. There is at least one.
	Stages []Stage `json:"stages"`
}

// Defaults are the workflow-wide settings stages inherit.
type Defaults struct {
	// Agent is the agent of an agent stage that names none.
	Agent string `json:"agent,omitempty"`
	// Timeout is the time limit of a command or agent stage that sets none
	// of its own.
	Timeout Duration `json:"timeout,omitzero"`
	// BudgetUSD is the budget of an agent stage that sets none. Zero means
	// none.
	BudgetUSD USD `json:"budget_usd,omitzero"`
}

// An Agent is a coding agent stages can use.
type Agent struct {
	// Runner is the agent program: [RunnerClaude], [RunnerCodex] or
	// [RunnerFake].
	Runner string `json:"runner"`
	// Fallback is another runner to use when Runner is not supported (and,
	// once the adapters can probe it, not installed), or empty.
	Fallback string `json:"fallback,omitempty"`
	// Scripts is the directory, a slash-separated path relative to
	// .jackstay/, that holds the fake agent's scripts: set when Runner or
	// Fallback is [RunnerFake], and only then. The script for an attempt is
	// the first that exists of <stage>.<visit>.<n>.json,
	// <stage>.<visit>.json and <stage>.json in it.
	Scripts string `json:"scripts,omitempty"`
	// Model is the model the agent runs on, passed to the runner as written
	// (Claude Code's --model, Codex's -m), or empty for the runner's own
	// default. It is letters, digits and . _ : / [ ] -, does not start with
	// -, and is at most 128 characters. An agent whose fallback is claude
	// or codex has none: a model name belongs to one runner.
	Model string `json:"model,omitempty"`
	// Effort is how hard the agent thinks (Claude Code's --effort, Codex's
	// model_reasoning_effort), or empty for the runner's own default. It is
	// one of [Efforts] of the runner, and of the fallback when there is one.
	// The fake runner takes any effort another runner does, and ignores it
	// and the model.
	Effort string `json:"effort,omitempty"`
}

// Shell is the allow-list an agent's shell is held to where the agent cannot
// sandbox it.
type Shell struct {
	// Allow lists the commands allowed, as globs.
	Allow []string `json:"allow,omitzero"`
}

// Workspace says where a run works and how the working copy is prepared.
type Workspace struct {
	// Root is [RootData] or [RootSibling].
	Root string `json:"root,omitempty"`
	// Setup is a list of shell commands run once, in order, in a new working
	// copy before the first stage.
	Setup []string `json:"setup,omitzero"`
}

// Env names environment variables. Values are never stored in the workflow.
type Env struct {
	// Pass lists variables copied from the environment of the shell that ran
	// "jackstay run" into the stages' commands.
	Pass []string `json:"pass,omitzero"`
	// Secret lists variables captured the same way whose values are kept out
	// of the journal and every blob.
	Secret []string `json:"secret,omitzero"`
}

// A Stage is one step of a workflow. Which fields apply depends on Type.
//
// A command stage uses Run, OnFail, MaxLoops, Idempotent and Timeout. A gate
// stage uses Show, OnReject and Expires. An agent stage uses Agent, Access,
// Prompt, Produces, Needs, Session, Network, BudgetUSD, Result, OnResult,
// OnFail, MaxLoops and Timeout. ID and Type apply to all. The other fields
// are zero.
type Stage struct {
	// ID names the stage. It matches ^[a-z][a-z0-9-]{0,31}$ and is unique in
	// the workflow.
	ID string `json:"id"`
	// Type is [TypeCommand], [TypeGate] or [TypeAgent].
	Type string `json:"type"`

	// Run is the shell commands of a command stage, each run with sh -c, in
	// order. An empty list is allowed: the stage then succeeds at once.
	Run []string `json:"run,omitzero"`
	// OnFail names an earlier stage a failing command or agent stage sends
	// the run back to, or is empty to fail the run.
	OnFail string `json:"on_fail,omitempty"`
	// OnReject names the earlier stage a rejected gate sends the run back to,
	// or is empty to fail the run. Rejecting is a person's choice, so it has
	// no cap.
	OnReject string `json:"on_reject,omitempty"`
	// MaxLoops caps how many times OnFail (and on an agent stage OnResult)
	// may loop back, together: 1 to 20, default 3.
	MaxLoops int `json:"max_loops,omitempty"`
	// Idempotent says the stage's commands may safely run again after a crash
	// left it unknown whether they ran. When false the run asks first.
	// Default true.
	Idempotent bool `json:"idempotent"`
	// Timeout is how long a command or agent stage may run. A parsed
	// workflow always has one: the stage's own, else the workflow's default.
	Timeout Duration `json:"timeout,omitzero"`
	// Expires is how long a gate waits for a decision before the run fails.
	// Zero means it never expires.
	Expires Duration `json:"expires,omitzero"`
	// Show lists what a gate presents: "diff", or the id of an earlier command
	// stage, meaning its latest result. "diff" always means the diff.
	//
	// An artifact produced by an earlier stage may be shown too: "diff"
	// comes first, then artifacts, then command stages.
	Show []string `json:"show,omitzero"`

	// Agent names the agent, a key of the workflow's Agents. A parsed
	// workflow fills in the default agent.
	Agent string `json:"agent,omitempty"`
	// Access is [AccessRead], [AccessWrite] or [AccessFull].
	Access string `json:"access,omitempty"`
	// Prompt is the stage's prompt: a slash-separated path relative to
	// .jackstay/, or [BuiltinPrefix] and a built-in prompt's name.
	Prompt string `json:"prompt,omitempty"`
	// Produces names the artifacts the stage writes. Each artifact is
	// produced by one stage.
	Produces []string `json:"produces,omitzero"`
	// Needs names artifacts produced by earlier stages that the stage reads.
	Needs []string `json:"needs,omitzero"`
	// Session is [SessionContinue] (the default) or [SessionFresh].
	Session string `json:"session,omitempty"`
	// Network is [NetworkOff] (the default) or [NetworkOn].
	Network string `json:"network,omitempty"`
	// BudgetUSD caps what one visit of the stage may spend, or is zero for
	// no cap. A parsed workflow fills in the default budget.
	BudgetUSD USD `json:"budget_usd,omitzero"`
	// Result declares the structured result the agent completes with: one
	// field and the values it may take.
	Result map[string][]string `json:"result,omitzero"`
	// OnResult maps values of the Result field to earlier stages the run goes
	// back to when the agent completes with that value.
	OnResult map[string]string `json:"on_result,omitzero"`
}

// MarshalJSON writes the stage with the keys that apply to its type: the
// others are zero in a parsed workflow and left out. A gate or an agent
// stage has no "idempotent" key; a command stage always has one, so that
// "false" is written down rather than left to a default.
func (s Stage) MarshalJSON() ([]byte, error) {
	type plain Stage // the same fields without this method
	w := struct {
		plain
		// Idempotent shadows plain's, which this struct would otherwise write.
		Idempotent *bool `json:"idempotent,omitempty"`
	}{plain: plain(s)}
	if s.Type == TypeCommand || s.Idempotent {
		w.Idempotent = &s.Idempotent
	}
	return json.Marshal(w)
}

// Stage returns the stage with the given id and its index in Stages. If there
// is none it returns the zero Stage, -1 and false.
func (w *Workflow) Stage(id string) (Stage, int, bool) {
	for i, s := range w.Stages {
		if s.ID == id {
			return s, i, true
		}
	}
	return Stage{}, -1, false
}

// PromptFiles returns the prompt files the agent stages name, as written
// (relative to .jackstay/), each once, in stage order. Built-in prompts are
// not files and are left out.
func (w *Workflow) PromptFiles() []string {
	var files []string
	for _, s := range w.Stages {
		if s.Type != TypeAgent || s.Prompt == "" || strings.HasPrefix(s.Prompt, BuiltinPrefix) {
			continue
		}
		if !slices.Contains(files, s.Prompt) {
			files = append(files, s.Prompt)
		}
	}
	return files
}

// ScriptDirs returns the scripts directories of the workflow's agents, as
// written (relative to .jackstay/), each once, sorted.
func (w *Workflow) ScriptDirs() []string {
	var dirs []string
	for _, a := range w.Agents {
		if a.Scripts != "" && !slices.Contains(dirs, a.Scripts) {
			dirs = append(dirs, a.Scripts)
		}
	}
	slices.Sort(dirs)
	return dirs
}
