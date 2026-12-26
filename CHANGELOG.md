# Changelog

All notable changes to jackstay are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions
follow [Semantic Versioning](https://semver.org/). The journal format is
versioned on its own ([docs/journal-format.md](docs/journal-format.md)).

## [Unreleased]

### Added

- **Secret masking.** Every `env.secret` value of 8 bytes or more is
  replaced by `[env.secret NAME]` in what jackstay records from a stage:
  its stdout and stderr, an agent's tool calls, artifacts, notes,
  summaries and questions. The raw attempt files are rewritten the same
  way before the run's `env.json` is removed. `jackstay show` says how many
  values were masked; `jackstay run` and `jackstay doctor` warn about a
  value too short to mask.
- **stderr is recorded.** A stage's stderr is stored as a blob, cited by
  `attempt.exited` and checked by `jackstay verify`; `show` reads it from
  there.

### Changed

- The README is shorter: one sentence, the demo film with a sharper copy
  (`docs/demo.mp4`), the install and a first run. The details moved to
  pages in `docs/`.
- Journal format, version 1, additive: `attempt.requested` `spec.secret`,
  `attempt.exited` `stderr` and `scrubbed`. `attempt.exited` `offset` is
  the size of the output as written, which differs from the stored
  output's size when a value was masked.

## [0.1.0] - 2026-12-06

The first release. jackstay runs agent-driven software work as durable
stages: Claude Code or Codex sessions, shell checks and human approval
gates, in order, on a git worktree and branch of their own. Each run is
kept in a hash-chained journal that anyone can check without a secret,
and a run survives the harness being killed: agents keep working and are
picked up again. One Go binary with no dependencies outside the standard
library, for macOS and Linux.

### Added

- **Durable runs.** A daemon, started on demand, drives the runs. Every
  child (an agent CLI or a check) runs under a detached shim that keeps it
  going while the daemon is down. Kill the daemon at any point and the run
  finishes with each step run once; an agent that dies is resumed in its
  own session. `make demo` shows a run surviving `kill -9`.
- **A journal anyone can check.** Each run's journal and a global ledger
  are hash-chained lines, anchored and sealed, beside a content-addressed
  blob store. `jackstay verify` checks the chain, the anchors, the blobs,
  each gate decision against what the gate showed, and the harness's
  commits, and names the first bad record. The format, version 1, is
  specified for independent verifiers in
  [docs/journal-format.md](docs/journal-format.md) and is frozen from
  this release.
- **Workflows** in `.jackstay/workflow.yaml` (a strict YAML subset) or
  `.jackstay/workflow.json`: `agent`, `command` and `gate` stages, capped
  loops back on a failed check (`on_fail`) or an agent's result
  (`on_result`), and `on_reject` from a gate. With no workflow file, a
  built-in pipeline (spec, approve, implement, verify, review, approve,
  ship) runs with the checks detected from the repository (Go, a
  `package.json` test script, Cargo, pytest or a Makefile `test` target);
  `jackstay init` writes it out for editing.
- **Agent stages** on Claude Code (`runner: claude`) and the Codex CLI
  (`runner: codex`). The agent works through jackstay's MCP tool server: it
  reads the run's context and earlier artifacts, writes artifacts and
  notes, asks you questions (`jackstay answer`), and completes the stage
  with a status and a result. A session that crashes, stops early or hits
  a usage limit is resumed in the same session. A Claude stage's
  `budget_usd` is passed to Claude, and a spent budget opens a gate to
  extend or stop.
- **Sandboxed agents.** With `access: read` or `write`, each agent runs
  inside its own CLI's sandbox: writes only to the worktree (none for
  `read`) and temporary space, never to `.git`; no network unless the stage
  sets `network: on`; no reads of home secrets, agent logins or jackstay's
  data directory. Sessions are kept apart from your personal agent setup
  (user settings, plugins, hooks, MCP servers). `access: full` needs
  `allow_full_access: true` in the workflow.
- **Git, apart from your checkout.** One worktree and branch
  (`jackstay/<slug>-<id>`) per run. The harness commits at stage
  boundaries, with trailers naming the run, stage, effect and journal
  record. An approval is bound to the exact head and patch it showed; a
  branch moved behind the harness's back fails the run rather than being
  carried on.
