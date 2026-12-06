package mcp

import (
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/ravistakumar/jackstay/internal/fsread"
	"github.com/ravistakumar/jackstay/internal/shim"
)

// ContextFile is the name of the context file in an attempt directory.
const ContextFile = "context.json"

// ArtifactsDir is the directory in an attempt directory that holds the
// content of the artifacts listed in the context, one file per artifact
// named after it. The daemon places them.
const ArtifactsDir = "artifacts"

// ContextVersion is the version of context.json this package reads and
// writes.
const ContextVersion = 1

// maxContextSize bounds what ReadContext reads.
const maxContextSize = 8 << 20

// Context is what the daemon tells the tool server about an attempt,
// written as context.json in the attempt directory before the agent starts.
// The tool server checks calls against it and returns it, with what the
// attempt added itself, from jackstay_context.
type Context struct {
	// V is ContextVersion.
	V int `json:"v"`
	// RunID, Stage, Visit and Attempt say which attempt this is: Visit is
	// the stage visit (from 1) and Attempt the attempt in that visit (from
	// 1).
	RunID   string `json:"run_id"`
	Stage   string `json:"stage"`
	Visit   int    `json:"visit"`
	Attempt int    `json:"attempt"`
	// Intent is the run's intent; Workspace the path of its worktree;
	// Instructions the stage's prompt.
	Intent       string `json:"intent"`
	Workspace    string `json:"workspace"`
	Instructions string `json:"instructions"`
	// Produces lists the artifacts this stage may write.
	Produces []string `json:"produces"`
	// Artifacts lists the artifacts of earlier stages that this stage may
	// read; their content is in ArtifactsDir.
	Artifacts []Artifact `json:"artifacts"`
	// Notes are the notes left so far in the run.
	Notes []Note `json:"notes"`
	// Feedback says why this visit started, when it is not the first: a
	// failing check's output, a review, a rejection note.
	Feedback string `json:"feedback,omitempty"`
	// ResultSchema is the stage's result: each field and the values it
	// may take.
	ResultSchema map[string][]string `json:"result_schema"`
	// Answers are the answers to questions this stage asked.
	Answers []Answer `json:"answers"`
}

// Artifact names an artifact and its content's SHA-256 (bare lowercase
// hex) and size.
type Artifact struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

// Note is a note left by a stage.
type Note struct {
	ID    string `json:"id"`
	Stage string `json:"stage"`
	Text  string `json:"text"`
}

// Answer is a person's answer to a question from jackstay_ask_human (or
// to a blocked completion). QuestionID is the question_id the tool told
// the agent (QuestionID); Gate, when the daemon lists the answer, is the
// question gate's ID, as jackstay answer names it.
type Answer struct {
	QuestionID string `json:"question_id"`
	Gate       string `json:"gate,omitempty"`
	Question   string `json:"question"`
	Answer     string `json:"answer"`
}

// QuestionID is the question_id of the question that tool call seq of
// attempt attempt of visit visit of stage asked: "q-<stage>.<visit>.a<attempt>-<seq>",
// such as q-implement.1.a1-3. It is the same in the tool's reply, in the
// attempt's own jackstay_context and in the context of every later
// attempt, so an agent told a question is pending finds its answer by it.
func QuestionID(stage string, visit, attempt int, seq uint64) string {
	return fmt.Sprintf("q-%s.%d.a%d-%d", stage, visit, attempt, seq)
}

// ReadContext reads the context file of the attempt directory att. A
// missing file gives an error matching fs.ErrNotExist.
func ReadContext(att string) (Context, error) {
	b, err := fsread.Read(filepath.Join(att, ContextFile), maxContextSize)
	if err != nil {
		return Context{}, fmt.Errorf("mcp: reading the context: %w", err)
	}
	var c Context
	if err := json.Unmarshal(b, &c); err != nil {
		return Context{}, fmt.Errorf("mcp: reading the context: %w", err)
	}
	if c.V != ContextVersion {
		return Context{}, fmt.Errorf("mcp: reading the context: version %d, want %d", c.V, ContextVersion)
	}
	return c, nil
}

// WriteContext writes c as the context file of the attempt directory att,
// with V set to ContextVersion, atomically and durably.
func WriteContext(att string, c Context) error {
	c.V = ContextVersion
	if err := shim.WriteJSONAtomic(att, ContextFile, c); err != nil {
		return fmt.Errorf("mcp: writing the context: %w", err)
	}
	return nil
}
