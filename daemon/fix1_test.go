package daemon

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/id"
	"github.com/ravistakumar/jackstay/internal/mailbox"
)

// A command sent after the daemon has decided to go idle, while it is
// still closing and holds the lock (so the CLI's Ensure starts nothing), is
// not stranded: the stopping daemon sees it and spawns a new one, which
// answers it.
func TestCommandDuringIdleShutdownIsAnswered(t *testing.T) {
	home := newHome(t, true)
	var sent mailbox.Command
	afterIdle = func() {
		sent = send(t, home, engine.CmdRunCancel, "run_01jabcdefghjkmnpqrstvwxyz0", engine.CancelArgs{})
		// The CLI's Ensure sees the lock held and starts nothing.
		if started, err := Ensure(context.Background(), testExe(t), home); started || err != nil {
			t.Errorf("Ensure during shutdown = %v, %v", started, err)
		}
	}
	t.Cleanup(func() { afterIdle = nil })
	d := startInProc(t, home, func(o *Options) { o.IdleAfter = 200 * time.Millisecond })
	if err := d.wait(t, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	afterIdle = nil
	if sent.ID == "" {
		t.Fatal("the idle hook never ran")
	}
	r := waitReply(t, home, sent.ID, 20*time.Second)
	if r.Error == nil || r.Error.Code != "not_found" {
		t.Fatalf("reply %+v %+v; daemon.log:\n%s", r, r.Error, daemonLog(home))
	}
}

// A variable the workflow declares secret is kept out of every blob and
// journal even when the CLI does not list it as secret.
func TestWorkflowSecretsAreSecret(t *testing.T) {
	home := newHome(t, true)
	repo, _ := initRepo(t)
	startInProc(t, home, nil)
	wf := `{"version": 1, "env": {"secret": ["TOKEN"]}, "stages": [
  {"id": "work", "type": "command", "run": ["test ${#TOKEN} -eq 13"], "timeout": "10m"}]}`
	c := sendCreate(t, home, repo, "secret", wf, testVars(map[string]string{"TOKEN": "hunter2-xyzzy"}), nil)
	if r := waitReply(t, home, c.ID, 10*time.Second); !r.OK {
		t.Fatalf("reply %+v", r.Error)
	}
	run, _ := engine.RunIDFor(c.ID)
	eventually(t, 30*time.Second, "the run to complete", func() bool {
		return runState(t, home, run).Status == engine.StatusCompleted
	})
	// The whole data dir, env.json aside.
	filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() || d.Name() == EnvFile {
			return nil
		}
		if b, _ := os.ReadFile(p); strings.Contains(string(b), "hunter2-xyzzy") {
			t.Errorf("the secret is in %s", p)
		}
		return nil
	})
}

// A file that cannot be read for a reason the daemon does not know is
// retried with backoff, not every poll, and quarantined after a few tries,
// so it neither floods the log nor keeps the daemon from going idle.
func TestUnreadableFileBacksOffThenQuarantined(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read a mode-0 file")
	}
	setInt(t, &maxReadFailures, 3)
	home := newHome(t, true)
	c, _ := mailbox.NewCommand(engine.CmdDaemonStop, "", nil, time.Hour)
	if err := mailbox.Send(home, c); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(home, "inbox", "new", c.ID+".json")
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	d := startInProc(t, home, func(o *Options) { o.IdleAfter = 300 * time.Millisecond })
	if err := d.wait(t, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	if n := d.log.count("reading inbox file"); n != 3 {
		t.Fatalf("%d read failures logged, want 3; log:\n%s", n, d.log)
	}
	b, err := os.ReadFile(filepath.Join(home, "inbox", "bad", c.ID+".json.reason"))
	if err != nil || !strings.Contains(string(b), "permission denied") {
		t.Fatalf("reason %q, %v", b, err)
	}
	// Its body may be a run.create: it is not kept anywhere.
	for _, p := range []string{filepath.Join(home, "inbox", "bad", c.ID+".json"), p} {
		if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the unreadable body is still at %s: %v", p, err)
		}
	}
}

// A List that keeps failing is retried with backoff and does not keep the
// daemon from going idle.
func TestListErrorsBackOff(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can list a mode-0 directory")
	}
	setInt(t, &maxReadFailures, 3)
	home := newHome(t, true)
	newDir := filepath.Join(home, "inbox", "new")
	if err := os.MkdirAll(newDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(newDir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(newDir, 0o700) })
	d := startInProc(t, home, func(o *Options) { o.IdleAfter = 300 * time.Millisecond })
	if err := d.wait(t, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	if n := d.log.count("listing the inbox"); n < 3 || n > 4 {
		t.Fatalf("%d list failures logged, want 3 or 4; log:\n%s", n, d.log)
	}
}

// A quarantined run.create keeps its reason, not its body, which may hold
// environment values; other commands keep theirs.
func TestQuarantinedCreateBodyDeleted(t *testing.T) {
	home := newHome(t, true)
	inbox := mailbox.Inbox(home)
	create, other := id.New("cmd"), id.New("cmd")
	body := `{"v":2,"id":"` + create + `","type":"run.create","args":{"env":{"vars":{"TOKEN":"s3cret-body"}}}}`
	if err := mailbox.Publish(inbox.Dir, create+".json", []byte(body)); err != nil {
		t.Fatal(err)
	}
	broken := `{"v":1,"id":"` + other + `","type":"frobnicate"`
	if err := mailbox.Publish(inbox.Dir, other+".json", []byte(broken+`,"args":{}}`)); err != nil {
		t.Fatal(err)
	}
	startInProc(t, home, nil)
	eventually(t, 10*time.Second, "an empty inbox", func() bool { return len(inboxNames(t, home)) == 0 })
	bad := filepath.Join(inbox.Dir, "bad")
	if _, err := os.Stat(filepath.Join(bad, create+".json.reason")); err != nil {
		t.Fatalf("reason: %v", err)
	}
	eventually(t, 5*time.Second, "the run.create body to be deleted", func() bool {
		_, err := os.Lstat(filepath.Join(bad, create+".json"))
		return errors.Is(err, fs.ErrNotExist)
	})
	if _, err := os.Stat(filepath.Join(bad, other+".json")); err != nil {
		t.Fatalf("an unknown command lost its body: %v", err)
	}
	if r := waitReply(t, home, create, 5*time.Second); r.Error == nil || r.Error.Code != "bad_command" {
		t.Fatalf("reply %+v", r)
	}
}

