// Package gitws is jackstay's git workspace: the worktree and branch each run
// works in, the commits the harness makes at stage boundaries, and the diffs a
// gate shows. It follows the rules in appendix K of docs/design.md and shells
// out to the git binary (2.38 or later, for `git merge-tree --write-tree`).
//
// jackstay never touches the user's checkout, index or current branch. Every
// run gets its own linked worktree, and the functions that change files
// (Commit, ResetHard) refuse the main working tree of a repository.
//
// Each side effect is written to be repeated safely after a crash, so it first
// looks at git to see whether its work is already done, and only then acts:
//
//   - EnsureWorktree asks `git worktree list` whether the worktree exists, and
//     finishes a half-made one.
//   - Commit looks for a commit in InputCommit..HEAD whose Jackstay-Effect
//     trailer names the effect.
//   - SnapshotFailed returns the snapshot ref if it already exists.
//
// GateMaterial computes what a gate shows: the numstat, the patch whose digest
// an approval is bound to, and how far the base branch has moved.
//
// Every git command the package runs goes through one runner. It sets
// GIT_TERMINAL_PROMPT=0, turns hooks, commit signing and automatic gc off with
// -c overrides, and keeps the user's global git config, which is where the
// author identity comes from. A failure whose stderr mentions index.lock wraps
// ErrRetryable: the lock is probably held by a git child of a killed daemon
// that is still finishing, so the caller waits and reconciles again. The lock
// is never deleted.
//
// The package depends on nothing but the standard library and on no other
// part of jackstay.
package gitws
