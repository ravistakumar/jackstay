package runner

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// NewDecoder returns a decoder for Claude Code's stream-json output.
func (c *Claude) NewDecoder() Decoder { return &claudeDecoder{} }

// claudeDecoder decodes `claude -p --output-format stream-json --verbose`
// (design appendix G). It remembers the end of the last line, whether a
// result ended the turn, and a usage limit the stream reported, with its
// reset time.
type claudeDecoder struct {
	off     int64
	ended   bool
	limit   bool
	limitAt *time.Time
	limitTx string
}

// claudeLineType is the type of a stream-json line; the rest is read by type,
// since the types use the same names for different things ("message" is
// an object in assistant lines and a string in permission_denied ones).
type claudeLineType struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
}

// claudeInit is system/init.
type claudeInit struct {
	SessionID string `json:"session_id"`
	Model     string `json:"model"`
	Version   string `json:"claude_code_version"`
}

// claudeRetry is system/api_retry.
type claudeRetry struct {
	Attempt      int             `json:"attempt"`
	MaxRetries   int             `json:"max_retries"`
	RetryDelayMS int64           `json:"retry_delay_ms"`
	ErrorStatus  *int            `json:"error_status"`
	Error        json.RawMessage `json:"error"`
}

// claudeDenied is system/permission_denied.
type claudeDenied struct {
	ToolName       string `json:"tool_name"`
	DecisionReason string `json:"decision_reason"`
}

// claudeMessage is an assistant or user line.
type claudeMessage struct {
	Message struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

// claudeRateLimit is a rate_limit_event.
type claudeRateLimit struct {
	Info *struct {
		Status        string  `json:"status"`
		ResetsAt      int64   `json:"resetsAt"`
		RateLimitType string  `json:"rateLimitType"`
		Utilization   float64 `json:"utilization"`
	} `json:"rate_limit_info"`
}

// claudeResult is the result line.
type claudeResult struct {
	Subtype        string   `json:"subtype"`
	IsError        *bool    `json:"is_error"`
	TerminalReason string   `json:"terminal_reason"`
	APIError       string   `json:"api_error"`
	Result         string   `json:"result"`
	Errors         []string `json:"errors"`
	TotalCostUSD   float64  `json:"total_cost_usd"`
	Usage          *struct {
		Input       int64 `json:"input_tokens"`
		Output      int64 `json:"output_tokens"`
		CacheRead   int64 `json:"cache_read_input_tokens"`
		CacheCreate int64 `json:"cache_creation_input_tokens"`
	} `json:"usage"`
}

// claudeBlock is one block of a message's content.
type claudeBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
	ToolName  string          `json:"tool_name"`
}

