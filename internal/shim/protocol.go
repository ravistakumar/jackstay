package shim

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/ravistakumar/jackstay/internal/fsread"
	"github.com/ravistakumar/jackstay/internal/journal"
)

// Version is the protocol version written in the "v" field of every file.
const Version = 1

// The files of an attempt directory.
const (
	LaunchFile    = "launch.json"
	ShimLockFile  = "shim.lock"
	ChildLockFile = "child.lock"
	StartedFile   = "started.json"
	ChildFile     = "child.json"
	StdoutFile    = "stdout.log"
	StderrFile    = "stderr.log"
	CancelFile    = "cancel"
	ExitFile      = "exit.json"
	// ShimLogFile collects the shim's own errors; it never writes to a
	// terminal.
	ShimLogFile = "shim.log"
)

// Launch is launch.json: what the shim is to run, written by the daemon.
type Launch struct {
	V    int      `json:"v"`
	Argv []string `json:"argv"`
	Cwd  string   `json:"cwd"`
	// Stdin names a file inside the attempt directory, such as "prompt.md";
	// empty means /dev/null.
	Stdin string `json:"stdin,omitempty"`
	// EnvFile is the absolute path of a JSON object {"NAME":"value"} giving
	// the child's whole base environment. Empty means a base of PATH alone,
	// taken from the shim's own environment.
	EnvFile string `json:"env_file,omitempty"`
	// EnvSet is added to the base environment, overriding it.
	EnvSet map[string]string `json:"env_set,omitempty"`
	// Interrupt is the first signal of the stop ladder: "INT" or "TERM".
	Interrupt string `json:"interrupt"`
	// GraceMS is how long to wait after the interrupt, then after SIGTERM,
	// before escalating.
	GraceMS   [2]int `json:"grace_ms"`
	MaxWallMS int64  `json:"max_wall_ms,omitempty"`
	// Home is the data directory, where the shim checks the daemon is alive.
	// Empty disables the check.
	Home    string `json:"home"`
	Attempt string `json:"attempt"`
}

// Started is started.json, the shim's claim on the attempt.
type Started struct {
	V          int    `json:"v"`
	Attempt    string `json:"attempt"`
	ShimPID    int    `json:"shim_pid"`
	ArgvSHA256 string `json:"argv_sha256"`
}

// Child is child.json, written once the child has started. It is for the
// shim and for messages to people; the daemon never signals it.
type Child struct {
	ChildPID int `json:"child_pid"`
	PGID     int `json:"pgid"`
}

// Exit is exit.json, how the child ended. A child that could not be started
// has ExitCode -1 and Error set. A child killed by a signal has Signal set
// (such as "KILL") and ExitCode 128 plus the signal number.
type Exit struct {
	V           int       `json:"v"`
	ExitCode    int       `json:"exit_code"`
	Signal      string    `json:"signal"`
	EndedAt     time.Time `json:"ended_at"`
	StdoutBytes int64     `json:"stdout_bytes"`
	Cancel      struct {
		Requested bool `json:"requested"`
	} `json:"cancel"`
	Error string `json:"error"`
}

// argvSHA256 is the hex SHA-256 of argv's JSON encoding.
func argvSHA256(argv []string) string {
	b, _ := json.Marshal(argv)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// WriteJSONAtomic writes v as JSON to dir/name, mode 0600, so that readers
// see either the old file or the whole new one: it writes a temporary file,
// fsyncs it, renames it into place and fsyncs dir.
func WriteJSONAtomic(dir, name string, v any) error {
	tmp, err := writeTemp(dir, name, v)
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("shim: writing %s: %w", name, err)
	}
	return syncDir(dir)
}

// errClaimed is returned by claim when started.json already exists.
var errClaimed = errors.New("shim: attempt already claimed")

// linkFn is os.Link; tests replace it to simulate a filesystem without hard
// links.
var linkFn = os.Link

// claim creates dir/started.json from s, failing with errClaimed if it
// exists. Like O_EXCL, but the file appears whole: the content is written to
// a temporary file first and hard-linked into place, which fails if the name
// is taken. On a filesystem without hard links it falls back to creating the
// file with O_EXCL, where a reader may for an instant see it incomplete.
func claim(dir string, s Started) error {
	tmp, err := writeTemp(dir, StartedFile, s)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	err = linkFn(tmp, filepath.Join(dir, StartedFile))
	switch {
	case errors.Is(err, fs.ErrExist):
		return errClaimed
	case err != nil:
		os.Remove(tmp)
		return claimExclusive(dir, s)
	}
	if err := os.Remove(tmp); err != nil {
		return fmt.Errorf("shim: claiming %s: %w", dir, err)
	}
	return syncDir(dir)
}

