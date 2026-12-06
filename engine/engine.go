package engine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/journal"
)

// ErrClosed is returned by an Engine that has been closed.
var ErrClosed = errors.New("engine: closed")

// DefaultInboxSize is the capacity of a run's inbox when Options leaves it
// zero.
const DefaultInboxSize = 64

// Options configure an Engine.
type Options struct {
	// Store holds the journals. Required.
	Store Store
	// Supervisor runs attempts. Required.
	Supervisor Supervisor
	// Effects performs effects. Required.
	Effects Effects
	// Now is the clock; it defaults to time.Now. Timers are made with
	// time.NewTimer, so under testing/synctest both follow the fake clock.
	Now func() time.Time
	// Logf logs what the engine cannot report otherwise (a poisoned run, a
	// failed seal). It defaults to log.Printf.
	Logf func(format string, args ...any)
	// InboxSize is the capacity of each run's inbox; 0 means
	// DefaultInboxSize.
	InboxSize int
	// Blobs stores the preamble of each agent attempt, and the prompt of
	// each resumed one, before its attempt.requested is appended. Nil
	// stores nothing (tests whose supervisor reads no blobs).
	Blobs BlobPutter
	// Retry is the agent retry policy Decide runs with (DecideWith); its
	// zero fields take the defaults. Tests shorten the waits.
	Retry RetryPolicy
}

// BlobPutter stores blobs: *blob.Store is one.
type BlobPutter interface {
	PutBytes(b []byte, mediaType string) (blob.Ref, error)
}

// Engine runs the open runs of a store: one actor goroutine per run that
// appends records, folds them into the run's state, decides what comes
// next, dispatches side effects to the Supervisor and Effects, and handles
// people's commands exactly once.
type Engine struct {
	opt    Options
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup // actor loops and their dispatch goroutines

	mu     sync.Mutex
	actors map[string]*actor
	closed bool

	// createSem serialises run.create, and a command for a run with no
	// actor waits on it, so it never sees a run that is created and not
	// yet started. A channel, not a mutex, so a wait is durable under
	// testing/synctest.
	createSem chan struct{}

	// ledgerSem guards ledgerAnswers and serialises the ledger outcomes of
	// commands, so a command is answered in the ledger at most once.
	ledgerSem     chan struct{}
	ledgerAnswers map[string]journal.Record // "cmd:<id>" -> its ledger outcome

	stopOnce sync.Once
	stopping chan struct{}
}

// Open starts an engine over opt.Store and recovers every open run. It reads
// the ledger for the commands answered there. For each open run it folds
// the run's journal; appends run.recovered if the run's last record is from
// an earlier epoch than the store's; and starts the run's actor, which
// decides whatever is due and dispatches the outbox: pending effects are
// performed again (Effects.Do reconciles first), requested attempts are
// started (idempotently) and started ones are reattached. A run whose journal
// cannot be folded, or whose run.recovered cannot be appended, is poisoned:
// it is kept, answers State, and refuses commands (with an error, not a
// journaled rejection). Open fails only if the options are incomplete or
// the ledger cannot be read.
func Open(ctx context.Context, opt Options) (*Engine, error) {
	if opt.Store == nil || opt.Supervisor == nil || opt.Effects == nil {
		return nil, errors.New("engine: Open needs a Store, a Supervisor and Effects")
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Logf == nil {
		opt.Logf = log.Printf
	}
	if opt.InboxSize <= 0 {
		opt.InboxSize = DefaultInboxSize
	}
	e := &Engine{
		opt: opt, actors: map[string]*actor{}, stopping: make(chan struct{}),
		createSem: make(chan struct{}, 1), ledgerSem: make(chan struct{}, 1),
		ledgerAnswers: map[string]journal.Record{},
	}
	if err := opt.Store.ReadLedger(func(r journal.Record) error {
		if isLedgerAnswer(r) {
			e.ledgerAnswers[r.Cause] = r
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("engine: reading the ledger: %w", err)
	}
	e.ctx, e.cancel = context.WithCancel(ctx)
	if err := e.recover(); err != nil {
		e.Close()
		return nil, err
	}
	return e, nil
}

func (e *Engine) now() time.Time { return e.opt.Now() }

func (e *Engine) logf(format string, args ...any) { e.opt.Logf(format, args...) }

// actorOf returns the actor of an open run, or nil.
func (e *Engine) actorOf(run string) *actor {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.actors[run]
}

// start registers a and starts its loop.
func (e *Engine) start(a *actor) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return ErrClosed
	}
	e.actors[a.run] = a
	e.wg.Add(1)
	go a.loop()
	return nil
}

// forget drops a finished actor.
func (e *Engine) forget(a *actor) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.actors[a.run] == a {
		delete(e.actors, a.run)
	}
}

func (e *Engine) isClosed() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.closed
}

// State returns a snapshot of the run's state, and false if there is no such
// run. An open run's state comes from its actor (a poisoned run's is its last
// good state); a sealed run's is folded from its journal.
func (e *Engine) State(run string) (RunState, bool) {
	if a := e.actorOf(run); a != nil {
		s, _ := a.snapshot()
		return s, true
	}
	var s RunState
	err := e.opt.Store.Read(run, func(r journal.Record) error {
		n, err := Evolve(s, r)
		s = n
		return err
	})
	if err != nil || s.Status == StatusNone {
		return RunState{}, false
	}
	return s, true
}

// Poisoned returns why an open run is poisoned, or nil.
func (e *Engine) Poisoned(run string) error {
	if a := e.actorOf(run); a != nil {
		_, err := a.snapshot()
		return err
	}
	return nil
}

// Idle reports whether no open run has a live attempt, an effect in flight
// or a pending timer: nothing will happen until a command arrives. The
// daemon's idle exit uses it.
func (e *Engine) Idle() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, a := range e.actors {
		if a.busy() {
			return false
		}
	}
	return true
}

// Stopping is closed once a daemon.stop command has been accepted.
func (e *Engine) Stopping() <-chan struct{} { return e.stopping }

// Close stops every actor and waits for them and for every goroutine they
// dispatched; calls into the Supervisor and Effects see their context
// cancelled. It does not close the store. Closing twice does nothing.
func (e *Engine) Close() error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	list := make([]*actor, 0, len(e.actors))
	for _, a := range e.actors {
		list = append(list, a)
	}
	e.mu.Unlock()
	for _, a := range list {
		close(a.stop)
	}
	e.cancel()
	e.wg.Wait()
	return nil
}
