// Package gitws is jackstay's git workspace: the worktree and branch each run
// works in, the commits the harness makes at stage boundaries, and the diffs a
// gate shows. It follows the rules in appendix K of docs/design.md and shells
// out to the git binary, which must be 2.40 or later (CheckVersion): 2.40 is
// the first with GIT_ATTR_SOURCE, and `git merge-tree --write-tree` needs 2.38.
//
// jackstay never touches the user's checkout, index or current branch. Every
// run gets its own linked worktree, and the functions that work in one
// (Commit, ResetHard, SnapshotFailed) refuse the main working tree of a
// repository.
//
// The agent can write anything in its worktree and in the administrative
// directory git keeps for it, <common>/worktrees/<id>: the worktree's .git
// file, the registered path (gitdir), commondir, HEAD, the index,
// config.worktree and logs, or symbolic links in place of any of them. It
// cannot write <common> itself or <common>/worktrees. Commit, ResetHard and
// SnapshotFailed take the user's repository (CommitSpec.Repo, or the repo
// argument) and the worktree path from their caller, and:
//
//   - refuse the main working tree, find the one administrative directory of
//     the repository registered for the resolved path (none, or several, is
//     ErrDiverged), and return ErrDiverged if the worktree's .git file or the
//     directory's commondir no longer point back at what git registered. These
//     files, and the agent's HEAD below, are compared with paths and names the
//     harness already has; none of them is used as a path.
//   - read the agent's HEAD once, only if it is a regular file, and return
//     ErrDiverged unless it names the run's branch.
//   - run git with GIT_DIR set to a private directory the harness makes for
//     the one operation in the temp dir its caller names, the daemon's
//     <home>/tmp/git (never the OS temp dir, which agents may write)
//     (commondir naming the repository,
//     HEAD on the run branch, a private index) and GIT_WORK_TREE set to the
//     resolved caller path. These commands never see the agent's
//     administrative directory, so they neither read nor write anything there:
//     not the index, COMMIT_EDITMSG, logs/HEAD or ORIG_HEAD, and not
//     config.worktree. No git command reads the administrative directories:
//     the harness reads the registrations under <common>/worktrees itself,
//     without blocking and without following links.
//   - change only refs/heads/<run branch>, with `update-ref <new> <old>` (a
//     branch that moved meanwhile is ErrDiverged), and refs/jackstay/<run>/...,
//     plus objects. Commits are made with commit-tree, never through HEAD.
//   - write one file in the administrative directory: the agent's index, after
//     Commit and ResetHard, replaced by a rename so that a symbolic link there
//     is replaced and not followed.
//
// Inside the work tree, git's own rules about symbolic links apply to the
// files it writes. The repository's config and the user's global config are
// trusted: a filter they define still runs on `git add`, which is why the
// agent's sandbox must not be able to write <common>. Harness commits carry
// the identity git gives in the user's repository: the user as author, jackstay
// with the user's email as committer. The commit reconcile
// trusts only commits that jackstay made and whose trailers match the effect,
// run, stage and journal hash: a trailer the agent can copy from the preamble
// is not enough.
//
// Each side effect is written to be repeated safely after a crash, so it first
// looks at git to see whether its work is already done, and only then acts:
//
//   - EnsureWorktree reads the repository's worktree registrations to see
//     whether the worktree exists, and finishes a half-made one.
//   - Commit looks from InputCommit up to the run branch's tip for the commit
//     jackstay made for the effect, identified by its trailers.
//   - SnapshotFailed returns the snapshot ref if it already exists.
//
// GateMaterial computes what a gate shows: the numstat, the patch whose digest
// an approval is bound to, and how far the base branch has moved. It is meant
// to be run on the user's repository, with every setting that could change the
// patch's bytes, and every attribute the run could commit, pinned.
//
// Every git command the package runs goes through one runner. It sets
// GIT_TERMINAL_PROMPT=0, turns hooks, commit signing, automatic gc and
// core.fsmonitor off with -c overrides, and keeps the user's global git
// config, which is where the author identity comes from. A failure that is
// git's "Unable to create '...index.lock': File exists" wraps ErrRetryable: the
// lock is probably held by a git child of a killed daemon that is still
// finishing, so the caller waits and reconciles again, a bounded number of
// times (a file name with a newline in it can imitate git's line). The lock is
// never deleted.
//
// Precondition: the caller runs Commit, ResetHard, SnapshotFailed and
// RemoveWorktree on a run's worktree only after the agent's whole process tree
// has exited (its child.lock is free). The package refuses what it can see,
// but git, like any program, checks a path with lstat and then opens it; a
// process of the agent that is still running can swap a file or directory in
// the worktree for a symbolic link in between, and make `add -A` read, or
// `read-tree -u` and `clean` write or delete, outside the worktree. Only
// stopping the agent first closes that window. A sibling run's agent may still
// be running; what it can do to this run's git is bounded by the caller's
// context (see requireQuietRegistrations).
//
// The package depends on nothing but the standard library and on no other
// part of jackstay.
package gitws
