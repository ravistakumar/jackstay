# jackstay

**Status: milestone 1, the durable core.** Runs of command and gate stages
work end to end: the journal, the daemon, detached shims, harness commits
and human gates. There are no agent stages yet (that is M2), so jackstay
does not yet run coding agents.

jackstay runs agent-driven software work as durable, stateful stages:

```
intent → spec → approve → implement → verify → review → approve → ship
```

It sits underneath the coding agents you already use (Claude Code, Codex)
instead of being another one. Each run happens in its own git worktree, every
step is recorded in a hash-chained journal, and you approve the spec and the
final diff at exact commits.

What it aims to do differently:

- **Agent sessions outlive the orchestrator.** If jackstay dies, running
  agents keep working and are picked up again. If an agent dies, its same
  session is resumed. There is no manual resume command.
- **Evidence anyone can check without a secret.** Records are hash-chained,
  approvals are bound to the exact commit or document that was shown, and
  checks are run by jackstay, not reported by the agent. `jackstay verify`
  names the first record that does not check out.
- **One Go binary, standard library only.** A small trust base for a tool
  that supervises agents.

Read [docs/design.md](docs/design.md) for how it works, and
[docs/journal-format.md](docs/journal-format.md) for the journal format
and what `jackstay verify` checks.

## Try it

The crash demo builds jackstay, starts a run in a throwaway repository,
kills the daemon with `kill -9` in the middle of a step, and shows the run
finish with the step run once. Then it flips one byte of the run's journal
and shows `jackstay verify` name the record. You need Go and git 2.40 or
later:

```sh
sh examples/crash-demo/run.sh
```

It works in a temporary directory and never touches `~/.jackstay`. See
[examples/crash-demo](examples/crash-demo/README.md) for what it prints.

## Platforms

macOS and Linux, with git 2.40 or later. Linux is untested until its first
test run in CI; CI has not run yet.

## License

Apache-2.0. See [LICENSE](LICENSE).