- **CLI:** `run`, `status`, `attach`, `gates`, `approve`, `reject`,
  `decide`, `answer`, `show`, `diff`, `log`, `verify`, `cancel`, `retry`
  (and `retry --fresh`), `clean`, `doctor`, `init`, `up`, `down`,
  `version`. See [docs/usage.md](docs/usage.md).
- **Release archives** for Linux and macOS on amd64 and arm64, with
  `SHA256SUMS`.

### Tested

- On every commit, on macOS and Linux (CI): the test suite with `-race`;
  a crash suite that kills the daemon at every registered failpoint and
  checks that the run converges; the documented CLI flows end to end; and
  the default pipeline end to end with a scripted agent standing in for
  Claude Code and Codex. Development happens on macOS; Linux is tested in
  CI only.
- Live, once, in a throwaway repository: the default pipeline from spec to
  ship with Claude Code 2.1.326 writing and Codex 0.167.0 reviewing,
  through a `kill -9` of the daemon during implement and a `retry` that
  resumed the same Claude session; and a probe of `access: read` in which
  both agents were denied `~/.ssh`, jackstay's data directory and writes to
  the worktree. Not yet exercised live: `network: on`, Codex with `access:
  write` or resuming a thread, usage limits, Claude's budget flag and its
  sandbox's refusal to run unsandboxed. [docs/usage.md](docs/usage.md)
  lists what was and was not exercised for each runner.

### Known limits

- Locally the journal is tamper-evident, not tamper-proof. Agents run as
  your OS user, so their own CLI's sandbox is what keeps them out of the
  rest of your machine, and `command` stages (your checks) run
  unsandboxed with your rights, as local CI does. See the trust model in
  [docs/design.md](docs/design.md) and [SECURITY.md](SECURITY.md).
- Claude Code stages read no settings of yours or of the repository, and
  so no `CLAUDE.md` either; put what the agent needs in the stage prompts.
  Codex stages read the repository's `AGENTS.md`.
- Codex reports no cost, so `budget_usd` is not enforced on a Codex stage
  (the run says so).
- An agent that completes its stage (`done`) and then exits non-zero, or
  is lost to a reboot, fails the stage rather than having it committed.
- The macOS binaries are not signed or notarized; see the install notes in
  [docs/install.md](docs/install.md).
- Not supported yet: Windows; `workspace.root: sibling` and
  `workspace.setup` (refused); signed checkpoints and approvals, enforced
  budgets beyond Claude's own, and evidence export (planned).

## Development log before 0.1.0

The entries below were written as jackstay was built, before its first
release; [0.1.0] above sums them up.

### M2: agents inside the harness

- `approve`, `reject`, `decide` and `answer` on a gate that is no longer
  open say what closed it ("no longer open: superseded", "decided
  (approve)", "expired") instead of "no open gate". A straggler gate is
  superseded by the engine when the held process exits, so a decision
  made just then used to be told the gate did not exist.
- Tests that assumed a fast machine (acting before the state they need,
  a sleep as synchronisation, counts tied to poll timing) wait for that
  state instead; two failed on slow CI runners.
- `jackstay clean` removes a failed run's `runs/<run>/env.json` (the
  `env.secret` values kept for `retry`) with its worktree, as SECURITY.md
  said it would; a run without its worktree cannot be retried. A file
  left by an earlier clean is removed too.
- Claude's sandbox settings deny writing every entry at the top of the
  data directory but `worktrees` (`inbox`, `replies`, `runs`, `blobs`,
  `ledger.log`, `tmp`, `daemon.lock`, `daemon.log`, `daemon.err`,
  `stopped`, `locks`) on every sandboxed turn, from one list a test holds
  to what the daemon makes. Writes there were refused only because nothing
  allowed them; a data directory inside Claude's own temp directory would
  have been writable, inbox included.
- Nothing that runs outside an agent's sandbox may lie where a sandboxed
  agent may write (the run's `TMPDIR`, `/tmp`, `/private/tmp`,
  `/var/tmp`, the data directory): `jackstay run` launches the agent CLI
  by its real path and refuses one whose path, a link on the way or real
  path lies there (`doctor` fails it too); every Claude Code or Codex
  launch refuses jackstay's own executable or the CLI there, and a data
  directory inside a temporary directory; and the agent CLI's `PATH`
  loses such directories, with a warning, and is always set explicitly.
  Before, an agent could replace a link or plant `git` or `node` there,
  and the next attempt ran it outside any sandbox.
