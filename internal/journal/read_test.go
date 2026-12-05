package journal

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReadFileReadsTheWholeJournal(t *testing.T) {
	path, data, recs := writeJournal(t, 7)
	var got []Record
	rep, err := ReadFile(path, testRoot, func(r Record) error {
		got = append(got, r)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !sameRecords(got, recs) {
		t.Error("ReadFile did not deliver the records that were appended, in order")
	}
	if rep.Records != 7 || rep.GoodBytes != int64(len(data)) || len(rep.Pending) != 0 || !headsEqual(rep.Head, recs[6].Head()) {
		t.Errorf("Report = %+v", rep)
	}
}

func TestReadFileWithoutACallback(t *testing.T) {
	path, _, recs := writeJournal(t, 3)
	rep, err := ReadFile(path, testRoot, nil)
	if err != nil || rep.Records != 3 || !headsEqual(rep.Head, recs[2].Head()) {
		t.Errorf("ReadFile = %+v, %v", rep, err)
	}
}

func TestReadFileOfAnEmptyJournal(t *testing.T) {
	path := journalPath(t)
	writeBytes(t, path, nil)
	rep, err := ReadFile(path, testRoot, nil)
	if err != nil || rep.Records != 0 || rep.Head.Hash != testRoot || rep.Head.Seq != 0 {
		t.Errorf("ReadFile = %+v, %v", rep, err)
	}
}

func TestReadFileOfAMissingFile(t *testing.T) {
	_, err := ReadFile(filepath.Join(t.TempDir(), "nothing"), testRoot, nil)
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ReadFile of a missing file = %v, want os.ErrNotExist", err)
	}
	if errors.Is(err, ErrCorrupt) {
		t.Error("a missing file is not corruption")
	}
}

// A reader never repairs: an LF-less remainder is pending, which is also what
// a write in progress looks like from outside.
func TestReadFileReportsATornTailAsPending(t *testing.T) {
	_, data, recs := writeJournal(t, 4)
	starts := frameStarts(recs)
	path := journalPath(t)
	torn := data[:starts[3]+30]
	writeBytes(t, path, torn)
	dir := filepath.Dir(path)

	got, rep := readAll(t, path, testRoot)
	if len(got) != 3 || rep.Records != 3 || !headsEqual(rep.Head, recs[2].Head()) {
		t.Errorf("read %d records, report %+v", len(got), rep)
	}
	if !bytes.Equal(rep.Pending, torn[starts[3]:]) || rep.GoodBytes != int64(starts[3]) {
		t.Errorf("Pending = %d bytes, GoodBytes = %d; want %d and %d", len(rep.Pending), rep.GoodBytes, len(torn)-starts[3], starts[3])
	}
	if !bytes.Equal(fileBytes(t, path), torn) || len(dirEntries(t, dir)) != 1 {
		t.Error("a reader changed the directory")
	}
}

func TestReadFileReportsCorruption(t *testing.T) {
	_, data, recs := writeJournal(t, 6)
	starts := frameStarts(recs)
	damaged := bytes.Clone(data)
	damaged[starts[3]+70] ^= 0x01
	path := journalPath(t)
	writeBytes(t, path, damaged)

	var got []Record
	rep, err := ReadFile(path, testRoot, func(r Record) error {
		got = append(got, r)
		return nil
	})
	var ce *CorruptError
	if !errors.Is(err, ErrCorrupt) || !errors.As(err, &ce) || ce.Seq != 4 || ce.Offset != int64(starts[3]) {
		t.Fatalf("ReadFile = %v, want corruption at seq 4 offset %d", err, starts[3])
	}
	if len(got) != 3 || rep.Records != 3 || rep.BadSeq != 4 {
		t.Errorf("delivered %d records, report %+v", len(got), rep)
	}
	if !bytes.Equal(fileBytes(t, path), damaged) {
		t.Error("a reader changed the file")
	}
}

func TestReadFileStopsWhenTheCallbackFails(t *testing.T) {
	path, _, _ := writeJournal(t, 5)
	stop := errors.New("enough")
	calls := 0
	rep, err := ReadFile(path, testRoot, func(r Record) error {
		calls++
		if r.Seq == 2 {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) || errors.Is(err, ErrCorrupt) || calls != 2 || rep.Records != 2 {
		t.Errorf("ReadFile = %+v, %v after %d calls", rep, err, calls)
	}
}

// ReadFile asks the size once and reads that much, so a journal that is
// growing under it cannot give it a moving target.
func TestReadFileReadsOnlyToTheSizeItSaw(t *testing.T) {
	path := journalPath(t)
	f := openFile(t, path, testOptions())
	appendN(t, f, 3)

	var seen []uint64
	grown := false
	rep, err := ReadFile(path, testRoot, func(r Record) error {
		seen = append(seen, r.Seq)
		if !grown {
			grown = true
			appendN(t, f, 4) // while the reader is part way through
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) != 3 || rep.Records != 3 || rep.Head.Seq != 3 {
		t.Errorf("saw seqs %v, report %+v; want only the 3 that were there when it started", seen, rep)
	}
	if _, rep := readAll(t, path, testRoot); rep.Records != 7 {
		t.Errorf("a later read sees %d records, want 7", rep.Records)
	}
}

func TestTailDeliversOnlyNewerRecords(t *testing.T) {
	path, data, recs := writeJournal(t, 8)

	for _, after := range []uint64{0, 1, 5, 7, 8, 20} {
		var got []uint64
		rep, err := Tail(path, testRoot, after, func(r Record) error {
			got = append(got, r.Seq)
			return nil
		})
		if err != nil {
			t.Fatalf("Tail after %d: %v", after, err)
		}
		var want []uint64
		for s := after + 1; s <= 8; s++ {
			want = append(want, s)
		}
		if len(got) != len(want) {
			t.Errorf("Tail after %d delivered %v, want %v", after, got, want)
			continue
		}
		for i := range got {
			if got[i] != want[i] {
				t.Errorf("Tail after %d delivered %v, want %v", after, got, want)
				break
			}
		}
		// It reads the whole journal even when it shows part of it.
		if rep.Records != 8 || rep.GoodBytes != int64(len(data)) || !headsEqual(rep.Head, recs[7].Head()) {
			t.Errorf("Tail after %d: report %+v covers less than the whole journal", after, rep)
		}
	}
}

func TestTailVerifiesTheRecordsItSkips(t *testing.T) {
	_, data, recs := writeJournal(t, 8)
	starts := frameStarts(recs)
	damaged := bytes.Clone(data)
	damaged[starts[1]+90] ^= 0x01 // record 2, which Tail will not show
	path := journalPath(t)
	writeBytes(t, path, damaged)

	delivered := 0
	_, err := Tail(path, testRoot, 5, func(Record) error {
		delivered++
		return nil
	})
	var ce *CorruptError
	if !errors.Is(err, ErrCorrupt) || !errors.As(err, &ce) || ce.Seq != 2 {
		t.Fatalf("Tail = %v, want corruption at seq 2", err)
	}
	if delivered != 0 {
		t.Errorf("Tail delivered %d records of a journal that is bad before them", delivered)
	}
}

func TestTailWithoutACallbackAndWithAMissingFile(t *testing.T) {
	path, _, _ := writeJournal(t, 3)
	if rep, err := Tail(path, testRoot, 1, nil); err != nil || rep.Records != 3 {
		t.Errorf("Tail with no callback = %+v, %v", rep, err)
	}
	if _, err := Tail(filepath.Join(t.TempDir(), "nothing"), testRoot, 0, nil); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Tail of a missing file = %v", err)
	}
}

// One goroutine appends while another reads over and over, without a lock
// between them. Every read must be a valid prefix: never corruption, and never
// fewer records than the read before. The large records make it likely that a
// read lands while a write is only part way through, and sees it as pending.
func TestReadersSeeAValidPrefixWhileAppending(t *testing.T) {
	tests := []struct {
		name    string
		records int
		padding int // bytes of data in each record besides the usual
	}{
		{"small records", 500, 0},
		{"large records", 40, 256 << 10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := journalPath(t)
			f := openFile(t, path, testOptions())
			pad := strings.Repeat("x", tt.padding)

			done := make(chan struct{})
			go func() {
				defer close(done)
				for i := range tt.records {
					d := sampleDraft(i, time.Time{})
					if tt.padding > 0 {
						d.Data = map[string]any{"i": i, "pad": pad}
					}
					if _, err := f.Append(uint64(i), d); err != nil {
						t.Errorf("Append %d: %v", i, err)
						return
					}
				}
			}()

			var last uint64
			reads, sawPending := 0, 0
			readOnce := func() bool {
				var prev uint64
				rep, err := ReadFile(path, testRoot, func(r Record) error {
					if r.Seq != prev+1 {
						t.Errorf("record %d follows %d", r.Seq, prev)
					}
					prev = r.Seq
					return nil
				})
				reads++
				if err != nil {
					t.Errorf("read %d: %v", reads, err)
					return false
				}
				if len(rep.Pending) > 0 {
					sawPending++
				}
				if rep.Records < last {
					t.Errorf("read %d saw %d records after one that saw %d", reads, rep.Records, last)
					return false
				}
				if rep.Records != prev || rep.Head.Seq != prev {
					t.Errorf("report says %d records, head %d; callback saw %d", rep.Records, rep.Head.Seq, prev)
					return false
				}
				last = rep.Records
				return true
			}
			for running := true; running; {
				select {
				case <-done:
					running = false
				default:
					running = readOnce()
				}
			}
			<-done

			got, rep := readAll(t, path, testRoot)
			if len(got) != tt.records || rep.Records != uint64(tt.records) || len(rep.Pending) != 0 {
				t.Errorf("final read: %d records, report %+v, want %d", len(got), rep, tt.records)
			}
			t.Logf("%d reads while appending, %d of them saw an unfinished tail", reads, sawPending)
		})
	}
}
