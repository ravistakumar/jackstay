package gitws

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// ErrRetryable marks a git failure that comes from another git process holding
// index.lock. The lock is never removed here: the other process is usually a
// git child of a killed daemon that is still finishing, so the caller should
// wait and reconcile again, and give up after a bounded number of tries.
var ErrRetryable = errors.New("gitws: git is busy; retry")

// harnessArgs is put in front of every git command the harness runs. It keeps
// the user's hooks and signing setup out of harness commits, stops git from
// running a garbage collection in the middle of a run, and stops it from
// starting the program a repository's core.fsmonitor names (repository config
// is something an agent may be able to write). The user's own global config is
// left alone: it is where the author identity comes from.
var harnessArgs = []string{
	"-c", "core.hooksPath=/dev/null",
	"-c", "commit.gpgsign=false",
	"-c", "gc.auto=0",
	"-c", "core.fsmonitor=false",
}

// inheritedGitVars are variables that would point git at some other
// repository, index or object store than the one a call names. A daemon
// started from inside a git hook inherits them.
var inheritedGitVars = map[string]bool{
	"GIT_DIR":                          true,
	"GIT_WORK_TREE":                    true,
	"GIT_INDEX_FILE":                   true,
	"GIT_COMMON_DIR":                   true,
	"GIT_OBJECT_DIRECTORY":             true,
	"GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
	"GIT_NAMESPACE":                    true,
	"GIT_PREFIX":                       true,
}

// Error is a failed git command. Its message names the command and carries
// git's own stderr. It unwraps to the underlying cause, to ErrRetryable when
// index.lock was the problem, and to the context's error when the context
// ended first.
type Error struct {
	// Args are the git arguments, without the harness's -c overrides.
	Args []string
	// ExitCode is git's exit status, or -1 when git did not run to completion.
	ExitCode int
	// Stderr is what git printed to stderr, trimmed.
	Stderr string

	cause     error
	ctxErr    error
	retryable bool
}

func (e *Error) Error() string {
	msg := e.Stderr
	switch {
	case msg == "":
		msg = e.cause.Error()
	case e.ExitCode < 0:
		msg += " (" + e.cause.Error() + ")"
	}
	return fmt.Sprintf("gitws: git %s: %s", strings.Join(e.Args, " "), msg)
}

func (e *Error) Unwrap() []error {
	errs := []error{e.cause}
	if e.retryable {
		errs = append(errs, ErrRetryable)
	}
	if e.ctxErr != nil {
		errs = append(errs, e.ctxErr)
	}
	return errs
}

// indexLockBusy matches git's own complaint that another process holds an
// index.lock: a line of stderr that is that fatal error and nothing else.
// Anchoring it to a whole line matters, because git's other error messages
// echo file names, which the agent chooses: a file named after the complaint
// must not turn "cannot read this file" into "retry", for a caller that
// retries ErrRetryable would never stop. (A file name that holds a newline can
// still forge a line of its own, so a caller must cap its retries.)
var indexLockBusy = regexp.MustCompile(`(?m)^fatal: Unable to create '.*index\.lock': File exists\.$`)

// isIndexLockBusy reports whether git's stderr is that complaint.
func isIndexLockBusy(stderr string) bool { return indexLockBusy.MatchString(stderr) }

// exitCode reports git's exit status carried by err, or -1.
func exitCode(err error) int {
	var ge *Error
	if errors.As(err, &ge) {
		return ge.ExitCode
	}
	return -1
}

// stderrOf reports git's stderr carried by err, or "".
func stderrOf(err error) string {
	var ge *Error
	if errors.As(err, &ge) {
		return ge.Stderr
	}
	return ""
}

// call is one way of running git: where, with what extra environment, and
// with what on stdin.
type call struct {
	dir   string   // working directory; "" means this process's
	env   []string // extra KEY=VALUE pairs, after the inherited environment
	args  []string // extra git options, after harnessArgs and before the command
	stdin []byte
	// outDir, when set, is a private directory (the harness's <home>/tmp/git)
	// in which git's output goes to unlinked files instead of pipes; see exec.
	outDir string
}

// maxStderr bounds what is kept of git's stderr: its last 64 KiB. Messages
// worth reading are short; a git that prints without end (or a repository
// set up to make it) must not exhaust the daemon's memory.
const maxStderr = 64 << 10

// run runs `git <harnessArgs> <args...>` and returns its stdout. On failure it
// still returns what git wrote to stdout, with an *Error. Use it for commands
// whose output is small; stream sends the rest to a writer.
func (c call) run(ctx context.Context, args ...string) ([]byte, error) {
	var stdout bytes.Buffer
	err := c.exec(ctx, &stdout, args)
	return stdout.Bytes(), err
}

// stream runs `git <harnessArgs> <args...>` and writes its stdout to w as it
// comes. An error from w stops git and is returned (wrapped in an *Error).
func (c call) stream(ctx context.Context, w io.Writer, args ...string) error {
	return c.exec(ctx, w, args)
}

