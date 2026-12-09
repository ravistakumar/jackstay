package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/ravistakumar/jackstay/internal/failpoint"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/internal/scrub"
)

// fpEnvAfterScrub: the run's attempt files are rewritten scrubbed, its
// env.json not yet removed. The next removal scrubs again (nothing is left
// to replace) and removes it.
var fpEnvAfterScrub = failpoint.Declare("env.remove.after_scrub")

// RemoveEnv removes run's env.json under home, durably, once the output
// files of the run's attempts (stdout.log, stderr.log and the spooled tool
// calls) are rewritten with the values of secret, the workflow's
// env.secret, replaced: the files outlive env.json, and so must not hold
// what it held. A crash between the two leaves env.json, and the next call
// does both again. It reports whether env.json was there.
func RemoveEnv(home, run string, secret []string) (bool, error) {
	dir := filepath.Join(home, "runs", run)
	p := filepath.Join(dir, EnvFile)
	if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	sc, err := scrub.Load(p, secret)
	if err != nil {
		return true, fmt.Errorf("daemon: removing %s: %w", p, err)
	}
	if err := scrub.RewriteRun(dir, sc); err != nil {
		return true, fmt.Errorf("daemon: removing %s: %w", p, err)
	}
	fpEnvAfterScrub.Hit()
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return true, fmt.Errorf("daemon: %w", err)
	}
	if err := journal.SyncDir(dir); err != nil {
		return true, fmt.Errorf("daemon: %w", err)
	}
	return true, nil
}
