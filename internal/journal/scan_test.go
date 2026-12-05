package journal

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func scanBytes(data []byte, root string) (Report, []Record, error) {
	var got []Record
	rep, err := Scan(bytes.NewReader(data), root, func(r Record) error {
		got = append(got, r)
		return nil
	})
	return rep, got, err
}

func headsEqual(a, b Head) bool {
	return a.Seq == b.Seq && a.Hash == b.Hash && a.Epoch == b.Epoch && a.TS.Equal(b.TS)
}

// headAfter is the head Scan should report once it has accepted good.
func headAfter(good []Record, root string) Head {
	if len(good) == 0 {
		return Head{Hash: root}
	}
	return good[len(good)-1].Head()
}

func sameRecords(a, b []Record) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Hash != b[i].Hash || a[i].Seq != b[i].Seq || !bytes.Equal(a[i].Raw, b[i].Raw) {
			return false
		}
	}
	return true
}

// stop describes where Scan must stop on a corrupt journal.
type stop struct {
	good   []Record // the records it must have delivered, and nothing else
	seq    uint64   // CorruptError.Seq: the seq expected at the bad line
	offset int64    // where the bad line starts
	reason string   // a substring the reason must contain
}

func assertCorrupt(t *testing.T, label string, rep Report, got []Record, err error, root string, w stop) {
	t.Helper()
	var ce *CorruptError
	if !errors.Is(err, ErrCorrupt) || !errors.As(err, &ce) {
		t.Fatalf("%s: err = %v, want a *CorruptError matching ErrCorrupt", label, err)
	}
	if ce.Seq != w.seq || ce.Offset != w.offset {
		t.Fatalf("%s: CorruptError{Seq: %d, Offset: %d}, want Seq %d, Offset %d (%s)", label, ce.Seq, ce.Offset, w.seq, w.offset, ce.Reason)
	}
	if ce.Reason == "" || !strings.Contains(ce.Reason, w.reason) {
		t.Fatalf("%s: reason %q does not mention %q", label, ce.Reason, w.reason)
	}
	if rep.BadSeq != w.seq || rep.BadOffset != w.offset || rep.Reason != ce.Reason {
		t.Fatalf("%s: Report says bad seq %d offset %d reason %q; error says %d, %d, %q",
			label, rep.BadSeq, rep.BadOffset, rep.Reason, ce.Seq, ce.Offset, ce.Reason)
	}
	if rep.Records != uint64(len(w.good)) || rep.GoodBytes != w.offset || !headsEqual(rep.Head, headAfter(w.good, root)) {
		t.Fatalf("%s: Report{Records: %d, GoodBytes: %d, Head: %+v}, want %d records, %d bytes, head %+v",
			label, rep.Records, rep.GoodBytes, rep.Head, len(w.good), w.offset, headAfter(w.good, root))
	}
	if len(rep.Pending) != 0 {
		t.Fatalf("%s: a corrupt journal reported Pending %q", label, rep.Pending)
	}
	if !sameRecords(got, w.good) {
		t.Fatalf("%s: delivered %d records, want the first %d and no others", label, len(got), len(w.good))
	}
}

// assertClean checks a scan that ended without error: the good records, how
// many bytes they take, and what was left over as a torn tail.
func assertClean(t *testing.T, label string, rep Report, got []Record, err error, root string, good []Record, goodBytes int64, pending []byte) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: unexpected error: %v", label, err)
	}
	if rep.Records != uint64(len(good)) || rep.GoodBytes != goodBytes || !headsEqual(rep.Head, headAfter(good, root)) {
		t.Fatalf("%s: Report{Records: %d, GoodBytes: %d, Head: %+v}, want %d records, %d bytes, head %+v",
			label, rep.Records, rep.GoodBytes, rep.Head, len(good), goodBytes, headAfter(good, root))
	}
	if !bytes.Equal(rep.Pending, pending) {
		t.Fatalf("%s: Pending = %q, want %q", label, rep.Pending, pending)
	}
	if rep.BadSeq != 0 || rep.BadOffset != 0 || rep.Reason != "" {
		t.Fatalf("%s: Report names a bad record without an error: %+v", label, rep)
	}
	if !sameRecords(got, good) {
		t.Fatalf("%s: delivered %d records, want %d", label, len(got), len(good))
	}
}

