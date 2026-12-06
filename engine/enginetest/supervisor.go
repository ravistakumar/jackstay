package enginetest

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/ravistakumar/jackstay/engine"
)

// Script says how a pretend command behaves. The zero Script exits 0 at
// once.
type Script struct {
	// Codes are the exit codes of the command's successive real starts; the
	// last repeats. Empty means 0.
	Codes []int
	// Signal, if set, makes the command die of it: code 128+15 and Signal.
	Signal string
	// Delay is how long the command runs before it ends.
	Delay time.Duration
	// Progress is how many output lines it reports (10 bytes each) before it
	// ends.
	Progress int
	// Lose makes the attempt be reported lost instead of exiting.
	Lose bool
	// Hang makes it run until it is cancelled.
	Hang bool
	// Tools are tool calls the command's agent spools, reported as ObsTool
	// observations after started, in order: each gets Kind ObsTool and, if
	// it has none, OutSeq numbered on from the attempt's earlier calls. An
	// observation with no Tool stands for a bad spool file.
	Tools []engine.Observation
	// Before, if set, runs once per real start that reaches this command,
	// with the attempt's spec, before the attempt is reported started: a
	// test uses it to make the command's effects, such as writing a file in
	// the worktree.
	Before func(spec engine.AttemptSpec)

	// For an agent attempt, scripted under its stage's ID:
	//
	// BindSession makes the agent report the session the spec asks for
	// right after started, or Session if set.
	BindSession bool
	Session     string
	// Warnings are reported with started.
	Warnings []string
	// TurnEnded, ResetAt and Usage are reported with the exit.
	TurnEnded string
	ResetAt   *time.Time
	Usage     engine.Usage
	// CannotStart, if set, makes the start be reported lost at once with
	// this reason and CannotStart: an agent that can never start.
	CannotStart string

	// PerStart, if set, are the scripts of the command's successive real
	// starts instead of this one (the last repeats): an agent stage that
	// crashes once and then completes in its resumed session, say.
	PerStart []Script
}

// FakeSupervisor is an engine.Supervisor whose attempts are goroutines
// acting out Scripts, keyed by command string (an agent attempt's by its
// stage's ID). Its attempts belong to the
// FakeSupervisor, not to any engine: an engine that is dropped leaves them
// running, and a new engine's Reattach (or a repeated StartAttempt) picks
// them up and is told everything they reported, from the start.
//
// It follows the seam's contract: StartAttempt is idempotent per ref and
// counts real starts (Starts); StartAttempt and Reattach return when the
// attempt has ended or ctx is done; Reattach of an unknown attempt reports
// it lost; cancelling an attempt that never started reports it lost, never
// exited, and a later StartAttempt for it does not start it.
type FakeSupervisor struct {
	mu       sync.Mutex
	scripts  map[string]Script
	uses     map[string]int
	attempts map[string]*fakeAttempt
	starts   map[string]int
	twice    bool
	pid      int

	faults    int   // the next faults start/watch calls return fault at once
	fault     error //
	calls     map[string][]time.Time
	following map[string]int
	maxFollow map[string]int
	cancels   map[string]int

	answers      map[string]map[uint64]string // per attempt, the answers written
	answerCalls  map[string]map[uint64]int    // per attempt, AnswerTool calls per out_seq
	answerFaults int                          // the next AnswerTool calls that fail
	specs        map[string]engine.AttemptSpec
	reattached   map[string][]engine.AttemptSpec

	stop chan struct{}
	wg   sync.WaitGroup
	once sync.Once
}

// NewFakeSupervisor returns a FakeSupervisor with no scripts.
func NewFakeSupervisor() *FakeSupervisor {
	return &FakeSupervisor{
		scripts:     map[string]Script{},
		uses:        map[string]int{},
		attempts:    map[string]*fakeAttempt{},
		starts:      map[string]int{},
		calls:       map[string][]time.Time{},
		following:   map[string]int{},
		maxFollow:   map[string]int{},
		cancels:     map[string]int{},
		answers:     map[string]map[uint64]string{},
		answerCalls: map[string]map[uint64]int{},
		specs:       map[string]engine.AttemptSpec{},
		reattached:  map[string][]engine.AttemptSpec{},
		stop:        make(chan struct{}),
	}
}

// Script sets how command behaves.
func (f *FakeSupervisor) Script(command string, s Script) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scripts[command] = s
}

