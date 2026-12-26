# Status and roadmap

Milestone 1, the durable core, works end to end: command stages, human
gates, commits, crash recovery and `verify`. Milestone 2, which runs
Claude Code and Codex as stages, shipped in v0.1.0: agent stages run end to
end through the tool server, artifacts, notes and gates, an agent that
crashes or stops early is resumed in its session, and both runners
(`runner: claude`, `runner: codex`) are sandboxed per the stage's
access. In a throwaway repository, the default pipeline ran live from
spec to ship (Claude Code writing, Codex reviewing) through a `kill -9`
of the daemon, and a probe with `access: read` confirmed that both
sandboxes deny `~/.ssh` and jackstay's data directory.

| Milestone | What | State |
|---|---|---|
| M0 | Scaffold, design, CI | done |
| M1 | Durable core: journal, daemon, shims, worktrees, gates, `verify`, crash suite | done |
| M2 | Agents as stages: Claude Code and Codex adapters, tool server, YAML workflows, `doctor`, `clean` | done (v0.1.0) |
| M3 | Trust and control: permission routing, enforced budgets, signed checkpoints and approvals, evidence export | planned |
| M4 | Local web UI, HTTP API, notifications, install script, Homebrew tap | planned |
| M5 | More agents (ACP), memory backends, server mode for teams | planned |

**Works today, with tests on every commit:**

- Command stages, human gates, harness commits, and crash recovery: kill
  the daemon at any point and the run finishes with each step run once.
- `jackstay verify`: the hash chain, anchors, blobs and commits of a run.
- Workflows in YAML or JSON, and `jackstay init`; with no workflow file,
  the built-in default pipeline with the checks detected from the
  repository.
- Agent stages with the scripted test agent:
  - artifacts, notes and questions to you (`jackstay answer`);
  - resume in the same session after a crash, an early stop or a usage
    limit;
  - loops on a failed check or a review result, capped;
  - a budget gate that asks you whether to extend or stop;
  - the default pipeline end to end, its loops, a rejected spec, `cancel`
    and `retry`, with the test agent standing in for Claude Code and
    Codex;
  - recovery when the daemon dies during an agent's turn, with a tool
    call unanswered, or while a question waits for you.
- A gate that asks you to stop a process a step left running past the
  stage's timeout, or when you cancel the run.
- `jackstay doctor`, which checks your setup without starting an agent.
- `jackstay clean`, which removes a finished run's worktree, refs and
  merged branch, and keeps the record.
- `jackstay retry --fresh`, which keeps the failed tree under a ref and
  starts the stage again from a clean one.
- The Claude Code runner (`runner: claude`): command line, sandbox
  settings per `access`, and decoding of its output, tested against
  recorded transcripts and a stand-in program, and run live in a smoke
  test (Claude Code 2.1.326).
- The Codex runner (`runner: codex`): command line, a permissions profile
  per `access`, resume of the same thread, and decoding of its output,
  tested the same way, and run live as a read-only reviewer in a smoke
  test (Codex 0.167.0).

**Not yet:**

- Planned for M3 besides the table's items: a temporary directory per
  run, made by jackstay, as the agent's writable temp space instead of
  your whole `TMPDIR`; and committing a stage whose agent completed it
  (`done`) and then exited non-zero or was lost (a reboot), instead of
  failing the stage.
- `workspace.root: "sibling"` (worktrees beside the repository) and
  `workspace.setup` (setup commands): refused if a workflow sets them.
- Much live use: each runner has run only a short smoke test. What it
  did not exercise (network on, Codex with write access or resuming a
  thread, usage limits) is listed in [docs/usage.md](usage.md).
- A budget for a Codex stage: Codex reports tokens but no cost, so
  `budget_usd` is not enforced there (the run says so).

Platforms: macOS and Linux (git 2.40 or later). Development happens on
macOS; Linux is tested in CI. Windows is not supported yet. Release
binaries are on the [releases page](https://github.com/ravistakumar/jackstay/releases).

Known limits are stated plainly in the design: locally the journal is
tamper-evident, not tamper-proof, and agents run as your OS user, so their
own sandbox is what keeps them out of the rest of your machine.