// Decode maps one stream-json line to events:
//
//   - system/init: session_bound (session, model, version);
//   - assistant: a message per text block and a tool_call per tool_use
//     block (an MCP tool is mcp__jackstay__<tool>, often after a ToolSearch
//     call, which is an ordinary tool call);
//   - user: a tool_result per tool_result block;
//   - system/api_retry and system/permission_denied: a warning;
//   - rate_limit_event: turn_ended limit, with its reset time, when the
//     status is rejected or one this decoder does not know; a warning when
//     it is allowed_warning;
//   - result: usage (this invocation's tokens and total_cost_usd; Claude
//     reports per invocation, so not cumulative) and turn_ended, decided
//     by is_error and terminal_reason (see resultReason).
//
// Anything else, including thinking, tool_progress heartbeats and the
// other system subtypes, is a raw event, as is a line that is not a JSON
// object or lacks what its type needs. Decode never fails or panics.
func (d *claudeDecoder) Decode(line []byte, off int64) []Event {
	d.off = off
	var h claudeLineType
	if json.Unmarshal(line, &h) != nil {
		return []Event{RawEvent(line, off)}
	}
	var out []Event
	switch {
	case h.Type == "system" && h.Subtype == "init":
		var l claudeInit
		if json.Unmarshal(line, &l) == nil && l.SessionID != "" {
			out = append(out, Event{Kind: KindSessionBound, Session: l.SessionID, Model: l.Model, Version: l.Version})
		}
	case h.Type == "system" && h.Subtype == "api_retry":
		var l claudeRetry
		if json.Unmarshal(line, &l) == nil {
			out = append(out, Event{Kind: KindWarning, Text: retryText(l)})
		}
	case h.Type == "system" && h.Subtype == "permission_denied":
		var l claudeDenied
		if json.Unmarshal(line, &l) == nil {
			out = append(out, Event{Kind: KindWarning, Text: fmt.Sprintf("permission denied for %s: %s", l.ToolName, l.DecisionReason)})
		}
	case h.Type == "assistant":
		var l claudeMessage
		if json.Unmarshal(line, &l) != nil {
			break
		}
		for _, b := range blocks(l.Message.Content) {
			switch {
			case b.Type == "text" && b.Text != "":
				out = append(out, Event{Kind: KindMessage, Text: b.Text})
			case b.Type == "tool_use" && b.Name != "":
				e := Event{Kind: KindToolCall, ToolID: b.ID, Tool: b.Name}
				if len(b.Input) > 0 {
					// json.Marshal's form of a RawMessage is its own fixed
					// point, so the event reads back unchanged.
					if in, err := json.Marshal(b.Input); err == nil {
						e.Input = in
					}
				}
				out = append(out, e)
			}
		}
	case h.Type == "user":
		var l claudeMessage
		if json.Unmarshal(line, &l) != nil {
			break
		}
		for _, b := range blocks(l.Message.Content) {
			if b.Type == "tool_result" {
				out = append(out, Event{Kind: KindToolResult, ToolID: b.ToolUseID, Output: resultText(b.Content), IsError: b.IsError})
			}
		}
	case h.Type == "rate_limit_event":
		var l claudeRateLimit
		if json.Unmarshal(line, &l) == nil && l.Info != nil {
			out = append(out, d.rateLimit(l)...)
		}
	case h.Type == "result":
		var l claudeResult
		if json.Unmarshal(line, &l) == nil {
			out = append(out, d.result(l)...)
		}
	}
	if len(out) == 0 {
		return []Event{RawEvent(line, off)}
	}
	for i := range out {
		out[i].Offset = off
	}
	return out
}

// rateLimit decodes a rate_limit_event.
func (d *claudeDecoder) rateLimit(l claudeRateLimit) []Event {
	r := l.Info
	window := "usage limit"
	if r.RateLimitType != "" {
		window = "the " + r.RateLimitType + " usage limit"
	}
	at := resetTime(r.ResetsAt)
	switch r.Status {
	case "allowed":
		return nil
	case "allowed_warning":
		text := window + " is near"
		if r.Utilization > 0 {
			text += fmt.Sprintf(" (%.0f%% used)", r.Utilization*100)
		}
		if at != nil {
			text += "; it resets at " + at.Format(time.RFC3339)
		}
		return []Event{{Kind: KindWarning, Text: text}}
	}
	text := window + " was reached"
	if r.RateLimitType == "" {
		text = "the usage limit was reached"
	}
	if r.Status != "rejected" {
		text += " (" + r.Status + ")"
	}
	d.limit, d.limitAt, d.limitTx = true, at, text
	return []Event{{Kind: KindTurnEnded, Reason: ReasonLimit, ResetAt: at, Text: text}}
}

// result decodes the result line: the invocation's usage, then the turn's
// end.
func (d *claudeDecoder) result(l claudeResult) []Event {
	u := &Usage{CostUSD: l.TotalCostUSD}
	if l.Usage != nil {
		u.In, u.Out, u.CacheRead, u.CacheWrite = l.Usage.Input, l.Usage.Output, l.Usage.CacheRead, l.Usage.CacheCreate
	}
	d.ended = true
	end := Event{Kind: KindTurnEnded}
	end.Reason, end.Text = d.resultReason(l)
	if end.Reason == ReasonLimit {
		end.ResetAt, end.Text = d.limitAt, d.limitTx
	}
	return []Event{{Kind: KindUsage, Usage: u}, end}
}

// The api_error values of a result that mean the login is missing or
// refused, and those worth resuming after a wait.
var (
	claudeAuthErrors      = []string{"authentication_failed", "oauth_org_not_allowed", "cloud_credential_error"}
	claudeTransientErrors = []string{"overloaded", "server_error", "rate_limit", "unknown", "connection_failed",
		"no_response", "stream_idle_timeout"}
	// claudeAuthTexts are the messages Claude Code gives when it is not
	// logged in (from the 2.1.326 binary's strings).
	claudeAuthTexts = []string{"Not logged in", "Please run /login", "Invalid API key", "Failed to authenticate"}
)

