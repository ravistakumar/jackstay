package mailbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackstay-run/jackstay/internal/failpoint"
	"github.com/jackstay-run/jackstay/internal/id"
)

// Failpoints the daemon hits while it handles a command from the inbox. They
// are declared here, with the mailbox they belong to, and hit by the daemon.
var (
	// InboxAfterAppend: the command's outcome is journaled and fsynced, the
	// reply is not written. After a crash here the command is delivered
	// again, its cause is found to be seen, and the reply is rewritten from
	// the recorded outcome.
	InboxAfterAppend = failpoint.Declare("inbox.after_append")
	// InboxAfterReply: the reply is written, the command file is not yet
	// unlinked. After a crash here the command is delivered again and
	// answered again from the journal.
	InboxAfterReply = failpoint.Declare("inbox.after_reply")
)

// Message is a file read from a queue.
type Message struct {
	Name string // the file's name in the queue
	Path string // where it was read from
	Data []byte
	// UID is the owner of the file as the kernel reports it on the opened
	// file. Whoever could create a file in the queue as that user is who sent
	// it; nothing inside Data says anything about its sender.
	UID uint32
}

// Queue is a mailbox of the tmp/new kind: Dir holds tmp/ (where writers stage
// messages) and new/ (where published messages wait), and bad/ for messages
// that were set aside. Publish writes to one; the process that owns it reads,
// removes and quarantines. The zero Queue has no directory and every method
// refuses it.
type Queue struct{ Dir string }

// Inbox is the daemon's command queue under home: home/inbox.
func Inbox(home string) Queue { return Queue{Dir: filepath.Join(home, "inbox")} }

// RepliesDir is the flat directory the daemon writes its replies to:
// home/replies.
func RepliesDir(home string) string { return filepath.Join(home, "replies") }

// sub returns the path of one of the queue's directories.
func (q Queue) sub(name string) (string, error) {
	if q.Dir == "" {
		return "", errors.New("mailbox: queue has no directory")
	}
	return filepath.Join(q.Dir, name), nil
}

// List returns the names of the messages in new/, sorted. It skips names
// that start with a dot and staged names (those containing ".tmp-"), and
// lists everything else whatever it is, so that a reader can quarantine what
// Read refuses. A queue that has never been written to is empty.
func (q Queue) List() ([]string, error) {
	dir, err := q.sub("new")
	if err != nil {
		return nil, err
	}
	des, err := os.ReadDir(dir) // sorted by name
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("mailbox: %w", err)
	}
	var names []string
	for _, de := range des {
		if n := de.Name(); !strings.HasPrefix(n, ".") && !strings.Contains(n, tmpMark) {
			names = append(names, n)
		}
	}
	return names, nil
}

// Read returns the message called name in new/.
//
// The file is opened O_NOFOLLOW (and O_NONBLOCK, so that a FIFO planted in the
// queue cannot hang the reader) and everything is decided from fstat on the
// open file, so nothing can change between the check and the read: it must be
// a regular file (else ErrNotRegular), no more than MaxMessageSize bytes (else
// ErrTooLarge), and have no second link. A file with two links is mid-publish:
// Read returns ErrNotReady and the caller tries again at its next poll,
// without rejecting or removing it.
func (q Queue) Read(name string) (Message, error) {
	if err := checkElem(name); err != nil {
		return Message{}, err
	}
	dir, err := q.sub("new")
	if err != nil {
		return Message{}, err
	}
	return readFile(filepath.Join(dir, name))
}

