# Using jackstay

This guide covers installing jackstay, writing a workflow, every command
and flag, the daemon, crash recovery and troubleshooting. Every example
below was run with the version it describes, and the output is real. Long
lines are cut with `…` and marked as abridged.

> **What exists today.** jackstay runs workflows of **command** stages
> (shell commands it runs and records), **gate** stages (a person
> approves or rejects) and **agent** stages run by Claude Code
> (`runner: claude`), by the Codex CLI (`runner: codex`) or by a scripted
> fake agent (`runner: fake`, for trying workflows end to end). **The
> Claude Code and Codex runners are tested on every commit against
> recorded transcripts and stand-in programs, and have each run live only
> in a short smoke test** (see [Claude Code](#claude-code) and
> [Codex](#codex) for what it exercised). See
> [What does not exist yet](#what-does-not-exist-yet).

- [Install](#install)
- [Concepts in one minute](#concepts-in-one-minute)
- [A first run](#a-first-run)
- [Writing a workflow](#writing-a-workflow)
- [Commands](#commands)
- [The daemon](#the-daemon)
- [Recovery: what happens when things die](#recovery-what-happens-when-things-die)
- [Where things live, and cleaning up](#where-things-live-and-cleaning-up)
- [Troubleshooting](#troubleshooting)
- [What does not exist yet](#what-does-not-exist-yet)

## Install

You need git 2.40 or later, on macOS or Linux (development happens on
macOS; Linux is tested in CI only). Agent stages also need Claude Code
(`claude`) and, for the default pipeline's reviewer, the Codex CLI
(`codex`): jackstay has run live with Claude Code 2.1.326 and Codex
0.167.0 (see [Claude Code](#claude-code) and [Codex](#codex) for what
was and was not exercised), and [`jackstay doctor`](#doctor) checks the
versions you have. Command stages and gates need neither.

With Go 1.25 or later (the version in `go.mod`):

```sh
go install github.com/ravistakumar/jackstay/cmd/jackstay@v0.1.0   # or @latest
jackstay version
```

Or from a clone:

```sh
git clone https://github.com/ravistakumar/jackstay
cd jackstay
go install ./cmd/jackstay     # puts jackstay in $(go env GOPATH)/bin
jackstay version
```

```
jackstay v0.0.0-20261206061603-1eeaf2c7a822 (go1.27.0 darwin/arm64)
```

If `jackstay` is not found, add Go's bin directory to your `PATH`:
`export PATH="$(go env GOPATH)/bin:$PATH"`. A build from a clone reports
the commit it was built from; `+dirty` means the tree had local changes.

**From a release.** Each [release](https://github.com/ravistakumar/jackstay/releases)
has an archive per system, `jackstay_<version>_<os>_<arch>.tar.gz` for
`linux` or `darwin` and `amd64` or `arm64` (for v0.1.0 on an Apple silicon
Mac, `jackstay_v0.1.0_darwin_arm64.tar.gz`), holding `jackstay`,
`LICENSE`, `README.md` and `CHANGELOG.md`, and a `SHA256SUMS` file.
Download yours and `SHA256SUMS` into one directory, check the sum, unpack
it and put `jackstay` on your `PATH`:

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

## Concepts in one minute

- A **run** is one go through a **workflow** for one piece of work, named by
  your **intent** (`jackstay run "Make greet excited"`). It gets an ID like
  `run_01m94zzae7338mqszeq4h7s5pk`.
- A workflow is a list of **stages**. A **command** stage runs shell
  commands; a **gate** stage waits for a person. Stages can send the run
  back to an earlier stage, so a stage can be visited more than once:
  `test.2` is the second visit of `test`. Each try at a visit is an
  **attempt**: `test.2.a1` is the first attempt at `test.2`.
- Each run works in its own **git worktree** on its own branch,
  `jackstay/<slug>-<id>`. Your checkout, index and current branch are never
  touched. After each stage jackstay **commits** what changed, with
  trailers that tie the commit to the journal.
- Everything is recorded in a hash-chained **journal**. `jackstay verify`
  checks it.
- A background **daemon** does the work. Commands start it when they need
  it, and it exits after a minute with nothing to do. Each step runs under
  a detached **shim**, so it keeps running if the daemon dies.

## A first run

The example repository has a script and a test the script fails:

```sh
$ cat greet.sh
#!/bin/sh
echo "hello, ${1:-world}"
$ cat test.sh
#!/bin/sh
out=$(sh greet.sh jackstay)
if [ "$out" = "hello, jackstay!" ]; then echo "ok: greet"; else echo "FAIL: got '$out'"; exit 1; fi
```

Here a command stands in for an agent's change, so the example runs without one. This
workflow, in `.jackstay/workflow.json` (YAML works too: see
[Writing a workflow](#writing-a-workflow)), makes the change, tests it, loops
back if the test fails, asks you to review, and then ships:

```json
{"version": 1, "stages": [
  {"id": "change", "type": "command", "run": ["sed -i.bak 's/world}\"/world}!\"/' greet.sh", "rm greet.sh.bak"]},
  {"id": "test", "type": "command", "run": ["sh test.sh"], "on_fail": "change", "max_loops": 2, "timeout": "10m"},
  {"id": "review", "type": "gate", "show": ["diff", "test"], "on_reject": "change"},
  {"id": "ship", "type": "command", "idempotent": false, "run": ["git log --oneline -3"]}
]}
```

In a terminal, `jackstay run` follows the run and prompts at each gate.
To show a loop, the run below uses a different workflow, whose test
passes only once `change` has run twice:

```json
{"version": 1, "stages": [
  {"id": "change", "type": "command", "run": ["echo tried >> attempts.txt"]},
  {"id": "test", "type": "command", "run": ["n=$(wc -l < attempts.txt); [ $n -ge 2 ] || { echo \"only $n attempt(s)\"; exit 1; }", "echo ok"], "on_fail": "change", "max_loops": 3},
  {"id": "review", "type": "gate", "show": ["diff", "test"]}
]}
```

The test fails once, so the run loops back to `change`:

```
$ jackstay run "Retry until the test passes"
run_01m9500ncp7dz9792ehybkxyma  branch jackstay/retry-until-the-test-passes-xyma  from 44103b5
stage change.1 entered (command)
attempt change.1.a1 exited 0
stage change.1 succeeded, commit 752eb1a
stage test.1 entered (command)
attempt test.1.a1 exited 1
stage test.1 failed (exit): exit status 1
stage change.2 entered (command) from test.1: exit status 1
attempt change.2.a1 exited 0
stage change.2 succeeded, commit b0c9381
stage test.2 entered (command)
attempt test.2.a1 exited 0
stage test.2 succeeded, commit b0c9381
stage review.1 entered (gate)
gate review.1 opened (approval)
gate review.1: [a]pprove [r]eject [v]iew [d]etach > v
gate review.1 shows 44103b5..b0c9381
  attempts.txt +2 -0
  result test: test.2.a1 exited 0
diff --git a/attempts.txt b/attempts.txt
new file mode 100644
index 0000000000000000000000000000000000000000..aa7fe1a7cd816d8138b839ca1db4911d6be3ac98
--- /dev/null
+++ b/attempts.txt
@@ -0,0 +1,2 @@
+tried
+tried
gate review.1: [a]pprove [r]eject [v]iew [d]etach > a
approved review.1 (run run_01m9500ncp7dz9792ehybkxyma)
gate review.1 decided: approve by uid:501 via cli
stage review.1 succeeded, commit b0c9381
run completed at b0c9381
```

`[d]etach` leaves the gate open and returns; the run waits. Without a
terminal (in a script, or with `--detach`), `run` prints the run's ID and
returns at once; use `status`, `gates` and `approve` from there.

## Setting up a repository

`jackstay init` writes a starting workflow for the repository you are in:

```
$ jackstay init
wrote /home/ada/greet/.jackstay/workflow.yaml
wrote /home/ada/greet/.jackstay/prompts/spec.md
wrote /home/ada/greet/.jackstay/prompts/implement.md
wrote /home/ada/greet/.jackstay/prompts/review.md
checks (detected: go):
  go build ./...
  go test ./...
The workflow's builder uses Claude Code: Claude Code (claude) must be on your PATH when you run
jackstay run. The reviewer runs on Codex (codex) when codex is on your PATH, and on claude when it is not.
next: read and edit /home/ada/greet/.jackstay/workflow.yaml and the prompts, then commit .jackstay/.
```

The workflow is the default pipeline of the design: an agent writes a
spec, you approve it, an agent implements it, the checks run, a second
agent reviews the change, and you approve the result. The `verify` stage
runs the checks `init` detects from the files at the top of the
repository, first match winning:

| File | Checks |
|---|---|
| `go.mod` | `go build ./...`, `go test ./...` |
| `package.json` with a `test` script | `pnpm test`, `yarn test`, `bun run test` or `npm test`, by the lockfile (`pnpm-lock.yaml`, `yarn.lock`, `bun.lock` or `bun.lockb`; none means npm) |
| `Cargo.toml` | `cargo build`, `cargo test` |
| `pyproject.toml` or `pytest.ini` | `pytest` |
| `Makefile` with a `test:` target | `make test` |

If none matches, name the checks yourself: `jackstay init --check "make
ci" --check "./lint.sh"`. A file that is a symbolic link is not followed.

**The workflow `init` writes runs on Claude Code, and on Codex for the
review when you have it.** Its builder is `claude`; its reviewer is
`codex` with `claude` as fallback: a run uses Codex for the review when
`codex` is on the `PATH` that `jackstay run` captured, and Claude Code (a
fresh session) when it is not. Which one a run chose is in its first
record (`runners`). `jackstay run` refuses the workflow when `claude` is
not on your `PATH`. Read [Claude Code](#claude-code) and [Codex](#codex)
before you run it: neither runner has yet been run against a live
session, and every agent turn spends money on your account with that
agent. The workflow's `budget_usd` is not enforced for a stage Codex runs
(see [Codex](#codex)).

### Without a workflow file

A repository with neither `.jackstay/workflow.yaml` nor
`.jackstay/workflow.json` runs the same default pipeline, built in:
`jackstay run` uses the checks it detects from the table above and the
built-in prompts, and says so on stderr:

```
$ jackstay run --detach "Add hello.txt"
run_01m968q534a09v4rnx6hc104aj  branch jackstay/add-hello-txt-04aj  from 4ed7f22
jackstay run: no workflow file: using the built-in default pipeline, with the checks detected from the repository (make): make test
```

The run records the workflow it used, as for any run (`jackstay log` shows
it in `run.created`). It needs `claude` on your `PATH`, as the written
workflow does. When no checks are detected the run is refused, with how to
name them: `jackstay init --check CMD` (once per command) writes the
workflow for you to edit; or write one yourself; or pass `--workflow FILE`.
Run `jackstay init` as soon as you want to change anything: a stage, a
prompt, a check.

### The default pipeline, step by step

What follows is a run of the default pipeline with no workflow file, in a
repository whose Makefile's `test` target checks that `hello.txt` says
hello. It is real output, abridged (`…`), from the end-to-end test
`TestEndToEndDefaultPipeline`, where jackstay's scripted fake agent stands
in for Claude Code and Codex; with the real agents the stages take
minutes, not milliseconds, and cost money.

The spec agent asks a question before it writes the spec. The run waits
for you:

```
$ jackstay run --detach "Add hello.txt"
run_01m968q534a09v4rnx6hc104aj  branch jackstay/add-hello-txt-04aj  from 4ed7f22
jackstay run: no workflow file: using the built-in default pipeline, with the checks detected from the repository (make): make test
$ jackstay status run_01m968q534a09v4rnx6hc104aj
…
 ⏸ spec.1         agent    active    open: jackstay answer spec.1.q1 hello|hi
   asks: Which greeting?
     1) hello
     2) hi
 · approve-spec   gate     pending
 · implement      agent    pending
…
$ jackstay answer spec.1.q1 hello
answered spec.1.q1 (run run_01m968q534a09v4rnx6hc104aj)
```

The agent goes on with the answer and writes the spec. Read it with
`show`, then approve it:

```
$ jackstay show run_01m968q534a09v4rnx6hc104aj
…
artifact spec (36 bytes)
  | # Spec
  |
  | Add hello.txt saying hello.
$ jackstay approve approve-spec.1
approved approve-spec.1 (run run_01m968q534a09v4rnx6hc104aj)
```

The builder implements the spec, `make test` runs, and the reviewer
approves the change. A failing check sends the run back to `implement`,
whose session continues with the check's output (at most 3 times); a
review that asks for changes does the same with the review (at most 2).
Then the run waits for your approval of the result, at an exact commit:

```
$ jackstay status run_01m968q534a09v4rnx6hc104aj
run run_01m968q534a09v4rnx6hc104aj
status running, waiting on approve-ship.1
…
 ✔ spec.1         agent    succeeded exit 0  544ms  commit 4ed7f22  hello
 ✔ approve-spec.1 gate     succeeded commit 4ed7f22  approve
 ✔ implement.1    agent    succeeded exit 0  27ms  commit 5e93e4d
 ✔ verify.1       command  succeeded exit 0  16ms  commit 5e93e4d
 ✔ review.1       agent    succeeded exit 0  40ms  commit 5e93e4d
 ⏸ approve-ship.1 gate     active    open: jackstay approve approve-ship.1
 · ship           command  pending
$ jackstay approve approve-ship.1
approved approve-ship.1 (run run_01m968q534a09v4rnx6hc104aj)
$ jackstay status run_01m968q534a09v4rnx6hc104aj
run run_01m968q534a09v4rnx6hc104aj
status completed
…
 ✔ approve-ship.1 gate     succeeded commit 5e93e4d  approve
 ✔ ship.1         command  succeeded commit 5e93e4d
$ jackstay verify run_01m968q534a09v4rnx6hc104aj
ledger.log ok  6 records
run_01m968q534a09v4rnx6hc104aj ok  71 records, 3 anchors, sealed, 17 blobs, 1 commit
```

`ship` runs nothing by default: the work is on the branch
(`jackstay/add-hello-txt-04aj`, one harness commit), ready for you to merge
or push. Use `jackstay diff` before you approve the ship gate to see
exactly what you approve.

## Writing a workflow

jackstay reads `.jackstay/workflow.yaml` or `.jackstay/workflow.json` from
your **working copy** when you start a run, even if the file is not
committed; having both is an error, so keep one. `--workflow FILE` uses
another file, read as YAML if its name ends in `.yaml` or `.yml` and as
JSON otherwise. The workflow is stored in the run's journal, so editing
the file later does not change a run in progress.

In YAML:

```yaml
version: 1
defaults:
  timeout: 45m
env:
  pass: [GOFLAGS]
stages:
  - id: build
    type: command
    run:
      - go build ./...
      - go test ./...
    timeout: 10m
  - id: review
    type: gate
    show: [diff, build]
    on_reject: build
  - id: ship
    type: command
    idempotent: false
    run:
      - |
        set -e
        git log --oneline -1
```

The same workflow in JSON:

```json
{"version": 1,
 "defaults": {"timeout": "45m"},
 "env": {"pass": ["GOFLAGS"]},
 "stages": [
  {"id": "build", "type": "command", "run": ["go build ./...", "go test ./..."], "timeout": "10m"},
  {"id": "review", "type": "gate", "show": ["diff", "build"], "on_reject": "build"},
  {"id": "ship", "type": "command", "idempotent": false, "run": ["set -e\ngit log --oneline -1\n"]}
]}
```

jackstay reads a deliberately small part of YAML: mappings and lists
indented with spaces, plain, `'single'` and `"double"` quoted strings
(double quotes take the escapes `\\ \" \n \t \r \/ \uXXXX`), literal
blocks (`|`, `|-`, `|+`), one-line flow lists and mappings of plain values
(`[a, b]`, `{a: 1}`), and `#` comments. Every value is a string until the
schema reads it: `version: 1`, `max_loops: "3"` and `idempotent: true`
work, while `idempotent: no` is refused (only `true` or `false`) and a
word like `no`, `on`, `~` or `null` in a `run` list is just that word.
Refused, with the line and column: tabs for indentation, anchors (`&`),
aliases (`*`), tags (`!`), `---` and `...` document markers or more than one
document, folded blocks (`>`), merge keys (`<<`), complex keys (`?`), flow
collections that are nested or span lines, duplicate keys, a key with no
value, inconsistent indentation, and an empty file.

The tables below give values as JSON writes them; in YAML the quotes are
optional. In JSON, a key set to `null` counts as not given, in every
object; a `null` in a list is refused.

### Top level

| Key | Required | Meaning |
|---|---|---|
| `version` | yes | Always `1`. |
| `stages` | yes | The stages, in order. At least one. |
| `defaults.timeout` | no | Time limit of a command or agent stage that sets none. Default `"45m"`. |
| `defaults.agent` | no | The agent of an agent stage that names none. Must be a key of `agents`. |
| `defaults.budget_usd` | no | The budget of an agent stage that sets none. |
| `agents` | no | The agents stages can use, by name (lowercase letters, digits and `-`, at most 32 characters): `{"runner": "claude"}` or `{"runner": "codex", "fallback": "claude"}`. `runner` is `"claude"` (Claude Code) or `"codex"`; `fallback`, another runner, is used when the runner cannot run: `"claude"` and `"codex"` each run only when an executable of that name is in an absolute directory of the `PATH` that `jackstay run` captured, outside the data directory; that path is recorded with the run and launched by every attempt (see [Claude Code](#claude-code) and [Codex](#codex)). An agent whose runner and fallback both cannot run makes `jackstay run` refuse the workflow, saying why for each; the runner chosen is in the run's first record. `"fake"` is a runner for tests that follows a script instead of running a model; it needs `scripts`, a directory under `.jackstay/` holding the scripts (see [The fake runner](#the-fake-runner)). The runners are `"claude"`, `"codex"` and `"fake"`. An agent may also set `model` and `effort` (see [Model and effort](#model-and-effort)). |
| `allow_full_access` | no | `true` lets agent stages use `access: "full"`. Default `false`. |
| `shell.allow` | no | Commands (globs) an agent's shell is limited to where the agent cannot sandbox its shell. |
| `env.pass` | no | Names of environment variables to copy from the shell that ran `jackstay run` into every command. Their values are recorded permanently, in a blob the journal cites: never list a secret here. |
| `env.secret` | no | Like `env.pass`, but the values are kept out of the journal's record of the environment. They are stored only in a private file (mode 0600) that is deleted when the run completes or is cancelled; a failed run keeps it, so that `jackstay retry` can use it, until you cancel the run or `jackstay clean` it. A value of 8 bytes or more is replaced by `[env.secret NAME]` in everything jackstay records from a stage (output, stderr, an agent's tool calls, artifacts, notes and summaries), and `jackstay show` says how many were masked; `jackstay run` and `jackstay doctor` warn about a shorter value, which is not masked. A value written into a file in the worktree is not masked (SECURITY.md). |
| `workspace.root` | no | `"data"` (the default): worktrees live in the data directory. `"sibling"` is not supported yet, and refused. |
| `workspace.setup` | no | Not supported yet, and refused: put setup commands in a first command stage. |

### Command stages

| Key | Default | Meaning |
|---|---|---|
| `id` | | Unique; lowercase letters, digits and `-`, starting with a letter, at most 32 characters. |
| `type` | | `"command"` |
| `run` | `[]` | Shell commands, run in order in the run's worktree, each with its own `sh -c` (so a `cd` does not carry over to the next). The first one that fails fails the stage. An empty list succeeds at once. |
| `timeout` | `defaults.timeout` | How long the stage may run, as `"90s"`, `"10m"`, `"1h30m"`. On timeout the stage is interrupted and fails. |
| `on_fail` | none | An earlier stage to send the run back to when this one fails. Without it, a failure fails the run, which then waits for `jackstay retry`. |
| `max_loops` | `3` | How many times `on_fail` may loop back (1 to 20). After that the run fails. |
| `idempotent` | `true` | Whether the commands are safe to run again if a crash leaves it unknown whether they finished. Set `false` for anything that must run once (a deploy, a release, a message). jackstay then asks you instead of re-running. See [Recovery](#recovery-what-happens-when-things-die). |

Commands get the environment of the shell that ran `jackstay run`, limited
to `PATH`, `HOME`, `USER`, `SHELL`, `LANG`, `LC_*`, `TMPDIR`, `TZ` and the
names in `env.pass` and `env.secret`, with the empty and relative entries
of `PATH` (such as `.`) dropped, so that nothing is looked up from the
worktree. Anything else your commands need, such as `GOCACHE` or
`NODE_ENV`, must be named in `env.pass`. jackstay adds:

| Variable | Value |
|---|---|
| `JACKSTAY_RUN` | The run's ID. |
| `JACKSTAY_IDEMPOTENCY_KEY` | The attempt's ID, such as `deploy.1.a1`. A run-once command can use it to make itself safe to repeat. |
| `JACKSTAY_ATTEMPT_DIR` | The attempt's directory in the data directory, where its output is kept. |
| `JACKSTAY_AGENT` | `1`. The CLI refuses to approve, reject or decide when it sees this, so nothing a stage runs can answer a gate. |

### Gate stages

| Key | Default | Meaning |
|---|---|---|
| `id`, `type` | | As above; `type` is `"gate"`. |
| `show` | `[]` | What the gate presents: `"diff"` (the run's change from its base commit), artifacts produced by earlier agent stages, and the IDs of earlier command stages (their latest result), looked up in that order. |
| `on_reject` | none | An earlier stage to send the run back to when you reject. Without it, a rejection fails the run. Rejections are not capped. |
| `expires` | never | How long the gate waits before the run fails, as `"24h"`. |

An approval is bound to what the gate showed you: the head commit and the
digest of the patch. After you approve, jackstay checks that the run's
branch is still at that commit; if something moved it, the run fails with
`workspace_diverged` instead of going on with a change you did not see.

When you reject, the run goes back to the `on_reject` stage **with the
worktree as it is**: jackstay does not undo the change. The next visit
starts from the last commit, and its job is to change it.

### Agent stages

Agent stages run with Claude Code (`runner: claude`, see [Claude
Code](#claude-code)), the Codex CLI (`runner: codex`, see
[Codex](#codex)) or the fake runner. A runner whose CLI is not on the
`PATH` that `jackstay run` captured cannot run: the run uses the agent's
`fallback` instead, or is refused, with `runner "codex" is not installed
(no codex on the PATH jackstay run captured)`, when there is none. In the
example below the reviewer runs on Codex when `codex` is installed, and
on Claude Code when it is not.

```yaml
version: 1
defaults: {agent: builder, budget_usd: 5}
agents:
  builder: {runner: claude}
  reviewer: {runner: codex, fallback: claude}
stages:
  - id: implement
    type: agent
    access: write
    prompt: prompts/implement.md
    produces: [notes]
  - id: verify
    type: command
    run: [go test ./...]
    on_fail: implement
  - id: review
    type: agent
    agent: reviewer
    access: read
    session: fresh
    prompt: builtin:review
    needs: [notes]
    result:
      verdict: [approve, changes_requested]
    on_result:
      changes_requested: implement
  - id: approve
    type: gate
    show: [diff, notes, verify]
```

| Key | Default | Meaning |
|---|---|---|
| `id`, `type` | | As above; `type` is `"agent"`. |
| `agent` | `defaults.agent` | A key of `agents`. One of the two is required. |
| `access` | | Required. `"read"` (no edits), `"write"` (edits inside the worktree) or `"full"` (unrestricted; needs `allow_full_access: true`). |
| `prompt` | | Required. A file under `.jackstay/`, as a relative path with `/` (no `..`), or `"builtin:spec"`, `"builtin:implement"` or `"builtin:review"`. `jackstay run` refuses a prompt file that is missing or a symbolic link. |
| `produces` | `[]` | Names of the artifacts the stage writes (like stage IDs). Each is produced by one stage, is not `"diff"` and is not the ID of a command stage. |
| `needs` | `[]` | Artifacts produced by earlier stages that the stage reads. |
| `session` | `"continue"` | `"continue"` resumes the stage's session when the run comes back to it; `"fresh"` starts a new one each time. |
| `network` | `"off"` | `"on"` lets the agent's shell reach the network. |
| `budget_usd` | `defaults.budget_usd` | What one visit may spend, in US dollars: more than 0, at most 10000, at most two decimal places (`5`, `0.50`). |
| `result` | none | One field and the values the agent may complete with, such as `{"verdict": ["approve", "changes_requested"]}`. Names use lowercase letters, digits and `_`. |
| `on_result` | none | Result values mapped to earlier stages the run goes back to. Needs `result`. |
| `on_fail`, `max_loops`, `timeout` | | As for command stages. `max_loops` caps the `on_fail` and `on_result` loops together. |

### Model and effort

An agent runs on its CLI's default model and effort unless it sets
`model` or `effort`:

```yaml
version: 1
agents:
  builder: {runner: claude, model: claude-haiku-4-5, effort: low}
  reviewer: {runner: codex, model: gpt-5.1-codex-mini, effort: medium}
stages:
  - {id: implement, type: agent, agent: builder, access: write, prompt: builtin:implement}
  - {id: review, type: agent, agent: reviewer, access: read, prompt: builtin:review}
```

- `model` is passed as written: Claude Code's `--model` (an alias such as
  `haiku`, or a full name), Codex's `-m`. It is letters, digits and
  `. _ : / [ ] -`, does not start with `-`, and is at most 128
  characters. jackstay does not check that the model exists; a name the
  CLI does not know fails the attempt.
- `effort` is one the runner accepts: for `claude`, `low`, `medium`,
  `high`, `xhigh` or `max` (`--effort`); for `codex`, `none`, `minimal`,
  `low`, `medium`, `high` or `xhigh` (`-c model_reasoning_effort=…`). An
  agent with a `fallback` needs an effort both runners accept (`low`,
  `medium`, `high` or `xhigh`).
- A model belongs to one runner, so an agent whose `fallback` is `claude`
  or `codex` cannot set `model`: give each runner its own agent instead.
- The fake runner accepts both and ignores them.
- There is no workflow-wide default: `defaults` has no `model` or
  `effort`, and `jackstay init` writes neither.

Both are kept in the workflow the run stores, and every attempt's
`attempt.requested` record carries them, so a resumed or retried attempt
gets the same ones.

### Claude Code

`runner: claude` runs Claude Code in print mode, one invocation per
attempt:

```
/path/to/claude -p --output-format stream-json --verbose
  --session-id <uuid>                  (a resumed turn: --resume <uuid>)
  --setting-sources= --strict-mcp-config
  --mcp-config <attempt>/claude-mcp.json --settings <attempt>/claude-settings.json
  <access flags> --allowedTools 'mcp__jackstay__*' --permission-prompts none
  [--max-budget-usd <left>] [--model <model>] [--effort <effort>] < prompt.md
```

> **Run live, briefly.** Everything here is built from recorded
> transcripts of Claude Code 2.1.326 and from what its binary says, and is
> tested against a stand-in program on every commit. It has also run live
> (Claude Code 2.1.326, `haiku`) in a throwaway repository: spec, implement
> and a sandbox probe, including a resume of the same session and a
> `kill -9` of the daemon mid-stage. The problems it found are fixed
> (see the changelog). The items marked *untested live* below
> were not exercised by it.

**Which claude.** `jackstay run` looks `claude` up once, when it creates
the run: the first regular executable file named `claude` in an absolute
directory of your `PATH`, skipping one inside jackstay's data directory
(where the worktrees are). The run records its real path (links
resolved: `runner_paths` in its first record) and every attempt launches
exactly that file, so an update that moves a version manager's link does
not change a run under way (and a run whose recorded version was removed
fails to start its next attempt: start a new run). A run's `PATH` keeps
only its absolute entries: an empty or relative entry such as `.` is
dropped when the run is created, for every stage, since it would be
looked up from the worktree, which the agent writes.

**Nothing that runs outside the sandbox may lie where the agent can
write.** Claude Code and Codex themselves run outside their sandboxes
(only the agent's shell is inside), and so do jackstay's tool server and
the `git` the agent CLI runs at startup. A sandboxed agent may write the
run's `TMPDIR` and, depending on the agent, the system's temporary
directories; if the next attempt ran a program from there, it would run
the agent's code with your rights. So, for Claude Code and Codex stages
with `read` or `write` access:

- `jackstay run` refuses an agent CLI whose path, any link followed on
  the way to it, or real path lies in the run's `TMPDIR`, in `/tmp`,
  `/private/tmp`, `/var/tmp` (or `/private/var/tmp`), or in jackstay's
  data directory, naming the directory (a version manager that keeps
  per-shell links under the temporary directory does this). Install the
  CLI elsewhere, or put a directory holding one elsewhere earlier on your
  `PATH`. The refusal does not fall back to the agent's `fallback`
  runner. `jackstay doctor` fails such a CLI too.
- Before every launch the attempt is refused, as one that cannot start,
  when jackstay's own executable (the tool server) lies there in the same
  way (a binary built by `go run`, say), when the recorded agent CLI does,
  or when the data directory itself lies in the run's `TMPDIR` or a
  system temporary directory (`jackstay doctor` warns of the last too):
  set `JACKSTAY_HOME` elsewhere, such as the default `~/.jackstay`.
- The agent CLI's `PATH` loses every entry that lies, or leads through a
  link, in those places; the stage's start says which in a warning
  (`jackstay show`). If the agent CLI needs a program found only there
  (`node` for an npm-installed `claude`, under a version manager's
  temporary directory), it fails to start, and the attempt fails as an
  agent that exited non-zero: put that program elsewhere on your `PATH`.
  A `PATH` with no entry left refuses the attempt.

Command stages and `access: full` are not checked: a command runs with
your rights anyway, and `full` has no sandbox.

**Your login, not your setup.** Claude Code uses your own login (your
subscription or API key, as `claude` on your machine does), and an agent
turn spends what a `claude -p` turn would. It loads no settings file of
yours or the repository's (`--setting-sources=`, an empty list: no user,
project or local settings) and none of your plugins, hooks or MCP servers
(`--strict-mcp-config`); only the settings file jackstay writes for the
attempt and your organization's managed settings apply. That also means
**the repository's `CLAUDE.md` is not read** (*untested live*), nor any
`CLAUDE.md` above the worktree; put what the agent must know in the
stage's prompt. Auto-memory is off (setting `autoMemoryEnabled:
false` and `CLAUDE_CODE_DISABLE_AUTO_MEMORY=1`), and no `CLAUDE_*` or
`ANTHROPIC_*` variable of the shell that ran `jackstay run` reaches it
(the run's environment is the allow-list of [run](#run)). Its only MCP
server is jackstay's tool server.

**Access and the sandbox.** Claude Code's own sandbox (macOS Seatbelt,
Linux bubblewrap) confines the agent's shell; its file tools are held to
the worktree by its permission mode, with no prompts (a denied action is
refused, and Claude is told so):

| `access` | Permission mode | Sandbox |
|---|---|---|
| `read` | `dontAsk`, without the Edit, Write and NotebookEdit tools; Bash allowed, in the sandbox | On; the worktree is not writable either |
| `write` | `acceptEdits` | On |
| `full` | `--dangerously-skip-permissions` | **Off** |

Every sandboxed turn sets `failIfUnavailable`, which asks Claude to exit
at startup if the sandbox cannot start (on Linux it needs `bubblewrap`
and `socat`), rather than run commands unsandboxed. That has not been
seen live (see "Untested live" below); an attempt that exits that way
without a result is resumed like any agent that exits non-zero, at most
three times, and then the run fails.

A sandboxed shell may write the worktree and temporary space but not the
repository's `.git` directory or the worktree's own `.git` file, nor
any entry at the top of jackstay's data directory but `worktrees`
(`inbox`, `replies`, `runs`, `blobs`, `ledger.log`, the daemon's `tmp`,
lock, log and markers, the repositories' `locks`), even when the data
directory lies in space the sandbox opens (which a launch refuses anyway:
see [Claude Code](#claude-code)). Temporary
space is Claude's own temporary directory and the `TMPDIR` of the shell
that ran `jackstay run`, so a `GOCACHE` or similar you pass in `env.pass`
under `$TMPDIR` works in the agent's shell. If that `TMPDIR` holds or
lies inside jackstay's data directory, your home directory, the
repository's `.git` (its `hooks` or `objects`, say) or the worktree's own
`.git`, or has a glob character (`*?[]{}()\`) in its path, it is not
made writable, and the stage's start says so in a warning (`jackstay
show`). Not refused: a `TMPDIR` that holds where a link among the home
secrets below leads, when that is outside your home (a dotfiles checkout
elsewhere, say); that secret is then writable. A sandboxed shell may not
read:

- the usual secrets under your home directory: `~/.ssh`, `~/.gnupg`,
  `~/.aws`, `~/.azure`, `~/.config/gcloud`, `~/.config/gh`,
  `~/.config/git/credentials`, `~/.docker/config.json`, `~/.kube`,
  `~/.netrc`, `~/.git-credentials`, `~/.npmrc`, `~/.pypirc`, `~/.pgpass`,
  `~/.vault-token`, `~/.terraform.d`, `~/.cargo/credentials(.toml)`,
  `~/.gem/credentials`, `~/.local/share/keyrings`, `~/Library/Keychains`,
  `~/.bash_history`, `~/.zsh_history`;
- the agents' own logins, settings and transcripts: `~/.claude` (except
  `~/.claude/shell-snapshots`, which Claude's shell runs before each
  command), `~/.claude.json` and `~/.codex`. Claude Code itself runs
  outside its sandbox, so its own login still works;
- jackstay's whole data directory: its journals, captured environments
  (`env.json`, which may hold secrets you passed), blobs, inbox, logs and
  other runs' worktrees; only the stage's own worktree is readable again.

These paths are given to the sandbox as real paths (links resolved), so
a `HOME` or `JACKSTAY_HOME` reached through a link is still denied, and a
home secret that is itself a link (as dotfile managers such as stow or
chezmoi make them) is denied both where it is and where it leads. So is
a link inside a secret directory (`~/.ssh/id_ed25519` kept elsewhere):
jackstay looks at every entry at the top of each secret, and then,
breadth first and at most 4 levels deep, lists up to 4,096 directories
below the top (files and links in a listed directory cost nothing more).
Links deeper than 4 levels are covered only by the directory's own deny,
which a sandbox that checks resolved paths may not apply to them.

A secret with more directories than that (a well-used `~/.claude` can
have them) does not stop the attempt, but its search is cut short, and
the attempt is warned: the warning is recorded with the attempt's start
(`attempt.started`, member `warnings`) and `jackstay show` prints it
under the attempt:

```
attempt implement.1.a1 exited 0  4m12s
  warning: /home/you/.claude has more than 4096 directories below its top level, so the search for links inside it stopped early: …
```

It means that a link in a directory jackstay did not list is not denied
where it leads: if it leads to a file kept outside the secret, the
sandboxed shell may read that file. Reading the secret itself stays
denied. If you keep links to private files deep inside such a directory,
move the targets under a path on the list above, or thin the directory
out.

A secret path, or a directory inside a secret, that jackstay may not
look into is left with its own deny (the sandboxed agent should not be
able to change its permissions, since the sandboxes count chmod as a
write: *untested live*), unless a link is on its way from your home directory
(`~/.config` a link, say, or `~/.ssh` itself a link to a directory you
cannot read), which stops sandboxed Claude attempts with a message
naming the link: make it a plain directory, or point it somewhere you
can read. One it cannot resolve or list for another reason (a link loop,
a disk error) stops sandboxed Claude attempts with a message naming it:
fix or remove it, or its ownership and permissions.

Other paths are readable: a credential stored elsewhere is not protected,
and the macOS keychain is guarded by the system, not by this list. Network
is off unless the stage says `network: on`, which allows every domain
(*untested live*).

**`access: full` means no sandbox.** The agent can read and write
anything your user can, run anything, and reach the network. jackstay
refuses `full` unless the workflow says `allow_full_access: true` at the
top, and the stage's access is in each attempt's journaled policy. A
workflow file comes from the repository: one from a repository you do not
trust is code you run, with your login, and `allow_full_access` in it
hands that repository your machine.

**A `.claude` in the worktree stops the stage.** Claude Code reads
settings, hooks, slash commands, skills and subagents (whose front matter
grants tools) from `.claude`, and any of them could change what the next
invocation may do. So, before **every** launch (a first attempt, a
resume, a nudge, an answer, a later visit), jackstay refuses the attempt
when anything in the worktree, at any depth, is named `.claude` in any
letter case (`.Claude` is the same directory on macOS), whether a
directory, a file or a link; when a link anywhere in the worktree names
such a component in its target; when a link resolves outside the
worktree, where jackstay does not check; when a link cannot be resolved
at all (dangling, a loop, or unreadable), so **a dangling link anywhere
in the worktree blocks Claude stages** until it is removed; or when the
worktree is itself a link. Only the worktree's own `.git` is not
searched, so it must be the file `git worktree add` made: a directory or
link in its place, or a link leading into it, is refused. A `.git`
directory deeper in the worktree is searched. A worktree of
more than 1,000,000 entries is refused too, as too large to check.
Nothing under `.claude` is
allowed: jackstay cannot vet what a command, skill or agent file grants,
and since Claude loads no project settings here (above), none of it would
be used anyway. The one exception is Claude Code's own: during a turn it
makes `.claude/.cc-writes` at the top of its working directory, where it
stages its file writes, so a top `.claude` that holds only that directory
is allowed (what is inside is checked like the rest of the worktree), and
jackstay's commits leave `.claude/.cc-writes` out. The run fails with `… could not start, so it is not
retried: … the worktree has .claude; …`. Remove `.claude` from the branch
the run starts from (or move what it holds), or, for one the agent wrote,
from the run's worktree, then `jackstay retry`.

In a turn, the agent cannot write `.claude` in the sandboxed accesses: the
sandbox denies the shell writing it, and the settings of every turn deny
the file tools it (`Edit(//<worktree>/.claude/**)`) and turn off all
hooks (`disableAllHooks: true`). The same settings deny the file tools
the worktree's `.git` file (`Edit(//<worktree>/.git)`), which says where
the worktree's git directory is.

**The worktree's `.git` must point home.** An agent CLI runs `git` in
its working directory when it starts, outside its sandbox. So before
every launch of Claude Code or Codex, jackstay checks that the
worktree's `.git` file names the administrative directory git registered
for the run's worktree, and that this directory's `commondir` names the
repository's own git directory; a `.git` pointed anywhere else (a git
directory the agent made, whose `config` could run a program) stops the
stage with `… could not start, so it is not retried: … the worktree's
link to its git directory: …`. Restore it with `git worktree repair
<worktree>` in the repository, then `jackstay retry`. With `access: full` the agent can write
it; the turn is not failed for that, but the next Claude launch in the
run refuses it, and a stage that completes commits it to the run's branch,
where you see it in `jackstay diff` before you merge.

The shell allow-list mode (holding the shell to `shell.allow` instead of
a sandbox) is not used with Claude Code, which sandboxes its own shell on
macOS and Linux.

**What still reaches a sandboxed agent (residue):**

- The agent can read any file of the repository's history that git can
  (it may not write `.git`).
- Files outside the denied paths listed above, including credentials kept
  elsewhere.
- *Seen live:* `--setting-sources=` keeps the login; the sandboxed shell
  runs with `~/.claude` denied; under `access: read` the shell can run
  `git` and read the worktree but not write it, cannot list `~/.ssh` or
  the data directory, and can write the run's `TMPDIR`; `--model` reaches
  Claude; `--resume` continues the session.
- *Untested live:* that `network: on` (`allowedDomains: ["*"]`) opens the
  network; that a stage's budget reaches Claude (`--max-budget-usd`);
  that `autoMemoryEnabled` from a `--settings` file is honoured; that
  `failIfUnavailable` from a `--settings` file makes Claude exit when its
  sandbox cannot start; that the `Edit(...)` deny rules cover Write and
  NotebookEdit; that Edit and Write are denied on the worktree's `.git`
  file; and that the repository's `CLAUDE.md` is skipped.

**Sessions and resumes.** jackstay chooses the session ID before launch
and journals it; a crash, an interrupt or a clean stop without
`jackstay_complete` resumes that session with `--resume`. A session Claude
no longer has (`No conversation found`) starts again fresh.

**Budget.** Claude reports what each invocation cost. With a
`budget_usd`, each invocation gets `--max-budget-usd` set to the visit's
budget less what its earlier invocations reported (at least one cent), and
once the visit's invocations together have spent the budget, an attempt
that ends without completing opens the budget gate instead of resuming.
An invocation that ends without its final `result` (killed, crashed or
lost) reports no cost, so after such an end the visit's spend can be less
than what Claude actually spent, and the budget can be overrun.

**How a turn ends** is read from Claude's final `result` line, not from
its exit status: success; a usage limit (the run waits until the reset
time Claude gives); the budget; a login problem (`auth`: the run fails,
and waits for you to log in and `jackstay retry`); a transient API error
(resumed); or an error.

### Codex

`runner: codex` runs the Codex CLI's non-interactive mode, one invocation
per attempt, with the prompt on stdin:

```
/path/to/codex exec --json --ignore-user-config --ignore-rules --skip-git-repo-check
  --disable plugins --disable apps --disable hooks --disable memories
  --disable remote_plugin --disable plugin_discovery_prefetch
  --disable skill_search --disable shell_snapshot
  -c skills.include_instructions=false -c skills.bundled.enabled=false
  -c allow_login_shell=false -c shell_environment_policy.inherit="core"
  -c shell_environment_policy.set.JACKSTAY_AGENT="1"
  -C <worktree> <sandbox for the stage's access>
  [-m <model>] [-c model_reasoning_effort="<effort>"]
  -c mcp_servers.jackstay.command="<jackstay>"
  -c mcp_servers.jackstay.args=["mcp","--attempt-dir","<attempt>"]
  -c mcp_servers.jackstay.default_tools_approval_mode="approve"
  -c mcp_servers.jackstay.tool_timeout_sec=900 - < prompt.md
```

A resumed turn is `codex exec -C <worktree> resume <the same flags>
<thread> -`.

> **Run live, briefly.** Everything here is built from recorded
> transcripts of Codex CLI 0.167.0, from what its binary says, and from
> `codex features list` loading the configuration jackstay writes, and is
> tested against a stand-in program on every commit. It has also run live
> (Codex 0.167.0, effort `low`) in a throwaway repository, as the
> reviewer of the default pipeline and in a sandbox probe, both with
> `access: read`. The items marked *untested live* below were not
> exercised by those runs.

**Which codex.** As for `claude`: `jackstay run` looks `codex` up once,
when it creates the run (the first regular executable file of that name in
an absolute directory of your `PATH`, outside jackstay's data directory),
records its real path in the run's first record (`runner_paths`), and
every attempt launches exactly it. The same rules keep it, jackstay
itself, the data directory and the agent's `PATH` out of space a
sandboxed agent may write (see [Claude Code](#claude-code)).

**Your login, not your setup.** Codex uses your own login (`codex login`,
as `codex` on your machine does), and a turn spends what a `codex exec`
turn would. It does not load your `~/.codex/config.toml`
(`--ignore-user-config`) or your execpolicy rules (`--ignore-rules`), and
your plugins, apps, hooks, memories and skills are turned off one by one,
since `--ignore-user-config` alone leaves them on. Its shell is not a
login shell (your dotfiles are not sourced), takes no shell snapshot, and
inherits only the core environment variables, plus `JACKSTAY_AGENT=1`,
set for it so that the CLI's refusal of decisions works in its shell too.
No `CODEX_*`, `OPENAI_*`,
`CLAUDE_*` or `ANTHROPIC_*` variable of the shell that ran `jackstay run`
reaches it (the run's environment is the allow-list of [run](#run)). Its
only MCP server is jackstay's tool server, with every tool approved
(`codex exec` refuses a tool call that would need a prompt).

**The repository's `AGENTS.md` is read.** Codex reads `AGENTS.md` (and
`AGENTS.override.md`) from the worktree, as it does anywhere; that is the
repository telling the agent how to work, like the stage's prompt.
*Untested live:* whether a personal `~/.codex/AGENTS.md` is still read
under `--ignore-user-config`.

**Access and the sandbox.** Codex sandboxes the commands its agent runs
(Seatbelt on macOS, its own Linux sandbox on Linux). Its three sandbox modes
cannot deny reading a file, so for `read` and `write` jackstay does not
pass `-s`: it defines a permissions profile, `jackstay`, in `-c`
overrides, and selects it (`default_permissions="jackstay"`).

| `access` | Sandbox |
|---|---|
| `read` | The profile, extending Codex's built-in `:read-only`: nothing is writable but the run's `TMPDIR` |
| `write` | The profile, extending `:workspace`: the worktree and temporary space are writable |
| `full` | `-s danger-full-access`: **no sandbox** |

The profile's filesystem table then says, by real path (links resolved):

- **read-only:** the repository's `.git` directory, the worktree's own
  `.git` file, and `.codex` and `.agents` in the worktree (Codex protects
  these three names under a writable root by itself too);
- **denied, reading included:** the same secrets under your home
  directory as for Claude Code (the list under [Claude
  Code](#claude-code): `~/.ssh`, `~/.aws`, `~/.netrc` and the rest), the
  agents' own logins and transcripts (`~/.codex`, `~/.claude` whole,
  `~/.claude.json`), each also where a link leads and where links inside
  it lead, found by the same search with the same limits and the same
  warning when a directory is too big to search whole; and jackstay's
  whole data directory, with only the stage's own worktree given back.

Codex itself runs outside its sandbox, so its own login in `~/.codex`
still works. Network is off unless the stage says `network: on`
(`permissions.jackstay.network.enabled`).

A path in that table that holds `*`, `?`, `[`, `]`, `{` or `}` would be
read by Codex as a pattern, not a name, so jackstay refuses the attempt
and names the path: rename the directory (your home, the repository, the
data directory or a secret's link target).

`access: full` is as for Claude Code: no sandbox at all, refused unless
the workflow says `allow_full_access: true`. The shell allow-list mode is
not used with Codex either.

**A `.codex` or `.agents` in the worktree stops the stage.** Codex reads
project configuration, hooks, rules, agents and skills from `.codex`, and
skills and plugin marketplaces from `.agents`. Before every launch
jackstay refuses the attempt when anything in the worktree, at any depth
and in any letter case, has one of those names, or a link could lead to
one, by the same walk and the same rules as for `.claude` (see [Claude
Code](#claude-code)): links that leave the worktree or cannot be resolved
are refused too, so **a dangling link anywhere in the worktree blocks
Codex stages**. The run fails with `… the worktree has .codex; …`.
Remove it from the branch, then `jackstay retry`. (A `.claude` directory
does not stop a Codex stage, nor `.codex` a Claude one: each runner
refuses what its own agent reads.)

**What still reaches a sandboxed agent (residue):**

- Everything the sandbox was not told to deny is readable: the rest of
  your home directory, credentials kept outside the listed paths, other
  repositories. The macOS keychain is guarded by the system, not by this
  list.
- Temporary space (`$TMPDIR`, `/tmp`) is writable under `access: write`:
  builds and tests need it, and Claude Code's sandbox leaves it writable
  too. Under `access: read` the run's `TMPDIR` (that of the shell that ran
  `jackstay run`) is writable too, so a reviewer can build and test; the
  same rules as for Claude decide whether it can be (see "Claude Code").
- The agent can read any file of the repository's history that git can.
- *Seen live* (`access: read`, a new thread): `codex exec` applies the
  profile with no `-s`; the agent's shell cannot list `~/.ssh` or the data
  directory, cannot write the worktree, can write the run's `TMPDIR`, and
  can run `git` and read the worktree inside the denied data directory;
  the shell works with `--disable shell_snapshot` and `~/.codex` denied;
  the tool server works.
- *Untested live:* that `exec resume` applies the profile; that
  `:workspace` (`access: write`) keeps `.git` read-only; that
  `network.enabled` opens and closes the network; where
  `-s danger-full-access` must stand on a resume; and that
  `shell_environment_policy.set` puts `JACKSTAY_AGENT=1` in the agent's
  shell.

**Threads and resumes.** Codex names its own thread: jackstay learns the
thread ID from the first line of the turn's output (`thread.started`) and
journals it (`attempt.session_bound`). A crash, an interrupt or a clean
stop without `jackstay_complete` resumes that thread with `exec resume`.
An attempt that ended before any thread was reported starts a fresh one.
A thread Codex no longer has (`no rollout found for thread id …`, which
Codex prints on its standard error only) starts again fresh.

**No budget.** Codex reports the tokens a turn used, which are journaled
and shown, but no cost, and it has no way to stop itself at an amount. A
stage Codex runs with a `budget_usd` (its own or `defaults.budget_usd`)
**runs with the budget unenforced**: the budget gate never opens for it.
Each such attempt says so, in its `attempt.started` record (`warnings`)
and under the attempt in `jackstay show`:

```
attempt review.1.a1 exited 0  3m40s
  warning: budget_usd 5 is not enforced for this stage: codex reports no cost and cannot cap its own spending (its tokens are still counted)
```

Budgets that jackstay enforces by itself come in milestone 3. Until then,
bound a Codex stage with its `timeout`.

**How a turn ends** is read from the turn's last `turn.completed`,
`turn.failed` or `error` line, not from the exit status: success; a
usage limit (`You've hit your usage limit…`: the run waits until the time
in `Try again at …` when the message has one, read in the run's time
zone (the `TZ` captured when the run started, as Codex itself reads it;
the machine's zone when there was none), else 15 minutes, doubling); a login problem (`auth`: the run fails,
and waits for you to `codex login` and `jackstay retry`); a network or
API failure after Codex's own retries (resumed); or an error. A turn that
was interrupted or killed prints none of these and is resumed as a crash
is. What Codex and the tools it runs print on standard error (on macOS,
`xcodebuild` and `xcrun` noise) does not decide how a turn ended once its
thread has started; it is in the attempt's `stderr.log`. Standard error
is read only when Codex exits with a failure before any thread started,
for the two things it says there alone: that it has no such thread to
resume (`resume_unavailable`, and a new session follows) and that it is
not logged in (`auth`). *Untested live:* the usage-limit and login
messages are taken from the binary, not from a recorded failure, and the
reset time's format and zone with them.

### The fake runner

`runner: fake` is a testing aid: an agent that follows a script instead of
running a model, so a workflow's stages, gates and loops can be tried end
to end without an account or any cost. It uses the same tools a real agent
does (`jackstay_note`, `jackstay_artifact_write`, `jackstay_complete`), and
its stage succeeds, fails or loops exactly as a real agent's would.

```yaml
version: 1
agents:
  bot: {runner: fake, scripts: fake}
stages:
  - id: spec
    type: agent
    agent: bot
    access: read
    prompt: builtin:spec
    produces: [spec]
  - id: approve-spec
    type: gate
    show: [spec]
  - id: implement
    type: agent
    agent: bot
    access: write
    prompt: builtin:implement
    needs: [spec]
  - id: verify
    type: command
    run: [grep -qx hello hello.txt]
```

`scripts: fake` names `.jackstay/fake/`. The script for an attempt is the
first of `<stage>.<visit>.<attempt>.json`, `<stage>.<visit>.json` and
`<stage>.json` there, so one file serves every visit unless a visit needs
its own. `jackstay run` sends the scripts with the run, as it does prompt
files: a run never reads them from the repository again. A script is a JSON
list of steps, each an object with one key. `.jackstay/fake/spec.json`:

```
[
  {"tool": {"name": "jackstay_note", "args": {"text": "read the README"}}},
  {"tool": {"name": "jackstay_artifact_write",
            "args": {"name": "spec", "content": "# Spec\n\nAdd hello.txt.\n"}}},
  {"tool": {"name": "jackstay_complete",
            "args": {"status": "done", "summary": "wrote the spec"}}}
]
```

and `.jackstay/fake/implement.json`, which edits the worktree as an agent
would:

```
[
  {"write_file": {"path": "hello.txt", "content": "hello\n"}},
  {"tool": {"name": "jackstay_complete",
            "args": {"status": "done", "summary": "added hello.txt"}}}
]
```

Other steps are `{"sleep": "200ms"}`, `{"exit": 3}`, `{"crash": true}`,
`{"emit": {...}}` (an event of the agent's stream), `{"wait_file":
"path"}` and `{"spawn": "shell command"}` (a process left running in a
session of its own, as a background tool would be: it keeps the attempt
held, see the straggler gate under [decide](#decide)). A stage whose agent completes `failed` fails, and goes to its
`on_fail` stage or fails the run; one that completes `blocked` asks a
person (see "Questions, results and budgets" below). An agent that stops
without completing, exits non-zero, crashes or is lost is resumed instead
(next section). With a script per attempt (`implement.1.1.json`,
`implement.1.2.json`, …) you can try that too: an `{"emit": {"kind":
"turn_ended", "reason": "transient"}}` step followed by `{"exit": 1}` is a
transient failure, and `"reason"` can also be `limit` (with `"reset_at"`,
an RFC 3339 time), `auth`, `budget`, `error` or `resume_unavailable`.

### When an agent attempt ends without done

An agent that ends its turn without calling `jackstay_complete` with
status `done` is not simply failed. jackstay picks it up again, in the same
session where the runner can resume one (the fake runner, Claude Code and
Codex), so the agent keeps what it had done and read:

| What happened | What jackstay does |
|---|---|
| It crashed, was lost (its shim died), exited non-zero, hit its `timeout`, or its turn ended in an error | Resumes the session after 10 s, then 1 min, then 5 min, with a short prompt saying the turn was interrupted. At most 3 times per stage visit; the 4th failure fails the run, which waits for `jackstay retry`. |
| It stopped cleanly without calling `jackstay_complete` | Resumes it at once with a reminder to call `jackstay_complete`. The second time in the same visit counts as a failure (the row above). |
| Its usage limit ran out | Waits until the limit resets (the time the agent gave, else 15 min, doubling up to 2 h when it happens again in a row), then resumes. Does not count toward the 3. |
| It could not resume its session | Starts a new session with the stage's prompt. Counts toward the 3. |
| It is not logged in | Fails the run at once: `log in to <runner>, then jackstay retry`. |
| Its turn ended on its budget | Opens a budget gate and waits: `jackstay decide <gate> extend` doubles the visit's budget and resumes the session; `stop` fails the stage (class `budget`), which follows `on_fail`. Does not count toward the 3. |
| It asked a question (or completed `blocked`) and the question is still open | Waits for the answer, without a nudge; the answer resumes the session (next section). |
| It could not be started at all (an unknown runner, a missing file) | Fails the run at once. |

The wait shows in `status`, under the stage (and on its own line in the
run list), and `attach` prints it as it happens:

```
 ▶ implement.1    agent    active    exit 1  1.2s
   resuming in 58s (2/3): transient, exit status 1
```

Other forms are `starting a fresh session in …`, `nudging the agent now:
…` and `waiting for the usage limit until <time> (in …): …`. `status
--json` has it as the stage's (and the run's) `retry`: `{attempt, mode,
at, count, max, class, reason, fresh}`. When the resumes are used up the
run's reason lists each failure and ends with `jackstay retry starts the
stage again`; `jackstay retry` starts a new visit of the stage with 3
resumes of its own. The visit continues the agent's session, so it keeps
its context once whatever stopped it (a login, a usage limit, a flaky
environment) is fixed, unless the stage says `session: fresh`.

Each resume is a new attempt (`implement.1.a2`, `implement.1.a3`, …) with
its own directory; it starts only once everything the previous attempt
started has exited, so two agents never work in the worktree at once. The
wait is in the journal, so it survives the daemon stopping: a restarted
daemon resumes on time, or at once if the time has passed.

### Questions, results and budgets

**An agent can ask a person.** `jackstay_ask_human` opens a gate of kind
`question`, named `<stage>.<visit>.q<n>`. The agent's call waits for the
answer (up to its `wait_seconds`, at most 600); a person answers with
`jackstay answer`, from any terminal, or at `attach`'s prompt:

```
$ jackstay gates
implement.1.q1  run_01m95v6qsa0f661ett1eg3779z  question  db1a41f9edf1a62a609821afcce6817554493a3303e949dbcd7a8d7f5fad1e80  english,french
  asks: Greet in English or French?
    1) english
    2) french
  jackstay answer implement.1.q1 english|french
$ jackstay status run_01m95v6qsa0f661ett1eg3779z
…
 ⏸ implement.1    agent    active    exit 0  25ms  open: jackstay answer implement.1.q1 english|french
   asks: Greet in English or French?
     1) english
     2) french
 · review         agent    pending
$ jackstay answer implement.1.q1 --choice 1
answered implement.1.q1 (run run_01m95v6qsa0f661ett1eg3779z)
```

Answered while the call waits, the agent gets the answer in the same
turn. If its turn ended first (it stopped waiting, or exited), the
attempt is *parked* on the question: no nudge, nothing counted, no timer.
The answer then resumes the same session, with a prompt that carries it:

```
You are working in jackstay run run_01m95v6qsa0f661ett1eg3779z, stage "implement", visit 1.

A person answered your question.

Question: Greet in English or French?

Answer: english

Continue the stage with this answer. When you are finished call
jackstay_complete with status done, blocked or failed.
```

Every answer of the visit is also in later attempts' `jackstay_context`.
An agent that fails while its question is open (it crashed, say) is
resumed as usual, but only once the question is answered. Cancelling the
run, or the stage ending anyway, withdraws an open question.

**`blocked` asks too.** An agent that completes `blocked` opens a question
gate whose question is `blocked: <its summary>`; the answer resumes it the
same way:

```
$ jackstay gates
implement.1.q1  run_01m95v8csbgt3zt3qdrfvmzsw2  question  a7fb3e3efcaac14b6deafe82d9cc3683f5c869ac9b37c6265bceb9eb35311b11
  asks: blocked: which file should say hello?
  jackstay answer implement.1.q1 "<answer>"
$ echo "hello.txt" | jackstay answer implement.1.q1 -
answered implement.1.q1 (run run_01m95v8csbgt3zt3qdrfvmzsw2)
```

A question with options takes one of them, by its text or its number
(`--choice N`); one without takes any text up to 16 KiB, `-` reading it
from stdin.

**A result can send the run back.** A stage with `result` and
`on_result` goes back to the stage its result names, after its own work
is committed: a review that completes with `verdict: changes_requested`
sends the run back to `implement`. Each loop counts against the stage's
`max_loops` (default 3, shared with `on_fail`); past it the run fails with
a reason naming the loop, and rests for `jackstay retry`.

**A stage the run comes back to continues its session**, unless it says
`session: fresh`. Its next visit resumes the previous visit's session with
a prompt saying why it is back: the result and summary that sent the run
back and the artifacts written (`on_result`), the failing commands and
the end of their output (`on_fail`), a rejection's comment (`on_reject`),
or `jackstay retry`. The same text is the `feedback` of its
`jackstay_context`, for a fresh session too:

```
You are back in jackstay run run_01m95v6qsa0f661ett1eg3779z, stage "implement", now visit 2.
The session holds your earlier work on this stage; the worktree may have
changed since.

Stage visit review.1 sent the run back here with its result: verdict=changes_requested.

Its summary:
needs an exclamation mark

It wrote the artifacts review; read them with jackstay_context.

Do the stage again with this in mind. When you are finished call
jackstay_complete with status done, blocked or failed.
```

**A budget asks before it stops the stage.** When an agent's turn ends on
its budget (`budget_usd`), the visit waits on a gate of kind `budget`:

```
$ jackstay gates
implement.1.a1.budget  run_01m95v8csbgt3zt3qdrfvmzsw2  budget  1bc24d6f088d968b3c5d2b09e4f56989e6e313e2c105ad73e054ce53150fa49b  extend,stop
  asks: implement.1.a1's turn ended on its budget of $2: extend it to $4 and resume, or stop the stage?
  jackstay decide implement.1.a1.budget extend|stop
$ jackstay decide implement.1.a1.budget extend
decided implement.1.a1.budget: extend (run run_01m95v8csbgt3zt3qdrfvmzsw2)
```

`extend` doubles the visit's budget (at most $10000), journals it as
`budget.extended`, and resumes the session with it; `stop` fails the
stage (class `budget`), which follows `on_fail` or fails the run.

The budget gate opens on what the agent reports it spent, so it never
opens for a stage Codex runs: Codex reports tokens but no cost. Such a
stage runs with its `budget_usd` unenforced, and each of its attempts is
warned of it (see [Codex](#codex)).

A `done` completion is refused until every artifact the stage `produces`
has been written with `jackstay_artifact_write`.

### Mistakes are reported with the line and column

```
$ jackstay run "Make greet excited"
jackstay run: the workflow: /private/tmp/demo/repo/.jackstay/workflow.json:2:28: stage "change": unknown type "comand"; did you mean "command"?
```

## Commands

```
$ jackstay help
usage: jackstay <command> [arguments]

Commands:

  init [--force] [--check CMD]...                            write the default workflow and prompts into .jackstay/
  run [--workflow FILE] [--detach] "<intent>"                start a run in this repository
  status [--all] [--json] [run]                              list runs, or one run's stages
  attach <run>                                               follow a run; prompt at its gates
  gates [--json] [run]                                       list open gates
  approve <gate> [--run RUN] [--comment TEXT]                approve a gate
  reject <gate> [--run RUN] --comment "<why>"                reject a gate
  decide <gate> <choice> [--run RUN] [--comment TEXT]        answer a gate with one of its options (succeeded, failed, rerun; extend, stop)
  answer <gate> <text|-> [--run RUN] [--choice N]            answer an agent's question
  show [--json] <run>                                        show a run and its attempts
  diff [--raw] <run> [gate]                                  print a gate's patch, or the run's change so far
  log [--raw] <run>                                          print a run's journal
  verify [--repo DIR] [--ref REF] [run]                      check the journals, blobs and commits
  cancel <run> [--reason TEXT]                               cancel a run
  retry [--fresh] <run> [stage]                              retry a failed run
  clean [--all] [--force] [--dry-run] [run...]               remove the worktrees, refs and merged branches of runs that have ended
  up                                                         start the daemon
  down                                                       stop the daemon and keep it stopped
  doctor [--json]                                            check git, the data dir, the agent CLIs and this repository's workflow
  version                                                    print the version

Run by jackstay itself:

  daemon               run the daemon for $JACKSTAY_HOME (default ~/.jackstay);
                       commands start it when they need it
  shim <attempt-dir>   supervise one child process (started by the daemon)

Exit codes: 0 ok, 1 error, 2 usage, 3 refused.
```

**Exit codes:** `0` ok; `1` error (not found, I/O, a run that failed while
you followed it, a gate that is no longer open); `2` usage (a wrong flag
or argument); `3` refused (the daemon or the CLI declined: the run is
over, or the caller is inside a stage).

A run can be named by its full ID, its branch, or any part of the start
or the end of its ID that matches only one run. The end is the easy one:
the last four characters are in the branch name, so `s5pk` names the run
on `jackstay/make-greet-excited-s5pk`.

Flags may come before or after the other arguments.

### init

```
jackstay init [--force] [--check CMD]...
```

Sets up the git repository you are in (it needs a commit, as `run` does):
writes, at its root, `.jackstay/workflow.yaml` with the default pipeline
and `.jackstay/prompts/spec.md`, `implement.md` and `review.md` with the
built-in prompts, for you to edit. See [Setting up a
repository](#setting-up-a-repository). It does not start or contact the
daemon.

- `--check CMD`: a command for the `verify` stage, instead of the detected
  ones. Repeat it for several, in order.
- `--force`: overwrite those four files if they exist. Nothing else is
  touched.

It refuses, writing nothing, when any of the four files exists (without
`--force`), when `.jackstay/workflow.json` exists (even with `--force`:
two workflow files is an error), when `.jackstay` or `.jackstay/prompts`
is a symbolic link, and when nothing is detected and no `--check` is given.

### run

```
jackstay run [--workflow FILE] [--detach] "<intent>"
```

Starts a run in the git repository you are in, from its current `HEAD`.
Starts the daemon if none is running. In a terminal it follows the run as
`attach` does; with `--detach`, or without a terminal, it prints the run
and returns.

- `--workflow FILE`: use FILE instead of `.jackstay/workflow.yaml` or
  `.jackstay/workflow.json`; it is read as YAML if the name you give ends
  in `.yaml` or `.yml`, even when it is a link to a file named otherwise.
  With neither file and no `--workflow`, the run uses the built-in default
  pipeline (see [Without a workflow file](#without-a-workflow-file)).
- `--detach`: do not follow the run.

```
$ jackstay run --detach --workflow /tmp/demo/slow.json "Long soak test"
run_01m94zzfn1z47pw7nbp5w3vyy7  branch jackstay/long-soak-test-vyy7  from 44103b5
```

If your checkout has uncommitted changes, they are not part of the run:
it starts from `HEAD`.

### status

```
jackstay status [--all] [--json] [run]
```

With no run, one line per run, from every repository: ID, status, current
stage, open gates and intent. Runs that ended more than a day ago are left
out unless you pass `--all`.

```
$ jackstay status
run_01m94zzae7338mqszeq4h7s5pk  running  review.1  blocked:review.1  Make greet excited
```

`blocked:` means the run is waiting for a person; `gate:` means a gate is
open while a step still runs.

With a run, its stages:

```
$ jackstay status run_01m94zzae7338mqszeq4h7s5pk
run run_01m94zzae7338mqszeq4h7s5pk
status running, waiting on review.2
intent Make greet excited
repo /private/tmp/demo/repo
branch jackstay/make-greet-excited-s5pk
base 44103b5a8627559f423f5e5c4137f5a233193601
head 2358d7093056e03b6fc507ccc1f79be725b27675
 ✔ change.1       command  succeeded exit 0  16ms  commit 2358d70
 ✔ test.1         command  succeeded exit 0  14ms  commit 2358d70
 ✖ review.1       gate     failed    rejected keep the old wording for the default  reject
 ✔ change.2       command  succeeded exit 0  8ms  commit 2358d70
 ✔ test.2         command  succeeded exit 0  8ms  commit 2358d70
 ⏸ review.2       gate     active    open: jackstay approve review.2
 · ship           command  pending
```

Marks: `✔` succeeded, `✖` failed, `▶` running, `⏸` waiting for you, `■`
cancelled, `·` not reached yet. Run statuses are `running`, `failed` (it
waits for `retry`), `completed` and `cancelled`.

A failed run's `reason` names the stage and, in brackets, how it failed:
`exit` (a command exited non-zero), `timeout` (the stage ran past its
`timeout`) or `rejected` (a person rejected the gate). For example,
`reason check.1 failed (exit)`. An agent stage that is waiting to be
resumed shows the wait under it (see "When an agent attempt ends without
done").

`--json` prints the same as JSON, for scripts (abridged):

```
$ jackstay status --json run_01m94zzae7338mqszeq4h7s5pk
{
  "run": "run_01m94zzae7338mqszeq4h7s5pk",
  "status": "completed",
  "stage": "ship",
  "visit": 1,
  "blocked": false,
  "open_gates": [],
  "intent": "Make greet excited",
  …
  "sealed": true,
  "stages": [
    {
      "stage": "change",
      "visit": 1,
      "kind": "command",
      "result": "succeeded",
      "attempt": "change.1.a1",
      "code": 0,
      "duration": "16ms",
      "commit": "2358d7093056e03b6fc507ccc1f79be725b27675",
      "entered": "2026-12-06T06:17:01.825829Z"
    },
    …
```

With nothing to list, `status` prints nothing on stdout and a hint on
stderr (`no runs yet; start one with: jackstay run "<intent>"`).

`status` reads the journals directly: it works with the daemon stopped.

### attach

```
jackstay attach <run>
```

Prints the run's history, then follows it as it goes. In a terminal it
prompts at each open gate (`[a]pprove [r]eject [v]iew [d]etach`); `r` asks
for a reason, and `v` prints what the gate shows: the changed files and the
patch, the results of command stages, and the text of the artifacts it
names. Without a terminal it prints the command that answers the
gate and returns:

```
$ jackstay attach run_01m94zzae7338mqszeq4h7s5pk
stage change.1 entered (command)
attempt change.1.a1 exited 0
stage change.1 succeeded, commit 2358d70
stage test.1 entered (command)
attempt test.1.a1 exited 0
stage test.1 succeeded, commit 2358d70
stage review.1 entered (gate)
gate review.1 opened (approval)
gate review.1 open: jackstay approve review.1
```

It exits 0 when the run completes or you detach, and 1 if the run fails.

### gates

```
jackstay gates [--json] [run]
```

Lists open gates: gate, run, kind, the digest of what it shows, and the
choices.

```
$ jackstay gates
review.1  run_01m94zzae7338mqszeq4h7s5pk  approval  e67b85ef28168a232588e0f52a06d106c5b5e8b592ed93e18bb5cd3d641e6cc6  approve,reject
```

`approval` gates come from gate stages. `ambiguous` gates come from a
run-once stage whose outcome a crash left unknown (see `decide`).
`question` gates are an agent's questions, and `budget` gates an agent
stage's budget running out; for these `gates` also prints what they ask,
the options, numbered, and the command that answers them (see "Questions,
results and budgets"). With no
gate open, `gates` prints nothing on stdout and `no open gates` on stderr.

### approve, reject

```
jackstay approve <gate> [--run RUN] [--comment TEXT]
jackstay reject <gate> [--run RUN] --comment "<why>"
```

Answer an approval gate. `reject` needs a reason; it is recorded and, with
`on_reject`, the run goes back to that stage. Gate IDs like `review.1`
repeat across runs, so when the same gate is open in more than one run,
say which with `--run`.

```
$ jackstay reject review.1 --comment "keep the old wording for the default"
rejected review.1 (run run_01m94zzae7338mqszeq4h7s5pk)
$ jackstay approve review.2 --comment "looks good"
approved review.2 (run run_01m94zzae7338mqszeq4h7s5pk)
```

The decision is durable as soon as the command returns, even if the
daemon was down: the CLI starts it, and if it cannot, the decision waits
in the daemon's inbox and the CLI says so.

From inside a stage (where `JACKSTAY_AGENT=1`), decisions are refused:

```
$ JACKSTAY_AGENT=1 jackstay approve review.1
jackstay approve: refusing to record a decision from inside an agent session (JACKSTAY_AGENT=1): gates are for people
[exit 3]
```

### decide

```
jackstay decide <gate> <choice> [--run RUN] [--comment TEXT]
```

Answers a gate with one of its own choices. You need it for **ambiguous**
gates: when a stage marked `"idempotent": false` was cut off by a crash and
jackstay cannot tell whether its commands finished, it asks instead of
guessing. The choices are `succeeded` (it did finish: go on), `failed` (it
did not: fail the stage) and `rerun` (run it again).

```
$ jackstay status run_01m94zzqm4rtn2a43b1jtvj7s0
run run_01m94zzqm4rtn2a43b1jtvj7s0
status running, waiting on deploy.1.a1
…
 ⏸ deploy.1       command  active    5.8s  open: jackstay decide deploy.1.a1 succeeded|failed|rerun
$ jackstay approve deploy.1.a1
jackstay approve: gate deploy.1.a1 takes succeeded, failed or rerun, not approve: jackstay decide deploy.1.a1 succeeded|failed|rerun
[exit 2]
$ jackstay decide deploy.1.a1 rerun --comment "the deploy script is safe to repeat"
decided deploy.1.a1: rerun (run run_01m94zzqm4rtn2a43b1jtvj7s0)
```

Budget gates (`extend` or `stop`) and straggler gates (`recheck` or
`fail`, below) are answered with `decide` too. A question is answered with
`answer`; `decide` on one says so.

**Straggler gates.** A step can start a process that outlives it: a
server put in the background, say. While such a process holds the
attempt's `child.lock`, jackstay cannot tell that the step is over, and
runs nothing in the worktree (git there could race the process). Past the
stage's `timeout` it asks you:

```
$ jackstay gates
serve.1.a1.straggler  run_01m968ra99yy0n467yjwq04djq  straggler  1d81de58…  recheck,fail
  asks: attempt serve.1.a1 exited (code 0), but a process it started still holds …/attempts/serve.1.1/child.lock past the stage timeout (1s), so nothing can run in the worktree. Find it with: lsof …/attempts/serve.1.1/child.lock, stop it, then choose recheck; or choose fail to fail the stage and the run now (jackstay retry later runs beside it if it still runs)
  jackstay decide serve.1.a1.straggler recheck|fail
$ jackstay decide serve.1.a1.straggler recheck
decided serve.1.a1.straggler: recheck (run run_01m968ra99yy0n467yjwq04djq)
```

Find the process with the `lsof` command, stop it, then `recheck`: the
attempt ends as soon as the lock is free, as a timeout (the stage ran past
it), so the stage's `on_fail` applies, or the run fails and waits for
`jackstay retry`. If the process is
still there three seconds after a `recheck`, the gate opens again
(`serve.1.a1.straggler.2`). `fail` gives up: the attempt is recorded lost
and the run fails at once, whatever the stage's `on_fail` says, since the
process may still be changing the worktree. A `jackstay retry` after that
starts the stage beside the process if it still runs: stop it first.

### answer

```
jackstay answer <gate> <text|-> [--run RUN] [--choice N]
```

Answers an agent's question gate: with one of its options (as text, or
its number with `--choice N` or as the text), or, for a question without
options, with any text of at most 16 KiB (`-` reads it from stdin). The
answer is bound to the question it answers: the CLI echoes the gate's
digest, and an answer to a question that changed is refused. Like the
other decisions it is refused inside an agent session.

```
$ jackstay answer implement.1.q1 green
jackstay answer: gate implement.1.q1 takes english or french (or its number), not "green"
usage: jackstay answer <gate> <text|-> [--run RUN] [--choice N]
[exit 2]
$ jackstay answer implement.1.q1 --choice 1
answered implement.1.q1 (run run_01m95v6qsa0f661ett1eg3779z)
```

`attach` prompts at an open question even while the agent's turn runs:
an option or its number, or free text; an empty line detaches.

### show

```
jackstay show [--json] <run>
```

The run's summary and each attempt with its commands and output:

```
$ jackstay show run_01m94zzae7338mqszeq4h7s5pk
run run_01m94zzae7338mqszeq4h7s5pk
status running, waiting on review.1
…
created 2026-12-06T06:17:01Z
attempt change.1.a1 exited 0  16ms
  $ sed -i.bak 's/world}"/world}!"/' greet.sh
  $ rm greet.sh.bak
  | ### jackstay: [1/2] sed -i.bak 's/world}"/world}!"/' greet.sh
  | ### jackstay: [2/2] rm greet.sh.bak
attempt test.1.a1 exited 0  14ms
  $ sh test.sh
  | ### jackstay: [1/1] sh test.sh
  | ok: greet
```

The `### jackstay:` lines are markers jackstay writes before each command,
so you can tell which command printed what.

An attempt jackstay warned about when it launched it has the warning
under it, marked `warning:` (in `--json`, as `warnings`); see
[Claude Code](#claude-code) for the one there is today.

For an attempt that failed, `show` also prints the end of its stderr,
marked `!` (in `--json`, as `stderr_tail`):

```
$ jackstay show run_01m951jp90kq29fzgqfrdh46xr
…
attempt check.1.a1 exited 1  11ms
  $ echo checking
  $ echo 'config.yaml: no such file' >&2; exit 1
  | ### jackstay: [1/2] echo checking
  | checking
  | ### jackstay: [2/2] echo 'config.yaml: no such file' >&2; exit 1
  ! config.yaml: no such file
```

Both are stored as blobs that the journal cites and `verify` checks, with
every `env.secret` value replaced by `[env.secret NAME]`; when any was,
`show` adds a line such as `2 secret values masked (TOKEN)` (in `--json`,
`scrubbed`, by name). An attempt still running, or one recorded before
jackstay stored stderr, has its stderr read from the attempt's
`stderr.log` (see [Where things live](#where-things-live-and-cleaning-up)).

After the attempts, `show` prints each artifact the run's agents wrote, at
its latest version, with its first lines (in `--json`, `artifacts`, with
the text):

```
artifact spec (40 bytes)
  | # Spec
  |
  | Add hello.txt saying hello.
```

In a terminal, control characters in an agent's text are printed as
escapes such as `\x1b`, as they are in diffs, so that text cannot repaint
the screen or imitate a prompt.

### diff

```
jackstay diff [--raw] <run> [gate]
```

With a gate, the exact patch that gate showed (stored when it opened).
Without one, the run's change from its base commit to its branch now:

```
$ jackstay diff run_01m94zzae7338mqszeq4h7s5pk review.1
diff --git a/greet.sh b/greet.sh
index 5c379e74b2a3beb004d4746a90bb29a895647480..ea19bb22125978b778f4fa9c3df0139f1c442faf 100644
--- a/greet.sh
+++ b/greet.sh
@@ -1,2 +1,2 @@
 #!/bin/sh
-echo "hello, ${1:-world}"
+echo "hello, ${1:-world}!"
```

With no changes it prints nothing and says `no changes` on stderr. On a
terminal, control characters in the output are made visible so a file
cannot rewrite your screen; `--raw` prints the bytes as they are.

### log

```
jackstay log [--raw] <run>
```

The run's journal, one record per line: sequence number, time, type, the
stage or gate, who did it, and the record's data (abridged):

```
$ jackstay log run_01m94zzae7338mqszeq4h7s5pk
1 2026-12-06T06:17:01.742502Z run.created - by=uid:501 via=cli {"workflow":{"version":1,"defaults":{"timeout":"45m0s"},…
2 2026-12-06T06:17:01.753916Z effect.requested run.worktree {"kind":"worktree","params":{"path":"/tmp/demo/home/worktrees/run_01m94zzae7338mqszeq4h7s5pk",…
…
22 2026-12-06T06:17:03.180217Z gate.decided review.1 by=uid:501 via=cli {"gate":"review.1","choice":"reject","seen":"e67b85ef…","comment":"keep the old wording for the default"}
23 2026-12-06T06:17:03.187448Z stage.failed review.1 {"class":"rejected","reason":"keep the old wording for the default"}
24 2026-12-06T06:17:03.190347Z stage.entered change.2 {"kind":"command","from":{"stage":"review","visit":1,…
…
53 2026-12-06T06:17:04.942156Z run.completed - {"head":"2358d7093056e03b6fc507ccc1f79be725b27675"}
```

`by=uid:501` is the OS user who owned the command file, which is how
jackstay records who decided. `--raw` prints the stored lines exactly:
each is `<sha256> <json>`, the hash of the JSON that follows, and each
record names the previous record's hash. The format is specified in
[journal-format.md](journal-format.md).

### verify

```
jackstay verify [--repo DIR] [--ref REF] [run]
```

Checks the ledger and the runs' journals (every hash and link, anchors,
seals, a replay of the run's history), that every stored blob matches its
digest, and that every commit the journal records exists with jackstay's
trailers. It also walks the run's branch: a commit there that claims the
run but names no record of its journal means the journal was rewritten
after that commit was made, and verify fails. With no run it checks all of
them.

- `--repo DIR`: check commits in this repository, instead of the one the
  journal names. Without it, a repository that is not at hand gives the
  note `commits not checked`.
- `--ref REF`: also hold the commits of `REF` against the journal. A
  branch you pushed is a copy of the record that has left your machine:
  `jackstay verify --ref origin/jackstay/make-greet-excited-s5pk <run>` in
  a clone that has it catches a journal rewritten since the push.

```
$ jackstay verify
ledger.log ok  16 records
run_01m94zzae7338mqszeq4h7s5pk ok  53 records, 2 anchors, sealed, 8 blobs, 1 commit
run_01m94zzdyc8fttry7xm91t8nqm ok  18 records, 0 anchors, sealed, 4 blobs, 0 commits
run_01m94zzfn1z47pw7nbp5w3vyy7 ok  10 records, 0 anchors, sealed, 3 blobs, 0 commits
run_01m94zzqm4rtn2a43b1jtvj7s0 ok  16 records, 1 anchor, sealed, 3 blobs, 0 commits
```

It exits 1 and names the first bad record if anything does not check out.
From the crash demo, after one byte of a journal was changed:

```
run_01m94zwf9myfpdefa77p0wnkp8 FAIL runs/run_01m94zwf9myfpdefa77p0wnkp8/events.log: record seq 3 is bad: hash mismatch: frame says 54e0dfaf…, record hashes to b382262f…
```

In each line, `anchors` counts the times the run's latest hash was copied
into the ledger (after each gate decision and each daemon start), which is
how a journal cut short is caught. `sealed` means the run is over and its
journal is closed; `open` means it is still going. The commits jackstay
made carry the journal's hash at that point:

```
$ git log --format='%h %an <%ae> %s%n%(trailers:only)' -2 jackstay/make-greet-excited-s5pk
2358d70 Dev <dev@example.com> jackstay: change (visit 1)
Jackstay-Run: run_01m94zzae7338mqszeq4h7s5pk
Jackstay-Stage: change
Jackstay-Effect: change.1.commit
Jackstay-Journal: 65cbb737ede5b886370a35831ce6cc7d778d774e5867b756ec69712813eb0696

44103b5 Dev <dev@example.com> jackstay workflow
```

The author is you, as your git config says (or as git works it out when
the config does not say); the committer is `jackstay`. A stage that
changes nothing makes no commit, which is why only `change.1` has one
here.

### cancel

```
jackstay cancel <run> [--reason TEXT]
```

Stops a run. A running step is interrupted, then terminated if it does not
stop (this takes a few seconds), and the run ends as `cancelled`.

```
$ jackstay cancel run_01m94zzfn1z47pw7nbp5w3vyy7 --reason "not today"
cancel requested for run_01m94zzfn1z47pw7nbp5w3vyy7
$ jackstay status run_01m94zzfn1z47pw7nbp5w3vyy7
run run_01m94zzfn1z47pw7nbp5w3vyy7
status cancelled
reason not today
…
 ■ soak.1         command  cancelled exit 143  7.3s
```

Gates still open when a run is cancelled close as `superseded`, but for
a straggler gate: a cancel waits until nothing a step started still runs,
and if a process a stopped step started holds the attempt open (it put
itself in a session of its own), a straggler gate opens at once. Stop the
process and `jackstay decide <gate> recheck`, or `fail` to give the
attempt up (the process may go on changing the worktree); the run is then
cancelled.

### retry

```
jackstay retry [--fresh] <run> [stage]
```

Starts a failed run again: from the stage that failed, or from `stage`
(also `--stage STAGE`), which must not come after it. A retry uses the
workflow and environment captured when the run started: edits to the
workflow file, or to your shell, since then do not apply. To use them,
start a new run.

Without `--fresh` the worktree is kept as the failed attempt left it. An
agent stage continues its session from its previous visit, told that the
run was retried (unless it says `session: fresh`, or its runner cannot
resume).

```
$ jackstay status run_01m94zzdyc8fttry7xm91t8nqm
run run_01m94zzdyc8fttry7xm91t8nqm
status failed
reason check.1 failed (exit)
…
 ✖ check.1        command  failed    exit 1  17ms
$ jackstay retry run_01m94zzdyc8fttry7xm91t8nqm check
retried run_01m94zzdyc8fttry7xm91t8nqm
$ jackstay status run_01m94zzdyc8fttry7xm91t8nqm
…
 ✖ check.1        command  failed    exit 1  17ms
 ✔ check.2        command  succeeded exit 0  16ms  commit 44103b5
```

With `--fresh` the stage starts over from a clean tree. jackstay first
keeps what the failed attempt left as a commit under
`refs/jackstay/<run>/failed/<attempt>`, then resets the worktree and the
run's branch to where the stage starts (the run's last stage commit) and
removes untracked files (ignored files stay), and only then enters the stage. An agent stage
starts a new session, with the stage's prompt, the run's notes and
artifacts, and feedback that names the failure, the snapshot ref and the
commit it was reset to. Each step is journaled before it is done, so a
daemon that dies between the snapshot and the reset keeps the snapshot
and finishes the reset when it restarts.

```
$ jackstay status run_01m96d0zxatnmd7pyk89qa35m1
run run_01m96d0zxatnmd7pyk89qa35m1
status failed
reason build.1 failed (exit)
…
 ✖ build.1        command  failed    exit 1  14ms
$ jackstay retry --fresh run_01m96d0zxatnmd7pyk89qa35m1
retried run_01m96d0zxatnmd7pyk89qa35m1 (fresh)
$ jackstay status run_01m96d0zxatnmd7pyk89qa35m1
…
 ✖ build.1        command  failed    exit 1  14ms
 ✔ build.2        command  succeeded exit 0  17ms  commit bca647f
$ git for-each-ref refs/jackstay
df56f2fa45358f2ddd08340900dbc7287ffc8ac0 commit	refs/jackstay/run_01m96d0zxatnmd7pyk89qa35m1/failed/build.1.a1
$ git show --stat --format=%s refs/jackstay/run_01m96d0zxatnmd7pyk89qa35m1/failed/build.1.a1
jackstay: snapshot of failed attempt build.1.a1

 half.txt | 1 +
 1 file changed, 1 insertion(+)
```

`--fresh` needs a stage to have been entered: a run that failed making
its worktree has nothing to reset (retry it without `--fresh`).

A retry, fresh or not, is refused while a process the failed run started
still holds one of its attempts open (its `child.lock`): it could still
change the worktree. The refusal names the lock and the `lsof` command
that finds the process; stop it and retry.

A run that is over cannot be retried:

```
$ jackstay retry run_01m94zzdyc8fttry7xm91t8nqm
jackstay retry: refused: run run_01m94zzdyc8fttry7xm91t8nqm is over (run_sealed)
[exit 3]
```

### clean

```
jackstay clean [--all] [--force] [--dry-run] [run...]
```

Removes what runs that have ended left in your repository: the run's
worktree (`git worktree remove`), its refs under
`refs/jackstay/<run>/` (the snapshots `retry --fresh` keeps), and its
branch if it is merged into the repository's `HEAD`. `--force` deletes an
unmerged branch too. For a failed run it also removes
`runs/<run>/env.json`, where the values your workflow's `env.secret`
names were kept so that `retry` could use them, after rewriting the
run's attempt logs and spooled tool calls with those values masked:
without its worktree the run cannot be retried. A run that completed or was cancelled can be
cleaned, and one that failed and rests; a run that is still going is
refused by name, as is a failed run while a process it started still
holds one of its attempts open. `--all` takes every run in the data
directory and skips, saying so, those it may not touch. `--dry-run` says
what would be done and does nothing.

A run that has ended, however it ended, is refused while a process it
started still holds one of its attempts open: a cancel whose straggler
gate you answered `fail` ends the run with the process possibly still
running in the worktree. Stop it (the refusal names the `lsof` command)
and clean again. Clean also refuses a run whose journal names a branch
outside `jackstay/` or a worktree other than
`<data dir>/worktrees/<run>`; `--force` does not lift that.

```
$ jackstay clean --dry-run 35m1
run_01m96d0zxatnmd7pyk89qa35m1: would remove the worktree /Users/you/.jackstay/worktrees/run_01m96d0zxatnmd7pyk89qa35m1
run_01m96d0zxatnmd7pyk89qa35m1: would delete 1 ref under refs/jackstay/run_01m96d0zxatnmd7pyk89qa35m1/
run_01m96d0zxatnmd7pyk89qa35m1: would keep the branch jackstay/build-it-35m1: it is not merged into /Users/you/src/greet's HEAD (--force deletes it)
$ jackstay clean 35m1
run_01m96d0zxatnmd7pyk89qa35m1: removed the worktree /Users/you/.jackstay/worktrees/run_01m96d0zxatnmd7pyk89qa35m1
run_01m96d0zxatnmd7pyk89qa35m1: deleted 1 ref under refs/jackstay/run_01m96d0zxatnmd7pyk89qa35m1/
run_01m96d0zxatnmd7pyk89qa35m1: kept the branch jackstay/build-it-35m1: it is not merged into /Users/you/src/greet's HEAD (--force deletes it)
$ jackstay clean 35m1
run_01m96d0zxatnmd7pyk89qa35m1: nothing to clean but the branch jackstay/build-it-35m1, which is not merged into /Users/you/src/greet's HEAD (--force deletes it)
$ jackstay clean --force 35m1
run_01m96d0zxatnmd7pyk89qa35m1: deleted the branch jackstay/build-it-35m1
```

Cleaning twice does no harm. Clean never touches the data directory's
record: the run's journal, the ledger and the stored blobs stay, and
nothing is written to them. `jackstay verify` still checks the run; once
its branch is deleted and git has dropped its commits, it reports them as
not checked rather than as missing:

```
$ jackstay verify 35m1
ledger.log ok  3 records
run_01m96d0zxatnmd7pyk89qa35m1 note branch jackstay/build-it-35m1 not found in /Users/you/src/greet: its commits were not walked
run_01m96d0zxatnmd7pyk89qa35m1 ok  22 records, 0 anchors, sealed, 4 blobs, 1 commit
```

A worktree whose git registration was changed (it now names another
directory, whether or not that exists) is reported and left alone.
`--force` then removes jackstay's own directory
(`<data dir>/worktrees/<run>`, without following links in it) and the
run's registration (its entry under `.git/worktrees`, named after the run
and on the run's branch), and goes on with the refs and the branch. It
never touches the directory the registration names, and it leaves the
registrations of your own worktrees, including those whose directories
are missing (clean never runs `git worktree prune`) and one checked out on
the run's branch (the branch is then kept, and clean says why). If the repository itself is gone (git says it
is not a repository, or the directory does not exist), only `--force`
removes the worktree directory; a repository git cannot read for another
reason (permissions, `safe.directory`) is reported and nothing is
removed.

A cleaned run cannot be retried: the daemon refuses `jackstay retry` of a
run whose worktree is gone, naming clean; start a new run instead. Clean
takes a lock per repository, which the daemon also takes to make a
worktree and while it decides a retry, and checks the run only once it
holds it, so a clean and a retry never interleave (a retry sent while a
clean runs waits for it, then is refused).

### up, down

```
jackstay up
jackstay down
```

`up` starts the daemon if it is not running. `down` stops it and keeps it
stopped: shims stop restarting it. Any command that needs the daemon
(`run`, `approve`, `cancel`, …) starts it again. Steps that are running
when you stop the daemon keep running.

```
$ jackstay down
daemon stopped; it stays stopped until the next command
$ jackstay up
daemon running (pid 76694), started
$ jackstay up
daemon running (pid 76694), already running
```

### doctor

```
jackstay doctor [--json]
```

Checks what jackstay needs, and only reads: it starts no agent and no
daemon. It looks at git (2.40 or later), the data directory (writable,
not under a temporary directory that the system may empty, its lock, and
a `daemon.err` a failed start left), `claude` and `codex` (found on your
`PATH`, with `--version` against the range jackstay is tested with), and,
inside a repository, the workflow (yours, or the built-in default with
the checks it detects), the runner each agent would use, and whether any
file in `HEAD` is one an agent stage refuses to launch beside (the same
check runs again on the run's worktree at each launch). Logins are not
checked: that would start an agent session. It exits 1 if any line is
`fail`; `warn` and `info` lines are for you to read. `--json` prints the
lines as a JSON list.

```
$ jackstay doctor
ok    jackstay           jackstay v0.0.0-20261206192343-468a48a699d2 (go1.27.0 darwin/arm64)
ok    git                git 2.54 (2.40 or later is needed)
ok    data dir           /Users/you/.jackstay does not exist yet; the first command makes it
ok    daemon             not running (any command that needs it starts it)
ok    claude             /Users/you/.local/bin/claude 2.1.326, in the tested range 2.1.x (tested with 2.1.326)
ok    codex              /opt/homebrew/bin/codex 0.167.0, in the tested range 0.167.x (tested with 0.167.0)
info  logins             logins are not checked: that would start an agent session; a stage that finds an agent logged out fails and asks you to log in
ok    repository         /Users/you/src/greet
ok    workflow           none: the built-in default, with the checks detected (go): go build ./..., go test ./...
ok    agent builder      runs claude
ok    agent reviewer     runs codex
ok    worktree (claude)  HEAD's files hold nothing claude stages refuse (a run's worktree is checked again at each launch)
ok    worktree (codex)   HEAD's files hold nothing codex stages refuse (a run's worktree is checked again at each launch)
info  CLAUDE.md          Claude stages load no setting source (--setting-sources=), so CLAUDE.md files in the repository and the directories above it are not read; put what agents need in the stage prompts
ok    home secrets       the secret directories under /Users/you are walked in full; agent shells are denied them and where their links lead
```

A failing line is followed by a `fix:` line that says what to do. Text
that comes from outside jackstay (a version string, a path) is printed
through the same filter as journal text, on a terminal or not.

### version

```
$ jackstay version
jackstay v0.0.0-20261206061603-1eeaf2c7a822 (go1.27.0 darwin/arm64)
```

`jackstay --version` is the same.

## The daemon

There is one daemon per data directory. It is the only process that writes
the journals. You never need to start it: the CLI does when a command needs
it, and it exits after one minute with nothing to supervise. Its log is
`daemon.log` in the data directory.

Commands reach it through files, not sockets: the CLI writes a command into
`inbox/`, and the daemon picks it up within about a quarter of a second.
`status`, `gates`, `show`, `diff`, `log` and `verify` read the journals
themselves and work with the daemon stopped.

## Recovery: what happens when things die

| What dies | What happens |
|---|---|
| The daemon, while a step runs (`kill -9`, a panic) | The step keeps running under its shim. The shim starts a new daemon within a few seconds; the new daemon picks the step up where the journal left it. The step runs once. |
| An agent's shim or the agent itself (killed, or the machine rebooted) | The attempt is lost; once nothing it started is still running, the agent's session is resumed in a new attempt, as when it crashes (see "When an agent attempt ends without done"). |
| The daemon, while a step finishes | The shim records the exit. The next daemon reads it; nothing runs twice. |
| A step's shim (killed, or the machine rebooted) | The step's attempt is lost. A command stage (idempotent by default) runs again. A stage marked `"idempotent": false` opens an ambiguous gate and waits for `jackstay decide`. If the step itself is still running, jackstay waits for it to end first. |
| A write to the journal fails (disk full, permissions) | The daemon stops rather than continue without a record. Running steps keep going; the next daemon picks them up. |
| The daemon, while an agent works, or with a tool call not yet answered, or with the agent waiting for your answer | The agent keeps working; its tool calls wait in its spool. The next daemon answers them from the journal, each once, and keeps any open question open. Nothing is asked or run twice. |
| A step's child exited, but a process it started still holds the attempt | jackstay waits for it, since nothing may run in the worktree beside it. Past the stage's timeout (at once while the run is cancelling) a straggler gate asks you to stop it (`recheck`) or give up (`fail`). |
| A step's shim, while a process the step started still holds the attempt | The same: the attempt is held (its exit is unknown), and past the timeout the straggler gate opens. Once nothing holds it, the attempt is lost and handled as in the row above. |
| A torn last line in a journal (power loss mid-write) | Cut off on the next start, kept aside, and the repair is recorded in the ledger. Any other damage is reported by name and nothing is changed. |

The [crash demo](../examples/crash-demo/README.md) shows the first row end
to end; run it with `make demo`.

## Where things live, and cleaning up

Everything is in the data directory, `~/.jackstay`, or `$JACKSTAY_HOME` if
set. It is outside your repository, so `git clean` cannot remove the
record.

```
daemon.lock  daemon.log  ledger.log
inbox/  replies/                 commands to the daemon and its replies
tmp/                             the daemon's scratch space
runs/<run>/events.log            the run's journal
runs/<run>/env.json              the run's captured environment (0600; deleted when the run completes or is cancelled, or by clean)
runs/<run>/attempts/<s>.<v>.<n>/ each attempt's output (stdout.log, stderr.log) and exit;
                                 attempt test.2.a1 is in attempts/test.2.1/
blobs/                           stored content: workflows, outputs, gate patches
worktrees/<run>/                 the run's working copy
locks/                           one lock per repository, taken to change its worktrees
tmp/git/                         private git directories of harness git, swept when the daemon starts
```

In your repository a run has its branch (`jackstay/<intent>-<id>`), a
registered worktree, and, after `retry --fresh`, refs under
`refs/jackstay/<run>/`. [`jackstay clean`](#clean) removes those for runs
that have ended, and keeps the record.

To remove the record too, clean the runs first (so no worktree is left
registered in a repository), stop the daemon, and delete the data
directory:

```sh
jackstay clean --all                                 # add --force to delete unmerged branches too
jackstay down
rm -rf "${JACKSTAY_HOME:-$HOME/.jackstay}"
```

If the data directory is already gone, `git worktree prune` in each
repository you used forgets the worktrees, and `git branch --list
'jackstay/*'` shows the branches to review and delete.

Deleting the data directory deletes the audit record. Keep it if you may
need to show what happened.

## Troubleshooting

**`no workflow file and no checks detected in …`.** The repository has no
workflow file, and jackstay found nothing to use as its checks. Run
`jackstay init --check CMD` (once per command), write a workflow (see
[Writing a workflow](#writing-a-workflow)), or pass `--workflow FILE`.

**`both …/workflow.yaml and …/workflow.json exist`.** Keep one and remove
the other.

**`… is not inside a git repository`.** Run jackstay inside a git
repository that has at least one commit.

**`gate review.1 is open in 2 runs (…): say which with --run`.** Gate IDs
repeat across runs. Add `--run <run>`; the last few characters of the ID
are enough.

**A stage failed.** `jackstay show <run>` prints each attempt's commands,
its output and the end of its stderr; the whole stderr is in the blob
`show --json` names as `stderr`, and in the attempt's `stderr.log`. A command that works in your shell but not in a stage
usually needs an environment variable: name it in `env.pass` and start a
new run.

**`refused: … (run_sealed)`, exit 3.** The run is over (completed or
cancelled). Start a new run.

**`refusing to record a decision from inside an agent session`.** You are
in a shell started by a jackstay stage (`JACKSTAY_AGENT=1`). Run the
command from your own shell.

**A run sits in `running` and nothing happens.** Look at `jackstay status
<run>`: `⏸` means it waits for you (`jackstay gates`). If a stage shows a
line about a process still holding the attempt open, a program started by
the step is still running; the line names the `lsof` command that finds
it, and past the stage's timeout a straggler gate asks you what to do
(see [decide](#decide)). Otherwise read `daemon.log` in the data
directory.

**The daemon does not start.** A daemon whose start fails writes why to
`daemon.err` in the data directory, and shims stop restarting it. Read that
file and `daemon.log`, fix the cause, and run any command: it clears
`daemon.err` and tries again. Only one daemon runs per data directory; a
second one refuses to start.

**A run failed with `workspace_diverged`.** Something other than jackstay
changed the run's branch (a commit or reset in its worktree) after a gate
showed it, so the approval no longer matched. Look at the branch, then
retry from a stage before the gate, so the gate opens again on what the
branch holds now: `jackstay retry <run> <stage>`.

**A background process started by a step outlives it.** A process that
puts itself in a new session (`setsid`, a daemonising server) and closes
its inherited files is invisible to jackstay once the step exits. Stop
such processes in the step itself.

## What does not exist yet

Stated plainly, so you do not go looking:

- **Much live use.** Both runners are tested on every commit against
  recorded transcripts and stand-in programs; live, each has run only a
  short smoke test in a throwaway repository (see [Claude Code](#claude-code)
  and [Codex](#codex), which list what was and was not exercised).
- **A budget for a Codex stage.** Codex reports no cost, so `budget_usd`
  is not enforced for a stage it runs; budgets the harness enforces by
  itself are milestone 3.
- **`workspace.root: "sibling"` and `workspace.setup`**: refused if a
  workflow sets them; on the roadmap.
- **A temporary directory per run** as the agent's writable temp space,
  in place of your `TMPDIR` (M3).
- **Keeping a completed stage when its agent then fails.** An agent that
  called `jackstay_complete` with `done` and then exited non-zero, or was
  lost (a reboot), fails the stage; committing such a stage is planned
  for M3.
- **Signed checkpoints and approvals, budgets, evidence export** (M3).
  Locally the journal is tamper-evident, not tamper-proof: someone who can
  rewrite both the journal and its anchors can rewrite history. See the
  trust model in [design.md](design.md).
- **A web UI, an API, notifications, an install script** (M4).
- **Windows.** macOS and Linux only.
