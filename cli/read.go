package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/id"
	"github.com/ravistakumar/jackstay/internal/journal"
)

// ledgerRun is what the ledger says about one run.
type ledgerRun struct {
	ID string
	// Root is the hash of the ledger's run.created record: the prev of the
	// run's genesis.
	Root      string
	CreatedAt time.Time
	Sealed    bool
	SealedAt  time.Time
}

// ledgerView is the ledger, read with no lock.
type ledgerView struct {
	Runs []*ledgerRun // in the order the ledger created them
	byID map[string]*ledgerRun
	// Records is how many good records the ledger has.
	Records uint64
}

// readLedger reads home/ledger.log. A data directory with no ledger yet has
// no runs.
func readLedger(home string) (*ledgerView, error) {
	v := &ledgerView{byID: map[string]*ledgerRun{}}
	rep, err := journal.ReadFile(filepath.Join(home, "ledger.log"), journal.ZeroHash, func(r journal.Record) error {
		var d struct {
			Run string `json:"run"`
		}
		switch r.Type {
		case journal.TypeRunCreated:
			// A run that is not a run ID would name a journal outside runs/.
			if json.Unmarshal(r.Data, &d) == nil && validRunID(d.Run) && v.byID[d.Run] == nil {
				lr := &ledgerRun{ID: d.Run, Root: r.Hash, CreatedAt: r.TS}
				v.Runs = append(v.Runs, lr)
				v.byID[d.Run] = lr
			}
		case journal.TypeRunSealed:
			if json.Unmarshal(r.Data, &d) == nil && v.byID[d.Run] != nil {
				v.byID[d.Run].Sealed, v.byID[d.Run].SealedAt = true, r.TS
			}
		}
		return nil
	})
	v.Records = rep.Records
	if errors.Is(err, fs.ErrNotExist) {
		return v, nil
	}
	if err != nil {
		return v, fmt.Errorf("cli: reading the ledger: %w", err)
	}
	return v, nil
}

// resolve finds the run arg names: its ID, or a prefix (with or without
// "run_") or suffix of exactly one ID. A suffix is what a person sees at the
// end of the run's branch name. The branch name itself names its run.
func (l *ledgerView) resolve(arg string) (*ledgerRun, error) {
	if lr := l.byID[arg]; lr != nil {
		return lr, nil
	}
	// A branch, jackstay/<slug>-<id4>, ends with the end of the run's ID.
	if b, ok := strings.CutPrefix(arg, "jackstay/"); ok {
		if i := strings.LastIndex(b, "-"); i >= 0 && i < len(b)-1 {
			arg = b[i+1:]
		}
	}
	var found []*ledgerRun
	if arg != "" {
		for _, lr := range l.Runs {
			bare := strings.TrimPrefix(lr.ID, "run_")
			if strings.HasPrefix(lr.ID, arg) || strings.HasPrefix(bare, arg) || strings.HasSuffix(lr.ID, arg) {
				found = append(found, lr)
			}
		}
	}
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("no run %q", arg)
	case 1:
		return found[0], nil
	}
	return nil, fmt.Errorf("%q names %d runs; give more of the ID", arg, len(found))
}

// runView is a run's journal, read with no lock, and its state.
type runView struct {
	*ledgerRun
	Records []journal.Record
	// State is the fold of Records by engine.Evolve. A record of a type
	// this version does not know is skipped (engine.Skip) and listed in
	// Skipped; the fold goes on after it. If Evolve or Skip refused a
	// record, FoldErr says why and State is the fold of the records before
	// it.
	State   engine.RunState
	Skipped []journal.Record
	FoldErr error
}

// open reads lr's journal under home. A run the ledger created whose
// journal is not written yet has no records.
func (lr *ledgerRun) open(home string) (*runView, error) {
	v := &runView{ledgerRun: lr}
	_, err := journal.ReadFile(runPath(home, lr.ID), lr.Root, func(r journal.Record) error {
		v.Records = append(v.Records, r)
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return v, nil
	}
	if err != nil {
		return v, fmt.Errorf("cli: reading run %s: %w", lr.ID, err)
	}
	v.State, v.Skipped, v.FoldErr = fold(v.Records)
	return v, nil
}

// skipNote is the note a reader gives for a record it skipped.
func skipNote(r journal.Record) string {
	return fmt.Sprintf("unknown type %s at seq %d, skipped", r.Type, r.Seq)
}

// fold folds recs as a reader does: with engine.Evolve, skipping (with
// engine.Skip) each record whose type engine.IsKnownType does not know, so
// a journal a later version wrote can still be read. It stops at the first
// record it cannot fold or skip, and returns the state before it and why.
func fold(recs []journal.Record) (s engine.RunState, skipped []journal.Record, err error) {
	for _, r := range recs {
		var n engine.RunState
		if engine.IsKnownType(r.Type) {
			n, err = engine.Evolve(s, r)
		} else {
			n, err = engine.Skip(s, r)
			if err == nil {
				skipped = append(skipped, r)
			}
		}
		if err != nil {
			return s, skipped, err
		}
		s = n
	}
	return s, skipped, nil
}

// loadRun reads the run arg names in home.
func loadRun(home, arg string) (*runView, error) {
	l, err := readLedger(home)
	if err != nil {
		return nil, err
	}
	lr, err := l.resolve(arg)
	if err != nil {
		return nil, err
	}
	return lr.open(home)
}

// runPath is the path of run's journal.
func runPath(home, run string) string { return filepath.Join(home, "runs", run, "events.log") }

// short returns the first 7 characters of a SHA, for people.
func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// statusWord is how a run's state is shown: its status, or "creating"
// before its genesis is written.
func statusWord(s engine.RunState) string {
	if s.Status == engine.StatusNone {
		return "creating"
	}
	return string(s.Status)
}

// validRunID reports whether s is a run ID, and so names a directory under
// runs/ and nowhere else.
func validRunID(s string) bool {
	prefix, _, err := id.Parse(s)
	return err == nil && prefix == "run"
}
