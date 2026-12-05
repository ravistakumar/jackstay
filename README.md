# jackstay

**Status: under construction.** Nothing here is usable yet.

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

Read [docs/design.md](docs/design.md) for how it works.

## Platforms

macOS and Linux. Linux is untested until its first test run in CI.

## License

Apache-2.0. See [LICENSE](LICENSE).
