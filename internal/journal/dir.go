package journal

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/ravistakumar/jackstay/internal/failpoint"
	"github.com/ravistakumar/jackstay/internal/id"
)

// Ledger record types: what the ledger says about daemons and runs.
const (
	TypeDaemonStarted = "daemon.started" // {epoch, version, prev_clean, repaired}
	TypeDaemonStopped = "daemon.stopped" // {epoch}
	TypeRunCreated    = "run.created"    // {run, genesis, ...the caller's fields}; also the type of a run's genesis
	TypeRunAnchored   = "run.anchored"   // {run, seq, hash}
	TypeRunRepaired   = "run.repaired"   // {run, bytes, sha256, saved_as}
	TypeRunSealed     = "run.sealed"     // {run, last_seq, head, file_sha256, size}
)

// SystemActor is the actor of every record the Dir writes itself.
var SystemActor = Actor{Kind: "system", Principal: "jackstay"}

// lockWait is how long OpenDir retries a daemon lock that is held, which a
// probe holding it shared for a moment can cause.
const lockWait = time.Second

// Failpoints of the data directory (see package failpoint).
var (
	// fpCreateAfterLedger: run.created is in the ledger, the run's genesis
	// is not written. OpenDir writes it.
	fpCreateAfterLedger = failpoint.Declare("run.create.after_ledger")
	// fpSealBeforeLedger: the run file is sealed, the ledger has no
	// run.sealed. OpenDir writes it.
	fpSealBeforeLedger = failpoint.Declare("run.seal.before_ledger")
)

// DirOptions says how OpenDir opens a data directory.
type DirOptions struct {
	// Version is the daemon's version, recorded in daemon.started and in
	// daemon.lock.
	Version string

	// NoSync skips every fsync of the ledger, the run journals and the lock
	// file, as Options.NoSync does. It is for ordinary tests.
	NoSync bool

	// Now and NewID are passed to every journal the Dir opens (see Options).
	Now   func() time.Time
	NewID func() string
}

// LockInfo is what daemon.lock says about the daemon holding it. It is
// informational: the flock, not the content, is the lock.
//
// A daemon empties daemon.lock the moment it takes the lock, writes its PID,
// epoch and version once its ledger has been read, and sets Ready once it
// has finished starting ([Dir.MarkReady]). Holding the lock is therefore not
// having started: a daemon holds it while it reads its ledger, and lets go
// if that fails.
type LockInfo struct {
	PID     int    `json:"pid"`
	Epoch   uint64 `json:"epoch"`
	Version string `json:"version"`
	Ready   bool   `json:"ready,omitempty"`
}

// Dir is a data directory opened by its one daemon: it holds the daemon lock,
// the ledger, and the journals of the runs that are not yet sealed.
//
// Every ledger append goes through the Dir, under one mutex. Run journals are
// handed out as *File and appended to by their owners directly; the Dir
// touches a run's File only to anchor it (reading its head) and to seal it.
type Dir struct {
	home string
	opt  DirOptions

	lock  *os.File
	epoch uint64

	mu          sync.Mutex
	ledger      *File
	runs        map[string]*File  // open runs
	known       map[string]bool   // every run the ledger has created
	roots       map[string]string // each known run's root: the hash of its ledger run.created
	quarantined map[string]error
	closed      bool
}

