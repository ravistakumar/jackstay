package journal

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const (
	// Version is the record format version this build writes, and the
	// newest it reads.
	Version = 1

	// MaxRecord is the largest record, in bytes of JSON, that Build will
	// produce and Decode will accept. A frame adds 66 bytes: the hash, a
	// space and the line feed.
	MaxRecord = 1 << 20

	// ZeroHash is 64 zeros: the prev of the first record of the ledger, the
	// journal that has nothing before it.
	ZeroHash = "0000000000000000000000000000000000000000000000000000000000000000"

	// hashLen is the length of a hex-encoded SHA-256.
	hashLen = 64
)

// Errors a journal reports. Compare them with errors.Is.
var (
	// ErrCorrupt means the journal is damaged: a record fails its hash,
	// breaks the chain, or is not a record at all. Errors that match it are
	// *CorruptError and name the first bad record.
	ErrCorrupt = errors.New("journal: corrupt")

	// ErrTooLarge means a record would exceed MaxRecord bytes of JSON.
	ErrTooLarge = errors.New("journal: record too large")

	// ErrConflict means an append was made against a journal that is no
	// longer in the state the caller saw: someone else appended first, so
	// nothing was written and the caller must re-derive what it was doing.
	ErrConflict = errors.New("journal: conflict")

	// ErrSealed means the journal has been sealed: its run is over and it
	// accepts no more records.
	ErrSealed = errors.New("journal: sealed")

	// ErrFailed means an earlier write to this journal failed. The journal
	// fails closed: it refuses further writes until reopened, because what
	// reached the disk is not known.
	ErrFailed = errors.New("journal: failed")

	// ErrLocked means another process holds the journal's write lock.
	ErrLocked = errors.New("journal: locked")

	// ErrRollback means the journal is shorter than a head the ledger
	// anchored: a tail that was once there has been cut off.
	ErrRollback = errors.New("journal: rolled back")
)

// CorruptError reports the first record of a journal that cannot be trusted.
// It matches ErrCorrupt under errors.Is.
type CorruptError struct {
	// Seq is the sequence number expected at the bad line: the number the
	// record there should have had. It is 0 when the error comes from Decode,
	// which sees one line and not its position.
	Seq uint64

	// Offset is the byte offset in the journal at which the bad line starts.
	// It is 0 when the error comes from Decode.
	Offset int64

	// Reason says what is wrong with the line.
	Reason string
}

// Error says where the journal went bad and why.
func (e *CorruptError) Error() string {
	if e.Seq == 0 {
		return "journal: corrupt record: " + e.Reason
	}
	return fmt.Sprintf("journal: corrupt at seq %d (offset %d): %s", e.Seq, e.Offset, e.Reason)
}

// Unwrap makes a *CorruptError match ErrCorrupt.
func (e *CorruptError) Unwrap() error { return ErrCorrupt }

// Actor says who or what caused a record.
type Actor struct {
	Kind      string `json:"kind"` // human | agent | system
	Principal string `json:"principal,omitempty"`
	Auth      string `json:"auth,omitempty"`
	// Via says how a person's command arrived ("cli"). It is what the
	// command claimed, recorded for the audit; empty is left out, so a
	// record made without it has the bytes it always had.
	Via string `json:"via,omitempty"`
}

// Record is one entry of the journal. The JSON field names and their order
// are the journal format.
type Record struct {
	V       int             `json:"v"`
	Run     string          `json:"run,omitempty"` // empty in the ledger
	Seq     uint64          `json:"seq"`           // 1-based, gapless
	Prev    string          `json:"prev"`          // hash of the record before; the root for seq 1
	ID      string          `json:"id"`            // evt_<ulid>
	TS      time.Time       `json:"ts"`            // UTC, microseconds, never earlier than the record before
	Epoch   uint64          `json:"epoch"`         // daemon epoch, the fencing token; never decreases
	Type    string          `json:"type"`
	Actor   Actor           `json:"actor"`
	Cause   string          `json:"cause,omitempty"` // the input behind it: "cmd:<ulid>" or "out:<attempt>/<seq>"
	Stage   string          `json:"stage,omitempty"`
	Visit   int             `json:"visit,omitempty"`
	Attempt int             `json:"attempt,omitempty"`
	Effect  string          `json:"effect,omitempty"`
	Data    json.RawMessage `json:"data"`

	// Hash is the lowercase hex SHA-256 of Raw: the record's identity in the
	// chain. The next record's Prev equals it.
	Hash string `json:"-"`

	// Raw is the exact JSON that was hashed and stored. State is built by
	// decoding Raw, never by marshalling the struct again.
	Raw []byte `json:"-"`
}

// Draft is what a caller hands to Append: everything a writer does not fill in.
type Draft struct {
	TS                   time.Time // zero means now; always raised to at least the previous record's TS
	Type                 string
	Actor                Actor
	Cause, Stage, Effect string
	Visit, Attempt       int
	Data                 any // marshalled once; nil, or anything that marshals to null, becomes {}
}

// Head is the end of a chain: what the next record must follow. The head of an
// empty journal has Seq 0 and Hash set to the journal's root.
type Head struct {
	Seq   uint64
	Hash  string
	TS    time.Time
	Epoch uint64
}

// Head returns the position of r in its chain, for building or checking the
// record after it.
func (r Record) Head() Head {
	return Head{Seq: r.Seq, Hash: r.Hash, TS: r.TS, Epoch: r.Epoch}
}

