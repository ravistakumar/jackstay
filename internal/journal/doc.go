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
// This package holds the in-memory half of the format:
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
package journal
