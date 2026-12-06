package enginetest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"strconv"
	"sync"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/journal"
)

// FakeEffects is an engine.Effects over a pretend world: a map from effect
// (run and effect ID) to its result. Do reconciles first: an effect already
// in the world succeeds again with reconciled set, and is not performed
// again. Otherwise it performs the effect, puts it in the world and counts
// the perform. The world outlives any engine, as a git repository outlives
// a daemon.
//
// Results: a worktree is at its Path with its Base as SHA; a commit gets a
// new fake SHA; gate material's digest is the SHA-256 of a manifest made of
// the effect's params, which is also its Manifest blob ref; feedback's
// digests are those of its text (quoting no output) and visit prompt,
// which it does not store.
//
// It also counts Do calls per run, effect and try, and the most of them that
// were in progress at once, so a test can catch the engine dispatching one
// intent twice; SetDoDelay makes each call take a while, which widens the
// window for that.
type FakeEffects struct {
	mu       sync.Mutex
	world    map[string]engine.EffectResult
	performs map[string]int
	fails    map[string]int
	shas     int

	cmu     sync.Mutex // guards the call counters, apart from the world
	delay   time.Duration
	calls   map[string]int
	running map[string]int
	maxRun  map[string]int
}

// NewFakeEffects returns a FakeEffects with an empty world.
func NewFakeEffects() *FakeEffects {
	return &FakeEffects{
		world: map[string]engine.EffectResult{}, performs: map[string]int{}, fails: map[string]int{},
		calls: map[string]int{}, running: map[string]int{}, maxRun: map[string]int{},
	}
}

// SetDoDelay makes every Do call wait d (or until ctx is done) before it
// touches the world.
func (f *FakeEffects) SetDoDelay(d time.Duration) {
	f.cmu.Lock()
	defer f.cmu.Unlock()
	f.delay = d
}

// DoCalls returns the Do calls per "run/effect#try".
func (f *FakeEffects) DoCalls() map[string]int {
	f.cmu.Lock()
	defer f.cmu.Unlock()
	return maps.Clone(f.calls)
}

// MaxConcurrentDo returns, per "run/effect#try", the most Do calls that were
// in progress at once.
func (f *FakeEffects) MaxConcurrentDo() map[string]int {
	f.cmu.Lock()
	defer f.cmu.Unlock()
	return maps.Clone(f.maxRun)
}

// enter counts a Do call starting and returns the delay to wait and the
// function that counts it ending.
func (f *FakeEffects) enter(key string) (time.Duration, func()) {
	f.cmu.Lock()
	defer f.cmu.Unlock()
	f.calls[key]++
	f.running[key]++
	f.maxRun[key] = max(f.maxRun[key], f.running[key])
	return f.delay, func() {
		f.cmu.Lock()
		defer f.cmu.Unlock()
		f.running[key]--
	}
}

// FailRetryable makes the next n performs of effects whose ID or kind is
// what fail with a retryable error, before they touch the world.
func (f *FakeEffects) FailRetryable(what string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fails[what] = n
}

// Performs returns how many times the effect id of run was really
// performed.
func (f *FakeEffects) Performs(run, id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.performs[run+"/"+id]
}

// AllPerforms returns the real performs per effect, keyed "run/effect".
func (f *FakeEffects) AllPerforms() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.performs)
}

// Do implements engine.Effects.
func (f *FakeEffects) Do(ctx context.Context, run string, s engine.RunState, id string, spec engine.EffectSpec) journal.Draft {
	delay, leave := f.enter(run + "/" + id + "#" + strconv.Itoa(spec.Try))
	defer leave()
	if delay > 0 {
		t := time.NewTimer(delay)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return journal.Draft{}
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	key := run + "/" + id
	if res, ok := f.world[key]; ok {
		return journal.Draft{Type: engine.EventEffectSucceeded, Data: engine.EffectSucceeded{Result: res, Reconciled: true}}
	}
	for _, what := range []string{id, spec.Kind} {
		if f.fails[what] > 0 {
			f.fails[what]--
			return journal.Draft{Type: engine.EventEffectFailed, Data: engine.EffectFailed{Error: "pretend failure", Retryable: true}}
		}
	}
	var res engine.EffectResult
	switch spec.Kind {
	case engine.EffectWorktree:
		res = engine.EffectResult{Path: spec.Params.Path, SHA: spec.Params.Base}
	case engine.EffectCommit:
		f.shas++
		res = engine.EffectResult{SHA: fmt.Sprintf("%040x", f.shas)}
	case engine.EffectGateMaterial:
		manifest, err := json.Marshal(spec.Params)
		if err != nil {
			return journal.Draft{Type: engine.EventEffectFailed, Data: engine.EffectFailed{Error: err.Error()}}
		}
		sum := sha256.Sum256(manifest)
		digest := hex.EncodeToString(sum[:])
		res = engine.EffectResult{Digest: digest, Manifest: &blob.Ref{SHA256: digest, Size: int64(len(manifest))}}
	case engine.EffectGateCheck:
		res = engine.EffectResult{SHA: spec.Params.Head}
	case engine.EffectFeedback:
		if spec.Params.Feedback == nil {
			return journal.Draft{Type: engine.EventEffectFailed, Data: engine.EffectFailed{Error: "feedback effect without feedback"}}
		}
		text := engine.FeedbackText(*spec.Params.Feedback, nil)
		sum := sha256.Sum256([]byte(text))
		prompt := sha256.Sum256([]byte(engine.VisitPrompt(run, *spec.Params.Feedback, text)))
		res = engine.EffectResult{Digest: hex.EncodeToString(sum[:]), Prompt: hex.EncodeToString(prompt[:])}
	default:
		return journal.Draft{Type: engine.EventEffectFailed, Data: engine.EffectFailed{Error: "unknown effect kind " + spec.Kind}}
	}
	f.world[key] = res
	f.performs[key]++
	return journal.Draft{Type: engine.EventEffectSucceeded, Data: engine.EffectSucceeded{Result: res}}
}

var _ engine.Effects = (*FakeEffects)(nil)
