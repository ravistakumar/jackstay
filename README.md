# jackstay

[![CI](https://github.com/ravistakumar/jackstay/actions/workflows/ci.yml/badge.svg)](https://github.com/ravistakumar/jackstay/actions/workflows/ci.yml)
[![License: Apache-2.0](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/go-1.25%2B-00ADD8.svg)](go.mod)
![Dependencies: none](https://img.shields.io/badge/dependencies-none-brightgreen.svg)

**A durable workflow engine for coding agents.** jackstay runs software work
as recorded stages (spec, implement, verify, review, ship) with human
approvals in between. It runs underneath the agents you already use (Claude
Code, Codex) instead of being another agent. Everything it does goes into a
hash-chained journal that anyone can check.

> **Status: early, not yet released.** Milestone 1, the durable core, is
> done: command stages, human gates, harness commits, crash recovery and
> `jackstay verify` work end to end. Milestone 2, which runs coding agents
> as stages, is in progress. **jackstay does not run agents yet.** See
> [Status and roadmap](#status-and-roadmap).

## The problem

You can run an agent in a loop with a shell script, or inside an
orchestrator that keeps its state in one process. Both break in the same
ways:

- **A crash loses the run.** Kill the orchestrator, close the laptop, or
  lose the agent process, and you start again by hand, often repeating
  work that already happened (or worse, a command that should run once).
- **"The tests pass" is the agent's claim.** Afterwards there is no record
  you can check of what was asked, what ran, what you approved, and at
  which commit.
- **Approvals drift.** You approve a diff, the branch moves, and what
  ships is not what you saw.

jackstay replaces that glue with a small engine whose only source of truth
is an append-only journal:

- **Work outlives the orchestrator.** Each step runs under a detached
  shim, so it keeps running when jackstay's daemon dies. A restarted daemon
  picks the run up from the journal, and steps are not run twice. In M2,
  an agent that dies is resumed in its same session.
- **Evidence without a secret.** Every record is hash-chained; harness
  commits carry the journal hash in a trailer; checks are run by jackstay,
  not reported by the agent. `jackstay verify` names the first record that
  does not check out.
- **Approvals are bound to what you saw.** A gate records the exact head
  commit and patch digest it showed you. If the branch moved, the approval
  does not carry over.
- **One Go binary, standard library only.** A small trust base for a tool
  that supervises agents. No server, no database, no ports: files only.

## Quick start: the crash demo

You need Go 1.25 or later and git 2.40 or later, on macOS or Linux.

```sh
git clone https://github.com/ravistakumar/jackstay
cd jackstay
sh examples/crash-demo/run.sh
```

In about ten seconds, in a temporary directory, it builds jackstay, starts
a three-stage run in a throwaway repository, and kills the daemon with
`kill -9` in the middle of a step. Abridged output:

```
== kill -9 the daemon ==
killed daemon 32440

== the step keeps running without a daemon ==
shim 32799 is alive: build is still running

== restart the daemon ==
daemon running (pid 33705), started
…
 ✔ build.1        command  succeeded exit 0  4.9s  commit 2392bef
 ✔ approve.1      gate     succeeded commit 2392bef  approve
 ✔ ship.1         command  succeeded exit 0  17ms  commit 7d4109b

== build ran exactly once ==
build.txt has 1 line(s)

== verify the run ==
run_01m94wjnan0ffnqxt9p1jbcn3s ok  27 records, 2 anchors, sealed, 6 blobs, 2 commits

== flip one byte inside record 3 of events.log ==
== verify again: it must fail and name the record ==
run_01m94wjnan0ffnqxt9p1jbcn3s FAIL …/events.log: record seq 3 is bad: hash mismatch: …
```

It never touches `~/.jackstay` or your own repositories. See
[examples/crash-demo](examples/crash-demo/README.md) for the full output.

## Using it on your own repository

Today (M1) a workflow is a JSON file of command and gate stages at
`.jackstay/workflow.json`:

```json
{"version": 1, "stages": [
  {"id": "test", "type": "command", "run": ["go test ./..."], "timeout": "10m"},
  {"id": "approve", "type": "gate", "show": ["diff", "test"]},
  {"id": "ship", "type": "command", "run": ["echo ready"], "timeout": "1m"}
]}
```

```sh
go install ./cmd/jackstay                  # from this checkout; puts jackstay in $(go env GOPATH)/bin
cd your-repo                               # a git repository with at least one commit
jackstay run "describe the change"        # starts the daemon on demand, then follows the run
jackstay gates                            # open approvals
jackstay approve approve.1                # or reject with --comment
jackstay status <run>
jackstay verify <run>
```

Each run works in its own git worktree on a branch `jackstay/<slug>-<id>`;
your checkout, index and current branch are never touched. Data lives in
`~/.jackstay` (override with `JACKSTAY_HOME`), outside the repository, so
`git clean` cannot remove the audit trail.

## How it works

```
jackstay <command>     CLI. Reads journals directly; sends commands by dropping a file in the daemon's inbox.
jackstay daemon        One per data directory. The only journal writer. Started on demand by the CLI.
└─ jackstay shim       One per child, detached. Owns the child's output files; records its exit durably.
   └─ sh -c "<check>"  |  claude -p …  |  codex exec …   (agents arrive in M2)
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
| M2 | Agents as stages: Claude Code and Codex adapters, tool server, YAML workflows, `doctor`, `clean` | in progress |
| M3 | Trust and control: permission routing, enforced budgets, signed checkpoints and approvals, evidence export | planned |
| M4 | Local web UI, HTTP API, notifications, install script and releases | planned |
| M5 | More agents (ACP), memory backends, server mode for teams | planned |

Platforms: macOS and Linux (git 2.40 or later). Development happens on
macOS; Linux is tested in CI. Windows is not supported yet. There are no
release binaries yet: build from source.

Known limits are stated plainly in the design: locally the journal is
tamper-evident, not tamper-proof, and agents run as your OS user, so their
own sandbox is what keeps them out of the rest of your machine.

## Contributing

Contributions are welcome, from people and from people working with AI
agents. Start with [CONTRIBUTING.md](CONTRIBUTING.md); agents should also
read [AGENTS.md](AGENTS.md). Please follow the
[code of conduct](CODE_OF_CONDUCT.md), and report security problems
privately as described in [SECURITY.md](SECURITY.md). Changes are listed in
[CHANGELOG.md](CHANGELOG.md).

## License

Apache-2.0. See [LICENSE](LICENSE).
