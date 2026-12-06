package runner

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// NewDecoder returns a decoder for the Codex CLI's `exec --json` output.
// Times Codex prints without a zone are read in this process's local zone;
// NewDecoderIn names the zone.
func (c *Codex) NewDecoder() Decoder { return &codexDecoder{loc: time.Local} }

// NewDecoderIn is NewDecoder reading the times Codex prints without a zone
// in loc: the zone of the run's environment (ZoneOf), so that a daemon in
// another zone, replaying the stream, reads the same reset time.
func (c *Codex) NewDecoderIn(loc *time.Location) Decoder { return &codexDecoder{loc: loc} }

// ZoneOf is the zone a program run with the environment variable TZ (set
// says it is set) prints local times in: the zone TZ names, without
// POSIX's leading colon; UTC for an empty TZ or one that names no zone, as
// the C library reads it; the local zone when TZ is unset.
func ZoneOf(tz string, set bool) *time.Location {
	if !set {
		return time.Local
	}
	tz = strings.TrimPrefix(tz, ":")
	if tz == "" {
		return time.UTC
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.UTC
	}
	return loc
}

// codexDecoder decodes `codex exec --json` (design appendix G). It
// remembers the end of the last line, whether the thread started, whether
// a line ended the turn, the tool items that have started, and a usage
// limit's reset time that names no day.
type codexDecoder struct {
	// loc is the zone Codex prints local times in.
	loc     *time.Location
	off     int64
	bound   bool
	ended   bool
	started map[string]bool
	// clock is a reset time later today ("3:15 PM"), waiting for the exit
	// to say which day today is; clockText is the message that carried it.
	clock     *codexClock
	clockText string
}

// codexClock is a time of day.
type codexClock struct{ hour, min int }

// codexMaxStarted bounds the tool items remembered as started.
const codexMaxStarted = 4096

// codexMaxText bounds the text a turn's end or a warning keeps of an
// error message.
const codexMaxText = 2048

// codexLine is one line of the stream.
type codexLine struct {
	Type     string          `json:"type"`
	ThreadID string          `json:"thread_id"`
	Model    string          `json:"model"`
	Version  string          `json:"cli_version"`
	Item     json.RawMessage `json:"item"`
	Usage    *codexUsage     `json:"usage"`
	Message  string          `json:"message"`
	Error    json.RawMessage `json:"error"`
}

// codexUsage is turn.completed's usage. cached_input_tokens and
// cache_write_input_tokens are part of input_tokens.
type codexUsage struct {
	Input      int64 `json:"input_tokens"`
	Cached     int64 `json:"cached_input_tokens"`
	CacheWrite int64 `json:"cache_write_input_tokens"`
	Output     int64 `json:"output_tokens"`
}

