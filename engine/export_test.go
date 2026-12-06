package engine

import (
	"fmt"

	"github.com/ravistakumar/jackstay/internal/journal"
)

// AppendForTest appends d to the open run through its actor, as the actor
// appends a record of its own: after a dry run, then folded, then followed
// by Decide and the outbox. It is how tests journal records the engine does
// not make yet (attempt.tool_answered, before agent stages decide answers).
func AppendForTest(e *Engine, run string, d journal.Draft) error {
	a := e.actorOf(run)
	if a == nil {
		return fmt.Errorf("engine: no open run %s", run)
	}
	done := make(chan error, 1)
	a.send(input{kind: inFunc, fn: func(a *actor) {
		if a.poison != nil {
			done <- a.poison
			return
		}
		if d.TS.IsZero() {
			d.TS = a.e.now()
		}
		if d.Actor.Kind == "" {
			d.Actor = journal.SystemActor
		}
		if err := a.dryRun([]journal.Draft{d}); err != nil {
			done <- err
			return
		}
		_, err := a.append([]journal.Draft{d})
		done <- err
	}})
	select {
	case err := <-done:
		return err
	case <-a.done:
		return ErrClosed
	}
}