- Before every Claude Code or Codex launch, the worktree's `.git` file
  must name the run's own administrative directory, and that directory
  the repository's git directory (the link-back check harness git
  already made); otherwise the attempt does not start. Claude's settings
  also deny its file tools the `.git` file (`Edit(//<worktree>/.git)`).
  An agent CLI runs git in the worktree at startup, outside its sandbox,
  and a rewritten gitfile would have pointed it at a git directory, and
  config, of the agent's.
- A Codex agent's shell gets `JACKSTAY_AGENT=1`
  (`-c shell_environment_policy.set.JACKSTAY_AGENT="1"`):
  `inherit="core"` had dropped it, so the CLI's advisory refusal of
  `approve`, `reject` and `decide` never fired there.
- Ready to release: `make dist VERSION=vX.Y.Z` (`scripts/dist.sh`)
  builds `jackstay_<version>_<os>_<arch>.tar.gz` for Linux and macOS on
  amd64 and arm64, each with `jackstay`, `LICENSE`, `README.md` and
  `CHANGELOG.md`, and a `SHA256SUMS`; the binaries are built with
  `-trimpath` and the archives with a fixed order, owner and time, so two
  builds on one machine match; CI builds them on Linux on every push. A
  pushed `v*` tag on a commit of `main` runs the CI checks again and
  creates a draft release with the archives and the tag's section of
  this file as notes (a pre-release without its own section takes
  `[Unreleased]`'s); it never publishes. The maintainer's
  steps are in [docs/releasing.md](docs/releasing.md); README and
  [docs/usage.md](docs/usage.md) say how to install with `go install` or
  from a release archive.
- The journal format's version 1 is frozen from the first tagged
  release: after it, a change a version 1 reader would reject or misread
  needs version 2 ([docs/journal-format.md](docs/journal-format.md),
  "Versions").
- First live runs, in a throwaway repository: the default
  pipeline from spec to ship with Claude Code 2.1.326 (`haiku`) writing and
  Codex 0.167.0 (effort `low`) reviewing, through a `kill -9` of the daemon
  during implement (one attempt, one session, one commit) and a `retry`
  that resumed the same Claude session; and a sandbox probe in which both
  agents, with `access: read`, were denied `~/.ssh`, jackstay's data
  directory and writes to the worktree, and could write the run's
  `TMPDIR` and run `git`. Claude reported about $0.01 for the full
  pipeline. The fixes below came out of them.
- Found by the first live run: Claude Code makes `.claude/.cc-writes` (its
  staging directory for file writes) at the top of the worktree during a
  turn, and the check before every Claude launch refused the resumed turn
  for it. A top `.claude` that holds only `.cc-writes` is now allowed, and
  harness commits leave `.claude/.cc-writes` out.
- Also found live: Claude's sandbox did not let the agent write the run's
  `TMPDIR`, so a `GOCACHE` passed under it failed in the agent's shell. The
  run's captured `TMPDIR` (resolved) is now in the sandbox's `allowWrite`
  for `read` and `write` access, unless it holds or lies in the data or
  home directory, holds the repository's `.git`, or has a glob character
  in its path, which the stage's start reports as a warning.
- Also found live: the default pipeline's `review` stage did not declare
  `needs: [spec]`, so its agent, told by the built-in review prompt to read
  the spec, could not, and failed the stage. The default (and what
  `jackstay init` writes) now has it; a workflow file written by an
  earlier `jackstay init` needs the line added to its `review` stage.
- Also found live: a Claude stage with `access: read` could not run any
  shell command (`dontAsk` denied even sandboxed ones). Bash is now
  allowed by name there; it still runs in the sandbox, which lets it
  write nothing but temporary space.
- Claude's sandbox settings now set `failIfUnavailable`, which asks Claude
  to exit, instead of running commands unsandboxed, if the sandbox cannot
  start (not yet seen live).
- Also found live: a Codex stage with `access: read` had no temporary
  space, so a reviewer could not run `go test`. The run's `TMPDIR` is now
  writable in Codex's profile too, by the same rules as for Claude.
- A run's `TMPDIR` that lies inside the repository's `.git` (its `hooks`,
  say) or the worktree's own `.git` is no longer made writable: in Codex's
  profile its `write` entry would have won over the git directory's `read`
  entry, so a read-only agent could have written the repository's hooks.
  Like the other refused `TMPDIR`s, the stage's start reports it as a
  warning.
- Workflow agents take `model` and `effort`, passed to Claude Code as
  `--model`/`--effort` and to Codex as `-m`/`-c model_reasoning_effort=…`.
  Both are checked when the workflow is read (a plain model name; an
  effort the runner, and its fallback, accept; no model on an agent whose
  fallback is another real runner), stored with the run, and carried in
  every attempt's spec, so resumes use the same ones. `attempt.requested`
  gains the optional `spec.model`, `spec.effort` and `effort` (journal
  format still version 1).
- `jackstay doctor [--json]`: checks git, the data directory, the daemon,
  `claude` and `codex` (found and `--version` in the tested range), and,
  in a repository, the workflow a run would use, each agent's runner,
  `HEAD`'s files against the agent worktree checks, and the home secrets
  walk. It starts no daemon and no agent session; it exits 1 on a `fail`
  line, each of which has a `fix:` line.
- `jackstay clean [--all] [--force] [--dry-run] [run...]`: removes the
  worktree, the `refs/jackstay/<run>/` refs and, if merged into `HEAD` (or
  with `--force`), the branch of runs that completed, were cancelled, or
  failed and rest. It refuses a live run, or a failed one a process still
  holds, and records nothing: the journal, the ledger and the blobs stay,
  and `verify` still passes once git has dropped the branch's commits. A
  per-repository lock keeps it from racing a worktree being added. Safe to
  run twice; a clean killed midway is finished by the next (new failpoint
  `clean.before_branch_delete`). It refuses any run a process still holds,
  however the run ended, never runs `git worktree prune` (your own stale
  worktrees stay registered), and checks the run under the repository's
  lock; the daemon refuses to retry a cleaned run.
- `jackstay retry --fresh <run> [stage]`: keeps the failed tree as
  `refs/jackstay/<run>/failed/<attempt>`, resets the worktree and branch to
  where the stage starts, and enters it with a new agent session whose
  feedback names the failure, the snapshot and the reset. The stage may
  now be given as a second argument (`--stage` still works). A retry is
  refused while a process the failed run started still holds an attempt.
- A straggler gate now opens at once while a run is cancelling (before, a
  cancel waited for the process with no way out): `fail` gives the
  attempt up and the run is cancelled. A shim that dies while a process
  its step started still holds the attempt is reported as held too
  (`attempt.held` `shim_died`), so the straggler gate covers it.
- Fixed: `jackstay run` could prune the registrations of your own
  worktrees whose directories are missing when it recovered a stale
  registration of its own; it now removes its own alone.
- Fixed: `jackstay attach` panicked when the journal it followed was
  removed or replaced; it now says so and exits.
- Fixed: a Codex usage limit's reset time (`Try again at …`) is read in
  the run's time zone (its captured `TZ`), as Codex prints it, not the
  daemon's.
- Fixed: `warnings.json` was read for command attempts too; only agent
  attempts have one.
- The walk of your home's secret directories (shared by the Claude Code
  and Codex runners since the Codex runner) now also walks
  `~/.claude/shell-snapshots`, which Claude's Bash tool reads back, for
  links that lead out of it; Claude's sandbox settings still let its
  shell read that directory, and the walk can take longer where it is
  large (`doctor` says when the walk was cut short).
