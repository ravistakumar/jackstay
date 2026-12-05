package journal

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// frameStarts returns the offset at which each of recs' frames starts in a
// journal made of exactly those frames, followed by the journal's length.
func frameStarts(recs []Record) []int {
	out := make([]int, 0, len(recs)+1)
	off := 0
	for _, r := range recs {
		out = append(out, off)
		off += len(Frame(r))
	}
	return append(out, off)
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func dirEntries(t testing.TB, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestOpenCreatesAMissingFile(t *testing.T) {
	path := journalPath(t)
	f, repair, err := Open(path, testOptions())
	if err != nil || repair != nil {
		t.Fatalf("Open = %v, %+v", err, repair)
	}
	defer f.Close()
	if got := mustStat(t, path).Mode().Perm(); got != 0o600 {
		t.Errorf("a created file has mode %v, want 0600", got)
	}
	if got := f.Head(); got.Seq != 0 || got.Hash != testRoot {
		t.Errorf("Head of a new journal = %+v, want seq 0 and the root", got)
	}
	if f.Sealed() {
		t.Error("a new file is sealed")
	}
}

func TestOpenWithoutCreateNeedsTheFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events.log")
	opt := testOptions()
	opt.Create = false
	f, repair, err := Open(path, opt)
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Open of a missing file = %v, want an error matching os.ErrNotExist", err)
	}
	if f != nil || repair != nil {
		t.Errorf("Open returned %v, %v with its error", f, repair)
	}
	if names := dirEntries(t, dir); len(names) != 0 {
		t.Errorf("Open without Create made %v", names)
	}
}

func TestOpenLeavesAGoodFileAlone(t *testing.T) {
	path, data, recs := writeJournal(t, 6)
	f, repair, err := Open(path, testOptions()) // Create is set: the file exists, so nothing is created or cut
	if err != nil || repair != nil {
		t.Fatalf("Open = %v, %+v", err, repair)
	}
	defer f.Close()
	if got := f.Head(); !headsEqual(got, recs[5].Head()) {
		t.Errorf("Head = %+v, want %+v", got, recs[5].Head())
	}
	if !bytes.Equal(fileBytes(t, path), data) {
		t.Error("Open changed a good file")
	}
	if names := dirEntries(t, filepath.Dir(path)); len(names) != 1 {
		t.Errorf("directory holds %v", names)
	}
}

func TestOpenAnEmptyFile(t *testing.T) {
	path := journalPath(t)
	writeBytes(t, path, nil)
	f := openFile(t, path, testOptions())
	if got := f.Head(); got.Seq != 0 || got.Hash != testRoot {
		t.Errorf("Head = %+v", got)
	}
	appendN(t, f, 1)
}

func TestOpenRefusesAnythingButARegularFile(t *testing.T) {
	dir := t.TempDir()
	opt := testOptions()
	opt.Create = false
	if f, _, err := Open(dir, opt); err == nil {
		f.Close()
		t.Error("Open of a directory succeeded")
	}
}

