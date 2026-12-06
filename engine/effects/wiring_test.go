package effects_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackstay-run/jackstay/engine"
	"github.com/jackstay-run/jackstay/engine/effects"
	"github.com/jackstay-run/jackstay/engine/enginetest"
	"github.com/jackstay-run/jackstay/internal/blob"
	"github.com/jackstay-run/jackstay/internal/gitws"
	"github.com/jackstay-run/jackstay/internal/id"
	"github.com/jackstay-run/jackstay/internal/journal"
	"github.com/jackstay-run/jackstay/workflow"
)

// wfWiring is a command stage and a gate that shows its diff and result.
const wfWiring = `{"version": 1, "stages": [
  {"id": "build", "type": "command", "run": ["build"], "timeout": "10m"},
  {"id": "approve", "type": "gate", "show": ["diff", "build"]}
]}`

var person = journal.Actor{Kind: "human", Principal: "uid:501", Auth: "file-owner"}

// world is a real repository and blob store, the in-memory journal store
// and the fake supervisor: everything that outlives one engine.
type world struct {
	t          *testing.T
	repo, base string
	wt, branch string
	blobs      *blob.Store
	store      *enginetest.MemStore
	sup        *enginetest.FakeSupervisor
	eng        *engine.Engine
	run        string
	user       checkout
}

// newWorld sets up the world. The build command writes built.txt into its
// working directory, then runs hook (if any) there.
func newWorld(t *testing.T, hook func(workdir string) error) *world {
	t.Helper()
	repo, base := initRepo(t)
	w := &world{
		t: t, repo: repo, base: base,
		wt:     filepath.Join(t.TempDir(), "worktrees", "run"),
		branch: "jackstay/wiring-ab12",
		blobs:  blob.New(t.TempDir()),
		store:  enginetest.NewMemStore(),
		sup:    enginetest.NewFakeSupervisor(),
	}
	w.user = snapshot(t, repo)
	w.sup.Script("build", enginetest.Script{Before: func(spec engine.AttemptSpec) {
		if err := os.WriteFile(filepath.Join(spec.Workdir, "built.txt"), []byte("artefact\n"), 0o644); err != nil {
			t.Errorf("build: %v", err)
		}
		if hook != nil {
			if err := hook(spec.Workdir); err != nil {
				t.Errorf("build hook: %v", err)
			}
		}
	}})
	t.Cleanup(func() {
		if w.eng != nil {
			w.eng.Close()
		}
		w.sup.Close()
	})
	return w
}

// open starts an engine over the world with fx as its Effects (nil: the
// real executor).
func (w *world) open(fx engine.Effects) {
	w.t.Helper()
	if fx == nil {
		fx = effects.New(effects.Options{Blobs: w.blobs, GitTemp: filepath.Join(w.t.TempDir(), "git"), Logf: w.t.Logf})
	}
	eng, err := engine.Open(context.Background(), engine.Options{Store: w.store, Supervisor: w.sup, Effects: fx, Logf: w.t.Logf})
	if err != nil {
		w.t.Fatalf("Open: %v", err)
	}
	w.eng = eng
}

// crash drops the engine and restarts the store, as a killed daemon and its
// successor would see it.
func (w *world) crash() {
	w.t.Helper()
	w.eng.Close()
	w.eng = nil
	w.store.Restart()
}

func (w *world) create() {
	w.t.Helper()
	wf, err := workflow.Parse("workflow.json", []byte(wfWiring))
	if err != nil {
		w.t.Fatal(err)
	}
	digest := workflow.Digest([]byte(wfWiring))
	args, err := json.Marshal(engine.RunCreated{
		Workflow:       wf,
		WorkflowDigest: digest,
		WorkflowBlob:   blob.Ref{SHA256: digest, Size: int64(len(wfWiring))},
		Repo:           w.repo,
		BaseCommit:     w.base,
		Branch:         w.branch,
		Worktree:       w.wt,
		Intent:         "build it",
	})
	if err != nil {
		w.t.Fatal(err)
	}
	c := engine.Command{ID: id.New("cmd"), Type: engine.CmdRunCreate, Args: args, Actor: person}
	r, err := w.eng.Submit(context.Background(), c)
	if err != nil || !r.OK {
		w.t.Fatalf("run.create: %+v %v", r, err)
	}
	w.run, _ = engine.RunIDFor(c.ID)
}

