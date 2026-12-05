package workflow

import (
	"encoding/json"
	"time"
)

// Stage types.
const (
	// TypeCommand is a stage the harness runs: shell commands, in order.
	TypeCommand = "command"
	// TypeGate is a stage that waits for a person to approve or reject.
	TypeGate = "gate"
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
	// DefaultTimeout is how long a command stage may run when neither the
	// stage nor the workflow's defaults say.
	DefaultTimeout = Duration(45 * time.Minute)
	// DefaultMaxLoops is how many times a failing command stage may send the
	// run back to an earlier stage.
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
	// Workspace says where the run's working copy lives and how to prepare it.
	Workspace Workspace `json:"workspace"`
	// Env names the environment variables the stages may see.
	Env Env `json:"env"`
	// Stages are the stages in the order they run. There is at least one.
	Stages []Stage `json:"stages"`
}

// Defaults are the workflow-wide settings stages inherit.
type Defaults struct {
	// Timeout is the time limit of a command stage that sets none of its own.
	Timeout Duration `json:"timeout,omitzero"`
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
// stage uses Show, OnReject and Expires. ID and Type apply to both. The other
// fields are zero.
type Stage struct {
	// ID names the stage. It matches ^[a-z][a-z0-9-]{0,31}$ and is unique in
	// the workflow.
	ID string `json:"id"`
	// Type is [TypeCommand] or [TypeGate].
	Type string `json:"type"`

	// Run is the shell commands of a command stage, each run with sh -c, in
	// order. An empty list is allowed: the stage then succeeds at once.
	Run []string `json:"run,omitzero"`
	// OnFail names an earlier stage a failing command stage sends the run back
	// to, or is empty to fail the run.
	OnFail string `json:"on_fail,omitempty"`
	// OnReject names the earlier stage a rejected gate sends the run back to,
	// or is empty to fail the run. Rejecting is a person's choice, so it has
	// no cap.
	OnReject string `json:"on_reject,omitempty"`
	// MaxLoops caps how many times OnFail may loop back: 1 to 20, default 3.
	MaxLoops int `json:"max_loops,omitempty"`
	// Idempotent says the stage's commands may safely run again after a crash
	// left it unknown whether they ran. When false the run asks first.
	// Default true.
	Idempotent bool `json:"idempotent"`
	// Timeout is how long a command stage may run. A parsed workflow always
	// has one: the stage's own, else the workflow's default.
	Timeout Duration `json:"timeout,omitzero"`
	// Expires is how long a gate waits for a decision before the run fails.
	// Zero means it never expires.
	Expires Duration `json:"expires,omitzero"`
	// Show lists what a gate presents: "diff", or the id of an earlier command
	// stage, meaning its latest result. "diff" always means the diff.
	Show []string `json:"show,omitzero"`
}

// MarshalJSON writes the stage with the keys that apply to its type. A gate
// has no "idempotent" key; a command stage always has one, so that "false" is
// written down rather than left to a default.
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