- Tests: the agent stand-ins and the `git` the tests run no longer share
  a `PATH` directory with a real `claude` or `codex`; a test binary
  started with an argument it does not know exits instead of running the
  suite again; the e2e test of a daemon dying during a usage-limit wait no
  longer skips (a second daemon runs with its clock past the reset); a
  tool call spooled while the daemon is down is checked to be answered
  once.
- `jackstay run` in a repository with no workflow file runs the built-in
  default pipeline (spec, approve, implement, verify, review, approve,
  ship) with the checks it detects and the built-in prompts, and says so
  on stderr. With no checks detected it refuses and says how to name
  them (`jackstay init --check CMD`).
- The default pipeline runs end to end in the tests, through the real
  daemon with the fake agent standing in for `claude` and `codex`: the
  happy path, a failing check and a review asking for changes (each
  sending the run back to `implement`, whose session continues), a
  rejected spec, `cancel` during `implement`, and the loop cap followed by
  `jackstay retry`. The agent rows of the recovery matrix are tests too.
- Fixed: a visit sent back by a result (`on_result`, as the review does)
  can read the artifacts that sent it; before, `implement` got feedback
  pointing at a review it could not open.
- A process a step started that outlives it and holds the attempt open
  past the stage's timeout now opens a straggler gate: stop it and
  `jackstay decide <gate> recheck`, or `fail` the run. The journal records
  `attempt.held` once such an attempt's child has exited.