// OpenDir opens the data directory at home for its daemon. In order, it:
//
//  1. creates home (0700), runs/ and blobs/ if needed, and takes an exclusive
//     flock on daemon.lock, retrying for up to a second while a probe holds
//     it, then failing with ErrLocked;
//  2. opens ledger.log under the open rule (a torn tail is repaired; any other
//     damage fails OpenDir with ErrCorrupt: the daemon must not start);
//  3. starts a new epoch, one past the highest the ledger knows, appends
//     daemon.started and writes {pid, epoch, version} into daemon.lock;
//  4. replays the ledger and, for each run created and not sealed there,
//     opens its journal: it writes the genesis if a crash came between the
//     ledger's run.created and the genesis, records a torn tail it cut off as
//     run.repaired, records run.sealed if the run file was sealed and the
//     ledger missed it, and otherwise keeps the run open and appends
//     run.anchored at its head.
//
// A run journal that cannot be opened (damaged: ErrCorrupt; shorter than or
// different from a head the ledger anchored: ErrRollback; or any other
// error) is quarantined: it is left untouched, kept out of Runs, and listed by
// Quarantined. The other runs open as usual.
func OpenDir(home string, opt DirOptions) (*Dir, error) {
	if err := mkdirSync(home, opt.NoSync); err != nil {
		return nil, err
	}
	for _, sub := range []string{"runs", "blobs"} {
		if err := mkdirSync(filepath.Join(home, sub), opt.NoSync); err != nil {
			return nil, err
		}
	}
	lock, err := lockDaemon(home)
	if err != nil {
		return nil, err
	}
	d := &Dir{
		home:        home,
		opt:         opt,
		lock:        lock,
		runs:        map[string]*File{},
		known:       map[string]bool{},
		roots:       map[string]string{},
		quarantined: map[string]error{},
	}
	ok := false
	defer func() {
		if !ok {
			d.release()
		}
	}()

	// The ledger is read once to learn the epoch, which the File needs
	// before it can be opened; nothing else writes it while the lock is held.
	st, err := replayLedger(d.ledgerPath())
	if err != nil {
		return nil, fmt.Errorf("journal: the ledger cannot be trusted, refusing to start: %w", err)
	}
	d.epoch = max(st.maxEpoch, st.head.Epoch) + 1
	ledger, repair, err := Open(d.ledgerPath(), Options{
		Root:   ZeroHash,
		Epoch:  d.epoch,
		NoSync: opt.NoSync,
		NewID:  opt.NewID,
		Now:    opt.Now,
		Create: true,
	})
	if err != nil {
		return nil, fmt.Errorf("journal: the ledger cannot be opened, refusing to start: %w", err)
	}
	d.ledger = ledger
	if h := ledger.Head(); h.Seq != st.head.Seq || h.Hash != st.head.Hash {
		return nil, fmt.Errorf("%w: %s changed while it was being opened", ErrConflict, d.ledgerPath())
	}

	started := startedData{Epoch: d.epoch, Version: opt.Version, PrevClean: st.lastType == TypeDaemonStopped}
	if repair != nil {
		r := d.repairData("", repair)
		started.Repaired = &r
	}
	if _, err := d.appendLedger(sysDraft(TypeDaemonStarted, started)); err != nil {
		return nil, err
	}
	if err := d.writeLockInfo(); err != nil {
		return nil, err
	}

	for _, run := range st.order {
		d.known[run] = true
		lr := st.runs[run]
		d.roots[run] = lr.root
		if lr.seal != nil {
			continue
		}
		if err := d.recoverRun(run, lr); err != nil {
			return nil, err
		}
	}
	ok = true
	return d, nil
}

