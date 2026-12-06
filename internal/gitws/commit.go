package gitws

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ErrDiverged means the workspace is not where the harness left it: HEAD is
// detached, is on some other branch than the run's, or no longer descends from
// the commit the stage started at. The stage fails with workspace_diverged.
var ErrDiverged = errors.New("gitws: workspace diverged")

// The trailers on every harness commit, in the order they are written.
const (
	TrailerRun     = "Jackstay-Run"
	TrailerStage   = "Jackstay-Stage"
	TrailerEffect  = "Jackstay-Effect"
	TrailerJournal = "Jackstay-Journal"
)

// afterReconcile is a test seam: it runs once Commit has searched for the
// effect's commit and found none, before anything is staged. Tests use it to
// play a git child of a killed daemon finishing its commit at that moment.
var afterReconcile func()

// afterBranchCheck is a test seam: it runs right after the agent's HEAD was
// found on the run branch.
var afterBranchCheck func()

// CommitterName is who the committer is on harness commits; the commit
// reconcile and jackstay verify both require it. The author stays the user.
const CommitterName = "jackstay"

// CommitSpec describes one harness commit at a stage boundary.
type CommitSpec struct {
	// Repo is the user's repository, the one that registered Worktree. It is
	// never read from the worktree, whose .git file the agent can rewrite.
	Repo string
	// Worktree is the run's worktree, an absolute path. It must be a linked
	// worktree registered in Repo: Commit refuses to touch the main working
	// tree, which is the user's checkout, and any directory git has no single
	// registration for.
	Worktree string
	// Message is the commit's subject and body. The trailers are added after it.
	Message string
	// InputCommit is the commit the stage started at. The run branch's tip must
	// be it, or descend from it through this effect's own commit; the search
	// for an already-made commit covers InputCommit up to that tip.
	InputCommit string
	// EffectID is the idempotency key, written as Jackstay-Effect.
	EffectID string
	// Run and Stage are written as Jackstay-Run and Jackstay-Stage.
	Run, Stage string
	// Journals are the hashes of every effect.requested record for this effect,
	// oldest first (an effect that failed retryably is requested again, with a
	// new hash). The new commit's Jackstay-Journal trailer is the last one, and
	// a commit made under any of them counts as this effect's commit. The agent
	// cannot know them: the record is written after the child exits.
	Journals []string
	// Branch is the run branch, without refs/heads/. It is required: the agent
	// can check out another branch in its worktree, so the harness checks that
	// HEAD is this branch before it stages or commits anything.
	Branch string
	// TempDir is where the private GIT_DIR is made: an absolute path the
	// agent cannot write, the daemon's <home>/tmp/git (PrivateTempDir).
	TempDir string
}

