package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/fsread"
	"github.com/ravistakumar/jackstay/internal/mailbox"
	"github.com/ravistakumar/jackstay/mcp"
)

// answerBody is attempt.tool_answered's answer: an mcp.Reply without its
// version and sequence number.
type answerBody struct {
	OK     *bool           `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *mcp.ReplyError `json:"error,omitempty"`
}

// AnswerTool writes answer, the body of attempt.tool_answered
// ({"ok": true, "result": ...} or {"ok": false, "error": {...}}), as the
// reply to tool call outSeq of attempt ref: in/<outSeq>.json, published
// durably with mcp.WriteReply. A reply already there that says the same is
// success; one that says something else is an error, and is left as it is.
// The attempt directory must exist: nothing is created for an attempt that
// is gone.
func (s *Supervisor) AnswerTool(ctx context.Context, ref engine.AttemptRef, outSeq uint64, answer json.RawMessage) error {
	if outSeq < 1 {
		return fmt.Errorf("supervisor: tool call %d: sequence numbers start at 1", outSeq)
	}
	var a answerBody
	dec := json.NewDecoder(bytes.NewReader(answer))
	if err := dec.Decode(&a); err != nil || dec.More() || bytes.TrimSpace(answer)[0] != '{' {
		return fmt.Errorf("supervisor: tool call %d: the answer is not a JSON object: %v", outSeq, err)
	}
	switch {
	case a.OK == nil:
		return fmt.Errorf("supervisor: tool call %d: the answer has no ok", outSeq)
	case !*a.OK && a.Error == nil:
		return fmt.Errorf("supervisor: tool call %d: a refusal needs an error", outSeq)
	case *a.OK && a.Error != nil:
		return fmt.Errorf("supervisor: tool call %d: an answer with ok has no error", outSeq)
	}
	dir := AttemptDir(s.opt.Home, ref)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return fmt.Errorf("supervisor: tool call %d of %s: no attempt directory: %v", outSeq, filepath.Base(dir), err)
	}
	r := mcp.Reply{Seq: int64(outSeq), OK: *a.OK, Result: a.Result, Error: a.Error}
	err := mcp.WriteReply(dir, r)
	if !errors.Is(err, mailbox.ErrExists) {
		return err
	}
	// Already written: fine if it says the same.
	r.V = mcp.SpoolVersion
	want, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("supervisor: %w", err)
	}
	b, err := fsread.Read(filepath.Join(dir, mcp.InDir, mcp.SpoolName(int64(outSeq))), mcp.MaxSpoolFile)
	if err != nil {
		return fmt.Errorf("supervisor: tool call %d: reading the reply already there: %w", outSeq, err)
	}
	var old mcp.Reply
	if err := json.Unmarshal(b, &old); err == nil {
		if got, err := json.Marshal(old); err == nil && bytes.Equal(got, want) {
			return nil
		}
	}
	return fmt.Errorf("supervisor: tool call %d of %s already has a different reply", outSeq, filepath.Base(dir))
}
