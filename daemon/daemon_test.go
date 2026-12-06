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
	"github.com/ravistakumar/jackstay/internal/gitws"
	"github.com/ravistakumar/jackstay/internal/journal"
)

// The brief's end to end: run.create for a command stage and a diff gate,
// the gate approved with its subject digest, the run completed and sealed,
// one harness commit with trailers, replies written, inbox empty, env.json
// gone after the seal.
func TestRunEndToEnd(t *testing.T) {
	home := newHome(t, true)
	repo, base := initRepo(t)
	d := startInProc(t, home, nil)

	c := sendCreate(t, home, repo, "Add the f file!", wfBuildGate, testVars(nil), nil)
	r := waitReply(t, home, c.ID, 20*time.Second)
	if !r.OK {
		t.Fatalf("run.create reply: %+v %+v", r, r.Error)
	}
	run, _ := engine.RunIDFor(c.ID)
	envPath := filepath.Join(home, "runs", run, "env.json")
	if fi, err := os.Stat(envPath); err != nil {
		t.Fatalf("env.json: %v", err)
	} else if fi.Mode().Perm() != 0o600 {
		t.Fatalf("env.json mode %v", fi.Mode().Perm())
	}

	g := openGate(t, home, run, 30*time.Second)
	if g.Subject.Digest == "" {
		t.Fatalf("gate %s has no subject digest", g.ID)
	}
	s := runState(t, home, run)
	wantBranch := "jackstay/add-the-f-file-" + strings.ToLower(c.ID[len(c.ID)-4:])
	if s.Created.Branch != wantBranch {
		t.Fatalf("branch %q, want %q", s.Created.Branch, wantBranch)
	}
	if want := filepath.Join(home, "worktrees", run); s.Created.Worktree != want {
		t.Fatalf("worktree %q, want %q", s.Created.Worktree, want)
	}
	if s.Created.BaseCommit != base || s.Created.Repo != repo {
		t.Fatalf("base %q repo %q, want %q %q", s.Created.BaseCommit, s.Created.Repo, base, repo)
	}
	if s.Created.WorkflowDigest == "" || s.Created.WorkflowBlob.SHA256 == "" || s.Created.EnvDigest == "" {
		t.Fatalf("created %+v lacks a digest", s.Created)
	}

	dc := send(t, home, engine.CmdGateDecide, run, engine.GateDecideArgs{Gate: g.ID, Choice: "approve", Seen: g.Subject.Digest})
	if r := waitReply(t, home, dc.ID, 20*time.Second); !r.OK {
		t.Fatalf("gate.decide reply: %+v %+v", r, r.Error)
	}
	eventually(t, 30*time.Second, "the run to complete", func() bool {
		return runState(t, home, run).Status == engine.StatusCompleted
	})
	eventually(t, 10*time.Second, "the run to be sealed", func() bool {
		for _, r := range ledgerRecords(t, home, journal.TypeRunSealed) {
			if strings.Contains(string(r.Data), run) {
				return true
			}
		}
		return false
	})
	eventually(t, 10*time.Second, "env.json to be removed", func() bool {
		_, err := os.Stat(envPath)
		return errors.Is(err, fs.ErrNotExist)
	})
	eventually(t, 5*time.Second, "an empty inbox", func() bool { return len(inboxNames(t, home)) == 0 })

	commits := strings.Fields(gitT(t, repo, "rev-list", base+".."+wantBranch))
	if len(commits) != 1 {
		t.Fatalf("%d commits on %s, want 1", len(commits), wantBranch)
	}
	tr, err := gitws.Trailers(context.Background(), repo, commits[0])
	if err != nil {
		t.Fatal(err)
	}
	if tr[gitws.TrailerRun] != run || tr[gitws.TrailerStage] != "build" || tr[gitws.TrailerEffect] == "" || tr[gitws.TrailerJournal] == "" {
		t.Fatalf("trailers %v", tr)
	}
	if got := gitT(t, repo, "show", wantBranch+":f.txt"); got != "hi" {
		t.Fatalf("f.txt on the branch = %q", got)
	}
	for _, id := range []string{c.ID, dc.ID} {
		if _, err := os.Stat(filepath.Join(home, "replies", id+".json")); err != nil {
			t.Fatalf("reply %s: %v", id, err)
		}
	}
	_ = d
}

