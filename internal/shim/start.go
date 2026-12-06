package shim

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// Start launches `exe shim <attemptDir>` detached: in a session of its own,
// with /dev/null as stdin, stdout and stderr, no other inherited
// descriptors, and / as its working directory. It does not wait for the
// shim, which must outlive the caller; a goroutine reaps it if it exits
// while the caller is still alive. Start returns the shim's pid, which is
// for messages only: liveness comes from Probe.
func Start(exe, attemptDir string) (pid int, err error) {
	return start(exe, attemptDir, nil)
}

// start is Start with the shim's environment given (nil inherits the
// caller's).
func start(exe, attemptDir string, env []string) (int, error) {
	dir, err := filepath.Abs(attemptDir)
	if err != nil {
		return 0, fmt.Errorf("shim: starting a shim for %s: %w", attemptDir, err)
	}
	return startDetached(exe, []string{"shim", dir}, env, nil)
}

// startDetached runs exe with args in a new session and does not wait. Its
// stdout and stderr go to logf, or to /dev/null when logf is nil.
func startDetached(exe string, args []string, env []string, logf *os.File) (int, error) {
	if strings.Contains(exe, "/") && !filepath.IsAbs(exe) {
		// The process starts in /, so a relative path would not resolve.
		abs, err := filepath.Abs(exe)
		if err != nil {
			return 0, fmt.Errorf("shim: starting %s: %w", exe, err)
		}
		exe = abs
	}
	cmd := exec.Command(exe, args...)
	cmd.Dir = "/"
	cmd.Env = env
	// Nil Stdin, Stdout and Stderr give /dev/null; os/exec passes no other
	// descriptor because Go opens every file close-on-exec.
	if logf != nil {
		cmd.Stdout, cmd.Stderr = logf, logf
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("shim: starting %s: %w", exe, err)
	}
	go cmd.Wait()
	return cmd.Process.Pid, nil
}

// StartDaemon starts the jackstay daemon for the data directory home. A shim
// calls it when it finds the daemon gone. It is a variable so tests can
// replace it; the default runs `<this executable> daemon` detached, with
// JACKSTAY_HOME set to home.
var StartDaemon = func(home string) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("shim: starting the daemon: %w", err)
	}
	return startDaemon(exe, home, os.Environ())
}

// DaemonLogFile is the daemon's log in the data directory. It matches
// daemon.LogFile, which this package cannot import.
const DaemonLogFile = "daemon.log"

// startDaemon runs `exe daemon` detached with env, JACKSTAY_HOME replaced by
// home, and its output appended to home/daemon.log, as daemon.Spawn does, so
// that a daemon a shim restarts is not silent.
func startDaemon(exe, home string, env []string) error {
	daemonEnv := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, "JACKSTAY_HOME=") {
			daemonEnv = append(daemonEnv, kv)
		}
	}
	daemonEnv = append(daemonEnv, "JACKSTAY_HOME="+home)
	logf, err := os.OpenFile(filepath.Join(home, DaemonLogFile), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("shim: starting the daemon: %w", err)
	}
	defer logf.Close()
	_, err = startDetached(exe, []string{"daemon"}, daemonEnv, logf)
	return err
}
