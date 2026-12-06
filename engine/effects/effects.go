package effects

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/failpoint"
	"github.com/ravistakumar/jackstay/internal/gitws"
	"github.com/ravistakumar/jackstay/internal/journal"
)

// Options configure the executor New returns.
type Options struct {
	// Repo returns the user's repository for a run. It defaults to
	// s.Created.Repo.
	Repo func(run string, s engine.RunState) string
	// Blobs is where gate material (the manifest and the patch) is stored.
	// Without it every gate_material effect fails.
	Blobs *blob.Store
	// GitTemp is where harness git makes its private GIT_DIRs: the daemon's
	// <home>/tmp/git (gitws.PrivateTempDir), which no agent may write. It
	// must be an absolute path; without it every commit and gate_check
	// effect fails. The OS temp directory is never used.
	GitTemp string
	// Logf logs what an outcome record cannot carry. It defaults to
	// log.Printf.
	Logf func(string, ...any)
	// Locks, if set, is where the per-repository locks are
	// (gitws.LockRepo; the daemon's <home>/locks): the worktree effect runs
	// under its repository's, so `jackstay clean` cannot remove a worktree
	// while the effect walks the registrations.
	Locks string
	// Worktrees, if set, is the directory every run's worktree must be in:
	// an effect on a worktree other than <Worktrees>/<run>, or a worktree
	// effect for a branch outside jackstay/, fails without touching git,
	// whatever the journal says.
	Worktrees string
}

// Failpoints around every effect's git work (design appendix L). gitws
// reconciles and acts in one call, so before_do is hit before that call: a
// crash there leaves the effect undone, and the next try's reconcile says so.
// after_do is hit once the call succeeded, before the outcome is returned:
// a crash there leaves the work done with no outcome journaled, and the next
// try reconciles it.
var (
	fpBeforeDo = failpoint.Declare("effect.before_do")
	fpAfterDo  = failpoint.Declare("effect.after_do")
)

// errUnknownKind is the error of an effect whose kind is not one of the
// engine.Effect* constants.
const errUnknownKind = "unknown effect kind"

// New returns an engine.Effects that performs worktree, commit,
// gate_material and gate_check effects with package gitws, reconciling first, so that a
// call repeated after a crash finds the work already done.
func New(opt Options) engine.Effects {
	if opt.Repo == nil {
		opt.Repo = func(_ string, s engine.RunState) string { return s.Created.Repo }
	}
	if opt.Logf == nil {
		opt.Logf = log.Printf
	}
	return &executor{opt: opt}
}

type executor struct{ opt Options }

// Do implements engine.Effects. It returns exactly one effect.succeeded or
// effect.failed draft with the system actor; the engine fills in the
// envelope (Effect, Stage, Visit) and the time. It never returns an empty
// draft and never panics: a panic becomes a failure that is not retryable.
func (x *executor) Do(ctx context.Context, run string, s engine.RunState, id string, spec engine.EffectSpec) (d journal.Draft) {
	defer func() {
		if p := recover(); p != nil {
			x.opt.Logf("effects: run %s: effect %s panicked: %v", run, id, p)
			d = failed(fmt.Sprintf("effects: effect %s panicked: %v", id, p), false)
		}
	}()
	switch spec.Kind {
	case engine.EffectWorktree, engine.EffectCommit, engine.EffectGateMaterial, engine.EffectGateCheck:
	case engine.EffectSnapshot, engine.EffectReset:
		// The run's own worktree and branch only.
		if p := spec.Params; p.Path != s.Worktree || p.Branch != s.Created.Branch {
			return failed(fmt.Sprintf("effects: the %s effect names %s on %s, not the run's worktree %s on %s",
				spec.Kind, p.Path, p.Branch, s.Worktree, s.Created.Branch), false)
		}
	case engine.EffectFeedback:
		// No git: it reads blobs and stores two more.
		res, err := x.feedback(run, spec)
		if err != nil {
			x.opt.Logf("effects: run %s: effect %s (try %d): %v", run, id, spec.Try, err)
			return failed(err.Error(), false)
		}
		return journal.Draft{Type: engine.EventEffectSucceeded, Actor: journal.SystemActor,
			Data: engine.EffectSucceeded{Result: res}}
	default:
		return failed(errUnknownKind, false)
	}
	if err := x.checkWorktree(run, s, spec); err != nil {
		return failed(err.Error(), false)
	}
	// Resolved once and handed to every git call, which all need the user's
	// repository.
	repo := x.opt.Repo(run, s)

	var res engine.EffectResult
	var reconciled bool
	err := gitws.CheckVersion(ctx)
	if err == nil {
		fpBeforeDo.Hit()
		switch spec.Kind {
		case engine.EffectWorktree:
			res, reconciled, err = x.worktree(ctx, repo, spec)
		case engine.EffectCommit:
			res, reconciled, err = commit(ctx, x.opt.GitTemp, repo, run, s, id, spec)
		case engine.EffectGateMaterial:
			res, err = x.material(ctx, repo, spec)
		case engine.EffectGateCheck:
			res, err = gateCheck(ctx, x.opt.GitTemp, repo, s, spec)
		case engine.EffectSnapshot:
			res, err = snapshotFailed(ctx, x.opt.GitTemp, repo, run, spec)
		case engine.EffectReset:
			p := spec.Params
			err = gitws.ResetHard(ctx, x.opt.GitTemp, repo, p.Path, p.Branch, p.Head)
			res = engine.EffectResult{SHA: p.Head}
		}
		if err == nil {
			fpAfterDo.Hit()
		}
	}
	if err != nil {
		msg, retryable := classify(ctx, err)
		x.opt.Logf("effects: run %s: effect %s (try %d): %s", run, id, spec.Try, msg)
		return failed(msg, retryable)
	}
	return journal.Draft{
		Type:  engine.EventEffectSucceeded,
		Actor: journal.SystemActor,
		Data:  engine.EffectSucceeded{Result: res, Reconciled: reconciled},
	}
}

