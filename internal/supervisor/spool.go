package supervisor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/fsread"
	"github.com/ravistakumar/jackstay/internal/scrub"
	"github.com/ravistakumar/jackstay/mcp"
)

// Bounds on what one spooled request may carry into the journal.
const (
	maxToolName = 128
	maxCallID   = 1024
	// maxReason bounds the reason a bad spool file is reported with.
	maxReason = 512
)

// spoolTail follows an attempt's tool-call spool, out/: next is the
// sequence number of the next file to report (the journaled OutSeq plus
// one). Files are only ever read: out/ is append-only, because the tool
// server numbers each call after the highest name it finds there.
type spoolTail struct {
	dir   string
	next  uint64
	scrub *scrub.Scrubber
}

// drainSpool reports out/<next>, then the files after it, as ObsTool
// observations, for as long as the next one is ready. It stops at a file
// that is missing (a gap waits for it) or, unless final, still being
// published (it has a second link: the writer is between link and unlink).
// final says that no writer is left (the attempt has ended): a file with a
// second link is then complete, its writer having died before the unlink,
// and is taken as published. A file that is not a valid request is reported
// once, with no tool and the reason, and passed. It returns an error only
// when arguments too long to journal cannot be put in the blob store; the
// caller then stops following and the engine follows again.
func (s *Supervisor) drainSpool(ref engine.AttemptRef, sp *spoolTail, sink engine.Sink, final bool) error {
	for {
		o, ok, err := s.readSpoolFile(sp, final)
		if err != nil || !ok {
			return err
		}
		sink.Observe(s.obs(ref, o))
		sp.next++
	}
}

// readSpoolFile reads out/<sp.next>. ok is false when it is not there yet,
// or still being published and not final.
func (s *Supervisor) readSpoolFile(sp *spoolTail, final bool) (engine.Observation, bool, error) {
	name := mcp.SpoolName(int64(sp.next))
	bad := func(format string, args ...any) (engine.Observation, bool, error) {
		reason := name + ": " + fmt.Sprintf(format, args...)
		if len(reason) > maxReason {
			reason = reason[:maxReason]
		}
		return engine.Observation{Kind: engine.ObsTool, OutSeq: sp.next, Reason: reason}, true, nil
	}
	path := filepath.Join(sp.dir, name)
	f, fi, err := fsread.Open(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return engine.Observation{}, false, nil
	case errors.Is(err, fsread.ErrNotRegular):
		// The reason names the file, not where the data directory is.
		return bad("%s", strings.ReplaceAll(err.Error(), path+" ", ""))
	case err != nil:
		// An unreadable file is passed rather than allowed to stall the
		// attempt: the engine journals the reason.
		return bad("cannot be read: %s", strings.ReplaceAll(err.Error(), path, name))
	}
	defer f.Close()
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 && !final {
		return engine.Observation{}, false, nil
	}
	if fi.Size() > mcp.MaxSpoolFile {
		return bad("%d bytes, over the limit of %d", fi.Size(), mcp.MaxSpoolFile)
	}
	// The size can have grown since fstat: read one byte more than allowed.
	b, err := io.ReadAll(io.LimitReader(f, mcp.MaxSpoolFile+1))
	switch {
	case err != nil:
		return bad("cannot be read: %v", err)
	case len(b) > mcp.MaxSpoolFile:
		return bad("over the limit of %d bytes", mcp.MaxSpoolFile)
	}
	var r mcp.Request
	if err := json.Unmarshal(b, &r); err != nil {
		return bad("not a tool request: %v", err)
	}
	switch {
	case r.V != mcp.SpoolVersion:
		return bad("version %d, want %d", r.V, mcp.SpoolVersion)
	case r.Seq != int64(sp.next):
		return bad("its seq is %d, not its name's", r.Seq)
	case r.Tool == "" || len(r.Tool) > maxToolName:
		return bad("the tool name is empty or over %d bytes", maxToolName)
	case len(r.CallID) > maxCallID:
		return bad("the call ID is over %d bytes", maxCallID)
	case len(bytes.TrimSpace(r.Args)) == 0 || bytes.TrimSpace(r.Args)[0] != '{':
		return bad("the arguments are not a JSON object")
	}
	// json.Marshal of a RawMessage compacts it and escapes <, >, &, U+2028
	// and U+2029: its fixed point, so the journaled record decodes and
	// marshals back to the same bytes.
	args, err := json.Marshal(r.Args)
	if err != nil {
		return bad("the arguments: %v", err)
	}
	// The values are replaced before anything is taken out of the
	// arguments: an artifact's content, a note, a summary, a question.
	args, _ = sp.scrub.JSON(args)
	o := engine.Observation{Kind: engine.ObsTool, OutSeq: sp.next, Tool: r.Tool, CallID: r.CallID, At: r.At}
	if r.Tool == mcp.ToolArtifactWrite {
		// The content goes to the blob store and the journal names it.
		if args, o.ContentBlob, err = s.artifactContent(args); err != nil {
			return o, false, err
		}
	}
	if len(args) <= engine.MaxInlineArgs {
		o.Args = args
		return o, true, nil
	}
	ref, err := s.opt.Blobs.PutBytes(args, "application/json")
	if err != nil {
		return o, false, fmt.Errorf("supervisor: storing the arguments of %s: %w", name, err)
	}
	o.ArgsBlob = &ref
	return o, true, nil
}
