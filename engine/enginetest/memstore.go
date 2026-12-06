// Package enginetest holds in-memory fakes of the engine's seams, for tests
// of the engine and of the code built on it: a Store with no files
// (MemStore), a Supervisor that runs scripted pretend attempts
// (FakeSupervisor), and an Effects that keeps a pretend world
// (FakeEffects).
//
// The fakes model crashes. MemStore keeps its records when the engine over it
// is dropped and can be told to go down after a given number of writes;
// FakeSupervisor's attempts and FakeEffects' world outlive any engine, as a
// child process and a git repository outlive a daemon.
package enginetest

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/id"
	"github.com/ravistakumar/jackstay/internal/journal"
)

// ErrCrashed is what a MemStore that has gone down returns.
var ErrCrashed = errors.New("enginetest: the store crashed")

// MemStore is an engine.Store in memory. Records are built with
// journal.Build, chained from a ledger record as in the data directory, and
// read back through journal.Scan, so they are verified as a file would be.
//
// A crash is modelled by CrashAfter(n) or CrashBefore(n). With CrashAfter
// the n-th write from then on is made durable, but its caller gets
// ErrCrashed, as if the process died right after the fsync; with
// CrashBefore the n-th write is lost, as if the process died before it.
// Either way every later write fails with ErrCrashed and changes nothing.
// The test then drops the engine and calls Restart, which starts a new
// epoch, and opens a new engine on the same MemStore. Writes are CreateRun,
// Append, Anchor, Seal and AppendLedger.
type MemStore struct {
	mu      sync.Mutex
	epoch   uint64
	ledger  []journal.Record
	runs    map[string]*memRun
	order   []string
	writes  int
	crashAt int  // the write count at which the store goes down; 0: never
	durable bool // whether the write at crashAt is kept
	down    bool
	delay   time.Duration
	cdelay  time.Duration
	now     func() time.Time
}

type memRun struct {
	root   string
	recs   []journal.Record
	sealed bool
}

// NewMemStore returns an empty store in epoch 1, whose ledger starts with
// daemon.started.
func NewMemStore() *MemStore {
	m := &MemStore{runs: map[string]*memRun{}, now: time.Now}
	m.startEpoch()
	return m
}

// startEpoch begins the next epoch. m.mu is held or m is not shared yet.
func (m *MemStore) startEpoch() {
	m.epoch++
	m.down = false
	m.crashAt = 0
	if _, err := m.appendLedger(journal.Draft{Type: journal.TypeDaemonStarted, Actor: journal.SystemActor,
		Data: map[string]any{"epoch": m.epoch}}); err != nil {
		panic(err)
	}
}

// Restart brings a crashed (or running) store back as a new daemon would:
// the next epoch, up and writable, with every durable record kept.
func (m *MemStore) Restart() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.startEpoch()
}

// CrashAfter makes the n-th write from now (n >= 1) the last: it is made
// durable and returns ErrCrashed, and the store is down until Restart.
func (m *MemStore) CrashAfter(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.crashAt, m.durable = m.writes+n, true
}

// CrashBefore makes the store go down at the n-th write from now (n >= 1):
// that write is not made and returns ErrCrashed, and the store is down
// until Restart.
func (m *MemStore) CrashBefore(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.crashAt, m.durable = m.writes+n, false
}

// Down reports whether the store has crashed and not been restarted.
func (m *MemStore) Down() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.down
}

// Writes counts the writes made so far, across epochs.
func (m *MemStore) Writes() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.writes
}

// SetAppendDelay makes every Append sleep d first: a slow disk.
func (m *MemStore) SetAppendDelay(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.delay = d
}

// SetCreateDelay makes every CreateRun sleep d after the run is durable,
// before it returns: a window in which the run exists and its creator has
// not heard so.
func (m *MemStore) SetCreateDelay(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cdelay = d
}

// Records returns a copy of the run's journal.
func (m *MemStore) Records(run string) []journal.Record {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.runs[run]; ok {
		return slices.Clone(r.recs)
	}
	return nil
}

// LedgerRecords returns a copy of the ledger.
func (m *MemStore) LedgerRecords() []journal.Record {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.ledger)
}

// Sealed reports whether the run is sealed.
func (m *MemStore) Sealed(run string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.runs[run]
	return ok && r.sealed
}

// write counts a write and says whether to make it (and whether to then
// report the crash). m.mu is held.
func (m *MemStore) write() (do, crash bool) {
	if m.down {
		return false, false
	}
	m.writes++
	if m.crashAt != 0 && m.writes >= m.crashAt {
		m.down = true
		return m.durable, true
	}
	return true, false
}

func (m *MemStore) newID() string { return id.New("evt") }

func (m *MemStore) appendLedger(drafts ...journal.Draft) ([]journal.Record, error) {
	head := journal.Head{Hash: journal.ZeroHash}
	if n := len(m.ledger); n > 0 {
		head = m.ledger[n-1].Head()
	}
	recs, err := m.build(head, "", drafts)
	if err != nil {
		return nil, err
	}
	m.ledger = append(m.ledger, recs...)
	return recs, nil
}

func (m *MemStore) build(head journal.Head, run string, drafts []journal.Draft) ([]journal.Record, error) {
	var recs []journal.Record
	for _, d := range drafts {
		if d.TS.IsZero() {
			d.TS = m.now()
		}
		r, err := journal.Build(head, run, m.epoch, d, m.newID)
		if err != nil {
			return nil, err
		}
		recs = append(recs, r)
		head = r.Head()
	}
	return recs, nil
}

// Epoch implements engine.Store.
func (m *MemStore) Epoch() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.epoch
}