// readFile is Read for a file anywhere: path's last element is the message's
// name.
func readFile(path string) (Message, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EMLINK) {
			return Message{}, fmt.Errorf("mailbox: %s is a symbolic link: %w", path, ErrNotRegular)
		}
		return Message{}, fmt.Errorf("mailbox: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return Message{}, fmt.Errorf("mailbox: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return Message{}, fmt.Errorf("mailbox: %s is %s: %w", path, kind(fi.Mode()), ErrNotRegular)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return Message{}, fmt.Errorf("mailbox: no owner information for %s", path)
	}
	if st.Nlink > 1 {
		return Message{}, fmt.Errorf("mailbox: %s: %w", path, ErrNotReady)
	}
	if fi.Size() > MaxMessageSize {
		return Message{}, fmt.Errorf("mailbox: %s is %d bytes: %w", path, fi.Size(), ErrTooLarge)
	}
	// The size can have grown since fstat: read one byte more than allowed.
	data, err := io.ReadAll(io.LimitReader(f, MaxMessageSize+1))
	if err != nil {
		return Message{}, fmt.Errorf("mailbox: reading %s: %w", path, err)
	}
	if len(data) > MaxMessageSize {
		return Message{}, fmt.Errorf("mailbox: %s is over %d bytes: %w", path, MaxMessageSize, ErrTooLarge)
	}
	return Message{Name: filepath.Base(path), Path: path, Data: data, UID: st.Uid}, nil
}

// kind says in words what sort of file mode m describes, for error messages.
func kind(m fs.FileMode) string {
	switch {
	case m.IsDir():
		return "a directory"
	case m&fs.ModeNamedPipe != 0:
		return "a FIFO"
	case m&fs.ModeSocket != 0:
		return "a socket"
	case m&fs.ModeDevice != 0:
		return "a device"
	case m&fs.ModeSymlink != 0:
		return "a symbolic link"
	}
	return "not a regular file"
}