// claimExclusive is claim without hard links: it creates started.json with
// O_CREATE|O_EXCL and writes it in place.
func claimExclusive(dir string, s Started) error {
	b, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("shim: encoding %s: %w", StartedFile, err)
	}
	f, err := os.OpenFile(filepath.Join(dir, StartedFile), os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_CLOEXEC, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return errClaimed
	}
	if err != nil {
		return fmt.Errorf("shim: claiming %s: %w", dir, err)
	}
	_, err = f.Write(append(b, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		// The claim stands even half-written: the attempt is this shim's.
		return fmt.Errorf("shim: claiming %s: %w", dir, err)
	}
	return syncDir(dir)
}

// writeTemp writes v as JSON to a new fsynced temporary file in dir and
// returns its path.
func writeTemp(dir, name string, v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("shim: encoding %s: %w", name, err)
	}
	b = append(b, '\n')
	f, err := os.CreateTemp(dir, "."+name+".tmp-*")
	if err != nil {
		return "", fmt.Errorf("shim: writing %s: %w", name, err)
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", fmt.Errorf("shim: writing %s: %w", name, err)
	}
	return f.Name(), nil
}

// maxJSON bounds what ReadJSON reads. The largest of these files,
// launch.json and env.json, come from a command under the inbox's 1 MiB
// limit.
const maxJSON = 4 << 20

// ReadJSON decodes the JSON file at path into v. A missing file gives an
// error that matches fs.ErrNotExist. The file must be a regular file, not a
// symbolic link or a FIFO, of at most 4 MiB: a process in the attempt can
// write the attempt directory.
func ReadJSON(path string, v any) error {
	b, err := fsread.Read(path, maxJSON)
	if err != nil {
		return fmt.Errorf("shim: reading %s: %w", path, err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("shim: decoding %s: %w", path, err)
	}
	return nil
}

func syncDir(dir string) error {
	if err := journal.SyncDir(dir); err != nil {
		return fmt.Errorf("shim: %w", err)
	}
	return nil
}

// flock applies op to f, retrying on EINTR.
func flock(f *os.File, op int) error {
	for {
		err := syscall.Flock(int(f.Fd()), op)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// lockRetry is how long the shim keeps trying for a lock that a probe may
// be holding for an instant.
const lockRetry = time.Second

// lockExclusive takes LOCK_EX on f without blocking, retrying for up to
// lockRetry while someone else holds the lock. It returns
// syscall.EWOULDBLOCK if the lock stays taken.
func lockExclusive(f *os.File) error {
	deadline := time.Now().Add(lockRetry)
	for {
		err := flock(f, syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// LockHeld reports whether someone holds a lock on the file at path, such
// as an attempt's child.lock. It takes LOCK_SH without blocking on a fresh
// descriptor and drops it at once; it never creates the file. A missing
// file is not held. Any other failure is returned as an error, never
// reported as "not held".
func LockHeld(path string) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_CLOEXEC, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("shim: probing %s: %w", path, err)
	}
	defer f.Close()
	switch err := flock(f, syscall.LOCK_SH|syscall.LOCK_NB); {
	case err == nil:
		flock(f, syscall.LOCK_UN)
		return false, nil
	case errors.Is(err, syscall.EWOULDBLOCK):
		return true, nil
	default:
		return false, fmt.Errorf("shim: probing %s: %w", path, err)
	}
}

// signalNames spells signals as kill -l does, without the SIG prefix.
var signalNames = map[syscall.Signal]string{
	syscall.SIGHUP:  "HUP",
	syscall.SIGINT:  "INT",
	syscall.SIGQUIT: "QUIT",
	syscall.SIGILL:  "ILL",
	syscall.SIGTRAP: "TRAP",
	syscall.SIGABRT: "ABRT",
	syscall.SIGBUS:  "BUS",
	syscall.SIGFPE:  "FPE",
	syscall.SIGKILL: "KILL",
	syscall.SIGUSR1: "USR1",
	syscall.SIGSEGV: "SEGV",
	syscall.SIGUSR2: "USR2",
	syscall.SIGPIPE: "PIPE",
	syscall.SIGALRM: "ALRM",
	syscall.SIGTERM: "TERM",
	syscall.SIGXCPU: "XCPU",
	syscall.SIGXFSZ: "XFSZ",
	syscall.SIGSYS:  "SYS",
}

// signalName names sig as exit.json records it, such as "KILL".
func signalName(sig syscall.Signal) string {
	if n, ok := signalNames[sig]; ok {
		return n
	}
	return fmt.Sprintf("SIG%d", int(sig))
}