// A second daemon on the same home is refused with ErrLocked and does not
// write daemon.err.
func TestSecondDaemonIsLocked(t *testing.T) {
	home := newHome(t, true)
	startInProc(t, home, nil)
	err := Run(context.Background(), Options{Home: home, Exe: testExe(t), NoSync: true, Logf: t.Logf})
	if !errors.Is(err, journal.ErrLocked) {
		t.Fatalf("second Run = %v, want ErrLocked", err)
	}
	if _, err := os.Stat(filepath.Join(home, "daemon.err")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("daemon.err after ErrLocked: %v", err)
	}
}

// The subcommand exits 0 and says so when a daemon already runs.
func TestSubcommandAlreadyRunning(t *testing.T) {
	home := newHome(t, true)
	startInProc(t, home, nil)
	s := startSub(t, home)
	s.waitExit(t, 10*time.Second)
	if st := s.state(); st == nil || st.ExitCode() != 0 {
		t.Fatalf("second daemon exit %v; log:\n%s", st, daemonLog(home))
	}
	if !strings.Contains(daemonLog(home), "already running") {
		t.Fatalf("daemon.log does not say already running:\n%s", daemonLog(home))
	}
}

// daemon.stop stops the daemon cleanly: the ledger ends daemon.stopping,
// daemon.stopped, and the lock is released.
func TestDaemonStop(t *testing.T) {
	home := newHome(t, true)
	d := startInProc(t, home, nil)
	c := send(t, home, engine.CmdDaemonStop, "", nil)
	if err := d.wait(t, 10*time.Second); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if r := waitReply(t, home, c.ID, time.Second); !r.OK {
		t.Fatalf("reply %+v", r)
	}
	types := ledgerTypes(t, home)
	if n := len(types); n < 2 || types[n-2] != engine.EventDaemonStopping || types[n-1] != journal.TypeDaemonStopped {
		t.Fatalf("ledger ends %v", types)
	}
	if held, _, _ := journal.ProbeLock(home); held {
		t.Fatal("the lock is still held")
	}
	if len(inboxNames(t, home)) != 0 {
		t.Fatal("the stop command is still in the inbox")
	}
}

