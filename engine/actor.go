package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ravistakumar/jackstay/internal/failpoint"
	"github.com/ravistakumar/jackstay/internal/journal"
)

// MaxSettleRounds caps how many times in a row the actor appends what Decide
// returns before Decide must have nothing more to say; hitting it poisons the
// run (a Decide that never settles is a bug).
const MaxSettleRounds = 100

// Follow backoff: after a StartAttempt or Reattach call returns while the
// journal still has the attempt live (an error, or a supervisor that
// stopped following early), the attempt is followed again after
// followBackoffMin, doubling up to followBackoffMax.
const (
	followBackoffMin = time.Second
	followBackoffMax = 30 * time.Second
)

// journaled holds the failpoints hit once a record of their type is
// durable and folded, before anything is decided from it: the crash
// suite kills the daemon there to reach the agent rows of the recovery
// matrix (an agent turn under way, a tool call not yet answered, an
// attempt parked on its question).
var journaled = map[string]failpoint.Point{
	EventAttemptStarted:       failpoint.Declare("attempt.started.journaled"),
	EventAttemptToolRequested: failpoint.Declare("attempt.tool_requested.journaled"),
	EventAttemptParked:        failpoint.Declare("attempt.parked.journaled"),
}

// inputKind says what an actor input carries.
type inputKind int

const (
	inObservation  inputKind = iota // from the Sink
	inEffect                        // an Effects.Do outcome
	inCommand                       // a person's command
	inFollowDone                    // a StartAttempt or Reattach returned
	inAnswerFailed                  // an AnswerTool call failed and its backoff is over
)

// input is one item of a run's inbox.
type input struct {
	kind   inputKind
	obs    Observation
	effect effectOutcome
	cmd    *cmdRequest
	key    string        // inFollowDone, inAnswerFailed: the in-flight key to clear
	id     string        // inFollowDone: the attempt ID
	err    error         // inFollowDone: what the call returned
	delay  time.Duration // inAnswerFailed: the backoff waited
}

// followRetry is when an attempt may be followed again, and the backoff
// that led there.
type followRetry struct {
	at    time.Time
	delay time.Duration
}

// effectOutcome is what Effects.Do returned for one try of an effect.
type effectOutcome struct {
	id    string
	try   int
	draft journal.Draft
}

// actor owns one open run: the only goroutine that appends to its journal
// and changes its state. Everything reaches it through the inbox.
type actor struct {
	e     *Engine
	run   string
	inbox chan input
	stop  chan struct{} // closed by Engine.Close
	done  chan struct{} // closed when the loop has exited

	ctx    context.Context // cancelled when the loop exits or the engine closes
	cancel context.CancelFunc

	// Owned by the loop goroutine (and by the code that builds the actor,
	// before the loop starts).
	s        RunState
	poison   error
	inflight map[string]bool           // intents dispatched and not yet settled
	retry    map[string]followRetry    // attempt ID -> follow backoff
	answerBk map[string]time.Duration  // answer in-flight key -> its last backoff
	outcomes map[string]journal.Record // "cmd:<id>" -> the record carrying it
	timer    *time.Timer
	timerOn  bool
	finished bool

	mu       sync.Mutex // guards the published snapshot below
	snap     RunState
	snapErr  error
	snapBusy bool
}

func newActor(e *Engine, run string) *actor {
	a := &actor{
		e:        e,
		run:      run,
		inbox:    make(chan input, e.opt.InboxSize),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
		inflight: map[string]bool{},
		retry:    map[string]followRetry{},
		answerBk: map[string]time.Duration{},
		outcomes: map[string]journal.Record{},
	}
	a.ctx, a.cancel = context.WithCancel(e.ctx)
	return a
}

// loop is the actor's goroutine.
func (a *actor) loop() {
	defer a.e.wg.Done()
	defer a.e.forget(a)
	defer close(a.done)
	defer a.cancel()
	defer func() {
		if a.timer != nil {
			a.timer.Stop()
		}
	}()
	a.after()
	for !a.finished {
		var fire <-chan time.Time
		if a.timerOn {
			fire = a.timer.C
		}
		select {
		case <-a.stop:
			return
		case in := <-a.inbox:
			a.handle(in)
		case <-fire:
			a.timerOn = false
		}
		a.after()
	}
}

