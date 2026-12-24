# jackstay

<p align="center"><img src="docs/demo.gif" alt="jackstay in 30 seconds" width="800"></p>

[![CI](https://github.com/ravistakumar/jackstay/actions/workflows/ci.yml/badge.svg)](https://github.com/ravistakumar/jackstay/actions/workflows/ci.yml)
[![License: Apache-2.0](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/go-1.25%2B-00ADD8.svg)](go.mod)
![Dependencies: none](https://img.shields.io/badge/dependencies-none-brightgreen.svg)

**Agent work that survives a crash, with a record anyone can check.**

jackstay runs software work as stages (change, test, review, ship) with
your approvals in between, underneath the coding agents you already use.
Each step keeps running if the orchestrator dies, and a restarted daemon
picks the run up without running anything twice. Everything that happens
goes into a hash-chained journal that `jackstay verify` checks, and every
approval is tied to the exact commit you saw. One Go binary, standard
library only, no server, no database. Today a stage is a shell command, a
human gate, or an agent stage run by Claude Code, by Codex or by a
scripted test agent.

> **Status: early; v0.1.0 is the first release. The Claude Code and Codex
> runners are tested on every commit against recorded transcripts and
> stand-in programs, and have each run live only in a short smoke test.**
> Milestone 1, the durable core, works end to end: command stages, human
> gates, commits, crash recovery and `verify`. Milestone 2, which runs
> Claude Code and Codex as stages, shipped in v0.1.0: agent stages run end to
> end through the tool server, artifacts, notes and gates, an agent that
> crashes or stops early is resumed in its session, and both runners
> (`runner: claude`, `runner: codex`) are sandboxed per the stage's
> access. In a throwaway repository, the default pipeline ran live from
> spec to ship (Claude Code writing, Codex reviewing) through a `kill -9`
> of the daemon, and a probe with `access: read` confirmed that both
> sandboxes deny `~/.ssh` and jackstay's data directory. See
> [Status and roadmap](#status-and-roadmap).

## See it survive `kill -9`

`make demo` starts a run in a throwaway repository, kills the daemon with
`kill -9` halfway through a five-second step, and restarts it. Real
output, abridged:

```
== kill -9 the daemon ==
killed daemon 74000

== the step keeps running without a daemon ==
shim 74423 is alive: build is still running

== restart the daemon ==
daemon running (pid 75382), started
…
 ✔ build.1        command  succeeded exit 0  4.9s  commit 15590e0
 ✔ approve.1      gate     succeeded commit 15590e0  approve
 ✔ ship.1         command  succeeded exit 0  16ms  commit 28518bc

== build ran exactly once ==
build.txt has 1 line(s)

== verify the run ==
run_01m94zwf9myfpdefa77p0wnkp8 ok  27 records, 2 anchors, sealed, 6 blobs, 2 commits

== flip one byte inside record 3 of events.log ==
== verify again: it must fail and name the record ==
run_01m94zwf9myfpdefa77p0wnkp8 FAIL …/events.log: record seq 3 is bad: hash mismatch: …
```

## Install

You need git 2.40 or later, on macOS or Linux. Development happens on
macOS; Linux is tested in CI only. Agent stages also need Claude Code
(`claude`) and, for the default pipeline's reviewer, the Codex CLI
(`codex`) on your `PATH`; jackstay has run live with Claude Code 2.1.326
and Codex 0.167.0, and `jackstay doctor` checks the versions you have.
Command stages and gates need neither.

**With Go** (1.25 or later, the version in `go.mod`):

```sh
go install github.com/ravistakumar/jackstay/cmd/jackstay@v0.1.0   # or @latest
export PATH="$(go env GOPATH)/bin:$PATH"   # if jackstay is not found
jackstay version
```

**From a release.** Each [release](https://github.com/ravistakumar/jackstay/releases)
has an archive per system (`jackstay_<version>_<os>_<arch>.tar.gz`, for
`linux` or `darwin` and `amd64` or `arm64`) and a `SHA256SUMS` file. For
v0.1.0 on an Apple silicon Mac, say, that is
`jackstay_v0.1.0_darwin_arm64.tar.gz`. Download yours and `SHA256SUMS`
into one directory, then:

```sh
shasum -a 256 -c --ignore-missing SHA256SUMS   # on Linux: sha256sum -c --ignore-missing SHA256SUMS
tar -xzf jackstay_<version>_<os>_<arch>.tar.gz
mkdir -p ~/.local/bin                          # or use any directory on your PATH
mv jackstay_<version>_<os>_<arch>/jackstay ~/.local/bin/
export PATH="$HOME/.local/bin:$PATH"           # if jackstay is not found
jackstay version                               # jackstay <version> (…)
```

`<version>` is the release's tag, such as `v0.1.0`. The macOS binaries
are not signed or notarized. An archive downloaded with a browser is
quarantined, `tar` passes the flag on to the files it unpacks, and macOS
may then refuse to run `jackstay`. Download with `curl -LO` instead, or,
after checking the sum and before unpacking, clear the flag on the
archive: `xattr -d com.apple.quarantine jackstay_<version>_darwin_<arch>.tar.gz`
(it says `No such xattr` if there was none).

**From source:** `git clone https://github.com/ravistakumar/jackstay`,
then `go install ./cmd/jackstay` in the clone.

## Quick start

To watch a run survive `kill -9` first, from a clone (Go 1.25 or later):

```sh
git clone https://github.com/ravistakumar/jackstay
cd jackstay
make demo                  # about 15 seconds; uses a temporary directory only
```

Then, with jackstay [installed](#install), in any git repository of yours with at least one commit, describe
the stages in `.jackstay/workflow.yaml` (or the same in JSON, in
`.jackstay/workflow.json`). Replace `go test ./...` with your own test
command. The file does not need to be committed:

```sh
mkdir -p .jackstay
cat > .jackstay/workflow.yaml <<'EOF'
version: 1
stages:
  - id: test
    type: command
    run: [go test ./...]
    timeout: 10m
  - id: review
    type: gate
    show: [diff, test]
  - id: ship
    type: command
    run: [git log --oneline -1]
    idempotent: false
EOF
jackstay run "Check this branch"
```

In a terminal, `jackstay run` follows the run and asks you at the gate:

```
gate review.1: [a]pprove [r]eject [v]iew [d]etach >
```

This workflow changes nothing, so the gate shows an empty diff: it is a
first check that your tests, the gate and the record work. Without a
terminal (in a script), `run` prints the run's ID and returns at once.

Commands get a reduced environment: `PATH`, `HOME`, `USER`, `SHELL`,
`LANG`, `LC_*`, `TMPDIR` and `TZ` from the shell that ran `jackstay run`.
If your tests need more (`GOCACHE`, `GOFLAGS`, `NODE_ENV`), name them in
the workflow's `env.pass`. When a stage fails, `jackstay show <run>` prints
its output and the end of its stderr.

The run works in its own git worktree on a branch `jackstay/<slug>-<id>`;
your checkout, index and current branch are never touched. Data lives in
`~/.jackstay` (or `$JACKSTAY_HOME`), outside the repository. From another
shell: `jackstay status`, `jackstay gates`, `jackstay approve review.1`,
`jackstay verify`.

### Setting up a repository

`jackstay init` writes `.jackstay/workflow.yaml`, the default pipeline
(spec, approve, implement, verify, review, approve, ship), and its three
prompts in `.jackstay/prompts/`, for you to edit. A repository with no
workflow file runs the same pipeline, built in. It detects the checks
from `go.mod`, `package.json`, `Cargo.toml`, `pyproject.toml`,
`pytest.ini` or a `Makefile`; `--check CMD` names them instead. Its
builder uses Claude Code, so `jackstay run` needs `claude` on your `PATH`;
its reviewer runs on Codex when `codex` is on your `PATH` too, and on
`claude` when it is not. Each runner has run live only in a short smoke
test: read "Claude Code" and "Codex" in [docs/usage.md](docs/usage.md)
first.

**[Read the usage guide](docs/usage.md)** for every command with real
output, the workflow reference, recovery and troubleshooting.

## Why it is different

You can run an agent in a loop with a shell script, or inside an
orchestrator that keeps its state in one process. Both break in the same
ways, and jackstay is built around those breaks:

- **A crash does not lose the run.** Each step runs under a detached shim,
  so it keeps running when the daemon dies, and the shim starts a new
  daemon. The journal says what already happened, so nothing runs twice. A
  step that must run once (a deploy) is never repeated on a guess: if a
  crash leaves its outcome unknown, jackstay asks you.
- **Evidence, not the agent's claim.** jackstay runs the checks itself and
  records what ran, its output and its exit code. Every record is
  hash-chained, the commits it makes carry the journal hash in a trailer,
  and `jackstay verify` names the first record that does not check out.
  The format is [documented](docs/journal-format.md) so that others can
  write their own verifier.
- **Approvals are bound to what you saw.** A gate records the commit and
  the patch digest it showed you. If the branch moved after that, the run
  stops instead of shipping something you did not see.
- **Small enough to trust.** One Go binary using only the standard library:
  no server, no database, no ports. Processes talk through files.
- **Not another agent.** It runs Claude Code and Codex as stages,
  underneath them rather than in their place, beside stages that are any
  shell command.

The crash behaviour is tested, not just claimed: a suite kills the daemon
at every named crash point, a seeded soak kills it at random, and both
check that each step ran once and the journal verifies. The recovery
matrix is in [docs/design.md](docs/design.md).

## How it works

```
jackstay <command>     CLI. Reads journals directly; sends commands by dropping a file in the daemon's inbox.
jackstay daemon        One per data directory. The only journal writer. Started on demand by the CLI.
└─ jackstay shim       One per child, detached. Owns the child's output files; records its exit durably.
   └─ sh -c "<check>"  |  claude -p …  |  codex exec …
```

- **Journal.** JSON lines of `<sha256> <json>`, each naming the hash of the
  one before. A global ledger records daemon epochs and anchors each run's
  head. A torn final write is repaired and the repair is logged; any other
  damage is reported, never silently fixed.
- **Engine.** Event-sourced: decisions are journaled before anything acts
  on them, and executors check the world before acting. Recovery after a
  crash is the normal path, not a special one.
- **Workspace.** jackstay, not the agent, makes the commits at stage
  boundaries, with trailers naming the run, stage, effect and journal
  record.

Read [docs/design.md](docs/design.md) for the full design, the recovery
matrix and the trust model, and [docs/journal-format.md](docs/journal-format.md)
for the journal format and what `jackstay verify` checks. That document is
written so that others can build independent verifiers.

## Status and roadmap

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
  thread, usage limits) is listed in [docs/usage.md](docs/usage.md).
- A budget for a Codex stage: Codex reports tokens but no cost, so
  `budget_usd` is not enforced there (the run says so).

Platforms: macOS and Linux (git 2.40 or later). Development happens on
macOS; Linux is tested in CI. Windows is not supported yet. Release
binaries are on the [releases page](https://github.com/ravistakumar/jackstay/releases).

Known limits are stated plainly in the design: locally the journal is
tamper-evident, not tamper-proof, and agents run as your OS user, so their
own sandbox is what keeps them out of the rest of your machine.

## How this was built

jackstay is Ravi Subedi's idea: work done by coding agents should survive a
crash and leave a record anyone can check. The decisions that shaped it:

- **The journal is the only source of truth.** It is both the state a run
  resumes from and the audit log of what happened.
- **Each step runs outside the daemon,** and its output goes to files, so it
  keeps going when the daemon dies and the daemon catches up later.
- **Fail closed.** If the journal cannot be written, the daemon stops instead
  of carrying on without a record.

How it is built and tested:

- **Design first.** [docs/design.md](docs/design.md) is in the repository's
  first commit, before the journal, the daemon or the engine existed, and it
  marks what is built and what is still a plan.
- **A failing test before each change,** and no weakened check, skipped test
  or raised timeout to make a failure go away ([AGENTS.md](AGENTS.md)).
- **Every crash path has a named crash point and a test.** The crash suite
  kills the daemon at each one and fails if a point has no test or was never
  reached; a seeded soak kills it at random. Both check that each step ran
  once and that the journal verifies.
- **Standard library only,** so there is no dependency to audit.

What this does not show is long use:
[Status and roadmap](#status-and-roadmap) says what has only run in a short
smoke test.

## Contributing

Contributions are welcome, from people and from people working with AI
agents. Start with [CONTRIBUTING.md](CONTRIBUTING.md); agents should also
read [AGENTS.md](AGENTS.md). Please follow the
[code of conduct](CODE_OF_CONDUCT.md), and report security problems
privately as described in [SECURITY.md](SECURITY.md). Changes are listed in
[CHANGELOG.md](CHANGELOG.md).

## License

Apache-2.0. See [LICENSE](LICENSE).
