package journal

import (
	"fmt"
	"io"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/ravistakumar/jackstay/internal/failpoint"
	"github.com/ravistakumar/jackstay/internal/id"
)

// Options says how Open treats a journal file and what its File writes.
type Options struct {
	// Run is the run ID stamped on every record: "" for the ledger. A file
	// that already has records must have been written under the same Run, or
	// Open fails with ErrConflict rather than let Append write a record that
	// Scan would reject.
	Run string

	// Root is the hash the first record's prev must equal: ZeroHash for the
	// ledger, the hash of the ledger's run.created record for a run. There is
	// no default: Open fails if it is not 64 lowercase hex digits, so that a
	// forgotten Root cannot start a chain that hangs from nothing.
	Root string

	// Epoch is stamped on every record this File appends. It must not be lower
	// than the epoch of the last record already in the file, or Open fails with
	// ErrConflict: that is the fence that keeps a daemon from an older epoch
	// from writing after a newer one. A sealed file takes no appends, so it is
	// opened under any Epoch.
	Epoch uint64

	// NoSync skips every fsync, including those of repair and of creating the
	// file. It is for ordinary tests, where a full flush costs milliseconds per
	// append; crash and soak tests keep it off.
	NoSync bool

	// NewID makes the ID of each record. It defaults to a new "evt" ID from
	// package id. It is called with the File locked, one record at a time.
	NewID func() string

	// Now is the time stamped on a draft that has none. It defaults to
	// time.Now. Build still raises it to the previous record's time.
	Now func() time.Time

	// Create makes the file, with mode 0600, if it does not exist. The
	// directory must exist. Without Create a missing file is an error.
	Create bool

	// anchorSeq and anchorHash, when anchorSeq is not 0, are a head the
	// ledger anchored: the file must hold that seq with that hash, or Open
	// fails with ErrRollback before it modifies anything. OpenDir sets them.
	anchorSeq  uint64
	anchorHash string
}

// Failpoints a crash test can stop Append at (see package failpoint), in the
// order Append hits them.
var (
	// fpBeforeWrite: the batch is built, nothing is written.
	fpBeforeWrite = failpoint.Declare("journal.append.before_write")
	// fpTorn: where the write happens. Torn writes the first half of the
	// batch's bytes and kills the process; ENOSPC fails the write as a full
	// disk would.
	fpTorn = failpoint.Declare("journal.append.torn")
	// fpBeforeSync: the batch is written, not yet fsynced.
	fpBeforeSync = failpoint.Declare("journal.append.before_sync")
	// fpAfterSync: the batch is durable, Head has not moved.
	fpAfterSync = failpoint.Declare("journal.append.after_sync")
)

// Test hooks. They are nil outside tests, which use them to stop the process
// at a precise point of Append (a panic or exit in the hook is a crash there),
// and to make the write fail or stop short.
var (
	// testHookBeforeWrite runs after the batch is built and before it is
	// written. testHookAfterWrite runs after a complete write, before the
	// fsync. testHookAfterSync runs where the fsync ends, whether or not
	// Options.NoSync skipped it, before the head moves.
	testHookBeforeWrite, testHookAfterWrite, testHookAfterSync func()

	// writeFn is what Append writes with.
	writeFn = func(f *os.File, b []byte) (int, error) { return f.Write(b) }
)

// File is a journal open for appending: one file of frames, whose head it
// tracks. It is the only writer the journal may have; keeping a second
// process out (the write lock) is the caller's job.
//
// A File is safe for concurrent use: a mutex serialises Append, Seal and the
// rest. Concurrent appenders still need to agree on the head, because every
// Append says which seq it expects to follow and gets ErrConflict if another
// got in first.
type File struct {
	path   string
	run    string
	epoch  uint64
	noSync bool
	newID  func() string
	now    func() time.Time

	mu     sync.Mutex
	f      *os.File
	head   Head
	size   int64 // the file's length as this File's writes left it
	sealed bool
	closed bool
	failed error // once set, every Append and Seal returns it
}