// codexItem is the item of an item.started, item.updated or
// item.completed line; Type says which fields are set.
type codexItem struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	Text   string `json:"text"`
	Status string `json:"status"`
	// command_execution
	Command  string `json:"command"`
	Output   string `json:"aggregated_output"`
	ExitCode *int   `json:"exit_code"`
	// mcp_tool_call
	Server    string          `json:"server"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	Result    *struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"result"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
	// file_change
	Changes json.RawMessage `json:"changes"`
	// error
	Message string `json:"message"`
}

// Decode maps one line to events:
//
//   - thread.started: session_bound, when the thread ID is a UUID (it
//     becomes an argument of a later resume);
//   - item.completed agent_message: a message;
//   - item.started and item.completed for command_execution (tool "shell"),
//     mcp_tool_call (tool mcp__<server>__<tool>) and file_change: a
//     tool_call and a tool_result, an error when the status is failed or
//     the exit code is not zero; an item that completes without having
//     started is both at once;
//   - item.completed error: a warning;
//   - turn.completed: usage (this invocation's tokens, not cumulative, no
//     cost) and turn_ended ok;
//   - turn.failed and error: turn_ended with the reason codexReason reads
//     in the message, except an error that says Codex is reconnecting,
//     which is a warning. Codex prints both lines for one failure; the
//     last end stands.
//
// Anything else (turn.started, reasoning, todo lists, item.updated, types
// this decoder does not know) is a raw event, as is a line that is not a
// JSON object or lacks what its type needs. Decode never fails or panics.
func (d *codexDecoder) Decode(line []byte, off int64) []Event {
	d.off = off
	var l codexLine
	if json.Unmarshal(line, &l) != nil {
		return []Event{RawEvent(line, off)}
	}
	var out []Event
	switch l.Type {
	case "thread.started":
		if uuidRE.MatchString(l.ThreadID) {
			d.bound = true
			out = append(out, Event{Kind: KindSessionBound, Session: l.ThreadID, Model: l.Model, Version: l.Version})
		}
	case "item.started", "item.completed":
		var it codexItem
		if json.Unmarshal(l.Item, &it) == nil {
			out = d.item(it, l.Type == "item.completed")
		}
	case "turn.completed":
		if u := l.Usage; u != nil {
			in := u.Input - u.Cached - u.CacheWrite
			if in < 0 {
				in = 0
			}
			out = append(out, Event{Kind: KindUsage, Usage: &Usage{In: in, Out: u.Output, CacheRead: u.Cached, CacheWrite: u.CacheWrite}})
		}
		d.ended, d.clock = true, nil
		out = append(out, Event{Kind: KindTurnEnded, Reason: ReasonOK})
	case "turn.failed":
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(l.Error, &e)
		out = append(out, d.failed(e.Message))
	case "error":
		if strings.HasPrefix(l.Message, "Reconnecting...") {
			out = append(out, Event{Kind: KindWarning, Text: cutText(l.Message)})
			break
		}
		out = append(out, d.failed(l.Message))
	}
	if len(out) == 0 {
		return []Event{RawEvent(line, off)}
	}
	for i := range out {
		out[i].Offset = off
	}
	return out
}

// item decodes an item that started or completed.
func (d *codexDecoder) item(it codexItem, completed bool) []Event {
	var call Event
	switch it.Type {
	case "agent_message":
		if completed && it.Text != "" {
			return []Event{{Kind: KindMessage, Text: it.Text}}
		}
		return nil
	case "error":
		if completed && it.Message != "" {
			return []Event{{Kind: KindWarning, Text: cutText(it.Message)}}
		}
		return nil
	case "command_execution":
		in, _ := json.Marshal(struct {
			Command string `json:"command"`
		}{it.Command})
		call = Event{Kind: KindToolCall, ToolID: it.ID, Tool: "shell", Input: in}
	case "mcp_tool_call":
		if it.Server == "" || it.Tool == "" {
			return nil
		}
		call = Event{Kind: KindToolCall, ToolID: it.ID, Tool: "mcp__" + it.Server + "__" + it.Tool}
		if len(it.Arguments) > 0 {
			if in, err := json.Marshal(it.Arguments); err == nil {
				call.Input = in
			}
		}
	case "file_change":
		changes := it.Changes
		if len(changes) == 0 {
			changes = json.RawMessage("null")
		}
		in, err := json.Marshal(struct {
			Changes json.RawMessage `json:"changes"`
		}{changes})
		if err != nil {
			return nil
		}
		call = Event{Kind: KindToolCall, ToolID: it.ID, Tool: "file_change", Input: in}
	default:
		return nil
	}
	if !completed {
		if d.started == nil {
			d.started = map[string]bool{}
		}
		if len(d.started) < codexMaxStarted {
			d.started[it.ID] = true
		}
		return []Event{call}
	}
	res := Event{Kind: KindToolResult, ToolID: it.ID}
	switch it.Type {
	case "command_execution":
		res.Output = it.Output
		if it.ExitCode != nil && *it.ExitCode != 0 {
			res.IsError, res.Text = true, fmt.Sprintf("exit status %d", *it.ExitCode)
		}
	case "mcp_tool_call":
		if it.Result != nil {
			var parts []string
			for _, c := range it.Result.Content {
				if c.Type == "text" {
					parts = append(parts, c.Text)
				}
			}
			res.Output = strings.Join(parts, "\n")
		}
		if it.Error != nil {
			res.IsError, res.Output = true, it.Error.Message
		}
	}
	if it.Status == "failed" && res.Text == "" {
		res.IsError, res.Text = true, "failed"
	}
	if d.started[it.ID] {
		delete(d.started, it.ID)
		return []Event{res}
	}
	return []Event{call, res}
}

// failed is the turn's end for a failure with this message.
func (d *codexDecoder) failed(msg string) Event {
	d.ended, d.clock = true, nil
	if msg == "" {
		return Event{Kind: KindTurnEnded, Reason: ReasonError, Text: "the turn failed"}
	}
	e := Event{Kind: KindTurnEnded, Reason: codexReason(msg), Text: cutText(msg)}
	if e.Reason == ReasonLimit {
		e.ResetAt, d.clock = codexReset(msg, d.loc)
		d.clockText = e.Text
	}
	return e
}

// What Codex's failure messages say (from the 0.167.0 binary's strings),
// by the reason they mean.
var (
	// codexLimitTexts: the account's usage window is used up. Being out
	// of credits or over a quota is not a window that reopens: an error.
	codexLimitTexts = []string{"usage limit", "rate limit exceeded"}
	// codexAuthTexts: the login is missing, expired or refused.
	codexAuthTexts = []string{
		"Please sign in again", "Please log out and sign in again",
		"authentication session could not be refreshed", "401 Unauthorized",
		"codex login", "Not signed in", "Not logged in", "no Codex credentials were found",
	}
	// codexTransientTexts: the network or the API failed after Codex's own
	// retries; worth resuming after a wait.
	codexTransientTexts = []string{
		"stream disconnected before completion", "exceeded retry limit", "Connection failed",
		"error sending request", "server overloaded", "high demand",
		"response stream dropped", "stream closed before response.completed",
	}
	codexServerErrorRE = regexp.MustCompile(`unexpected status 5\d\d\b`)
	// codexUnknownThread is what `exec resume` prints, on stderr only, for
	// a thread Codex does not have.
	codexUnknownThread = "no rollout found for thread id"
)

// codexReason reads why a turn failed in its message: limit, then auth,
// then transient; anything else is an error.
func codexReason(msg string) string {
	has := func(texts []string) bool {
		for _, s := range texts {
			if strings.Contains(msg, s) {
				return true
			}
		}
		return false
	}
	switch {
	case has(codexLimitTexts):
		return ReasonLimit
	case has(codexAuthTexts):
		return ReasonAuth
	case has(codexTransientTexts), codexServerErrorRE.MatchString(msg):
		return ReasonTransient
	}
	return ReasonError
}

// codexResetRE matches the reset time of a usage-limit message: "try again
// at 3:15 PM" for later today, "try again at Dec 9th, 2026 3:15 PM"
// otherwise, in Codex's local time with no zone.
var codexResetRE = regexp.MustCompile(`[Tt]ry again at (?:([A-Z][a-z]{2}) (\d{1,2})(?:st|nd|rd|th), (\d{4}) )?(\d{1,2}):(\d{2}) (AM|PM)`)

// codexReset reads a usage-limit message's reset time: the time itself
// when the message names the day, else the time of day, for Finish to
// place once the exit says when the agent ran.
func codexReset(msg string, loc *time.Location) (*time.Time, *codexClock) {
	m := codexResetRE.FindStringSubmatch(msg)
	if m == nil {
		return nil, nil
	}
	if loc == nil {
		loc = time.Local
	}
	if m[1] != "" {
		t, err := time.ParseInLocation("Jan 2, 2006 3:04 PM", fmt.Sprintf("%s %s, %s %s:%s %s", m[1], m[2], m[3], m[4], m[5], m[6]), loc)
		if err != nil || t.Year() < 1 || t.UTC().Year() > 9999 {
			return nil, nil
		}
		t = t.UTC()
		return &t, nil
	}
	t, err := time.Parse("3:04 PM", m[4]+":"+m[5]+" "+m[6])
	if err != nil {
		return nil, nil
	}
	return nil, &codexClock{t.Hour(), t.Minute()}
}

// Finish ends what the stream could not:
//
//   - a usage limit whose reset time named no day: the limit again, with
//     the reset at that time on the day the agent exited (the next day if
//     the time had passed), in Codex's zone;
//   - an agent that could not start: an error;
//   - an agent that exited by itself, with a failure code, before any
//     thread started: resume_unavailable when its stderr says Codex does
//     not have the thread, auth when it says the login is missing. Codex
//     prints these on stderr only.
//
// An agent that exited after its thread started ended its turn only if
// the stream says so; without that (SIGINT, SIGTERM, a crash) the engine
// decides from the exit alone, and nothing else on stderr is a failure.
func (d *codexDecoder) Finish(exit Exit) []Event {
	end := func(reason, text string) []Event {
		d.ended, d.clock = true, nil
		return []Event{{Kind: KindTurnEnded, Offset: d.off, Reason: reason, Text: text}}
	}
	if d.ended {
		if d.clock == nil || exit.EndedAt.IsZero() {
			return nil
		}
		loc := d.loc
		if loc == nil {
			loc = time.Local
		}
		at := exit.EndedAt.In(loc)
		reset := time.Date(at.Year(), at.Month(), at.Day(), d.clock.hour, d.clock.min, 0, 0, loc)
		if reset.Before(at) {
			reset = reset.AddDate(0, 0, 1)
		}
		reset = reset.UTC()
		out := end(ReasonLimit, d.clockText)
		out[0].ResetAt = &reset
		return out
	}
	if exit.Error != "" {
		return end(ReasonError, "codex could not start: "+exit.Error)
	}
	if d.bound || exit.Code == 0 || exit.Signal != "" {
		return nil
	}
	lines := strings.Split(exit.Stderr, "\n")
	for _, line := range lines {
		if strings.Contains(line, codexUnknownThread) {
			return end(ReasonResumeUnavailable, cutText(strings.TrimSpace(line)))
		}
	}
	for _, line := range lines {
		for _, s := range codexAuthTexts {
			if strings.Contains(line, s) {
				return end(ReasonAuth, cutText(strings.TrimSpace(line)))
			}
		}
	}
	return nil
}

// cutText is s as valid UTF-8, cut to codexMaxText bytes at a character
// boundary.
func cutText(s string) string {
	s = strings.ToValidUTF8(s, "�")
	if len(s) <= codexMaxText {
		return s
	}
	s = s[:codexMaxText]
	for i := 0; i < 4 && len(s) > 0; i++ {
		if r := s[len(s)-1]; r < 0x80 {
			break
		} else if r >= 0xC0 {
			s = s[:len(s)-1]
			break
		}
		s = s[:len(s)-1]
	}
	return s
}
