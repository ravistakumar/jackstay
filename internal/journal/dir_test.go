package journal

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ravistakumar/jackstay/internal/id"
)

func dirOptions() DirOptions {
	return DirOptions{Version: "test-1", NoSync: true}
}

// openDir opens home and closes it, uncleanly, when the test ends.
func openDir(t testing.TB, home string, opt DirOptions) *Dir {
	t.Helper()
	d, err := OpenDir(home, opt)
	if err != nil {
		t.Fatalf("OpenDir: %v", err)
	}
	t.Cleanup(func() { d.Close(false) })
	return d
}

func closeDir(t testing.TB, d *Dir, clean bool) {
	t.Helper()
	if err := d.Close(clean); err != nil {
		t.Fatalf("Close(%v): %v", clean, err)
	}
}

func ledgerPath(home string) string { return filepath.Join(home, "ledger.log") }

func runPath(home, run string) string { return filepath.Join(home, "runs", run, "events.log") }

// ledgerRecords reads the whole ledger and fails unless it is sound.
func ledgerRecords(t testing.TB, home string) []Record {
	t.Helper()
	recs, rep := readAll(t, ledgerPath(home), ZeroHash)
	if len(rep.Pending) != 0 {
		t.Fatalf("the ledger has a pending tail")
	}
	return recs
}

func types(recs []Record) []string {
	var ts []string
	for _, r := range recs {
		ts = append(ts, r.Type)
	}
	return ts
}

// ofType returns the records of type typ.
func ofType(recs []Record, typ string) []Record {
	var out []Record
	for _, r := range recs {
		if r.Type == typ {
			out = append(out, r)
		}
	}
	return out
}

func dataOf(t testing.TB, r Record) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.Data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func genesisDraft() Draft {
	return Draft{
		Type:  "run.created",
		Actor: Actor{Kind: "human", Principal: "uid:501", Auth: "file-owner"},
		Cause: "cmd:" + id.New("cmd")[4:],
		Data:  map[string]any{"goal": "fix <the> bug", "workflow": "default"},
	}
}

func ledgerData() map[string]any {
	return map[string]any{"workflow_digest": hashOf("workflow"), "repo": "/src/repo", "base": "abc123"}
}

// createRun creates a run in d and returns its ID and journal.
func createRun(t testing.TB, d *Dir) (string, *File) {
	t.Helper()
	run := id.New("run")
	f, err := d.CreateRun(run, ledgerData(), genesisDraft())
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	return run, f
}

