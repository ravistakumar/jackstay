package journal

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"time"
)

// maxFrame is the longest frame Scan will read, line feed included: the hash,
// a space, a record of MaxRecord bytes and the line feed.
const maxFrame = hashLen + 1 + MaxRecord + 1

// Report is what Scan learned about a journal. Whatever the outcome, it
// describes the longest prefix of the journal that is sound: the records that
// verified, in order, from the first byte.
type Report struct {
	// Records is the number of good records.
	Records uint64

	// Head is the end of the good prefix: the last good record's position, or,
	// if there is none, Seq 0 with Hash set to the root passed to Scan, which
	// is what a record appended to an empty journal must follow.
	Head Head

	// GoodBytes is the byte length of the good prefix, line feeds included.
	// A journal that is sound and has no torn tail is exactly this long.
	GoodBytes int64

	// BadSeq, BadOffset and Reason describe the first bad line when Scan
	// returned a *CorruptError, and are zero otherwise. They repeat the
	// error's Seq, Offset and Reason so that a Report can be shown on its own.
	BadSeq    uint64
	BadOffset int64
	Reason    string

	// Pending is the unfinished line after the good prefix, if any: a final
	// chunk with no line feed, which is what a write interrupted by a crash
	// leaves. It is empty when Scan returned an error.
	Pending []byte
}

// Scan reads a journal from r and checks every link of its chain, calling fn
// once for each good record, in order. root is the hash the first record's
// prev must equal: the ledger's genesis for a run, ZeroHash for the ledger.
//
// A record is good if its frame decodes (see Decode) and it follows the one
// before: seq is exactly one more (the first is 1), prev is the previous
// record's hash, epoch and ts do not decrease, and run is the same as in the
// first record. Scan stops at the first record that is not good.
//
// A final chunk with no line feed is not an error. It is returned in
// Report.Pending, since it is what a torn or still-in-progress write looks
// like, and whether to repair it is the caller's decision. Anything else wrong
// is a *CorruptError (matching ErrCorrupt) whose Seq is the sequence number
// expected at the bad line and whose Offset is where that line starts. This
// includes a line that has its line feed but is garbage, a bad line followed
// by more data, and a line longer than any record can be.
//
// If fn returns an error, Scan stops and returns it wrapped. The record fn
// failed on verified, so it counts as good in the Report. fn may be nil. A
// failure of r itself is returned wrapped too, and is not corruption.
func Scan(r io.Reader, root string, fn func(Record) error) (Report, error) {
	rep := Report{Head: Head{Hash: root}}

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), maxFrame)
	sc.Split(splitFrames)

	var run string
	for sc.Scan() {
		frame := sc.Bytes()
		if frame[len(frame)-1] != '\n' {
			// The scanner only hands back a chunk without a line feed at the
			// end of the input. Copy it: frame lives in the scanner's buffer,
			// which can be a megabyte, and a torn tail is a few bytes.
			rep.Pending = bytes.Clone(frame)
			break
		}

		rec, reason := decode(frame[:len(frame)-1])
		if reason == "" {
			if rep.Records == 0 {
				run = rec.Run
			}
			reason = checkLink(rec, rep.Head, run)
		}
		if reason != "" {
			return rep.corrupt(reason)
		}

		rep.Records++
		rep.Head = rec.Head()
		rep.GoodBytes += int64(len(frame))
		if fn != nil {
			if err := fn(rec); err != nil {
				return rep, fmt.Errorf("journal: record seq %d: %w", rec.Seq, err)
			}
		}
	}

	if err := sc.Err(); err != nil {
		// With a read error the scanner first hands over what it had as a
		// final chunk; that is not a torn tail, just where the reading stopped.
		rep.Pending = nil
		if errors.Is(err, bufio.ErrTooLong) {
			return rep.corrupt(fmt.Sprintf("line is longer than the %d bytes a record can take", maxFrame))
		}
		return rep, fmt.Errorf("journal: reading: %w", err)
	}
	return rep, nil
}

// corrupt returns rep marked as stopped at the line after its good prefix,
// together with the matching error.
func (rep Report) corrupt(reason string) (Report, error) {
	rep.BadSeq = rep.Head.Seq + 1
	rep.BadOffset = rep.GoodBytes
	rep.Reason = reason
	return rep, &CorruptError{Seq: rep.BadSeq, Offset: rep.BadOffset, Reason: reason}
}

// checkLink reports why rec cannot follow head in a journal whose first
// record named run, or returns "" if it can.
func checkLink(rec Record, head Head, run string) string {
	switch {
	case rec.Run != run:
		return fmt.Sprintf("run is %q but the journal began with run %q", rec.Run, run)
	case rec.Seq != head.Seq+1:
		return fmt.Sprintf("seq is %d, want %d", rec.Seq, head.Seq+1)
	case rec.Prev != head.Hash:
		return fmt.Sprintf("prev is %q, want the previous hash %q", rec.Prev, head.Hash)
	case rec.Epoch < head.Epoch:
		return fmt.Sprintf("epoch %d is lower than the previous record's %d", rec.Epoch, head.Epoch)
	case rec.TS.Before(head.TS):
		return fmt.Sprintf("ts %s is earlier than the previous record's %s",
			rec.TS.Format(time.RFC3339Nano), head.TS.Format(time.RFC3339Nano))
	}
	return ""
}

// splitFrames splits input into lines, keeping each line feed so that the
// caller can tell a finished line from the unfinished one at the end.
func splitFrames(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, data[:i+1], nil
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}
