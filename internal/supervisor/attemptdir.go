package supervisor

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/jackstay-run/jackstay/engine"
	"github.com/jackstay-run/jackstay/internal/journal"
	"github.com/jackstay-run/jackstay/internal/shim"
)

// AttemptDir is the directory of the attempt ref under the data directory
// home: <home>/runs/<run>/attempts/<stage>.<visit>.<n>.
func AttemptDir(home string, ref engine.AttemptRef) string {
	name := ref.Stage + "." + strconv.Itoa(ref.Visit) + "." + strconv.Itoa(ref.N)
	return filepath.Join(home, "runs", ref.Run, "attempts", name)
}

// envFile is the run's captured environment, written by the daemon when the
// run was created.
func envFile(home, run string) string {
	return filepath.Join(home, "runs", run, "env.json")
}

// launchFor is the launch.json of a command attempt.
func (s *Supervisor) launchFor(ref engine.AttemptRef, spec engine.AttemptSpec) shim.Launch {
	id := engine.AttemptID(ref.Stage, ref.Visit, ref.N)
	l := shim.Launch{
		V:         shim.Version,
		Argv:      []string{"/bin/sh", "-c", Script(spec.Commands)},
		Cwd:       spec.Workdir,
		EnvSet:    map[string]string{"JACKSTAY_IDEMPOTENCY_KEY": id, "JACKSTAY_RUN": ref.Run},
		Interrupt: "INT",
		GraceMS:   s.grace,
		MaxWallMS: wallMS(time.Duration(spec.Timeout)),
		Home:      s.opt.Home,
		Attempt:   id,
	}
	if env := envFile(s.opt.Home, ref.Run); exists(env) {
		l.EnvFile = env
	}
	return l
}

// wallMS is d in whole milliseconds, rounded up so that a positive limit
// never becomes "none".
func wallMS(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	return int64((d + time.Millisecond - 1) / time.Millisecond)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// mkdirDurable creates dir and any missing parents, mode 0700, and flushes
// each new entry's parent directory so the new directories survive a crash.
func mkdirDurable(dir string) error {
	fi, err := os.Stat(dir)
	if err == nil {
		if !fi.IsDir() {
			return fmt.Errorf("supervisor: %s is not a directory", dir)
		}
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("supervisor: %w", err)
	}
	parent := filepath.Dir(dir)
	if parent != dir {
		if err := mkdirDurable(parent); err != nil {
			return err
		}
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("supervisor: %w", err)
	}
	if err := journal.SyncDir(parent); err != nil {
		return fmt.Errorf("supervisor: %w", err)
	}
	return nil
}

// readStarted reads the attempt's claim. ok is false while there is none,
// or while it cannot be decoded yet (a shim on a filesystem without hard
// links writes it in place).
func readStarted(dir string) (st shim.Started, ok bool, err error) {
	err = shim.ReadJSON(filepath.Join(dir, shim.StartedFile), &st)
	switch {
	case err == nil:
		return st, true, nil
	case errors.Is(err, fs.ErrNotExist):
		return st, false, nil
	}
	if b, rerr := os.ReadFile(filepath.Join(dir, shim.StartedFile)); rerr == nil && !complete(b) {
		return st, false, nil
	}
	return st, false, fmt.Errorf("supervisor: %w", err)
}

// complete reports whether b looks like a whole JSON file as the shim
// writes them: newline-terminated.
func complete(b []byte) bool {
	return len(b) > 0 && b[len(b)-1] == '\n'
}