// handle turns one input into at most one record (a command always yields
// exactly one outcome, in the run's journal or the ledger).
func (a *actor) handle(in input) {
	switch in.kind {
	case inCommand:
		reply, err := a.command(in.cmd)
		in.cmd.reply <- cmdResult{reply, err}
	case inFollowDone:
		delete(a.inflight, in.key)
		a.followEnded(in.id, in.err)
	case inAnswerFailed:
		// Dispatch writes the answer again if it is still wanted.
		delete(a.inflight, in.key)
		a.answerBk[in.key] = in.delay
	case inObservation:
		if a.poison != nil {
			return
		}
		if d, ok := a.observation(in.obs); ok {
			if a.appendChecked(d) {
				// The supervisor is getting through: start any later backoff
				// from the bottom again.
				delete(a.retry, AttemptID(d.Stage, d.Visit, d.Attempt))
			}
		}
	case inEffect:
		delete(a.inflight, effectKey(in.effect.id, in.effect.try))
		if a.poison != nil {
			return
		}
		if d, ok := a.effectRecord(in.effect); ok {
			a.appendChecked(d)
		}
	}
}

// after runs after every input: decide to a fixpoint, dispatch the outbox,
// set the timer, publish the state, and seal a run that has ended.
func (a *actor) after() {
	if a.poison == nil {
		a.settle()
	}
	if a.poison == nil {
		a.dispatch()
	}
	a.resetTimer()
	a.publish()
	if a.poison == nil && a.s.Status.Terminal() {
		if err := a.e.opt.Store.Seal(a.run); err != nil {
			if errors.Is(err, journal.ErrFailed) {
				// A journal can no longer be written: poison the run, and
				// keep its actor, so that Poisoned tells the daemon to fail
				// closed. The next Open seals it.
				a.setPoison(fmt.Errorf("engine: run %s: sealing: %w", a.run, err))
				a.publish()
				return
			}
			// The run stays open in the store; the next Open seals it.
			a.e.logf("engine: run %s: sealing: %v", a.run, err)
		}
		a.finished = true
	}
}

// settle appends what Decide returns until it returns nothing.
func (a *actor) settle() {
	for range MaxSettleRounds {
		ds := DecideWith(a.s, a.e.now(), a.e.opt.Retry)
		if len(ds) == 0 {
			return
		}
		if err := a.dryRun(ds); err != nil {
			a.setPoison(fmt.Errorf("engine: run %s: Decide returned an illegal record: %w", a.run, err))
			return
		}
		if err := a.storePreambles(ds); err != nil {
			a.setPoison(err)
			return
		}
		if _, err := a.append(ds); err != nil {
			return
		}
	}
	a.setPoison(fmt.Errorf("engine: run %s: Decide did not settle in %d rounds", a.run, MaxSettleRounds))
}

