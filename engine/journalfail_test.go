package engine_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"

	"github.com/jackstay-run/jackstay/engine"
	"github.com/jackstay-run/jackstay/engine/enginetest"
	"github.com/jackstay-run/jackstay/internal/journal"
)

// failingStore is a MemStore whose Anchor or Seal fails as a journal whose
// write failed does (journal.ErrFailed).
type failingStore struct {
	*enginetest.MemStore
	anchor, seal bool
}

func (s *failingStore) Anchor(run string) error {
	if s.anchor {
		return fmt.Errorf("%w: writing ledger.log: no space left on device", journal.ErrFailed)
	}
	return s.MemStore.Anchor(run)
}

func (s *failingStore) Seal(run string) error {
	if s.seal {
		return fmt.Errorf("%w: writing ledger.log: no space left on device", journal.ErrFailed)
	}
	return s.MemStore.Seal(run)
}

// A failed journal write in the anchor after a gate decision, or in the
// seal, poisons the run, so that the daemon sees it (Poisoned) and fails
// closed, instead of only being logged. Task 10 review I-1.
func TestFailedAnchorOrSealPoisonsTheRun(t *testing.T) {
	for _, tc := range []struct {
		name         string
		anchor, seal bool
	}{{"anchor", true, false}, {"seal", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t)
				fs := &failingStore{MemStore: h.store, anchor: tc.anchor, seal: tc.seal}
				h.opt.Store = fs
				h.open()
				defer h.done()
				run := h.create(wfE2E)
				synctest.Wait()
				g := h.state(run).Gates["approve.1"]
				approve := command(run, engine.CmdGateDecide, engine.GateDecideArgs{Gate: "approve.1", Choice: "approve", Seen: g.Subject.Digest})
				r, err := h.eng.Submit(context.Background(), approve)
				if tc.anchor {
					// The decision is journaled, but its anchor is not: the
					// command is not answered, and stays for the next daemon.
					if !errors.Is(err, journal.ErrFailed) {
						t.Fatalf("Submit = %+v, %v; want journal.ErrFailed", r, err)
					}
				} else {
					if err != nil {
						t.Fatal(err)
					}
					wantOK(t, r)
				}
				synctest.Wait()
				if err := h.eng.Poisoned(run); !errors.Is(err, journal.ErrFailed) {
					t.Fatalf("Poisoned = %v, want journal.ErrFailed; journal %v", err, h.types(run))
				}
				if tc.anchor && len(h.ofType(run, engine.EventStageEntered)) != 2 {
					t.Fatalf("the run went on after its anchor failed: %v", h.types(run))
				}
			})
		})
	}
}
