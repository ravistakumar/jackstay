package engine_test

import (
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/engine/enginetest"
)

// crashThenComplete is an agent that binds its session and is lost after
// a second, then, resumed, completes done in the same session.
func crashThenComplete() enginetest.Script {
	return enginetest.Script{PerStart: []enginetest.Script{
		{BindSession: true, Delay: time.Second, Lose: true},
		{BindSession: true, Delay: time.Second, TurnEnded: "ok", Tools: []engine.Observation{
			writeSpec(),
			{Tool: "jackstay_complete", Args: json.RawMessage(`{"status":"done","summary":"resumed"}`)},
		}},
	}}
}

// A wait for a resume survives a restart: the new engine takes the time
// from the journal, does not resume early, resumes once when it is due
// (at once when it is overdue), in the session the lost attempt bound.
func TestAgentResumeSurvivesRestart(t *testing.T) {
	for _, overdue := range []bool{false, true} {
		name := "due later"
		if overdue {
			name = "overdue"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t)
				h.sup.DeliverTwice(true)
				h.sup.Script("spec", crashThenComplete())
				h.open()
				defer h.done()
				run := h.create(wfOneAgent)
				synctest.Wait()
				time.Sleep(3 * time.Second)
				synctest.Wait()
				s := h.state(run)
				a1 := s.Attempts["spec.1.a1"]
				if a1.Retry == nil || a1.Retry.Mode != engine.RetryResume {
					t.Fatalf("a1 %+v; journal %v", a1, h.types(run))
				}
				due := a1.Retry.At
				if want := a1.EndedAt.Add(10 * time.Second); !due.Equal(want) {
					t.Fatalf("due %v, want %v", due, want)
				}
				h.crash()
				h.store.Restart()
				down := 2 * time.Second
				if overdue {
					down = 20 * time.Second
				}
				time.Sleep(down)
				h.open()
				synctest.Wait()
				if !overdue {
					if _, ok := h.state(run).Attempts["spec.1.a2"]; ok {
						t.Fatalf("resumed early; journal %v", h.types(run))
					}
					time.Sleep(due.Sub(time.Now()))
					synctest.Wait()
				}
				reqs := h.ofType(run, engine.EventAttemptRequested)
				if len(reqs) != 2 {
					t.Fatalf("%d attempt.requested; journal %v", len(reqs), h.types(run))
				}
				if overdue {
					if reqs[1].TS.Before(due) {
						t.Fatalf("a2 requested at %v, before %v", reqs[1].TS, due)
					}
				} else if !reqs[1].TS.Equal(due) {
					t.Fatalf("a2 requested at %v, want %v", reqs[1].TS, due)
				}
				time.Sleep(5 * time.Second)
				synctest.Wait()
				s = h.state(run)
				if s.Status != engine.StatusCompleted {
					t.Fatalf("status %s; journal %v", s.Status, h.types(run))
				}
				ref := engine.AttemptRef{Run: run, Stage: "spec", Visit: 1, N: 2}
				spec, _ := h.sup.Spec(ref)
				if h.sup.Starts(ref) != 1 || !spec.Resume || spec.Session != a1.NativeSession || a1.NativeSession == "" {
					t.Fatalf("a2 started %d times with %+v (a1 bound %q)", h.sup.Starts(ref), spec, a1.NativeSession)
				}
				if n := len(h.ofType(run, engine.EventAttemptRetryScheduled)); n != 1 {
					t.Fatalf("%d retry_scheduled", n)
				}
			})
		})
	}
}

// A run waiting for a resume keeps the engine busy (the daemon stays up).
func TestAgentResumeWaitIsBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.sup.Script("spec", crashThenComplete())
		h.opt.Retry = engine.RetryPolicy{Backoff: []time.Duration{time.Minute}}
		h.open()
		defer h.done()
		run := h.create(wfOneAgent)
		synctest.Wait()
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if a := h.state(run).Attempts["spec.1.a1"]; a.Retry == nil || !a.Retry.At.Equal(a.EndedAt.Add(time.Minute)) {
			t.Fatalf("a1 %+v", a)
		}
		if h.eng.Idle() {
			t.Fatal("the engine is idle while a resume waits")
		}
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if s := h.state(run); s.Status != engine.StatusCompleted {
			t.Fatalf("status %s; journal %v", s.Status, h.types(run))
		}
	})
}

// The reset time a limit gave, and an attempt that cannot start, reach the
// journal from the supervisor's observations.
func TestAgentObservationsCarryResetAndCannotStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		reset := time.Now().Add(time.Hour).UTC()
		h.sup.Script("spec", enginetest.Script{PerStart: []enginetest.Script{
			{BindSession: true, Delay: time.Second, Codes: []int{1}, TurnEnded: "limit", ResetAt: &reset},
			{CannotStart: "the agent cannot be started: runner \"x\" is not supported"},
		}})
		h.open()
		defer h.done()
		run := h.create(wfOneAgent)
		synctest.Wait()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		a1 := h.state(run).Attempts["spec.1.a1"]
		if a1.ResetAt == nil || !a1.ResetAt.Equal(reset) || a1.Retry == nil || !a1.Retry.At.Equal(reset) {
			t.Fatalf("a1 %+v retry %+v", a1, a1.Retry)
		}
		time.Sleep(time.Until(reset) + time.Second)
		synctest.Wait()
		s := h.state(run)
		if a2 := s.Attempts["spec.1.a2"]; !a2.CannotStart || s.Status != engine.StatusFailed {
			t.Fatalf("a2 %+v status %s; journal %v", a2, s.Status, h.types(run))
		}
	})
}