// Cutting the file anywhere inside the last record is what a crash during its
// write looks like. Whatever the cut, Open brings back the records before it,
// keeps the cut bytes aside, and the chain carries on from there.
func TestOpenRepairsATornTailAtEveryOffset(t *testing.T) {
	const n = 4
	_, data, recs := writeJournal(t, n)
	starts := frameStarts(recs)
	if starts[n] != len(data) {
		t.Fatalf("setup: frames add up to %d bytes, file has %d", starts[n], len(data))
	}
	lastStart, lastLen := starts[n-1], len(Frame(recs[n-1]))

	for kept := 0; kept < lastLen; kept++ {
		t.Run(fmt.Sprintf("keep %d of %d bytes", kept, lastLen), func(t *testing.T) {
			path := journalPath(t)
			writeBytes(t, path, data[:lastStart+kept])
			cut := data[lastStart : lastStart+kept]

			f, repair, err := Open(path, testOptions())
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer f.Close()

			if kept == 0 {
				if repair != nil {
					t.Errorf("a file cut on a record boundary was repaired: %+v", repair)
				}
				if len(tornFiles(t, path)) != 0 {
					t.Error("a torn file was made for nothing")
				}
			} else {
				if repair == nil {
					t.Fatal("Open of a torn file reported no repair")
				}
				if repair.Bytes != int64(kept) || repair.SHA256 != sha256Hex(cut) {
					t.Errorf("Repair = {Bytes: %d, SHA256: %s}, want %d bytes with digest %s", repair.Bytes, repair.SHA256, kept, sha256Hex(cut))
				}
				torn := tornFiles(t, path)
				if len(torn) != 1 || torn[0] != repair.SavedAs {
					t.Fatalf("torn files = %v, Repair.SavedAs = %q", torn, repair.SavedAs)
				}
				if !strings.HasPrefix(filepath.Base(repair.SavedAs), "events.log.torn-") {
					t.Errorf("SavedAs = %q, want <path>.torn-<unixnano>", repair.SavedAs)
				}
				if got := fileBytes(t, repair.SavedAs); !bytes.Equal(got, cut) {
					t.Errorf("torn file holds %d bytes, want exactly the %d that were cut", len(got), kept)
				}
				if got := mustStat(t, repair.SavedAs).Mode().Perm(); got != 0o600 {
					t.Errorf("torn file mode = %v, want 0600", got)
				}
			}

			if got := f.Head(); !headsEqual(got, recs[n-2].Head()) {
				t.Errorf("Head = %+v, want that of record %d: %+v", got, n-1, recs[n-2].Head())
			}
			if got := fileBytes(t, path); !bytes.Equal(got, data[:lastStart]) {
				t.Errorf("repaired file is %d bytes, want the %d before the last record", len(got), lastStart)
			}

			next, err := f.Append(uint64(n-1), Draft{Type: "after.repair", Data: map[string]int{"kept": kept}})
			if err != nil {
				t.Fatalf("Append after repair: %v", err)
			}
			if next[0].Seq != n || next[0].Prev != recs[n-2].Hash {
				t.Errorf("the next record has seq %d prev %s, want seq %d following record %d", next[0].Seq, next[0].Prev, n, n-1)
			}
			got, rep := readAll(t, path, testRoot)
			if len(got) != n || rep.Records != n || len(rep.Pending) != 0 {
				t.Fatalf("chain after repair: %d records, report %+v", len(got), rep)
			}
			if !sameRecords(got[:n-1], recs[:n-1]) || !bytes.Equal(got[n-1].Raw, next[0].Raw) {
				t.Error("records after repair are not the old ones plus the new one")
			}
		})
	}
}

// With fsync on, Open makes the cut bytes durable before it cuts anything:
// the torn file, then its directory entry, and only then the truncated file.
func TestOpenRepairSyncsInOrder(t *testing.T) {
	_, data, recs := writeJournal(t, 3)
	path := journalPath(t)
	writeBytes(t, path, data[:len(data)-5])
	var synced []string
	hookSync(t, func(f *os.File) error {
		synced = append(synced, f.Name())
		return f.Sync()
	})

	opt := testOptions()
	opt.NoSync = false
	f, repair, err := Open(path, opt)
	if err != nil || repair == nil {
		t.Fatalf("Open = %v, %+v", err, repair)
	}
	defer f.Close()
	want := []string{repair.SavedAs, filepath.Dir(path), path}
	if fmt.Sprint(synced) != fmt.Sprint(want) {
		t.Errorf("fsyncs = %v, want torn file, directory, file: %v", synced, want)
	}
	if f.Head().Seq != uint64(len(recs)-1) {
		t.Errorf("Head = %d", f.Head().Seq)
	}
}