// Build makes the record that follows chain: it fills in the version, run,
// sequence number, prev, ID (from newID), timestamp and epoch, marshals the
// result once into Raw, and sets Hash to the SHA-256 of Raw.
//
// The timestamp is d.TS, or now if that is zero, in UTC and truncated to
// microseconds, and raised to chain.TS if it would otherwise be earlier, so
// that a clock that steps backwards cannot make time run backwards in the
// journal.
//
// Build fails with ErrTooLarge if Raw would exceed MaxRecord bytes. It does
// not check that epoch is at least chain.Epoch: Scan does, and fencing is the
// writer's business.
func Build(chain Head, run string, epoch uint64, d Draft, newID func() string) (Record, error) {
	if newID == nil {
		return Record{}, errors.New("journal: Build needs an ID source")
	}
	data := json.RawMessage(`{}`)
	if d.Data != nil {
		b, err := json.Marshal(d.Data)
		if err != nil {
			return Record{}, fmt.Errorf("journal: marshalling data: %w", err)
		}
		// A nil map, slice, pointer or json.RawMessage inside the interface is
		// not d.Data == nil but marshals to null all the same. Data is always
		// an object, so null is stored as {} like the untyped nil.
		if !bytes.Equal(b, []byte("null")) {
			data = b
		}
	}

	ts := d.TS
	if ts.IsZero() {
		ts = time.Now()
	}
	ts = ts.UTC().Truncate(time.Microsecond)
	if ts.Before(chain.TS) {
		ts = chain.TS.UTC()
	}

	rec := Record{
		V:       Version,
		Run:     run,
		Seq:     chain.Seq + 1,
		Prev:    chain.Hash,
		ID:      newID(),
		TS:      ts,
		Epoch:   epoch,
		Type:    d.Type,
		Actor:   d.Actor,
		Cause:   d.Cause,
		Stage:   d.Stage,
		Visit:   d.Visit,
		Attempt: d.Attempt,
		Effect:  d.Effect,
		Data:    data,
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return Record{}, fmt.Errorf("journal: marshalling record: %w", err)
	}
	if err := checkWritable(raw); err != nil {
		return Record{}, err
	}
	rec.Raw = raw
	rec.Hash = hashHex(raw)
	return rec, nil
}

// checkWritable reports why raw cannot be stored as one frame, if it cannot.
func checkWritable(raw []byte) error {
	if len(raw) > MaxRecord {
		return fmt.Errorf("%w: %d bytes, limit %d", ErrTooLarge, len(raw), MaxRecord)
	}
	if bytes.IndexByte(raw, '\n') >= 0 {
		return errors.New("journal: record contains a line feed")
	}
	return nil
}

func hashHex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// Frame renders r as it is stored: its hash, a space, its JSON and a line
// feed. It trusts r.Hash and r.Raw, so r should come from Build or Decode.
func Frame(r Record) []byte {
	frame := make([]byte, 0, hashLen+1+len(r.Raw)+1)
	frame = append(frame, r.Hash...)
	frame = append(frame, ' ')
	frame = append(frame, r.Raw...)
	return append(frame, '\n')
}

// Decode parses one frame, given without its trailing line feed, and checks
// that it is whole: the hash is 64 lowercase hex digits followed by one space,
// the SHA-256 of the JSON that follows equals that hash, and the JSON is a
// record of a version this package reads. The returned Record keeps its own
// copy of the JSON in Raw and the hash in Hash.
//
// Fields this version does not know are accepted, so that older readers can
// read newer journals of the same version; a "v" above Version is an error.
// Decode checks one line on its own: sequence, prev and ordering are checked
// by Scan. Every error it returns is a *CorruptError, with Seq and Offset zero.
func Decode(line []byte) (Record, error) {
	rec, reason := decode(line)
	if reason != "" {
		return Record{}, &CorruptError{Reason: reason}
	}
	return rec, nil
}

// decode is Decode with the error reduced to its reason, which is empty when
// the line is good; Scan wraps the reason with a position.
func decode(line []byte) (Record, string) {
	if bytes.IndexByte(line, '\n') >= 0 {
		return Record{}, "line contains a line feed"
	}
	if len(line) < hashLen+2 {
		return Record{}, fmt.Sprintf("frame is too short (%d bytes)", len(line))
	}
	if line[hashLen] != ' ' {
		return Record{}, "no space after the hash"
	}
	for _, c := range line[:hashLen] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return Record{}, "hash is not 64 lowercase hex digits"
		}
	}
	body := line[hashLen+1:]
	if len(body) > MaxRecord {
		return Record{}, fmt.Sprintf("record is %d bytes, over the limit of %d", len(body), MaxRecord)
	}
	if got := hashHex(body); got != string(line[:hashLen]) {
		return Record{}, fmt.Sprintf("hash mismatch: frame says %s, record hashes to %s", line[:hashLen], got)
	}
	var rec Record
	if err := json.Unmarshal(body, &rec); err != nil {
		return Record{}, fmt.Sprintf("invalid JSON: %v", err)
	}
	switch {
	case rec.V < 1:
		return Record{}, fmt.Sprintf("missing or invalid version %d", rec.V)
	case rec.V > Version:
		return Record{}, fmt.Sprintf("version %d is newer than the %d this build reads", rec.V, Version)
	}
	rec.Hash = string(line[:hashLen])
	rec.Raw = bytes.Clone(body)
	return rec, ""
}
