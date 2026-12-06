package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ravistakumar/jackstay/internal/fsread"
	"github.com/ravistakumar/jackstay/internal/mailbox"
)

// Spool directories and lock in an attempt directory.
const (
	// OutDir holds the tool calls the agent made, one Request per file.
	OutDir = "out"
	// InDir holds the daemon's replies, one Reply per file, named like the
	// request it answers.
	InDir = "in"
	// OutLockFile is flocked while a call is numbered and published, so
	// that two tool servers on one attempt never take the same number.
	OutLockFile = "out.lock"
)

// SpoolVersion is the version of Request and Reply.
const SpoolVersion = 1

// MaxSpoolFile bounds what is read of one spool file, by the tool server
// and by the daemon ingesting the spool. A request's arguments are at most
// about 1 MiB of text, which JSON escaping can make up to six times longer.
const MaxSpoolFile = 8 << 20

// Request is a state-changing tool call, spooled as out/<SpoolName(Seq)>
// for the daemon. Args are the call's arguments as the tool server
// checked them, with defaults filled in, in the form json.Marshal gives.
// The IDs a call returns come from Seq: note-<Seq> for jackstay_note,
// q-<Seq> for jackstay_ask_human.
type Request struct {
	V    int       `json:"v"`
	Seq  int64     `json:"seq"`
	Tool string    `json:"tool"`
	At   time.Time `json:"at"`
	// Deadline, for jackstay_ask_human, is when the tool server stops
	// waiting for the answer and tells the agent it is pending.
	Deadline *time.Time `json:"deadline,omitempty"`
	// CallID is the agent's own ID for the call, when it gives one
	// (Claude Code's _meta["claudecode/toolUseId"]).
	CallID string          `json:"call_id,omitempty"`
	Args   json.RawMessage `json:"args"`
}

// Reply is the daemon's answer to a Request, in in/<SpoolName(Seq)>. The
// tool server waits for one only for jackstay_ask_human, whose Result is
// {"answer": "..."}.
type Reply struct {
	V      int             `json:"v"`
	Seq    int64           `json:"seq"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *ReplyError     `json:"error,omitempty"`
}

// ReplyError says why the daemon refused a request.
type ReplyError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// SpoolName is the file name of request and reply seq: ten digits,
// zero-padded so that names sort in order, and ".json".
func SpoolName(seq int64) string {
	return fmt.Sprintf("%010d.json", seq)
}

// parseSpoolName returns the sequence number of a spool file name.
func parseSpoolName(name string) (int64, bool) {
	digits, ok := strings.CutSuffix(name, ".json")
	if !ok || len(digits) != 10 || strings.Trim(digits, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	return n, err == nil && n > 0
}

// WriteReply publishes r, with V set to SpoolVersion, as the reply in the
// attempt directory att. A reply is written once: a second one for the
// same Seq fails.
func WriteReply(att string, r Reply) error {
	if r.Seq <= 0 {
		return fmt.Errorf("mcp: reply sequence %d is not positive", r.Seq)
	}
	r.V = SpoolVersion
	b, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("mcp: %w", err)
	}
	if err := mailbox.PublishFlat(filepath.Join(att, InDir), SpoolName(r.Seq), b); err != nil {
		return fmt.Errorf("mcp: writing reply %d: %w", r.Seq, err)
	}
	return nil
}

// spoolMu serialises spooling within the process; out.lock does it across
// processes.
var spoolMu sync.Mutex

// spoolLockWait bounds how long a call waits for out.lock.
var spoolLockWait = 5 * time.Second

// spool publishes a request for tool in att's out/ under the next sequence
// number and returns the number. It returns once the file is durable.
func spool(att, tool, callID string, args any, deadline *time.Time) (int64, error) {
	a, err := json.Marshal(args)
	if err != nil {
		return 0, fmt.Errorf("mcp: %w", err)
	}
	spoolMu.Lock()
	defer spoolMu.Unlock()
	lock, err := os.OpenFile(filepath.Join(att, OutLockFile), os.O_RDWR|os.O_CREATE|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return 0, fmt.Errorf("mcp: spooling the call: %w", err)
	}
	defer lock.Close() // releases the flock
	if err := lockOut(lock); err != nil {
		return 0, err
	}
	seqs, err := listSpool(filepath.Join(att, OutDir))
	if err != nil {
		return 0, err
	}
	seq := int64(1)
	if len(seqs) > 0 {
		seq = seqs[len(seqs)-1] + 1
	}
	r := Request{V: SpoolVersion, Seq: seq, Tool: tool, At: time.Now().UTC(), Deadline: deadline, CallID: callID, Args: a}
	b, err := json.Marshal(r)
	if err != nil {
		return 0, fmt.Errorf("mcp: %w", err)
	}
	if err := mailbox.PublishFlat(filepath.Join(att, OutDir), SpoolName(seq), b); err != nil {
		return 0, fmt.Errorf("mcp: spooling the call: %w", err)
	}
	return seq, nil
}

// lockOut takes LOCK_EX on out.lock without blocking, retrying every
// 20 ms for up to spoolLockWait, so that a stuck holder fails the call
// rather than hangs it.
func lockOut(f *os.File) error {
	deadline := time.Now().Add(spoolLockWait)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, syscall.EINTR):
			continue
		case !errors.Is(err, syscall.EWOULDBLOCK):
			return fmt.Errorf("mcp: spooling the call: locking %s: %w", OutLockFile, err)
		case !time.Now().Before(deadline):
			return fmt.Errorf("mcp: spooling the call: %s stayed locked by another process for %v", OutLockFile, spoolLockWait)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// listSpool returns the sequence numbers of the spool files in dir, in
// order. A missing directory is empty.
func listSpool(dir string) ([]int64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("mcp: listing %s: %w", dir, err)
	}
	var seqs []int64
	for _, e := range entries {
		if n, ok := parseSpoolName(e.Name()); ok {
			seqs = append(seqs, n)
		}
	}
	slices.Sort(seqs)
	return seqs, nil
}

// readSpool returns the requests in att's out/, in order.
func readSpool(att string) ([]Request, error) {
	dir := filepath.Join(att, OutDir)
	seqs, err := listSpool(dir)
	if err != nil {
		return nil, err
	}
	reqs := make([]Request, 0, len(seqs))
	for _, seq := range seqs {
		b, err := fsread.Read(filepath.Join(dir, SpoolName(seq)), MaxSpoolFile)
		if err != nil {
			return nil, fmt.Errorf("mcp: reading the spool: %w", err)
		}
		var r Request
		if err := json.Unmarshal(b, &r); err != nil {
			return nil, fmt.Errorf("mcp: reading the spool: %s: %w", SpoolName(seq), err)
		}
		reqs = append(reqs, r)
	}
	return reqs, nil
}

// readReply returns the reply to seq in att's in/, if there is one.
func readReply(att string, seq int64) (Reply, bool, error) {
	b, err := fsread.Read(filepath.Join(att, InDir, SpoolName(seq)), MaxSpoolFile)
	if errors.Is(err, fs.ErrNotExist) {
		return Reply{}, false, nil
	}
	if err != nil {
		return Reply{}, false, fmt.Errorf("mcp: reading reply %d: %w", seq, err)
	}
	var r Reply
	if err := json.Unmarshal(b, &r); err != nil {
		return Reply{}, false, fmt.Errorf("mcp: reading reply %d: %w", seq, err)
	}
	if r.Seq != seq {
		return Reply{}, false, fmt.Errorf("mcp: reply %s is for sequence %d", SpoolName(seq), r.Seq)
	}
	return r, true, nil
}
