package supervisor

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/shim"
)

// Options configures a Supervisor.
type Options struct {
	// Home is the data directory (JACKSTAY_HOME).
	Home string
	// Exe is the path of the jackstay binary that shims are started from
	// (os.Executable in production).
	Exe string
	// Blobs is where an attempt's stdout goes when it ends. Nil means the
	// store under Home.
	Blobs *blob.Store
	// Poll is how often an attempt directory is looked at. Default 250ms.
	Poll time.Duration
	// ProgressEvery is the shortest time between two progress
	// observations of one attempt. Default 15s.
	ProgressEvery time.Duration
	// Logf receives diagnostics. Nil discards them.
	Logf func(string, ...any)
	// Runners makes the runner of an agent attempt, by the runner's name.
	// Nil means the fake runner alone, run by Exe.
	Runners map[string]RunnerFor
}

// The defaults of Options and of launch.json.
const (
	DefaultPoll          = 250 * time.Millisecond
	DefaultProgressEvery = 15 * time.Second
	// defaultStartWait is how long StartAttempt waits for a shim it started
	// to claim the attempt before giving up with an error.
	defaultStartWait = 30 * time.Second
	// defaultSweepEvery is how often a followed attempt's out/ is swept.
	defaultSweepEvery = 10 * time.Second
	// halfPublishedAge is the age past which a staged spool file is taken
	// to be left by a writer that died mid-publish: the daemon's age for
	// inbox/tmp and replies/.tmp (design appendix I).
	halfPublishedAge = time.Minute
)

// Observation reasons for a lost attempt.
const (
	ReasonNeverStarted = "never started"
	ReasonShimDied     = "shim died"
	// ReasonDirRemoved: the attempt directory disappeared while the
	// attempt was followed.
	ReasonDirRemoved = "attempt directory removed"
)

// Supervisor runs command and agent attempts in detached shims and follows
// them. It implements engine.Supervisor and is safe for concurrent use.
type Supervisor struct {
	opt Options
	// grace is launch.json's grace_ms; tests shorten it.
	grace [2]int
	// startWait bounds the wait for a claim; tests shorten it.
	startWait time.Duration
	// sweepEvery is how often a followed attempt's out/ is swept, and
	// sweepAge the age past which a staged file there counts as left by a
	// dead writer; tests shorten them.
	sweepEvery, sweepAge time.Duration

	mu       sync.Mutex
	starting map[string]*sync.Mutex // per attempt dir
	// launched records when this supervisor last started a shim for an
	// attempt dir. Until that shim takes shim.lock, Probe sees the attempt
	// as not started; launch must not start a second shim meanwhile.
	launched map[string]time.Time
}

var _ engine.Supervisor = (*Supervisor)(nil)

// New returns a Supervisor with opt, defaults filled in.
func New(opt Options) *Supervisor {
	if opt.Blobs == nil {
		opt.Blobs = blob.New(opt.Home)
	}
	if opt.Poll <= 0 {
		opt.Poll = DefaultPoll
	}
	if opt.ProgressEvery <= 0 {
		opt.ProgressEvery = DefaultProgressEvery
	}
	if opt.Logf == nil {
		opt.Logf = func(string, ...any) {}
	}
	if opt.Runners == nil {
		opt.Runners = defaultRunners(opt.Exe)
	}
	return &Supervisor{
		opt:        opt,
		grace:      [2]int{5000, 10000},
		startWait:  defaultStartWait,
		sweepEvery: defaultSweepEvery,
		sweepAge:   halfPublishedAge,
		starting:   map[string]*sync.Mutex{},
		launched:   map[string]time.Time{},
	}
}

