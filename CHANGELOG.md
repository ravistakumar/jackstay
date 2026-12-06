# Changelog

All notable changes to jackstay are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/). jackstay has no
release yet; versions will follow [Semantic Versioning](https://semver.org/)
once it does, and the journal format is versioned on its own
([docs/journal-format.md](docs/journal-format.md)).

## [Unreleased]

### M2: agents inside the harness (in progress)

- The CLI shows an attempt whose agent exited but where a process it
  started still holds the attempt open (`status`, `show`, `attach`, and
  `waiting_on_child_lock` in `--json`), with the `lsof` command that finds
  that process.
- A failure to clean the daemon's private git directory at start is logged
  and no longer stops the daemon.

### M1: the durable core

- Hash-chained journal (`<sha256> <json>` lines) with a global ledger, one
  journal per run, anchors, seals, torn-tail repair and a content-addressed
  blob store. Format v1 is documented in
  [docs/journal-format.md](docs/journal-format.md).
- Event-sourced engine with one actor per run, command de-duplication and
  timers derived from journaled timestamps.
- Detached shims that keep a step running while the daemon is down, and a
  supervisor that reattaches by offset after a restart.
- One git worktree and branch per run; harness commits with `Jackstay-Run`,
  `Jackstay-Stage`, `Jackstay-Effect` and `Jackstay-Journal` trailers; gate
  approvals bound to the exact head and patch digest that were shown.
- A file-only command mailbox; the daemon starts on demand, and fails
  closed on any journal write failure.
- CLI: `run`, `status`, `attach`, `gates`, `approve`, `reject`, `decide`,
  `show`, `diff`, `log`, `verify`, `cancel`, `retry`, `up`, `down`.
- `jackstay verify`: six checks from the frame hashes to the commit
  trailers.
- Crash suite that kills the daemon at every registered failpoint and
  checks that the run converges; a seeded random-kill soak; the
  [crash demo](examples/crash-demo/README.md).

### M0: scaffold

- Module, Apache-2.0 license, design document and CI.
