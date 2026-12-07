# AGENTS.md

Instructions for AI coding agents working **in this repository**. People
should start with [`CONTRIBUTING.md`](CONTRIBUTING.md), which this file
assumes.

jackstay is a durable orchestration harness for coding agents: one Go
binary with no dependencies outside the standard library. Its value is
that it survives crashes and that its journal can be checked, so
correctness under failure matters more than features. Read
[`docs/design.md`](docs/design.md) before changing anything in `engine/`,
`internal/journal/`, `internal/shim/`, `internal/supervisor/`,
`internal/gitws/` or `internal/mailbox/`.

## Commands

```bash
make check    # gofmt check, go vet (macOS and Linux), all tests with -race, cross-builds. Run before finishing.
make test     # tests only
make e2e      # the documented CLI flows end to end (scripts/e2e.sh); run it when CLI behaviour changes
make build    # ./bin/jackstay
go test -short ./...                                     # fast: skips the crash suite and the demo
go test -race -count=1 -run TestName ./internal/journal/ # one test
```

If Go's default build cache is not writable (some sandboxes), set
`GOCACHE=$TMPDIR/go-build`.

## Rules

- Standard library only. Do not add a module; `go.sum` must not exist.
- Tests never touch `~/.jackstay`: use a temporary `JACKSTAY_HOME`, and
  reap every process a test starts (daemon, shims, children).
- Tests never start a real agent CLI (`claude`, `codex`) or use the
  network. Agent stages are tested against a scripted fake agent (M2).
- Never re-marshal a journal record: hash and store the bytes you were
  given.
- Every digest is bare lowercase hex.
- Every crash path gets a failpoint and a test (`docs/design.md`,
  appendix L).
- Terminal output that can contain journal or agent text goes through the
  sanitiser in `cli/visible.go`.
- The daemon fails closed on any journal write error; do not add retries
  that hide one.
- Git that changes anything goes through `internal/gitws`. The one other
  git call, in `cli/verify.go`, only reads, with its own hardened flags.

## Definition of done

- A test that failed before the change and passes after it.
- `make check` passes. Paste the summary in your report or pull request.
- Docs updated where behaviour changed: `docs/design.md`,
  `docs/journal-format.md` (format changes need a version bump),
  `CHANGELOG.md`.
- Commits build one by one, with subjects like `journal: …`.

## Do not

- Push, tag, release, or change CI secrets or repository settings.
- Weaken a check, skip a test, or raise a timeout to make a failure go
  away without finding the cause.
- Commit build output, editor files or local tool state (`.claude/`,
  `.superpowers/` and similar are git-ignored; keep it that way).
- Put real personal data, secrets or machine-specific paths in code,
  tests or docs.

## Where things stand

M1 (the durable core) and M2 (agent stages, the Claude Code and Codex
adapters, the MCP tool server, YAML workflows) are complete and released
as v0.1.0. M3 (trust and control) is planned; `docs/design.md` marks
what is as built and what is still a plan.
