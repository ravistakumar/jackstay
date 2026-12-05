package engine

import (
	"cmp"
	"maps"
	"slices"
)

// Intent kinds: what an executor is asked to do.
const (
	// IntentEffect asks for Effect to be performed. The executor reconciles
	// first (has it already been done?), performs it only if not, and appends
	// effect.succeeded, effect.failed or effect.ambiguous with the record's
	// Effect envelope field set to the intent's ID (and Stage and Visit as in
	// the effect.requested record).
	IntentEffect = "effect"
	// IntentStartAttempt asks for the attempt Ref to be started with spec
	// Attempt. Starting is idempotent per attempt. The supervisor appends
	// attempt.started, then attempt.progress as output arrives, then
	// attempt.exited; or attempt.lost if it cannot start or the process
	// disappears.
	IntentStartAttempt = "start_attempt"
	// IntentWatchAttempt asks for a started attempt to be followed from
	// Cursor: reattach after a restart, ingest output past Cursor.Offset, and
	// append attempt.progress, attempt.exited or attempt.lost as above.
	IntentWatchAttempt = "watch_attempt"
	// IntentCancelAttempt asks for the attempt's process to be stopped, for
	// Reason. The supervisor still reports the end as attempt.exited (or
	// attempt.lost if it never started or vanished).
	IntentCancelAttempt = "cancel_attempt"
)

// AttemptRef names an attempt for the supervisor: attempt N of visit Visit of
// stage Stage in run Run. Its ID is AttemptID(Stage, Visit, N).
type AttemptRef struct {
	Run, Stage string
	Visit, N   int
}

// Intent is a side effect the journal has asked for and that has no outcome
// yet. Executors work from these; each performs the intent and reports the
// outcome as a record (see the Intent* kinds).
type Intent struct {
	// Kind is one of the Intent* constants.
	Kind string
	// ID is the effect ID (IntentEffect) or the attempt ID (the others).
	ID string
	// Effect is set for IntentEffect.
	Effect *EffectSpec
	// Attempt is the attempt's spec, set for the attempt kinds.
	Attempt *AttemptSpec
	// Ref names the attempt, for the attempt kinds.
	Ref AttemptRef
	// Cursor is where to resume ingesting output, for IntentWatchAttempt.
	Cursor Cursor
	// Reason is why the attempt is stopped, for IntentCancelAttempt.
	Reason string
}

// intentRank orders intents of one ID.
var intentRank = map[string]int{IntentStartAttempt: 0, IntentCancelAttempt: 1, IntentWatchAttempt: 2, IntentEffect: 3}

// Outbox lists the side effects s has asked for that have no outcome yet:
// effects requested and not settled; attempts requested and not started
// (start); attempts running, completed or cancelling (watch, from the
// journaled cursor); and attempts asked to stop that have not ended
// (cancel). The list is sorted by ID, then start, cancel, watch, so the same
// state always gives the same list. The intents are copies: changing one
// does not change s.
func Outbox(s RunState) []Intent {
	var out []Intent
	for id, e := range s.Effects {
		if e.Status != EffectStatusRequested {
			continue
		}
		spec := e.Spec
		spec.Params.Show = slices.Clone(spec.Params.Show)
		spec.Params.Results = maps.Clone(spec.Params.Results)
		out = append(out, Intent{Kind: IntentEffect, ID: id, Effect: &spec})
	}
	for id, a := range s.Attempts {
		ref := AttemptRef{Run: s.Run, Stage: a.Stage, Visit: a.Visit, N: a.N}
		mk := func(kind string) Intent {
			spec := a.Spec
			spec.Commands = slices.Clone(spec.Commands)
			return Intent{Kind: kind, ID: id, Attempt: &spec, Ref: ref, Cursor: a.Cursor}
		}
		switch a.Status {
		case AttemptStatusRequested:
			out = append(out, mk(IntentStartAttempt))
		case AttemptStatusRunning, AttemptStatusCompleted:
			out = append(out, mk(IntentWatchAttempt))
		case AttemptStatusCancelling:
			cancel := mk(IntentCancelAttempt)
			cancel.Reason = a.CancelReason
			out = append(out, cancel, mk(IntentWatchAttempt))
		}
	}
	slices.SortFunc(out, func(x, y Intent) int {
		return cmp.Or(cmp.Compare(x.ID, y.ID), cmp.Compare(intentRank[x.Kind], intentRank[y.Kind]))
	})
	return out
}