func TestScanReadsAValidChain(t *testing.T) {
	recs := standardChain(t, 20)
	data := concat(frameList(recs))
	rep, got, err := scanBytes(data, testRoot)
	assertClean(t, "valid chain", rep, got, err, testRoot, recs, int64(len(data)), nil)
	for i := range recs {
		if !reflect.DeepEqual(got[i], recs[i]) {
			t.Errorf("record %d differs from the one written:\n got  %+v\n want %+v", i+1, got[i], recs[i])
		}
	}
}

func TestScanOfNothingIsAnEmptyJournal(t *testing.T) {
	for _, root := range []string{testRoot, ZeroHash} {
		called := false
		rep, err := Scan(bytes.NewReader(nil), root, func(Record) error { called = true; return nil })
		if err != nil || called {
			t.Fatalf("err = %v, callback called = %v", err, called)
		}
		if rep.Records != 0 || rep.GoodBytes != 0 || len(rep.Pending) != 0 || !headsEqual(rep.Head, Head{Hash: root}) {
			t.Errorf("Report = %+v, want the zero report with Head.Hash = root", rep)
		}
	}
}

func TestScanReadsALedgerChain(t *testing.T) {
	links := goodLinks(6)
	for i := range links {
		links[i].run = "" // the ledger's records name no run
	}
	recs := buildChain(t, ZeroHash, links)
	data := concat(frameList(recs))
	rep, got, err := scanBytes(data, ZeroHash)
	assertClean(t, "ledger", rep, got, err, ZeroHash, recs, int64(len(data)), nil)
}

// Flipping any byte of a record, in its hash, its JSON or the separators, must
// stop the scan at that record. The one exception is the last record's own
// line feed: without it the last record is an unfinished write, the same as a
// torn tail.
func TestScanFlippedByteStopsAtThatRecord(t *testing.T) {
	const n = 20
	recs := standardChain(t, n)
	frames := frameList(recs)
	starts := startOffsets(frames)
	clean := concat(frames)
	flips := []struct {
		name string
		to   func(byte) byte
	}{
		{"low bit", func(b byte) byte { return b ^ 0x01 }},
		{"high bit", func(b byte) byte { return b ^ 0x80 }},
		{"all bits", func(b byte) byte { return ^b }},
		{"line feed", func(byte) byte { return '\n' }},
	}
	checked := 0
	for _, k := range []int{0, 10, n - 2, n - 1} { // 10 is the first record of epoch 2
		for p := range frames[k] {
			for _, flip := range flips {
				data := bytes.Clone(clean)
				at := int(starts[k]) + p
				old := data[at]
				data[at] = flip.to(old)
				if data[at] == old {
					continue
				}
				label := fmt.Sprintf("record %d, byte %d of %d, %s", k+1, p, len(frames[k]), flip.name)
				rep, got, err := scanBytes(data, testRoot)
				checked++

				if k == n-1 && p == len(frames[k])-1 {
					assertClean(t, label, rep, got, err, testRoot, recs[:k], starts[k], data[starts[k]:])
					continue
				}
				assertCorrupt(t, label, rep, got, err, testRoot, stop{good: recs[:k], seq: uint64(k + 1), offset: starts[k]})
			}
		}
	}
	if checked < 4*200 {
		t.Fatalf("only %d tampered journals were checked; the loops did not run", checked)
	}
}

func TestScanDeletedLine(t *testing.T) {
	const n = 20
	recs := standardChain(t, n)
	frames := frameList(recs)
	starts := startOffsets(frames)
	for k := range frames {
		var parts [][]byte
		parts = append(parts, frames[:k]...)
		parts = append(parts, frames[k+1:]...)
		data := concat(parts)
		label := fmt.Sprintf("deleted record %d", k+1)
		rep, got, err := scanBytes(data, testRoot)
		if k == n-1 {
			// Losing the last record is a shorter journal, which only an
			// anchor held elsewhere can detect.
			assertClean(t, label, rep, got, err, testRoot, recs[:k], int64(len(data)), nil)
			continue
		}
		// The next record now sits where record k+1 should be.
		assertCorrupt(t, label, rep, got, err, testRoot, stop{good: recs[:k], seq: uint64(k + 1), offset: starts[k], reason: "seq"})
	}
}

