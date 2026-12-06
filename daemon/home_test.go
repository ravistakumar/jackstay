package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/engine"
)

// A data directory others can write is refused: anyone who can drop a file
// in its inbox could start runs as you. The refusal is written to
// daemon.err, as any failed start is.
func TestStartRefusesADataDirOthersCanWrite(t *testing.T) {
	for _, sub := range []string{"", "inbox", "inbox/new", "runs", "blobs"} {
		t.Run("home/"+sub, func(t *testing.T) {
			home := newHome(t, true)
			dir := filepath.Join(home, sub)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, 0o777); err != nil {
				t.Fatal(err)
			}
			err := runBriefly(t, home)
			if err == nil || !strings.Contains(err.Error(), "writable by others") {
				t.Fatalf("Run with %s mode 0777 = %v, want a refusal", dir, err)
			}
			if msg, _ := os.ReadFile(filepath.Join(home, ErrFile)); !strings.Contains(string(msg), "writable by others") {
				t.Errorf("daemon.err = %q", msg)
			}
		})
	}
}

// A symbolic link where the daemon expects one of its own directories is
// refused before anything is written through it. tmp/git is the one the
// daemon empties at every start.
func TestStartRefusesASymlinkInTheDataDir(t *testing.T) {
	for _, sub := range []string{"tmp/git", "tmp", "inbox/new", "runs", "worktrees"} {
		t.Run(sub, func(t *testing.T) {
			home := newHome(t, true)
			victim := t.TempDir()
			keep := filepath.Join(victim, "keep.txt")
			if err := os.WriteFile(keep, []byte("mine"), 0o600); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(home, sub)
			if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(victim, link); err != nil {
				t.Fatal(err)
			}
			err := runBriefly(t, home)
			if err == nil || !strings.Contains(err.Error(), "symbolic link") {
				t.Fatalf("Run with %s a symlink = %v, want a refusal", sub, err)
			}
			if _, err := os.Stat(keep); err != nil {
				t.Fatalf("the link's target was changed: %v", err)
			}
		})
	}
}

// A command file owned by someone else is not acted on: it is set aside
// with a bad_command reply naming the owner.
func TestInboxRefusesAnotherUsersCommand(t *testing.T) {
	home := newHome(t, false)
	repo, _ := initRepo(t)
	// Pretend to be another user, so that this test's own files are foreign.
	startInProc(t, home, func(o *Options) { o.ownerUID = uint32(os.Getuid()) + 1 })
	c := sendCreate(t, home, repo, "foreign", wfCommand("true"), testVars(nil), nil)
	r := waitReply(t, home, c.ID, 10*time.Second)
	if r.OK || r.Error == nil || r.Error.Code != CodeBadCommand || !strings.Contains(r.Error.Message, "owned by uid") {
		t.Fatalf("reply = %+v (error %+v), want bad_command naming the owner", r, r.Error)
	}
	run, _ := engine.RunIDFor(c.ID)
	if _, err := os.Stat(filepath.Join(home, "runs", run)); err == nil {
		t.Fatal("a run was created from another user's command")
	}
}

// runBriefly runs a daemon on home and returns its error, stopping it after
// two seconds if it started.
func runBriefly(t *testing.T, home string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return Run(ctx, Options{Home: home, Exe: testExe(t), NoSync: true, Logf: t.Logf, Poll: 20 * time.Millisecond})
}
