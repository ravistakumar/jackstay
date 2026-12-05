package gitws

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ErrDiverged means the workspace is not where the harness left it: HEAD is
// detached, is on some other branch, or no longer descends from the commit
// the stage started at. The stage fails with workspace_diverged.
var ErrDiverged = errors.New("gitws: workspace diverged")

// The trailers on every harness commit, in the order they are written.
const (
	TrailerRun     = "Jackstay-Run"
	TrailerStage   = "Jackstay-Stage"
	TrailerEffect  = "Jackstay-Effect"
	TrailerJournal = "Jackstay-Journal"
)

// committerName is who the committer is on harness commits. The author stays
// the user.
const committerName = "jackstay"

// CommitSpec describes one harness commit at a stage boundary.
type CommitSpec struct {
	// Worktree is the run's worktree. It must be a linked worktree: Commit
	// refuses to touch the main working tree of a repository, which is the
	// user's checkout.
	Worktree string
	// Message is the commit's subject and body. The trailers are added after it.
	Message string
	// InputCommit is the commit the stage started at. HEAD must descend from it,
	// and the search for an already-made commit covers InputCommit..HEAD.
	InputCommit string
	// EffectID is the idempotency key, written as Jackstay-Effect.
	EffectID string
	// Run and Stage are written as Jackstay-Run and Jackstay-Stage.
	Run, Stage string
	// Journal is the hash of the effect.requested record that asked for this
	// commit, written as Jackstay-Journal.
	Journal string
	// Branch, when set, is the run branch (without refs/heads/): HEAD must be
	// on it, so that a commit never lands on a branch the agent switched to.
	// When empty, HEAD only has to be on some branch.
	Branch string
}

// validate rejects a spec whose values could not round-trip through a trailer.
func (c CommitSpec) validate() error {
	if c.Worktree == "" {
		return errors.New("gitws: commit: no worktree")
	}
	if strings.TrimSpace(c.Message) == "" {
		return errors.New("gitws: commit: empty message")
	}
	if c.InputCommit == "" || strings.HasPrefix(c.InputCommit, "-") {
		return fmt.Errorf("gitws: commit: invalid input commit %q", c.InputCommit)
	}
	for _, f := range []struct{ name, val string }{
		{"effect ID", c.EffectID}, {"run", c.Run}, {"stage", c.Stage}, {"journal", c.Journal},
	} {
		if f.val == "" || f.val != strings.TrimSpace(f.val) || strings.ContainsAny(f.val, "\r\n") {
			return fmt.Errorf("gitws: commit: %s %q must be a single non-empty line without surrounding space", f.name, f.val)
		}
	}
	return nil
}

// message is the full commit message: the caller's text, a blank line, then
// the trailers.
func (c CommitSpec) message() []byte {
	var b strings.Builder
	b.WriteString(strings.TrimRight(c.Message, " \t\r\n"))
	b.WriteString("\n\n")
	fmt.Fprintf(&b, "%s: %s\n", TrailerRun, c.Run)
	fmt.Fprintf(&b, "%s: %s\n", TrailerStage, c.Stage)
	fmt.Fprintf(&b, "%s: %s\n", TrailerEffect, c.EffectID)
	fmt.Fprintf(&b, "%s: %s\n", TrailerJournal, c.Journal)
	return []byte(b.String())
}