// resultReason decides why the turn ended from a result: is_error first,
// never the subtype alone or the exit code.
//
//   - not an error: ok;
//   - after a usage limit in the stream: limit;
//   - "No conversation found" (a --resume of a session Claude does not
//     have): resume_unavailable;
//   - error_max_budget_usd or terminal_reason budget_exhausted: budget;
//   - an auth api_error, or Claude's not-logged-in messages: auth;
//   - terminal_reason api_error or a retryable api_error (an unreachable or
//     overloaded API): transient;
//   - anything else, an interrupt (aborted_tools) included: error.
func (d *claudeDecoder) resultReason(l claudeResult) (reason, text string) {
	if l.IsError == nil {
		return ReasonError, "the result does not say whether it is an error"
	}
	explain := l.TerminalReason
	if l.APIError != "" {
		explain = "api_error: " + l.APIError
	}
	if len(l.Errors) > 0 {
		if explain != "" {
			explain += ": "
		}
		explain += l.Errors[0]
	}
	if explain == "" {
		explain = l.Result
	}
	all := strings.Join(append([]string{l.Result}, l.Errors...), "\n")
	switch {
	case !*l.IsError:
		return ReasonOK, l.TerminalReason
	case d.limit:
		return ReasonLimit, ""
	case strings.Contains(all, "No conversation found"):
		return ReasonResumeUnavailable, strings.Join(l.Errors, "; ")
	case l.Subtype == "error_max_budget_usd" || l.TerminalReason == "budget_exhausted":
		return ReasonBudget, strings.Join(l.Errors, "; ")
	case slices.Contains(claudeAuthErrors, l.APIError):
		return ReasonAuth, explain
	case l.APIError == "" && slices.ContainsFunc(claudeAuthTexts, func(s string) bool { return strings.Contains(all, s) }):
		return ReasonAuth, explain
	case slices.Contains(claudeTransientErrors, l.APIError),
		l.APIError == "" && l.TerminalReason == "api_error":
		return ReasonTransient, explain
	}
	return ReasonError, explain
}

// Finish ends a turn that never started: no stream, so no result. An
// agent that exited after starting, whatever its exit, ended its turn only
// if its stream has a result; without one (SIGTERM, a crash) the engine
// decides from the exit alone.
func (d *claudeDecoder) Finish(exit Exit) []Event {
	if d.ended || exit.Error == "" {
		return nil
	}
	d.ended = true
	return []Event{{Kind: KindTurnEnded, Offset: d.off, Reason: ReasonError, Text: "claude could not start: " + exit.Error}}
}

// blocks reads a message's content: a list of blocks, or none.
func blocks(content json.RawMessage) []claudeBlock {
	var bs []claudeBlock
	if json.Unmarshal(content, &bs) != nil {
		return nil
	}
	return bs
}

// resultText is a tool result's content as text: a string as it is, or
// the text of each block (a tool_reference's tool name), one per line.
func resultText(content json.RawMessage) string {
	var s string
	if json.Unmarshal(content, &s) == nil {
		return s
	}
	var parts []string
	for _, b := range blocks(content) {
		switch b.Type {
		case "text":
			parts = append(parts, b.Text)
		case "tool_reference":
			parts = append(parts, b.ToolName)
		}
	}
	return strings.Join(parts, "\n")
}

// retryText describes an api_retry.
func retryText(l claudeRetry) string {
	what := "an API error"
	var s string
	if json.Unmarshal(l.Error, &s) == nil && s != "" {
		what = s
	}
	if l.ErrorStatus != nil {
		what = fmt.Sprintf("%s (HTTP %d)", what, *l.ErrorStatus)
	}
	return fmt.Sprintf("API retry %d of %d in %s: %s", l.Attempt, l.MaxRetries,
		(time.Duration(l.RetryDelayMS) * time.Millisecond).Round(time.Second), what)
}

// resetTime is a reset time in Unix seconds, in UTC, or nil when it is
// absent or cannot be written as an RFC 3339 year.
func resetTime(sec int64) *time.Time {
	if sec <= 0 {
		return nil
	}
	t := time.Unix(sec, 0).UTC()
	if t.Year() > 9999 {
		return nil
	}
	return &t
}