// appendTo appends n records to f.
func appendTo(t testing.TB, f *File, n int) {
	t.Helper()
	for i := range n {
		seq := f.Head().Seq
		if _, err := f.Append(seq, Draft{Type: "test.step", Actor: Actor{Kind: "system"}, Data: map[string]int{"i": i}}); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
}

func verifyClean(t testing.TB, home, run string) VerifyReport {
	t.Helper()
	rep, err := Verify(home, run)
	if err != nil || rep.Problem != "" {
		t.Fatalf("Verify = %+v, %v; want clean", rep, err)
	}
	return rep
}

func fileSum(t testing.TB, path string) string {
	s := sha256.Sum256(fileBytes(t, path))
	return hex.EncodeToString(s[:])
}

func TestOpenDirLaysOutTheDirectory(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	d := openDir(t, home, dirOptions())
	for _, p := range []string{home, filepath.Join(home, "runs"), filepath.Join(home, "blobs")} {
		info, err := os.Stat(p)
		if err != nil || !info.IsDir() {
			t.Fatalf("%s: %v", p, err)
		}
	}
	if perm := mustStat(t, home).Mode().Perm(); perm != 0o700 {
		t.Errorf("home mode = %v, want 0700", perm)
	}
	recs := ledgerRecords(t, home)
	if got := types(recs); !slices.Equal(got, []string{"daemon.started"}) {
		t.Fatalf("ledger = %v", got)
	}
	r := recs[0]
	if r.Run != "" || r.Epoch != 1 || r.Prev != ZeroHash || r.Actor != (Actor{Kind: "system", Principal: "jackstay"}) {
		t.Errorf("daemon.started envelope = %+v", r)
	}
	want := map[string]any{"epoch": 1.0, "version": "test-1", "prev_clean": false, "repaired": nil}
	if got := dataOf(t, r); !reflect.DeepEqual(got, want) {
		t.Errorf("daemon.started data = %v, want %v", got, want)
	}
	if d.Epoch() != 1 || d.Ledger().Seq != 1 || d.Ledger().Hash != r.Hash {
		t.Errorf("Epoch %d, Ledger %+v", d.Epoch(), d.Ledger())
	}

	var info LockInfo
	if err := json.Unmarshal(fileBytes(t, filepath.Join(home, "daemon.lock")), &info); err != nil {
		t.Fatal(err)
	}
	if info != (LockInfo{PID: os.Getpid(), Epoch: 1, Version: "test-1"}) {
		t.Errorf("daemon.lock says %+v", info)
	}
}

// The holder of daemon.lock says it is ready only once MarkReady is called;
// until then what the file says is not ready, and a stale "ready" left by
// the last holder is cleared the moment the lock is taken.
func TestLockInfoReady(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "daemon.lock"), []byte(`{"pid":1,"epoch":9,"version":"old","ready":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := lockDaemon(home)
	if err != nil {
		t.Fatal(err)
	}
	if _, info, _ := ProbeLock(home); info.Ready || info.PID != 0 {
		t.Errorf("just after the lock is taken, daemon.lock says %+v", info)
	}
	f.Close()

	d := openDir(t, home, dirOptions())
	if _, info, _ := ProbeLock(home); info.Ready {
		t.Errorf("before MarkReady, daemon.lock says %+v", info)
	}
	if err := d.MarkReady(); err != nil {
		t.Fatal(err)
	}
	if held, info, _ := ProbeLock(home); !held || !info.Ready || info.PID != os.Getpid() {
		t.Errorf("after MarkReady: held=%v %+v", held, info)
	}
	closeDir(t, d, true)
}

func TestSecondOpenDirIsLocked(t *testing.T) {
	home := t.TempDir()
	d := openDir(t, home, dirOptions())
	if _, err := OpenDir(home, dirOptions()); !errors.Is(err, ErrLocked) {
		t.Fatalf("second OpenDir = %v, want ErrLocked", err)
	}
	held, info, err := ProbeLock(home)
	if err != nil || !held || info.Epoch != 1 || info.PID != os.Getpid() {
		t.Errorf("ProbeLock while open = %v, %+v, %v", held, info, err)
	}
	closeDir(t, d, true)
	held, _, err = ProbeLock(home)
	if err != nil || held {
		t.Errorf("ProbeLock after Close = %v, %v; want not held", held, err)
	}
	openDir(t, home, dirOptions())
}

func TestProbeLockOfNoDaemon(t *testing.T) {
	home := t.TempDir()
	held, info, err := ProbeLock(home)
	if err != nil || held || info != (LockInfo{}) {
		t.Errorf("ProbeLock of an empty home = %v, %+v, %v", held, info, err)
	}
	if _, err := os.Stat(filepath.Join(home, "daemon.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ProbeLock created daemon.lock")
	}
}

// A probe holds the lock shared for a moment; the owner retries rather than
// fail.
func TestProbeLockNeverMakesTheOwnerFail(t *testing.T) {
	home := t.TempDir()
	closeDir(t, openDir(t, home, dirOptions()), true)

	var stop atomic.Bool
	var probes atomic.Int64
	var wg sync.WaitGroup
	wg.Go(func() {
		for !stop.Load() {
			if _, _, err := ProbeLock(home); err != nil {
				t.Errorf("ProbeLock: %v", err)
				return
			}
			probes.Add(1)
		}
	})
	for i := range 50 {
		d, err := OpenDir(home, dirOptions())
		if err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("OpenDir %d with probes running: %v", i, err)
		}
		closeDir(t, d, true)
	}
	stop.Store(true)
	wg.Wait()
	if probes.Load() == 0 {
		t.Errorf("no probe ran")
	}
}

func TestEpochsAndPrevClean(t *testing.T) {
	home := t.TempDir()
	closeDir(t, openDir(t, home, dirOptions()), true)
	closeDir(t, openDir(t, home, dirOptions()), false)
	d := openDir(t, home, dirOptions())
	if d.Epoch() != 3 {
		t.Errorf("third epoch = %d", d.Epoch())
	}
	recs := ledgerRecords(t, home)
	if got, want := types(recs), []string{"daemon.started", "daemon.stopped", "daemon.started", "daemon.started"}; !slices.Equal(got, want) {
		t.Fatalf("ledger = %v, want %v", got, want)
	}
	var clean []any
	for _, r := range ofType(recs, "daemon.started") {
		clean = append(clean, dataOf(t, r)["prev_clean"])
	}
	if want := []any{false, true, false}; !reflect.DeepEqual(clean, want) {
		t.Errorf("prev_clean = %v, want %v", clean, want)
	}
	if got := dataOf(t, recs[1])["epoch"]; got != 1.0 {
		t.Errorf("daemon.stopped epoch = %v", got)
	}
	for i, r := range recs {
		if want := []uint64{1, 1, 2, 3}[i]; r.Epoch != want {
			t.Errorf("record %d epoch = %d, want %d", i+1, r.Epoch, want)
		}
	}
}

func TestOpenDirRepairsATornLedger(t *testing.T) {
	home := t.TempDir()
	closeDir(t, openDir(t, home, dirOptions()), true)
	writeBytes(t, ledgerPath(home), append(fileBytes(t, ledgerPath(home)), "abc"...))
	openDir(t, home, dirOptions())
	recs := ledgerRecords(t, home)
	rep, _ := dataOf(t, recs[len(recs)-1])["repaired"].(map[string]any)
	if rep == nil || rep["bytes"] != 3.0 || rep["sha256"] != hashOf("abc") || rep["saved_as"] == "" {
		t.Errorf("daemon.started repaired = %v", dataOf(t, recs[len(recs)-1]))
	}
}

func TestOpenDirRefusesACorruptLedger(t *testing.T) {
	home := t.TempDir()
	closeDir(t, openDir(t, home, dirOptions()), true)
	data := fileBytes(t, ledgerPath(home))
	data[70] ^= 1 // inside the first record's JSON
	writeBytes(t, ledgerPath(home), data)
	if _, err := OpenDir(home, dirOptions()); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("OpenDir of a corrupt ledger = %v, want ErrCorrupt", err)
	}
	if !bytes.Equal(fileBytes(t, ledgerPath(home)), data) {
		t.Errorf("the corrupt ledger was modified")
	}
	if held, _, _ := ProbeLock(home); held {
		t.Errorf("a failed OpenDir kept the lock")
	}
}

func TestCreateRun(t *testing.T) {
	home := t.TempDir()
	d := openDir(t, home, dirOptions())
	run, f := createRun(t, d)

	recs := ledgerRecords(t, home)
	created := ofType(recs, "run.created")
	if len(created) != 1 {
		t.Fatalf("ledger = %v", types(recs))
	}
	lc := created[0]
	if lc.Actor != (Actor{Kind: "system", Principal: "jackstay"}) || !strings.HasPrefix(lc.Cause, "cmd:") {
		t.Errorf("ledger run.created envelope = %+v", lc)
	}
	ld := dataOf(t, lc)
	for k, v := range ledgerData() {
		if ld[k] != v {
			t.Errorf("ledger run.created %s = %v, want %v", k, ld[k], v)
		}
	}
	if ld["run"] != run {
		t.Errorf("ledger run.created run = %v", ld["run"])
	}
	if !reflect.DeepEqual(ld["genesis"], map[string]any{"goal": "fix <the> bug", "workflow": "default"}) {
		t.Errorf("ledger run.created genesis = %v", ld["genesis"])
	}

	got, rep := readAll(t, runPath(home, run), lc.Hash)
	if rep.Records != 1 {
		t.Fatalf("run journal has %d records", rep.Records)
	}
	g := got[0]
	if g.Type != "run.created" || g.Run != run || g.Prev != lc.Hash || g.Epoch != 1 || g.Actor != genesisDraft().Actor {
		t.Errorf("genesis = %+v", g)
	}
	var lg struct{ Genesis json.RawMessage }
	json.Unmarshal(lc.Data, &lg)
	if !bytes.Equal(g.Data, lg.Genesis) {
		t.Errorf("genesis data %s differs from the ledger's %s", g.Data, lg.Genesis)
	}
	if mustStat(t, filepath.Dir(runPath(home, run))).Mode().Perm() != 0o700 {
		t.Errorf("run directory mode is not 0700")
	}

	if h, ok := d.Run(run); !ok || h != f {
		t.Errorf("Run(%s) = %v, %v", run, h, ok)
	}
	if !slices.Equal(d.Runs(), []string{run}) {
		t.Errorf("Runs = %v", d.Runs())
	}
	appendTo(t, f, 3)
	verifyClean(t, home, run)
	closeDir(t, d, true)

	// Reopened, the run is open again and anchored.
	d = openDir(t, home, dirOptions())
	f2, ok := d.Run(run)
	if !ok || f2.Head().Seq != 4 {
		t.Fatalf("after reopen Run = %v, %v", f2, ok)
	}
	anchors := ofType(ledgerRecords(t, home), "run.anchored")
	if len(anchors) != 1 {
		t.Fatalf("anchors = %d", len(anchors))
	}
	if want := map[string]any{"run": run, "seq": 4.0, "hash": f2.Head().Hash}; !reflect.DeepEqual(dataOf(t, anchors[0]), want) {
		t.Errorf("anchor = %v, want %v", dataOf(t, anchors[0]), want)
	}
	appendTo(t, f2, 1)
	if f2.Head().Epoch != 2 {
		t.Errorf("a record appended after reopen has epoch %d, want 2", f2.Head().Epoch)
	}
	rep2 := verifyClean(t, home, run)
	if rep2.Records != 5 || rep2.Anchors != 1 || rep2.Sealed || rep2.Head != f2.Head().Hash {
		t.Errorf("Verify = %+v", rep2)
	}
}

func TestCreateRunRefusesBadAndDuplicateIDs(t *testing.T) {
	d := openDir(t, t.TempDir(), dirOptions())
	for _, bad := range []string{"", "../x", "evt_01kf3x7q9p2m4n6r8s0t1v3w5y", "run_short"} {
		if _, err := d.CreateRun(bad, nil, genesisDraft()); err == nil {
			t.Errorf("CreateRun(%q) succeeded", bad)
		}
	}
	run, _ := createRun(t, d)
	if _, err := d.CreateRun(run, nil, genesisDraft()); !errors.Is(err, ErrConflict) {
		t.Errorf("CreateRun of an existing run = %v, want ErrConflict", err)
	}
	if n := len(ofType(ledgerRecords(t, d.home), "run.created")); n != 1 {
		t.Errorf("ledger has %d run.created", n)
	}
}

func TestAnchor(t *testing.T) {
	home := t.TempDir()
	d := openDir(t, home, dirOptions())
	run, f := createRun(t, d)
	appendTo(t, f, 2)
	if err := d.Anchor(run); err != nil {
		t.Fatal(err)
	}
	a := ofType(ledgerRecords(t, home), "run.anchored")
	if len(a) != 1 || dataOf(t, a[0])["seq"] != 3.0 || dataOf(t, a[0])["hash"] != f.Head().Hash {
		t.Errorf("anchors = %v", a)
	}
	if err := d.Anchor("run_01kf3x7q9p2m4n6r8s0t1v3w5y"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Anchor of an unknown run = %v", err)
	}
}

func TestAppendLedger(t *testing.T) {
	home := t.TempDir()
	d := openDir(t, home, dirOptions())
	dr := Draft{Type: "command.rejected", Actor: Actor{Kind: "human"}, Cause: "cmd:x"}
	if _, err := d.AppendLedger(0, dr); !errors.Is(err, ErrConflict) {
		t.Errorf("AppendLedger with a stale expect = %v", err)
	}
	recs, err := d.AppendLedger(d.Ledger().Seq, dr)
	if err != nil || len(recs) != 1 || recs[0].Epoch != 1 || d.Ledger().Hash != recs[0].Hash {
		t.Errorf("AppendLedger = %v, %v", recs, err)
	}
}

func TestSealRun(t *testing.T) {
	home := t.TempDir()
	d := openDir(t, home, dirOptions())
	run, f := createRun(t, d)
	appendTo(t, f, 3)
	head := f.Head()
	if err := d.SealRun(run); err != nil {
		t.Fatal(err)
	}
	path := runPath(home, run)
	if perm := mustStat(t, path).Mode().Perm(); perm != 0o444 {
		t.Errorf("sealed run mode = %v", perm)
	}
	sealed := ofType(ledgerRecords(t, home), "run.sealed")
	if len(sealed) != 1 {
		t.Fatalf("run.sealed records = %d", len(sealed))
	}
	want := map[string]any{"run": run, "last_seq": 4.0, "head": head.Hash, "file_sha256": fileSum(t, path), "size": float64(mustStat(t, path).Size())}
	if got := dataOf(t, sealed[0]); !reflect.DeepEqual(got, want) {
		t.Errorf("run.sealed = %v, want %v", got, want)
	}
	if _, ok := d.Run(run); ok || len(d.Runs()) != 0 {
		t.Errorf("a sealed run is still open")
	}
	if err := d.SealRun(run); err == nil {
		t.Errorf("sealing twice succeeded")
	}
	rep := verifyClean(t, home, run)
	if !rep.Sealed || rep.Records != 4 {
		t.Errorf("Verify = %+v", rep)
	}
	closeDir(t, d, true)

	d = openDir(t, home, dirOptions())
	if len(d.Runs()) != 0 || len(ofType(ledgerRecords(t, home), "run.anchored")) != 0 {
		t.Errorf("a sealed run was reopened or anchored")
	}
}

// The seal is run-first: if the daemon stops between the chmod and the
// ledger, the next start writes run.sealed.
func TestSealRecoveredWhenTheLedgerMissedIt(t *testing.T) {
	home := t.TempDir()
	d := openDir(t, home, dirOptions())
	run, f := createRun(t, d)
	appendTo(t, f, 2)
	if err := f.Seal(); err != nil {
		t.Fatal(err)
	}
	closeDir(t, d, false)

	d = openDir(t, home, dirOptions())
	if len(d.Runs()) != 0 {
		t.Errorf("Runs = %v", d.Runs())
	}
	sealed := ofType(ledgerRecords(t, home), "run.sealed")
	if len(sealed) != 1 || dataOf(t, sealed[0])["last_seq"] != 3.0 || dataOf(t, sealed[0])["file_sha256"] != fileSum(t, runPath(home, run)) {
		t.Fatalf("run.sealed = %v", sealed)
	}
	verifyClean(t, home, run)
}

func TestVerifySealedRunDetectsTampering(t *testing.T) {
	setup := func(t *testing.T) (string, string) {
		home := t.TempDir()
		d := openDir(t, home, dirOptions())
		run, f := createRun(t, d)
		appendTo(t, f, 5)
		if err := d.SealRun(run); err != nil {
			t.Fatal(err)
		}
		closeDir(t, d, true)
		return home, run
	}
	tamper := func(t *testing.T, path string, fn func([]byte) []byte) {
		os.Chmod(path, 0o644)
		writeBytes(t, path, fn(fileBytes(t, path)))
		os.Chmod(path, 0o444)
	}
	t.Run("flipped byte", func(t *testing.T) {
		home, run := setup(t)
		tamper(t, runPath(home, run), func(b []byte) []byte {
			i := bytes.Index(b, []byte(`"test.step"`))
			b[i+2] ^= 1
			return b
		})
		rep, err := Verify(home, run)
		if !errors.Is(err, ErrCorrupt) || rep.BadSeq != 2 || !strings.Contains(rep.Problem, "events.log") {
			t.Errorf("Verify = %+v, %v; want ErrCorrupt at seq 2", rep, err)
		}
	})
	t.Run("truncated", func(t *testing.T) {
		home, run := setup(t)
		tamper(t, runPath(home, run), func(b []byte) []byte {
			return b[:bytes.LastIndexByte(b[:len(b)-1], '\n')+1] // drop the last record
		})
		rep, err := Verify(home, run)
		if err == nil || rep.Problem == "" || !strings.Contains(rep.Problem, "sealed") {
			t.Errorf("Verify of a truncated sealed run = %+v, %v", rep, err)
		}
	})
	t.Run("appended", func(t *testing.T) {
		home, run := setup(t)
		tamper(t, runPath(home, run), func(b []byte) []byte { return append(b, "x"...) })
		if rep, err := Verify(home, run); !errors.Is(err, ErrCorrupt) {
			t.Errorf("Verify of a sealed run with extra bytes = %+v, %v", rep, err)
		}
	})
}

func TestRollbackDetected(t *testing.T) {
	home := t.TempDir()
	d := openDir(t, home, dirOptions())
	run, f := createRun(t, d)
	appendTo(t, f, 10)
	if err := d.Anchor(run); err != nil {
		t.Fatal(err)
	}
	closeDir(t, d, true)

	// Cut the run back to its first five records: a clean prefix, so only
	// the anchor can tell.
	path := runPath(home, run)
	data := fileBytes(t, path)
	cut := 0
	for range 5 {
		cut += bytes.IndexByte(data[cut:], '\n') + 1
	}
	writeBytes(t, path, data[:cut])

	d = openDir(t, home, dirOptions())
	if err := d.Quarantined()[run]; !errors.Is(err, ErrRollback) {
		t.Fatalf("Quarantined()[run] = %v, want ErrRollback", err)
	}
	if _, ok := d.Run(run); ok {
		t.Errorf("a rolled-back run is open")
	}
	if !bytes.Equal(fileBytes(t, path), data[:cut]) {
		t.Errorf("the rolled-back run was modified")
	}
	rep, err := Verify(home, run)
	if !errors.Is(err, ErrRollback) || rep.BadSeq != 11 || rep.Problem == "" {
		t.Errorf("Verify = %+v, %v; want ErrRollback at seq 11", rep, err)
	}
}

// An anchored record replaced by another of the same seq is a rollback too.
func TestRollbackOfAReplacedRecord(t *testing.T) {
	home := t.TempDir()
	d := openDir(t, home, dirOptions())
	run, f := createRun(t, d)
	appendTo(t, f, 2)
	if err := d.Anchor(run); err != nil {
		t.Fatal(err)
	}
	closeDir(t, d, true)

	// Rewrite the run from its genesis onward with different content.
	path := runPath(home, run)
	data := fileBytes(t, path)
	first := bytes.IndexByte(data, '\n') + 1
	writeBytes(t, path, data[:first])
	g, _, err := Open(path, Options{Run: run, Root: ofType(ledgerRecords(t, home), "run.created")[0].Hash, Epoch: 1, NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	appendTo(t, g, 2)
	g.Close()

	d = openDir(t, home, dirOptions())
	if err := d.Quarantined()[run]; !errors.Is(err, ErrRollback) {
		t.Fatalf("Quarantined()[run] = %v, want ErrRollback", err)
	}
	if _, err := Verify(home, run); !errors.Is(err, ErrRollback) {
		t.Errorf("Verify = %v, want ErrRollback", err)
	}
}

func TestOpenDirRepairsATornRun(t *testing.T) {
	home := t.TempDir()
	d := openDir(t, home, dirOptions())
	run, f := createRun(t, d)
	appendTo(t, f, 2)
	head := f.Head()
	closeDir(t, d, false)
	path := runPath(home, run)
	writeBytes(t, path, append(fileBytes(t, path), `{"half`...))

	d = openDir(t, home, dirOptions())
	g, ok := d.Run(run)
	if !ok || g.Head().Hash != head.Hash {
		t.Fatalf("after repair Run = %v, %v", g, ok)
	}
	reps := ofType(ledgerRecords(t, home), "run.repaired")
	if len(reps) != 1 {
		t.Fatalf("run.repaired records = %d", len(reps))
	}
	rd := dataOf(t, reps[0])
	if rd["run"] != run || rd["bytes"] != 6.0 || rd["sha256"] != hashOf(`{"half`) {
		t.Errorf("run.repaired = %v", rd)
	}
	saved, _ := rd["saved_as"].(string)
	if !bytes.Equal(fileBytes(t, filepath.Join(home, saved)), []byte(`{"half`)) {
		t.Errorf("saved_as %q does not hold the torn bytes", saved)
	}
	verifyClean(t, home, run)
}

func TestOpenDirQuarantinesACorruptRun(t *testing.T) {
	home := t.TempDir()
	d := openDir(t, home, dirOptions())
	bad, fb := createRun(t, d)
	good, fg := createRun(t, d)
	appendTo(t, fb, 3)
	appendTo(t, fg, 3)
	closeDir(t, d, true)

	path := runPath(home, bad)
	data := fileBytes(t, path)
	i := bytes.Index(data, []byte(`"test.step"`))
	data[i+2] ^= 1
	writeBytes(t, path, data)

	d = openDir(t, home, dirOptions())
	if err := d.Quarantined()[bad]; !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Quarantined()[bad] = %v, want ErrCorrupt", err)
	}
	if !bytes.Equal(fileBytes(t, path), data) {
		t.Errorf("the corrupt run was modified")
	}
	if !slices.Equal(d.Runs(), []string{good}) {
		t.Errorf("Runs = %v, want only %s", d.Runs(), good)
	}
	anchors := ofType(ledgerRecords(t, home), "run.anchored")
	if len(anchors) != 1 || dataOf(t, anchors[0])["run"] != good {
		t.Errorf("anchors at start = %v", anchors)
	}
	if _, err := Verify(home, bad); !errors.Is(err, ErrCorrupt) {
		t.Errorf("Verify(bad) = %v", err)
	}
	verifyClean(t, home, good)
}

func TestVerifyUnknownRun(t *testing.T) {
	home := t.TempDir()
	closeDir(t, openDir(t, home, dirOptions()), true)
	if _, err := Verify(home, "run_01kf3x7q9p2m4n6r8s0t1v3w5y"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Verify of an unknown run = %v", err)
	}
}

func TestVerifyReportsAPendingTail(t *testing.T) {
	home := t.TempDir()
	d := openDir(t, home, dirOptions())
	run, _ := createRun(t, d)
	path := runPath(home, run)
	w, _ := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	w.Write([]byte("abcd"))
	w.Close()
	rep := verifyClean(t, home, run)
	if rep.Pending != 4 {
		t.Errorf("Pending = %d, want 4", rep.Pending)
	}
}

func TestCloseIsIdempotentAndReleasesEverything(t *testing.T) {
	home := t.TempDir()
	d := openDir(t, home, dirOptions())
	run, f := createRun(t, d)
	closeDir(t, d, true)
	if err := d.Close(true); err != nil {
		t.Errorf("second Close = %v", err)
	}
	if _, err := f.Append(1, Draft{Type: "x"}); err == nil {
		t.Errorf("a run journal still takes appends after Close")
	}
	if _, err := d.CreateRun(id.New("run"), nil, genesisDraft()); err == nil {
		t.Errorf("CreateRun after Close succeeded")
	}
	if n := len(ofType(ledgerRecords(t, home), "daemon.stopped")); n != 1 {
		t.Errorf("daemon.stopped written %d times", n)
	}
	_ = run
}

// ReadRun reads any run the ledger created, open or sealed, verified from
// its root, across a reopen; an unknown run is fs.ErrNotExist.
func TestReadRun(t *testing.T) {
	home := t.TempDir()
	d := openDir(t, home, dirOptions())
	open, f := createRun(t, d)
	appendTo(t, f, 2)
	sealed, g := createRun(t, d)
	appendTo(t, g, 1)
	if err := d.SealRun(sealed); err != nil {
		t.Fatal(err)
	}
	check := func(d *Dir) {
		t.Helper()
		for run, n := range map[string]int{open: 3, sealed: 2} {
			var got []Record
			if err := d.ReadRun(run, func(r Record) error { got = append(got, r); return nil }); err != nil {
				t.Fatalf("ReadRun(%s): %v", run, err)
			}
			if len(got) != n || got[0].Type != "run.created" || got[0].Run != run {
				t.Fatalf("ReadRun(%s) = %v", run, types(got))
			}
		}
		if err := d.ReadRun(id.New("run"), nil); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("ReadRun(unknown) = %v, want fs.ErrNotExist", err)
		}
	}
	check(d)
	closeDir(t, d, true)
	check(openDir(t, home, dirOptions()))
}

// A ledger whose run.created names something other than a run ID (a path,
// say) is corrupt: the daemon would otherwise make that run's journal at
// runs/<run>, wherever that leads.
func TestOpenDirRefusesALedgerRunThatIsNotAnID(t *testing.T) {
	for _, run := range []string{"../../escape", "run_01kf3x/../../x", "notarun_01kf3x0000000000000000000a", "/abs"} {
		t.Run(run, func(t *testing.T) {
			home := t.TempDir()
			d := openDir(t, home, dirOptions())
			dr := Draft{Type: TypeRunCreated, Actor: Actor{Kind: "system"},
				Data: map[string]any{"run": run, "genesis": map[string]any{"type": "run.created"}}}
			if _, err := d.AppendLedger(d.Ledger().Seq, dr); err != nil {
				t.Fatal(err)
			}
			closeDir(t, d, false)
			if _, err := OpenDir(home, dirOptions()); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("OpenDir with a ledger run %q = %v, want ErrCorrupt", run, err)
			}
			if _, err := os.Stat(filepath.Join(home, "escape")); err == nil {
				t.Fatal("a journal was made outside runs/")
			}
		})
	}
}