// Ledger implements engine.Store.
func (m *MemStore) Ledger() journal.Head {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ledger[len(m.ledger)-1].Head()
}

// Runs implements engine.Store.
func (m *MemStore) Runs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, run := range m.order {
		if !m.runs[run].sealed {
			out = append(out, run)
		}
	}
	return out
}

// CreateRun implements engine.Store.
func (m *MemStore) CreateRun(run string, ledgerData map[string]any, genesis journal.Draft) (journal.Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.runs[run]; ok {
		return journal.Record{}, fmt.Errorf("%w: run %s already exists", journal.ErrConflict, run)
	}
	do, crash := m.write()
	if !do {
		return journal.Record{}, ErrCrashed
	}
	fields := maps.Clone(ledgerData)
	if fields == nil {
		fields = map[string]any{}
	}
	fields["run"] = run
	fields["genesis"] = genesis.Data
	lrecs, err := m.appendLedger(journal.Draft{Type: journal.TypeRunCreated, Actor: journal.SystemActor, Cause: genesis.Cause, Data: fields})
	if err != nil {
		return journal.Record{}, err
	}
	if genesis.Type == "" {
		genesis.Type = journal.TypeRunCreated
	}
	recs, err := m.build(journal.Head{Hash: lrecs[0].Hash}, run, []journal.Draft{genesis})
	if err != nil {
		return journal.Record{}, err
	}
	m.runs[run] = &memRun{root: lrecs[0].Hash, recs: recs}
	m.order = append(m.order, run)
	if crash {
		return journal.Record{}, ErrCrashed
	}
	if d := m.cdelay; d > 0 {
		m.mu.Unlock()
		time.Sleep(d)
		m.mu.Lock()
	}
	return recs[0], nil
}

// Append implements engine.Store.
func (m *MemStore) Append(run string, expect uint64, drafts []journal.Draft) ([]journal.Record, error) {
	m.mu.Lock()
	delay := m.delay
	m.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.runs[run]
	switch {
	case !ok:
		return nil, fmt.Errorf("enginetest: no run %s: %w", run, fs.ErrNotExist)
	case r.sealed:
		return nil, fmt.Errorf("enginetest: run %s: %w", run, journal.ErrSealed)
	case uint64(len(r.recs)) != expect:
		return nil, fmt.Errorf("%w: run %s is at seq %d, not %d", journal.ErrConflict, run, len(r.recs), expect)
	}
	do, crash := m.write()
	if !do {
		return nil, ErrCrashed
	}
	recs, err := m.build(r.recs[len(r.recs)-1].Head(), run, drafts)
	if err != nil {
		return nil, err
	}
	r.recs = append(r.recs, recs...)
	if crash {
		return nil, ErrCrashed
	}
	return recs, nil
}

// Read implements engine.Store: it frames the run's records and scans them
// from the run's root, as reading a file would.
func (m *MemStore) Read(run string, fn func(journal.Record) error) error {
	m.mu.Lock()
	r, ok := m.runs[run]
	var buf bytes.Buffer
	var root string
	if ok {
		root = r.root
		for _, rec := range r.recs {
			buf.Write(journal.Frame(rec))
		}
	}
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("enginetest: no run %s: %w", run, fs.ErrNotExist)
	}
	_, err := journal.Scan(&buf, root, fn)
	return err
}

// Anchor implements engine.Store.
func (m *MemStore) Anchor(run string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.runs[run]
	if !ok || r.sealed {
		return fmt.Errorf("enginetest: run %s is not open: %w", run, fs.ErrNotExist)
	}
	do, crash := m.write()
	if !do {
		return ErrCrashed
	}
	h := r.recs[len(r.recs)-1]
	if _, err := m.appendLedger(journal.Draft{Type: journal.TypeRunAnchored, Actor: journal.SystemActor,
		Data: map[string]any{"run": run, "seq": h.Seq, "hash": h.Hash}}); err != nil {
		return err
	}
	if crash {
		return ErrCrashed
	}
	return nil
}

// Seal implements engine.Store.
func (m *MemStore) Seal(run string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.runs[run]
	if !ok || r.sealed {
		return fmt.Errorf("enginetest: run %s is not open: %w", run, fs.ErrNotExist)
	}
	do, crash := m.write()
	if !do {
		return ErrCrashed
	}
	r.sealed = true
	h := r.recs[len(r.recs)-1]
	if _, err := m.appendLedger(journal.Draft{Type: journal.TypeRunSealed, Actor: journal.SystemActor,
		Data: map[string]any{"run": run, "last_seq": h.Seq, "head": h.Hash}}); err != nil {
		return err
	}
	if crash {
		return ErrCrashed
	}
	return nil
}

// AppendLedger implements engine.Store.
func (m *MemStore) AppendLedger(drafts ...journal.Draft) ([]journal.Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	do, crash := m.write()
	if !do {
		return nil, ErrCrashed
	}
	recs, err := m.appendLedger(drafts...)
	if err != nil {
		return nil, err
	}
	if crash {
		return nil, ErrCrashed
	}
	return recs, nil
}

// ReadLedger implements engine.Store: it scans the ledger as a file would
// be read.
func (m *MemStore) ReadLedger(fn func(journal.Record) error) error {
	m.mu.Lock()
	var buf bytes.Buffer
	for _, rec := range m.ledger {
		buf.Write(journal.Frame(rec))
	}
	m.mu.Unlock()
	_, err := journal.Scan(&buf, journal.ZeroHash, fn)
	return err
}

// Close implements engine.Store. It changes nothing: the records stay.
func (m *MemStore) Close(clean bool) error { return nil }

var _ engine.Store = (*MemStore)(nil)
