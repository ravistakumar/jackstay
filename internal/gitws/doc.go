// Package gitws is jackstay's git workspace: the worktree and branch each run
// works in, the commits the harness makes at stage boundaries, and the diffs a
// gate shows. It follows the rules in appendix K of docs/design.md and shells
// out to the git binary, which must be 2.40 or later (CheckVersion): 2.40 is
// the first with GIT_ATTR_SOURCE, and `git merge-tree --write-tree` needs 2.38.
//
// jackstay never touches the user's checkout, index or current branch. Every
// run gets its own linked worktree, and the functions that change files
// (Commit, ResetHard) refuse the main working tree of a repository.
//
// The agent can write inside its worktree, including the .git file that says
// which repository and administrative directory git uses there, the worktree's
// own config, which can name the work tree, and the administrative directory
// itself, whose gitdir file registers the worktree's path (with ".." and
// symbolic links, if it likes). So nothing read from there is allowed to choose
// a path or a repository. Commit, ResetHard and SnapshotFailed take the user's
// repository (CommitSpec.Repo, or the repo argument) and work in the caller's
// worktree path, resolved. They refuse the main working tree, find the one
// administrative directory of the repository registered for that path (none,
// or several, is ErrDiverged), return ErrDiverged if the worktree's .git file
// or the directory's commondir file no longer point back at what git
// registered, and run every command with GIT_DIR, GIT_COMMON_DIR and
// GIT_WORK_TREE set to the registered values. They also return ErrDiverged
// unless HEAD is the run's branch. The commit reconcile trusts only commits
// that jackstay made and whose trailers match the effect, run, stage and
// journal hash: a trailer the agent can copy from the preamble is not enough.
//
// Each side effect is written to be repeated safely after a crash, so it first
// looks at git to see whether its work is already done, and only then acts:
//
//   - EnsureWorktree asks `git worktree list` whether the worktree exists, and
//     finishes a half-made one.
//   - Commit looks in InputCommit..HEAD for the commit jackstay made for the
//     effect, identified by its trailers.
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
// The package depends on nothing but the standard library and on no other
// part of jackstay.
package gitws