// storePreambles stores the preamble of each agent attempt that ds
// request, and the prompt of each resumed one, so that their blobs exist
// before the record that names them. A resume within a visit takes
// resumeText's prompt; the first attempt of a later visit that continues
// the previous visit's session takes the visit prompt its feedback effect
// stored.
func (a *actor) storePreambles(ds []journal.Draft) error {
	if a.e.opt.Blobs == nil {
		return nil
	}
	for _, d := range ds {
		req, ok := d.Data.(AttemptRequested)
		if d.Type != EventAttemptRequested || !ok || req.Spec.Kind != AttemptKindAgent {
			continue
		}
		id := AttemptID(d.Stage, d.Visit, d.Attempt)
		texts := map[string]string{"the preamble": Preamble(a.run, d.Stage, d.Visit, a.s.Created.Intent)}
		want := map[string]string{"the preamble": req.Spec.Preamble}
		if req.Spec.ResumePrompt != "" {
			prev, ok := a.s.Attempts[req.ResumeOf]
			fb, fbOK := a.s.Effects[FeedbackEffectID(d.Stage, d.Visit)]
			switch {
			case ok && prev.Visit == d.Visit && prev.Retry != nil:
				texts["the resume prompt"] = resumeText(a.s, prev)
				want["the resume prompt"] = req.Spec.ResumePrompt
			case ok && prev.Visit < d.Visit && fbOK && fb.Status == EffectStatusSucceeded && fb.Result.Prompt == req.Spec.ResumePrompt:
				// Stored by the feedback effect.
			default:
				return fmt.Errorf("engine: run %s: %s names unknown resume prompt digest %s", a.run, id, req.Spec.ResumePrompt)
			}
		}
		for _, what := range []string{"the preamble", "the resume prompt"} {
			text, ok := texts[what]
			if !ok {
				continue
			}
			ref, err := a.e.opt.Blobs.PutBytes([]byte(text), "text/plain")
			if err != nil {
				return fmt.Errorf("engine: run %s: storing %s of %s: %w", a.run, what, id, err)
			}
			if ref.SHA256 != want[what] {
				return fmt.Errorf("engine: run %s: %s of %s stored as %s, but Decide named %s",
					a.run, what, id, ref.SHA256, want[what])
			}
		}
	}
	return nil
}

// appendChecked appends one draft built from an observation or an effect
// outcome, after a dry run; one Evolve would refuse is dropped with a log
// line rather than poisoning the run.
func (a *actor) appendChecked(d journal.Draft) bool {
	if err := a.dryRun([]journal.Draft{d}); err != nil {
		a.e.logf("engine: run %s: dropping %s: %v", a.run, d.Type, err)
		return false
	}
	_, err := a.append([]journal.Draft{d})
	return err == nil
}

// followEnded handles a StartAttempt or Reattach call that returned. If the
// journal still has the attempt live, the supervisor stopped following it
// without reporting its end (an error, or an early return): it is followed
// again after a backoff. Only an explicit lost observation ends an attempt
// as lost.
func (a *actor) followEnded(id string, err error) {
	at, ok := a.s.Attempts[id]
	if !ok || !at.Status.Live() {
		delete(a.retry, id)
		return
	}
	// The attempt is followed again: write its answers again too, in case
	// in/ lost one (it is a projection of the journal).
	for k := range a.inflight {
		if strings.HasPrefix(k, "answer:"+id+"/") {
			delete(a.inflight, k)
		}
	}
	r := a.retry[id]
	r.delay = min(max(r.delay*2, followBackoffMin), followBackoffMax)
	r.at = a.e.now().Add(r.delay)
	a.retry[id] = r
	if err != nil {
		a.e.logf("engine: run %s: following attempt %s: %v; again in %s", a.run, id, err, r.delay)
	} else {
		a.e.logf("engine: run %s: the supervisor stopped following live attempt %s; again in %s", a.run, id, r.delay)
	}
}

// dryRun folds drafts into a copy of the state, as the records they would
// become, and reports the first Evolve refuses.
func (a *actor) dryRun(ds []journal.Draft) error {
	s := a.s
	n := 0
	for _, d := range ds {
		head := journal.Head{Seq: s.Last.Seq, Hash: s.Last.Hash, TS: s.Last.TS, Epoch: s.Epoch}
		r, err := journal.Build(head, a.run, a.e.opt.Store.Epoch(), d, func() string {
			n++
			return "evt_dryrun" + strconv.Itoa(n)
		})
		if err != nil {
			return err
		}
		if s, err = Evolve(s, r); err != nil {
			return err
		}
	}
	return nil
}

