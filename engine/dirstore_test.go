package engine_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackstay-run/jackstay/engine"
	"github.com/jackstay-run/jackstay/engine/enginetest"
	"github.com/jackstay-run/jackstay/internal/journal"
)

// waitUntil polls cond until it holds, failing the test after 10s.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func readAll(t *testing.T, s engine.Store, run string) []journal.Record {
	t.Helper()
	var recs []journal.Record
	if err := s.Read(run, func(r journal.Record) error { recs = append(recs, r); return nil }); err != nil {
		t.Fatalf("Read(%s): %v", run, err)
	}
	return recs
}

// The engine over the real data directory: a run to completion, sealed and
// verifiable; and a run recovered in the next epoch.
func TestDirStoreEndToEnd(t *testing.T) {
	home := t.TempDir()
	opts := journal.DirOptions{Version: "test", NoSync: true}
	d, err := journal.OpenDir(home, opts)
	if err != nil {
		t.Fatal(err)
	}
	store := engine.NewDirStore(d, home)
	sup := enginetest.NewFakeSupervisor()
	defer sup.Close()
	sup.Script("hang", enginetest.Script{Hang: true})
	opt := engine.Options{Store: store, Supervisor: sup, Effects: enginetest.NewFakeEffects(), Logf: t.Logf}
	eng, err := engine.Open(context.Background(), opt)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, eng: eng}

	run := h.create(wfE2E)
	var gate engine.Gate
	waitUntil(t, "the gate", func() bool {
		s, _ := eng.State(run)
		g, ok := s.Gates["approve.1"]
		gate = g
		return ok
	})
	wantOK(t, h.submit(command(run, engine.CmdGateDecide, engine.GateDecideArgs{Gate: "approve.1", Choice: "approve", Seen: gate.Subject.Digest})))
	waitUntil(t, "the run to be sealed", func() bool {
		s, ok := eng.State(run)
		return ok && s.Status == engine.StatusCompleted && len(d.Runs()) == 0
	})
	if rep, err := journal.Verify(home, run); err != nil || !rep.Sealed {
		t.Fatalf("Verify = %+v, %v", rep, err)
	}
	replay(t, readAll(t, store, run))

	// A run whose attempt hangs survives a restart of the daemon.
	hang := h.create(`{"version": 1, "stages": [{"id": "wait", "type": "command", "run": ["hang"]}]}`)
	waitUntil(t, "the attempt to start", func() bool {
		s, _ := eng.State(hang)
		return s.Attempts["wait.1.a1"].Status == engine.AttemptStatusRunning
	})
	eng.Close()
	if err := d.Close(false); err != nil {
		t.Fatal(err)
	}
	if d, err = journal.OpenDir(home, opts); err != nil {
		t.Fatal(err)
	}
	defer d.Close(true)
	store = engine.NewDirStore(d, home)
	opt.Store = store
	if eng, err = engine.Open(context.Background(), opt); err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	h.eng = eng
	recs := readAll(t, store, hang)
	if last := recs[len(recs)-1]; last.Type != engine.EventRunRecovered || last.Epoch != 2 {
		t.Fatalf("last record %s in epoch %d", last.Type, last.Epoch)
	}
	wantOK(t, h.submit(command(hang, engine.CmdRunCancel, engine.CancelArgs{})))
	waitUntil(t, "the run to be cancelled", func() bool {
		s, ok := eng.State(hang)
		return ok && s.Status == engine.StatusCancelled && len(d.Runs()) == 0
	})
	if n := sup.Starts(engine.AttemptRef{Run: hang, Stage: "wait", Visit: 1, N: 1}); n != 1 {
		t.Fatalf("starts = %d", n)
	}
	replay(t, readAll(t, store, hang))
}
