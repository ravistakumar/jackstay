# jackstay

**Let coding agents work for hours without losing the run.** jackstay runs the work in steps, asks you before it goes on, survives a crash, and keeps a record anyone can check.

<p align="center"><a href="docs/demo.mp4"><img src="docs/demo.gif" alt="A run has three steps: build, approve and ship. The program in charge is killed with kill -9 while build is running, and build keeps going. After a restart the run carries on and nothing runs twice. jackstay verify then checks the whole record." width="800"></a></p>

<p align="center"><sub>32 seconds, no sound. <a href="docs/demo.mp4">Sharper video</a>.</sub></p>

## Start

See it survive a crash first. You need git 2.40 or later and Go 1.25 or later, on macOS or Linux:

```sh
git clone https://github.com/ravistakumar/jackstay
cd jackstay
make demo          # about 15 seconds, in a temporary folder only
```

Then use it in a git repository of your own:

```sh
go install github.com/ravistakumar/jackstay/cmd/jackstay@v0.1.0
```

If `jackstay` is not found afterwards, add `$(go env GOPATH)/bin` to your `PATH`. Ready-made binaries:
[docs/install.md](docs/install.md).

**Commit first:** a run starts from your last commit, so uncommitted changes are not tested.

Replace `go test ./...` below with your own test command:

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

It runs your tests, then stops and asks:

```
gate review.1: [a]pprove [r]eject [v]iew [d]etach >
```

Type `a` and press Enter, and the last step runs. Your own checkout is never touched: the run works in a separate copy
on its own branch. This first workflow changes nothing; it only shows you the gate. What to try next: [docs/first-run.md](docs/first-run.md).

## How it works

```mermaid
flowchart TD
    A[Your steps, in one file] --> B[jackstay runs each one<br/>in its own process]
    B --> C[Every result<br/>goes into the journal]
    C --> D[A gate shows you the change<br/>and waits for your yes]
    D --> E[The next step]
    B -.->|a crash| F[Restart: it reads the journal<br/>and carries on]
    F -.-> C
```

- **A crash does not lose the run.** Steps keep running when jackstay itself is killed, and nothing that finished
  runs twice. If a crash leaves a run-once step, such as a deploy, unclear, jackstay asks you.
- **It does not take the agent's word.** jackstay runs the checks itself and keeps the output. `jackstay verify` names
  the first record that was changed.
- **You approve what you saw.** If the branch moved after you looked, the run stops.
- **Small.** One program, no database, nothing to host. It starts a small background process, and `jackstay down` stops it. A step can be any command, or an agent: Claude Code or Codex.

<details>
<summary><b>What the demo prints, abridged</b></summary>
<br>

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

</details>

The [design](docs/design.md) covers every crash case, and the [journal format](docs/journal-format.md) is documented so
that others can write their own checker.

## With Claude Code and Codex

`jackstay init` writes a full pipeline for your repository: spec, approve, implement, verify, review, approve, ship.
Claude Code builds. Codex reviews if you have it; otherwise Claude Code does.

```sh
jackstay init --force      # --force replaces the small workflow from Start
jackstay doctor            # checks your setup, without starting an agent
```

Read `.jackstay/workflow.yaml` and change what doesn't fit. Then say what you want, in your own words:

```sh
jackstay run "Describe the change you want"
```

> [!NOTE]
> You need `claude` installed and logged in, and each agent step uses your own account.
> **Early:** each agent has had only a short live test so far. Read "Claude Code" and "Codex" in
> [docs/usage.md](docs/usage.md) first.

## Status

v0.1.0 is the first release. Crash recovery, approvals and `verify` are tested on every commit, on macOS and Linux; a
test kills jackstay at every named crash point. The record shows tampering but cannot prevent it, and agents run as
your own user. Next: tighter permissions, budgets and signed approvals.
[What works, what is missing, and the roadmap](docs/status.md).

## How this was built

jackstay is Ravi Subedi's idea: work done by coding agents should survive a crash and leave a record anyone can check.
The design was written before the code, and there are no dependencies to audit.
[The decisions behind it](docs/how-it-was-built.md).

## More

[Every command](docs/usage.md) · [Install](docs/install.md) · [First run](docs/first-run.md) ·
[Design](docs/design.md) · [Journal format](docs/journal-format.md) · [Status and roadmap](docs/status.md) ·
[Releasing](docs/releasing.md)

Contributions are welcome, with or without an AI agent: [CONTRIBUTING.md](CONTRIBUTING.md),
[AGENTS.md](AGENTS.md). [Changes](CHANGELOG.md) · [Security](SECURITY.md) · [Code of conduct](CODE_OF_CONDUCT.md)

[![CI](https://github.com/ravistakumar/jackstay/actions/workflows/ci.yml/badge.svg)](https://github.com/ravistakumar/jackstay/actions/workflows/ci.yml)
[![License: Apache-2.0](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/go-1.25%2B-00ADD8.svg)](go.mod)
![Dependencies: none](https://img.shields.io/badge/dependencies-none-brightgreen.svg)

Apache-2.0. See [LICENSE](LICENSE).
