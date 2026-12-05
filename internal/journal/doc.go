// Package journal defines jackstay's journal: an append-only log of records in
// which each record names the hash of the one before it, so that the log is at
// once the state a run resumes from and a tamper-evident audit trail.
//
// A journal is a sequence of frames, one per line:
//
//	<64 lowercase hex digits> SP <JSON object> LF
//
// The hex digits are the SHA-256 of the JSON bytes exactly as stored. Each
// record carries a gapless sequence number starting at 1 and the hash of its
// predecessor (its "prev"); the first record's prev is a root the caller
// supplies. A record's own hash is the value later records, anchors and seals
// cite. The bytes of a record are produced once, by [Build], and are never
// parsed and re-encoded: hashing, storing and reading all use those bytes.
//
// The format, in memory:
//
//   - [Build] turns a [Draft] and the current [Head] of the chain into a
//     [Record] with its hash, and [Frame] renders it for writing.
//   - [Decode] parses and verifies a single frame.
//   - [Scan] reads a whole journal, checks every link of the chain (hash,
//     sequence, prev, non-decreasing epoch and time, one run) and reports
//     where it stops being sound.
//
// Scan distinguishes a torn tail from corruption. A final line without its
// line feed is what an interrupted write leaves behind, so it is reported as
// pending and is not an error; anything else wrong is a [CorruptError] naming
// the sequence number expected at that position and the byte offset where the
// bad line starts.
//
// The format, in a file:
//
//   - [Open] is the one writer's way in. It applies the open rule: a torn tail
//     is copied aside and cut off (and reported as a [Repair]), anything else
//     that is wrong is [ErrCorrupt] and nothing is touched. It returns a
//     [File].
//   - [File.Append] writes a batch of drafts with one write and one fsync,
//     after checking that the caller's picture of the journal is current. If a
//     write or an fsync fails the File fails closed ([ErrFailed]) and stays
//     that way until the journal is reopened.
//   - [File.Seal] makes the file read-only when its run is over.
//   - [ReadFile] and [Tail] are how every other process reads a journal, with
//     no lock, while it is being appended to. Each read is a valid prefix.
//   - [SyncDir] makes a directory entry durable, which creating a file needs.
//
// The data directory:
//
//   - [OpenDir] is how the daemon opens its home: it takes the daemon lock,
//     opens the ledger (the global chain of daemon epochs and of runs
//     created, anchored, repaired and sealed), starts a new epoch, and opens
//     every unsealed run, finishing a creation or a seal that a crash
//     interrupted and quarantining a run that is damaged or rolled back
//     behind an anchor. The [Dir] it returns creates, anchors and seals runs.
//   - [ProbeLock] tells another process whether a daemon holds the lock.
//   - [Verify] checks a run against the ledger without a lock.
package journal