// append appends drafts and folds the records. Any failure poisons the run:
// the journal and the state can no longer be assumed to agree.
func (a *actor) append(ds []journal.Draft) ([]journal.Record, error) {
	recs, err := a.e.opt.Store.Append(a.run, a.s.Last.Seq, ds)
	if err != nil {
		err = fmt.Errorf("engine: run %s: appending %s: %w", a.run, ds[0].Type, err)
		a.setPoison(err)
		return nil, err
	}
	anchor := false
	for _, r := range recs {
		if err := a.fold(r); err != nil {
			a.setPoison(err)
			return recs, err
		}
		anchor = anchor || r.Type == EventGateDecided
	}
	if anchor {
		if err := a.e.opt.Store.Anchor(a.run); err != nil {
			err = fmt.Errorf("engine: run %s: anchoring after a gate decision: %w", a.run, err)
			if errors.Is(err, journal.ErrFailed) {
				// The ledger can no longer be written: stop the run here,
				// so that the daemon fails closed (see Poisoned).
				a.setPoison(err)
				return recs, err
			}
			a.e.logf("%v", err)
		}
	}
	for _, r := range recs {
		if fp, ok := journaled[r.Type]; ok {
			fp.Hit()
		}
	}
	return recs, nil
}

// fold applies one record to the state.
func (a *actor) fold(r journal.Record) error {
	s, err := Evolve(a.s, r)
	if err != nil {
		return fmt.Errorf("engine: run %s: %w", a.run, err)
	}
	a.s = s
	if strings.HasPrefix(r.Cause, "cmd:") {
		a.outcomes[r.Cause] = r
	}
	return nil
}

func (a *actor) setPoison(err error) {
	if a.poison == nil {
		a.poison = err
		a.e.logf("engine: run %s is poisoned and accepts no more work: %v", a.run, err)
	}
}

// observation turns a supervisor's observation into a record, or drops it
// as one the journal already has.
func (a *actor) observation(o Observation) (journal.Draft, bool) {
	if (o.Run != "" && o.Run != a.run) || (o.Ref.Run != "" && o.Ref.Run != a.run) {
		return journal.Draft{}, false
	}
	at, ok := a.s.Attempts[AttemptID(o.Ref.Stage, o.Ref.Visit, o.Ref.N)]
	if !ok || !at.Status.Live() {
		return journal.Draft{}, false
	}
	started := !at.StartedAt.IsZero()
	var typ string
	var data any
	switch o.Kind {
	case ObsStarted:
		if started {
			return journal.Draft{}, false
		}
		typ, data = EventAttemptStarted, AttemptStarted{ShimPID: o.ShimPID, Warnings: slices.Clone(o.Warnings)}
	case ObsProgress:
		if !started || o.Offset <= at.Cursor.Offset {
			return journal.Draft{}, false
		}
		typ, data = EventAttemptProgress, AttemptProgress{Offset: o.Offset, Usage: o.Usage}
	case ObsExited:
		// An exit may report no output past the last progress, so only an
		// offset below the cursor marks it stale.
		if !started || o.Offset < at.Cursor.Offset {
			return journal.Draft{}, false
		}
		typ, data = EventAttemptExited, AttemptExited{Code: o.Code, Signal: o.Signal, Offset: o.Offset, Stdout: o.Stdout,
			Stderr: o.Stderr, Scrubbed: o.Scrubbed, TurnEnded: o.TurnEnded, ResetAt: o.ResetAt, Usage: o.Usage}
	case ObsHeld:
		if !started || at.Held != nil || o.ChildLock == "" {
			return journal.Draft{}, false
		}
		typ, data = EventAttemptHeld, AttemptHeld{Code: o.Code, Signal: o.Signal, ChildLock: o.ChildLock, ShimDied: o.ShimDied}
	case ObsLost:
		typ, data = EventAttemptLost, AttemptLost{Reason: o.Reason, CannotStart: o.CannotStart}
	case ObsSessionBound:
		if !started || at.NativeSession != "" || o.Session == "" {
			return journal.Draft{}, false
		}
		d := AttemptSessionBound{NativeSession: o.Session, Model: o.Model, Version: o.Version}
		if at.Spec.Session != "" && o.Session != at.Spec.Session {
			d.Warning = fmt.Sprintf("the agent bound session %s, not %s as asked", o.Session, at.Spec.Session)
		}
		typ, data = EventAttemptSessionBound, d
	case ObsTool:
		// A repeat (after a reattach) is at or below the cursor; one past
		// the next is refused by the dry run, and the supervisor never
		// reports it (a gap waits).
		if !started || o.OutSeq <= at.Cursor.OutSeq {
			return journal.Draft{}, false
		}
		d := AttemptToolRequested{OutSeq: o.OutSeq, Tool: o.Tool, Args: o.Args, ArgsBlob: o.ArgsBlob,
			ContentBlob: o.ContentBlob, CallID: o.CallID}
		if o.Tool == "" {
			d = AttemptToolRequested{OutSeq: o.OutSeq, Error: o.Reason}
			if d.Error == "" {
				d.Error = "not a valid tool request"
			}
		}
		return journal.Draft{
			Type: EventAttemptToolRequested, TS: a.e.now(), Actor: journal.SystemActor,
			Cause: fmt.Sprintf("out:%s/%d", at.ID, o.OutSeq),
			Stage: at.Stage, Visit: at.Visit, Attempt: at.N, Data: d,
		}, true
	default:
		a.e.logf("engine: run %s: unknown observation kind %q", a.run, o.Kind)
		return journal.Draft{}, false
	}
	return journal.Draft{
		Type: typ, TS: a.e.now(), Actor: journal.SystemActor,
		Stage: at.Stage, Visit: at.Visit, Attempt: at.N, Data: data,
	}, true
}