// recoverRun opens the journal of run, which the ledger created and has not
// sealed, finishing whatever a crash left half done. A journal that cannot be
// opened is quarantined; an error is returned only when a write fails.
func (d *Dir) recoverRun(run string, lr *ledgerRun) error {
	path := d.runPath(run)
	opt := d.runOptions(run, lr.root)
	if a := lr.latestAnchor(); a != nil {
		opt.anchorSeq, opt.anchorHash = a.Seq, a.Hash
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			d.quarantined[run] = fmt.Errorf("%w: %s is missing, but the ledger anchored it at seq %d", ErrRollback, path, a.Seq)
			return nil
		}
	}
	if err := mkdirSync(filepath.Dir(path), d.opt.NoSync); err != nil {
		return err
	}
	f, repair, err := Open(path, opt)
	if err != nil {
		d.quarantined[run] = err
		return nil
	}

	head := f.Head()
	if head.Seq == 0 {
		if f.Sealed() {
			f.Close()
			d.quarantined[run] = fmt.Errorf("journal: opening %s: %w", path, &CorruptError{Seq: 1, Reason: "a sealed journal has no records"})
			return nil
		}
		// The crash came after the ledger's run.created and before the
		// genesis: write it from the ledger record, with the creator's
		// actor (a ledger from before genesis_actor gives the system's).
		actor := SystemActor
		if lr.actor != nil {
			actor = *lr.actor
		}
		g := Draft{Type: TypeRunCreated, Actor: actor, Cause: lr.cause, Data: lr.genesis}
		if _, err := f.Append(0, g); err != nil {
			f.Close()
			return fmt.Errorf("journal: writing the genesis of run %s: %w", run, err)
		}
		head = f.Head()
	}

	var drafts []Draft
	if repair != nil {
		drafts = append(drafts, sysDraft(TypeRunRepaired, d.repairData(run, repair)))
	}
	if f.Sealed() {
		f.Close()
		seal, err := sealDataOf(run, path, head)
		if err != nil {
			return err
		}
		drafts = append(drafts, sysDraft(TypeRunSealed, seal))
	} else {
		d.runs[run] = f
		drafts = append(drafts, sysDraft(TypeRunAnchored, anchorData{Run: run, Seq: head.Seq, Hash: head.Hash}))
	}
	_, err = d.appendLedger(drafts...)
	return err
}

// Epoch returns the daemon epoch this Dir stamps on every record it writes.
func (d *Dir) Epoch() uint64 { return d.epoch }

// Ledger returns the ledger's head.
func (d *Dir) Ledger() Head {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.ledger.Head()
}

// CreateRun creates the run with ID run (which must be a "run" ID from
// package id that the ledger has not seen) and returns its journal, open.
//
// Creation is ledger-first. The ledger gets run.created, whose data is
// ledgerData plus "run" and "genesis" (the genesis draft's data); then the
// run's journal is created with genesis as its first record, its prev the
// hash of that ledger record. genesis.Type must be "run.created" or empty.
// If the process dies in between, OpenDir writes the genesis from the ledger
// record (with SystemActor and the ledger record's Cause).
//
// If the ledger append succeeds and the journal cannot be written, the run
// is quarantined, and the next OpenDir finishes it.
func (d *Dir) CreateRun(run string, ledgerData map[string]any, genesis Draft) (*File, error) {
	if prefix, _, err := id.Parse(run); err != nil || prefix != "run" {
		return nil, fmt.Errorf("journal: %q is not a run ID", run)
	}
	switch genesis.Type {
	case "":
		genesis.Type = TypeRunCreated
	case TypeRunCreated:
	default:
		return nil, fmt.Errorf("journal: a run's genesis must be of type %s, not %q", TypeRunCreated, genesis.Type)
	}
	data := json.RawMessage(`{}`)
	if genesis.Data != nil {
		b, err := json.Marshal(genesis.Data)
		if err != nil {
			return nil, fmt.Errorf("journal: marshalling the genesis data of run %s: %w", run, err)
		}
		if string(b) != "null" {
			data = b
		}
	}
	// The run file and the ledger hold the same bytes for the genesis data,
	// whether the genesis is written now or by recovery.
	genesis.Data = data
	fields := maps.Clone(ledgerData)
	if fields == nil {
		fields = map[string]any{}
	}
	fields["run"] = run
	fields["genesis"] = data
	fields["genesis_actor"] = genesis.Actor

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, fmt.Errorf("journal: creating run %s: %w", run, os.ErrClosed)
	}
	if d.known[run] {
		return nil, fmt.Errorf("%w: run %s already exists", ErrConflict, run)
	}
	lc := sysDraft(TypeRunCreated, fields)
	lc.Cause = genesis.Cause
	recs, err := d.appendLedger(lc)
	if err != nil {
		return nil, err
	}
	d.known[run] = true
	d.roots[run] = recs[0].Hash
	fpCreateAfterLedger.Hit()

	f, err := d.writeGenesis(run, recs[0].Hash, genesis)
	if err != nil {
		d.quarantined[run] = err
		return nil, err
	}
	d.runs[run] = f
	return f, nil
}