// StartAttempt starts the attempt ref unless it was started already, then
// follows it, reporting started, progress and the end to sink. It blocks
// until the attempt ends and was reported (and returns nil) or ctx is done
// (and returns ctx's error, leaving the attempt running). It is idempotent
// per ref: for an attempt that was started before, it starts nothing and
// reports what it finds, from the start.
//
// An agent attempt is launched through its runner (Options.Runners): the
// attempt directory gets the runner's files, prompt.md, context.json and
// the artifacts the agent may read before the shim starts; an attempt
// after the first of its visit (a resume, a nudge or a fresh start) first
// waits while the previous attempt's child.lock is held. One that can
// never start (a blob missing, an unknown runner) is reported lost, with
// CannotStart. Its
// output is decoded by the runner's decoder, which adds the session it
// binds, its usage and why its turn ended to what is reported.
func (s *Supervisor) StartAttempt(ctx context.Context, ref engine.AttemptRef, spec engine.AttemptSpec, sink engine.Sink) error {
	if spec.Kind != engine.AttemptKindCommand && spec.Kind != engine.AttemptKindAgent {
		sink.Observe(s.obs(ref, engine.Observation{Kind: engine.ObsLost,
			Reason: fmt.Sprintf("attempt kind %q is not supported", spec.Kind)}))
		return nil
	}
	dir := AttemptDir(s.opt.Home, ref)
	if spec.Kind == engine.AttemptKindAgent && ref.N > 1 {
		if err := s.awaitPrevious(ctx, ref, dir); err != nil {
			return err
		}
	}
	if err := s.launch(ref, spec, dir); errors.Is(err, errNoStart) {
		sink.Observe(s.obs(ref, engine.Observation{Kind: engine.ObsLost, Reason: err.Error(), CannotStart: true}))
		return nil
	} else if err != nil {
		return err
	}
	st, err := s.awaitClaim(ctx, dir)
	if err != nil {
		return err
	}
	// Claimed: from now on Probe tells the state, so the launch record
	// is no longer needed.
	s.mu.Lock()
	delete(s.launched, dir)
	s.mu.Unlock()
	sink.Observe(s.obs(ref, engine.Observation{Kind: engine.ObsStarted, ShimPID: st.ShimPID}))
	return s.follow(ctx, ref, spec, dir, engine.Cursor{}, sink)
}

// awaitPrevious waits, before agent attempt ref (not the first of its
// visit) is started, while the previous attempt's child.lock is held: a
// process of that attempt still runs in the worktree, and a resume must
// not run beside it (design appendix E). The engine has seen that attempt
// end, which the supervisor reports only once the lock is free, so this
// only waits for a straggler that took the lock again, or for one whose
// end a previous daemon reported in a way this one cannot see. An attempt
// already started is not held up: the wait is for its start only.
func (s *Supervisor) awaitPrevious(ctx context.Context, ref engine.AttemptRef, dir string) error {
	if v, err := shim.Probe(dir); err == nil && v.State != shim.NotStarted {
		return nil
	}
	prev := ref
	prev.N--
	lock := filepath.Join(AttemptDir(s.opt.Home, prev), shim.ChildLockFile)
	logged := false
	for {
		held, err := shim.LockHeld(lock)
		if err == nil && !held {
			return nil
		}
		if !logged {
			logged = true
			why := "is held"
			if err != nil {
				why = fmt.Sprintf("cannot be probed (%v)", err)
			}
			s.opt.Logf("supervisor: %s waits to start: %s %s", filepath.Base(dir), lock, why)
		}
		if err := s.sleep(ctx); err != nil {
			return err
		}
	}
}

// launch writes launch.json and starts a shim, unless the attempt has been
// started (it has a claim, or a live shim). Calls for one attempt are
// serialised in this process; across processes the shim's lock and claim
// keep a second shim from running the child again.
func (s *Supervisor) launch(ref engine.AttemptRef, spec engine.AttemptSpec, dir string) error {
	mu := s.dirLock(dir)
	mu.Lock()
	defer mu.Unlock()
	v, err := shim.Probe(dir)
	if err != nil {
		return fmt.Errorf("supervisor: %w", err)
	}
	if v.State != shim.NotStarted {
		return nil
	}
	// A shim this supervisor started recently may not have locked the
	// attempt yet. Leave it to claim the attempt; awaitClaim gives up on it
	// after startWait, and a later call may then start another.
	s.mu.Lock()
	at, ok := s.launched[dir]
	s.mu.Unlock()
	if ok && time.Since(at) < s.startWait {
		return nil
	}
	if err := mkdirDurable(dir); err != nil {
		return err
	}
	l := s.launchFor(ref, spec)
	if spec.Kind == engine.AttemptKindAgent {
		if l, err = s.prepareAgent(ref, spec, dir); err != nil {
			return err
		}
	}
	if err := shim.WriteJSONAtomic(dir, shim.LaunchFile, l); err != nil {
		return fmt.Errorf("supervisor: %w", err)
	}
	pid, err := shim.Start(s.opt.Exe, dir)
	if err != nil {
		return fmt.Errorf("supervisor: %w", err)
	}
	s.mu.Lock()
	s.launched[dir] = time.Now()
	s.mu.Unlock()
	s.opt.Logf("supervisor: started shim %d for %s", pid, dir)
	return nil
}

