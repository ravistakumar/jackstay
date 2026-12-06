package supervisor

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/ravistakumar/jackstay/internal/shim"
)

// HeldChildLocks lists the child.lock files something holds, and only
// those.
func TestHeldChildLocks(t *testing.T) {
	home := t.TempDir()
	if got, err := HeldChildLocks(home, "run_x"); err != nil || len(got) != 0 {
		t.Fatalf("no attempts: %v, %v", got, err)
	}
	var paths []string
	for _, a := range []string{"build.1.1", "build.2.1"} {
		dir := filepath.Join(home, "runs", "run_x", "attempts", a)
		os.MkdirAll(dir, 0o700)
		p := filepath.Join(dir, shim.ChildLockFile)
		os.WriteFile(p, nil, 0o600)
		paths = append(paths, p)
	}
	f, err := os.Open(paths[1])
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	got, err := HeldChildLocks(home, "run_x")
	if err != nil || len(got) != 1 || got[0] != paths[1] {
		t.Fatalf("HeldChildLocks = %v, %v; want [%s]", got, err, paths[1])
	}
}
