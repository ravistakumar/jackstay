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

The latest release is supported; fixes go to `main` and into the next
release.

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
through `attach`, `show` or `log`; a value named in `env.secret` reaching a
journal or blob, or an attempt's `stdout.log`, `stderr.log` or spooled
tool calls once the run's `env.json` is gone.

## What jackstay enforces, and what it leaves to you

These hold as of v0.1.0, with the changes since listed in CHANGELOG.md.
Each "known limit" below is by design or on the roadmap; it is not a
vulnerability.

**The data directory** (`~/.jackstay`, or `JACKSTAY_HOME`)

- The daemon refuses to start unless the data directory and each directory
  it keeps there are owned by you and not writable by group or others, and
  none of those directories is a symbolic link. `JACKSTAY_HOME` itself may
  be reached through a link. The reason is in `daemon.err` and is printed by
  the next command.
- A command file in the inbox that another user owns is set aside, not
  obeyed; the decision is recorded as the file owner's, never as a name in
  the file.
- Run IDs, stage IDs and worktree paths read back from the ledger or a
  journal are checked again before they are used as paths, and the daemon
  only creates or removes worktrees under `<data dir>/worktrees/<run>`, on
  `jackstay/` branches.
- Files in attempt directories, `stdout.log` and `stderr.log` included, are
  opened without following a symbolic link or blocking on a FIFO, must be
  regular files, and are read with a size limit or streamed.

**A hostile repository or workflow**

- `.jackstay/workflow.yaml` or `.jackstay/workflow.json` is read without
  following a link and must be at most 1 MiB; the YAML reader refuses
  anchors, aliases, tags and nesting deeper than 64 levels. A
  `--workflow` path you give on the command line is followed.
- Harness git ignores the repository's hooks, fsmonitor and signing setup,
  and gate material ignores its `.gitattributes`, diff drivers and textconv.
  A gate's patch streams into the blob store, so its size is bounded by disk,
  not memory.
- Check commands run the repository's code with your rights, as any local CI
  does. A workflow you run chooses those commands and which of your
  environment variables they see. Run workflows you would run by hand.

**Secrets**

- Values named in `env.secret` are kept only in `runs/<run>/env.json`
  (mode 0600), removed when the run completes or is cancelled. A failed run
  keeps the file so that `retry` can use it; `jackstay clean` removes it
  with the run's worktree (the run cannot be retried after that).
- Every `env.secret` value of 8 bytes or more is replaced by
  `[env.secret NAME]` in what jackstay records from a stage: the stdout and
  stderr blobs, an agent's tool calls, artifacts, notes, summaries, results
  and questions, and the reasons and warnings in the journal. A value with
  line breaks is also matched line by line, and in the escaped form JSON
  gives it. `attempt.exited` counts the replacements by name.
- While a run is live, an attempt's `stdout.log`, `stderr.log` and spooled
  tool calls (`out/`) hold what the stage wrote, as `env.json` holds the
  values (both mode 0600 under the data directory). Before `env.json` is
  removed they are rewritten with the values replaced.

**Secrets** (known limits)

- Values shorter than 8 bytes are not replaced: they would turn up inside
  ordinary text. `jackstay run` and `jackstay doctor` name each one.
- Only the values named in `env.secret` are replaced. A credential the
  workflow does not name (one an agent reads from a file, say) is recorded
  as written, and so is a value re-encoded in a way jackstay does not
  match (base64, a URL-encoded form).
- A secret written into a file in the worktree reaches the stage's commit
  and the gate's patch, which jackstay cannot rewrite without changing what
  the approver signs.
- An agent's own session (its CLI's transcript and logs, outside jackstay)
  is not scrubbed, and the tool server answers an agent from what it
  spooled, so the agent sees its own words as it wrote them.
- Values named in `env.pass`, and the variables every run gets (`PATH`,
  `HOME`, ...), are stored permanently in the run's environment blob. Never
  list a secret under `env.pass`.

**Approvals** (known limits)

- An approval covers the diff of tracked files and new files that are not
  ignored. Files that `.gitignore`, `info/exclude` or your global excludes
  file ignore (such as `node_modules/`, `dist/` or `.env`) are not shown,
  and anything written there before the gate stays in the worktree for the
  stages after it.
- The journal's head is recorded in every harness commit's
  `Jackstay-Journal` trailer. `jackstay verify` checks the run's branch, and
  `jackstay verify --ref origin/<branch>` checks a pushed copy: a commit
  that claims the run but names no record of its journal fails. A rewrite
  is caught only once an anchor has left the machine; until signed
  checkpoints (M3), someone who can rewrite every copy can rewrite history.