func (s *Supervisor) dirLock(dir string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	mu, ok := s.starting[dir]
	if !ok {
		mu = &sync.Mutex{}
		s.starting[dir] = mu
	}
	return mu
}

// awaitClaim polls until the attempt has a claim (started.json) and
// returns it. A shim that has not claimed the attempt within startWait,
// while no shim holds the attempt, is an error: the caller may start
// again.
func (s *Supervisor) awaitClaim(ctx context.Context, dir string) (shim.Started, error) {
	deadline := time.Now().Add(s.startWait)
	for {
		st, ok, err := readStarted(dir)
		if err != nil || ok {
			return st, err
		}
		v, err := shim.Probe(dir)
		if err != nil {
			return st, fmt.Errorf("supervisor: %w", err)
		}
		if v.State == shim.Exited || v.State == shim.Lost {
			// Claimed for sure; a claim still unreadable now was left
			// damaged by a shim that died, and has no pid to give.
			if st, ok, _ := readStarted(dir); ok {
				return st, nil
			}
			return shim.Started{}, nil
		}
		if v.State == shim.NotStarted && time.Now().After(deadline) {
			return st, fmt.Errorf("supervisor: no shim claimed %s within %v", dir, s.startWait)
		}
		if err := s.sleep(ctx); err != nil {
			return st, err
		}
	}
}

// Reattach follows the attempt ref from the cursor from: it reports
// started (the engine may never have journaled it; a repeat is dropped),
// then progress past from.Offset and the tool calls past from.OutSeq, then
// the end. spec is the attempt's journaled spec: an agent's output before
// from.Offset is fed to a new decoder again, unreported. An attempt that
// was never
// started is reported lost, after a cancel request has made sure that no
// shim still on its way can start it. Like StartAttempt it blocks until the
// end was reported or ctx is done. It must not run concurrently with
// StartAttempt for the same ref; the engine guarantees this by keeping one
// in-flight key per attempt.
func (s *Supervisor) Reattach(ctx context.Context, ref engine.AttemptRef, spec engine.AttemptSpec, from engine.Cursor, sink engine.Sink) error {
	dir := AttemptDir(s.opt.Home, ref)
	v, err := shim.Probe(dir)
	if err != nil {
		return fmt.Errorf("supervisor: %w", err)
	}
	if v.State == shim.NotStarted && exists(dir) {
		// A shim may have been started and not have claimed the attempt
		// yet. With the cancel file in place it can no longer start the
		// child (it checks after claiming), so a second NotStarted is
		// final; anything else is followed.
		if err := shim.RequestCancel(dir); err != nil {
			return fmt.Errorf("supervisor: %w", err)
		}
		if v, err = shim.Probe(dir); err != nil {
			return fmt.Errorf("supervisor: %w", err)
		}
	}
	if v.State == shim.NotStarted {
		sink.Observe(s.obs(ref, engine.Observation{Kind: engine.ObsLost, Reason: ReasonNeverStarted}))
		return nil
	}
	st, err := s.awaitClaim(ctx, dir)
	if err != nil {
		return err
	}
	sink.Observe(s.obs(ref, engine.Observation{Kind: engine.ObsStarted, ShimPID: st.ShimPID}))
	return s.follow(ctx, ref, spec, dir, from, sink)
}

// CancelAttempt asks the attempt's shim to stop its child, by creating the
// cancel file, and returns once that request is durable. The end is
// reported by whoever follows the attempt. For an attempt that has not
// started, it creates the directory and the cancel file first: a shim
// started afterwards then never starts the child, and the attempt ends
// lost.
func (s *Supervisor) CancelAttempt(ctx context.Context, ref engine.AttemptRef) error {
	dir := AttemptDir(s.opt.Home, ref)
	if err := mkdirDurable(dir); err != nil {
		return err
	}
	if err := shim.RequestCancel(dir); err != nil {
		return fmt.Errorf("supervisor: %w", err)
	}
	s.opt.Logf("supervisor: requested cancel of %s", filepath.Base(dir))
	return nil
}

// obs fills in the attempt's names.
func (s *Supervisor) obs(ref engine.AttemptRef, o engine.Observation) engine.Observation {
	o.Run, o.Ref = ref.Run, ref
	return o
}

// sleep waits one poll interval, or returns ctx's error.
func (s *Supervisor) sleep(ctx context.Context) error {
	t := time.NewTimer(s.opt.Poll)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