func TestOpenSyncsTheDirectoryOfAFileItCreates(t *testing.T) {
	var synced []string
	hookSync(t, func(f *os.File) error {
		synced = append(synced, f.Name())
		return f.Sync()
	})
	path := journalPath(t)
	opt := testOptions()
	opt.NoSync = false
	f := openFile(t, path, opt)
	if want := []string{filepath.Dir(path)}; fmt.Sprint(synced) != fmt.Sprint(want) {
		t.Errorf("fsyncs on create = %v, want %v", synced, want)
	}
	synced = nil
	f.Close()

	// A previous Open may have created the file and failed before its
	// directory was synced, so an empty file gets the directory synced again.
	g := openFile(t, path, opt)
	if want := []string{filepath.Dir(path)}; fmt.Sprint(synced) != fmt.Sprint(want) {
		t.Errorf("fsyncs on opening an existing empty file = %v, want %v", synced, want)
	}
	appendN(t, g, 1)
	g.Close()
	synced = nil
	openFile(t, path, opt)
	if len(synced) != 0 {
		t.Errorf("opening an existing, clean, non-empty file fsynced %v", synced)
	}
}

// If the cut bytes cannot be set aside, nothing is cut.
func TestOpenDoesNotCutWhatItCannotSaveAside(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write into a read-only directory")
	}
	_, data, _ := writeJournal(t, 3)
	dir := t.TempDir()
	path := filepath.Join(dir, "events.log")
	torn := data[:len(data)-7]
	writeBytes(t, path, torn)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })

	f, repair, err := Open(path, testOptions())
	if err == nil {
		f.Close()
		t.Fatalf("Open succeeded (repair %+v) though the torn bytes could not be saved", repair)
	}
	if !bytes.Equal(fileBytes(t, path), torn) {
		t.Error("the file was modified")
	}
	if names := dirEntries(t, dir); len(names) != 1 {
		t.Errorf("directory holds %v", names)
	}
}

// Damage that is not a torn tail is never repaired: Open says which record is
// bad and leaves every byte as it found it.
func TestOpenRefusesDamageInTheMiddle(t *testing.T) {
	const n = 10
	_, data, recs := writeJournal(t, n)
	starts := frameStarts(recs)

	for _, bad := range []int{1, 3, 9, 10} { // seq of the damaged record
		for name, at := range map[string]int{
			"hash":    0,
			"json":    65 + 10,
			"last":    len(Frame(recs[bad-1])) - 2,
			"newline": len(Frame(recs[bad-1])) - 1, // a record without its line feed runs into the next
		} {
			if bad == n && name == "newline" {
				continue // the last record without its line feed is a torn tail, not damage
			}
			t.Run(fmt.Sprintf("seq %d %s", bad, name), func(t *testing.T) {
				damaged := bytes.Clone(data)
				damaged[starts[bad-1]+at] ^= 0x01
				path := journalPath(t)
				writeBytes(t, path, damaged)

				f, repair, err := Open(path, testOptions())
				if err == nil {
					f.Close()
					t.Fatalf("Open succeeded (repair %+v)", repair)
				}
				var ce *CorruptError
				if !errors.Is(err, ErrCorrupt) || !errors.As(err, &ce) {
					t.Fatalf("Open = %v, want a *CorruptError matching ErrCorrupt", err)
				}
				if ce.Seq != uint64(bad) || ce.Offset != int64(starts[bad-1]) {
					t.Errorf("CorruptError{Seq: %d, Offset: %d}, want seq %d at offset %d", ce.Seq, ce.Offset, bad, starts[bad-1])
				}
				if f != nil || repair != nil {
					t.Errorf("Open returned %v, %v with its error", f, repair)
				}
				if !bytes.Equal(fileBytes(t, path), damaged) {
					t.Error("Open modified a corrupt file")
				}
				if names := dirEntries(t, filepath.Dir(path)); len(names) != 1 {
					t.Errorf("directory holds %v, want only the journal", names)
				}
			})
		}
	}
}

