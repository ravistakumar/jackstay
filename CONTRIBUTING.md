# Contributing to jackstay

Thank you for considering a contribution. This guide is for people and for
AI coding agents alike; agents should also read [`AGENTS.md`](AGENTS.md).
Everyone taking part follows the [code of conduct](CODE_OF_CONDUCT.md).
Security problems go through private reporting, not issues: see
[`SECURITY.md`](SECURITY.md).

## Getting set up

You need Go 1.25 or newer and git 2.40 or newer, on macOS or Linux. There
are no dependencies to install and no services to start.

```bash
git clone https://github.com/ravistakumar/jackstay
cd jackstay
make check
```

`make check` checks formatting, vets for macOS and Linux, runs every test
with the race detector and cross-builds. It takes a few minutes, because
the crash tests run real processes. While you work:

```bash
go test -short ./...                                     # skips the crash suite, the soak and the crash demo
go test -race -count=1 -run TestName ./internal/journal/ # one test
make soak                                                # the random-kill soak at 100 iterations (the normal suite runs 8)
make e2e                                                 # the documented CLI flows end to end with a built binary
make demo                                                # the kill -9 crash demo
make vulncheck                                           # govulncheck (needs network access)
sh examples/crash-demo/run.sh                            # the end-to-end demo
```

A failing soak iteration prints the `JACKSTAY_SOAK=1 JACKSTAY_SOAK_SEED=<seed>`
that replays it. If Go's build cache is not writable where you work (some
sandboxes), set `GOCACHE=$TMPDIR/go-build`.

## Finding your way around

| Path | What it is |
|---|---|
| `cmd/jackstay` | The binary: dispatches to the CLI, daemon and shim |
| `cli/` | The commands (`run`, `status`, `attach`, `approve`, `verify`, …) |
| `daemon/` | The daemon: lock, inbox loop, wiring of engine and supervisor |
| `engine/` | The event-sourced core: `Evolve`, `Decide`, `Outbox`, the per-run actor |
| `engine/effects/` | Git effects: worktree, commit, gate material |
| `internal/journal/` | The hash-chained journal, ledger, anchors and seals |
| `internal/shim/`, `internal/supervisor/` | The detached child supervisor and its reader |
| `internal/gitws/` | Every git call the harness makes |
| `internal/mailbox/` | File queues: write aside, publish by link |
| `internal/crashtest/` | Kills the daemon at every failpoint and checks convergence |
| `workflow/` | Workflow file parsing and validation |
| `docs/design.md` | The design, recovery matrix and trust model |
| `docs/journal-format.md` | The journal format, for independent verifiers |

## Proposing a change

1. For anything larger than a small fix, open an issue first and describe
   the problem. jackstay keeps a small scope and a small trust base, so it
   is worth agreeing on the approach before you write it.
2. Fork, branch from `main`, and keep the change focused on one thing.
3. Write the test first and watch it fail.
4. Run `make check`.
5. Open a pull request; the template lists what reviewers look for.

## What a change needs

- A test that fails without it.
- For anything that can crash halfway: a failpoint and a crash test (see
  `docs/design.md`, appendix L).
- If it changes the journal format: an update to `docs/journal-format.md`
  and a new format version.
- If it changes behaviour: `docs/design.md` and `CHANGELOG.md` updated in
  the same pull request.
- No new dependency. jackstay uses the Go standard library only, and
  `go.sum` must not exist.

## Commits

One logical change per commit, and every commit builds. The subject line
names the package and says what changed, in the imperative:

```
journal: refuse a record with an embedded newline
```

The body says why, when that is not obvious.

## Using AI agents

You are welcome to use coding agents. You are responsible for what you
submit: read it, run it, and be ready to explain it. Say so in the pull
request, or with a `Co-Authored-By` trailer on the commits. Pull requests
that are clearly unreviewed agent output may be closed.

## License

By contributing you agree that your contribution is licensed under the
Apache License 2.0, the project's license.
