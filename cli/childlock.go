package cli

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/shim"
	"github.com/ravistakumar/jackstay/internal/supervisor"
)

// childLockWait is an attempt whose child has exited while a process the
// child started still holds the attempt's child.lock. That process left
// the child's process group (`setsid server &`), so the shim's sweep
// missed it, and it kept the descriptor the child inherited. The
// supervisor reports an attempt ended only once child.lock is free, so the
// journal still calls it running and the run does not move. Nothing the
// harness has can stop the process: the shim is gone, so neither the stage
// timeout nor `jackstay cancel` reaches it. A person can, so the CLI says
// which attempt waits and how to find the process (design appendix E).
type childLockWait struct {
	Attempt string // the attempt's ID, such as build.1.a1
	Lock    string // the path of its child.lock
	Code    int    // the exit code exit.json records
}

// text is what the CLI says about w.
func (w childLockWait) text() string {
	return fmt.Sprintf("exited (code %d); waiting for a process still holding %s — find it with: lsof %s",
		w.Code, w.Lock, shellWord(w.Lock))
}

// line is text with the attempt it is about.
func (w childLockWait) line() string { return "attempt " + w.Attempt + " " + w.text() }

// childLockWaits returns the attempts of s that wait on a straggler, in the
// order of their IDs. Only an attempt the journal still calls live can: an
// ended one is over, whatever its directory holds. It reads the attempt
// directories and probes locks without taking them from their owners, and
// it never fails: what it cannot tell it leaves out.
func childLockWaits(home string, s engine.RunState) []childLockWait {
	if abs, err := filepath.Abs(home); err == nil {
		home = abs // the path is for a person to paste into another directory
	}
	var out []childLockWait
	for _, id := range s.LiveAttempts() {
		a := s.Attempts[id]
		dir := supervisor.AttemptDir(home, engine.AttemptRef{Run: s.Run, Stage: a.Stage, Visit: a.Visit, N: a.N})
		if w, ok := probeChildLock(dir); ok {
			w.Attempt = id
			out = append(out, w)
		}
	}
	return out
}

// findWait returns the wait of attempt id in ws.
func findWait(ws []childLockWait, id string) (*childLockWait, bool) {
	i := slices.IndexFunc(ws, func(w childLockWait) bool { return w.Attempt == id })
	if i < 0 {
		return nil, false
	}
	return &ws[i], true
}

// probeChildLock reports whether the attempt in dir has exited (exit.json
// is there) while something other than its shim holds child.lock. The shim
// holds shim.lock for as long as it lives and lets go of its own descriptor
// on child.lock before it lets go of shim.lock, so a free shim.lock with a
// held child.lock is a process that is not the shim; a held shim.lock is
// the shim in its last moments, and the next look sees it gone. The locks
// are only probed (shim.LockHeld takes a shared lock for an instant), never
// held, and nothing is created.
func probeChildLock(dir string) (childLockWait, bool) {
	var e shim.Exit
	if shim.ReadJSON(filepath.Join(dir, shim.ExitFile), &e) != nil {
		return childLockWait{}, false
	}
	if held, err := shim.LockHeld(filepath.Join(dir, shim.ShimLockFile)); err != nil || held {
		return childLockWait{}, false
	}
	lock := filepath.Join(dir, shim.ChildLockFile)
	if held, err := shim.LockHeld(lock); err != nil || !held {
		return childLockWait{}, false
	}
	return childLockWait{Lock: lock, Code: e.ExitCode}, true
}

// shellWord returns s as one word of a shell command: as it is if it
// holds only characters no shell treats specially, else in single quotes.
func shellWord(s string) string {
	safe := s != ""
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_-./:@%+=,", r)) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