func TestScanSwappedLines(t *testing.T) {
	const n = 20
	recs := standardChain(t, n)
	frames := frameList(recs)
	starts := startOffsets(frames)
	for k := 0; k+1 < n; k++ {
		swapped := append([][]byte(nil), frames...)
		swapped[k], swapped[k+1] = swapped[k+1], swapped[k]
		label := fmt.Sprintf("swapped records %d and %d", k+1, k+2)
		rep, got, err := scanBytes(concat(swapped), testRoot)
		assertCorrupt(t, label, rep, got, err, testRoot, stop{good: recs[:k], seq: uint64(k + 1), offset: starts[k], reason: "seq"})
	}
}

func TestScanDuplicatedLine(t *testing.T) {
	const n = 20
	recs := standardChain(t, n)
	frames := frameList(recs)
	starts := startOffsets(frames)
	for k := range frames {
		var parts [][]byte
		parts = append(parts, frames[:k+1]...)
		parts = append(parts, frames[k])
		parts = append(parts, frames[k+1:]...)
		label := fmt.Sprintf("record %d duplicated", k+1)
		rep, got, err := scanBytes(concat(parts), testRoot)
		assertCorrupt(t, label, rep, got, err, testRoot, stop{
			good: recs[:k+1], seq: uint64(k + 2), offset: starts[k] + int64(len(frames[k])), reason: "seq",
		})
	}
}

// A write cut short at any byte leaves a tail that is not an error: the
// records before it are good, and the tail is handed back for the caller to
// repair.
func TestScanTornTailIsPendingNotAnError(t *testing.T) {
	const n = 20
	recs := standardChain(t, n)
	frames := frameList(recs)
	starts := startOffsets(frames)
	clean := concat(frames)
	last := n - 1
	for cut := 0; cut < len(frames[last]); cut++ {
		data := clean[:int(starts[last])+cut]
		label := fmt.Sprintf("last record cut after %d of %d bytes", cut, len(frames[last]))
		rep, got, err := scanBytes(data, testRoot)
		assertClean(t, label, rep, got, err, testRoot, recs[:last], starts[last], frames[last][:cut])
	}
	// Cut in the middle of the first record too, where there is no head yet.
	rep, got, err := scanBytes(clean[:40], testRoot)
	assertClean(t, "first record cut", rep, got, err, testRoot, nil, 0, clean[:40])
}

func TestScanStopsCleanlyAtAnyRecordBoundary(t *testing.T) {
	recs := standardChain(t, 12)
	frames := frameList(recs)
	starts := startOffsets(frames)
	clean := concat(frames)
	for j := 0; j <= len(recs); j++ {
		end := int64(len(clean))
		if j < len(recs) {
			end = starts[j]
		}
		rep, got, err := scanBytes(clean[:end], testRoot)
		assertClean(t, fmt.Sprintf("journal cut after %d records", j), rep, got, err, testRoot, recs[:j], end, nil)
	}
}

func TestScanWrongRoot(t *testing.T) {
	recs := standardChain(t, 5)
	data := concat(frameList(recs))
	for _, root := range []string{hashOf("some other run.created"), ZeroHash, ""} {
		rep, got, err := scanBytes(data, root)
		assertCorrupt(t, "root "+root, rep, got, err, root, stop{seq: 1, offset: 0, reason: "prev"})
	}
}

func TestScanChainRules(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(links []link)
		at     int // index of the first bad record
		reason string
	}{
		{"epoch goes back", func(l []link) { l[6].epoch = 1 }, 6, "epoch"}, // 5 and later are epoch 2
		{"epoch goes back by a lot", func(l []link) { l[7].epoch = 0 }, 7, "epoch"},
		{"time goes back a microsecond", func(l []link) { l[4].ts = l[3].ts.Add(-time.Microsecond) }, 4, "ts"},
		{"time goes back a day", func(l []link) { l[8].ts = l[7].ts.Add(-24 * time.Hour) }, 8, "ts"},
		{"a record of another run", func(l []link) { l[3].run = "run_01kf3x7q9p2m4n6r8s0t1v3w5z" }, 3, "run"},
		{"the second record names no run", func(l []link) { l[1].run = "" }, 1, "run"},
		{"the first record names no run", func(l []link) { l[0].run = "" }, 1, "run"},
	}
	for _, tt := range tests {
		links := goodLinks(10)
		tt.mutate(links)
		recs := buildChain(t, testRoot, links) // every hash and prev is right: only the rule is broken
		frames := frameList(recs)
		starts := startOffsets(frames)
		rep, got, err := scanBytes(concat(frames), testRoot)
		assertCorrupt(t, tt.name, rep, got, err, testRoot, stop{
			good: recs[:tt.at], seq: uint64(tt.at + 1), offset: starts[tt.at], reason: tt.reason,
		})
	}
}