// writeGenesis creates run's directory and journal and appends genesis.
func (d *Dir) writeGenesis(run, root string, genesis Draft) (*File, error) {
	path := d.runPath(run)
	if err := mkdirSync(filepath.Dir(path), d.opt.NoSync); err != nil {
		return nil, err
	}
	f, _, err := Open(path, d.runOptions(run, root))
	if err != nil {
		return nil, err
	}
	if _, err := f.Append(0, genesis); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Run returns the journal of an open run: one created or recovered by this
// Dir and not sealed.
func (d *Dir) Run(run string) (*File, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f, ok := d.runs[run]
	return f, ok
}

// Runs returns the IDs of the open runs, sorted.
func (d *Dir) Runs() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Sorted(maps.Keys(d.runs))
}

// Failed returns the error of the ledger, or of an open run's journal,
// that a write or fsync failed (it matches ErrFailed), or nil. A daemon
// checks it to fail closed on failures met inside calls whose errors it
// does not see, such as an anchor or a seal.
func (d *Dir) Failed() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.ledger.Failed(); err != nil {
		return err
	}
	for _, run := range slices.Sorted(maps.Keys(d.runs)) {
		if err := d.runs[run].Failed(); err != nil {
			return err
		}
	}
	return nil
}

// ReadRun reads the journal of any run the ledger created, open, sealed or
// quarantined, as ReadFile does: it checks every link of the chain from the
// run's root and calls fn for each good record. An unfinished last line is
// not an error (it is a write in progress). A run the ledger never created
// is an error matching fs.ErrNotExist.
func (d *Dir) ReadRun(run string, fn func(Record) error) error {
	d.mu.Lock()
	root, ok := d.roots[run]
	d.mu.Unlock()
	if !ok {
		return fmt.Errorf("journal: no run %s: %w", run, fs.ErrNotExist)
	}
	_, err := ReadFile(d.runPath(run), root, fn)
	return err
}

// Quarantined returns the runs OpenDir (or CreateRun) could not open, each
// with the reason. The map is a copy.
func (d *Dir) Quarantined() map[string]error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return maps.Clone(d.quarantined)
}

// Anchor appends ledger run.anchored at the current head of the open run.
// A run that is not open is an error matching fs.ErrNotExist.
func (d *Dir) Anchor(run string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	f, err := d.openRun(run)
	if err != nil {
		return err
	}
	h := f.Head()
	_, err = d.appendLedger(sysDraft(TypeRunAnchored, anchorData{Run: run, Seq: h.Seq, Hash: h.Hash}))
	return err
}

// SealRun ends an open run. Sealing is run-first: the caller has appended
// the run's terminal record; SealRun seals the journal (fsync, chmod 0444),
// then appends ledger run.sealed{run, last_seq, head, file_sha256, size}, and
// the run leaves the open set. If the process dies between the two, OpenDir
// appends run.sealed.
func (d *Dir) SealRun(run string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	f, err := d.openRun(run)
	if err != nil {
		return err
	}
	if err := f.Seal(); err != nil {
		return err
	}
	fpSealBeforeLedger.Hit()
	seal, err := sealDataOf(run, d.runPath(run), f.Head())
	if err != nil {
		return err
	}
	if _, err := d.appendLedger(sysDraft(TypeRunSealed, seal)); err != nil {
		return err
	}
	delete(d.runs, run)
	return f.Close()
}

// AppendLedger appends drafts to the ledger, as File.Append does: expect is
// the seq of the last ledger record the caller has seen. It is for the
// records the daemon writes itself, such as daemon.stopping and
// command.rejected; the drafts are written as given.
func (d *Dir) AppendLedger(expect uint64, drafts ...Draft) ([]Record, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, fmt.Errorf("journal: appending to the ledger: %w", os.ErrClosed)
	}
	return d.ledger.Append(expect, drafts...)
}

// Close closes the directory. If clean, it first appends daemon.stopped, so
// that the next daemon.started says the previous daemon stopped cleanly. It
// then closes every journal and releases the daemon lock. Closing twice does
// nothing.
func (d *Dir) Close(clean bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	d.closed = true
	var errs []error
	if clean {
		if _, err := d.appendLedger(sysDraft(TypeDaemonStopped, stoppedData{Epoch: d.epoch})); err != nil {
			errs = append(errs, err)
		}
	}
	errs = append(errs, d.release())
	return errors.Join(errs...)
}

