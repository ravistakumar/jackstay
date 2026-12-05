package journal

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackstay-run/jackstay/internal/id"
)

// steppingClock is a clock that moves on one millisecond with every reading,
// starting just after t0.
func steppingClock() func() time.Time {
	var mu sync.Mutex
	n := 0
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		n++
		return t0.Add(time.Duration(n) * time.Millisecond)
	}
}

// testOptions describes a run journal as the tests use it: created on demand,
// not fsynced, with predictable IDs and times.
func testOptions() Options {
	return Options{
		Run:    testRun,
		Root:   testRoot,
		Epoch:  1,
		NoSync: true,
		NewID:  counterIDs(),
		Now:    steppingClock(),
		Create: true,
	}
}

func journalPath(t testing.TB) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "events.log")
}

// openFile opens path and fails the test unless that is a clean open.
func openFile(t testing.TB, path string, opt Options) *File {
	t.Helper()
	f, repair, err := Open(path, opt)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if repair != nil {
		t.Fatalf("Open repaired the file (%+v), want a clean open", *repair)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// appendN appends n records, one Append each, and returns them.
func appendN(t testing.TB, f *File, n int) []Record {
	t.Helper()
	var all []Record
	for range n {
		seq := f.Head().Seq
		recs, err := f.Append(seq, sampleDraft(int(seq), time.Time{}))
		if err != nil {
			t.Fatalf("Append at seq %d: %v", seq, err)
		}
		all = append(all, recs...)
	}
	return all
}

// writeJournal makes a journal of n records, one Append each, in a fresh
// directory, and returns its path, its bytes and its records.
func writeJournal(t testing.TB, n int) (string, []byte, []Record) {
	t.Helper()
	path := journalPath(t)
	f := openFile(t, path, testOptions())
	recs := appendN(t, f, n)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, data, recs
}

func writeBytes(t testing.TB, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func fileBytes(t testing.TB, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// readAll reads the journal at path with ReadFile and fails unless it is
// sound. It returns the records and the report.
func readAll(t testing.TB, path, root string) ([]Record, Report) {
	t.Helper()
	var got []Record
	rep, err := ReadFile(path, root, func(r Record) error {
		got = append(got, r)
		return nil
	})
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	return got, rep
}

func tornFiles(t testing.TB, path string) []string {
	t.Helper()
	m, err := filepath.Glob(path + ".torn-*")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// hookWrite replaces the function Append writes with, for the rest of the test.
func hookWrite(t testing.TB, fn func(*os.File, []byte) (int, error)) {
	t.Helper()
	orig := writeFn
	writeFn = fn
	t.Cleanup(func() { writeFn = orig })
}

// hookSync replaces the function that fsyncs, for the rest of the test.
func hookSync(t testing.TB, fn func(*os.File) error) {
	t.Helper()
	orig := syncFn
	syncFn = fn
	t.Cleanup(func() { syncFn = orig })
}

// countWrites counts the writes Append makes while passing them through.
func countWrites(t testing.TB) *int {
	t.Helper()
	n := new(int)
	hookWrite(t, func(f *os.File, b []byte) (int, error) {
		*n++
		return f.Write(b)
	})
	return n
}

func draftSeq(n int) []Draft {
	ds := make([]Draft, n)
	for i := range ds {
		ds[i] = sampleDraft(i, time.Time{})
	}
	return ds
}

func TestAppendBatchChainsAndIsOneWrite(t *testing.T) {
	var written [][]byte
	hookWrite(t, func(f *os.File, b []byte) (int, error) {
		written = append(written, bytes.Clone(b))
		return f.Write(b)
	})
	path := journalPath(t)
	f := openFile(t, path, testOptions())

	recs, err := f.Append(0, draftSeq(3)...)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 3 {
		t.Fatalf("Append returned %d records, want 3", len(recs))
	}
	for i, r := range recs {
		if r.Seq != uint64(i+1) {
			t.Errorf("record %d has seq %d", i, r.Seq)
		}
		wantPrev := testRoot
		if i > 0 {
			wantPrev = recs[i-1].Hash
		}
		if r.Prev != wantPrev {
			t.Errorf("record %d prev = %s, want %s", i, r.Prev, wantPrev)
		}
	}
	if len(written) != 1 {
		t.Fatalf("a batch of 3 took %d writes, want 1", len(written))
	}
	if want := concat(frameList(recs)); !bytes.Equal(written[0], want) {
		t.Errorf("the write was not the concatenated frames of the batch")
	}
	if got := f.Head(); !headsEqual(got, recs[2].Head()) {
		t.Errorf("Head = %+v, want %+v", got, recs[2].Head())
	}
	if !bytes.Equal(fileBytes(t, path), written[0]) {
		t.Errorf("the file does not hold exactly what was written")
	}

	got, rep := readAll(t, path, testRoot)
	if rep.Records != 3 || len(rep.Pending) != 0 || !sameRecords(got, recs) {
		t.Errorf("read back %d records (report %+v), want the 3 appended", len(got), rep)
	}
}

// Whatever Append returns is what a reader finds later: same bytes, same
// fields.
func TestAppendReturnsWhatReadFileYields(t *testing.T) {
	path := journalPath(t)
	f := openFile(t, path, testOptions())
	var appended []Record
	for _, size := range []int{1, 3, 1, 2, 5, 1} {
		recs, err := f.Append(f.Head().Seq, draftSeq(size)...)
		if err != nil {
			t.Fatal(err)
		}
		appended = append(appended, recs...)
	}

	got, rep := readAll(t, path, testRoot)
	if len(got) != len(appended) || rep.Records != uint64(len(appended)) {
		t.Fatalf("read %d records, appended %d", len(got), len(appended))
	}
	for i := range got {
		if !bytes.Equal(got[i].Raw, appended[i].Raw) {
			t.Errorf("record %d: Raw differs:\n read %s\n sent %s", i+1, got[i].Raw, appended[i].Raw)
		}
		if !reflect.DeepEqual(got[i], appended[i]) {
			t.Errorf("record %d differs:\n read %+v\n sent %+v", i+1, got[i], appended[i])
		}
	}
}

func TestAppendFillsTheEnvelopeFromOptions(t *testing.T) {
	opt := testOptions()
	opt.Epoch = 7
	f := openFile(t, journalPath(t), opt)

	far := t0.Add(time.Hour)
	recs, err := f.Append(0, Draft{Type: "a", TS: far}, Draft{Type: "b"}, Draft{Type: "c", TS: far.Add(time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range recs {
		if r.Run != testRun || r.Epoch != 7 || r.V != Version {
			t.Errorf("record %d: run %q epoch %d v %d", i, r.Run, r.Epoch, r.V)
		}
		if want := fmt.Sprintf("evt_%026d", i+1); r.ID != want {
			t.Errorf("record %d: ID %q, want %q from Options.NewID", i, r.ID, want)
		}
	}
	if !recs[0].TS.Equal(far) {
		t.Errorf("an explicit TS was changed: %v", recs[0].TS)
	}
	// Options.Now is an hour behind the first record, so the second record,
	// which asks for "now", is raised to the one before it.
	if !recs[1].TS.Equal(far) {
		t.Errorf("a record from a clock that is behind has TS %v, want the previous record's %v", recs[1].TS, far)
	}
	if !recs[2].TS.Equal(far.Add(time.Second)) {
		t.Errorf("third TS = %v", recs[2].TS)
	}
}

func TestOpenDefaultsIDAndClock(t *testing.T) {
	f := openFile(t, journalPath(t), Options{Run: testRun, Root: testRoot, Epoch: 1, NoSync: true, Create: true})
	before := time.Now().Add(-time.Millisecond)
	recs, err := f.Append(0, Draft{Type: "x"})
	if err != nil {
		t.Fatal(err)
	}
	after := time.Now().Add(time.Millisecond)

	prefix, idTime, err := id.Parse(recs[0].ID)
	if err != nil || prefix != "evt" {
		t.Errorf("ID %q: prefix %q, err %v; want an evt_ ID", recs[0].ID, prefix, err)
	}
	if idTime.Before(before.Truncate(time.Millisecond)) || idTime.After(after) {
		t.Errorf("ID time %v is outside [%v, %v]", idTime, before, after)
	}
	if recs[0].TS.Before(before.Truncate(time.Microsecond)) || recs[0].TS.After(after) {
		t.Errorf("TS %v is outside [%v, %v]", recs[0].TS, before, after)
	}
}

func TestAppendLedgerJournal(t *testing.T) {
	path := journalPath(t)
	opt := testOptions()
	opt.Run, opt.Root = "", ZeroHash
	f := openFile(t, path, opt)
	recs, err := f.Append(0, Draft{Type: "daemon.started"}, Draft{Type: "daemon.stopping"})
	if err != nil {
		t.Fatal(err)
	}
	if recs[0].Prev != ZeroHash || recs[0].Run != "" || bytes.Contains(recs[0].Raw, []byte(`"run"`)) {
		t.Errorf("ledger record is not run-less and rooted at zeros: %s", recs[0].Raw)
	}
	got, _ := readAll(t, path, ZeroHash)
	if !sameRecords(got, recs) {
		t.Errorf("ledger read back differs")
	}
}

func TestAppendWithTheWrongExpectIsAConflict(t *testing.T) {
	writes := countWrites(t)
	path := journalPath(t)
	f := openFile(t, path, testOptions())
	appendN(t, f, 3)
	before := fileBytes(t, path)
	head := f.Head()
	*writes = 0

	for _, expect := range []uint64{0, 2, 4, 99} {
		recs, err := f.Append(expect, draftSeq(2)...)
		if !errors.Is(err, ErrConflict) {
			t.Errorf("Append(expect %d) = %v, want ErrConflict", expect, err)
		}
		if recs != nil {
			t.Errorf("Append(expect %d) returned records", expect)
		}
	}
	if *writes != 0 || !bytes.Equal(fileBytes(t, path), before) {
		t.Errorf("a conflicting Append wrote (%d writes, file changed: %v)", *writes, !bytes.Equal(fileBytes(t, path), before))
	}
	if got := f.Head(); !headsEqual(got, head) {
		t.Errorf("Head moved to %+v", got)
	}
	if _, err := f.Append(3, draftSeq(1)...); err != nil {
		t.Errorf("Append with the right expect after conflicts: %v", err)
	}
}

func TestAppendEmptyBatchWritesNothing(t *testing.T) {
	writes := countWrites(t)
	path := journalPath(t)
	f := openFile(t, path, testOptions())
	appendN(t, f, 2)
	before := fileBytes(t, path)
	*writes = 0

	recs, err := f.Append(2)
	if err != nil || recs != nil {
		t.Errorf("Append(2) with no drafts = %v, %v; want nil, nil", recs, err)
	}
	if *writes != 0 || !bytes.Equal(fileBytes(t, path), before) {
		t.Errorf("an empty batch wrote")
	}
	// A caller whose picture of the journal is stale is told so even when it
	// has nothing to append.
	if _, err := f.Append(1); !errors.Is(err, ErrConflict) {
		t.Errorf("empty batch with a stale expect = %v, want ErrConflict", err)
	}
}

// A batch is built in full before anything is written, so a draft that cannot
// be built means nothing of the batch reaches the file.
func TestAppendRejectsABadBatchWhole(t *testing.T) {
	writes := countWrites(t)
	path := journalPath(t)
	f := openFile(t, path, testOptions())
	appendN(t, f, 1)
	before := fileBytes(t, path)
	*writes = 0

	tooBig := Draft{Type: "big", Data: strings.Repeat("x", MaxRecord)}
	for name, bad := range map[string]Draft{
		"unmarshalable": {Type: "bad", Data: make(chan int)},
		"too large":     tooBig,
	} {
		_, err := f.Append(1, Draft{Type: "fine"}, bad, Draft{Type: "also fine"})
		if err == nil {
			t.Errorf("%s: Append succeeded", name)
		}
		if errors.Is(err, ErrFailed) {
			t.Errorf("%s: a draft that cannot be built failed the file: %v", name, err)
		}
	}
	if _, err := f.Append(1, tooBig); !errors.Is(err, ErrTooLarge) {
		t.Errorf("oversize draft = %v, want ErrTooLarge", err)
	}
	if *writes != 0 || !bytes.Equal(fileBytes(t, path), before) {
		t.Errorf("part of a bad batch was written")
	}
	if f.Head().Seq != 1 {
		t.Errorf("Head moved to %d", f.Head().Seq)
	}
	if _, err := f.Append(1, draftSeq(1)...); err != nil {
		t.Errorf("Append after rejected batches: %v", err)
	}
}

func TestENOSPCFailsTheFileClosed(t *testing.T) {
	var calls int
	var fail bool
	hookWrite(t, func(f *os.File, b []byte) (int, error) {
		if fail {
			calls++
			return 0, syscall.ENOSPC
		}
		return f.Write(b)
	})
	path := journalPath(t)
	f := openFile(t, path, testOptions())
	appendN(t, f, 2)
	before := fileBytes(t, path)
	head := f.Head()

	fail = true
	recs, err := f.Append(2, draftSeq(1)...)
	if !errors.Is(err, ErrFailed) || !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("Append on ENOSPC = %v, want ErrFailed wrapping ENOSPC", err)
	}
	if recs != nil {
		t.Errorf("a failed Append returned records")
	}
	fail = false // the disk has room again; the file must still refuse
	for range 3 {
		if _, err := f.Append(2, draftSeq(1)...); !errors.Is(err, ErrFailed) {
			t.Errorf("later Append = %v, want ErrFailed", err)
		}
	}
	if calls != 1 {
		t.Errorf("the write was tried %d times, want once and never retried", calls)
	}
	if !bytes.Equal(fileBytes(t, path), before) {
		t.Errorf("the file changed")
	}
	if got := f.Head(); !headsEqual(got, head) {
		t.Errorf("Head moved to %+v after a failed write", got)
	}
	if err := f.Seal(); !errors.Is(err, ErrFailed) {
		t.Errorf("Seal on a failed file = %v, want ErrFailed", err)
	}
	if f.Sealed() {
		t.Errorf("a failed file was sealed")
	}

	// Reopening is how a failed journal comes back.
	f.Close()
	g := openFile(t, path, testOptions())
	if g.Head().Seq != 2 {
		t.Errorf("reopened Head = %d, want 2", g.Head().Seq)
	}
	appendN(t, g, 1)
}

// A write that stops part way leaves its bytes where they are: Append does not
// truncate, because it does not know what else reached the disk. The next
// Open finds the torn tail, and the part of the batch that is whole survives.
func TestShortWriteFailsClosedAndReopenRepairs(t *testing.T) {
	var cutAt int
	var sent []byte
	var shortWrites int
	var armed bool
	hookWrite(t, func(f *os.File, b []byte) (int, error) {
		if !armed {
			return f.Write(b)
		}
		shortWrites++
		sent = bytes.Clone(b)
		first := bytes.IndexByte(b, '\n') + 1
		second := first + bytes.IndexByte(b[first:], '\n') + 1
		cutAt = first + (second-first)/2 // the first frame whole, the second half written
		n, err := f.Write(b[:cutAt])
		if err != nil {
			return n, err
		}
		return n, syscall.EIO
	})
	path := journalPath(t)
	f := openFile(t, path, testOptions())
	appendN(t, f, 2)
	base := fileBytes(t, path)

	armed = true
	_, err := f.Append(2, draftSeq(3)...)
	if !errors.Is(err, ErrFailed) || !errors.Is(err, syscall.EIO) {
		t.Fatalf("Append with a short write = %v, want ErrFailed wrapping EIO", err)
	}
	armed = false
	if _, err := f.Append(2, draftSeq(1)...); !errors.Is(err, ErrFailed) {
		t.Errorf("later Append = %v, want ErrFailed", err)
	}
	if shortWrites != 1 {
		t.Errorf("write attempted %d times", shortWrites)
	}
	if f.Head().Seq != 2 {
		t.Errorf("Head moved to %d", f.Head().Seq)
	}
	wantFile := append(bytes.Clone(base), sent[:cutAt]...)
	if got := fileBytes(t, path); !bytes.Equal(got, wantFile) {
		t.Fatalf("file holds %d bytes, want the %d that were written (nothing truncated)", len(got), len(wantFile))
	}
	f.Close()

	g, repair, err := Open(path, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	first := bytes.IndexByte(sent, '\n') + 1
	if repair == nil || repair.Bytes != int64(cutAt-first) {
		t.Fatalf("repair = %+v, want %d bytes cut", repair, cutAt-first)
	}
	if g.Head().Seq != 3 {
		t.Errorf("Head after repair = %d, want 3: the first record of the batch is whole and survives", g.Head().Seq)
	}
	if got := fileBytes(t, path); !bytes.Equal(got, append(bytes.Clone(base), sent[:first]...)) {
		t.Errorf("the repaired file is not the old records plus the whole record of the batch")
	}
	if got := fileBytes(t, repair.SavedAs); !bytes.Equal(got, sent[first:cutAt]) {
		t.Errorf("the torn file does not hold the cut bytes")
	}
	appendN(t, g, 1)
	if got, rep := readAll(t, path, testRoot); len(got) != 4 || rep.Records != 4 {
		t.Errorf("after repair and an append the journal has %d records, want 4", len(got))
	}
}

// A write that returns fewer bytes than it was given and no error is still a
// failure.
func TestShortWriteWithoutAnErrorStillFails(t *testing.T) {
	hookWrite(t, func(f *os.File, b []byte) (int, error) { return f.Write(b[:len(b)/2]) })
	f := openFile(t, journalPath(t), testOptions())
	_, err := f.Append(0, draftSeq(1)...)
	if !errors.Is(err, ErrFailed) || !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("Append = %v, want ErrFailed wrapping io.ErrShortWrite", err)
	}
	if _, err := f.Append(0, draftSeq(1)...); !errors.Is(err, ErrFailed) {
		t.Errorf("later Append = %v, want ErrFailed", err)
	}
}

// After a failed fsync the kernel may have dropped what it could not write, so
// the file refuses everything afterwards. The bytes are in the file, though
// unacknowledged, and the next Open reads them as the records they are.
func TestSyncFailureFailsTheFileClosed(t *testing.T) {
	var fail bool
	var syncs int
	hookSync(t, func(f *os.File) error {
		if fail {
			syncs++
			return syscall.EIO
		}
		return f.Sync()
	})
	path := journalPath(t)
	opt := testOptions()
	opt.NoSync = false
	f := openFile(t, path, opt)
	appendN(t, f, 1)

	fail = true
	if _, err := f.Append(1, draftSeq(1)...); !errors.Is(err, ErrFailed) || !errors.Is(err, syscall.EIO) {
		t.Fatalf("Append with a failing fsync = %v, want ErrFailed wrapping EIO", err)
	}
	fail = false
	if _, err := f.Append(1, draftSeq(1)...); !errors.Is(err, ErrFailed) {
		t.Errorf("later Append = %v, want ErrFailed", err)
	}
	if syncs != 1 {
		t.Errorf("fsync attempted %d times, want once and never retried", syncs)
	}
	if f.Head().Seq != 1 {
		t.Errorf("Head advanced to %d for a batch that was never acknowledged", f.Head().Seq)
	}
	f.Close()

	g := openFile(t, path, opt)
	if g.Head().Seq != 2 {
		t.Errorf("reopened Head = %d, want 2: the bytes were written", g.Head().Seq)
	}
}

func TestNoSyncSkipsFsyncAndSyncComesAfterTheWrite(t *testing.T) {
	var events []string
	hookWrite(t, func(f *os.File, b []byte) (int, error) {
		events = append(events, "write")
		return f.Write(b)
	})
	hookSync(t, func(f *os.File) error {
		events = append(events, "sync:"+filepath.Base(f.Name()))
		return f.Sync()
	})

	path := journalPath(t)
	opt := testOptions()
	opt.NoSync = true
	f := openFile(t, path, opt)
	appendN(t, f, 2)
	if !reflect.DeepEqual(events, []string{"write", "write"}) {
		t.Errorf("NoSync: events = %v, want two writes and no fsync", events)
	}

	events = nil
	opt.NoSync = false
	g := openFile(t, journalPath(t), opt)
	events = nil // creating the file also syncs its directory
	appendN(t, g, 2)
	want := []string{"write", "sync:events.log", "write", "sync:events.log"}
	if !reflect.DeepEqual(events, want) {
		t.Errorf("events = %v, want %v", events, want)
	}
}

func TestFailpointHooksRunInOrder(t *testing.T) {
	var events []string
	mark := func(s string) func() {
		return func() { events = append(events, s) }
	}
	origB, origA, origS := testHookBeforeWrite, testHookAfterWrite, testHookAfterSync
	t.Cleanup(func() { testHookBeforeWrite, testHookAfterWrite, testHookAfterSync = origB, origA, origS })
	hookWrite(t, func(f *os.File, b []byte) (int, error) {
		events = append(events, "write")
		return f.Write(b)
	})
	hookSync(t, func(f *os.File) error {
		events = append(events, "sync")
		return f.Sync()
	})

	opt := testOptions()
	opt.NoSync = false
	f := openFile(t, journalPath(t), opt)
	appendN(t, f, 1) // no hooks yet
	events = nil
	testHookBeforeWrite, testHookAfterWrite, testHookAfterSync = mark("before-write"), mark("after-write"), mark("after-sync")

	appendN(t, f, 1)
	want := []string{"before-write", "write", "after-write", "sync", "after-sync"}
	if !reflect.DeepEqual(events, want) {
		t.Errorf("events = %v, want %v", events, want)
	}

	// The points are still reached when fsync is skipped, so that a crash test
	// written against them behaves the same either way.
	events = nil
	g := openFile(t, journalPath(t), testOptions())
	appendN(t, g, 1)
	want = []string{"before-write", "write", "after-write", "after-sync"}
	if !reflect.DeepEqual(events, want) {
		t.Errorf("NoSync events = %v, want %v", events, want)
	}
}

// A panic in the middle of an append, as a crash test's hook raises, leaves
// the bytes written and the head behind. The file must not stay locked, and
// must not carry on from that head: it fails closed.
func TestAPanicMidAppendFailsTheFileClosed(t *testing.T) {
	origA := testHookAfterWrite
	t.Cleanup(func() { testHookAfterWrite = origA })
	path := journalPath(t)
	f := openFile(t, path, testOptions())
	appendN(t, f, 1)
	testHookAfterWrite = func() { panic("crash") }
	func() {
		defer func() { recover() }()
		f.Append(1, draftSeq(1)...)
	}()
	testHookAfterWrite = nil

	done := make(chan error, 1)
	go func() {
		_, err := f.Append(1, draftSeq(1)...)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrFailed) {
			t.Errorf("Append after a panic = %v, want ErrFailed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("File is still locked after a hook panicked")
	}
	if f.Head().Seq != 1 {
		t.Errorf("Head = %d: it must not claim a batch whose append never finished", f.Head().Seq)
	}
	f.Close()
	if g := openFile(t, path, testOptions()); g.Head().Seq != 2 {
		t.Errorf("reopened Head = %d, want 2: the bytes were written before the panic", g.Head().Seq)
	}
}

func TestSealMakesTheFileReadOnly(t *testing.T) {
	var events []string
	hookSync(t, func(f *os.File) error {
		events = append(events, fmt.Sprintf("sync mode=%v", mustStat(t, f.Name()).Mode().Perm()))
		return f.Sync()
	})
	path := journalPath(t)
	opt := testOptions()
	opt.NoSync = false
	f := openFile(t, path, opt)
	recs := appendN(t, f, 3)
	before := fileBytes(t, path)
	events = nil

	if f.Sealed() {
		t.Fatal("a new file is sealed")
	}
	if err := f.Seal(); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0] != "sync mode=-rw-------" {
		t.Errorf("Seal syncs = %v, want one fsync made while the file was still writable", events)
	}
	if got := mustStat(t, path).Mode().Perm(); got != 0o444 {
		t.Errorf("mode after Seal = %v, want 0444", got)
	}
	if !f.Sealed() {
		t.Error("Sealed() = false after Seal")
	}
	if err := f.Seal(); err != nil {
		t.Errorf("a second Seal = %v, want nil", err)
	}
	writes := countWrites(t)
	if _, err := f.Append(3, draftSeq(1)...); !errors.Is(err, ErrSealed) {
		t.Errorf("Append after Seal = %v, want ErrSealed", err)
	}
	if _, err := f.Append(99, draftSeq(1)...); !errors.Is(err, ErrSealed) {
		t.Errorf("Append with a stale expect after Seal = %v, want ErrSealed", err)
	}
	if *writes != 0 || !bytes.Equal(fileBytes(t, path), before) {
		t.Errorf("a sealed file was written")
	}
	if got := f.Head(); !headsEqual(got, recs[2].Head()) {
		t.Errorf("Head = %+v", got)
	}
	f.Close()

	g, repair, err := Open(path, testOptions())
	if err != nil || repair != nil {
		t.Fatalf("reopening a sealed file: %v, %+v", err, repair)
	}
	defer g.Close()
	if !g.Sealed() {
		t.Error("reopened file is not Sealed()")
	}
	if got := g.Head(); !headsEqual(got, recs[2].Head()) {
		t.Errorf("reopened Head = %+v, want %+v", got, recs[2].Head())
	}
	if _, err := g.Append(3, draftSeq(1)...); !errors.Is(err, ErrSealed) {
		t.Errorf("Append to a reopened sealed file = %v, want ErrSealed", err)
	}
	if err := g.Seal(); err != nil {
		t.Errorf("Seal of an already sealed file = %v, want nil", err)
	}
	if got := mustStat(t, path).Mode().Perm(); got != 0o444 {
		t.Errorf("mode = %v after reopening", got)
	}
}

func TestSealFsyncFailureFailsTheFileAndLeavesItWritable(t *testing.T) {
	path := journalPath(t)
	opt := testOptions()
	opt.NoSync = false
	f := openFile(t, path, opt)
	appendN(t, f, 1)
	hookSync(t, func(*os.File) error { return syscall.EIO })

	if err := f.Seal(); !errors.Is(err, ErrFailed) || !errors.Is(err, syscall.EIO) {
		t.Fatalf("Seal with a failing fsync = %v, want ErrFailed wrapping EIO", err)
	}
	if f.Sealed() {
		t.Error("Sealed() after a failed Seal")
	}
	if got := mustStat(t, path).Mode().Perm(); got != 0o600 {
		t.Errorf("mode = %v, want 0600: nothing may be sealed on a failed fsync", got)
	}
	if _, err := f.Append(1, draftSeq(1)...); !errors.Is(err, ErrFailed) {
		t.Errorf("Append after a failed Seal = %v, want ErrFailed", err)
	}
}

func TestSealSkipsFsyncUnderNoSync(t *testing.T) {
	var syncs int
	hookSync(t, func(f *os.File) error { syncs++; return f.Sync() })
	f := openFile(t, journalPath(t), testOptions())
	appendN(t, f, 1)
	if err := f.Seal(); err != nil {
		t.Fatal(err)
	}
	if syncs != 0 {
		t.Errorf("Seal fsynced %d times under NoSync", syncs)
	}
}

func TestClosedFileRefuses(t *testing.T) {
	path := journalPath(t)
	f := openFile(t, path, testOptions())
	recs := appendN(t, f, 2)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Errorf("second Close = %v, want nil", err)
	}
	if _, err := f.Append(2, draftSeq(1)...); !errors.Is(err, os.ErrClosed) {
		t.Errorf("Append after Close = %v, want os.ErrClosed", err)
	}
	if err := f.Seal(); !errors.Is(err, os.ErrClosed) {
		t.Errorf("Seal after Close = %v, want os.ErrClosed", err)
	}
	if got := f.Head(); !headsEqual(got, recs[1].Head()) {
		t.Errorf("Head after Close = %+v", got)
	}
}

// The mutex makes concurrent use safe; each caller sees conflicts for the
// batches the others got in first and retries on the new head.
func TestConcurrentAppendsAreSerialised(t *testing.T) {
	path := journalPath(t)
	f := openFile(t, path, testOptions())
	const workers, each = 8, 40
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				for {
					_, err := f.Append(f.Head().Seq, Draft{Type: "t", Data: map[string]int{"w": w, "i": i}})
					if errors.Is(err, ErrConflict) {
						continue
					}
					if err != nil {
						t.Errorf("worker %d: %v", w, err)
						return
					}
					break
				}
			}
		}()
	}
	wg.Wait()

	got, rep := readAll(t, path, testRoot)
	if len(got) != workers*each || rep.Records != workers*each || len(rep.Pending) != 0 {
		t.Errorf("journal has %d records (report %+v), want %d", len(got), rep, workers*each)
	}
	if f.Head().Seq != workers*each {
		t.Errorf("Head = %d", f.Head().Seq)
	}
}

// Open checks that the epoch a file will stamp is not lower than the last
// record's; Append guards the same invariant, because a record with a lower
// epoch would make the whole journal fail Scan.
func TestAppendEnforcesEpochFencing(t *testing.T) {
	writes := countWrites(t)
	path := journalPath(t)
	f := openFile(t, path, testOptions())
	appendN(t, f, 1)
	before := fileBytes(t, path)
	*writes = 0

	f.mu.Lock()
	f.head.Epoch = f.epoch + 1 // a record from a newer daemon got in somehow
	f.mu.Unlock()
	if _, err := f.Append(1, draftSeq(1)...); !errors.Is(err, ErrConflict) {
		t.Errorf("Append with a stale epoch = %v, want ErrConflict", err)
	}
	if *writes != 0 || !bytes.Equal(fileBytes(t, path), before) {
		t.Error("a record below the head's epoch was written")
	}
}

func mustStat(t testing.TB, path string) os.FileInfo {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi
}

// A file whose size is not the one the File tracks has had another writer:
// Append writes nothing and reports a conflict.
func TestAppendRefusesAFileThatChangedSize(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, path string)
	}{
		{"grown", func(t *testing.T, path string) {
			w, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			if _, err := w.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
		}},
		{"shrunk", func(t *testing.T, path string) {
			if err := os.Truncate(path, mustStat(t, path).Size()-1); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := journalPath(t)
			f := openFile(t, path, testOptions())
			appendN(t, f, 2)
			tc.change(t, path)
			before := fileBytes(t, path)
			writes := countWrites(t)
			for range 2 {
				_, err := f.Append(2, draftSeq(1)...)
				if !errors.Is(err, ErrConflict) {
					t.Fatalf("Append after another writer = %v, want ErrConflict", err)
				}
			}
			if *writes != 0 {
				t.Errorf("Append wrote %d times", *writes)
			}
			if !bytes.Equal(fileBytes(t, path), before) {
				t.Errorf("the file changed")
			}
			if f.Head().Seq != 2 {
				t.Errorf("Head moved to %d", f.Head().Seq)
			}
		})
	}
}

// The size Append tracks follows its own writes and a repair.
func TestAppendTracksItsOwnSize(t *testing.T) {
	path := journalPath(t)
	f := openFile(t, path, testOptions())
	appendN(t, f, 3)
	if _, err := f.Append(3, draftSeq(4)...); err != nil {
		t.Fatal(err)
	}
	f.Close()
	writeBytes(t, path, append(fileBytes(t, path), `0123`...))
	g, repair, err := Open(path, testOptions())
	if err != nil || repair == nil {
		t.Fatalf("Open = %v, %v; want a repair", repair, err)
	}
	defer g.Close()
	appendN(t, g, 2)
}