// feedback stores the text of an agent stage visit's feedback, and the
// prompt that continues the previous visit's session with it, and reports
// their digests (Digest, Prompt). The tail of a failed command stage's
// output is quoted if its blob is intact; one that is not (deleted for
// leaking a secret, say) is left out, which the text says.
func (x *executor) feedback(run string, spec engine.EffectSpec) (engine.EffectResult, error) {
	f := spec.Params.Feedback
	switch {
	case x.opt.Blobs == nil:
		return engine.EffectResult{}, errors.New("effects: feedback needs a blob store")
	case f == nil:
		return engine.EffectResult{}, errors.New("effects: feedback effect without feedback")
	}
	var tail []byte
	note := ""
	if f.Output != nil {
		b, err := x.opt.Blobs.ReadChecked(*f.Output, engine.MaxFeedbackOutput+1)
		if err != nil {
			x.opt.Logf("effects: run %s: the feedback leaves out %s's output, which is not intact: %v", run, f.Attempt, err)
			note = fmt.Sprintf("\n(%s's output is no longer stored, so it is not quoted.)\n", f.Attempt)
		}
		tail = b
	}
	text := engine.FeedbackText(*f, tail) + note
	ref, err := x.opt.Blobs.PutBytes([]byte(text), "text/plain")
	if err != nil {
		return engine.EffectResult{}, fmt.Errorf("effects: storing the feedback: %w", err)
	}
	prompt, err := x.opt.Blobs.PutBytes([]byte(engine.VisitPrompt(run, *f, text)), "text/plain")
	if err != nil {
		return engine.EffectResult{}, fmt.Errorf("effects: storing the visit prompt: %w", err)
	}
	return engine.EffectResult{Digest: ref.SHA256, Prompt: prompt.SHA256}, nil
}

func failed(msg string, retryable bool) journal.Draft {
	return journal.Draft{
		Type:  engine.EventEffectFailed,
		Actor: journal.SystemActor,
		Data:  engine.EffectFailed{Error: msg, Retryable: retryable},
	}
}

// classify turns an error into an effect.failed error text and whether the
// effect may be requested again. A diverged workspace and a locked worktree
// need a person; git busy on index.lock, and a cancelled or expired
// context, are worth another try; anything else is not.
func classify(ctx context.Context, err error) (string, bool) {
	msg := err.Error()
	switch {
	case errors.Is(err, gitws.ErrDiverged):
		return "workspace_diverged: " + msg, false
	case errors.Is(err, gitws.ErrWorktreeLocked):
		if !strings.Contains(msg, "git worktree unlock") {
			msg += "; run `git worktree unlock <path>` once no git process is adding it"
		}
		return msg, false
	case errors.Is(err, gitws.ErrRetryable),
		errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), ctx.Err() != nil:
		return msg, true
	}
	return msg, false
}