// A last line that has its line feed but is not a record is damage, not a
// torn write, and so is a tail with no line feed that is longer than any
// record can be.
func TestOpenRefusesTailsThatAreNotTorn(t *testing.T) {
	_, data, recs := writeJournal(t, 3)
	last := frameStarts(recs)[3]
	tests := []struct {
		name string
		tail []byte
	}{
		{"garbage line", []byte("not a record at all\n")},
		{"blank line", []byte("\n")},
		{"torn frame followed by a line feed", append(Frame(recs[0])[:40:40], '\n')},
		{"more data after a torn frame", append(Frame(recs[0])[:40:40], []byte("\nmore\n")...)},
		{"endless line", bytes.Repeat([]byte{'a'}, maxFrame+10)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := journalPath(t)
			damaged := append(bytes.Clone(data), tt.tail...)
			writeBytes(t, path, damaged)

			_, _, err := Open(path, testOptions())
			var ce *CorruptError
			if !errors.Is(err, ErrCorrupt) || !errors.As(err, &ce) {
				t.Fatalf("Open = %v, want a *CorruptError", err)
			}
			if ce.Seq != 4 || ce.Offset != int64(last) {
				t.Errorf("CorruptError{Seq: %d, Offset: %d}, want seq 4 at offset %d", ce.Seq, ce.Offset, last)
			}
			if !bytes.Equal(fileBytes(t, path), damaged) {
				t.Error("Open modified the file")
			}
			if len(tornFiles(t, path)) != 0 {
				t.Error("a torn file was made")
			}
		})
	}
}

func TestOpenRequiresARoot(t *testing.T) {
	dir := t.TempDir()
	for _, root := range []string{"", "abc", strings.ToUpper(testRoot), testRoot + "0", "g" + testRoot[1:]} {
		opt := testOptions()
		opt.Root = root
		path := filepath.Join(dir, "events.log")
		f, _, err := Open(path, opt)
		if err == nil {
			f.Close()
			t.Errorf("Open with Root %q succeeded", root)
		}
		if names := dirEntries(t, dir); len(names) != 0 {
			t.Fatalf("a refused Open created %v", names)
		}
	}
}

func TestOpenChecksTheRoot(t *testing.T) {
	path, data, _ := writeJournal(t, 3)
	opt := testOptions()
	opt.Root = hashOf("some other run's genesis")
	_, _, err := Open(path, opt)
	var ce *CorruptError
	if !errors.As(err, &ce) || ce.Seq != 1 || ce.Offset != 0 {
		t.Fatalf("Open with the wrong root = %v, want corruption at seq 1", err)
	}
	if !bytes.Equal(fileBytes(t, path), data) {
		t.Error("the file was modified")
	}
}

// Appending with another run's name would write a record Scan rejects, and
// poison the journal; Open refuses before that can happen.
func TestOpenChecksTheRun(t *testing.T) {
	path, data, _ := writeJournal(t, 3)
	for _, run := range []string{"", "run_01kf3x7q9p2m4n6r8s0t1v3w5z"} {
		opt := testOptions()
		opt.Run = run
		f, _, err := Open(path, opt)
		if !errors.Is(err, ErrConflict) {
			if f != nil {
				f.Close()
			}
			t.Errorf("Open with run %q = %v, want ErrConflict", run, err)
		}
	}
	if !bytes.Equal(fileBytes(t, path), data) {
		t.Error("the file was modified")
	}
}

func TestOpenRefusesALowerEpoch(t *testing.T) {
	path := journalPath(t)
	opt := testOptions()
	opt.Epoch = 5
	f := openFile(t, path, opt)
	appendN(t, f, 3)
	f.Close()
	data := fileBytes(t, path)
	// A torn tail is no reason to touch a file that is going to be refused.
	torn := append(bytes.Clone(data), []byte("0123456789")...)
	writeBytes(t, path, torn)

	for _, epoch := range []uint64{0, 1, 4} {
		opt.Epoch = epoch
		g, repair, err := Open(path, opt)
		if !errors.Is(err, ErrConflict) {
			if g != nil {
				g.Close()
			}
			t.Fatalf("Open with epoch %d = %v, want ErrConflict", epoch, err)
		}
		if g != nil || repair != nil {
			t.Errorf("Open returned %v, %v with its error", g, repair)
		}
		if !strings.Contains(err.Error(), "epoch") {
			t.Errorf("error %q does not mention the epoch", err)
		}
		if !bytes.Equal(fileBytes(t, path), torn) || len(tornFiles(t, path)) != 0 {
			t.Fatalf("a refused Open changed the file or made a torn file")
		}
	}

	// The same epoch, or a higher one, is fine, and the records carry it. The
	// first of these Opens is the one that cuts the torn tail.
	for _, epoch := range []uint64{5, 9} {
		opt.Epoch = epoch
		g, repair, err := Open(path, opt)
		if err != nil || (repair != nil) != (epoch == 5) {
			t.Fatalf("Open with epoch %d = %v, %+v", epoch, err, repair)
		}
		recs, err := g.Append(g.Head().Seq, draftSeq(1)...)
		if err != nil || recs[0].Epoch != epoch {
			t.Errorf("Append with epoch %d = %+v, %v", epoch, recs, err)
		}
		g.Close()
	}
	got, rep := readAll(t, path, testRoot)
	if len(got) != 5 || got[3].Epoch != 5 || got[4].Epoch != 9 {
		t.Errorf("records after epoch changes: %d, report %+v", len(got), rep)
	}
}