// DeliverTwice makes every observation be delivered twice, as a supervisor
// that repeats itself after a reattach would.
func (f *FakeSupervisor) DeliverTwice(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.twice = on
}

// FollowFaults makes the next n StartAttempt or Reattach calls return err
// at once (err may be nil: a call that returns before the attempt ends),
// doing nothing else: a supervisor that cannot reach its shim.
func (f *FakeSupervisor) FollowFaults(n int, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.faults, f.fault = n, err
}

// FollowCalls returns when each StartAttempt or Reattach call for ref was
// made, faulted ones included.
func (f *FakeSupervisor) FollowCalls(ref engine.AttemptRef) []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls[refKey(ref)])
}

// MaxConcurrentFollows returns, per attempt ("run/stage.visit.aN"), the
// most StartAttempt and Reattach calls that were in progress at once.
func (f *FakeSupervisor) MaxConcurrentFollows() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.maxFollow)
}

// CancelCalls returns the CancelAttempt calls per attempt.
func (f *FakeSupervisor) CancelCalls() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.cancels)
}

// enterFollow counts a start/watch call for key starting. It returns the
// fault to return at once, and false if there is none; leave counts the
// call ending. f.mu is held.
func (f *FakeSupervisor) enterFollow(key string) (fault error, faulted bool, leave func()) {
	f.calls[key] = append(f.calls[key], time.Now())
	if f.faults > 0 {
		f.faults--
		return f.fault, true, nil
	}
	f.following[key]++
	f.maxFollow[key] = max(f.maxFollow[key], f.following[key])
	return nil, false, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.following[key]--
	}
}

// AnswerFaults makes the next n AnswerTool calls fail, writing nothing.
func (f *FakeSupervisor) AnswerFaults(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answerFaults = n
}

// Spec returns the spec the attempt was really started with.
func (f *FakeSupervisor) Spec(ref engine.AttemptRef) (engine.AttemptSpec, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.specs[refKey(ref)]
	return s, ok
}

// ReattachSpecs returns the specs Reattach was given for the attempt.
func (f *FakeSupervisor) ReattachSpecs(ref engine.AttemptRef) []engine.AttemptSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reattached[refKey(ref)])
}

// Starts returns how many times the attempt was really started.
func (f *FakeSupervisor) Starts(ref engine.AttemptRef) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts[refKey(ref)]
}

// AllStarts returns the real starts per attempt, keyed "run/stage.visit.aN".
func (f *FakeSupervisor) AllStarts() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]int, len(f.starts))
	for k, v := range f.starts {
		out[k] = v
	}
	return out
}

// Close stops every pretend attempt (without reporting anything) and waits
// for their goroutines.
func (f *FakeSupervisor) Close() {
	f.once.Do(func() { close(f.stop) })
	f.wg.Wait()
}

func refKey(ref engine.AttemptRef) string {
	return ref.Run + "/" + engine.AttemptID(ref.Stage, ref.Visit, ref.N)
}

// fakeAttempt is one pretend attempt: its log of observations and the
// sinks following it.
type fakeAttempt struct {
	ref    engine.AttemptRef
	twice  bool
	cancel chan struct{}
	ended  chan struct{}

	mu        sync.Mutex
	log       []engine.Observation
	sinks     []engine.Sink
	cancelled bool
	isEnded   bool
}

func newFakeAttempt(ref engine.AttemptRef, twice bool) *fakeAttempt {
	return &fakeAttempt{ref: ref, twice: twice, cancel: make(chan struct{}), ended: make(chan struct{})}
}

// emit records o and delivers it to every sink. Delivery happens with the
// attempt locked so every sink sees the log in order; a sink may block (a
// full inbox), which only holds up this attempt.
func (a *fakeAttempt) emit(o engine.Observation) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.isEnded {
		return
	}
	o.Run, o.Ref = a.ref.Run, a.ref
	a.log = append(a.log, o)
	if o.Kind == engine.ObsExited || o.Kind == engine.ObsLost {
		a.isEnded = true
		defer close(a.ended)
	}
	for _, s := range a.sinks {
		a.deliver(s, o)
	}
}

func (a *fakeAttempt) deliver(s engine.Sink, o engine.Observation) {
	s.Observe(o)
	if a.twice {
		s.Observe(o)
	}
}

