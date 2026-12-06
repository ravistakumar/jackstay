package mcp

// Tool names.
const (
	ToolContext       = "jackstay_context"
	ToolArtifactRead  = "jackstay_artifact_read"
	ToolArtifactWrite = "jackstay_artifact_write"
	ToolNote          = "jackstay_note"
	ToolAskHuman      = "jackstay_ask_human"
	ToolComplete      = "jackstay_complete"
)

// Limits on tool arguments, which the tool descriptions state.
const (
	// MaxArtifactBytes is the largest artifact jackstay_artifact_write
	// takes.
	MaxArtifactBytes = 1 << 20
	// DefaultReadLimit and MaxReadLimit bound what one
	// jackstay_artifact_read returns.
	DefaultReadLimit = 256 << 10
	MaxReadLimit     = 1 << 20
	// MaxNoteBytes is the longest note.
	MaxNoteBytes = 16 << 10
	// MaxQuestionBytes is the longest question, MaxOptions the most
	// options a question offers and MaxOptionBytes the longest option.
	MaxQuestionBytes = 4 << 10
	MaxOptions       = 20
	MaxOptionBytes   = 256
	// DefaultWaitSeconds and MaxWaitSeconds bound how long
	// jackstay_ask_human waits for an answer.
	DefaultWaitSeconds = 60
	MaxWaitSeconds     = 600
	// MaxSummaryBytes is the longest summary jackstay_complete takes.
	MaxSummaryBytes = 4 << 10
)

// Statuses jackstay_complete takes (appendix B of the design says what
// each leads to).
const (
	StatusDone    = "done"
	StatusBlocked = "blocked"
	StatusFailed  = "failed"
)

// Statuses lists the statuses jackstay_complete takes.
var Statuses = []string{StatusDone, StatusBlocked, StatusFailed}

// tool is one entry of tools/list.
type tool struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	InputSchema schema `json:"inputSchema"`
}

// schema is the JSON Schema of a tool's arguments: always an object that
// allows no other properties.
type schema struct {
	Type                 string         `json:"type"`
	Properties           map[string]any `json:"properties"`
	Required             []string       `json:"required"`
	AdditionalProperties bool           `json:"additionalProperties"`
}

func object(required []string, props map[string]any) schema {
	if required == nil {
		required = []string{}
	}
	return schema{Type: "object", Properties: props, Required: required}
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

// tools is the compiled-in tool table, in the order tools/list gives it.
var tools = []tool{
	{
		Name: ToolContext,
		Description: "Read what this stage is about: the run's intent, this stage's instructions, " +
			"the artifacts it produces and those of earlier stages it can read, the notes left so far, " +
			"feedback on why this pass started (failing check output, a review, a rejection note), " +
			"the result fields jackstay_complete needs, and answers to your questions. " +
			"Includes the notes, artifacts and answers of this attempt. Call it first.",
		InputSchema: object(nil, map[string]any{}),
	},
	{
		Name: ToolArtifactRead,
		Description: "Read an artifact: one listed by jackstay_context, or one you wrote in this stage " +
			"(the latest version). Returns up to limit bytes (default 262144, at most 1048576) from offset " +
			"(default 0), cut at a UTF-8 character boundary, with the whole artifact's sha256. " +
			"When there is more, next_offset says where to continue.",
		InputSchema: object([]string{"name"}, map[string]any{
			"name":   str("The artifact's name, such as spec."),
			"offset": map[string]any{"type": "integer", "minimum": 0, "description": "Byte offset to start at: 0, or a next_offset an earlier read returned."},
			"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": MaxReadLimit, "description": "Most bytes to return."},
		}),
	},
	{
		Name: ToolArtifactWrite,
		Description: "Write an artifact this stage produces (jackstay_context lists them under produces), " +
			"replacing what you wrote before under that name. The content is UTF-8 text, at most 1048576 bytes. " +
			"Returns its sha256 and size.",
		InputSchema: object([]string{"name", "content"}, map[string]any{
			"name":    str("The artifact's name, one of the stage's produces."),
			"content": str("The whole artifact, usually Markdown."),
		}),
	},
	{
		Name: ToolNote,
		Description: "Leave a note for later stages and for the person running this: a decision, a departure " +
			"from the spec and why, something a reviewer should know. At most 16384 bytes. Returns the note's id.",
		InputSchema: object([]string{"text"}, map[string]any{
			"text": str("The note."),
		}),
	},
	{
		Name: ToolAskHuman,
		Description: "Ask the person running this a question that blocks you and that the code cannot answer. " +
			"Make it one they can answer in a sentence (at most 4096 bytes), optionally with up to 20 options. " +
			"Waits up to wait_seconds (default 60, at most 600) for the answer. " +
			`Returns {"status":"answered","answer":...} or, if no answer came in time, {"status":"pending"}: ` +
			"then end your turn without calling jackstay_complete; the session resumes with the answer.",
		InputSchema: object([]string{"question"}, map[string]any{
			"question":     str("The question."),
			"options":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "maxItems": MaxOptions, "description": "Answers to choose from, if the question has a fixed set."},
			"wait_seconds": map[string]any{"type": "integer", "minimum": 0, "maximum": MaxWaitSeconds, "description": "How long to wait for the answer."},
		}),
	},
	{
		Name: ToolComplete,
		Description: "Finish this stage. status is done when the stage's work is finished, blocked when you " +
			"need a person's decision to go on, failed when you cannot do it. summary says what you did or what " +
			"stopped you, at most 4096 bytes. When jackstay_context shows result fields, a done completion sets " +
			"each of them in result to one of its values, and nothing else. A refused call lists every problem: " +
			"fix them and call again. Call it once, as the last thing you do.",
		InputSchema: object([]string{"status", "summary"}, map[string]any{
			"status":  map[string]any{"type": "string", "enum": Statuses, "description": "done, blocked or failed."},
			"summary": str("What you did, or what stopped you."),
			"result":  map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}, "description": `The stage's result fields, such as {"verdict": "approve"}.`},
		}),
	},
}

// findTool returns the tool called name.
func findTool(name string) (tool, bool) {
	for _, t := range tools {
		if t.Name == name {
			return t, true
		}
	}
	return tool{}, false
}