// A redelivered run.create whose run exists, or which the ledger already
// answered, does not write env.json again.
func TestRedeliveredCreateWritesNoEnv(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ttl     time.Duration
		wantOK  bool
		awaitFn func(t *testing.T, home, run string)
	}{
		{"sealed run", time.Hour, true, func(t *testing.T, home, run string) {
			eventually(t, 30*time.Second, "the run to complete", func() bool {
				return runState(t, home, run).Status == engine.StatusCompleted
			})
		}},
		{"ledger rejection", -time.Minute, false, func(*testing.T, string, string) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := newHome(t, true)
			repo, _ := initRepo(t)
			args := CreateArgs{Repo: repo, Intent: "x", Workflow: []byte(wfCommand("true")), Env: CreateEnv{Vars: testVars(nil)}}
			c, err := mailbox.NewCommand(engine.CmdRunCreate, "", args, tc.ttl)
			if err != nil {
				t.Fatal(err)
			}
			resend(t, home, c)
			d := startInProc(t, home, nil)
			if r := waitReply(t, home, c.ID, 10*time.Second); r.OK != tc.wantOK {
				t.Fatalf("reply %+v %+v", r, r.Error)
			}
			run, _ := engine.RunIDFor(c.ID)
			tc.awaitFn(t, home, run)
			envPath := filepath.Join(home, "runs", run, EnvFile)
			eventually(t, 10*time.Second, "no env.json", func() bool {
				_, err := os.Stat(envPath)
				return errors.Is(err, fs.ErrNotExist)
			})
			d.cancel()
			d.wait(t, 10*time.Second)

			var envAfterPrepare []bool
			afterPrepare = func() {
				_, err := os.Stat(envPath)
				envAfterPrepare = append(envAfterPrepare, err == nil)
			}
			t.Cleanup(func() { afterPrepare = nil })
			os.Remove(filepath.Join(home, "replies", c.ID+".json"))
			resend(t, home, c)
			startInProc(t, home, nil)
			if r := waitReply(t, home, c.ID, 10*time.Second); r.OK != tc.wantOK {
				t.Fatalf("redelivered reply %+v %+v", r, r.Error)
			}
			if slices.Contains(envAfterPrepare, true) {
				t.Fatalf("env.json present after preparing a redelivery: %v", envAfterPrepare)
			}
		})
	}
}

// setInt sets an unexported int knob for one test.
func setInt(t *testing.T, p *int, v int) {
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// A command that arrives just as the daemon takes its last look before
// going idle restarts the idle clock: the daemon does not exit right after
// answering it.
func TestFinalLookRestartsIdleClock(t *testing.T) {
	home := newHome(t, true)
	const idle = 600 * time.Millisecond
	var sentAt time.Time
	beforeFinalLook = func() {
		if sentAt.IsZero() {
			send(t, home, engine.CmdRunCancel, "run_01jabcdefghjkmnpqrstvwxyz0", engine.CancelArgs{})
			sentAt = time.Now()
		}
	}
	t.Cleanup(func() { beforeFinalLook = nil })
	d := startInProc(t, home, func(o *Options) { o.IdleAfter = idle })
	if err := d.wait(t, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	beforeFinalLook = nil
	if sentAt.IsZero() {
		t.Fatal("the hook never ran")
	}
	// The command is handled on the next tick; a fresh idle period follows.
	if el := time.Since(sentAt); el < idle-100*time.Millisecond {
		t.Fatalf("the daemon exited %s after the command arrived, want about %s", el, idle)
	}
}

// An expired run.create is rejected as expired without being prepared: no
// env.json, no blob.
func TestExpiredCreateNotPrepared(t *testing.T) {
	home := newHome(t, true)
	repo, _ := initRepo(t)
	prepared := 0
	afterPrepare = func() { prepared++ }
	t.Cleanup(func() { afterPrepare = nil })
	startInProc(t, home, nil)
	args := CreateArgs{Repo: repo, Intent: "x", Workflow: []byte(wfCommand("true")), Env: CreateEnv{Vars: testVars(nil)}}
	c, err := mailbox.NewCommand(engine.CmdRunCreate, "", args, -time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	resend(t, home, c)
	r := waitReply(t, home, c.ID, 10*time.Second)
	if r.OK || r.Error == nil || r.Error.Code != "command_expired" {
		t.Fatalf("reply %+v %+v", r, r.Error)
	}
	if prepared != 0 {
		t.Fatalf("an expired run.create was prepared %d times", prepared)
	}
	run, _ := engine.RunIDFor(c.ID)
	if _, err := os.Stat(filepath.Join(home, "runs", run)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("run dir: %v", err)
	}
	ents, _ := os.ReadDir(filepath.Join(home, "blobs", "sha256"))
	if len(ents) != 0 {
		t.Fatalf("blobs were stored: %v", ents)
	}
}
