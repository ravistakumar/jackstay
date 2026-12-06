# Security policy

jackstay supervises coding agents and records what they did, so a flaw in it
can matter more than a flaw in an ordinary developer tool. Thank you for
reporting one privately.

## Reporting a vulnerability

Please **do not open a public issue**. Report it privately through GitHub:

- Go to the repository's **Security** tab and choose **Report a vulnerability**,
  or open <https://github.com/ravistakumar/jackstay/security/advisories/new>.

Include what an attacker can do, the steps or a test that shows it, and the
commit you tested. You should get a reply within a week. Once a fix is
ready, it is released and the advisory is published, crediting you unless
you ask otherwise.

## Supported versions

jackstay has no release yet. Fixes go to `main`; once releases start, the
latest release is supported.

## What counts

The trust model is stated in [docs/design.md](docs/design.md) ("Trust
model, stated plainly"). In short:

- Locally, the journal is **tamper-evident, not tamper-proof**. Someone who
  can rewrite both a run's journal and every anchor of it can rewrite
  history. That is a known limit (signed checkpoints are on the roadmap),
  not a vulnerability. A way to change a journal so that `jackstay verify`
  still passes, while an anchor that has left the machine (a pushed commit's
  trailer) still disagrees, **is** one.
- Agents run as your OS user. jackstay relies on the agent CLI's own sandbox
  to stop an agent writing outside its worktree. A way for a sandboxed agent
  to make jackstay act outside the worktree (write to your checkout, run a
  command, forge a gate decision, make harness git follow a link into your
  repository) **is** a vulnerability.
- `JACKSTAY_AGENT=1`, which the CLI checks before recording a decision, is
  an advisory marker, not a security boundary.
- Check commands in a workflow run repository code with your rights, as any
  local CI does. That is by design.

Examples of what to report: escaping the worktree through git, symlinks or
the mailboxes; forging or replaying a gate decision; making the daemon
accept a corrupt journal; terminal escape sequences that reach your terminal
through `attach`, `show` or `log`; secrets from `env.secret` reaching a
journal, blob or log.
