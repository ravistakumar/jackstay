package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"github.com/jackstay-run/jackstay/internal/journal"
)

// Store is where the engine keeps journals: the run journals and the
// ledger. The data directory (package internal/journal) is the store now; a
// database may be one later. Errors match the journal package's:
// journal.ErrConflict for a wrong expect or a run that already exists,
// journal.ErrSealed for an append to a sealed run, fs.ErrNotExist for a run
// that is not there.
type Store interface {
	// Epoch is the daemon epoch stamped on every record this store writes.
	Epoch() uint64
	// Ledger is the head of the ledger: what run.recovered cites.
	Ledger() journal.Head
	// Runs lists the open runs: created, not sealed, not quarantined.
	Runs() []string
	// CreateRun creates run, ledger first (run.created with ledgerData),
	// then its journal with genesis as the first record, which it returns.
	CreateRun(run string, ledgerData map[string]any, genesis journal.Draft) (journal.Record, error)
	// Append appends drafts to the open run's journal after seq expect and
	// returns the records, durable when it returns.
	Append(run string, expect uint64, drafts []journal.Draft) ([]journal.Record, error)
	// Read calls fn for every record of the run's journal, in order, the
	// chain verified. It reads sealed runs too.
	Read(run string, fn func(journal.Record) error) error
	// Anchor records the run's current head in the ledger.
	Anchor(run string) error
	// Seal seals the run, whose terminal record is appended: it takes no
	// more appends and leaves Runs.
	Seal(run string) error
	// AppendLedger appends drafts to the ledger, such as a command.rejected
	// for a run that is not open, and returns the records, durable.
	AppendLedger(drafts ...journal.Draft) ([]journal.Record, error)
	// ReadLedger calls fn for every record of the ledger, in order, the
	// chain verified. Open reads it to answer redelivered commands whose
	// outcome went into the ledger.
	ReadLedger(fn func(journal.Record) error) error
	// Close closes the store; clean records an orderly stop.
	Close(clean bool) error
}

// NewDirStore returns a Store over the data directory d, opened at home
// (the ledger is read from home/ledger.log).
func NewDirStore(d *journal.Dir, home string) Store { return dirStore{d, home} }

type dirStore struct {
	d    *journal.Dir
	home string
}

func (s dirStore) Epoch() uint64        { return s.d.Epoch() }
func (s dirStore) Ledger() journal.Head { return s.d.Ledger() }
func (s dirStore) Runs() []string       { return s.d.Runs() }

func (s dirStore) CreateRun(run string, ledgerData map[string]any, genesis journal.Draft) (journal.Record, error) {
	if _, err := s.d.CreateRun(run, ledgerData, genesis); err != nil {
		return journal.Record{}, err
	}
	var first journal.Record
	errStop := errors.New("stop")
	err := s.d.ReadRun(run, func(r journal.Record) error {
		first = r
		return errStop
	})
	if err != nil && !errors.Is(err, errStop) {
		return journal.Record{}, fmt.Errorf("engine: reading the genesis of run %s: %w", run, err)
	}
	return first, nil
}

func (s dirStore) Append(run string, expect uint64, drafts []journal.Draft) ([]journal.Record, error) {
	f, ok := s.d.Run(run)
	if !ok {
		return nil, fmt.Errorf("engine: run %s is not open: %w", run, fs.ErrNotExist)
	}
	return f.Append(expect, drafts...)
}

func (s dirStore) Read(run string, fn func(journal.Record) error) error {
	return s.d.ReadRun(run, fn)
}

func (s dirStore) Anchor(run string) error { return s.d.Anchor(run) }
func (s dirStore) Seal(run string) error   { return s.d.SealRun(run) }

// AppendLedger appends at the ledger's head, retrying if another writer got
// in between reading the head and appending.
func (s dirStore) AppendLedger(drafts ...journal.Draft) ([]journal.Record, error) {
	var err error
	for range 10 {
		var recs []journal.Record
		recs, err = s.d.AppendLedger(s.d.Ledger().Seq, drafts...)
		if !errors.Is(err, journal.ErrConflict) {
			return recs, err
		}
	}
	return nil, err
}

// ReadLedger reads the ledger file. The daemon is its only writer and
// appends whole frames, so a reader sees a verified prefix of it.
func (s dirStore) ReadLedger(fn func(journal.Record) error) error {
	_, err := journal.ReadFile(filepath.Join(s.home, "ledger.log"), journal.ZeroHash, fn)
	return err
}

func (s dirStore) Close(clean bool) error { return s.d.Close(clean) }
