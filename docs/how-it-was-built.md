# How this was built

jackstay is Ravi Subedi's idea: work done by coding agents should survive a
crash and leave a record anyone can check. The decisions that shaped it:

- **The journal is the only source of truth.** It is both the state a run
  resumes from and the audit log of what happened.
- **Each step runs outside the daemon,** and its output goes to files, so it
  keeps going when the daemon dies and the daemon catches up later.
- **Fail closed.** If the journal cannot be written, the daemon stops instead
  of carrying on without a record.

How it is built and tested:

- **Design first.** [docs/design.md](design.md) is in the repository's
  first commit, before the journal, the daemon or the engine existed, and it
  marks what is built and what is still a plan.
- **A failing test before each change,** and no weakened check, skipped test
  or raised timeout to make a failure go away ([AGENTS.md](../AGENTS.md)).
- **Every crash path has a named crash point and a test.** The crash suite
  kills the daemon at each one and fails if a point has no test or was never
  reached; a seeded soak kills it at random. Both check that each step ran
  once and that the journal verifies.
- **Standard library only,** so there is no dependency to audit.

What this does not show is long use:
[Status and roadmap](status.md) says what has only run in a short
smoke test.
