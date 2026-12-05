package daemon

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A journal append that fails (here: as if the disk were full) fails the
// daemon closed: it stops handling anything and exits non-zero, rather
// than carry on with a poisoned run or answer every command retry_later.
// The append is the run's first (hit 4: effect.requested of the worktree)
// or the ledger's run.created (hit 2). TestAppendENOSPC in design
// appendix L; internal/crashtest checks the shims live on.
func TestJournalWriteFailureFailsClosed(t *testing.T) {
	for _, tc := range []struct{ name, spec string }{
		{"run journal", "journal.append.torn@4:enospc"},
		{"ledger", "journal.append.torn@2:enospc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := newHome(t, true)
			repo, _ := initRepo(t)
			d := startSub(t, home, "JACKSTAY_FAILPOINT="+tc.spec,
				"JACKSTAY_FAILPOINT_LOG="+filepath.Join(t.TempDir(), "fp.log"))
			waitLock(t, home, 10*time.Second)
			sendCreate(t, home, repo, "full", wfGateOnly, testVars(nil), nil)
			d.waitExit(t, 20*time.Second)
			ws, ok := d.state().Sys().(syscall.WaitStatus)
			if !ok || ws.Signaled() || ws.ExitStatus() != 1 {
				t.Fatalf("the daemon ended with %v, want exit status 1; log:\n%s", d.state(), daemonLog(home))
			}
			if log := daemonLog(home); !strings.Contains(log, "no space left on device") || !strings.Contains(log, "failing closed") {
				t.Fatalf("daemon.log does not say it failed closed on a full disk:\n%s", log)
			}
		})
	}
}
