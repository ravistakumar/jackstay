package engine

import (
	"fmt"

	"github.com/jackstay-run/jackstay/internal/journal"
)

// recover loads and starts every open run of the store.
func (e *Engine) recover() error {
	for _, run := range e.opt.Store.Runs() {
		a := e.load(run)
		a.publish()
		if err := e.start(a); err != nil {
			return err
		}
	}
	return nil
}

// load folds the run's journal into a new actor. A journal that cannot be
// read or folded poisons the actor. A run that is not over and whose last
// record is from an earlier epoch gets run.recovered, its first record in
// this epoch, citing the ledger's head; if that append fails the actor is
// poisoned too.
func (e *Engine) load(run string) *actor {
	a := newActor(e, run)
	if err := e.opt.Store.Read(run, a.fold); err != nil {
		a.setPoison(fmt.Errorf("engine: run %s: recovering: %w", run, err))
		return a
	}
	if a.s.Status == StatusNone {
		a.setPoison(fmt.Errorf("engine: run %s: recovering: the journal is empty", run))
		return a
	}
	epoch := e.opt.Store.Epoch()
	if a.s.Status.Terminal() || a.s.Epoch >= epoch {
		return a
	}
	ledger := e.opt.Store.Ledger()
	d := journal.Draft{
		Type: EventRunRecovered, TS: e.now(), Actor: journal.SystemActor,
		Data: RunRecovered{Epoch: epoch, LedgerSeq: ledger.Seq, LedgerHash: ledger.Hash},
	}
	a.append([]journal.Draft{d})
	return a
}