// follow replays the log to sink, then keeps it informed until the attempt
// ends or ctx is done.
func (a *fakeAttempt) follow(ctx context.Context, sink engine.Sink) {
	a.mu.Lock()
	for _, o := range a.log {
		a.deliver(sink, o)
	}
	a.sinks = append(a.sinks, sink)
	a.mu.Unlock()
	select {
	case <-a.ended:
	case <-ctx.Done():
	}
	a.mu.Lock()
	a.sinks = slices.DeleteFunc(a.sinks, func(s engine.Sink) bool { return s == sink })
	a.mu.Unlock()
}

// behaviour is what one real start of an attempt will do.
type behaviour struct {
	code     int
	signal   string
	delay    time.Duration
	progress int
	lose     bool
	hang     bool
	spec     engine.AttemptSpec
	before   []func(engine.AttemptSpec)
	tools    []engine.Observation
	session  string
	turn     string
	resetAt  *time.Time
	usage    engine.Usage
	noStart  string
	warnings []string
}

// plan works out a start's behaviour from its commands' scripts, as a shell
// running them in order would: the delays and output add up, and the first
// that does not exit 0 ends it. f.mu is held.
func (f *FakeSupervisor) plan(ref engine.AttemptRef, spec engine.AttemptSpec) behaviour {
	b := behaviour{spec: spec}
	cmds := spec.Commands
	if spec.Kind == engine.AttemptKindAgent {
		cmds = []string{ref.Stage}
	}
	for _, cmd := range cmds {
		s := f.scripts[cmd]
		n := f.uses[cmd]
		f.uses[cmd]++
		if len(s.PerStart) > 0 {
			s = s.PerStart[min(n, len(s.PerStart)-1)]
		}
		switch {
		case s.Session != "":
			b.session = s.Session
		case s.BindSession:
			b.session = spec.Session
		}
		b.turn, b.usage, b.resetAt = s.TurnEnded, s.Usage, s.ResetAt
		b.warnings = s.Warnings
		if s.CannotStart != "" {
			b.noStart = s.CannotStart
			return b
		}
		if s.Before != nil {
			b.before = append(b.before, s.Before)
		}
		b.delay += s.Delay
		b.progress += s.Progress
		for _, o := range s.Tools {
			o.Kind = engine.ObsTool
			if o.OutSeq == 0 {
				o.OutSeq = uint64(len(b.tools)) + 1
			}
			b.tools = append(b.tools, o)
		}
		code := 0
		if len(s.Codes) > 0 {
			code = s.Codes[min(n, len(s.Codes)-1)]
		}
		switch {
		case s.Lose:
			b.lose = true
		case s.Hang:
			b.hang = true
		case s.Signal != "":
			b.code, b.signal = 128+15, s.Signal
		case code != 0:
			b.code = code
		default:
			continue
		}
		return b
	}
	return b
}

// StartAttempt implements engine.Supervisor.
func (f *FakeSupervisor) StartAttempt(ctx context.Context, ref engine.AttemptRef, spec engine.AttemptSpec, sink engine.Sink) error {
	f.mu.Lock()
	key := refKey(ref)
	fault, faulted, leave := f.enterFollow(key)
	if faulted {
		f.mu.Unlock()
		return fault
	}
	defer leave()
	a, ok := f.attempts[key]
	if !ok {
		a = newFakeAttempt(ref, f.twice)
		f.attempts[key] = a
		f.starts[key]++
		f.pid++
		f.specs[key] = spec
		b, pid := f.plan(ref, spec), f.pid
		f.wg.Add(1)
		go f.act(a, b, pid)
	}
	f.mu.Unlock()
	a.follow(ctx, sink)
	return nil
}