// The state a file with no records is in: any epoch will do.
func TestOpenEpochOfAnEmptyFileIsUnconstrained(t *testing.T) {
	opt := testOptions()
	opt.Epoch = 0
	f := openFile(t, journalPath(t), opt)
	if _, err := f.Append(0, draftSeq(1)...); err != nil {
		t.Error(err)
	}
}

func TestOpenSealedFile(t *testing.T) {
	path, data, recs := writeJournal(t, 4)
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	opt := testOptions()
	opt.Epoch = 0 // appends are impossible, so the epoch cannot be wrong
	f, repair, err := Open(path, opt)
	if err != nil || repair != nil {
		t.Fatalf("Open = %v, %+v", err, repair)
	}
	defer f.Close()
	if !f.Sealed() {
		t.Error("a file with no write bit is not Sealed()")
	}
	if got := f.Head(); !headsEqual(got, recs[3].Head()) {
		t.Errorf("Head = %+v, want %+v", got, recs[3].Head())
	}
	if _, err := f.Append(4, draftSeq(1)...); !errors.Is(err, ErrSealed) {
		t.Errorf("Append = %v, want ErrSealed", err)
	}
	if !bytes.Equal(fileBytes(t, path), data) {
		t.Error("a sealed file changed")
	}
}

// A sealed file is complete by definition. One with a half-written last line
// was altered after it was sealed; Open does not cut it (it could not, and
// must not), and does not pretend it is sound.
func TestOpenSealedFileIsNeverRepaired(t *testing.T) {
	_, data, recs := writeJournal(t, 4)
	starts := frameStarts(recs)

	t.Run("torn tail", func(t *testing.T) {
		path := journalPath(t)
		damaged := data[:len(data)-9]
		writeBytes(t, path, damaged)
		os.Chmod(path, 0o444)
		_, repair, err := Open(path, testOptions())
		var ce *CorruptError
		if !errors.Is(err, ErrCorrupt) || !errors.As(err, &ce) || ce.Seq != 4 || ce.Offset != int64(starts[3]) {
			t.Fatalf("Open of a sealed, torn file = %v, want ErrCorrupt at seq 4", err)
		}
		if repair != nil || !bytes.Equal(fileBytes(t, path), damaged) || len(tornFiles(t, path)) != 0 {
			t.Error("a sealed file was repaired")
		}
	})

	t.Run("damage inside", func(t *testing.T) {
		path := journalPath(t)
		damaged := bytes.Clone(data)
		damaged[starts[1]+80] ^= 0x01
		writeBytes(t, path, damaged)
		os.Chmod(path, 0o444)
		_, _, err := Open(path, testOptions())
		var ce *CorruptError
		if !errors.Is(err, ErrCorrupt) || !errors.As(err, &ce) || ce.Seq != 2 {
			t.Fatalf("Open = %v, want ErrCorrupt at seq 2", err)
		}
		if !bytes.Equal(fileBytes(t, path), damaged) {
			t.Error("the file changed")
		}
	})
}
