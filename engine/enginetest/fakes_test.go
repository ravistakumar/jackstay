package enginetest

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/journal"
)

// sink collects observations.
type sink struct {
	mu  sync.Mutex
	obs []engine.Observation
}

func (s *sink) Observe(o engine.Observation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.obs = append(s.obs, o)
}

func (s *sink) kinds() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, o := range s.obs {
		out = append(out, o.Kind)
	}
	return out
}

var ref = engine.AttemptRef{Run: "run_x", Stage: "s", Visit: 1, N: 1}

// Cancelling an attempt that never started reports it lost, never exited,
// and a later start does not start it.
func TestCancelNeverStartedIsLost(t *testing.T) {
	f := NewFakeSupervisor()
	defer f.Close()
	if err := f.CancelAttempt(context.Background(), ref); err != nil {
		t.Fatal(err)
	}
	var s sink
	if err := f.StartAttempt(context.Background(), ref, engine.AttemptSpec{Commands: []string{"x"}}, &s); err != nil {
		t.Fatal(err)
	}
	if got := s.kinds(); len(got) != 1 || got[0] != engine.ObsLost || f.Starts(ref) != 0 {
		t.Fatalf("observations %v, starts %d", got, f.Starts(ref))
	}
}

// StartAttempt is idempotent per ref; a second call and a Reattach replay
// what happened; a hanging attempt exits by signal when cancelled.
func TestFakeSupervisorStartIdempotentAndCancel(t *testing.T) {
	f := NewFakeSupervisor()
	defer f.Close()
	f.Script("x", Script{Hang: true, Progress: 1})
	spec := engine.AttemptSpec{Commands: []string{"x"}}
	var s1 sink
	ctx, cancel := context.WithCancel(context.Background())
	go f.StartAttempt(ctx, ref, spec, &s1)
	deadline := time.Now().Add(5 * time.Second)
	for len(s1.kinds()) < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	var s2 sink
	ctx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel2()
	f.StartAttempt(ctx2, ref, spec, &s2)
	if f.Starts(ref) != 1 || len(s2.kinds()) != 2 {
		t.Fatalf("starts %d, replay %v", f.Starts(ref), s2.kinds())
	}
	f.CancelAttempt(context.Background(), ref)
	var s3 sink
	f.Reattach(context.Background(), ref, engine.AttemptSpec{}, engine.Cursor{}, &s3)
	got := s3.kinds()
	if len(got) != 3 || got[2] != engine.ObsExited || s3.obs[2].Signal != "SIGTERM" || s3.obs[2].Code != 143 {
		t.Fatalf("after cancel: %+v", s3.obs)
	}
}

// Reconciling: an effect already in the world is not performed again.
func TestFakeEffectsReconciles(t *testing.T) {
	f := NewFakeEffects()
	f.FailRetryable(engine.EffectCommit, 1)
	spec := engine.EffectSpec{Kind: engine.EffectCommit, Try: 1}
	if d := f.Do(context.Background(), "r", engine.RunState{}, "c", spec); d.Type != engine.EventEffectFailed {
		t.Fatalf("first = %s", d.Type)
	}
	d1 := f.Do(context.Background(), "r", engine.RunState{}, "c", spec)
	d2 := f.Do(context.Background(), "r", engine.RunState{}, "c", spec)
	if d1.Type != engine.EventEffectSucceeded || !d2.Data.(engine.EffectSucceeded).Reconciled || f.Performs("r", "c") != 1 {
		t.Fatalf("d1 %+v d2 %+v performs %d", d1, d2, f.Performs("r", "c"))
	}
}

// A crash after a write keeps it; a crash before loses it; later writes
// fail until Restart, which starts a new epoch.
func TestMemStoreCrash(t *testing.T) {
	for _, durable := range []bool{true, false} {
		m := NewMemStore()
		if durable {
			m.CrashAfter(1)
		} else {
			m.CrashBefore(1)
		}
		note := journal.Draft{Type: "note", Actor: journal.SystemActor}
		if _, err := m.AppendLedger(note); err != ErrCrashed {
			t.Fatalf("AppendLedger = %v", err)
		}
		n := len(m.LedgerRecords())
		if want := map[bool]int{true: 2, false: 1}[durable]; n != want {
			t.Fatalf("durable=%v: ledger has %d records", durable, n)
		}
		if _, err := m.AppendLedger(note); err != ErrCrashed || !m.Down() || len(m.LedgerRecords()) != n {
			t.Fatalf("after the crash: %v", err)
		}
		m.Restart()
		if m.Down() || m.Epoch() != 2 {
			t.Fatalf("after Restart: down %v epoch %d", m.Down(), m.Epoch())
		}
	}
}

// A script's Before hook runs once per real start, with the attempt's spec,
// before the attempt is reported started; a repeated start does not run it.
func TestFakeSupervisorBeforeHook(t *testing.T) {
	f := NewFakeSupervisor()
	defer f.Close()
	var mu sync.Mutex
	var seen []string
	f.Script("x", Script{Before: func(spec engine.AttemptSpec) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, spec.Workdir)
	}})
	spec := engine.AttemptSpec{Commands: []string{"x"}, Workdir: "/wt"}
	for range 2 {
		var s sink
		if err := f.StartAttempt(context.Background(), ref, spec, &s); err != nil {
			t.Fatal(err)
		}
		if got := s.kinds(); len(got) != 2 || got[1] != engine.ObsExited {
			t.Fatalf("observations %v", got)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 || seen[0] != "/wt" {
		t.Fatalf("Before ran with %v, want once with /wt", seen)
	}
}
