package journal

import (
	"errors"
	"os"
	"syscall"
	"testing"
)

// Dir.Failed reports the sticky failure of the ledger or of an open run's
// journal, so the daemon can fail closed on a write error it did not see
// itself (an anchor, a seal).
func TestDirFailed(t *testing.T) {
	var fail bool
	hookWrite(t, func(f *os.File, b []byte) (int, error) {
		if fail {
			return 0, syscall.ENOSPC
		}
		return f.Write(b)
	})

	t.Run("ledger", func(t *testing.T) {
		fail = false
		d := openDir(t, t.TempDir(), dirOptions())
		defer d.Close(false)
		run, _ := createRun(t, d)
		if err := d.Failed(); err != nil {
			t.Fatalf("Failed before any error = %v", err)
		}
		fail = true
		if err := d.Anchor(run); !errors.Is(err, ErrFailed) {
			t.Fatalf("Anchor = %v, want ErrFailed", err)
		}
		fail = false
		if err := d.Failed(); !errors.Is(err, ErrFailed) || !errors.Is(err, syscall.ENOSPC) {
			t.Fatalf("Failed = %v, want the ledger's ErrFailed", err)
		}
	})
	t.Run("run", func(t *testing.T) {
		fail = false
		d := openDir(t, t.TempDir(), dirOptions())
		defer d.Close(false)
		_, f := createRun(t, d)
		fail = true
		if _, err := f.Append(f.Head().Seq, Draft{Type: "test.step", Actor: SystemActor}); !errors.Is(err, ErrFailed) {
			t.Fatalf("Append = %v, want ErrFailed", err)
		}
		fail = false
		if err := d.Failed(); !errors.Is(err, ErrFailed) {
			t.Fatalf("Failed = %v, want the run's ErrFailed", err)
		}
	})
}