- Fixed: a daemon restarted while a killed daemon's `git worktree add`
  was still finishing could start its own add, fail with "already
  exists" and fail the run; it now finds the other add's worktree and
  uses it.
- The crash suite runs agent stages: it kills the daemon as an agent turn
  starts, after a tool call is journaled and before it is answered, and
  after an attempt parks on a question (new failpoints
  `attempt.started.journaled`, `attempt.tool_requested.journaled`,
  `attempt.parked.journaled`).
- The Codex runner (`runner: codex`), built and tested against recorded
  transcripts and a stand-in program, and run live as a read-only
  reviewer in the first live runs above (Codex 0.167.0): `codex exec
  --json` with the user's configuration, rules, plugins, apps, hooks,
  memories and skills off, no login shell, jackstay's tool server as its
  only MCP server, and no `CODEX_*`, `OPENAI_*`, `CLAUDE_*` or
  `ANTHROPIC_*` variable of the calling shell. `access: read` and `write`
  run under a Codex permissions profile (over `:read-only` and
  `:workspace`) that keeps `.git`, `.codex` and `.agents` read-only and
  denies reading the same home secrets as for Claude Code and jackstay's
  data directory. Live, `codex exec` applied the `access: read` profile
  on a new thread; that `exec resume` and `access: write` apply it is not
  yet seen live. `access: full` is `-s danger-full-access`. An attempt whose
  worktree has a `.codex` or `.agents` (any case, or a link to one) does
  not start; the repository's `AGENTS.md` is read. A thread is bound from
  Codex's first event and resumed with `codex exec resume <thread>`; an
  unknown thread (reported on stderr only) starts fresh. Its stream is
  decoded into messages, tool calls, token usage and turn ends (limit
  with its reset time when the message has one, auth, transient, error).
  `jackstay run` chooses `codex` when it is installed, by the rule for
  `claude`, else the agent's fallback, so the default workflow's reviewer
  runs on Codex where it is installed; `runner "codex" is not supported
  yet` is gone, and `jackstay init` says which agent reviews.
- Codex reports no cost and cannot cap itself: a stage it runs with a
  `budget_usd` runs with the budget **not enforced**, and each attempt's
  start is warned of it (`attempt.started` `warnings`, `jackstay show`).
  Its tokens are journaled.