func TestScanAllowsEqualTimesAndEpochs(t *testing.T) {
	links := make([]link, 8)
	for i := range links {
		links[i] = link{run: testRun, epoch: 3, ts: t0} // nothing ever changes
	}
	recs := buildChain(t, testRoot, links)
	data := concat(frameList(recs))
	rep, got, err := scanBytes(data, testRoot)
	assertClean(t, "constant epoch and time", rep, got, err, testRoot, recs, int64(len(data)), nil)
}

func TestScanFirstRecordMayStartAtAnyEpoch(t *testing.T) {
	recs := buildChain(t, testRoot, []link{{testRun, 41, t0}, {testRun, 41, t0}, {testRun, 42, t0}})
	data := concat(frameList(recs))
	rep, got, err := scanBytes(data, testRoot)
	assertClean(t, "high first epoch", rep, got, err, testRoot, recs, int64(len(data)), nil)
}

func TestScanGarbage(t *testing.T) {
	recs := standardChain(t, 6)
	frames := frameList(recs)
	clean := concat(frames)
	end := int64(len(clean))
	next := buildChain(t, testRoot, goodLinks(7))[6] // a genuine seq 7 after the six

	t.Run("line feed terminated garbage at the end", func(t *testing.T) {
		rep, got, err := scanBytes(append(bytes.Clone(clean), "this is not a frame\n"...), testRoot)
		assertCorrupt(t, "garbage line", rep, got, err, testRoot, stop{good: recs, seq: 7, offset: end})
	})
	t.Run("unterminated garbage at the end is a torn tail", func(t *testing.T) {
		rep, got, err := scanBytes(append(bytes.Clone(clean), "this is not a frame"...), testRoot)
		assertClean(t, "garbage tail", rep, got, err, testRoot, recs, end, []byte("this is not a frame"))
	})
	t.Run("garbage followed by a genuine record", func(t *testing.T) {
		data := append(bytes.Clone(clean), "junk\n"...)
		data = append(data, Frame(next)...)
		rep, got, err := scanBytes(data, testRoot)
		assertCorrupt(t, "garbage then record", rep, got, err, testRoot, stop{good: recs, seq: 7, offset: end})
	})
	t.Run("a bad line followed by a torn tail", func(t *testing.T) {
		data := append(bytes.Clone(clean), "junk\n"...)
		data = append(data, Frame(next)[:30]...)
		rep, got, err := scanBytes(data, testRoot)
		assertCorrupt(t, "garbage then tail", rep, got, err, testRoot, stop{good: recs, seq: 7, offset: end})
	})
	t.Run("blank line between records", func(t *testing.T) {
		data := concat([][]byte{frames[0], []byte("\n"), frames[1]})
		rep, got, err := scanBytes(data, testRoot)
		assertCorrupt(t, "blank line", rep, got, err, testRoot, stop{good: recs[:1], seq: 2, offset: int64(len(frames[0]))})
	})
	t.Run("only a line feed", func(t *testing.T) {
		rep, got, err := scanBytes([]byte("\n"), testRoot)
		assertCorrupt(t, "lone LF", rep, got, err, testRoot, stop{seq: 1, offset: 0})
	})
	t.Run("windows line endings", func(t *testing.T) {
		data := bytes.ReplaceAll(clean, []byte("\n"), []byte("\r\n"))
		rep, got, err := scanBytes(data, testRoot)
		assertCorrupt(t, "CRLF", rep, got, err, testRoot, stop{seq: 1, offset: 0})
	})
	t.Run("NUL bytes where a write never landed", func(t *testing.T) {
		rep, got, err := scanBytes(append(bytes.Clone(clean), make([]byte, 100)...), testRoot)
		assertClean(t, "NUL tail", rep, got, err, testRoot, recs, end, make([]byte, 100))
	})
}

