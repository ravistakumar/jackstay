package crashtest

import (
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"
	"time"
)

// soakDefault is how many soak iterations run when JACKSTAY_SOAK is unset.
// The iterations run in parallel; at this count the whole soak takes well
// under a minute on a laptop (see the Task 10 report), so it runs in the
// normal suite. -short skips it.
const soakDefault = 20

// TestSoak kills the daemon with SIGKILL at random moments while runs are
// in flight, restarts it, and checks every run converges as in TestCrash.
//
// JACKSTAY_SOAK=N runs N iterations (0 skips the soak). JACKSTAY_SOAK_SEED=S
// fixes the seed; iteration i uses S+i, so a failing iteration is replayed
// (as far as timing allows) with JACKSTAY_SOAK=1 JACKSTAY_SOAK_SEED=<its
// seed>, which every failure prints.
func TestSoak(t *testing.T) {
	if testing.Short() {
		t.Skip("the soak runs real processes; skipped with -short")
	}
	n := soakDefault
	if v := os.Getenv("JACKSTAY_SOAK"); v != "" {
		var err error
		if n, err = strconv.Atoi(v); err != nil || n < 0 {
			t.Fatalf("JACKSTAY_SOAK=%q is not a count", v)
		}
	}
	if n == 0 {
		t.Skip("JACKSTAY_SOAK=0")
	}
	seed := uint64(time.Now().UnixNano())
	if v := os.Getenv("JACKSTAY_SOAK_SEED"); v != "" {
		var err error
		if seed, err = strconv.ParseUint(v, 10, 64); err != nil {
			t.Fatalf("JACKSTAY_SOAK_SEED=%q is not a number", v)
		}
	}
	t.Logf("soak: %d iterations, JACKSTAY_SOAK_SEED=%d", n, seed)
	for i := range n {
		s := seed + uint64(i)
		t.Run(fmt.Sprintf("seed=%d", s), func(t *testing.T) {
			t.Parallel()
			t.Cleanup(func() {
				if t.Failed() {
					t.Logf("replay with JACKSTAY_SOAK=1 JACKSTAY_SOAK_SEED=%d", s)
				}
			})
			soakOnce(t, s)
		})
	}
}

// soakOnce is one soak iteration: one to three runs (started together or
// one after another), up to four kills of the daemon at random delays of
// 0 to 1.5s, then a run to the end.
func soakOnce(t *testing.T, seed uint64) {
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	w := newWorld(t)
	w.ensure()
	d := w.driver()

	runs := 1 + rng.IntN(3)
	together := rng.IntN(2) == 0
	kills := rng.IntN(5)
	t.Logf("%d runs (together %v), %d kills", runs, together, kills)

	created := 0
	create := func() {
		d.create(fmt.Sprintf("soak %d", created))
		created++
	}
	if together {
		for created < runs {
			create()
		}
	} else {
		create()
	}
	for k := range kills {
		delay := time.Duration(rng.Int64N(int64(1500 * time.Millisecond)))
		until := time.Now().Add(delay)
		for time.Now().Before(until) {
			d.step(false)
			time.Sleep(10 * time.Millisecond)
		}
		killed := w.killDaemon()
		t.Logf("kill %d after %s: daemon killed %v", k+1, delay.Round(time.Millisecond), killed)
		if created < runs {
			create() // the next run, sent while no daemon runs
		}
		w.ensure()
	}
	for created < runs {
		create()
	}
	d.finish()
	for run, cmds := range d.cmds {
		w.converged(run, cmds, expect{})
	}
}
