package engine

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/jackstay-run/jackstay/internal/blob"
	"github.com/jackstay-run/jackstay/internal/journal"
	"github.com/jackstay-run/jackstay/workflow"
)

// t0 is when every test run is created.
var t0 = time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)

const (
	testRun    = "run_01test"
	testBase   = "base000"
	testWT     = "/wt/run_01test"
	testBranch = "jackstay/run_01test"
)

// wfMain is command → gate → run-once command.
const wfMain = `{"version": 1, "stages": [
  {"id": "build", "type": "command", "run": ["make", "make test"], "timeout": "10m"},
  {"id": "approve", "type": "gate", "show": ["diff", "build"], "on_reject": "build", "expires": "24h"},
  {"id": "ship", "type": "command", "run": ["git push"], "idempotent": false}
]}`

// wfLoop is a command whose failure loops back to an earlier one.
const wfLoop = `{"version": 1, "stages": [
  {"id": "implement", "type": "command", "run": ["./impl"]},
  {"id": "verify", "type": "command", "run": ["go test ./..."], "on_fail": "implement", "max_loops": 2}
]}`

func parseWF(t *testing.T, src string) *workflow.Workflow {
	t.Helper()
	wf, err := workflow.Parse("workflow.json", []byte(src))
	if err != nil {
		t.Fatalf("parse workflow: %v", err)
	}
	return wf
}

// chain is a journal in memory: the state, the head, and every record.
type chain struct {
	t    *testing.T
	s    RunState
	head journal.Head
	recs []journal.Record
	ids  int
}

func newChain(t *testing.T) *chain {
	return &chain{t: t, s: RunState{}, head: journal.Head{Hash: journal.ZeroHash}}
}

// build makes the record d would become, without applying it.
func (c *chain) build(d journal.Draft) journal.Record {
	c.t.Helper()
	if d.TS.IsZero() {
		d.TS = c.head.TS
		if d.TS.IsZero() {
			d.TS = t0
		}
	}
	if d.Actor.Kind == "" {
		d.Actor = journal.SystemActor
	}
	r, err := journal.Build(c.head, testRun, 1, d, func() string {
		c.ids++
		return fmt.Sprintf("evt_%06d", c.ids)
	})
	if err != nil {
		c.t.Fatalf("journal.Build(%s): %v", d.Type, err)
	}
	return r
}

// apply builds and folds d, returning Evolve's error. On success the record
// joins the chain; on error the chain is unchanged.
func (c *chain) apply(d journal.Draft) error {
	c.t.Helper()
	r := c.build(d)
	before := deepCopy(c.s)
	s, err := Evolve(c.s, r)
	if !reflect.DeepEqual(before, c.s) {
		c.t.Fatalf("Evolve(%s) changed its input state", d.Type)
	}
	if err != nil {
		c.ids--
		return err
	}
	c.s = s
	c.head = r.Head()
	c.recs = append(c.recs, r)
	return nil
}

// deepCopy returns a copy of s that shares nothing with it: nested maps,
// slices and pointers are copied too (by reflection). Unlike Clone, which
// shares nested values Evolve promises never to write, comparing a state
// against a deepCopy taken earlier catches writes into those shared values.
func deepCopy(s RunState) RunState {
	return deepCopyValue(reflect.ValueOf(s)).Interface().(RunState)
}

func deepCopyValue(v reflect.Value) reflect.Value {
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return v
		}
		n := reflect.New(v.Elem().Type())
		n.Elem().Set(deepCopyValue(v.Elem()))
		return n
	case reflect.Map:
		if v.IsNil() {
			return v
		}
		n := reflect.MakeMapWithSize(v.Type(), v.Len())
		for it := v.MapRange(); it.Next(); {
			n.SetMapIndex(deepCopyValue(it.Key()), deepCopyValue(it.Value()))
		}
		return n
	case reflect.Slice:
		if v.IsNil() {
			return v
		}
		n := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := range v.Len() {
			n.Index(i).Set(deepCopyValue(v.Index(i)))
		}
		return n
	case reflect.Struct:
		n := reflect.New(v.Type()).Elem()
		n.Set(v)
		for i := range v.NumField() {
			if n.Field(i).CanSet() {
				n.Field(i).Set(deepCopyValue(v.Field(i)))
			}
		}
		return n
	case reflect.Interface:
		if v.IsNil() {
			return v
		}
		n := reflect.New(v.Type()).Elem()
		n.Set(deepCopyValue(v.Elem()))
		return n
	}
	return v
}

// must applies d and fails the test if Evolve refuses it.
func (c *chain) must(d journal.Draft) {
	c.t.Helper()
	if err := c.apply(d); err != nil {
		c.t.Fatalf("Evolve(%s %s): %v", d.Type, envelope(d), err)
	}
}

// illegal applies d and fails the test unless Evolve refuses it with
// ErrIllegal.
func (c *chain) illegal(d journal.Draft) {
	c.t.Helper()
	err := c.apply(d)
	if !errors.Is(err, ErrIllegal) {
		c.t.Fatalf("Evolve(%s %s) = %v, want ErrIllegal", d.Type, envelope(d), err)
	}
}

func envelope(d journal.Draft) string {
	return fmt.Sprintf("[stage=%s visit=%d attempt=%d effect=%s]", d.Stage, d.Visit, d.Attempt, d.Effect)
}

// types lists the types of the chain's records from index from.
func (c *chain) types(from int) []string {
	var out []string
	for _, r := range c.recs[from:] {
		out = append(out, r.Type)
	}
	return out
}

// Draft constructors.

func dr(typ string, data any) journal.Draft { return journal.Draft{Type: typ, Data: data} }

func onStage(d journal.Draft, stage string, visit int) journal.Draft {
	d.Stage, d.Visit = stage, visit
	return d
}

func onAttempt(d journal.Draft, stage string, visit, n int) journal.Draft {
	d.Stage, d.Visit, d.Attempt = stage, visit, n
	return d
}

func onEffect(d journal.Draft, id, stage string, visit int) journal.Draft {
	d.Effect, d.Stage, d.Visit = id, stage, visit
	return d
}

func created(wf *workflow.Workflow) journal.Draft {
	return dr(EventRunCreated, RunCreated{
		Workflow:       wf,
		WorkflowDigest: "wfdigest",
		WorkflowBlob:   blob.Ref{SHA256: "wfdigest", Size: 10},
		Repo:           "/repo",
		BaseCommit:     testBase,
		Branch:         testBranch,
		Worktree:       testWT,
		Intent:         "do the thing",
	})
}

// human is the actor of a person's command.
var human = journal.Actor{Kind: "human", Principal: "uid:501", Auth: "file-owner"}

// started runs a chain to the point where the first stage is entered, by hand
// (not through Decide).
func startedChain(t *testing.T, src string) *chain {
	c := newChain(t)
	c.must(created(parseWF(t, src)))
	c.must(onEffect(dr(EventEffectRequested, EffectSpec{Kind: EffectWorktree,
		Params: EffectParams{Path: testWT, Branch: testBranch, Base: testBase}, Try: 1}), WorktreeEffectID, "", 0))
	c.must(onEffect(dr(EventEffectSucceeded, EffectSucceeded{Result: EffectResult{Path: testWT, SHA: testBase}}), WorktreeEffectID, "", 0))
	wf := c.s.Workflow
	c.must(onStage(dr(EventStageEntered, StageEntered{Kind: wf.Stages[0].Type, InputCommit: testBase}), wf.Stages[0].ID, 1))
	return c
}
