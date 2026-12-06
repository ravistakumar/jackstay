package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ravistakumar/jackstay/internal/fsread"
)

// askPoll is how often jackstay_ask_human looks for its answer.
var askPoll = 200 * time.Millisecond

// errNoContext is the tool failure for an attempt with no context.json.
const errNoContext = "no context for this attempt"

// outcome is what a tool call gives: a result, a tool failure the model
// can fix (isError), or nothing at all (silent: the call was cancelled).
type outcome struct {
	result any    // structuredContent
	err    string // when set, the call failed with this message
	silent bool
}

func failed(format string, args ...any) outcome {
	return outcome{err: fmt.Sprintf(format, args...)}
}

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolResult struct {
	Content           []textContent `json:"content"`
	StructuredContent any           `json:"structuredContent"`
	IsError           bool          `json:"isError"`
}

// render makes the tools/call result: the result as JSON text and as
// structured content, or the failure's message as text.
func (o outcome) render() toolResult {
	if o.err != "" {
		sc := o.result
		if sc == nil {
			sc = map[string]string{"error": o.err}
		}
		return toolResult{Content: []textContent{{"text", o.err}}, StructuredContent: sc, IsError: true}
	}
	b, err := json.Marshal(o.result)
	if err != nil {
		return failed("internal error: %v", err).render()
	}
	return toolResult{Content: []textContent{{"text", string(b)}}, StructuredContent: o.result}
}

// callTool runs the tool called name, which exists.
func (s *server) callTool(ctx context.Context, name, callID string, args json.RawMessage) outcome {
	c, err := ReadContext(s.att)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return failed(errNoContext)
	case err != nil:
		s.logf("%v", err)
		return failed("%s: %v", errNoContext, err)
	}
	var o outcome
	switch name {
	case ToolContext:
		o = s.toolContext(c, args)
	case ToolArtifactRead:
		o = s.toolArtifactRead(c, args)
	case ToolArtifactWrite:
		o = s.toolArtifactWrite(c, callID, args)
	case ToolNote:
		o = s.toolNote(callID, args)
	case ToolAskHuman:
		o = s.toolAskHuman(ctx, c, callID, args)
	case ToolComplete:
		o = s.toolComplete(c, callID, args)
	}
	if o.err != "" {
		s.logf("%s: %s", name, o.err)
	}
	return o
}

// decodeArgs decodes a tool's arguments, an object (or nothing), into dst,
// refusing names other than allowed and values of the wrong type.
func decodeArgs(raw json.RawMessage, dst any, allowed ...string) error {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		raw = json.RawMessage("{}")
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return errors.New("the arguments must be a JSON object")
	}
	var unknown []string
	for k := range m {
		if !slices.Contains(allowed, k) {
			unknown = append(unknown, fmt.Sprintf("%q", k))
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return fmt.Errorf("unknown argument %s; this tool takes %s", strings.Join(unknown, ", "), takes(allowed))
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) && te.Field != "" {
			return fmt.Errorf("argument %q must be %s", te.Field, jsonKind(te.Type.Kind().String()))
		}
		return fmt.Errorf("the arguments do not match the tool's schema: %v", err)
	}
	return nil
}

func takes(allowed []string) string {
	if len(allowed) == 0 {
		return "no arguments"
	}
	return strings.Join(allowed, ", ")
}

func jsonKind(k string) string {
	switch {
	case k == "string":
		return "a string"
	case strings.HasPrefix(k, "int"):
		return "an integer"
	case k == "slice":
		return "a list"
	case k == "map":
		return "an object"
	}
	return "of another type"
}

// sum returns the SHA-256 of b as bare lowercase hex.
func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// validName reports whether an artifact name can be a file name in
// ArtifactsDir.
func validName(name string) bool {
	ok := len(name) >= 1 && len(name) <= 128 && name[0] != '.'
	for i := 0; ok && i < len(name); i++ {
		c := name[i]
		ok = c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-'
	}
	return ok
}

// own is what this attempt has spooled itself.
type own struct {
	notes     []Note
	written   map[string]string // artifact name → latest content
	order     []string          // artifact names in first-write order
	asks      []Request
	questions map[int64]string
	completed bool
}