func TestScanRecordsOfAnotherVersion(t *testing.T) {
	recs := standardChain(t, 4)
	frames := frameList(recs)
	starts := startOffsets(frames)
	last := recs[3]
	rewrite := func(raw []byte) []byte { // a frame, with the right hash, around different JSON
		return append(frameOf(string(raw)), '\n')
	}

	newer := bytes.Replace(last.Raw, []byte(`"v":1`), []byte(`"v":2`), 1)
	data := concat(append(append([][]byte(nil), frames[:3]...), rewrite(newer)))
	rep, got, err := scanBytes(data, testRoot)
	assertCorrupt(t, "version 2", rep, got, err, testRoot, stop{good: recs[:3], seq: 4, offset: starts[3], reason: "version"})

	// A field this version has never heard of is not damage.
	extended := append(bytes.TrimSuffix(bytes.Clone(last.Raw), []byte("}")), `,"future":{"a":[1,2]}}`...)
	data = concat(append(append([][]byte(nil), frames[:3]...), rewrite(extended)))
	rep, got, err = scanBytes(data, testRoot)
	if err != nil || rep.Records != 4 || rep.GoodBytes != int64(len(data)) {
		t.Fatalf("a record with an unknown field: rep = %+v, err = %v", rep, err)
	}
	if string(got[3].Raw) != string(extended) {
		t.Errorf("Raw = %s, want the bytes as stored", got[3].Raw)
	}
}