// requireLinked refuses dir unless it is a linked worktree, never the main
// working tree: the harness must not commit, reset or clean the user's own
// checkout, whatever path it is handed.
func requireLinked(ctx context.Context, dir string) error {
	out, err := call{dir: dir}.run(ctx, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir")
	if err != nil {
		return notRepo(dir, err)
	}
	paths := splitLines(out)
	if len(paths) != 2 {
		return fmt.Errorf("gitws: unexpected output from git rev-parse in %s: %q", dir, out)
	}
	if samePath(paths[0], paths[1]) {
		return fmt.Errorf("gitws: %s is the main working tree of its repository, not a jackstay worktree; refusing to change it", dir)
	}
	return nil
}

// committerEnv is the environment that makes git record jackstay as the
// committer, with the email of the user's own identity. The author is left to
// git, which takes it from the user's config.
func committerEnv(ctx context.Context, dir string) ([]string, error) {
	out, err := call{dir: dir}.run(ctx, "var", "GIT_COMMITTER_IDENT")
	if err != nil {
		return nil, err
	}
	ident := oneLine(out) // Name <email> 1700000000 +0000
	open, end := strings.LastIndex(ident, "<"), strings.LastIndex(ident, ">")
	if open < 0 || end < open {
		return nil, fmt.Errorf("gitws: cannot read an email from git identity %q", ident)
	}
	return []string{"GIT_COMMITTER_NAME=" + committerName, "GIT_COMMITTER_EMAIL=" + ident[open+1:end]}, nil
}

// Commit is the stage-boundary commit effect. It is safe to run again after a
// crash, because it reconciles before it acts:
//
//  1. If a commit in InputCommit..HEAD carries the trailers Jackstay-Effect:
//     <EffectID> and Jackstay-Run: <Run>, that commit is the effect's result:
//     it is returned with reconciled true and nothing is staged or committed.
//  2. If HEAD is detached, is not on c.Branch (when set), or does not descend
//     from InputCommit, it returns ErrDiverged and changes nothing.
//  3. Otherwise everything in the worktree is staged (`git add -A`). If nothing
//     is staged it returns HEAD with empty true. If something is, it commits it
//     with Message and the four trailers, the user as author and jackstay as
//     committer, and returns the new commit.
//
// Hooks and signing are off. A failure caused by index.lock wraps ErrRetryable
// and nothing is removed.
func Commit(ctx context.Context, c CommitSpec) (sha string, empty bool, reconciled bool, err error) {
	if err := c.validate(); err != nil {
		return "", false, false, err
	}
	if err := requireLinked(ctx, c.Worktree); err != nil {
		return "", false, false, err
	}
	g := call{dir: c.Worktree}

	found, err := findEffectCommit(ctx, c)
	if err != nil {
		return "", false, false, err
	}
	if found != "" {
		return found, false, true, nil
	}

	if err := checkNotDiverged(ctx, c); err != nil {
		return "", false, false, err
	}

	if _, err := g.run(ctx, "add", "-A"); err != nil {
		return "", false, false, err
	}
	_, err = g.run(ctx, "diff", "--cached", "--quiet")
	switch {
	case err == nil: // nothing staged
		head, err := g.run(ctx, "rev-parse", "HEAD")
		if err != nil {
			return "", false, false, err
		}
		return oneLine(head), true, false, nil
	case exitCode(err) != 1: // 1 means there are staged changes
		return "", false, false, err
	}

	env, err := committerEnv(ctx, c.Worktree)
	if err != nil {
		return "", false, false, err
	}
	committer := call{dir: c.Worktree, env: env, stdin: c.message()}
	if _, err := committer.run(ctx, "commit", "--no-verify", "--cleanup=verbatim", "-F", "-"); err != nil {
		return "", false, false, err
	}
	head, err := g.run(ctx, "rev-parse", "HEAD")
	if err != nil {
		return "", false, false, err
	}
	return oneLine(head), false, false, nil
}

// findEffectCommit looks in InputCommit..HEAD for the commit that carries this
// effect's trailers. --grep only narrows the search; each candidate's trailers
// are then read the way git reads them and compared exactly, so "a.1" never
// matches "a.10" and a mention in the message body never counts.
func findEffectCommit(ctx context.Context, c CommitSpec) (string, error) {
	out, err := call{dir: c.Worktree}.run(ctx, "log", "--format=%H", "--fixed-strings",
		"--grep="+TrailerEffect+": "+c.EffectID, c.InputCommit+"..HEAD", "--")
	if err != nil {
		return "", err
	}
	for _, sha := range splitLines(out) {
		tr, err := Trailers(ctx, c.Worktree, sha)
		if err != nil {
			return "", err
		}
		if tr[TrailerEffect] == c.EffectID && tr[TrailerRun] == c.Run {
			return sha, nil
		}
	}
	return "", nil
}

// checkNotDiverged returns ErrDiverged unless HEAD is on the run branch and
// descends from the stage's starting commit.
func checkNotDiverged(ctx context.Context, c CommitSpec) error {
	out, err := call{dir: c.Worktree}.run(ctx, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		if exitCode(err) == 1 {
			return fmt.Errorf("%w: HEAD is detached", ErrDiverged)
		}
		return err
	}
	if ref := oneLine(out); c.Branch != "" && ref != "refs/heads/"+c.Branch {
		return fmt.Errorf("%w: HEAD is on %s, not on the run branch %s", ErrDiverged, ref, c.Branch)
	}
	descends, err := isAncestor(ctx, c.Worktree, c.InputCommit, "HEAD")
	if err != nil {
		return err
	}
	if !descends {
		return fmt.Errorf("%w: HEAD does not descend from %s", ErrDiverged, c.InputCommit)
	}
	return nil
}

// Trailers returns the trailers of commit sha in repo, as git parses them
// (the last paragraph of the message, folded lines unfolded), keyed as
// written. If a key repeats, the last value wins.
func Trailers(ctx context.Context, repo, sha string) (map[string]string, error) {
	if sha == "" || strings.HasPrefix(sha, "-") {
		return nil, fmt.Errorf("gitws: invalid commit %q", sha)
	}
	out, err := call{dir: repo}.run(ctx, "log", "-1", "--format=%(trailers:only,unfold)", sha, "--")
	if err != nil {
		return nil, err
	}
	res := map[string]string{}
	for _, line := range splitLines(out) {
		if key, val, ok := strings.Cut(line, ":"); ok {
			res[strings.TrimSpace(key)] = strings.TrimSpace(val)
		}
	}
	return res, nil
}

// SnapshotFailed saves the whole state of a failed attempt's worktree, staged,
// unstaged and untracked files alike (ignored files excepted), as a commit on
// top of HEAD that no branch points at, and keeps it alive with the ref
// refs/jackstay/<run>/failed/<attempt>. It uses a temporary index, so the
// worktree, its index and its branch are not disturbed. It returns the
// snapshot's SHA.
//
// It is safe to repeat: if the ref already exists its commit is returned and
// nothing is rewritten, so a snapshot taken before a crash is never replaced
// by one of the clean tree that follows ResetHard.
func SnapshotFailed(ctx context.Context, worktree, run, attempt string) (sha string, err error) {
	if err := checkRefComponent("run", run); err != nil {
		return "", err
	}
	if err := checkRefComponent("attempt", attempt); err != nil {
		return "", err
	}
	ref := "refs/jackstay/" + run + "/failed/" + attempt
	g := call{dir: worktree}
	out, err := g.run(ctx, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err == nil {
		return oneLine(out), nil
	}
	if exitCode(err) != 1 {
		return "", notRepo(worktree, err)
	}

	tmp, err := os.MkdirTemp("", "jackstay-snapshot-")
	if err != nil {
		return "", fmt.Errorf("gitws: snapshot: %w", err)
	}
	defer os.RemoveAll(tmp)
	scratch := call{dir: worktree, env: []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}}
	if _, err := scratch.run(ctx, "read-tree", "HEAD"); err != nil {
		return "", err
	}
	if _, err := scratch.run(ctx, "add", "-A"); err != nil {
		return "", err
	}
	tree, err := scratch.run(ctx, "write-tree")
	if err != nil {
		return "", err
	}

	env, err := committerEnv(ctx, worktree)
	if err != nil {
		return "", err
	}
	msg := fmt.Sprintf("jackstay: snapshot of failed attempt %s\n\n%s: %s\n", attempt, TrailerRun, run)
	committer := call{dir: worktree, env: env, stdin: []byte(msg)}
	out, err = committer.run(ctx, "commit-tree", oneLine(tree), "-p", "HEAD", "-F", "-")
	if err != nil {
		return "", err
	}
	sha = oneLine(out)
	// The empty old value makes this create-only.
	if _, err := g.run(ctx, "update-ref", ref, sha, ""); err != nil {
		return "", err
	}
	return sha, nil
}

// ResetHard puts the worktree back at commit sha for `retry --fresh`: the
// branch moves to sha, tracked files are restored, and untracked files are
// removed. Files git ignores (build caches, say) are left alone. Take a
// SnapshotFailed first; the removed files live on in it. It refuses the main
// working tree of a repository, which is the user's checkout.
func ResetHard(ctx context.Context, worktree, sha string) error {
	if sha == "" || strings.HasPrefix(sha, "-") {
		return fmt.Errorf("gitws: invalid commit %q", sha)
	}
	if err := requireLinked(ctx, worktree); err != nil {
		return err
	}
	g := call{dir: worktree}
	if _, err := g.run(ctx, "reset", "--hard", "--quiet", sha, "--"); err != nil {
		return err
	}
	// :/ is the whole tree, whichever subdirectory worktree names.
	_, err := g.run(ctx, "clean", "--force", "-d", "--quiet", "--", ":/")
	return err
}
