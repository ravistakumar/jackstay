# Contributing to jackstay

Thank you for considering a contribution. This guide is for people and for AI
coding agents alike; agents should also read [`AGENTS.md`](AGENTS.md).

## Getting set up

You need Go 1.25 or newer and git. There are no dependencies to install and no
services to start.

```bash
make check
```

That checks formatting, vets for macOS and Linux, runs every test with the race
detector and cross-builds. It needs git 2.40 or later, and takes a couple of
minutes, because the crash tests run real processes.

```bash
go test -short ./...   # skips the crash suite, the soak and the crash demo
make soak              # the random-kill soak at 100 iterations (the normal suite runs 8)
```

A failing soak iteration prints the `JACKSTAY_SOAK=1 JACKSTAY_SOAK_SEED=<seed>`
that replays it.

## What a change needs

- A test that fails without it.
- For anything that can crash halfway: a failpoint and a crash test.
- If it changes the journal format: an update to `docs/journal-format.md` and
  a new format version.

## License

By contributing you agree that your contribution is licensed under the
Apache License 2.0.