// release closes every journal and the lock file, which drops the flock.
func (d *Dir) release() error {
	var errs []error
	for run, f := range d.runs {
		errs = append(errs, f.Close())
		delete(d.runs, run)
	}
	if d.ledger != nil {
		errs = append(errs, d.ledger.Close())
	}
	if d.lock != nil {
		if err := d.lock.Close(); err != nil {
			errs = append(errs, fmt.Errorf("journal: releasing the daemon lock: %w", err))
		}
		d.lock = nil
	}
	return errors.Join(errs...)
}

// openRun returns the open run's File. d.mu is held.
func (d *Dir) openRun(run string) (*File, error) {
	if d.closed {
		return nil, fmt.Errorf("journal: run %s: %w", run, os.ErrClosed)
	}
	f, ok := d.runs[run]
	if !ok {
		return nil, fmt.Errorf("journal: run %s is not open: %w", run, fs.ErrNotExist)
	}
	return f, nil
}

// appendLedger appends drafts at the ledger's head. d.mu is held, or the Dir
// is not yet shared.
func (d *Dir) appendLedger(drafts ...Draft) ([]Record, error) {
	return d.ledger.Append(d.ledger.Head().Seq, drafts...)
}

func (d *Dir) runOptions(run, root string) Options {
	return Options{
		Run:    run,
		Root:   root,
		Epoch:  d.epoch,
		NoSync: d.opt.NoSync,
		NewID:  d.opt.NewID,
		Now:    d.opt.Now,
		Create: true,
	}
}

func (d *Dir) ledgerPath() string { return filepath.Join(d.home, "ledger.log") }

func (d *Dir) runPath(run string) string { return runPathIn(d.home, run) }

func runPathIn(home, run string) string { return filepath.Join(home, "runs", run, "events.log") }

// repairData describes repair for the ledger, naming the saved bytes by
// their path under home.
func (d *Dir) repairData(run string, r *Repair) repairData {
	saved := r.SavedAs
	if rel, err := filepath.Rel(d.home, saved); err == nil {
		saved = rel
	}
	return repairData{Run: run, Bytes: r.Bytes, SHA256: r.SHA256, SavedAs: saved}
}

// writeLockInfo replaces the content of daemon.lock with this daemon's
// LockInfo.
func (d *Dir) writeLockInfo() error {
	return d.writeLockInfoReady(false)
}

// MarkReady records in daemon.lock that the daemon holding it has finished
// starting. [ProbeLock] reports it as LockInfo.Ready.
func (d *Dir) MarkReady() error {
	return d.writeLockInfoReady(true)
}

func (d *Dir) writeLockInfoReady(ready bool) error {
	b, err := json.Marshal(LockInfo{PID: os.Getpid(), Epoch: d.epoch, Version: d.opt.Version, Ready: ready})
	if err != nil {
		return fmt.Errorf("journal: %w", err)
	}
	if err := d.lock.Truncate(0); err != nil {
		return fmt.Errorf("journal: writing daemon.lock: %w", err)
	}
	if _, err := d.lock.WriteAt(append(b, '\n'), 0); err != nil {
		return fmt.Errorf("journal: writing daemon.lock: %w", err)
	}
	if err := syncFile(d.lock, d.opt.NoSync); err != nil {
		return fmt.Errorf("journal: syncing daemon.lock: %w", err)
	}
	return nil
}

