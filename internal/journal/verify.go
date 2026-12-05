package journal

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
)

// VerifyReport is what Verify found out about one run.
type VerifyReport struct {
	Run     string
	Records uint64 // good records in the run's journal
	Head    string // hash of the last good record
	Sealed  bool   // the ledger has run.sealed for the run
	Anchors int    // ledger anchors checked
	Pending int64  // bytes of an unfinished last line: a write in progress, not tampering

	// Problem is the first failure, as a sentence naming the file and the
	// record, and BadSeq the seq of that record (in the file named first in
	// Problem). Both are empty when the run verifies.
	Problem string
	BadSeq  uint64
}

// Verify checks the run journal of run in the data directory at home against
// the ledger, reading and never writing, with no lock:
//
//  1. every frame's hash and the chain, for the ledger and for the run;
//  2. the run's genesis follows the ledger's run.created, every ledger
//     run.anchored for the run names a record the journal has (that seq, that
//     hash), and, if the ledger sealed the run, the journal's last seq, head,
//     size and SHA-256 are the ones run.sealed recorded.
//
// It stops at the first failure, describes it in the report and returns an
// error matching ErrCorrupt (damage, or a sealed journal that changed) or
// ErrRollback (the journal lacks a record the ledger anchored or sealed). A
// run the ledger never created is an error matching fs.ErrNotExist.
func Verify(home, run string) (VerifyReport, error) {
	rep := VerifyReport{Run: run}
	fail := func(seq uint64, kind error, format string, args ...any) (VerifyReport, error) {
		rep.Problem = fmt.Sprintf(format, args...)
		rep.BadSeq = seq
		return rep, fmt.Errorf("%w: verifying run %s: %s", kind, run, rep.Problem)
	}

	st, err := replayLedger(filepath.Join(home, "ledger.log"))
	if err != nil {
		var ce *CorruptError
		if errors.As(err, &ce) {
			return fail(ce.Seq, ErrCorrupt, "ledger.log: record seq %d is bad: %s", ce.Seq, ce.Reason)
		}
		return rep, fmt.Errorf("journal: verifying run %s: %w", run, err)
	}
	lr := st.runs[run]
	if lr == nil {
		return rep, fmt.Errorf("journal: verifying run %s: the ledger never created it: %w", run, fs.ErrNotExist)
	}

	name := filepath.Join("runs", run, "events.log")
	want := map[uint64]bool{}
	for _, a := range lr.anchors {
		want[a.Seq] = true
	}
	hashes := map[uint64]string{}
	rr, err := ReadFile(runPathIn(home, run), lr.root, func(r Record) error {
		if want[r.Seq] {
			hashes[r.Seq] = r.Hash
		}
		return nil
	})
	rep.Records, rep.Head, rep.Pending = rr.Records, rr.Head.Hash, int64(len(rr.Pending))
	rep.Sealed = lr.seal != nil
	if errors.Is(err, fs.ErrNotExist) {
		if len(lr.anchors) > 0 || lr.seal != nil {
			return fail(1, ErrRollback, "%s is missing, but the ledger anchored or sealed it", name)
		}
		return rep, fmt.Errorf("journal: verifying run %s: %s has not been written yet: %w", run, name, err)
	}
	if err != nil {
		var ce *CorruptError
		if errors.As(err, &ce) {
			return fail(ce.Seq, ErrCorrupt, "%s: record seq %d is bad: %s", name, ce.Seq, ce.Reason)
		}
		return rep, fmt.Errorf("journal: verifying run %s: %w", run, err)
	}

	for _, a := range lr.anchors {
		rep.Anchors++
		h, ok := hashes[a.Seq]
		switch {
		case !ok:
			return fail(a.Seq, ErrRollback, "%s ends at seq %d, but ledger.log seq %d anchored it at seq %d", name, rr.Head.Seq, a.ledgerSeq, a.Seq)
		case h != a.Hash:
			return fail(a.Seq, ErrRollback, "%s: record seq %d has hash %s, but ledger.log seq %d anchored %s", name, a.Seq, h, a.ledgerSeq, a.Hash)
		}
	}

	if s := lr.seal; s != nil {
		switch {
		case rr.Head.Seq < s.LastSeq:
			return fail(rr.Head.Seq+1, ErrRollback, "%s ends at seq %d, but ledger.log seq %d sealed it at seq %d", name, rr.Head.Seq, lr.sealSeq, s.LastSeq)
		case rr.Head.Seq > s.LastSeq:
			return fail(s.LastSeq+1, ErrCorrupt, "%s has records after seq %d, where ledger.log seq %d sealed it", name, s.LastSeq, lr.sealSeq)
		case rr.Head.Hash != s.Head:
			return fail(s.LastSeq, ErrCorrupt, "%s: record seq %d has hash %s, but ledger.log seq %d sealed it with head %s", name, s.LastSeq, rr.Head.Hash, lr.sealSeq, s.Head)
		}
		sum, size, err := fileDigest(runPathIn(home, run))
		if err != nil {
			return rep, fmt.Errorf("journal: verifying run %s: %w", run, err)
		}
		if size != s.Size || sum != s.FileSHA256 {
			return fail(s.LastSeq+1, ErrCorrupt, "%s is %d bytes with SHA-256 %s, but ledger.log seq %d sealed it at %d bytes with SHA-256 %s", name, size, sum, lr.sealSeq, s.Size, s.FileSHA256)
		}
	}
	return rep, nil
}