func (c call) exec(ctx context.Context, w io.Writer, args []string) error {
	full := make([]string, 0, len(harnessArgs)+len(c.args)+len(args))
	full = append(full, harnessArgs...)
	full = append(full, c.args...)
	full = append(full, args...)

	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Dir = c.dir
	cmd.Env = gitEnv(c.env)
	if c.stdin != nil {
		cmd.Stdin = bytes.NewReader(c.stdin)
	}
	stdout := &firstErrWriter{w: w}
	stderr := &tailBuffer{max: maxStderr}
	var outFile, errFile *os.File
	if c.outDir != "" {
		// git writes to unnamed regular files, not to pipes: a git that
		// outlives a killed daemon must finish rather than die of SIGPIPE
		// at its next message, which for `worktree add` means deleting the
		// worktree it was making. Its output is copied out once it exits.
		var err error
		if outFile, err = anonymousFile(c.outDir); err != nil {
			return err
		}
		defer outFile.Close()
		if errFile, err = anonymousFile(c.outDir); err != nil {
			return err
		}
		defer errFile.Close()
		cmd.Stdout, cmd.Stderr = outFile, errFile
	} else {
		cmd.Stdout, cmd.Stderr = stdout, stderr
	}
	// git runs in a process group of its own. When the context ends, ask
	// the whole group to stop: git removes its lock files on SIGTERM, and
	// anything git started (an alias's shell, a hook, a filter) goes with it
	// instead of holding git's pipes open. If git has still not exited
	// five seconds later, WaitDelay kills it and stops waiting on the pipes.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return signalGroup(cmd.Process, syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second

	err := cmd.Run()
	if outFile != nil {
		// With pipes, Run waits for everything that holds them, git's own
		// children included; with files it returns when git exits. Wait
		// for the rest of git's process group just as long.
		waitGroup(cmd.Process, cmd.WaitDelay)
		if cerr := copyFrom(stdout, outFile, -1); cerr != nil && stdout.err == nil {
			stdout.err = fmt.Errorf("gitws: reading git's output: %w", cerr)
		}
		copyFrom(stderr, errFile, maxStderr)
	}
	if err != nil || stdout.err != nil {
		if stdout.err != nil {
			// git most likely died of the closed pipe; the writer's
			// error is the cause worth reporting.
			err = stdout.err
		}
		ge := &Error{Args: args, ExitCode: -1, Stderr: strings.TrimSpace(stderr.String()), cause: err, ctxErr: ctx.Err()}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			ge.ExitCode = ee.ExitCode()
		}
		ge.retryable = isIndexLockBusy(ge.Stderr)
		return ge
	}
	return nil
}

// waitGroup waits up to d for the process group led by p (which has exited)
// to be empty, then kills what is left of it.
func waitGroup(p *os.Process, d time.Duration) {
	if p == nil || p.Pid <= 1 {
		return
	}
	deadline := time.Now().Add(d)
	for syscall.Kill(-p.Pid, 0) == nil {
		if time.Now().After(deadline) {
			syscall.Kill(-p.Pid, syscall.SIGKILL)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// anonymousFile creates a file in dir and unlinks it at once,
// returning it open for reading and writing. The name exists only for that
// moment (made with O_EXCL and a random suffix), so nothing is left behind,
// even by a daemon killed while git runs.
func anonymousFile(dir string) (*os.File, error) {
	f, err := os.CreateTemp(dir, "out-*")
	if err != nil {
		return nil, fmt.Errorf("gitws: %w", err)
	}
	if err := os.Remove(f.Name()); err != nil {
		f.Close()
		return nil, fmt.Errorf("gitws: %w", err)
	}
	return f, nil
}

// copyFrom copies f, from its start, to w; with tail >= 0, only its last
// tail bytes.
func copyFrom(w io.Writer, f *os.File, tail int64) error {
	start := int64(0)
	if tail >= 0 {
		fi, err := f.Stat()
		if err != nil {
			return err
		}
		start = max(0, fi.Size()-tail)
	}
	_, err := io.Copy(w, io.NewSectionReader(f, start, 1<<62))
	return err
}

// firstErrWriter passes writes to w and remembers the first error.
type firstErrWriter struct {
	w   io.Writer
	err error
}

func (f *firstErrWriter) Write(p []byte) (int, error) {
	if f.err != nil {
		return 0, f.err
	}
	n, err := f.w.Write(p)
	if err != nil {
		f.err = err
	}
	return n, err
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	max int
	b   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) >= t.max {
		t.b = append(t.b[:0], p[len(p)-t.max:]...)
		return n, nil
	}
	if over := len(t.b) + len(p) - t.max; over > 0 {
		t.b = append(t.b[:0], t.b[over:]...)
	}
	t.b = append(t.b, p...)
	return n, nil
}

func (t *tailBuffer) String() string { return string(t.b) }

// gitEnv builds a git child's environment: the caller's, minus variables that
// redirect git, plus the settings every harness call needs. LC_ALL=C keeps
// git's messages in English so that the few places that read them work under
// any locale. GIT_OPTIONAL_LOCKS=0 stops read-only commands such as status
// from refreshing (and so rewriting) the user's index.
func gitEnv(extra []string) []string {
	inherited := os.Environ()
	env := make([]string, 0, len(inherited)+len(extra)+3)
	for _, kv := range inherited {
		name, _, _ := strings.Cut(kv, "=")
		if inheritedGitVars[name] {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
	return append(env, extra...)
}

// splitLines splits git output into its non-empty lines.
func splitLines(out []byte) []string {
	var res []string
	for _, l := range strings.Split(string(out), "\n") {
		if l = strings.TrimRight(l, "\r"); l != "" {
			res = append(res, l)
		}
	}
	return res
}

// oneLine returns git output that is expected to be a single line.
func oneLine(out []byte) string {
	return strings.TrimRight(string(out), "\r\n")
}

// signalGroup sends sig to p's process group (p leads it: git runs with
// Setpgid). A group that is already gone is reported as os.ErrProcessDone,
// which exec.Cmd treats as "nothing to cancel".
func signalGroup(p *os.Process, sig syscall.Signal) error {
	if p.Pid <= 1 {
		return os.ErrProcessDone
	}
	if err := syscall.Kill(-p.Pid, sig); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	return nil
}