type writeArgs struct {
	Name    string `json:"name"`
	Content string `json:"content"`
}

type noteArgs struct {
	Text string `json:"text"`
}

type askArgs struct {
	Question    string   `json:"question"`
	Options     []string `json:"options,omitempty"`
	WaitSeconds *int     `json:"wait_seconds,omitempty"`
}

type completeArgs struct {
	Status  string                     `json:"status"`
	Summary string                     `json:"summary"`
	Result  map[string]json.RawMessage `json:"result,omitempty"`
}

// readOwn reads the attempt's spool.
func readOwn(att, stage string) (own, error) {
	reqs, err := readSpool(att)
	if err != nil {
		return own{}, err
	}
	o := own{written: map[string]string{}, questions: map[int64]string{}}
	for _, r := range reqs {
		switch r.Tool {
		case ToolNote:
			var a noteArgs
			if json.Unmarshal(r.Args, &a) == nil {
				o.notes = append(o.notes, Note{ID: fmt.Sprintf("note-%d", r.Seq), Stage: stage, Text: a.Text})
			}
		case ToolArtifactWrite:
			var a writeArgs
			if json.Unmarshal(r.Args, &a) == nil {
				if _, ok := o.written[a.Name]; !ok {
					o.order = append(o.order, a.Name)
				}
				o.written[a.Name] = a.Content
			}
		case ToolAskHuman:
			var a askArgs
			if json.Unmarshal(r.Args, &a) == nil {
				o.asks = append(o.asks, r)
				o.questions[r.Seq] = a.Question
			}
		case ToolComplete:
			o.completed = true
		}
	}
	return o, nil
}

// replyAnswer returns the answer a reply to a question carries.
func replyAnswer(r Reply) (string, error) {
	var res struct {
		Answer *string `json:"answer"`
	}
	if json.Unmarshal(r.Result, &res) != nil || res.Answer == nil {
		return "", errors.New("the reply carries no answer")
	}
	return *res.Answer, nil
}

func (s *server) toolContext(c Context, args json.RawMessage) outcome {
	var a struct{}
	if err := decodeArgs(args, &a); err != nil {
		return failed("%v", err)
	}
	o, err := readOwn(s.att, c.Stage)
	if err != nil {
		return failed("%v", err)
	}
	c.Notes = append(c.Notes, o.notes...)
	for _, name := range o.order {
		content := o.written[name]
		art := Artifact{Name: name, SHA256: sum([]byte(content)), Bytes: int64(len(content))}
		if i := slices.IndexFunc(c.Artifacts, func(x Artifact) bool { return x.Name == name }); i >= 0 {
			c.Artifacts[i] = art
		} else {
			c.Artifacts = append(c.Artifacts, art)
		}
	}
	for _, r := range o.asks {
		rep, ok, err := readReply(s.att, r.Seq)
		if err != nil || !ok || !rep.OK {
			continue
		}
		if ans, err := replyAnswer(rep); err == nil {
			c.Answers = append(c.Answers, Answer{QuestionID: QuestionID(c.Stage, c.Visit, c.Attempt, uint64(r.Seq)), Question: o.questions[r.Seq], Answer: ans})
		}
	}
	// Lists as [] rather than null, for the model's sake.
	if c.Produces == nil {
		c.Produces = []string{}
	}
	if c.Artifacts == nil {
		c.Artifacts = []Artifact{}
	}
	if c.Notes == nil {
		c.Notes = []Note{}
	}
	if c.Answers == nil {
		c.Answers = []Answer{}
	}
	if c.ResultSchema == nil {
		c.ResultSchema = map[string][]string{}
	}
	return outcome{result: c}
}

