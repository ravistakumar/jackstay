package daemon

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/journal"
)

// Ensure starts a daemon when none runs and waits for its lock; with one
// running it starts nothing.
func TestEnsureStartsOnce(t *testing.T) {
	home := newHome(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	started, err := Ensure(ctx, testExe(t), home)
	if err != nil || !started {
		t.Fatalf("Ensure = %v, %v; log:\n%s", started, err, daemonLog(home))
	}
	// The lock is taken before daemon.lock says whose it is.
	eventually(t, 5*time.Second, "daemon.lock to name the daemon", func() bool {
		held, info, _ := journal.ProbeLock(home)
		return held && info.Version == "test" && info.PID > 0
	})
	started, err = Ensure(ctx, testExe(t), home)
	if err != nil || started {
		t.Fatalf("second Ensure = %v, %v, want false, nil", started, err)
	}
	// The daemon logs to daemon.log and stops on daemon.stop.
	c := send(t, home, engine.CmdDaemonStop, "", nil)
	waitReply(t, home, c.ID, 10*time.Second)
	eventually(t, 10*time.Second, "the lock to be released", func() bool {
		held, _, _ := journal.ProbeLock(home)
		return !held
	})
	if _, err := os.Stat(filepath.Join(home, "daemon.log")); err != nil {
		t.Fatalf("daemon.log: %v", err)
	}
}

// A daemon that holds the lock for a while before it is ready is waited for:
// Ensure returns once it is ready, and reports it started.
func TestEnsureWaitsUntilReady(t *testing.T) {
	t.Setenv(envHoldLockFirst, "500ms")
	home := newHome(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	started, err := Ensure(ctx, testExe(t), home)
	if err != nil || !started {
		t.Fatalf("Ensure = %v, %v; log:\n%s", started, err, daemonLog(home))
	}
	held, info, _ := journal.ProbeLock(home)
	if !held || !info.Ready || info.PID <= 0 {
		t.Fatalf("after Ensure: held=%v info=%+v", held, info)
	}
}

// A daemon whose start fails writes daemon.err, and Ensure reports its text.
// It does so even when the daemon held the lock for a while before failing,
// as a real daemon does while it reads its ledger: holding the lock is not
// having started.
func TestEnsureReportsDaemonErr(t *testing.T) {
	for _, hold := range []string{"", "500ms"} {
		t.Run("hold="+hold, func(t *testing.T) {
			t.Setenv(envHoldLockFirst, hold)
			testEnsureReportsDaemonErr(t)
		})
	}
}

func testEnsureReportsDaemonErr(t *testing.T) {
	home := newHome(t, true)
	if err := os.WriteFile(filepath.Join(home, "ledger.log"), []byte("garbage\nmore garbage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := Ensure(ctx, testExe(t), home)
	if err == nil {
		t.Fatal("Ensure succeeded on a damaged ledger")
	}
	msg, rerr := os.ReadFile(filepath.Join(home, "daemon.err"))
	if rerr != nil {
		t.Fatalf("daemon.err: %v", rerr)
	}
	if !strings.Contains(err.Error(), strings.TrimSpace(string(msg))) {
		t.Fatalf("Ensure error %q does not carry daemon.err %q", err, msg)
	}
}

// A daemon.err left by an earlier failed start does not fail a start that
// works; the new daemon removes it.
func TestEnsureIgnoresStaleDaemonErr(t *testing.T) {
	home := newHome(t, true)
	stale := filepath.Join(home, "daemon.err")
	if err := os.WriteFile(stale, []byte("old failure\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	started, err := Ensure(ctx, testExe(t), home)
	if err != nil || !started {
		t.Fatalf("Ensure = %v, %v", started, err)
	}
	eventually(t, 5*time.Second, "daemon.err to be removed", func() bool {
		_, err := os.Stat(stale)
		return errors.Is(err, fs.ErrNotExist)
	})
}

// A process that exits without taking the lock or writing daemon.err is an
// error, not a wait until ctx ends.
func TestEnsureProcessExits(t *testing.T) {
	home := newHome(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	start := time.Now()
	_, err := Ensure(ctx, "/bin/sh", home) // `sh daemon` fails at once
	if err == nil || ctx.Err() != nil {
		t.Fatalf("Ensure = %v after %s", err, time.Since(start))
	}
	if !strings.Contains(err.Error(), "daemon.log") {
		t.Fatalf("error %q does not point at daemon.log", err)
	}
}

// Ensure gives up when ctx ends.
func TestEnsureHonoursContext(t *testing.T) {
	home := newHome(t, true)
	script := filepath.Join(t.TempDir(), "slow")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := Ensure(ctx, script, home)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Ensure = %v, want DeadlineExceeded", err)
	}
}
