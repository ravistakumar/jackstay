package runner

import (
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"
)

// Event kinds.
const (
	// KindSessionBound: the agent's native session is known (Session,
	// Model, Version).
	KindSessionBound = "session_bound"
	// KindMessage: the agent said something (Text).
	KindMessage = "message"
	// KindToolCall: the agent called a tool (ToolID, Tool, Input).
	KindToolCall = "tool_call"
	// KindToolResult: a tool answered (ToolID, Output, IsError).
	KindToolResult = "tool_result"
	// KindUsage: tokens and cost so far (Usage).
	KindUsage = "usage"
	// KindTurnEnded: the agent's turn is over (Reason, ResetAt, Text).
	KindTurnEnded = "turn_ended"
	// KindWarning: something the agent or the decoder wants a person to see
	// (Text).
	KindWarning = "warning"
	// KindRaw: a line the decoder could not read, or of a kind it does not
	// know (Raw, RawLen).
	KindRaw = "raw"
)

// Kinds lists every event kind.
var Kinds = []string{KindSessionBound, KindMessage, KindToolCall, KindToolResult, KindUsage, KindTurnEnded, KindWarning, KindRaw}

// Why a turn ended: the Reason of a turn_ended event. Appendix B of the
// design says what the engine does for each.
const (
	// ReasonOK: the turn finished normally.
	ReasonOK = "ok"
	// ReasonLimit: the agent's usage window is used up; ResetAt, when the
	// agent says, is when it opens again.
	ReasonLimit = "limit"
	// ReasonBudget: the agent stopped at the budget it was given.
	ReasonBudget = "budget"
	// ReasonAuth: the agent's login is missing or expired.
	ReasonAuth = "auth"
	// ReasonTransient: a failure worth resuming after a wait, such as an
	// overloaded API.
	ReasonTransient = "transient"
	// ReasonError: any other failure, including a crash.
	ReasonError = "error"
	// ReasonResumeUnavailable: the session to resume cannot be resumed.
	ReasonResumeUnavailable = "resume_unavailable"
)

// Reasons lists every turn_ended reason.
var Reasons = []string{ReasonOK, ReasonLimit, ReasonBudget, ReasonAuth, ReasonTransient, ReasonError, ReasonResumeUnavailable}

// MaxRawBytes caps the bytes a raw event keeps of its line.
const MaxRawBytes = 4096

// Event is one thing that happened in an agent's turn, decoded from its
// output stream. Kind says which fields are set; the others are zero. It
// marshals to JSON and back without loss, so the engine can journal it.
type Event struct {
	// Kind is one of the Kind constants.
	Kind string `json:"kind"`
	// Offset is the byte offset in the stream just past the line that
	// produced the event: how far the stream has been read once the event
	// is handled.
	Offset int64 `json:"offset"`

	// Session, Model and Version: session_bound. Session is the agent's
	// native session ID.
	Session string `json:"session,omitempty"`
	Model   string `json:"model,omitempty"`
	Version string `json:"version,omitempty"`

	// Text: what a message or warning says, or a turn_ended's explanation
	// (such as the agent's own terminal reason).
	Text string `json:"text,omitempty"`

	// ToolID, Tool and Input: tool_call. ToolID pairs a call with its
	// tool_result; Input is the call's arguments, compact JSON as
	// json.Marshal writes it.
	ToolID string          `json:"tool_id,omitempty"`
	Tool   string          `json:"tool,omitempty"`
	Input  json.RawMessage `json:"input,omitempty"`
	// Output and IsError: tool_result.
	Output  string `json:"output,omitempty"`
	IsError bool   `json:"is_error,omitempty"`

	// Usage: usage.
	Usage *Usage `json:"usage,omitempty"`

	// Reason and ResetAt: turn_ended. Reason is one of the Reason
	// constants; ResetAt, for ReasonLimit, is when the usage window opens
	// again, if the agent said.
	Reason  string     `json:"reason,omitempty"`
	ResetAt *time.Time `json:"reset_at,omitempty"`

	// Raw and RawLen: raw. Raw is the line, cut to MaxRawBytes and made
	// valid UTF-8; RawLen is the line's whole length in bytes.
	Raw    string `json:"raw,omitempty"`
	RawLen int    `json:"raw_len,omitempty"`
}

// Usage is what an invocation used, as the agent reports it.
type Usage struct {
	// In and Out are input and output tokens; CacheRead and CacheWrite are
	// input tokens read from and written to the prompt cache.
	In         int64 `json:"in"`
	Out        int64 `json:"out"`
	CacheRead  int64 `json:"cache_read"`
	CacheWrite int64 `json:"cache_write"`
	// CostUSD is what the invocation cost in US dollars, if the agent says;
	// fractions of a cent are kept.
	CostUSD float64 `json:"cost_usd"`
	// Cumulative: the figures are totals for the invocation so far, not
	// for one step of it.
	Cumulative bool `json:"cumulative"`
}

// RawEvent returns the raw event for line, which ended at off: the line
// made valid UTF-8 and cut to at most MaxRawBytes at a character boundary,
// and its whole length.
func RawEvent(line []byte, off int64) Event {
	kept := line
	if len(kept) > MaxRawBytes {
		kept = kept[:MaxRawBytes]
	}
	// Repairing can lengthen the text: a lone invalid byte becomes a
	// three-byte replacement character.
	s := strings.ToValidUTF8(string(kept), "\uFFFD")
	if len(s) > MaxRawBytes {
		s = s[:MaxRawBytes]
		for !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	return Event{Kind: KindRaw, Offset: off, Raw: s, RawLen: len(line)}
}