func (s *server) toolArtifactRead(c Context, args json.RawMessage) outcome {
	var a struct {
		Name   string `json:"name"`
		Offset *int64 `json:"offset"`
		Limit  *int64 `json:"limit"`
	}
	if err := decodeArgs(args, &a, "name", "offset", "limit"); err != nil {
		return failed("%v", err)
	}
	if a.Name == "" {
		return failed("name is required")
	}
	off, limit := int64(0), int64(DefaultReadLimit)
	if a.Offset != nil {
		off = *a.Offset
	}
	if a.Limit != nil {
		limit = *a.Limit
	}
	if off < 0 {
		return failed("offset must not be negative")
	}
	if limit < 1 || limit > MaxReadLimit {
		return failed("limit must be from 1 to %d", MaxReadLimit)
	}
	o, err := readOwn(s.att, c.Stage)
	if err != nil {
		return failed("%v", err)
	}
	var content []byte
	if w, ok := o.written[a.Name]; ok {
		content = []byte(w)
	} else {
		i := slices.IndexFunc(c.Artifacts, func(x Artifact) bool { return x.Name == a.Name })
		if i < 0 || !validName(a.Name) {
			return failed("no artifact %q: this stage can read %s", a.Name, readable(c, o))
		}
		art := c.Artifacts[i]
		b, err := fsread.Read(filepath.Join(s.att, ArtifactsDir, art.Name), art.Bytes)
		switch {
		case errors.Is(err, fsread.ErrTooLarge):
			return failed("artifact %q cannot be read: its content does not match its recorded size", a.Name)
		case err != nil:
			s.logf("artifact %s: %v", art.Name, err)
			return failed("artifact %q cannot be read: its file is missing or unreadable", a.Name)
		}
		if int64(len(b)) != art.Bytes || sum(b) != art.SHA256 {
			return failed("artifact %q cannot be read: its content does not match its recorded sha256", a.Name)
		}
		content = b
	}
	n := int64(len(content))
	if off > n {
		return failed("offset %d is past the end of artifact %q (%d bytes)", off, a.Name, n)
	}
	if off < n && !utf8.RuneStart(content[off]) {
		return failed("offset %d is inside a UTF-8 character; use 0 or a next_offset a read returned", off)
	}
	end := min(off+limit, n)
	for end < n && !utf8.RuneStart(content[end]) {
		end--
	}
	if end == off && off < n {
		// The limit is shorter than the character at off: return that one
		// character whole.
		_, size := utf8.DecodeRune(content[off:])
		end = off + int64(size)
	}
	res := struct {
		Content    string `json:"content"`
		SHA256     string `json:"sha256"`
		NextOffset *int64 `json:"next_offset,omitempty"`
	}{Content: string(content[off:end]), SHA256: sum(content)}
	if end < n {
		res.NextOffset = &end
	}
	return outcome{result: res}
}

// readable lists the artifacts c and o make readable, for a message.
func readable(c Context, o own) string {
	var names []string
	for _, a := range c.Artifacts {
		names = append(names, a.Name)
	}
	for _, n := range o.order {
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return "none yet"
	}
	return strings.Join(names, ", ")
}

func (s *server) toolArtifactWrite(c Context, callID string, args json.RawMessage) outcome {
	var in struct {
		Name    string  `json:"name"`
		Content *string `json:"content"`
	}
	if err := decodeArgs(args, &in, "name", "content"); err != nil {
		return failed("%v", err)
	}
	var a writeArgs
	if in.Content != nil {
		a = writeArgs{Name: in.Name, Content: *in.Content}
	}
	switch {
	case in.Name == "":
		return failed("name is required")
	case in.Content == nil:
		return failed("content is required")
	case !slices.Contains(c.Produces, a.Name):
		if len(c.Produces) == 0 {
			return failed("this stage produces no artifacts, so %q cannot be written", a.Name)
		}
		return failed("artifact %q is not one this stage produces: it produces %s", a.Name, strings.Join(c.Produces, ", "))
	case len(a.Content) > MaxArtifactBytes:
		return failed("content is %d bytes; an artifact is at most %d", len(a.Content), MaxArtifactBytes)
	case !utf8.ValidString(a.Content):
		return failed("content must be valid UTF-8 text")
	}
	if _, err := spool(s.att, ToolArtifactWrite, callID, a, nil); err != nil {
		return failed("the call could not be recorded: %v", err)
	}
	return outcome{result: struct {
		SHA256 string `json:"sha256"`
		Bytes  int    `json:"bytes"`
	}{sum([]byte(a.Content)), len(a.Content)}}
}

