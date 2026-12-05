package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackstay-run/jackstay/engine"
	"github.com/jackstay-run/jackstay/engine/enginetest"
	"github.com/jackstay-run/jackstay/internal/id"
	"github.com/jackstay-run/jackstay/internal/journal"
)

// ledgerCauses counts the ledger records carrying cause.
func (h *harness) ledgerCauses(cause string) int {
	n := 0
	for _, r := range h.store.LedgerRecords() {
		if r.Cause == cause {
			n++
		}
	}
	return n
}

// Commands answered in the ledger (unknown run, bad run.create, daemon.stop)
// get the same answer when redelivered, across a restart, and the ledger
// gets one outcome each.
func TestLedgerAnswersAreDeduplicated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.open()
		defer h.done()
		unknown := command(id.New("run"), engine.CmdRunCancel, engine.CancelArgs{})
		bad := createCommand(t, wfE2E)
		bad.Args = json.RawMessage(`{"nonsense": 1}`)
		stop := engine.Command{ID: id.New("cmd"), Type: engine.CmdDaemonStop, Actor: person}
		cmds := []engine.Command{unknown, bad, stop}
		first := map[string]engine.Reply{}
		for _, c := range cmds {
			first[c.ID] = h.submit(c)
		}
		wantRejected(t, first[unknown.ID], "not_found")
		wantRejected(t, first[bad.ID], "bad_command")
		wantOK(t, first[stop.ID])
		for round := range 2 {
			if round == 1 {
				h.crash()
				h.store.Restart()
				h.open()
			}
			for _, c := range cmds {
				if again := h.submit(c); !reflect.DeepEqual(again, first[c.ID]) {
					t.Fatalf("round %d: %s answered %+v, first %+v", round, c.Type, again, first[c.ID])
				}
				if n := h.ledgerCauses("cmd:" + c.ID); n != 1 {
					t.Fatalf("round %d: %s has %d ledger outcomes", round, c.Type, n)
				}
			}
		}
	})
}

// A command for a poisoned run is not answered durably: Submit fails with
// ErrPoisoned and nothing is journaled, so it can be retried once the run is
// repaired.
func TestPoisonedRunCommandNotJournaled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.sup.Script("build", enginetest.Script{Hang: true})
		h.open()
		run := h.create(wfE2E)
		synctest.Wait()
		h.crash()
		recs := h.store.Records(run)
		if _, err := h.store.Append(run, uint64(len(recs)), []journal.Draft{{
			Type: engine.EventAttemptExited, Actor: journal.SystemActor, Stage: "build", Visit: 1, Attempt: 9,
		}}); err != nil {
			t.Fatal(err)
		}
		h.open()
		defer h.done()
		synctest.Wait()
		c := command(run, engine.CmdRunCancel, engine.CancelArgs{})
		if _, err := h.eng.Submit(context.Background(), c); !errors.Is(err, engine.ErrPoisoned) {
			t.Fatalf("Submit = %v, want ErrPoisoned", err)
		}
		if n := h.ledgerCauses("cmd:" + c.ID); n != 0 {
			t.Fatalf("ledger outcomes = %d", n)
		}
	})
}

// A command for a run that is being created waits for the creation instead
// of being rejected as not_found.
func TestCommandDuringCreateIsNotRejected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.store.SetCreateDelay(time.Second)
		h.open()
		defer h.done()
		create := createCommand(t, wfE2E)
		run, _ := engine.RunIDFor(create.ID)
		go h.eng.Submit(context.Background(), create)
		synctest.Wait() // CreateRun is durable and sleeping
		if len(h.store.Records(run)) != 1 {
			t.Fatal("the run is not created yet")
		}
		r := h.submit(command(run, engine.CmdRunCancel, engine.CancelArgs{}))
		wantOK(t, r)
	})
}

// A supervisor error is not an attempt.lost: the attempt is followed again
// after 1s, 2s, 4s ... and here starts on the fourth call.
func TestSupervisorErrorsBackOffNotLost(t *testing.T) {
	for _, fault := range []error{errors.New("shim unreachable"), nil} {
		synctest.Test(t, func(t *testing.T) {
			h := newHarness(t)
			h.sup.FollowFaults(3, fault)
			h.open()
			defer h.done()
			run := h.create(wfE2E)
			time.Sleep(time.Minute)
			synctest.Wait()
			if n := len(h.ofType(run, engine.EventAttemptLost)); n != 0 {
				t.Fatalf("fault %v: attempt.lost records = %d; journal %v", fault, n, h.types(run))
			}
			if _, ok := h.state(run).Gates["approve.1"]; !ok {
				t.Fatalf("fault %v: journal %v", fault, h.types(run))
			}
			calls := h.sup.FollowCalls(engine.AttemptRef{Run: run, Stage: "build", Visit: 1, N: 1})
			if len(calls) != 4 {
				t.Fatalf("fault %v: follow calls at %v", fault, calls)
			}
			for i, gap := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
				if got := calls[i+1].Sub(calls[i]); got != gap {
					t.Fatalf("fault %v: gap %d = %s, want %s", fault, i, got, gap)
				}
			}
		})
	}
}

// The backoff is capped at 30s.
func TestSupervisorBackoffCapped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.sup.FollowFaults(8, errors.New("down"))
		h.open()
		defer h.done()
		run := h.create(wfE2E)
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		calls := h.sup.FollowCalls(engine.AttemptRef{Run: run, Stage: "build", Visit: 1, N: 1})
		if len(calls) != 9 {
			t.Fatalf("follow calls = %d", len(calls))
		}
		if got := calls[8].Sub(calls[7]); got != 30*time.Second {
			t.Fatalf("last gap = %s, want 30s", got)
		}
	})
}
