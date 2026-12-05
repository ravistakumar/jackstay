package journal

import (
	"fmt"
	"io"
	"os"
)

// ReadFile reads the journal at path, checks every link of its chain from root
// (see Scan) and calls fn for each good record, in order. fn may be nil.
//
// It is how every process but the writer reads a journal, and it takes no lock
// and never writes: it asks the file's size once and reads that many bytes, so
// a journal that is growing cannot move under it. An unfinished last line,
// which is what a write in progress looks like from outside, is reported in
// Report.Pending and is not an error. Anything else wrong is an error matching
// ErrCorrupt, as in Scan. The Report always describes the good prefix.
//
// A record can be visible a few milliseconds before its fsync completes, so a
// reader must not take a record's presence as the writer's acknowledgement.
func ReadFile(path, root string, fn func(Record) error) (Report, error) {
	none := Report{Head: Head{Hash: root}}
	f, err := os.Open(path)
	if err != nil {
		return none, fmt.Errorf("journal: reading %s: %w", path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return none, fmt.Errorf("journal: reading %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return none, fmt.Errorf("journal: reading %s: not a regular file", path)
	}
	rep, err := Scan(io.NewSectionReader(f, 0, info.Size()), root, fn)
	if err != nil {
		return rep, fmt.Errorf("journal: reading %s: %w", path, err)
	}
	return rep, nil
}

// Tail is ReadFile for a reader that already has the journal up to seq after:
// it calls fn only for records with a greater seq. It still reads and
// verifies the whole chain, so the Report covers the whole journal and
// corruption anywhere in it is an error.
func Tail(path, root string, after uint64, fn func(Record) error) (Report, error) {
	return ReadFile(path, root, func(r Record) error {
		if fn == nil || r.Seq <= after {
			return nil
		}
		return fn(r)
	})
}