// validate rejects a spec whose values could not round-trip through a trailer.
func (c CommitSpec) validate() error {
	if c.Repo == "" {
		return errors.New("gitws: commit: no repository")
	}
	if c.Worktree == "" {
		return errors.New("gitws: commit: no worktree")
	}
	if strings.TrimSpace(c.Message) == "" {
		return errors.New("gitws: commit: empty message")
	}
	if c.InputCommit == "" || strings.HasPrefix(c.InputCommit, "-") {
		return fmt.Errorf("gitws: commit: invalid input commit %q", c.InputCommit)
	}
	if c.Branch == "" || strings.HasPrefix(c.Branch, "-") {
		return fmt.Errorf("gitws: commit: invalid run branch %q", c.Branch)
	}
	vals := []struct{ name, val string }{
		{"effect ID", c.EffectID}, {"run", c.Run}, {"stage", c.Stage},
	}
	for _, j := range c.Journals {
		vals = append(vals, struct{ name, val string }{"journal", j})
	}
	if len(c.Journals) == 0 {
		return errors.New("gitws: commit: no journal hash")
	}
	for _, f := range vals {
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
	fmt.Fprintf(&b, "%s: %s\n", TrailerJournal, c.Journals[len(c.Journals)-1])
	return []byte(b.String())
}

// harnessIdentity is the environment that sets a harness commit's identity:
// the author is the user's identity and the committer is jackstay with the
// user's committer email, both as git resolves them in repo, the user's
// repository (`git var`, which reads config and the environment and runs
// nothing). Harness git itself runs under a private GIT_DIR in the data dir,
// which an includeIf "gitdir:" pattern for the user's repository does not
// match, so the identity is looked up where it does: a pattern naming the
// repository's directory, or a tree above it, matches both the user's .git and
// the worktree's admin dir under it, and so gives what plain `git commit` in
// the worktree would.
func harnessIdentity(ctx context.Context, repo string) ([]string, error) {
	g := call{dir: repo}
	var idents [2][2]string
	for i, v := range []string{"GIT_AUTHOR_IDENT", "GIT_COMMITTER_IDENT"} {
		out, err := g.run(ctx, "var", v)
		if err != nil {
			return nil, err
		}
		ident := oneLine(out) // Name <email> 1700000000 +0000
		open, end := strings.LastIndex(ident, "<"), strings.LastIndex(ident, ">")
		if open < 0 || end < open {
			return nil, fmt.Errorf("gitws: cannot read a name and email from git identity %q", ident)
		}
		idents[i] = [2]string{strings.TrimSpace(ident[:open]), ident[open+1 : end]}
	}
	return []string{
		"GIT_AUTHOR_NAME=" + idents[0][0], "GIT_AUTHOR_EMAIL=" + idents[0][1],
		"GIT_COMMITTER_NAME=" + CommitterName, "GIT_COMMITTER_EMAIL=" + idents[1][1],
	}, nil
}

// Commit is the stage-boundary commit effect. It is safe to run again after a
// crash, because it checks before it acts:
//
//  0. It binds c.Worktree to c.Repo (see bindWorktree): the main working tree
//     is refused, exactly one admin dir of c.Repo must be registered for the
//     path, git must list it, and the worktree's .git file and the admin dir's
//     commondir must point back at what git registered, or ErrDiverged is
//     returned and nothing is run in the worktree.
//  1. The agent's HEAD must name c.Branch (it is read once, as a regular file,
//     and only compared), or ErrDiverged. While the agent's index.lock exists
//     the result wraps ErrRetryable.
//  2. old is the tip of refs/heads/<c.Branch>. If it does not descend from
//     InputCommit, ErrDiverged, and nothing changes. This comes first, so a
//     lost branch is never reported as a finished commit.
//  3. If a commit in InputCommit..old was made by jackstay and carries the
//     trailers Jackstay-Run, Jackstay-Stage and Jackstay-Effect equal to the
//     spec's and a Jackstay-Journal that is one of c.Journals, that commit is
//     the effect's result: it is returned with reconciled true. A commit that
//     merely copies some of those trailers (the agent can commit with any
//     message) does not count. If there is none and old is not InputCommit,
//     ErrDiverged: the harness is the only committer, so a commit anyone
//     else made after the stage started is refused rather than built on.
//  4. Otherwise, in a private GIT_DIR made in c.TempDir (see privateGit),
//     old's tree is read into a private index and everything in the worktree
//     is staged over it
//     (`add -A`). If the tree is old's tree, nothing changed: it looks for the
//     effect's commit once more (a git child of a killed daemon may have just
//     made it) and, finding none, returns old with empty true. Otherwise it
//     makes the commit with `commit-tree` (Message and the four trailers;
//     the author and committer email as git resolves them in c.Repo, the
//     committer name jackstay; see harnessIdentity; parent old) and moves the
//     branch with `update-ref refs/heads/<c.Branch> <new> <old>`. If the
//     branch moved meanwhile, the effect's commit is looked for again and
//     returned if found; otherwise ErrDiverged.
//  5. The agent's index is replaced, by a rename, with the private index, so
//     the agent's `git status` is clean against the new commit.
//
// Harness git never runs with the agent's admin dir as GIT_DIR, so no file the
// agent planted there (a symbolic link in place of index, COMMIT_EDITMSG or
// logs/HEAD, or a config.worktree) is read or written by it, and the agent's
// HEAD, even if rewritten after step 1, is not what moves: refs/heads/<Branch>
// is named explicitly. Hooks and signing are off.
//
// Config that applies only through an includeIf "gitdir:" pattern (or
// "onbranch:") is matched against the private GIT_DIR, which no such pattern
// names, so it is not applied to the harness's staging: a filter,
// core.autocrlf or core.excludesFile set only in such an included file is not
// in effect for `add -A`. The identity is the exception: it is looked up in
// c.Repo, where those patterns match.
func Commit(ctx context.Context, c CommitSpec) (sha string, empty bool, reconciled bool, err error) {
	if err := c.validate(); err != nil {
		return "", false, false, err
	}
	b, err := bindWorktree(ctx, c.Repo, c.Worktree)
	if err != nil {
		return "", false, false, err
	}
	if err := b.requireOnBranch(c.Branch); err != nil {
		return "", false, false, err
	}
	if err := b.requireIndexUnlocked(); err != nil {
		return "", false, false, err
	}
	g, err := b.openPrivate(c.TempDir, c.Branch)
	if err != nil {
		return "", false, false, err
	}
	defer g.close()
	old, err := g.tip(ctx, c.Branch)
	if err != nil {
		return "", false, false, err
	}
	if afterBranchCheck != nil {
		afterBranchCheck()
	}
	descends, err := isAncestor(ctx, g.call, c.InputCommit, old)
	if err != nil {
		return "", false, false, err
	}
	if !descends {
		return "", false, false, fmt.Errorf("%w: the run branch %s does not descend from %s", ErrDiverged, c.Branch, c.InputCommit)
	}

	found, err := findEffectCommit(ctx, g.call, c, old)
	if err != nil {
		return "", false, false, err
	}
	if found != "" {
		return found, false, true, nil
	}
	if old != c.InputCommit {
		// The harness is the only committer, and the branch moved after the
		// stage started without this effect's commit on it.
		return "", false, false, fmt.Errorf("%w: the run branch %s moved from %s to %s, and not by the harness", ErrDiverged, c.Branch, c.InputCommit, old)
	}
	if afterReconcile != nil {
		afterReconcile()
	}

	tree, err := g.stage(ctx, old)
	if err != nil {
		return "", false, false, err
	}
	oldTree, err := g.treeOf(ctx, old)
	if err != nil {
		return "", false, false, err
	}
	if tree == oldTree { // nothing to commit
		found, err := findRacingCommit(ctx, g, c, old)
		if err != nil || found != "" {
			return found, false, found != "", err
		}
		return old, true, false, nil
	}

	sha, err = g.commitTree(ctx, tree, old, c.message())
	if err != nil {
		return "", false, false, err
	}
	if err := g.moveBranch(ctx, c.Branch, sha, old, "jackstay: commit "+c.EffectID); err != nil {
		if errors.Is(err, ErrDiverged) {
			if found, ferr := findRacingCommit(ctx, g, c, old); ferr == nil && found != "" {
				return found, false, true, nil
			}
		}
		return "", false, false, err
	}
	if err := b.installIndex(g.index()); err != nil {
		return "", false, false, err
	}
	return sha, false, false, nil
}

// findRacingCommit is the second look for the effect's commit, made when the
// harness is about to report an empty commit or has lost the race to move the
// branch. If the branch is still at old it returns "". If it has moved, it
// returns the effect's commit in InputCommit..<new tip>, or ErrDiverged when
// there is none.
func findRacingCommit(ctx context.Context, g privateGit, c CommitSpec, old string) (string, error) {
	now, err := g.tip(ctx, c.Branch)
	if err != nil {
		return "", err
	}
	if now == old {
		return "", nil
	}
	found, err := findEffectCommit(ctx, g.call, c, now)
	if err != nil || found != "" {
		return found, err
	}
	return "", fmt.Errorf("%w: the run branch %s moved from %s to %s during the commit", ErrDiverged, c.Branch, old, now)
}

// findEffectCommit looks in InputCommit..tip for the commit this effect made:
// committed by jackstay, with this run, stage and effect, and a journal hash
// from the request list. --grep only narrows the search; each candidate's
// trailers are then read the way git reads them and compared exactly, so "a.1"
// never matches "a.10" and a mention in the message body never counts.
func findEffectCommit(ctx context.Context, g call, c CommitSpec, tip string) (string, error) {
	out, err := g.run(ctx, "log", "--format=%H%x00%cn", "--fixed-strings",
		"--grep="+TrailerEffect+": "+c.EffectID, c.InputCommit+".."+tip, "--")
	if err != nil {
		return "", err
	}
	for _, line := range splitLines(out) {
		sha, committer, _ := strings.Cut(line, "\x00")
		if committer != CommitterName {
			continue
		}
		tr, err := trailers(ctx, g, sha)
		if err != nil {
			return "", err
		}
		if tr[TrailerRun] == c.Run && tr[TrailerStage] == c.Stage && tr[TrailerEffect] == c.EffectID &&
			slices.Contains(c.Journals, tr[TrailerJournal]) {
			return sha, nil
		}
	}
	return "", nil
}

// Trailers returns the trailers of commit sha in repo, as git parses them
// (the last paragraph of the message, folded lines unfolded), keyed as
// written. If a key repeats, the last value wins.
func Trailers(ctx context.Context, repo, sha string) (map[string]string, error) {
	return trailers(ctx, call{dir: repo}, sha)
}

// trailers is Trailers as g sees the repository.
func trailers(ctx context.Context, g call, sha string) (map[string]string, error) {
	if sha == "" || strings.HasPrefix(sha, "-") {
		return nil, fmt.Errorf("gitws: invalid commit %q", sha)
	}
	out, err := g.run(ctx, "log", "-1", "--format=%(trailers:only,unfold)", sha, "--")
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
// top of the run branch's tip that no branch points at, and keeps it alive with
// the ref refs/jackstay/<run>/failed/<attempt>. It returns the snapshot's SHA.
//
// The worktree is bound to repo as Commit binds it (see there), and the
// agent's HEAD must name branch, or ErrDiverged. The tree is built in a private
// GIT_DIR with a private index (read-tree of the branch tip, `add -A`,
// write-tree, commit-tree), so the worktree, the agent's index and HEAD, and
// the branch are not disturbed, and nothing in the agent's admin dir is read
// or written. The ref is created in repo, create-only.
//
// It is safe to repeat: if the ref already exists its commit is returned and
// nothing is rewritten, so a snapshot taken before a crash is never replaced
// by one of the clean tree that follows ResetHard. tmp is where the private
// GIT_DIR is made, as CommitSpec.TempDir.
func SnapshotFailed(ctx context.Context, tmp, repo, worktree, branch, run, attempt string) (sha string, err error) {
	if err := checkRefComponent("run", run); err != nil {
		return "", err
	}
	if err := checkRefComponent("attempt", attempt); err != nil {
		return "", err
	}
	b, err := bindWorktree(ctx, repo, worktree)
	if err != nil {
		return "", err
	}
	if err := b.requireOnBranch(branch); err != nil {
		return "", err
	}
	g, err := b.openPrivate(tmp, branch)
	if err != nil {
		return "", err
	}
	defer g.close()
	old, err := g.tip(ctx, branch)
	if err != nil {
		return "", err
	}
	if afterBranchCheck != nil {
		afterBranchCheck()
	}
	ref := "refs/jackstay/" + run + "/failed/" + attempt
	out, err := g.run(ctx, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err == nil {
		return oneLine(out), nil
	}
	if exitCode(err) != 1 {
		return "", notRepo(worktree, err)
	}

	tree, err := g.stage(ctx, old)
	if err != nil {
		return "", err
	}
	msg := fmt.Sprintf("jackstay: snapshot of failed attempt %s\n\n%s: %s\n", attempt, TrailerRun, run)
	sha, err = g.commitTree(ctx, tree, old, []byte(msg))
	if err != nil {
		return "", err
	}
	// The empty old value makes this create-only.
	if _, err := g.run(ctx, "update-ref", "--no-deref", ref, sha, ""); err != nil {
		return "", err
	}
	return sha, nil
}

// ResetHard puts the worktree back at commit sha for `retry --fresh`: the
// branch moves to sha, tracked files are restored, and untracked files are
// removed. Files git ignores (build caches, say) are left alone. Take a
// SnapshotFailed first; the removed files live on in it.
//
// The worktree is bound to repo as Commit binds it: the main working tree, a
// path that is not a registered linked worktree of repo (a subdirectory
// included, which is ErrDiverged) and rewritten links are refused, and the
// agent's HEAD must name branch, or ErrDiverged. While the agent's index.lock
// exists the result wraps ErrRetryable.
//
// In a private GIT_DIR it reads the branch tip old into a private index, runs
// `read-tree -u --reset <sha>` (which updates the work tree), moves the branch
// with `update-ref refs/heads/<branch> <sha> <old>` (ErrDiverged if it moved
// meanwhile), runs `clean`, and gives the agent the resulting index by a
// rename. Nothing in the agent's admin dir is written but that index, and the
// agent's HEAD is not what moves. tmp is where the private GIT_DIR is made,
// as CommitSpec.TempDir.
func ResetHard(ctx context.Context, tmp, repo, worktree, branch, sha string) error {
	if sha == "" || strings.HasPrefix(sha, "-") {
		return fmt.Errorf("gitws: invalid commit %q", sha)
	}
	b, err := bindWorktree(ctx, repo, worktree)
	if err != nil {
		return err
	}
	if err := b.requireOnBranch(branch); err != nil {
		return err
	}
	if err := b.requireIndexUnlocked(); err != nil {
		return err
	}
	g, err := b.openPrivate(tmp, branch)
	if err != nil {
		return err
	}
	defer g.close()
	old, err := g.tip(ctx, branch)
	if err != nil {
		return err
	}
	out, err := g.run(ctx, "rev-parse", "--verify", sha+"^{commit}")
	if err != nil {
		return err
	}
	target := oneLine(out)
	if afterBranchCheck != nil {
		afterBranchCheck()
	}
	// The private index starts as old's tree, so files tracked there and not
	// in target are removed by the reset, ignored or not, as reset --hard does.
	if _, err := g.run(ctx, "read-tree", old); err != nil {
		return err
	}
	if _, err := g.run(ctx, "read-tree", "-u", "--reset", target); err != nil {
		return err
	}
	if err := g.moveBranch(ctx, branch, target, old, "jackstay: reset to "+target); err != nil {
		return err
	}
	// :/ is the whole work tree.
	if _, err := g.run(ctx, "clean", "--force", "-d", "--quiet", "--", ":/"); err != nil {
		return err
	}
	return b.installIndex(g.index())
}