func (s *server) toolNote(callID string, args json.RawMessage) outcome {
	var a noteArgs
	if err := decodeArgs(args, &a, "text"); err != nil {
		return failed("%v", err)
	}
	switch {
	case strings.TrimSpace(a.Text) == "":
		return failed("text is required")
	case len(a.Text) > MaxNoteBytes:
		return failed("text is %d bytes; a note is at most %d", len(a.Text), MaxNoteBytes)
	}
	seq, err := spool(s.att, ToolNote, callID, a, nil)
	if err != nil {
		return failed("the call could not be recorded: %v", err)
	}
	return outcome{result: map[string]string{"id": fmt.Sprintf("note-%d", seq)}}
}

type askResult struct {
	Status     string `json:"status"`
	Answer     string `json:"answer,omitempty"`
	QuestionID string `json:"question_id"`
}

func (s *server) toolAskHuman(ctx context.Context, c Context, callID string, args json.RawMessage) outcome {
	var a askArgs
	if err := decodeArgs(args, &a, "question", "options", "wait_seconds"); err != nil {
		return failed("%v", err)
	}
	var problems []string
	switch {
	case strings.TrimSpace(a.Question) == "":
		problems = append(problems, "question is required")
	case len(a.Question) > MaxQuestionBytes:
		problems = append(problems, fmt.Sprintf("question is %d bytes; at most %d", len(a.Question), MaxQuestionBytes))
	}
	if len(a.Options) > MaxOptions {
		problems = append(problems, fmt.Sprintf("%d options; at most %d", len(a.Options), MaxOptions))
	}
	for i, opt := range a.Options {
		switch {
		case strings.TrimSpace(opt) == "":
			problems = append(problems, fmt.Sprintf("option %d is empty", i+1))
		case len(opt) > MaxOptionBytes:
			problems = append(problems, fmt.Sprintf("option %d is %d bytes; at most %d", i+1, len(opt), MaxOptionBytes))
		case slices.Contains(a.Options[:i], opt):
			problems = append(problems, fmt.Sprintf("option %d repeats %q", i+1, opt))
		}
	}
	wait := DefaultWaitSeconds
	if a.WaitSeconds != nil {
		wait = *a.WaitSeconds
	}
	if wait < 0 || wait > MaxWaitSeconds {
		problems = append(problems, fmt.Sprintf("wait_seconds must be from 0 to %d", MaxWaitSeconds))
	}
	if len(problems) > 0 {
		return failed("%s", strings.Join(problems, "; "))
	}
	a.WaitSeconds = &wait
	deadline := time.Now().Add(time.Duration(wait) * time.Second).UTC()
	seq, err := spool(s.att, ToolAskHuman, callID, a, &deadline)
	if err != nil {
		return failed("the call could not be recorded: %v", err)
	}
	qid := QuestionID(c.Stage, c.Visit, c.Attempt, uint64(seq))
	tick := time.NewTicker(askPoll)
	defer tick.Stop()
	for {
		r, ok, err := readReply(s.att, seq)
		switch {
		case err != nil:
			s.logf("%v", err)
		case ok && !r.OK:
			msg := "the question was refused"
			if r.Error != nil && r.Error.Message != "" {
				msg += ": " + r.Error.Message
			}
			return failed("%s", msg)
		case ok:
			ans, err := replyAnswer(r)
			if err != nil {
				s.logf("reply %d: %v", seq, err)
				break
			}
			return outcome{result: askResult{Status: "answered", Answer: ans, QuestionID: qid}}
		}
		if !time.Now().Before(deadline) {
			return outcome{result: askResult{Status: "pending", QuestionID: qid}}
		}
		select {
		case <-ctx.Done():
			return outcome{silent: true}
		case <-tick.C:
		}
	}
}