// Remove unlinks the message called name from new/ and fsyncs new/. A message
// that is not there is not an error.
func (q Queue) Remove(name string) error {
	if err := checkElem(name); err != nil {
		return err
	}
	dir, err := q.sub("new")
	if err != nil {
		return err
	}
	if err := removeIfThere(filepath.Join(dir, name)); err != nil {
		return err
	}
	// Sync even if there was nothing to remove: an earlier Remove that
	// crashed after its unlink may not have reached the disk yet.
	if err := syncDir(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Quarantine moves the message called name out of new/ into bad/ and writes
// bad/<name>.reason beside it saying why, so that a message that cannot be
// processed is set aside where a person can look at it, never deleted. If bad/
// already holds that name the new arrival gets a numeric suffix; nothing in
// bad/ is overwritten. It works on whatever is in new/ under that name,
// including a symbolic link (the link itself is moved), a directory or a file
// over the size cap.
func (q Queue) Quarantine(name, reason string) error {
	if err := checkElem(name); err != nil {
		return err
	}
	newDir, err := q.sub("new")
	if err != nil {
		return err
	}
	src := filepath.Join(newDir, name)
	if _, err := os.Lstat(src); err != nil {
		return fmt.Errorf("mailbox: quarantining %s: %w", name, err)
	}
	badDir, _ := q.sub("bad")
	if err := os.MkdirAll(badDir, dirMode); err != nil {
		return fmt.Errorf("mailbox: %w", err)
	}
	dst, err := freeName(badDir, name)
	if err != nil {
		return err
	}
	// The reason goes first: a crash before the move leaves a reason with no
	// message, and the message still in new/ to be quarantined again, which
	// is better than a quarantined message nobody can explain.
	text := reason + "\nquarantined at " + time.Now().UTC().Format(time.RFC3339) + "\n"
	if err := writeFileSync(dst+".reason", []byte(text)); err != nil {
		return err
	}
	if err := os.Rename(src, dst); err != nil {
		return fmt.Errorf("mailbox: quarantining %s: %w", name, err)
	}
	return errors.Join(syncDir(badDir), syncDir(newDir))
}

// freeName returns a path in dir for name that exists, with or without its
// ".reason", nowhere in dir: name itself if possible, else name.1, name.2, …
func freeName(dir, name string) (string, error) {
	for i := 0; i < 1000; i++ {
		p := filepath.Join(dir, name)
		if i > 0 {
			p += "." + strconv.Itoa(i)
		}
		_, err1 := os.Lstat(p)
		_, err2 := os.Lstat(p + ".reason")
		if errors.Is(err1, fs.ErrNotExist) && errors.Is(err2, fs.ErrNotExist) {
			return p, nil
		}
	}
	return "", fmt.Errorf("mailbox: no free name for %s in %s", name, dir)
}

// writeFileSync writes data to path, replacing what is there, and fsyncs it.
func writeFileSync(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("mailbox: %w", err)
	}
	_, err = f.Write(data)
	if err == nil {
		err = syncFn(f)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("mailbox: writing %s: %w", path, err)
	}
	return nil
}

// Sweep finishes or discards the publishes in tmp/ that are older than
// olderThan (all of them if it is not positive). The daemon runs it with a
// minute, which must be longer than any live Publish takes: it is the only
// thing that tells a writer that died from one that is slow.
//
// For each staged file that is complete: if new/ already has a message of
// that name (the writer died between link and unlink) the staged name is
// removed; otherwise it is linked into new/, which completes the publish, and
// then removed. A staged file that is not complete, because its writer died
// before its fsync, was never acknowledged and is discarded. Files in tmp/
// that Publish did not make are left alone.
func (q Queue) Sweep(olderThan time.Duration) error {
	tmp, err := q.sub("tmp")
	if err != nil {
		return err
	}
	return sweep(tmp, filepath.Join(q.Dir, "new"), olderThan)
}

// SweepFlat is Sweep for a directory written with PublishFlat: it resolves
// the staged files in dir/.tmp.
func SweepFlat(dir string, olderThan time.Duration) error {
	return sweep(filepath.Join(dir, ".tmp"), dir, olderThan)
}

// ---- commands and replies

// Version is the "v" every command and reply carries.
const Version = 1

// Command is a request from the CLI to the daemon, the contents of one file
// in the inbox: inbox/new/<id>.json. Every field is untrusted: the sender is
// the file's owner (Message.UID), whatever Via says.
type Command struct {
	V        int             `json:"v"`
	ID       string          `json:"id"`   // cmd_<ulid>, also the file's name without .json
	Type     string          `json:"type"` // run.create, gate.decide, run.cancel, run.retry, daemon.stop
	At       time.Time       `json:"at"`
	NotAfter time.Time       `json:"not_after"` // a command that is read after this is stale
	Via      string          `json:"via"`
	Run      string          `json:"run,omitempty"`
	Args     json.RawMessage `json:"args"`
}

// Reply is the daemon's answer to a command: replies/<id>.json. It is a
// convenience for the CLI that is waiting; the journal holds the outcome.
type Reply struct {
	V      int             `json:"v"`
	ID     string          `json:"id"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *ReplyError     `json:"error,omitempty"`
}

// ReplyError says why a command failed.
type ReplyError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// NewCommand makes a command of the given type for run (which may be empty),
// sent via the CLI, with a new ID, At set to now in UTC and NotAfter ttl
// later. args is marshaled to JSON; nil makes {}. A ttl that is not positive
// makes a command that is already stale, which is how a test gets one.
func NewCommand(typ, run string, args any, ttl time.Duration) (Command, error) {
	if typ == "" {
		return Command{}, errors.New("mailbox: command has no type")
	}
	raw, err := encodeArgs(args)
	if err != nil {
		return Command{}, err
	}
	at := time.Now().UTC()
	return Command{
		V: Version, ID: id.New("cmd"), Type: typ,
		At: at, NotAfter: at.Add(ttl), Via: "cli", Run: run, Args: raw,
	}, nil
}

// encodeArgs marshals a command's args; nothing, or something that marshals
// to null, becomes an empty object.
func encodeArgs(args any) (json.RawMessage, error) {
	if args == nil {
		return json.RawMessage(`{}`), nil
	}
	b, err := json.Marshal(args)
	if err != nil {
		return nil, fmt.Errorf("mailbox: encoding command args: %w", err)
	}
	if string(b) == "null" {
		return json.RawMessage(`{}`), nil
	}
	return b, nil
}

// Send publishes c into the inbox under home as <c.ID>.json. A zero V is
// sent as 1 and empty args as {}. It returns ErrExists if a command with that
// ID is already waiting, and ErrTooLarge if the command is over the size
// the daemon reads.
func Send(home string, c Command) error {
	if c.ID == "" {
		return errors.New("mailbox: command has no ID")
	}
	if c.V == 0 {
		c.V = Version
	}
	if len(c.Args) == 0 || string(c.Args) == "null" {
		c.Args = json.RawMessage(`{}`)
	}
	data, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("mailbox: encoding command %s: %w", c.ID, err)
	}
	if len(data) > MaxMessageSize {
		return fmt.Errorf("mailbox: command %s is %d bytes: %w", c.ID, len(data), ErrTooLarge)
	}
	return Publish(Inbox(home).Dir, c.ID+".json", data)
}

// WriteReply publishes r into home/replies as <r.ID>.json. If a reply to that
// command is already there it is replaced in one step: the daemon answers a
// redelivered command again, and a reader sees the old reply or the new one,
// never part of either. A zero V is written as 1.
func WriteReply(home string, r Reply) error {
	if r.ID == "" {
		return errors.New("mailbox: reply has no ID")
	}
	if r.V == 0 {
		r.V = Version
	}
	data, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("mailbox: encoding reply %s: %w", r.ID, err)
	}
	if len(data) > MaxMessageSize {
		return fmt.Errorf("mailbox: reply %s is %d bytes: %w", r.ID, len(data), ErrTooLarge)
	}
	dir, name := RepliesDir(home), r.ID+".json"
	err = PublishFlat(dir, name, data)
	if errors.Is(err, ErrExists) {
		err = replaceFlat(dir, name, data)
	}
	return err
}

// defaultPoll is how often WaitReply looks if it is not told.
const defaultPoll = 50 * time.Millisecond

// WaitReply waits for the reply to the command cmdID to appear in home/replies and
// returns it. It looks every poll (50 ms if poll is not positive), and returns
// ctx's error if ctx ends first; a reply that is already there is returned
// even if ctx is done. A reply that is still being published is waited for.
// A reply that cannot be a reply to cmdID (it is not valid JSON, or names another
// command) or is not a regular file is an error, not something to wait out.
//
// WaitReply does not remove the reply, and does not check who wrote it: the
// reply is a hint, and the journal is the record.
func WaitReply(ctx context.Context, home, cmdID string, poll time.Duration) (Reply, error) {
	name := cmdID + ".json"
	if err := checkName(name); err != nil {
		return Reply{}, err
	}
	if poll <= 0 {
		poll = defaultPoll
	}
	path := filepath.Join(RepliesDir(home), name)
	timer := time.NewTimer(poll)
	defer timer.Stop()
	for {
		m, err := readFile(path)
		switch {
		case err == nil:
			var r Reply
			if err := json.Unmarshal(m.Data, &r); err != nil {
				return Reply{}, fmt.Errorf("mailbox: reply %s is not valid JSON: %w", cmdID, err)
			}
			if r.ID != cmdID {
				return Reply{}, fmt.Errorf("mailbox: %s holds a reply to %q, not %q", path, r.ID, cmdID)
			}
			return r, nil
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, ErrNotReady):
			// Not there yet; look again.
		default:
			return Reply{}, err
		}
		select {
		case <-ctx.Done():
			return Reply{}, fmt.Errorf("mailbox: waiting for the reply to %s: %w", cmdID, ctx.Err())
		case <-timer.C:
			timer.Reset(poll)
		}
	}
}