func TestScanStopsWhenTheCallbackFails(t *testing.T) {
	recs := standardChain(t, 8)
	frames := frameList(recs)
	starts := startOffsets(frames)
	boom := errors.New("cannot apply record")
	calls := 0
	rep, err := Scan(bytes.NewReader(concat(frames)), testRoot, func(r Record) error {
		calls++
		if r.Seq == 3 {
			return boom
		}
		return nil
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want it to wrap the callback's error", err)
	}
	if errors.Is(err, ErrCorrupt) {
		t.Errorf("a callback failure was reported as corruption: %v", err)
	}
	if !strings.HasPrefix(err.Error(), "journal: ") || !strings.Contains(err.Error(), "seq 3") {
		t.Errorf("error %q should say it comes from the journal and name seq 3", err)
	}
	if calls != 3 {
		t.Errorf("callback ran %d times, want it to stop after the failing record (3)", calls)
	}
	// The failing record verified fine, so the report includes it.
	if rep.Records != 3 || rep.GoodBytes != starts[3] || !headsEqual(rep.Head, recs[2].Head()) {
		t.Errorf("Report = %+v, want 3 records, %d bytes, head at seq 3", rep, starts[3])
	}
	if rep.BadSeq != 0 || rep.Reason != "" {
		t.Errorf("Report names a bad record for a callback failure: %+v", rep)
	}
}

func TestScanWithoutACallbackJustReports(t *testing.T) {
	recs := standardChain(t, 5)
	data := concat(frameList(recs))
	rep, err := Scan(bytes.NewReader(data), testRoot, nil)
	if err != nil || rep.Records != 5 || rep.GoodBytes != int64(len(data)) {
		t.Fatalf("rep = %+v, err = %v", rep, err)
	}
}

func TestScanDoesNotDependOnHowTheReaderChunksTheBytes(t *testing.T) {
	recs := standardChain(t, 10)
	frames := frameList(recs)
	torn := append(concat(frames), frames[0][:50]...) // an extra, unfinished record
	damaged := bytes.Clone(concat(frames))
	damaged[len(damaged)/2] ^= 0xff
	readers := map[string]func(io.Reader) io.Reader{
		"one byte at a time": iotest.OneByteReader,
		"half reads":         iotest.HalfReader,
		"data with EOF":      iotest.DataErrReader,
	}
	for _, data := range [][]byte{concat(frames), torn, damaged} {
		wantRep, want, wantErr := scanBytes(data, testRoot)
		for name, wrap := range readers {
			var got []Record
			rep, err := Scan(wrap(bytes.NewReader(data)), testRoot, func(r Record) error {
				got = append(got, r)
				return nil
			})
			if !reflect.DeepEqual(rep, wantRep) || !sameRecords(got, want) || fmt.Sprint(err) != fmt.Sprint(wantErr) {
				t.Errorf("%s: Report %+v, err %v; with a plain reader: %+v, %v", name, rep, err, wantRep, wantErr)
			}
		}
	}
}

func TestScanReportsReadErrorsAsTheyAre(t *testing.T) {
	recs := standardChain(t, 8)
	frames := frameList(recs)
	starts := startOffsets(frames)
	boom := errors.New("input/output error")
	// The reader fails in the middle of record 6.
	r := io.MultiReader(bytes.NewReader(concat(frames)[:starts[5]+30]), iotest.ErrReader(boom))
	var got []Record
	rep, err := Scan(r, testRoot, func(rec Record) error {
		got = append(got, rec)
		return nil
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the reader's error", err)
	}
	if errors.Is(err, ErrCorrupt) {
		t.Errorf("an I/O error was reported as corruption: %v", err)
	}
	if rep.Records != 5 || rep.GoodBytes != starts[5] || len(rep.Pending) != 0 || !sameRecords(got, recs[:5]) {
		t.Errorf("Report = %+v, want the 5 records read before the failure and no Pending", rep)
	}
}

func TestScanHandlesRecordsUpToMaxRecord(t *testing.T) {
	draft := func(n int) Draft {
		return Draft{TS: t0, Type: "big", Data: strings.Repeat("x", n)}
	}
	base, err := Build(Head{Hash: testRoot}, testRun, 1, draft(0), counterIDs())
	if err != nil {
		t.Fatal(err)
	}
	big, err := Build(Head{Hash: testRoot}, testRun, 1, draft(MaxRecord-len(base.Raw)), counterIDs())
	if err != nil {
		t.Fatal(err)
	}
	if len(Frame(big)) != MaxRecord+hashLen+2 {
		t.Fatalf("frame is %d bytes, want MaxRecord+66", len(Frame(big)))
	}
	after, err := Build(big.Head(), testRun, 1, Draft{TS: t0, Type: "small"}, counterIDs())
	if err != nil {
		t.Fatal(err)
	}
	data := concat([][]byte{Frame(big), Frame(after)})
	rep, got, err := scanBytes(data, testRoot)
	assertClean(t, "largest record then a small one", rep, got, err, testRoot, []Record{big, after}, int64(len(data)), nil)

	// One byte over is not a record any writer here would have produced.
	over := bytes.Replace(big.Raw, []byte(`"data":"`), []byte(`"data":"x`), 1)
	if len(over) != MaxRecord+1 {
		t.Fatalf("test arithmetic is off: %d bytes", len(over))
	}
	data = append(frameOf(string(over)), '\n')
	rep, got, err = scanBytes(data, testRoot)
	assertCorrupt(t, "MaxRecord+1", rep, got, err, testRoot, stop{seq: 1, offset: 0})

	// Nor is an endless line a torn tail: Scan must not buffer it forever.
	recs := standardChain(t, 2)
	good := concat(frameList(recs))
	tail := bytes.Repeat([]byte("x"), MaxRecord+hashLen+100)
	rep, got, err = scanBytes(append(bytes.Clone(good), tail...), testRoot)
	assertCorrupt(t, "unbounded tail", rep, got, err, testRoot, stop{good: recs, seq: 3, offset: int64(len(good))})

	// A long tail that could still be a record in progress is pending.
	tail = bytes.Repeat([]byte("x"), 200_000)
	rep, got, err = scanBytes(append(bytes.Clone(good), tail...), testRoot)
	assertClean(t, "long tail", rep, got, err, testRoot, recs, int64(len(good)), tail)
}

func TestCorruptErrorMessages(t *testing.T) {
	e := &CorruptError{Seq: 5, Offset: 1234, Reason: "hash mismatch"}
	for _, want := range []string{"journal:", "seq 5", "offset 1234", "hash mismatch"} {
		if !strings.Contains(e.Error(), want) {
			t.Errorf("%q does not contain %q", e.Error(), want)
		}
	}
	if !errors.Is(fmt.Errorf("opening run: %w", e), ErrCorrupt) {
		t.Error("a wrapped CorruptError does not match ErrCorrupt")
	}
	if got := (&CorruptError{Reason: "bad"}).Error(); strings.Contains(got, "seq 0") || !strings.Contains(got, "bad") {
		t.Errorf("a position-less error reads %q", got)
	}
}

func TestErrorsAreDistinct(t *testing.T) {
	all := []error{ErrCorrupt, ErrTooLarge, ErrConflict, ErrSealed, ErrFailed, ErrLocked, ErrRollback}
	for i, a := range all {
		if !strings.HasPrefix(a.Error(), "journal: ") {
			t.Errorf("%q lacks the journal: prefix", a)
		}
		for j, b := range all {
			if i != j && errors.Is(a, b) {
				t.Errorf("%v matches %v", a, b)
			}
		}
	}
}

func TestZeroHash(t *testing.T) {
	if len(ZeroHash) != 64 || strings.Trim(ZeroHash, "0") != "" {
		t.Errorf("ZeroHash = %q, want 64 zeros", ZeroHash)
	}
}

func FuzzScan(f *testing.F) {
	recs := standardChain(f, 6)
	frames := frameList(recs)
	clean := concat(frames)
	ledgerLinks := goodLinks(4)
	for i := range ledgerLinks {
		ledgerLinks[i].run = ""
	}
	ledger := concat(frameList(buildChain(f, ZeroHash, ledgerLinks)))

	f.Add(clean, testRoot)
	f.Add(clean, ZeroHash)
	f.Add(clean[:len(clean)-5], testRoot)
	f.Add(clean[:len(frames[0])+7], testRoot)
	f.Add(append(bytes.Clone(clean), "junk\n"...), testRoot)
	f.Add(concat([][]byte{frames[0], frames[2], frames[1]}), testRoot)
	f.Add(concat([][]byte{frames[0], frames[0]}), testRoot)
	f.Add(ledger, ZeroHash)
	f.Add([]byte(nil), "")
	f.Add([]byte("\n"), ZeroHash)
	f.Add([]byte(strings.Repeat("0", 64)+" {}\n"), ZeroHash)

	f.Fuzz(func(t *testing.T, data []byte, root string) {
		var seqs []uint64
		var consumed int64
		rep, err := Scan(bytes.NewReader(data), root, func(r Record) error {
			frame := Frame(r)
			if !bytes.HasPrefix(data[consumed:], frame) {
				t.Fatalf("record %d is not the bytes at offset %d", r.Seq, consumed)
			}
			consumed += int64(len(frame))
			seqs = append(seqs, r.Seq)
			return nil
		})

		for i, s := range seqs {
			if s != uint64(i+1) {
				t.Fatalf("delivered seqs %v, want 1, 2, 3...", seqs)
			}
		}
		if rep.Records != uint64(len(seqs)) || rep.GoodBytes != consumed || rep.GoodBytes > int64(len(data)) {
			t.Fatalf("Report %+v does not match the %d records (%d bytes) delivered", rep, len(seqs), consumed)
		}
		if len(seqs) == 0 && !reflect.DeepEqual(rep.Head, Head{Hash: root}) {
			t.Fatalf("empty report has Head %+v, want the root", rep.Head)
		}
		if len(seqs) > 0 && rep.Head.Seq != uint64(len(seqs)) {
			t.Fatalf("Head.Seq = %d after %d records", rep.Head.Seq, len(seqs))
		}

		if err == nil {
			rest := data[rep.GoodBytes:]
			if !bytes.Equal(rep.Pending, rest) || bytes.IndexByte(rep.Pending, '\n') >= 0 {
				t.Fatalf("without an error, Pending = %q but the unread rest is %q", rep.Pending, rest)
			}
			if rep.BadSeq != 0 || rep.Reason != "" {
				t.Fatalf("no error, but Report names a bad record: %+v", rep)
			}
		} else {
			var ce *CorruptError
			if !errors.As(err, &ce) || !errors.Is(err, ErrCorrupt) {
				t.Fatalf("err = %v, want a *CorruptError", err)
			}
			if ce.Seq != rep.Records+1 || ce.Offset != rep.GoodBytes || ce.Reason == "" ||
				rep.BadSeq != ce.Seq || rep.BadOffset != ce.Offset || rep.Reason != ce.Reason || len(rep.Pending) != 0 {
				t.Fatalf("error %+v and Report %+v disagree", ce, rep)
			}
		}

		// What Scan called good must scan clean and identically on its own.
		again, err := Scan(bytes.NewReader(data[:rep.GoodBytes]), root, func(Record) error { return nil })
		if err != nil || again.Records != rep.Records || again.GoodBytes != rep.GoodBytes ||
			len(again.Pending) != 0 || !reflect.DeepEqual(again.Head, rep.Head) {
			t.Fatalf("the good prefix does not rescan to the same report: %+v, %v (first scan %+v)", again, err, rep)
		}
	})
}