func (s *server) toolComplete(c Context, callID string, args json.RawMessage) outcome {
	s.completeMu.Lock()
	defer s.completeMu.Unlock()
	if s.completed {
		return failed("already completed: this stage's jackstay_complete was accepted earlier")
	}
	o, err := readOwn(s.att, c.Stage)
	if err != nil {
		return failed("%v", err)
	} else if o.completed {
		s.completed = true
		return failed("already completed: this stage's jackstay_complete was accepted earlier")
	}
	var a completeArgs
	if err := decodeArgs(args, &a, "status", "summary", "result"); err != nil {
		return failed("%v", err)
	}
	problems := checkComplete(c, a)
	problems = append(problems, CheckProduced(a.Status, c.Produces, func(name string) bool {
		_, own := o.written[name]
		return own || slices.ContainsFunc(c.Artifacts, func(x Artifact) bool { return x.Name == name })
	})...)
	if len(problems) > 0 {
		return outcome{
			err:    "jackstay_complete refused; fix these and call it again:\n- " + strings.Join(problems, "\n- "),
			result: map[string]any{"accepted": false, "errors": problems},
		}
	}
	result := map[string]string{}
	for k, v := range a.Result {
		var str string
		json.Unmarshal(v, &str) // checked by checkComplete
		result[k] = str
	}
	rec := struct {
		Status  string            `json:"status"`
		Summary string            `json:"summary"`
		Result  map[string]string `json:"result,omitempty"`
	}{a.Status, a.Summary, result}
	if _, err := spool(s.att, ToolComplete, callID, rec, nil); err != nil {
		return failed("the call could not be recorded: %v", err)
	}
	s.completed = true
	return outcome{result: map[string]bool{"accepted": true}}
}

// CheckProduced lists, for a jackstay_complete with status done, each
// artifact the stage produces that was never written (written says
// whether one was). The tool server checks a call with it, and the engine
// checks the spooled call again.
func CheckProduced(status string, produces []string, written func(name string) bool) []string {
	if status != StatusDone {
		return nil
	}
	var p []string
	for _, name := range produces {
		if !written(name) {
			p = append(p, fmt.Sprintf("artifact %q is not written: write every artifact this stage produces with jackstay_artifact_write before completing done", name))
		}
	}
	return p
}

// checkComplete lists every problem with a completion.
func checkComplete(c Context, a completeArgs) []string {
	return CheckComplete(c.ResultSchema, a.Status, a.Summary, a.Result)
}

// CheckComplete lists every problem with a jackstay_complete of status,
// summary and result (each value raw JSON, which must be a string) for a
// stage whose result schema is schema: a status that is not one of
// Statuses, a missing or overlong summary, a result field the schema does
// not have or a value it does not allow, and, for status done, a field of
// the schema left out. The tool server checks a call with it, and the
// engine checks the spooled call again before it records it.
func CheckComplete(schema map[string][]string, status, summary string, result map[string]json.RawMessage) []string {
	c := Context{ResultSchema: schema}
	a := completeArgs{Status: status, Summary: summary, Result: result}
	var p []string
	switch {
	case a.Status == "":
		p = append(p, "status is required: one of done, blocked, failed")
	case !slices.Contains(Statuses, a.Status):
		p = append(p, fmt.Sprintf("status %q is not one of done, blocked, failed", a.Status))
	}
	switch {
	case strings.TrimSpace(a.Summary) == "":
		p = append(p, "summary is required")
	case len(a.Summary) > MaxSummaryBytes:
		p = append(p, fmt.Sprintf("summary is %d bytes; at most %d", len(a.Summary), MaxSummaryBytes))
	}
	fields := make([]string, 0, len(c.ResultSchema))
	for f := range c.ResultSchema {
		fields = append(fields, f)
	}
	sort.Strings(fields)
	keys := make([]string, 0, len(a.Result))
	for k := range a.Result {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		values, ok := c.ResultSchema[k]
		if !ok {
			if len(fields) == 0 {
				p = append(p, fmt.Sprintf("result.%s is not a field of this stage's result: this stage takes no result", k))
			} else {
				p = append(p, fmt.Sprintf("result.%s is not a field of this stage's result: its fields are %s", k, strings.Join(fields, ", ")))
			}
			continue
		}
		var v string
		if json.Unmarshal(a.Result[k], &v) != nil {
			p = append(p, fmt.Sprintf("result.%s must be a string: one of %s", k, strings.Join(values, ", ")))
		} else if !slices.Contains(values, v) {
			p = append(p, fmt.Sprintf("result.%s %q is not one of %s", k, v, strings.Join(values, ", ")))
		}
	}
	if a.Status == StatusDone {
		for _, f := range fields {
			if _, ok := a.Result[f]; !ok {
				p = append(p, fmt.Sprintf("result.%s is required when status is done: one of %s", f, strings.Join(c.ResultSchema[f], ", ")))
			}
		}
	}
	return p
}