// A redelivered daemon.stop after a restart gets its old reply and does
// not stop the new daemon.
func TestRedeliveredStopDoesNotStop(t *testing.T) {
	home := newHome(t, true)
	d := startInProc(t, home, nil)
	c := send(t, home, engine.CmdDaemonStop, "", nil)
	if err := d.wait(t, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	first := waitReply(t, home, c.ID, time.Second)
	// Put the same command back, as a crash before the unlink would.
	if err := os.Remove(filepath.Join(home, "replies", c.ID+".json")); err != nil {
		t.Fatal(err)
	}
	resend(t, home, c)
	d2 := startInProc(t, home, nil)
	again := waitReply(t, home, c.ID, 10*time.Second)
	if again.OK != first.OK || string(again.Result) != string(first.Result) {
		t.Fatalf("redelivered reply %+v, first %+v", again, first)
	}
	time.Sleep(300 * time.Millisecond)
	select {
	case err := <-d2.done:
		t.Fatalf("the new daemon stopped: %v", err)
	default:
	}
	if n := len(ledgerRecords(t, home, engine.EventDaemonStopping)); n != 1 {
		t.Fatalf("%d daemon.stopping records, want 1", n)
	}
}

// With nothing to do the daemon exits after IdleAfter.
func TestIdleExit(t *testing.T) {
	home := newHome(t, true)
	start := time.Now()
	d := startInProc(t, home, func(o *Options) { o.IdleAfter = 300 * time.Millisecond })
	if err := d.wait(t, 10*time.Second); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if el := time.Since(start); el < 300*time.Millisecond {
		t.Fatalf("exited after %s, before IdleAfter", el)
	}
	types := ledgerTypes(t, home)
	if types[len(types)-1] != journal.TypeDaemonStopped {
		t.Fatalf("ledger ends %v", types)
	}
}

// The daemon does not go idle while an attempt is live.
func TestNoIdleExitWhileAttemptLive(t *testing.T) {
	home := newHome(t, true)
	repo, _ := initRepo(t)
	// The command is queued before the daemon starts: sent after, it could
	// arrive once the daemon had already gone idle (on a loaded machine the
	// gap after start can pass IdleAfter), and nothing would handle it.
	// The attempt runs until the test lets it end: one that ended on its
	// own (a fixed sleep) could be over, and the daemon rightly idle, by
	// the time a loaded machine lets the test look.
	tmp := t.TempDir()
	release := filepath.Join(tmp, "release")
	t.Cleanup(func() { os.WriteFile(release, nil, 0o600) })
	c := sendCreate(t, home, repo, "slow", wfCommand("while [ ! -e '"+release+"' ] && [ -d '"+tmp+"' ]; do sleep 0.05; done"), testVars(nil), nil)
	d := startInProc(t, home, func(o *Options) { o.IdleAfter = 300 * time.Millisecond })
	waitReply(t, home, c.ID, 10*time.Second)
	run, _ := engine.RunIDFor(c.ID)
	eventually(t, 10*time.Second, "the attempt to start", func() bool {
		return hasType(runRecords(t, home, run), engine.EventAttemptStarted)
	})
	time.Sleep(time.Second)
	select {
	case err := <-d.done:
		t.Fatalf("the daemon went idle with an attempt live: %v", err)
	default:
	}
	// Once the run is over, it does go idle.
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.wait(t, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	if st := runState(t, home, run).Status; st != engine.StatusCompleted {
		t.Fatalf("run %s", st)
	}
}

// A start that fails writes daemon.err; the next good start removes it.
func TestStartupFailureWritesDaemonErr(t *testing.T) {
	home := newHome(t, true)
	// A ledger damaged in the middle cannot be trusted.
	d := startInProc(t, home, nil)
	d.cancel()
	if err := d.wait(t, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	ledger := filepath.Join(home, "ledger.log")
	orig, err := os.ReadFile(ledger)
	if err != nil {
		t.Fatal(err)
	}
	bad := []byte(strings.Replace(string(orig), `"daemon.started"`, `"daemon.stArted"`, 1))
	if err := os.WriteFile(ledger, bad, 0o600); err != nil {
		t.Fatal(err)
	}
	err = Run(context.Background(), Options{Home: home, Exe: testExe(t), NoSync: true, Logf: t.Logf})
	if err == nil {
		t.Fatal("Run started on a damaged ledger")
	}
	msg, rerr := os.ReadFile(filepath.Join(home, "daemon.err"))
	if rerr != nil {
		t.Fatalf("daemon.err: %v", rerr)
	}
	if !strings.Contains(string(msg), err.Error()) {
		t.Fatalf("daemon.err = %q, want the error %q", msg, err)
	}
	if err := os.WriteFile(ledger, orig, 0o600); err != nil {
		t.Fatal(err)
	}
	// startInProc returns once the daemon is ready, and daemon.err is gone
	// by then.
	startInProc(t, home, nil)
	if _, err := os.Stat(filepath.Join(home, "daemon.err")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("daemon.err after a good start: %v", err)
	}
}

// A child's environment is the run's, not the daemon's.
func TestEnvFromRunNotDaemon(t *testing.T) {
	t.Setenv("X", "daemon")
	home := newHome(t, true)
	repo, _ := initRepo(t)
	startInProc(t, home, nil)
	c := sendCreate(t, home, repo, "env", wfCommand(`printf '%s|%s' "$X" "$TOKEN" > x.txt`),
		testVars(map[string]string{"X": "cli", "TOKEN": "s3cret"}), []string{"TOKEN"})
	if r := waitReply(t, home, c.ID, 10*time.Second); !r.OK {
		t.Fatalf("reply %+v", r.Error)
	}
	run, _ := engine.RunIDFor(c.ID)
	eventually(t, 30*time.Second, "the run to complete", func() bool {
		return runState(t, home, run).Status == engine.StatusCompleted
	})
	got, err := os.ReadFile(filepath.Join(home, "worktrees", run, "x.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "cli|s3cret" {
		t.Fatalf("the child saw %q, want cli|s3cret", got)
	}
	// The secret is in no blob and no journal.
	assertNoSecret(t, home, "s3cret")
}

func hasType(recs []journal.Record, typ string) bool {
	return slices.ContainsFunc(recs, func(r journal.Record) bool { return r.Type == typ })
}

// assertNoSecret fails if secret appears in any blob, the ledger or a run
// journal under home.
func assertNoSecret(t *testing.T, home, secret string) {
	t.Helper()
	var files []string
	filepath.WalkDir(filepath.Join(home, "blobs"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			files = append(files, p)
		}
		return nil
	})
	evs, _ := filepath.Glob(filepath.Join(home, "runs", "*", "events.log"))
	files = append(files, evs...)
	files = append(files, filepath.Join(home, "ledger.log"))
	for _, f := range files {
		b, _ := os.ReadFile(f)
		if strings.Contains(string(b), secret) {
			t.Fatalf("the secret is in %s", f)
		}
	}
}

// Harness git's private GIT_DIRs live under <home>/tmp/git, never in the OS
// temp directory (here unusable, so a commit made there would fail), and
// what a killed daemon left there is swept when the next one starts.
func TestPrivateGitDirsUnderHome(t *testing.T) {
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "no-such-dir"))
	home := newHome(t, true)
	stale := filepath.Join(home, "tmp", "git", "git-123")
	if err := os.MkdirAll(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "HEAD"), []byte("ref: refs/heads/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repo, base := initRepo(t)
	startInProc(t, home, nil)
	c := sendCreate(t, home, repo, "Write a file", wfCommand("echo hi > f.txt"), testVars(nil), nil)
	if r := waitReply(t, home, c.ID, 20*time.Second); !r.OK {
		t.Fatalf("run.create reply: %+v %+v", r, r.Error)
	}
	run, _ := engine.RunIDFor(c.ID)
	eventually(t, 30*time.Second, "the run to end", func() bool {
		return runState(t, home, run).Status.Terminal() || runState(t, home, run).Status == engine.StatusFailed
	})
	if s := runState(t, home, run); s.Status != engine.StatusCompleted {
		t.Fatalf("status %s: %s", s.Status, s.Reason)
	}
	if n := len(strings.Fields(gitT(t, repo, "rev-list", base+".."+runState(t, home, run).Created.Branch))); n != 1 {
		t.Fatalf("%d commits, want 1", n)
	}
	if _, err := os.Stat(stale); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the stale private GIT_DIR is still there: %v", err)
	}
	fi, err := os.Stat(filepath.Join(home, "tmp", "git"))
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("tmp/git: %v %v", fi, err)
	}
}