- The Claude Code runner (`runner: claude`), tested against a stand-in
  program, and run live in the first live runs above (Claude Code
  2.1.326; what they did not exercise, such as `network: on` and the
  budget flag, is listed under "Claude Code" in
  [docs/usage.md](docs/usage.md)):
  `claude -p` with stream-json output, a preset session resumed with
  `--resume`, jackstay's tool server as its only MCP server, no setting
  source of the user's or the repository's (`--setting-sources=`), no
  hooks, no auto-memory and no `CLAUDE_*`/`ANTHROPIC_*` variable of the
  calling shell. Its own sandbox holds `access: read` and `write` (no
  writes to `.git` or `.claude`, no reads of home secrets, Claude's and
  Codex's logins, or jackstay's data directory; network only with
  `network: on`); `access: full` is `--dangerously-skip-permissions` with
  no sandbox. An attempt whose worktree has a `.claude` (any case, or a
  link to one) does not start. `jackstay run` chooses `claude` when an
  executable `claude` is on an absolute directory of its `PATH` outside
  the data directory, journals that path (`run.created` `runner_paths`)
  and launches exactly it; a run's `PATH` keeps only absolute entries. Its
  stream is decoded into sessions, messages, tool calls, usage with cost,
  and turn ends (limit with its reset time, budget, auth, transient,
  resume unavailable). Each attempt is given the visit's budget less what
  its earlier attempts spent (`spent_usd` in the attempt's policy), and
  the budget gate opens once that spend reaches the budget. `jackstay
  init` says what its workflow needs. Home
  secrets that are links, and links inside secret directories, are denied
  where they lead; a secret directory too big to search whole (more than
  4,096 directories below its top) does not stop the attempt but is
  warned of in `attempt.started` (`warnings`) and by `jackstay show`.
- Agent stages run, with the scripted fake agent (`runner: fake` and
  `scripts`, a directory under `.jackstay/` of per-stage scripts; see
  "The fake runner" in [docs/usage.md](docs/usage.md)). An agent whose
  runner cannot run uses its fallback, if that can.
  `jackstay run` sends prompt files and scripts with the run, and the
  daemon stores them, and the built-in prompts the workflow uses, as blobs
  before `run.created`.
- The engine starts an agent attempt for each agent stage visit, with a
  preamble (run, stage, visit, intent) before the stage's prompt and a
  session ID derived from the run, stage and visit; it answers the agent's
  tool calls (`jackstay_note`, `jackstay_artifact_write`,
  `jackstay_complete`), journaling `note.added`, `artifact.recorded` and
  `attempt.completed`, and refusing a call it cannot accept. A stage
  succeeds when its agent completes `done` and exits 0; when it completes
  `failed` it fails (class `agent_failed`) and follows `on_fail`.
- An agent attempt that ends without `done` is resumed in the same session
  rather than failed: after a crash, a lost shim, a non-zero exit, a
  timeout or an error, after 10 s, 1 min and 5 min, at most 3 times per
  stage visit, then the run fails and rests for `jackstay retry`; an agent
  that stopped without `jackstay_complete` is nudged once at once; a usage
  limit waits for its reset (or 15 min doubling to 2 h) without counting;
  a session that cannot be resumed is started afresh. A missing login
  fails the run with `log in to <runner>, then jackstay retry`; a turn
  that ended on its budget opens a budget gate (below).
  Every wait is journaled as `attempt.retry_scheduled` with the time it
  ends, so it survives a restart; `status` and `attach` show it. A resumed
  attempt starts only once the previous one's `child.lock` is free. The
  journal format (still version 1) adds `attempt.retry_scheduled`,
  `resume_prompt` on `attempt.requested` (checked by `verify`),
  `attempt.exited` `reset_at` and `attempt.lost` `cannot_start`.
- An agent can ask a person: `jackstay_ask_human` opens a question gate
  (`<stage>.<visit>.q<n>`, options or free text) and waits up to
  `wait_seconds`; `jackstay answer <gate> <answer>` (or `--choice N`, or
  `-` for stdin), `attach`, `gates` and `status` answer and show it. An
  answer while the agent waits reaches it in the same turn; an agent whose
  turn ended with its question open is parked (`attempt.parked`, no
  nudge), and the answer resumes its session with the question and answer
  in the prompt. A `blocked` completion asks its summary the same way.
  Open questions are superseded when their visit ends.
- `on_result` loops: an agent's result can send the run back to an earlier
  stage, counted with `on_fail` against `max_loops`. A later visit of an
  agent stage continues its session by default (`session: fresh` starts a
  new one) and is told why it is back: a `feedback` effect stores the
  reason (the result and summary, the failure, a failed command's output
  tail) for `context.json` and for the prompt that continues the session.
- A turn that ends on its budget opens a budget gate: `extend` doubles the
  budget (at most 10000 USD) and resumes the session, `stop` fails the
  stage (class `budget`, which follows `on_fail`). `jackstay_complete
  {done}` is refused until every artifact the stage produces is written,
  and approval gates list unwritten artifacts. The journal format (still
  version 1) adds `attempt.parked`, retry modes `answer` and `budget`,
  `budget.extended`, the `feedback` effect, `feedback` on
  `attempt.requested` and manifest `missing`; class `agent_blocked` is
  gone.
- The supervisor launches an agent attempt through its runner (writing
  `prompt.md`, `context.json` and the artifacts it needs into the attempt
  directory), decodes its stream into the session, usage and turn end,
  and stores an `artifact_write`'s content as a blob. A line of the
  agent's stdout longer than 8 MiB is skipped, not buffered.
- A gate's `show` can name an artifact: its blob is in the gate's
  manifest, so the decision covers it. `jackstay show` prints each
  artifact's latest text, and the gate view (`attach`, `v`) prints the
  artifacts the gate shows, through the terminal sanitiser.
- The journal format (still version 1; see
  [docs/journal-format.md](docs/journal-format.md)) documents the agent
  payloads: `run.created` `files` and `runners`, the agent attempt spec,
  `attempt.session_bound`, `attempt.completed`, and new fields on
  `attempt.exited`, `attempt.tool_requested`, `effect.requested`,
  `note.added` and `artifact.recorded`; `verify` checks the blobs they
  cite.
- The daemon ingests an attempt's tool-call spool (`out/`) into the run
  journal as `attempt.tool_requested`, exactly once and in order across
  daemon restarts, before the attempt's exit; answers
  (`attempt.tool_answered`) are written to the attempt's `in/` and written
  again whenever the attempt is followed again.
- The agent's tool server, the hidden `jackstay mcp --attempt-dir DIR`: the
  six `jackstay_*` tools over stdio MCP, checked against the attempt's
  `context.json` and spooled durably into its `out/`; the fake agent's
  `tool` steps call it. The built-in prompts now complete with status
  `done` (and review with `result` `{"verdict": ...}`).
- Fixed: a daemon restarted while a failed `git worktree add` was cleaning
  up could hand out the run's worktree just before git removed it. A
  registration is now handed out only once its admin dir has stood still
  for a second.
- The `runner` interface for agent CLIs, and a scripted fake agent for
  tests (`runner: fake`, run as the hidden `jackstay fake-agent`).
- `jackstay init [--force] [--check CMD]...` sets up a repository: it
  writes `.jackstay/workflow.yaml`, the built-in default pipeline of the
  design (spec, approve-spec, implement, verify, review, approve-ship,
  ship), and the built-in prompts as `.jackstay/prompts/spec.md`,
  `implement.md` and `review.md`. The verify stage runs the checks detected
  from the repository (`go.mod`, a `package.json` test script with the
  package manager its lockfile names, `Cargo.toml`, `pyproject.toml` or
  `pytest.ini`, a `Makefile` with a `test` target), or those given with
  `--check`. It refuses, writing nothing, when a file it writes exists
  (unless `--force`), when `.jackstay/workflow.json` exists, or when
  `.jackstay` or `.jackstay/prompts` is a symbolic link. Its agents run
  on Claude Code and Codex (the runners above).
  `jackstay run` with no workflow file now suggests `jackstay init`.
- The workflow schema has agents and agent stages: top-level `agents`
  (`runner`: `claude` or `codex`, optional `fallback`), `defaults.agent`,
  `defaults.budget_usd`, `shell.allow` and `allow_full_access`, and
  `type: agent` stages with `agent`, `access`, `prompt`, `produces`,
  `needs`, `session`, `network`, `budget_usd`, `result` and `on_result`,
  checked with `file:line:col` messages like the rest. Gates can `show`
  an artifact. `jackstay run` refuses a prompt file that is missing or a
  symbolic link.
- YAML workflows: `.jackstay/workflow.yaml` is read as an alternative to
  `workflow.json` (having both is an error), as is `--workflow FILE.yaml`
  or `.yml`. The schema, the `file:line:col` messages with did-you-mean
  suggestions, and the recorded digest (of the file's bytes) are the same.
  The YAML is a strict subset read by the new `internal/yamlite`: every
  value is a string until the schema converts it (integers `-?[0-9]+`,
  booleans exactly `true`/`false`), and tabs for indentation, anchors,
  aliases, tags, document markers, folded blocks, merge keys, complex keys,
  nested or multi-line flow collections and duplicate keys are refused
  with their line and column. A `run.create` names the workflow's format
  (`format: "yaml"`); without it the daemon reads JSON, as before.
- A command that starts the daemon now waits until the daemon has finished
  starting, not just until it holds `daemon.lock`. Before, a daemon whose
  start failed after it took the lock (a damaged ledger, say) could be
  reported as started. `daemon.lock` now records `ready` once recovery is
  done.
- A stage's commit is refused (`workspace_diverged`) when the run branch
  moved during the stage by anyone but the harness, even if the new commit
  descends from the stage's start.
- A daemon killed during `git worktree add` no longer leaves the run
  failed on a locked worktree: the restarted daemon waits for the add.
- Security fixes from an adversarial review (see SECURITY.md):
  - `verify` walks the run's branch, and `--ref` (a pushed branch, say):
    a commit that claims the run but names no record of its journal fails
    verify, so a journal rewritten after a commit was pushed is caught.
    `--repo` picks the repository instead of trusting the journal's path.
  - The daemon refuses a data directory owned by someone else, writable by
    group or others, or with a symbolic link in place of one of its own
    directories, and sets aside command files another user owns.
  - Run IDs, stage IDs and worktree paths read back from the ledger and
    journals are validated again before they become paths.
  - Attempt files, stdout.log and the repository's workflow file are read
    without following links or blocking on FIFOs, and with size limits.
  - The CLI prints a blob from the same read that checked it.
  - A gate's patch streams from git into the blob store instead of being
    held in memory, and only the last 64 KiB of git's stderr is kept.
- `make e2e` (`scripts/e2e.sh`) runs the documented CLI flows end to end
  with a built binary; CI runs it and `make demo` on Linux and macOS, and
  runs `govulncheck` (`make vulncheck`).
- The CLI shows an attempt whose agent exited but where a process it
  started still holds the attempt open (`status`, `show`, `attach`, and
  `waiting_on_child_lock` in `--json`), with the `lsof` command that finds
  that process.
- A failure to clean the daemon's private git directory at start is logged
  and no longer stops the daemon.
- A daemon that a shim restarts after a crash now logs to `daemon.log`;
  before, its output was lost.
- `status` shows an open ambiguity gate on its stage with the `jackstay
  decide` command that answers it, says which gates a blocked run waits on,
  shows a stage cut short by `cancel` as cancelled, and no longer repeats
  the exit code as "exit exit status 1".
- A refused command reads `refused: <why> (<code>)` instead of the
  engine's error chain.
- A run can be named by a unique end of its ID, such as the four
  characters at the end of its branch name, or a prefix without `run_`.
- `show` prints the tail of a failed attempt's stderr (marked `!`), and
  `--json` has it as `stderr_tail`. stderr is read from the attempt
  directory; only stdout is hashed and recorded in the journal.
- A run can also be named by its full branch name (`jackstay/<slug>-<id>`).
- `gates` says "no open gates" when there are none, a failed run no longer
  shows a stage as still active, and `--json` gives a stage's failure
  reason without repeating its class.
- `jackstay version` (and `--version`) prints the version, from the build's
  module and VCS information when no release version was set.
- `diff` with no changes says "no changes" on stderr, and so does
  attach's gate view; `status` with nothing to list says how to start.

### M1: the durable core

- Hash-chained journal (`<sha256> <json>` lines) with a global ledger, one
  journal per run, anchors, seals, torn-tail repair and a content-addressed
  blob store. Format v1 is documented in
  [docs/journal-format.md](docs/journal-format.md).
- Event-sourced engine with one actor per run, command de-duplication and
  timers derived from journaled timestamps.
- Detached shims that keep a step running while the daemon is down, and a
  supervisor that reattaches by offset after a restart.
- One git worktree and branch per run; harness commits with `Jackstay-Run`,
  `Jackstay-Stage`, `Jackstay-Effect` and `Jackstay-Journal` trailers; gate
  approvals bound to the exact head and patch digest that were shown.
- A file-only command mailbox; the daemon starts on demand, and fails
  closed on any journal write failure.
- CLI: `run`, `status`, `attach`, `gates`, `approve`, `reject`, `decide`,
  `show`, `diff`, `log`, `verify`, `cancel`, `retry`, `up`, `down`.
- `jackstay verify`: six checks from the frame hashes to the commit
  trailers.
- Crash suite that kills the daemon at every registered failpoint and
  checks that the run converges; a seeded random-kill soak; the
  [crash demo](examples/crash-demo/README.md).

### M0: scaffold

- Module, Apache-2.0 license, design document and CI.