// checkWorktree enforces Options.Worktrees.
func (x *executor) checkWorktree(run string, s engine.RunState, spec engine.EffectSpec) error {
	if x.opt.Worktrees == "" {
		return nil
	}
	want := filepath.Join(x.opt.Worktrees, run)
	if s.Worktree != "" && s.Worktree != want {
		return fmt.Errorf("effects: the run's worktree is %s, not %s", s.Worktree, want)
	}
	if spec.Kind == engine.EffectWorktree {
		if spec.Params.Path != want {
			return fmt.Errorf("effects: the worktree effect names %s, not %s", spec.Params.Path, want)
		}
		if !strings.HasPrefix(spec.Params.Branch, "jackstay/") {
			return fmt.Errorf("effects: the worktree effect names branch %q, outside jackstay/", spec.Params.Branch)
		}
	}
	return nil
}

// worktree creates the run's worktree, or finds it made, under the
// repository's lock when Options.Locks is set.
func (x *executor) worktree(ctx context.Context, repo string, spec engine.EffectSpec) (engine.EffectResult, bool, error) {
	if x.opt.Locks != "" {
		unlock, err := gitws.LockRepo(ctx, x.opt.Locks, repo)
		if err != nil {
			return engine.EffectResult{}, false, err
		}
		defer unlock()
	}
	p := spec.Params
	sha, reconciled, err := gitws.EnsureWorktree(ctx, repo, gitws.Worktree{Path: p.Path, Branch: p.Branch, Base: p.Base, TempDir: x.opt.GitTemp})
	if err != nil {
		return engine.EffectResult{}, false, err
	}
	return engine.EffectResult{Path: p.Path, SHA: sha}, reconciled, nil
}

// gateCheck checks, after an approval, that the run branch is still at the
// head the gate showed and the worktree holds nothing more (gitws.CheckGate).
// A mismatch is ErrDiverged, which fails the run as workspace_diverged.
func gateCheck(ctx context.Context, tmp, repo string, s engine.RunState, spec engine.EffectSpec) (engine.EffectResult, error) {
	tip, err := gitws.CheckGate(ctx, gitws.GateCheck{
		Repo: repo, Worktree: s.Worktree, Branch: spec.Params.Branch, Head: spec.Params.Head, TempDir: tmp,
	})
	if err != nil {
		return engine.EffectResult{}, err
	}
	return engine.EffectResult{SHA: tip}, nil
}

// snapshotFailed keeps the failed tree before a fresh retry's reset
// (gitws.SnapshotFailed: create-only, so a repeat after a crash, or after
// the reset, returns the first snapshot).
func snapshotFailed(ctx context.Context, tmp, repo, run string, spec engine.EffectSpec) (engine.EffectResult, error) {
	p := spec.Params
	sha, err := gitws.SnapshotFailed(ctx, tmp, repo, p.Path, p.Branch, run, p.Attempt)
	if err != nil {
		return engine.EffectResult{}, err
	}
	return engine.EffectResult{SHA: sha, Ref: "refs/jackstay/" + run + "/failed/" + p.Attempt}, nil
}

// commit makes the stage's harness commit, or finds it made under any of
// the effect's requests. repo is the user's repository, which registered
// the worktree: gitws binds git to it rather than trusting the worktree's
// own .git file.
func commit(ctx context.Context, tmp, repo, run string, s engine.RunState, id string, spec engine.EffectSpec) (engine.EffectResult, bool, error) {
	e, ok := s.Effects[id]
	if !ok || len(e.RequestedHashes) == 0 {
		return engine.EffectResult{}, false, fmt.Errorf("effects: commit %s has no effect.requested record in the run's state", id)
	}
	sha, empty, reconciled, err := gitws.Commit(ctx, gitws.CommitSpec{
		Repo:        repo,
		Worktree:    s.Worktree,
		Message:     spec.Params.Message,
		InputCommit: spec.Params.InputCommit,
		EffectID:    id,
		Run:         run,
		Stage:       e.Stage,
		Branch:      s.Created.Branch,
		Journals:    e.RequestedHashes,
		TempDir:     tmp,
	})
	if err != nil {
		return engine.EffectResult{}, false, err
	}
	return engine.EffectResult{SHA: sha, Empty: empty}, reconciled, nil
}