// effectRecord turns an Effects.Do outcome into a record, or drops it if the
// effect is no longer waiting for that try's outcome.
func (a *actor) effectRecord(o effectOutcome) (journal.Draft, bool) {
	e, ok := a.s.Effects[o.id]
	if !ok || e.Status != EffectStatusRequested || e.Spec.Try != o.try {
		return journal.Draft{}, false
	}
	d := o.draft
	switch d.Type {
	case EventEffectSucceeded, EventEffectFailed, EventEffectAmbiguous:
	case "":
		return journal.Draft{}, false // Do gave up; it is dispatched again
	default:
		a.e.logf("engine: run %s: effect %s: Do returned a %s record", a.run, o.id, d.Type)
		return journal.Draft{}, false
	}
	d.Effect, d.Stage, d.Visit, d.Attempt = o.id, e.Stage, e.Visit, 0
	d.TS = a.e.now()
	if d.Actor.Kind == "" {
		d.Actor = journal.SystemActor
	}
	return d, true
}

// In-flight keys. Starting and watching an attempt share one key, so an
// attempt this actor started is not also reattached once it is running.
func effectKey(id string, try int) string { return "effect:" + id + "#" + strconv.Itoa(try) }

func intentKey(in Intent) string {
	switch in.Kind {
	case IntentEffect:
		return effectKey(in.ID, in.Effect.Try)
	case IntentCancelAttempt:
		return "cancel:" + in.ID
	case IntentAnswerTool:
		return "answer:" + in.ID + "/" + strconv.FormatUint(in.OutSeq, 10)
	default:
		return "follow:" + in.ID
	}
}

// dispatch starts every intent of the outbox that is not already in
// flight, each on its own goroutine.
func (a *actor) dispatch() {
	if a.ctx.Err() != nil {
		return
	}
	out := Outbox(a.s)
	want := make(map[string]bool, len(out))
	for _, in := range out {
		want[intentKey(in)] = true
	}
	for k := range a.inflight {
		if !want[k] {
			delete(a.inflight, k)
		}
	}
	for k := range a.answerBk {
		if !want[k] {
			delete(a.answerBk, k)
		}
	}
	for id := range a.retry {
		if at, ok := a.s.Attempts[id]; !ok || !at.Status.Live() {
			delete(a.retry, id)
		}
	}
	now := a.e.now()
	for _, in := range out {
		k := intentKey(in)
		if a.inflight[k] {
			continue
		}
		if in.Kind == IntentStartAttempt || in.Kind == IntentWatchAttempt {
			if r, ok := a.retry[in.ID]; ok && now.Before(r.at) {
				continue // backing off; the timer brings it back
			}
		}
		a.inflight[k] = true
		var backoff time.Duration
		if in.Kind == IntentAnswerTool {
			// The wait before writing this answer again if the write fails.
			backoff = min(max(a.answerBk[k]*2, followBackoffMin), followBackoffMax)
		}
		a.launch(in, k, backoff)
	}
}

