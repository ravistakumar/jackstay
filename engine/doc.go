// Package engine is jackstay's run engine: the pure rules that say what a run
// does next.
//
// A run is event-sourced. Everything that happens to it is a record in its
// hash-chained journal (package internal/journal), and its state is the fold
// of those records. This package holds the pure core of that loop:
//
//   - [Evolve] folds one record into a [RunState], checking that the record is
//     a legal next step; an error means the journal cannot be trusted and
//     poisons the run.
//   - [Decide] looks at a state and the time and returns the records the
//     engine should append next, or none. The caller appends them, folds
//     them in, and calls Decide again until it returns nothing.
//   - [Outbox] lists the side effects that have been asked for and have no
//     outcome yet: effects to perform, attempts to start, watch or cancel.
//     Executors perform them and report each outcome as a further record.
//   - [NextWake] says when Decide should next be called if nothing else
//     happens: a timeout, a gate's expiry or a retry's backoff.
//
// None of these read files, start goroutines or look at a clock: time comes
// only from the records and from Decide's now argument. Deadlines are a
// journaled timestamp plus a duration, so they survive a restart and overdue
// ones fire at once.
//
// Commands from people ("approve", "cancel", "retry") are not decided here.
// The command handler checks them with [CheckGateDecision], [CheckCancel] and
// [CheckRetry] and appends the outcome (gate.decided, run.cancel_requested,
// run.retried, or command.rejected), which Evolve then applies.
//
// Everything inside a run is named structurally, so Decide needs no random
// source: a stage visit is "verify.2", its attempts "verify.2.a1", its commit
// effect "verify.2.commit", a gate stage's material effect
// "approve.1.material" and its gate "approve.1", and the worktree effect
// "run.worktree".
//
// This milestone handles command and gate stages. Each stage type has its own
// decide function, so agent stages can be added beside them.
package engine