// lockDaemon takes the exclusive flock on home/daemon.lock. The file is
// opened close-on-exec, so no child process inherits the lock.
func lockDaemon(home string) (*os.File, error) {
	path := filepath.Join(home, "daemon.lock")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("journal: opening %s: %w", path, err)
	}
	deadline := time.Now().Add(lockWait)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case err == nil:
			// What the file says is the last holder's; this one has not
			// read its ledger, let alone started.
			if err := f.Truncate(0); err != nil {
				f.Close()
				return nil, fmt.Errorf("journal: clearing %s: %w", path, err)
			}
			return f, nil
		case errors.Is(err, syscall.EINTR):
			continue
		case !errors.Is(err, syscall.EWOULDBLOCK):
			f.Close()
			return nil, fmt.Errorf("journal: locking %s: %w", path, err)
		case time.Now().After(deadline):
			info := readLockInfo(f)
			f.Close()
			return nil, fmt.Errorf("%w: %s is held by another daemon (pid %d, epoch %d)", ErrLocked, path, info.PID, info.Epoch)
		}
		// A probe holds it shared for a moment; try again shortly.
		time.Sleep(5 * time.Millisecond)
	}
}

// ProbeLock reports whether a daemon holds the lock of the data directory at
// home, and what daemon.lock says about it. It takes the lock shared and
// non-blocking on a fresh descriptor and lets go at once, so it never stands
// in a starting daemon's way for more than a moment (OpenDir retries). A
// missing daemon.lock means no daemon: ProbeLock never creates it.
//
// info is whatever daemon.lock holds, which after a daemon has exited
// describes that daemon; if it cannot be parsed it is zero.
func ProbeLock(home string) (held bool, info LockInfo, err error) {
	path := filepath.Join(home, "daemon.lock")
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_CLOEXEC, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return false, LockInfo{}, nil
	}
	if err != nil {
		return false, LockInfo{}, fmt.Errorf("journal: probing %s: %w", path, err)
	}
	defer f.Close()
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	switch {
	case err == nil:
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	case errors.Is(err, syscall.EWOULDBLOCK):
		held = true
	default:
		return false, LockInfo{}, fmt.Errorf("journal: probing %s: %w", path, err)
	}
	return held, readLockInfo(f), nil
}

// readLockInfo parses the content of a daemon.lock, or returns zero.
func readLockInfo(f *os.File) LockInfo {
	var info LockInfo
	b, err := io.ReadAll(io.NewSectionReader(f, 0, 4096))
	if err == nil {
		json.Unmarshal(b, &info)
	}
	return info
}

// mkdirSync makes dir (mode 0700) and any missing parents, and flushes the
// parent of each directory it makes, so that the new directory survives a
// crash.
func mkdirSync(dir string, noSync bool) error {
	if _, err := os.Stat(dir); err == nil {
		return nil
	}
	parent := filepath.Dir(dir)
	if parent != dir {
		if err := mkdirSync(parent, noSync); err != nil {
			return err
		}
	}
	err := os.Mkdir(dir, 0o700)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("journal: %w", err)
	}
	return syncDir(parent, noSync)
}

// sysDraft is a ledger record of the Dir's own.
func sysDraft(typ string, data any) Draft {
	return Draft{Type: typ, Actor: SystemActor, Data: data}
}

// The data of the ledger records the Dir writes and reads. The JSON field
// names are the ledger format.
type (
	startedData struct {
		Epoch     uint64      `json:"epoch"`
		Version   string      `json:"version"`
		PrevClean bool        `json:"prev_clean"`
		Repaired  *repairData `json:"repaired"`
	}
	stoppedData struct {
		Epoch uint64 `json:"epoch"`
	}
	createdData struct {
		Run     string          `json:"run"`
		Genesis json.RawMessage `json:"genesis"`
		// GenesisActor is the genesis record's actor.
		GenesisActor *Actor `json:"genesis_actor,omitempty"`
	}
	anchorData struct {
		Run  string `json:"run"`
		Seq  uint64 `json:"seq"`
		Hash string `json:"hash"`
	}
	repairData struct {
		Run     string `json:"run,omitempty"`
		Bytes   int64  `json:"bytes"`
		SHA256  string `json:"sha256"`
		SavedAs string `json:"saved_as"`
	}
	sealData struct {
		Run        string `json:"run"`
		LastSeq    uint64 `json:"last_seq"`
		Head       string `json:"head"`
		FileSHA256 string `json:"file_sha256"`
		Size       int64  `json:"size"`
	}
)

