package engine_test

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/id"
	"github.com/ravistakumar/jackstay/internal/journal"
)

func (h *harness) reject(c engine.Command, reason string) engine.Reply {
	h.t.Helper()
	r, err := h.eng.Reject(context.Background(), c, reason)
	if err != nil {
		h.t.Fatalf("Reject(%s): %v", c.Type, err)
	}
	if r.ID != c.ID {
		h.t.Fatalf("Reply.ID = %q, want %q", r.ID, c.ID)
	}
	return r
}

// rejections returns the command.rejected records carrying c's cause in
// recs, decoded.
func rejections(t *testing.T, recs []journal.Record, c engine.Command) []engine.CommandRejected {
	t.Helper()
	var out []engine.CommandRejected
	for _, r := range recs {
		if r.Type != engine.EventCommandRejected || r.Cause != "cmd:"+c.ID {
			continue
		}
		var d engine.CommandRejected
		if err := json.Unmarshal(r.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

// A run.create the daemon refused is rejected in the ledger with the
// daemon's own reason, once, across redeliveries and a restart; Submit of
// the same command afterwards gets the same answer.
func TestRejectCreateInLedger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.open()
		defer h.done()
		c := createCommand(t, wfE2E)
		c.Args = json.RawMessage(`{}`)
		const reason = "daemon: invalid run.create: gitws: not a git repository: /tmp/x"
		first := h.reject(c, reason)
		wantRejected(t, first, "bad_command")
		if first.Error.Message != reason {
			t.Fatalf("reply message %q, want %q", first.Error.Message, reason)
		}
		for round := range 2 {
			if round == 1 {
				h.crash()
				h.store.Restart()
				h.open()
			}
			if again := h.reject(c, "another reason"); !reflect.DeepEqual(again, first) {
				t.Fatalf("round %d: Reject again = %+v, first %+v", round, again, first)
			}
			if again := h.submit(c); !reflect.DeepEqual(again, first) {
				t.Fatalf("round %d: Submit after Reject = %+v, first %+v", round, again, first)
			}
			rej := rejections(t, h.store.LedgerRecords(), c)
			if len(rej) != 1 || rej[0].Reason != reason || rej[0].Command != engine.CmdRunCreate || rej[0].Code != "bad_command" {
				t.Fatalf("round %d: ledger rejections %+v", round, rej)
			}
		}
		run, _ := engine.RunIDFor(c.ID)
		if rej := rejections(t, h.store.LedgerRecords(), c); rej[0].Run != run {
			t.Fatalf("rejection names run %q, want %q", rej[0].Run, run)
		}
	})
}

// A command already answered is answered from its outcome: Reject of a
// run.create that made its run returns the creation and appends nothing.
func TestRejectAfterCreateAnswersFromTheRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.open()
		defer h.done()
		c := createCommand(t, wfE2E)
		first := h.submit(c)
		wantOK(t, first)
		n := len(h.store.LedgerRecords())
		if again := h.reject(c, "too late"); !reflect.DeepEqual(again, first) {
			t.Fatalf("Reject after create = %+v, want %+v", again, first)
		}
		if len(h.store.LedgerRecords()) != n {
			t.Fatal("Reject appended to the ledger")
		}
	})
}

// A command for an open run is rejected in that run's journal with the
// given reason, once; one for an unknown run in the ledger.
func TestRejectInRunAndUnknownRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.open()
		defer h.done()
		run := h.create(wfE2E)
		synctest.Wait()
		c := command(run, engine.CmdGateDecide, engine.GateDecideArgs{Gate: "approve.1", Choice: "approve", Seen: "x"})
		first := h.reject(c, "refused by the daemon")
		wantRejected(t, first, "bad_command")
		if again := h.reject(c, "other"); !reflect.DeepEqual(again, first) {
			t.Fatalf("again %+v, first %+v", again, first)
		}
		if again := h.submit(c); !reflect.DeepEqual(again, first) {
			t.Fatalf("Submit after Reject %+v, first %+v", again, first)
		}
		rej := rejections(t, h.store.Records(run), c)
		if len(rej) != 1 || rej[0].Reason != "refused by the daemon" {
			t.Fatalf("run rejections %+v", rej)
		}
		if len(rejections(t, h.store.LedgerRecords(), c)) != 0 {
			t.Fatal("a rejection of an open run's command went to the ledger")
		}
		replay(t, h.store.Records(run))

		unknown := command(id.New("run"), engine.CmdRunCancel, engine.CancelArgs{})
		wantRejected(t, h.reject(unknown, "nope"), "bad_command")
		if rej := rejections(t, h.store.LedgerRecords(), unknown); len(rej) != 1 || rej[0].Reason != "nope" {
			t.Fatalf("ledger rejections %+v", rej)
		}
	})
}

// A command's via is recorded in its outcome's actor; a command without
// one writes no via at all.
func TestViaRecorded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.open()
		defer h.done()
		c := createCommand(t, wfE2E)
		c.Via = "cli"
		wantOK(t, h.submit(c))
		run, _ := engine.RunIDFor(c.ID)
		synctest.Wait()
		if a := h.store.Records(run)[0].Actor; a.Via != "cli" || a.Kind != "human" {
			t.Fatalf("genesis actor %+v", a)
		}
		g := h.state(run).Gates["approve.1"]
		d := command(run, engine.CmdGateDecide, engine.GateDecideArgs{Gate: "approve.1", Choice: "approve", Seen: g.Subject.Digest})
		d.Via = "cli"
		wantOK(t, h.submit(d))
		for _, r := range h.store.Records(run) {
			if r.Type == engine.EventGateDecided && r.Actor.Via != "cli" {
				t.Fatalf("gate.decided actor %+v", r.Actor)
			}
		}
		u := command(id.New("run"), engine.CmdRunCancel, engine.CancelArgs{})
		u.Via = "cli"
		h.submit(u)
		plain := command(id.New("run"), engine.CmdRunCancel, engine.CancelArgs{})
		h.submit(plain)
		for _, r := range h.store.LedgerRecords() {
			switch r.Cause {
			case "cmd:" + u.ID:
				if r.Actor.Via != "cli" {
					t.Fatalf("ledger rejection actor %+v", r.Actor)
				}
			case "cmd:" + plain.ID:
				if strings.Contains(string(r.Raw), `"via"`) {
					t.Fatalf("a command without via wrote one: %s", r.Raw)
				}
			}
		}
	})
}
