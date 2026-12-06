package daemon

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/id"
	"github.com/ravistakumar/jackstay/internal/mailbox"
)

// Bad command files are quarantined with a reason; those whose ID can be
// read get a bad_command reply.
func TestBadCommandQuarantined(t *testing.T) {
	home := newHome(t, true)
	inbox := mailbox.Inbox(home)
	type bad struct {
		name   string
		data   []byte
		reason string
		reply  bool
		scrub  bool // the body may hold environment values: not kept
	}
	cid := func() string { return id.New("cmd") }
	ids := []string{cid(), cid(), cid(), cid(), cid(), cid(), cid()}
	cases := []bad{
		{ids[0] + ".json", []byte("not json"), "JSON", true, true},
		{ids[1] + ".json", []byte(`{"v":2,"id":"` + ids[1] + `","type":"run.cancel","run":"run_x","args":{}}`), "version", true, false},
		{ids[2] + ".json", []byte(`{"v":1,"id":"` + ids[2] + `","type":"frobnicate","args":{}}`), "unknown command type", true, false},
		{ids[3] + ".json", []byte(`{"v":1,"id":"` + ids[0] + `","type":"daemon.stop","args":{}}`), "does not match", true, false},
		{"junk.json", []byte(`{}`), "name", false, true},
		{ids[4] + ".json", bytes.Repeat([]byte("x"), mailbox.MaxMessageSize+1), "large", true, true},
		{ids[6] + ".json", []byte(`{"v":1,"id":"` + ids[6] + `","type":"run.cancel","via":"` + strings.Repeat("v", maxVia+1) + `","run":"run_x","args":{}}`), "via", true, false},
	}
	for _, c := range cases {
		if err := mailbox.Publish(inbox.Dir, c.name, c.data); err != nil {
			t.Fatal(err)
		}
	}
	// A directory where a command should be.
	if err := os.Mkdir(filepath.Join(inbox.Dir, "new", ids[5]+".json"), 0o700); err != nil {
		t.Fatal(err)
	}
	cases = append(cases, bad{ids[5] + ".json", nil, "regular", true, false})

	d := startInProc(t, home, nil)
	eventually(t, 10*time.Second, "an empty inbox", func() bool { return len(inboxNames(t, home)) == 0 })
	for _, c := range cases {
		reason, err := os.ReadFile(filepath.Join(inbox.Dir, "bad", c.name+".reason"))
		if err != nil {
			t.Fatalf("%s: no reason: %v", c.name, err)
		}
		if !strings.Contains(string(reason), c.reason) {
			t.Errorf("%s: reason %q, want it to mention %q", c.name, reason, c.reason)
		}
		// The body goes just after the move out of inbox/new.
		eventually(t, 5*time.Second, c.name+" body kept="+fmt.Sprint(!c.scrub), func() bool {
			_, err := os.Lstat(filepath.Join(inbox.Dir, "bad", c.name))
			return c.scrub == (err != nil)
		})
		if !c.reply {
			continue
		}
		cmdID := strings.TrimSuffix(c.name, ".json")
		r := waitReply(t, home, cmdID, 5*time.Second)
		if r.OK || r.Error == nil || r.Error.Code != "bad_command" {
			t.Errorf("%s: reply %+v %+v, want bad_command", c.name, r, r.Error)
		}
	}
	if _, err := os.Stat(filepath.Join(home, "replies", "junk.json")); err == nil {
		t.Error("a reply was written for a name that is no command ID")
	}
	_ = d
}