// sealDataOf describes the sealed journal of run at path, whose head is head.
func sealDataOf(run, path string, head Head) (sealData, error) {
	sum, size, err := fileDigest(path)
	if err != nil {
		return sealData{}, err
	}
	return sealData{Run: run, LastSeq: head.Seq, Head: head.Hash, FileSHA256: sum, Size: size}, nil
}

// fileDigest returns the SHA-256 and length of the file at path.
func fileDigest(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, fmt.Errorf("journal: %w", err)
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, fmt.Errorf("journal: reading %s: %w", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// ledgerRun is what the ledger says about one run.
type ledgerRun struct {
	root    string          // hash of the ledger's run.created: the run's root
	cause   string          // that record's cause
	genesis json.RawMessage // the genesis data it carries
	actor   *Actor          // the genesis actor it carries, if any
	anchors []ledgerAnchor  // in ledger order
	seal    *sealData
	sealSeq uint64 // the ledger seq of run.sealed
}

// ledgerAnchor is a run.anchored record, with its own seq in the ledger.
type ledgerAnchor struct {
	anchorData
	ledgerSeq uint64
}

func (lr *ledgerRun) latestAnchor() *ledgerAnchor {
	if len(lr.anchors) == 0 {
		return nil
	}
	return &lr.anchors[len(lr.anchors)-1]
}

// ledgerState is what replaying the ledger learns.
type ledgerState struct {
	head     Head
	maxEpoch uint64 // the highest epoch a daemon.started declared
	lastType string
	runs     map[string]*ledgerRun
	order    []string // run IDs in creation order
}

// replayLedger reads the ledger at path, which may not exist, and replays
// it. It never writes. Damage, or a ledger record that does not say what its
// type requires, is an error matching ErrCorrupt.
func replayLedger(path string) (*ledgerState, error) {
	st := &ledgerState{head: Head{Hash: ZeroHash}, runs: map[string]*ledgerRun{}}
	rep, err := ReadFile(path, ZeroHash, func(r Record) error {
		st.lastType = r.Type
		bad := func(err error) error {
			return &CorruptError{Seq: r.Seq, Reason: fmt.Sprintf("%s record: %v", r.Type, err)}
		}
		switch r.Type {
		case TypeDaemonStarted:
			var v startedData
			if err := json.Unmarshal(r.Data, &v); err != nil {
				return bad(err)
			}
			st.maxEpoch = max(st.maxEpoch, v.Epoch)
		case TypeRunCreated:
			var v createdData
			if err := json.Unmarshal(r.Data, &v); err != nil {
				return bad(err)
			}
			if v.Run == "" || len(v.Genesis) == 0 || st.runs[v.Run] != nil {
				return bad(errors.New("no run, no genesis, or a run created twice"))
			}
			// The run names a directory under runs/: anything but a run ID
			// could lead elsewhere.
			if prefix, _, err := id.Parse(v.Run); err != nil || prefix != "run" {
				return bad(fmt.Errorf("run %q is not a run ID", v.Run))
			}
			st.runs[v.Run] = &ledgerRun{root: r.Hash, cause: r.Cause, genesis: v.Genesis, actor: v.GenesisActor}
			st.order = append(st.order, v.Run)
		case TypeRunAnchored:
			var v anchorData
			if err := json.Unmarshal(r.Data, &v); err != nil {
				return bad(err)
			}
			lr := st.runs[v.Run]
			if lr == nil {
				return bad(fmt.Errorf("run %q was never created", v.Run))
			}
			lr.anchors = append(lr.anchors, ledgerAnchor{anchorData: v, ledgerSeq: r.Seq})
		case TypeRunSealed:
			var v sealData
			if err := json.Unmarshal(r.Data, &v); err != nil {
				return bad(err)
			}
			lr := st.runs[v.Run]
			if lr == nil {
				return bad(fmt.Errorf("run %q was never created", v.Run))
			}
			lr.seal, lr.sealSeq = &v, r.Seq
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	st.head = rep.Head
	return st, nil
}