// Open opens the journal at path for appending and applies the open rule: it
// scans every record, and if the file ends in an unfinished line (a write that
// a crash interrupted) it copies those bytes aside, cuts them off and returns
// a non-nil *Repair saying what it did. The caller logs the repair.
//
// Any other damage makes Open fail with an error that matches ErrCorrupt and
// unwraps to a *CorruptError naming the first bad record, and nothing is
// modified. Open also fails, modifying nothing, if the file was written under
// another Run or a higher Epoch than opt gives (ErrConflict).
//
// A file whose mode has no write bit is sealed: Open returns it read-only,
// with its Head, Sealed reports true and Append returns ErrSealed. A sealed
// file is never repaired.
//
// Open is for the one process that writes the journal. Readers use ReadFile.
func Open(path string, opt Options) (*File, *Repair, error) {
	o, err := openJournal(path, opt)
	if err != nil {
		return nil, nil, err
	}
	f := &File{
		path:   path,
		run:    opt.Run,
		epoch:  opt.Epoch,
		noSync: opt.NoSync,
		newID:  opt.NewID,
		now:    opt.Now,
		f:      o.f,
		head:   o.head,
		size:   o.size,
		sealed: o.sealed,
	}
	if f.newID == nil {
		f.newID = func() string { return id.New("evt") }
	}
	if f.now == nil {
		f.now = time.Now
	}
	return f, o.repair, nil
}

// Head returns the end of the journal as far as this File knows it: the last
// record it opened with or appended and fsynced. After a failed Append it is
// still the last head that was acknowledged.
func (f *File) Head() Head {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.head
}

// Append writes the records for drafts to the end of the journal, filling in
// each one's version, run, sequence number, prev, ID, epoch and timestamp (see
// Build), and returns them.
//
// expect is the seq of the last record the caller has seen. It must equal
// Head().Seq, or Append writes nothing and returns ErrConflict: the caller
// worked from a journal that has since moved. A sealed File returns
// ErrSealed. No drafts is not an error, and writes nothing.
//
// The whole batch is built first, so a draft that cannot be built (too large,
// data that does not marshal) fails the batch with nothing written. The batch
// is then written with one write and, unless Options.NoSync, one fsync, and
// only then does Head move. Before writing, Append checks that the file is
// still the length this File left it; if not, another process has written
// to it, and Append writes nothing and returns ErrConflict. A batch is
// prefix-durable, not atomic: if the process dies during the write, a prefix
// of its records may be there after reopening.
//
// If the write or the fsync fails, or writes fewer bytes than it was given,
// the File fails closed: Append returns an error matching ErrFailed (and the
// cause) now and on every later call, and never retries or truncates, since
// what reached the disk is not known. Reopening the journal recovers: bytes of
// a half-written record are the torn tail Open cuts off, and a whole record
// whose fsync failed is simply there.
func (f *File) Append(expect uint64, d ...Draft) ([]Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	switch {
	case f.closed:
		return nil, fmt.Errorf("journal: appending to %s: %w", f.path, os.ErrClosed)
	case f.failed != nil:
		return nil, f.failed
	case f.sealed:
		return nil, fmt.Errorf("%w: %s takes no more records", ErrSealed, f.path)
	case expect != f.head.Seq:
		return nil, fmt.Errorf("%w: %s is at seq %d, not %d", ErrConflict, f.path, f.head.Seq, expect)
	case f.epoch < f.head.Epoch:
		return nil, fmt.Errorf("%w: %s: epoch %d is lower than the head's epoch %d", ErrConflict, f.path, f.epoch, f.head.Epoch)
	}
	if len(d) == 0 {
		return nil, nil
	}

	recs := make([]Record, 0, len(d))
	head := f.head
	size := 0
	for i, draft := range d {
		if draft.TS.IsZero() {
			draft.TS = f.now()
		}
		rec, err := Build(head, f.run, f.epoch, draft, f.newID)
		if err != nil {
			return nil, fmt.Errorf("journal: record %d of the batch: %w", i+1, err)
		}
		recs = append(recs, rec)
		head = rec.Head()
		size += hashLen + 1 + len(rec.Raw) + 1
	}
	buf := make([]byte, 0, size)
	for _, rec := range recs {
		buf = append(buf, Frame(rec)...)
	}

	// The file must be exactly as long as this File left it. If it is not,
	// something else wrote to it, and appending would interleave with that.
	info, err := f.f.Stat()
	if err != nil {
		return nil, fmt.Errorf("journal: appending to %s: %w", f.path, err)
	}
	if info.Size() != f.size {
		return nil, fmt.Errorf("%w: %s is %d bytes, but this writer left it at %d: another process has written to it", ErrConflict, f.path, info.Size(), f.size)
	}

	// From here to the end the file and its head can disagree. If anything
	// leaves early without having said why (a panic in a failpoint, say), the
	// file must not go on from a head that is behind the bytes.
	done := false
	defer func() {
		if !done && f.failed == nil {
			f.failed = fmt.Errorf("%w: %s: an append did not finish", ErrFailed, f.path)
		}
	}()

	if testHookBeforeWrite != nil {
		testHookBeforeWrite()
	}
	fpBeforeWrite.Hit()
	var n int
	switch fpTorn.Hit() {
	case failpoint.Torn:
		f.f.Write(buf[:len(buf)/2])
		failpoint.Kill()
	case failpoint.ENOSPC:
		err = syscall.ENOSPC
	default:
		n, err = writeFn(f.f, buf)
		if err == nil && n != len(buf) {
			err = io.ErrShortWrite
		}
	}
	if err != nil {
		f.failed = fmt.Errorf("%w: writing %s: %w", ErrFailed, f.path, err)
		return nil, f.failed
	}
	if testHookAfterWrite != nil {
		testHookAfterWrite()
	}
	fpBeforeSync.Hit()
	if err := syncFile(f.f, f.noSync); err != nil {
		// After a failed fsync the kernel may have dropped the pages it could
		// not write, and a retry could report success for data that is gone.
		f.failed = fmt.Errorf("%w: syncing %s: %w", ErrFailed, f.path, err)
		return nil, f.failed
	}
	if testHookAfterSync != nil {
		testHookAfterSync()
	}
	fpAfterSync.Hit()

	f.head = head
	f.size += int64(len(buf))
	done = true
	return recs, nil
}

