# AGENTS.md

Instructions for AI coding agents working **in this repository**.

jackstay is a durable orchestration harness for coding agents: a Go program
with no dependencies outside the standard library. Read
[`docs/design.md`](docs/design.md) before changing anything in `engine/`,
`internal/journal/`, `internal/shim/` or `internal/mailbox/`.

## Commands

```bash
make check    # gofmt check, go vet (macOS and Linux), all tests with -race, cross-builds. Run before finishing.
make test     # tests only
make build    # ./bin/jackstay
go test -race -count=1 -run TestName ./internal/journal/   # one test
```

If Go's default build cache is not writable (some sandboxes), set
`GOCACHE=$TMPDIR/go-build`.

## Rules

- Standard library only. `go.sum` must not exist.
- Tests never touch `~/.jackstay`: use a temporary `JACKSTAY_HOME` and reap
  any process a test starts.
- Never re-marshal a journal record; hash and store the bytes you were given.
- Every crash path gets a failpoint and a test (`docs/design.md`, appendix L).
- Tests never start a real agent CLI or use the network.