// A command the engine cannot take now (its run is quarantined) stays in
// the inbox, is answered retry_later and is retried with backoff, not in a
// hot loop.
func TestRetryLaterBacksOff(t *testing.T) {
	home := newHome(t, true)
	repo, _ := initRepo(t)
	d := startInProc(t, home, nil)
	c := sendCreate(t, home, repo, "gate", wfGateOnly, testVars(nil), nil)
	waitReply(t, home, c.ID, 10*time.Second)
	run, _ := engine.RunIDFor(c.ID)
	g := openGate(t, home, run, 20*time.Second)
	d.cancel()
	if err := d.wait(t, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	// Damage the run's first record: the next daemon quarantines the run.
	ev := filepath.Join(home, "runs", run, "events.log")
	b, err := os.ReadFile(ev)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ev, bytes.Replace(b, []byte(`"run.created"`), []byte(`"run.creAted"`), 1), 0o600); err != nil {
		t.Fatal(err)
	}

	d2 := startInProc(t, home, nil)
	sent := time.Now()
	dc := send(t, home, engine.CmdGateDecide, run, engine.GateDecideArgs{Gate: g.ID, Choice: "approve", Seen: g.Subject.Digest})
	r := waitReply(t, home, dc.ID, 5*time.Second)
	if r.OK || r.Error == nil || r.Error.Code != "retry_later" {
		t.Fatalf("reply %+v %+v, want retry_later", r, r.Error)
	}
	// It is tried again (wait for that, however slow the machine), and no
	// more often than the backoff (1s, then doubling) allows in the time
	// that has passed: a count over a fixed window would depend on when
	// the test happened to look.
	eventually(t, 20*time.Second, "a second submit", func() bool { return d2.log.count("retry_later "+dc.ID) >= 2 })
	time.Sleep(3 * time.Second)
	n, elapsed := d2.log.count("retry_later "+dc.ID), time.Since(sent)
	if max := triesWithin(elapsed); n > max {
		t.Fatalf("%d submits in %s, want at most %d (1s, 2s, 4s… backoff); log:\n%s", n, elapsed, max, d2.log)
	}
	if names := inboxNames(t, home); len(names) != 1 || names[0] != dc.ID+".json" {
		t.Fatalf("inbox %v, want the command kept", names)
	}
}

// A file in inbox/new that keeps a second link for too long is quarantined
// as stuck mid-publish.
func TestStuckTwoLinkFileQuarantined(t *testing.T) {
	setKnob(t, &stuckAfter, 200*time.Millisecond)
	setKnob(t, &sweepEvery, 50*time.Millisecond)
	home := newHome(t, true)
	c, err := mailbox.NewCommand(engine.CmdDaemonStop, "", nil, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := mailbox.Send(home, c); err != nil {
		t.Fatal(err)
	}
	name := c.ID + ".json"
	keep := filepath.Join(t.TempDir(), "keep")
	if err := os.Link(filepath.Join(home, "inbox", "new", name), keep); err != nil {
		t.Fatal(err)
	}
	d := startInProc(t, home, nil)
	eventually(t, 10*time.Second, "the stuck file to be quarantined", func() bool {
		b, err := os.ReadFile(filepath.Join(home, "inbox", "bad", name+".reason"))
		return err == nil && strings.Contains(string(b), "stuck mid-publish")
	})
	select {
	case err := <-d.done:
		t.Fatalf("the stuck daemon.stop was handled: %v", err)
	default:
	}
}

// Replies older than a day are deleted; newer ones are kept.
func TestOldRepliesDeleted(t *testing.T) {
	setKnob(t, &sweepEvery, 50*time.Millisecond)
	home := newHome(t, true)
	old, fresh := mailbox.Reply{ID: id.New("cmd"), OK: true}, mailbox.Reply{ID: id.New("cmd"), OK: true}
	for _, r := range []mailbox.Reply{old, fresh} {
		if err := mailbox.WriteReply(home, r); err != nil {
			t.Fatal(err)
		}
	}
	oldPath := filepath.Join(home, "replies", old.ID+".json")
	then := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(oldPath, then, then); err != nil {
		t.Fatal(err)
	}
	startInProc(t, home, nil)
	eventually(t, 5*time.Second, "the old reply to go", func() bool {
		_, err := os.Stat(oldPath)
		return os.IsNotExist(err)
	})
	if _, err := os.Stat(filepath.Join(home, "replies", fresh.ID+".json")); err != nil {
		t.Fatalf("the fresh reply: %v", err)
	}
}

// setKnob sets an unexported tuning variable for one test.
func setKnob(t *testing.T, p *time.Duration, v time.Duration) {
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}