// act plays one attempt out.
func (f *FakeSupervisor) act(a *fakeAttempt, b behaviour, pid int) {
	defer f.wg.Done()
	select {
	case <-a.cancel:
		// Cancelled before it could start.
		a.emit(engine.Observation{Kind: engine.ObsLost, Reason: "cancelled before it started"})
		return
	default:
	}
	if b.noStart != "" {
		a.emit(engine.Observation{Kind: engine.ObsLost, Reason: b.noStart, CannotStart: true})
		return
	}
	for _, fn := range b.before {
		fn(b.spec)
	}
	a.emit(engine.Observation{Kind: engine.ObsStarted, ShimPID: pid, Warnings: b.warnings})
	if b.session != "" {
		a.emit(engine.Observation{Kind: engine.ObsSessionBound, Session: b.session, Model: "fake-model", Version: "fake"})
	}
	for _, o := range b.tools {
		a.emit(o)
	}
	var off int64
	for range b.progress {
		off += 10
		a.emit(engine.Observation{Kind: engine.ObsProgress, Offset: off})
	}
	var done <-chan time.Time
	if !b.hang {
		t := time.NewTimer(b.delay)
		defer t.Stop()
		done = t.C
	}
	select {
	case <-done:
	case <-a.cancel:
		a.emit(engine.Observation{Kind: engine.ObsExited, Code: 128 + 15, Signal: "SIGTERM", Offset: off})
		return
	case <-f.stop:
		return
	}
	if b.lose {
		a.emit(engine.Observation{Kind: engine.ObsLost, Reason: "the process vanished"})
		return
	}
	a.emit(engine.Observation{Kind: engine.ObsExited, Code: b.code, Signal: b.signal, Offset: off, TurnEnded: b.turn,
		ResetAt: b.resetAt, Usage: b.usage})
}

// Reattach implements engine.Supervisor.
func (f *FakeSupervisor) Reattach(ctx context.Context, ref engine.AttemptRef, spec engine.AttemptSpec, from engine.Cursor, sink engine.Sink) error {
	f.mu.Lock()
	f.reattached[refKey(ref)] = append(f.reattached[refKey(ref)], spec)
	fault, faulted, leave := f.enterFollow(refKey(ref))
	if faulted {
		f.mu.Unlock()
		return fault
	}
	defer leave()
	a, ok := f.attempts[refKey(ref)]
	f.mu.Unlock()
	if !ok {
		sink.Observe(engine.Observation{Run: ref.Run, Ref: ref, Kind: engine.ObsLost, Reason: "no such attempt"})
		return nil
	}
	a.follow(ctx, sink)
	return nil
}

// CancelAttempt implements engine.Supervisor.
func (f *FakeSupervisor) CancelAttempt(ctx context.Context, ref engine.AttemptRef) error {
	f.mu.Lock()
	key := refKey(ref)
	f.cancels[key]++
	a, ok := f.attempts[key]
	if !ok {
		// Never started: it never will, and it ends lost.
		a = newFakeAttempt(ref, f.twice)
		f.attempts[key] = a
		f.mu.Unlock()
		a.emit(engine.Observation{Kind: engine.ObsLost, Reason: "cancelled before it started"})
		return nil
	}
	f.mu.Unlock()
	a.mu.Lock()
	if !a.cancelled {
		a.cancelled = true
		close(a.cancel)
	}
	a.mu.Unlock()
	return nil
}

// AnswerTool implements engine.Supervisor: it keeps the answer, like the
// in/ file the real one writes. The same answer again is success; a
// different one for the same call is an error and changes nothing.
func (f *FakeSupervisor) AnswerTool(ctx context.Context, ref engine.AttemptRef, outSeq uint64, answer json.RawMessage) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := refKey(ref)
	if f.answerCalls[key] == nil {
		f.answerCalls[key] = map[uint64]int{}
		f.answers[key] = map[uint64]string{}
	}
	f.answerCalls[key][outSeq]++
	if f.answerFaults > 0 {
		f.answerFaults--
		return fmt.Errorf("enginetest: tool call %d of %s: a scripted fault", outSeq, key)
	}
	if old, ok := f.answers[key][outSeq]; ok {
		if old != string(answer) {
			return fmt.Errorf("enginetest: tool call %d of %s already has a different answer", outSeq, key)
		}
		return nil
	}
	f.answers[key][outSeq] = string(answer)
	return nil
}

// Answers returns the answers written for ref's tool calls, by out_seq.
func (f *FakeSupervisor) Answers(ref engine.AttemptRef) map[uint64]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.answers[refKey(ref)])
}

// AnswerCalls returns how many times AnswerTool was called for ref's tool
// call outSeq.
func (f *FakeSupervisor) AnswerCalls(ref engine.AttemptRef, outSeq uint64) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.answerCalls[refKey(ref)][outSeq]
}

// String describes the supervisor's attempts, for test failures.
func (f *FakeSupervisor) String() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fmt.Sprintf("FakeSupervisor{starts: %v}", f.starts)
}

var _ engine.Supervisor = (*FakeSupervisor)(nil)