// launch performs one intent on a goroutine of its own.
func (a *actor) launch(in Intent, key string, backoff time.Duration) {
	var snap RunState
	if in.Kind == IntentEffect {
		snap = a.s.Clone()
	}
	sup, sink := a.e.opt.Supervisor, actorSink{a}
	a.e.wg.Add(1)
	go func() {
		defer a.e.wg.Done()
		switch in.Kind {
		case IntentEffect:
			d := a.e.opt.Effects.Do(a.ctx, a.run, snap, in.ID, *in.Effect)
			a.send(input{kind: inEffect, effect: effectOutcome{id: in.ID, try: in.Effect.Try, draft: d}})
		case IntentStartAttempt, IntentWatchAttempt:
			var err error
			if in.Kind == IntentStartAttempt {
				err = sup.StartAttempt(a.ctx, in.Ref, *in.Attempt, sink)
			} else {
				err = sup.Reattach(a.ctx, in.Ref, *in.Attempt, in.Cursor, sink)
			}
			if a.ctx.Err() != nil {
				return // the engine is stopping; the call only stopped watching
			}
			a.send(input{kind: inFollowDone, key: key, id: in.ID, err: err})
		case IntentCancelAttempt:
			if err := sup.CancelAttempt(a.ctx, in.Ref); err != nil && a.ctx.Err() == nil {
				a.e.logf("engine: run %s: cancelling %s: %v", a.run, in.ID, err)
			}
		case IntentAnswerTool:
			// A failed write is tried again after a backoff (1s doubling
			// to 30s), and whenever the attempt is next followed.
			err := sup.AnswerTool(a.ctx, in.Ref, in.OutSeq, in.Answer)
			if err == nil || a.ctx.Err() != nil {
				return
			}
			a.e.logf("engine: run %s: answering tool call %d of %s: %v; again in %s", a.run, in.OutSeq, in.ID, err, backoff)
			t := time.NewTimer(backoff)
			defer t.Stop()
			select {
			case <-t.C:
				a.send(input{kind: inAnswerFailed, key: key, delay: backoff})
			case <-a.ctx.Done():
			}
		}
	}()
}

// send queues an input, blocking while the inbox is full; once the actor
// has stopped it drops the input.
func (a *actor) send(in input) {
	select {
	case a.inbox <- in:
	case <-a.done:
	}
}

// resetTimer sets the one timer to the state's next wake.
func (a *actor) resetTimer() {
	if a.timerOn {
		a.timer.Stop()
		a.timerOn = false
	}
	if a.poison != nil {
		return
	}
	wake, ok := NextWake(a.s)
	for id, r := range a.retry {
		if a.inflight["follow:"+id] {
			continue
		}
		if !ok || r.at.Before(wake) {
			wake, ok = r.at, true
		}
	}
	if !ok {
		return
	}
	d := max(wake.Sub(a.e.now()), 0)
	if a.timer == nil {
		a.timer = time.NewTimer(d)
	} else {
		a.timer.Reset(d)
	}
	a.timerOn = true
}

// publish makes the state visible to State, Poisoned and Idle.
func (a *actor) publish() {
	_, wake := NextWake(a.s)
	busy := a.poison == nil && (len(a.s.LiveAttempts()) > 0 || len(a.s.EffectsInFlight()) > 0 || wake)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.snap, a.snapErr, a.snapBusy = a.s.Clone(), a.poison, busy
}

func (a *actor) snapshot() (RunState, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.snap.Clone(), a.snapErr
}

func (a *actor) busy() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.snapBusy
}

// actorSink is the Sink the actor hands the supervisor.
type actorSink struct{ a *actor }

// Observe queues o on the run's inbox, blocking while it is full.
func (k actorSink) Observe(o Observation) {
	k.a.send(input{kind: inObservation, obs: o})
}