// waitFor polls the run's state until cond holds, failing the test after a
// deadline (git under the race detector is slow).
func (w *world) waitFor(what string, cond func(engine.RunState) bool) engine.RunState {
	w.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		s, ok := w.eng.State(w.run)
		if ok && cond(s) {
			return s
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("waiting for %s: state %s, journal %v", what, s.Status, w.types())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func gateOpen(s engine.RunState) bool {
	g, ok := s.Gates["approve.1"]
	return (ok && g.Status == engine.GateStatusOpen) || s.Status == engine.StatusFailed
}

func (w *world) types() []string {
	var out []string
	for _, r := range w.store.Records(w.run) {
		out = append(out, r.Type)
	}
	return out
}

func (w *world) records(typ, effect string) []journal.Record {
	var out []journal.Record
	for _, r := range w.store.Records(w.run) {
		if r.Type == typ && (effect == "" || r.Effect == effect) {
			out = append(out, r)
		}
	}
	return out
}

// approveAndFinish checks the open gate's subject, approves it and waits
// for the run to complete; it returns the run's head.
func (w *world) approveAndFinish() string {
	w.t.Helper()
	s := w.waitFor("the gate", gateOpen)
	g, ok := s.Gates["approve.1"]
	if !ok || g.Status != engine.GateStatusOpen {
		w.t.Fatalf("gate approve.1 = %+v; run %s (%s); journal %v", g, s.Status, s.Reason, w.types())
	}
	if g.Subject.Kind != "manifest" || g.Subject.Manifest == nil {
		w.t.Fatalf("subject = %+v", g.Subject)
	}
	raw := readBlob(w.t, w.blobs, *g.Subject.Manifest)
	sum := sha256.Sum256(raw)
	if g.Subject.Digest != hex.EncodeToString(sum[:]) {
		w.t.Fatalf("subject digest %s, sha256 of the manifest blob %x", g.Subject.Digest, sum)
	}
	var m effects.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		w.t.Fatal(err)
	}
	if m.Base != w.base || m.Head != s.Head || m.Diff == nil || len(m.Diff.Numstat) != 1 ||
		m.Diff.Numstat[0].Path != "built.txt" || m.Results["build"].Attempt != "build.1.a1" {
		w.t.Fatalf("manifest = %s", raw)
	}
	readBlob(w.t, w.blobs, m.Diff.Patch)

	args, _ := json.Marshal(engine.GateDecideArgs{Gate: "approve.1", Choice: engine.ChoiceApprove, Seen: g.Subject.Digest})
	r, err := w.eng.Submit(context.Background(), engine.Command{ID: id.New("cmd"), Type: engine.CmdGateDecide, Run: w.run, Args: args, Actor: person})
	if err != nil || !r.OK {
		w.t.Fatalf("approve: %+v %v", r, err)
	}
	s = w.waitFor("completion", func(s engine.RunState) bool { return s.Status.Terminal() || s.Status == engine.StatusFailed })
	if s.Status != engine.StatusCompleted {
		w.t.Fatalf("status = %s (%s); journal %v", s.Status, s.Reason, w.types())
	}
	return s.Head
}

// checkCommit checks the run's one harness commit: on the run branch, the
// only commit since the base, with all four trailers, and Jackstay-Journal
// naming the hash of the effect.requested record that asked for it.
func (w *world) checkCommit(head string) {
	w.t.Helper()
	id := engine.CommitEffectID("build", 1)
	if b := gitT(w.t, w.wt, "symbolic-ref", "HEAD"); b != "refs/heads/"+w.branch {
		w.t.Fatalf("worktree HEAD = %s", b)
	}
	if tip := gitT(w.t, w.repo, "rev-parse", "refs/heads/"+w.branch); tip != head {
		w.t.Fatalf("branch at %s, run head %s", tip, head)
	}
	if n := gitT(w.t, w.repo, "rev-list", "--count", w.base+".."+head); n != "1" {
		w.t.Fatalf("%s commits since the base, want 1", n)
	}
	if shas := commitsWithEffect(w.t, w.repo, w.branch, id); len(shas) != 1 || shas[0] != head {
		w.t.Fatalf("commits with the effect's trailer: %v, want [%s]", shas, head)
	}
	reqs := w.records(engine.EventEffectRequested, id)
	if len(reqs) == 0 {
		w.t.Fatal("no effect.requested for the commit")
	}
	tr, err := gitws.Trailers(context.Background(), w.repo, head)
	if err != nil {
		w.t.Fatal(err)
	}
	want := map[string]string{gitws.TrailerRun: w.run, gitws.TrailerStage: "build", gitws.TrailerEffect: id,
		gitws.TrailerJournal: reqs[0].Hash}
	for k, v := range want {
		if tr[k] != v {
			w.t.Fatalf("trailer %s = %q, want %q (all %v)", k, tr[k], v, tr)
		}
	}
	if after := snapshot(w.t, w.repo); after != w.user {
		w.t.Fatalf("user checkout changed: %+v -> %+v", w.user, after)
	}
}

func outcome(t *testing.T, r journal.Record) engine.EffectSucceeded {
	t.Helper()
	var d engine.EffectSucceeded
	if err := json.Unmarshal(r.Data, &d); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestWiringRunToCompletion(t *testing.T) {
	w := newWorld(t, nil)
	w.open(nil)
	w.create()
	head := w.approveAndFinish()
	w.checkCommit(head)
	wt := w.records(engine.EventEffectSucceeded, engine.WorktreeEffectID)
	if len(wt) != 1 || outcome(t, wt[0]).Result.Path != w.wt || outcome(t, wt[0]).Result.SHA != w.base {
		t.Fatalf("worktree outcome %v", wt)
	}
}

// crashAfterDo performs one effect of a kind for real, then takes the store
// down before the outcome can be appended: the effect happened, and the
// journal does not say so.
type crashAfterDo struct {
	inner engine.Effects
	store *enginetest.MemStore
	kind  string
	once  sync.Once
	hit   chan struct{}
}

func (c *crashAfterDo) Do(ctx context.Context, run string, s engine.RunState, id string, spec engine.EffectSpec) journal.Draft {
	d := c.inner.Do(ctx, run, s, id, spec)
	if spec.Kind == c.kind {
		c.once.Do(func() {
			c.store.CrashBefore(1)
			close(c.hit)
		})
	}
	return d
}

func testCrashAfter(t *testing.T, kind, effectID string) {
	w := newWorld(t, nil)
	fx := &crashAfterDo{inner: effects.New(effects.Options{Blobs: w.blobs, GitTemp: filepath.Join(t.TempDir(), "git"), Logf: t.Logf}), store: w.store, kind: kind, hit: make(chan struct{})}
	w.open(fx)
	w.create()
	select {
	case <-fx.hit:
	case <-time.After(60 * time.Second):
		t.Fatalf("the %s effect never ran; journal %v", kind, w.types())
	}
	deadline := time.Now().Add(60 * time.Second)
	for !w.store.Down() || w.eng.Poisoned(w.run) == nil {
		if time.Now().After(deadline) {
			t.Fatal("the store never went down")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if n := len(w.records(engine.EventEffectSucceeded, effectID)); n != 0 {
		t.Fatalf("%d outcomes of %s survived the crash", n, effectID)
	}
	w.crash()

	w.open(nil)
	head := w.approveAndFinish()
	w.checkCommit(head)
	outs := w.records(engine.EventEffectSucceeded, effectID)
	if len(outs) != 1 || !outcome(t, outs[0]).Reconciled {
		t.Fatalf("outcomes of %s: %d, want one, reconciled", effectID, len(outs))
	}
	if n := len(w.records(engine.EventEffectRequested, effectID)); n != 1 {
		t.Fatalf("%s requested %d times, want once", effectID, n)
	}
}

func TestWiringCrashAfterCommit(t *testing.T) {
	testCrashAfter(t, engine.EffectCommit, engine.CommitEffectID("build", 1))
}

func TestWiringCrashAfterWorktree(t *testing.T) {
	testCrashAfter(t, engine.EffectWorktree, engine.WorktreeEffectID)
}

// unlockAfterFailure removes the index lock once the first commit try has
// failed on it.
type unlockAfterFailure struct {
	inner engine.Effects
	mu    sync.Mutex
	lock  string
}

func (u *unlockAfterFailure) setLock(p string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.lock = p
}

func (u *unlockAfterFailure) Do(ctx context.Context, run string, s engine.RunState, id string, spec engine.EffectSpec) journal.Draft {
	d := u.inner.Do(ctx, run, s, id, spec)
	if spec.Kind == engine.EffectCommit && d.Type == engine.EventEffectFailed {
		u.mu.Lock()
		if u.lock != "" {
			os.Remove(u.lock)
		}
		u.mu.Unlock()
	}
	return d
}

// A git index lock held when the commit is first tried fails it
// retryably; the engine asks again after its backoff (on synctest's clock)
// and the commit is made once, naming the second request.
func TestWiringIndexLockIsRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fx := &unlockAfterFailure{}
		var lock string
		w := newWorld(t, func(workdir string) error {
			p, err := gitE(workdir, "rev-parse", "--path-format=absolute", "--git-path", "index.lock")
			if err != nil {
				return err
			}
			lock = p
			fx.setLock(p)
			return os.WriteFile(p, nil, 0o644)
		})
		fx.inner = effects.New(effects.Options{Blobs: w.blobs, GitTemp: filepath.Join(t.TempDir(), "git"), Logf: t.Logf})
		w.open(fx)
		w.create()
		head := w.approveAndFinish()
		id := engine.CommitEffectID("build", 1)
		reqs := w.records(engine.EventEffectRequested, id)
		if len(reqs) != 2 {
			t.Fatalf("%d requests of the commit, want 2; journal %v", len(reqs), w.types())
		}
		fails := w.records(engine.EventEffectFailed, id)
		if len(fails) != 1 {
			t.Fatalf("%d effect.failed for the commit, want 1", len(fails))
		}
		var f engine.EffectFailed
		if err := json.Unmarshal(fails[0].Data, &f); err != nil || !f.Retryable {
			t.Fatalf("failure = %+v (%v), want retryable", f, err)
		}
		if _, err := os.Stat(lock); !os.IsNotExist(err) {
			t.Fatalf("lock %s still there: %v", lock, err)
		}
		if shas := commitsWithEffect(t, w.repo, w.branch, id); len(shas) != 1 || shas[0] != head {
			t.Fatalf("commits with the effect's trailer: %v, want [%s]", shas, head)
		}
		tr, err := gitws.Trailers(context.Background(), w.repo, head)
		if err != nil {
			t.Fatal(err)
		}
		if tr[gitws.TrailerJournal] != reqs[1].Hash {
			t.Fatalf("Jackstay-Journal = %s, want the second request's hash %s", tr[gitws.TrailerJournal], reqs[1].Hash)
		}
		if after := snapshot(t, w.repo); after != w.user {
			t.Fatalf("user checkout changed: %+v -> %+v", w.user, after)
		}
	})
}

// A worktree moved off the run branch by the agent fails the run with
// workspace_diverged.
func TestWiringDivergedHeadFailsTheRun(t *testing.T) {
	w := newWorld(t, func(workdir string) error {
		_, err := gitE(workdir, "checkout", "-q", "-b", "agent-branch")
		return err
	})
	w.open(nil)
	w.create()
	s := w.waitFor("the run to fail", func(s engine.RunState) bool { return s.Status == engine.StatusFailed })
	if !strings.Contains(s.Reason, "workspace_diverged") {
		t.Fatalf("reason = %q, want workspace_diverged", s.Reason)
	}
	if e := s.Effects[engine.CommitEffectID("build", 1)]; e.Retryable || !strings.HasPrefix(e.Error, "workspace_diverged: ") {
		t.Fatalf("commit effect = %+v", e)
	}
	if after := snapshot(t, w.repo); after != w.user {
		t.Fatalf("user checkout changed: %+v -> %+v", w.user, after)
	}
}