// Seal ends the journal: it fsyncs the file, then makes it read-only (mode
// 0444). Afterwards Append returns ErrSealed, and so does every File opened on
// it later. Sealing a sealed File does nothing. It is the caller's job to have
// appended the journal's terminal record first, and to have told the ledger.
//
// A failed fsync fails the File, as in Append, and the mode is left alone.
//
// The chmod itself is not fsynced: after a crash the file may come back
// writable, or sealed with no run.sealed in the ledger. Neither loses a
// record, and recovery completes the seal (see OpenDir), so the ledger, not
// the mode, is what finally says a run is over.
func (f *File) Seal() error {
	f.mu.Lock()
	defer f.mu.Unlock()

	switch {
	case f.closed:
		return fmt.Errorf("journal: sealing %s: %w", f.path, os.ErrClosed)
	case f.failed != nil:
		return f.failed
	case f.sealed:
		return nil
	}
	if err := syncFile(f.f, f.noSync); err != nil {
		f.failed = fmt.Errorf("%w: syncing %s: %w", ErrFailed, f.path, err)
		return f.failed
	}
	if err := f.f.Chmod(0o444); err != nil {
		return fmt.Errorf("journal: sealing %s: %w", f.path, err)
	}
	f.sealed = true
	return nil
}

// Failed returns the error that failed the File (it matches ErrFailed), or
// nil. Once set it never clears: every later Append and Seal returns it.
func (f *File) Failed() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failed
}

// Sealed reports whether the journal is sealed: it was opened read-only or
// Seal has made it so.
func (f *File) Sealed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sealed
}

// Close closes the file. Appends are already durable, so it flushes nothing.
// Closing twice is not an error; Append and Seal on a closed File return an
// error matching os.ErrClosed.
func (f *File) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil
	}
	f.closed = true
	if err := f.f.Close(); err != nil {
		return fmt.Errorf("journal: closing %s: %w", f.path, err)
	}
	return nil
}