// A failure sweeping <home>/tmp/git is logged and the daemon starts anyway:
// a leftover private GIT_DIR is harmless, and a start that failed would
// write daemon.err, which stops the shims restarting a daemon.
func TestSweepFailureIsNotFatal(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	home := newHome(t, true)
	gitTemp := filepath.Join(home, "tmp", "git")
	stale := filepath.Join(gitTemp, "git-123")
	if err := os.MkdirAll(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "HEAD"), []byte("ref: refs/heads/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A directory nothing can be unlinked from: removing the stale entry
	// fails, as it does when RemoveAll races a git child still writing.
	if err := os.Chmod(gitTemp, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(gitTemp, 0o700) })

	d := startInProc(t, home, nil)
	eventually(t, 10*time.Second, "the daemon to start or fail", func() bool {
		select {
		case err := <-d.done:
			d.done <- err
			return true
		default:
		}
		return d.log.count("daemon: started") > 0
	})
	select {
	case err := <-d.done:
		d.done <- err
		t.Fatalf("the daemon stopped after a sweep failure: %v\nlog:\n%s", err, d.log)
	default:
	}
	if _, err := os.Stat(filepath.Join(home, "daemon.err")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("daemon.err after a sweep failure: %v", err)
	}
	if d.log.count("sweeping") != 1 {
		t.Fatalf("the sweep failure was not logged once:\n%s", d.log)
	}
	if _, err := os.Stat(stale); err != nil {
		t.Fatalf("the stale dir should have outlived the failed sweep: %v", err)
	}
	// It is still a working daemon: it answers a command.
	repo, _ := initRepo(t)
	c := sendCreate(t, home, repo, "Write a file", wfGateOnly, testVars(nil), nil)
	if r := waitReply(t, home, c.ID, 20*time.Second); !r.OK {
		t.Fatalf("run.create reply: %+v %+v", r, r.Error)
	}
}
