## What and why

<!-- What this changes, and the problem it solves. Link the issue if there is one. -->

## How it is tested

<!-- The test that fails without this change. For crash paths: the failpoint and the crash test. -->

## Checklist

- [ ] `make check` passes locally (gofmt, vet for macOS and Linux, tests with `-race`, cross-builds).
- [ ] No new dependency: standard library only, and no `go.sum`.
- [ ] If the journal format changed: `docs/journal-format.md` is updated and its version raised.
- [ ] If behaviour changed: `docs/design.md` and `CHANGELOG.md` are updated.
- [ ] If an AI agent wrote part of this: a person has read and run it, and the commit says so (for example with a `Co-Authored-By` trailer).
