// Package failpoint lets crash tests stop jackstay at a precise point.
//
// Code that has a point worth crashing at declares it once, at package level,
// and hits it where the crash should happen:
//
//	var fpBeforeWrite = failpoint.Declare("journal.append.before_write")
//	...
//	fpBeforeWrite.Hit()
//
// Nothing happens unless the environment says so. JACKSTAY_FAILPOINT holds a
// comma-separated list of rules, each name[@n][:action]: when the named point
// is hit for the n-th time (n defaults to 1) the action is taken. The actions
// are kill (the default), which records the hit and SIGKILLs the process
// there and then, and torn and enospc, which Hit returns for the code at the
// point to act out (write half of what it meant to, or fail as if the disk
// were full).
//
// If JACKSTAY_FAILPOINT_LOG names a file, every hit of every declared point is
// appended to it, one name per line, whether or not a rule fires, so that a
// crash suite can prove each point was reached.
//
// The environment is read once, on the first hit. With neither variable set a
// hit costs an atomic load.
package failpoint

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Action is what a failpoint asks of the code that hit it.
type Action int

const (
	// None means carry on as usual.
	None Action = iota
	// Torn asks for a partial write, after which the process kills itself
	// (see Kill).
	Torn
	// ENOSPC asks the code to fail as if the disk were full.
	ENOSPC

	// actKill is never returned: Hit kills the process instead.
	actKill
)

// String names the action as JACKSTAY_FAILPOINT spells it.
func (a Action) String() string {
	switch a {
	case None:
		return "none"
	case Torn:
		return "torn"
	case ENOSPC:
		return "enospc"
	case actKill:
		return "kill"
	}
	return fmt.Sprintf("Action(%d)", int(a))
}

// Point is a declared failpoint.
type Point struct{ name string }

// Name returns the point's name.
func (p Point) Name() string { return p.name }

var (
	regMu    sync.Mutex
	registry = map[string]bool{}
)

// Declare registers a failpoint called name and returns it. Call it at
// package level, so that Names lists every point once the program has
// started. Declaring a name twice returns the same point.
//
// Declare panics if name is empty or contains a comma, an at sign, a colon or
// white space, since no rule could name it.
func Declare(name string) Point {
	if name == "" || strings.ContainsAny(name, ",@: \t\n") {
		panic(fmt.Sprintf("failpoint: invalid name %q", name))
	}
	regMu.Lock()
	defer regMu.Unlock()
	registry[name] = true
	return Point{name: name}
}

// Names returns the names of all declared failpoints, sorted.
func Names() []string {
	regMu.Lock()
	defer regMu.Unlock()
	names := make([]string, 0, len(registry))
	for n := range registry {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// rule is one entry of JACKSTAY_FAILPOINT.
type rule struct {
	name string
	n    int
	act  Action
}

// config is the parsed environment and the hits counted under it.
type config struct {
	rules []rule
	log   string

	mu   sync.Mutex
	hits map[string]int
}

var (
	loadOnce sync.Once
	current  atomic.Pointer[config] // nil when nothing is configured
)

// load reads the environment the first time it is called.
func load() *config {
	loadOnce.Do(func() {
		spec, log := os.Getenv("JACKSTAY_FAILPOINT"), os.Getenv("JACKSTAY_FAILPOINT_LOG")
		if err := install(spec, log); err != nil {
			panic(err)
		}
	})
	return current.Load()
}

// setup replaces the configuration as if the environment held spec and log.
// It is for this package's tests.
func setup(spec, log string) error {
	loadOnce.Do(func() {})
	return install(spec, log)
}

func install(spec, log string) error {
	rules, err := parse(spec)
	if err != nil {
		return err
	}
	if len(rules) == 0 && log == "" {
		current.Store(nil)
		return nil
	}
	current.Store(&config{rules: rules, log: log, hits: map[string]int{}})
	return nil
}

// parse reads a JACKSTAY_FAILPOINT value.
func parse(spec string) ([]rule, error) {
	if strings.TrimSpace(spec) == "" {
		return nil, nil
	}
	var rules []rule
	for item := range strings.SplitSeq(spec, ",") {
		item = strings.TrimSpace(item)
		r := rule{n: 1, act: actKill}
		name, act, hasAct := strings.Cut(item, ":")
		if hasAct {
			switch act {
			case "kill":
				r.act = actKill
			case "torn":
				r.act = Torn
			case "enospc":
				r.act = ENOSPC
			default:
				return nil, fmt.Errorf("failpoint: JACKSTAY_FAILPOINT entry %q: unknown action %q (want kill, torn or enospc)", item, act)
			}
		}
		name, nth, hasN := strings.Cut(name, "@")
		if hasN {
			n, err := strconv.Atoi(nth)
			if err != nil || n < 1 {
				return nil, fmt.Errorf("failpoint: JACKSTAY_FAILPOINT entry %q: hit count %q is not a positive number", item, nth)
			}
			r.n = n
		}
		if name == "" || strings.ContainsAny(name, "@: \t") {
			return nil, fmt.Errorf("failpoint: JACKSTAY_FAILPOINT entry %q: bad point name %q", item, name)
		}
		r.name = name
		rules = append(rules, r)
	}
	return rules, nil
}

// Hit counts a hit of p and returns what the configuration asks for: None,
// Torn or ENOSPC. If it asks for kill, Hit logs the hit and kills the process
// with SIGKILL, and does not return.
//
// Hit panics if JACKSTAY_FAILPOINT cannot be parsed or the hit cannot be
// logged: a crash test that silently did not crash would pass for the wrong
// reason.
func (p Point) Hit() Action {
	c := load()
	if c == nil {
		return None
	}
	c.mu.Lock()
	c.hits[p.name]++
	n := c.hits[p.name]
	act := None
	for _, r := range c.rules {
		if r.name == p.name && r.n == n {
			act = r.act
			break
		}
	}
	c.mu.Unlock()

	if c.log != "" {
		if err := appendLog(c.log, p.name); err != nil {
			panic(err)
		}
	}
	if act == actKill {
		Kill()
	}
	return act
}

// appendLog appends name and a line feed to the file at path and fsyncs it.
func appendLog(path, name string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("failpoint: logging a hit: %w", err)
	}
	_, err = f.WriteString(name + "\n")
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("failpoint: logging a hit to %s: %w", path, err)
	}
	return nil
}

// Kill sends SIGKILL to the current process and never returns. It is what the
// kill action does, and what code acting out Torn calls once it has written
// its partial bytes.
func Kill() {
	syscall.Kill(os.Getpid(), syscall.SIGKILL)
	for {
		// The signal is normally delivered before Kill returns; wait for it
		// if it is not.
		time.Sleep(time.Second)
	}
}
