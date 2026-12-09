# jackstay design

jackstay runs agent-driven software work as durable, stateful stages
(spec → approve → implement → verify → review → approve → ship) underneath
existing coding agents. Its only source of truth is an append-only,
hash-chained journal, which is at once the state it resumes from and the
audit log of what happened.

This document describes how it works. The format of the journal is specified
separately in [journal-format.md](journal-format.md).

## How it works

### Processes

```
jackstay <command>     CLI. Reads journals directly; sends a command by dropping a file in the daemon's inbox.
jackstay daemon        One per data dir. The only journal writer. Runs the engine. Started on demand by the CLI.
└─ jackstay shim       One per child, detached. Owns the child's output files; records its exit durably.
   └─ claude -p …  |  codex exec …  |  sh -c "<check command>"
      └─ jackstay mcp  The agent's tool server. Spools the agent's tool calls into the attempt's mailbox.
```

Output and tool calls land in files, so a child keeps working while the daemon is down, and the daemon catches up from recorded offsets when it returns. `jackstay approve` is durable the moment its file is written: if the daemon is down the CLI starts it, and if it cannot start, the decision waits in the inbox.

- **Shim.** Runs in its own session, hands the output files to the child as its stdio (no pipes to break), holds a lock file for its lifetime, and writes `exit.json` atomically when the child ends. Cancel is requested by dropping a file, never by signalling a PID that might have been recycled.
- **Liveness without PIDs.** The daemon decides "running, finished, or lost" from `exit.json` and whether the shim's lock is still held.
- **Self-healing.** A shim that notices the daemon is gone starts it again, with backoff, unless you stopped it with `jackstay down` or the daemon's last start failed. Any command that needs the daemon starts it too, including after `jackstay down` or a reboot.
- **No idle daemon.** With nothing to supervise (no live child, no pending timer, an empty inbox for a minute) the daemon exits; the next command starts it again.
- **Environment.** A child gets the environment captured when its run was created, so a check behaves the same whichever shell happened to start the daemon.

### Data dir (`~/.jackstay`)

```
daemon.lock                        flock held by the daemon; holds pid, epoch, version, and ready once it has started
daemon.log                         the detached daemon's stdout and stderr, appended
stopped                            written by `jackstay down`; disables self-healing
daemon.err                         why the last daemon start failed; pauses self-healing until the next command
inbox/{tmp,new}/cmd_<ulid>.json    commands: run.create, gate.decide (also answers a question), run.cancel, run.retry, daemon.stop
inbox/bad/                         commands set aside: <name>.reason, and beside it the file itself unless its body may hold env values
replies/cmd_<ulid>.json            the daemon's reply (a convenience; the journal is the record); deleted after a day
replies/.tmp/                      replies being published
ledger.log                         global chain: daemon epochs; run created / anchored / repaired / sealed
ledger.log.torn-<ns>               a torn tail cut off the ledger, kept (also runs/<run>/events.log.torn-<ns>)
blobs/sha256/ab/<hex>              content-addressed, read-only: workflow, env, command output, patches, gate manifests
blobs/tmp/                         blobs being written
runs/<run>/events.log              the run's journal
runs/<run>/env.json                the run's captured environment (0600; removed once the run is sealed; a failed run keeps it for retry, until `jackstay clean` removes it with the worktree)
runs/<run>/attempts/<stage>.<visit>.<n>/
                                   launch.json shim.lock child.lock started.json child.json stdout.log stderr.log cancel exit.json
                                   M2: prompt.md context.json warnings.json out/<seq>.json out/.tmp/ in/<seq>.json in/.tmp/
worktrees/<run>/                   the run's git worktree, on branch jackstay/<slug>-<id>
tmp/git/git-<random>/              harness git's private GIT_DIR for one operation (0700); leftovers swept at daemon start
locks/repo-<hash>.lock             flock per repository (SHA-256 of its resolved common dir, first 12 bytes), held while a worktree is added or `jackstay clean` changes the repository
```

In each repository a run uses: its branch `jackstay/<slug>-<id4>`, its worktree registration, and, after `retry --fresh`, `refs/jackstay/<run>/failed/<attempt>`. `jackstay clean` removes these for runs that have ended (appendix K) and never touches the data dir's record.

Files are written tmp → fsync → rename, so a crash can also leave short-lived `.<name>.tmp-*` files beside them. Harness git's private `GIT_DIR`s (appendix K) live in `tmp/git/`, never in the OS temp directory, which agents may write; the daemon empties `tmp/git/` when it starts.

### Journal

- JSON Lines; each line is `<sha256-hex> <json>\n`, so every record checks itself. Each record names the hash of the one before it. Bytes are hashed as stored and never re-encoded.
- Append is one `write` plus fsync (`os.File.Sync` issues `F_FULLFSYNC` on macOS). A write error fails closed: the journal refuses further writes, and the daemon stops without writing `daemon.stopped` and exits 1, leaving shims and children running. The next daemon recovers from what is on disk.
- On open, only a final line with no newline counts as a torn write: it is copied aside, cut off, and the repair is itself logged. Any other damage quarantines that run and names the record; nothing is modified.
- **Anchors.** The ledger records each run's head hash after every gate decision, at daemon start and when the run is sealed, and every harness commit carries, in its `Jackstay-Journal` trailer, the hash of the journal record that asked for it. A shortened or replaced log is therefore caught, fully so once an anchor has left the machine (a pushed branch today, signed checkpoints in M3).
- Other processes read journals without locks, which is how `status`, `attach` and `verify` work with no daemon.

### Engine

- Event-sourced with a pure core: `Evolve(state, record) → state`, `Decide(state, now) → new records`.
- Decisions are journaled before anything acts on them. An intent (`effect.requested`, `attempt.requested`, `gate.opened`) is durable first; executors work from the outbox of intents that have no outcome yet, and always check the world before acting. Recovery is therefore the normal path, not a special one.
- One goroutine per open run owns that run's journal.
- Step-checkpoint semantics: resume from the last completed step. No deterministic replay of code.
- If an effect is not repeatable and its outcome is unknown after a crash, the engine opens a human gate instead of guessing.
- Timeouts, backoff and gate expiry are derived from journaled timestamps, not stored.

### Recovery matrix (each row gets a test)

As built (M2). "Kill" is `kill -9` of the process named; `cmd/jackstay` tests run the real binary, daemon and shim with the scripted fake agent.

| Failure | What happens | Tests |
|---|---|---|
| Daemon dies, child alive | Child continues. On restart the daemon reads output from the journaled offset and ingests spooled tool calls. Nothing re-runs. | `cmd/jackstay` `TestMatrixDaemonDiesAgentRuns`; `internal/crashtest` `TestCrash/points/attempt.started.journaled` (killed as an agent turn starts); `daemon` `TestCrashKillDuringStep` |
| Child finished while daemon was down | `exit.json` and the final stream event are ingested; the stage completes without re-running. | `TestMatrixAgentFinishedWhileDaemonDown` |
| Agent calls tools while the daemon is down, or the daemon dies after journaling a call and before answering it | The calls wait in `out/`; the next daemon journals each once, in order, and answers it (from the journal, for one already journaled) in `in/`. | `TestMatrixToolCallsSpooledWhileDaemonDown`; `TestCrash/points/attempt.tool_requested.journaled` |
| Daemon dies while an attempt is parked on a question | The question gate stays open (it is not opened again); the answer resumes the session once. | `TestMatrixDaemonDiesWhileParked`; `TestCrash/points/attempt.parked.journaled` |
| Daemon dies while a stage waits for a usage limit to reset | The journaled reset time holds: a daemon restarted before it waits (`status` says until when) and starts no attempt; one restarted after it starts the next attempt once. | `TestMatrixDaemonDiesDuringLimitWait` (the second daemon runs with its clock an hour ahead) |
| Agent dies or machine reboots | Attempt marked lost; a new attempt resumes the agent's own session in the same worktree, up to three times. | `TestMatrixAgentKilled`; `internal/supervisor` `TestShimKilledReattachWaitsForChild`; `engine` `TestGoldenLostIdempotentRetriedWithBackoff` |
| Child exited, but a process that left its process group still holds `child.lock` | The exit is observed but not reported while the lock is held, so the attempt stays live and nothing runs git on the worktree; the supervisor journals `attempt.held` once. `status`, `show` and `attach` say the attempt is waiting and give the `lsof` command that finds the process. Past the stage timeout (which also journals a cancel request the shim can no longer act on) a straggler gate opens: `recheck` once you have stopped the process (the gate opens again 3 s later if it still holds the lock), or `fail`, which records the attempt lost and fails the run (not `on_fail`: the process may still change the worktree). While the run is cancelling the gate opens at once (the cancel cannot finish while the process holds the lock); `fail` then records the attempt lost and the run is cancelled. A straggler gate open when a cancel arrives stays open. `retry` and `clean` are refused while a failed run's attempt is held. | `internal/supervisor` `TestExitWaitsForChildLock`; `engine` `TestStragglerOpensGate`, `TestStragglerRecheck`, `TestStragglerFail`, `TestStragglerWhileCancelling`, `TestStragglerGateSurvivesCancel`; `cli` `TestStragglerGate`, `TestStragglerGateFail`, `TestWaitingOnARealStraggler`, `TestRetryRefusedBesideAStraggler`; `cmd/jackstay` `TestMatrixAgentStraggler` (an agent's background process outlives it: the stage fails as `timeout` after `recheck`), `TestMatrixAgentStragglerCancel` |
| Shim dies while a process its child started still holds `child.lock` | The supervisor reports `held` once with `shim_died` (there is no `exit.json`, so the exit is unknown); the engine journals `attempt.held{shim_died}` and the straggler gate applies as above. Once the lock is free the attempt is lost and retried or resumed. | `internal/supervisor` `TestDeadShimWithStragglerIsHeld`; `engine` `TestStragglerDeadShim` |
| Daemon dies during `retry --fresh` | The snapshot and the reset are effects, each journaled before it is done: the snapshot is reconciled by its ref, the reset by the branch and tree; the visit is entered only after both succeeded. | `TestCrashRetryFresh`; `engine` `TestRetryFreshEffectFailures`, `TestRetryFreshIllegal` |
| Killed between scrubbing a run's attempt files and removing its `env.json` | `env.json` stays; the next removal (the daemon's, or `jackstay clean`'s) scrubs again, which changes nothing, and removes it. No file keeps a value. | `TestCrash/points/env.remove.after_scrub` |
| `jackstay clean` killed midway | Clean records nothing; run again, it finishes what is left (worktree, refs, branch). `verify` tolerates commits git dropped once the branch is gone. | `TestCrash/points/clean.before_branch_delete`; `cli` `TestVerifyAfterCleanAndGC` |
| Check command dies | Re-run; checks must be repeatable. | `TestCrash/points/attempt.spawn.after_fork`; `engine` `TestGoldenLostIdempotentRetriedWithBackoff` |
| Crash between a side effect and its record | Reconciled by idempotency key; a human is asked if ambiguous. A `git worktree add` a killed daemon left running is waited for and reconciled, also when a restarted daemon's own add lost the race to it. | `TestCrash/points/effect.before_do`, `…effect.after_do`; `engine/effects` `TestEffectFailpoints`; `engine` `TestGoldenLostRunOnceOpensAmbiguityGate`; `internal/gitws` `TestEnsureWorktreeWaitsForAnAddInProgress`, `TestEnsureWorktreeLosesARaceToAnotherAdd` |
| Crash while handling a command | The inbox file is redelivered and is a no-op the second time. | `TestCrash/points/inbox.after_append`, `…inbox.after_reply`; `daemon` `TestCrashInboxRedelivery` |
| Torn journal tail | Cut to the last intact record; damaged bytes kept aside; repair logged. | `TestCrash/points/journal.append.torn`; `internal/journal` `TestOpenDirRepairsATornRun` |
| Disk full, or any other journal write error | The daemon fails closed: it exits 1 without writing `daemon.stopped`; shims and children keep running; the command being handled stays in the inbox. A failed daemon writes no `daemon.err`, so shims keep trying to start one (5 s to 5 min backoff); a start on a still-full disk fails and writes `daemon.err` if it can. | `TestCrashENOSPC`, `TestCrashLedgerWriteFailure` |
| Second daemon | Refused by the lock. | `daemon` `TestSecondDaemonIsLocked` |

The default pipeline (below) runs end to end through the real daemon with the fake agent standing in for `claude` and `codex`: `cmd/jackstay` `TestEndToEndDefaultPipeline` (a question, both approvals), `…VerifyLoop` (a failing check sends the run back to `implement`, whose session continues with the check's output), `…ReviewLoop` (`changes_requested` does the same with the review), `…SpecRejected`, `…Cancel` (cancelled mid-`implement`) and `…LoopCap` (the loops used up, then `jackstay retry`).

### Workflow model

Ordered stages of three types: `agent` (a session), `command` (run by the harness) and `gate` (a human decision). Stages can loop back to an earlier one, with a cap.

A run reads `.jackstay/workflow.yaml` or `.jackstay/workflow.json` (the same schema as JSON). With neither, it runs the built-in default below (`workflow.BuiltinWorkflow`): the same file, with the checks detected from the repository and the built-in prompts (`builtin:spec`, `builtin:implement`, `builtin:review`) in place of `prompts/*.md`; the run stores those bytes as its workflow and says on stderr that it uses them. `jackstay init` writes the file and the prompts for you to edit. The crash demo (`examples/crash-demo/`) has a complete command-and-gate workflow.

```yaml
# .jackstay/workflow.yaml — this is also the built-in default
version: 1
defaults: {agent: builder, timeout: 45m, budget_usd: 5}
agents:
  builder:  {runner: claude}
  reviewer: {runner: codex, fallback: claude}   # a fresh claude session if codex is not installed
stages:
  - id: spec
    type: agent
    access: read
    prompt: prompts/spec.md
    produces: [spec]
  - id: approve-spec                   # you approve the spec before any code is written
    type: gate
    show: [spec]
    on_reject: spec
  - id: implement
    type: agent
    access: write
    prompt: prompts/implement.md
    needs: [spec]
  - id: verify
    type: command
    run: ["go build ./...", "go test ./..."]   # detected from the repo: Go, npm, Cargo, pytest, make
    on_fail: implement
    max_loops: 3
  - id: review
    type: agent
    agent: reviewer
    access: read
    session: fresh                     # each pass reads the code cold; other stages continue their session
    prompt: prompts/review.md
    needs: [spec]
    produces: [review]
    result:
      verdict: [approve, changes_requested]
    on_result:
      changes_requested: implement
    max_loops: 2
  - id: approve-ship                   # you approve the final diff at an exact commit
    type: gate
    show: [diff, verify, review]
    on_reject: implement
  - id: ship
    type: command
    idempotent: false                  # never re-run blindly after a crash; ask instead
    run: []                            # default leaves the branch ready; set to push, open a PR or deploy
```

The intent is the text given to `jackstay run`. The spec agent can put a clarifying question to you through the harness before it writes the spec.

- **Loops.** `on_fail` and `on_result` loops are automatic and capped by `max_loops` (default 3); after that the run stops and waits for you. `on_reject` is not capped, because you trigger it.
- **Sessions.** A stage that is revisited continues its earlier session with the new feedback (failing output, the review, your rejection note) unless it says `session: fresh`.
- **Checks.** With no workflow file, the check commands are detected from the repo. If nothing is detected, the run refuses to start and tells you how to set them.
- **Budget.** `budget_usd` covers one visit of a stage, across its resumes.

### Agents inside the harness

A runner adapter turns a stage into a command line and decodes the agent's event stream into common events (session bound, message, tool call, usage, turn ended).

- **Claude Code:** `claude -p --output-format stream-json --verbose --session-id <uuid> --setting-sources project --strict-mcp-config --mcp-config <file> --permission-mode … < prompt.md`; resume swaps in `--resume <uuid>`. The session ID is chosen and journaled before launch.
- **Codex:** `codex exec --json --ignore-user-config --ignore-rules -C <worktree> <sandbox> -c mcp_servers.jackstay.… - < prompt.md`; resume is `codex exec -C <worktree> resume … <thread_id> -`. The session ID is read from the first event and journaled then.
- **Fake agent:** a scripted stand-in that speaks the same stream and calls the same tools. No model, no network.

`access` compiles to each agent's own controls, and the agent's shell runs inside that agent's OS sandbox:

| `access` | Files | Shell |
|---|---|---|
| `read` | no edits | sandboxed, with nothing writable but temp space |
| `write` | edits inside the worktree | sandboxed: writes only in the worktree and temp space; network off unless the stage sets `network: on` |
| `full` | unrestricted | unrestricted; needs `allow_full_access: true` in the workflow file and is journaled |

Codex has this sandbox built in; jackstay configures it as a permissions profile over Codex's `:read-only` and `:workspace`, because the `-s` modes cannot deny reads (appendix G). For Claude Code it is its Bash sandbox, turned on through settings, with the repository's `.git` added to its write denies and secrets to its read denies (appendix G). Where an agent cannot sandbox its shell, the shell is limited to an allow-list instead (the workflow's `shell.allow`, defaulting to its check commands), and the journal records that weaker mode. The agent does not commit; the harness does. `budget_usd` is handed to agents that can cap themselves (Claude Code); an agent that reports no cost and takes no cap (Codex) runs with the budget unenforced, and each attempt's start is warned of it; budgets enforced by the harness are M3.

Failures follow a fixed policy (appendix B): crashes and transient errors resume the same session, up to three times; a used-up usage limit waits and then resumes; an expired login stops the run with a message.

Harness sessions are kept apart from your personal agent setup (plugins, skills, hooks, personal MCP servers, your agent config) by default, while your login still works; appendix G lists the flags, confirmed against both CLIs. The spike found that Claude Code read CLAUDE.md files in the directories above the worktree; as built (M2 task 5) it loads no setting source, which drops project and ancestor CLAUDE.md files alike (untested live), so `jackstay doctor` (task 8) prints this as an `info` line rather than warning about CLAUDE.md files above the worktree.

The agent acts on the run only through the `jackstay mcp` tool server:

| Tool | Purpose |
|---|---|
| `jackstay_context` | Intent, stage instructions, earlier artifacts and notes, answers to questions |
| `jackstay_artifact_read` / `_write` | Shared documents such as the spec and the review |
| `jackstay_note` | Leave a note for later stages |
| `jackstay_ask_human` | Put a question to you; if you don't answer promptly the session parks and is resumed with the answer |
| `jackstay_complete` | Finish the stage with a status, summary and structured result |

A stage ends with an explicit `jackstay_complete`. A session that stops without it, and is not parked on a question, is nudged once; then the attempt fails.

### Workspace

- One git worktree and branch (`jackstay/<slug>-<id>`) per run, created from the base commit. jackstay never touches your checkout, index or current branch.
- The harness commits at stage boundaries (you as author, jackstay as committer, trailers naming the run, stage and effect, and the hash of the journal record that asked for the commit). The harness is the only committer: the agent may read git (`status`, `diff`, `log`) but not stage or commit, since its sandbox denies writes to the repository's git directory (trust model); prompts say so. Before committing, the harness still requires the run branch to descend from the stage's starting commit, and fails the stage with `workspace_diverged` otherwise: a tamper check, not a licence for commits by anyone else.
- A gate shows `base..head` and stores the patch; an approval names the head SHA and patch digest it saw (the decision echoes the manifest's digest) and is refused if the branch has moved: before the gate stage succeeds, a `gate_check` effect requires the run branch to be at the manifest's head and the worktree to hold nothing more, and otherwise fails the run as `workspace_diverged`. (The command handler cannot look at git without making `Decide` impure, so the check is an effect the approval triggers; nothing after the gate runs until it has passed.)
- Checks are run by the harness, so a pass is the harness's observation, not the agent's claim.
- Worktrees live under the data dir. `workspace.root: sibling`, which would put them beside the repo for projects that use relative paths such as `replace ../other`, and `workspace.setup` are not built yet (roadmap, README): a workflow that sets either is refused when it is read ("not supported yet") rather than ignored.

### What a run looks like

```
$ jackstay run "Add rate limiting to POST /login"
run_01kf3x…   branch jackstay/add-rate-limiting-3x7q   from main@4c1d2e7

 ✔ spec          claude   2m14s  $0.41   spec (2.1 kB)
 ⏸ approve-spec  token bucket per IP+user, 5/min, 429 + Retry-After
                 [a]pprove  [r]eject with feedback  [v]iew  [d]etach  > a
 ✔ implement     claude  11m02s  $2.87   3 files +182 −14   commit 3f2a9c1
 ✖ verify        go test ./... failed    → back to implement (1/3)
 ✔ implement     claude   3m40s  $0.92   commit 8d1e0aa   (same session)
 ✔ verify        go build, go test       41s
 ✔ review        codex    4m05s          approve, 2 notes
 ⏸ approve-ship  main@4c1d2e7..8d1e0aa   3 files +188 −14   journal verified (212 records)
                 [a]pprove  [r]eject  [v]iew diff  [d]etach  >
```

Without a terminal it prints `gate approve-spec open: jackstay approve <gate>` instead of prompting. A gate whose options are not approve and reject, such as the ambiguity gate a lost run-once stage opens, is answered with `jackstay decide <gate> <option>` (`succeeded`, `failed` or `rerun`); `attach` prompts with the gate's own options and prints that command when there is no terminal.

### Trust model, stated plainly

Locally, jackstay is tamper-evident, not tamper-proof. In M1–M2 an approval is recorded with the OS user who owns the command file and how it arrived. An agent runs as the same OS user, so what stops it forging an approval is its sandbox: with the agent's OS sandbox on (the default wherever the agent CLI has one) it cannot write outside its worktree, and so cannot drop a command into the inbox. Two things weaken that, and the journal records both: an agent whose shell is allow-listed rather than sandboxed, and the verify stage, where the harness runs repo code, including code the agent just wrote, with your rights, as any local CI does. Sandboxed checks and signed approvals (M3) close both. The CLI also refuses to record a decision when it is invoked from inside an agent session, but that check is advisory, not a security boundary: it rests on `JACKSTAY_AGENT=1`, which every attempt's child gets and which a child can unset. Until signed checkpoints (M3), the chain detects edits but not a wholesale rewrite by someone who can also rewrite the anchors. Approvals from a separate machine, which the agent's machine cannot fake, are what the server and managed product add.

The repository's git directory needs the same protection, because the harness runs git there with your rights:

- The agent's sandbox MUST deny writes to the repository's `.git`: the common directory `<common>` (its `config`, `objects/`, `refs/`, `logs/`) and the `worktrees/<id>` administrative directories, the agent's own included. So the agent can read git but cannot stage or commit (not even `git status` can refresh its index); the harness is the only committer. Harness git trusts the repository's config, so that your own filters (git-lfs) and settings still apply.
- An agent whose shell is not sandboxed can therefore plant a filter driver or other config there that runs code on the harness's next `git add`, or plant files that stall harness git (a FIFO, say). This is the same weakening as above, and the journal records the weaker mode.
- An agent CLI runs git in its worktree when it starts, outside its sandbox, so the worktree's `.git` gitfile, which the agent's file tools could otherwise rewrite, is denied to them (Claude: `Edit(//<worktree>/.git)`; both sandboxes deny the shell writing it), and before every agent launch the supervisor checks that it still names the run's own administrative directory and that directory the repository's common directory.
- What runs outside an agent's sandbox (the agent CLI, the git it runs at startup, the programs it finds on its `PATH`, jackstay's tool server) must not lie where the sandboxed agent may write, nor may the data directory: an agent that replaced one would have its code run, with your rights, at the next attempt. Run creation and every launch check this (appendix G); the agent's `PATH` loses such directories.
- Harness git on a run's worktree runs only after the attempt's whole process tree has exited (its `child.lock` is free): a process still running could swap a path for a symbolic link between git's check and its use.

In M1 only command stages you wrote run in a worktree, so these matter from M2, when agents do.


# Appendix — implementation reference


## A. Journal (`internal/journal`)

Frame: `<64-hex H(n)> SP <json> LF`, with `H(n) = SHA-256(json bytes)` and `prev(n+1) = H(n)`. Anchors, seals and later signatures cite that one value.

```go
type Record struct {
    V       int             `json:"v"`
    Run     string          `json:"run,omitempty"`
    Seq     uint64          `json:"seq"`             // 1-based, gapless
    Prev    string          `json:"prev"`            // run genesis: hash of the ledger's run.created; ledger genesis: zeros
    ID      string          `json:"id"`              // evt_<ulid>
    TS      time.Time       `json:"ts"`              // UTC µs, clamped non-decreasing
    Epoch   uint64          `json:"epoch"`           // daemon epoch, the fencing token
    Type    string          `json:"type"`
    Actor   Actor           `json:"actor"`           // {kind: human|agent|system, principal, auth}
    Cause   string          `json:"cause,omitempty"` // input behind it: "cmd:<ulid>" or "out:<attempt>/<seq>"
    Stage   string          `json:"stage,omitempty"`
    Visit   int             `json:"visit,omitempty"`
    Attempt int             `json:"attempt,omitempty"`
    Effect  string          `json:"effect,omitempty"`
    Data    json.RawMessage `json:"data"`
    Hash    string          `json:"-"`               // H(seq)
    Raw     []byte          `json:"-"`               // exact stored JSON; state is built by decoding it
}
func Scan(r io.Reader, root string, fn func(Record) error) (Report, error) // Report{Records, Head, BadSeq, BadOffset, Reason, Pending}
func Open(path string, opt Options) (*File, *Repair, error)              // Repair is non-nil when a torn tail was cut off
func (f *File) Append(expect uint64, d ...Draft) ([]Record, error)        // fills v, run, seq, prev, id, epoch; clamps ts
func (f *File) Seal() error
```
Errors: `ErrCorrupt` (`*CorruptError{Seq, Offset, Reason}`), `ErrConflict`, `ErrSealed`, `ErrFailed`, `ErrTooLarge`, `ErrLocked`, `ErrRollback`.

- **Write:** marshal once; reject an embedded LF or a record over 1 MiB; one `Write` of the batch on an `O_APPEND` fd; `Sync`; then apply. A size mismatch before writing is `ErrConflict`. A write error fails closed (`ErrFailed`) without truncating. Batches are prefix-durable; `Decide` re-derives the rest. The daemon checks after every inbox poll for a failed ledger or run journal (an append, an anchor, a seal's fsync or its ledger record) and then fails closed itself (recovery matrix, disk full).
- **Open (daemon only):** verify every line: hash, `seq`, `prev`, non-decreasing epoch and ts. Let *rest* be the bytes after the last good record. If *rest* has no LF and is shorter than a maximal frame (at most 1,048,641 bytes) it is torn: copy it to `events.log.torn-<ns>`, fsync the copy, truncate, fsync, and log ledger `run.repaired{run, bytes, sha256, saved_as}` (for the ledger itself, `daemon.started.repaired`). Any other non-empty *rest* is `ErrCorrupt` naming seq `last+1`, with nothing modified. A sealed (0444) journal is never repaired: a torn tail there is corruption. A corrupt run is quarantined; a corrupt ledger refuses startup.
- **Readers** take no locks and never write: `fstat` once, read to that size, keep the longest prefix of valid frames, treat an LF-less remainder as pending. A record can be visible a few ms before its fsync, so only the journaled outcome acknowledges a command.
- **Unknown event types.** Ledger readers skip types they do not know. The daemon folds a run's records with `Evolve`, which fails on an unknown type, so the daemon fails the run closed. The CLI's readers (`status`, `show`, `attach`, `verify`) skip a run record whose type `engine.IsKnownType` does not know, with `engine.Skip`: the record must still follow the chain, after `run.created` and before the run ended, with no cause seen before (its cause is then consumed); the fold goes on after it. Each reader notes "unknown type <t> at seq N, skipped": `verify` still exits 0, `status` and `show` also list it in a `skipped` array of `{seq, type}` with `--json`, and `attach` prints the note in place.
- **Ledger and runs:** create is ledger-first (`run.created`, then a run genesis whose `prev` is that record's hash). Seal is run-first (terminal record, then fsync and chmod 0444, then ledger `run.sealed{run, last_seq, head, file_sha256, size}`). Recovery completes either half. `run.anchored{run, seq, hash}` follows every gate decision and daemon start. The daemon replays the ledger and unsealed runs only.
- **Blobs** go in place before the event that cites them: workflow file, prompts, policy, attempt spec, stdout/stderr and spool files (digested at exit), artifacts, what a gate approver saw. Events hold facts, scalars and `{sha256, size, type}` references, never env values. Every digest in an event (references, `workflow_digest`, `env_digest`, gate subjects, `seen`) is bare lowercase hex with no `sha256:` prefix. Deleting a blob that leaked a secret leaves the chain intact.
- Never re-marshal a record: Go 1.27's JSON encoder differs from earlier toolchains. A future Postgres store keeps the bytes as `bytea`.
- `Options.NoSync` skips fsync for ordinary tests, since a full flush costs milliseconds per append; crash and soak tests keep it on.

**What `jackstay verify` checks** (M1; `docs/journal-format.md` section 10 publishes it in full). Per run it prints `ok`, or `FAIL` naming the file and the first bad record, plus `note` lines; it exits 1 if anything failed, else 0.

1. Every frame's hash, and the chain, for the ledger and the run. An unfinished last line is a note (a write in progress).
2. The run's genesis points at the ledger's `run.created`; every ledger anchor and the seal (`last_seq`, `head`, `file_sha256`, size) match the run's journal.
3. Replaying the records through `Evolve` finds no illegal transition. A record of an unknown event type is skipped with a note (see "Unknown event types").
4. Every blob the journal cites, in the fields the event schema defines as references (and those inside a gate manifest), matches its digest. A missing blob is a note, not a failure, and verify still exits 0, because deleting a leaked secret is allowed. A look-alike reference in free-form data is not checked.
5. Every gate subject's digest is its manifest blob's SHA-256, and every `gate.decided.seen` equals that gate's subject digest.
6. With the repo at hand (`--repo`, or the one `run.created` names): every commit an effect recorded exists, its committer is jackstay, and its trailers name the run (`Jackstay-Run`), the effect's stage (`Jackstay-Stage`), the effect (`Jackstay-Effect`) and the hash of one of that effect's `effect.requested` records (`Jackstay-Journal`), as the commit reconcile requires. The journal records commit SHAs, not trees, so the tree is not checked. Then every commit on the run's branch since the base, and on `--ref` if given, whose `Jackstay-Run` names the run must name an `effect.requested` record of the journal in `Jackstay-Journal`: a commit that has left the machine is an anchor the journal cannot be rewritten past. Without the repo this is a note ("commits not checked").

## B. Events and state

IDs inside a run are structural, so `Decide` stays pure: attempt `verify.2.a1`, effect `verify.2.commit`, gate `approve-spec.1`.

Ledger: `daemon.started{epoch, version, prev_clean, repaired}` `daemon.stopping` `daemon.stopped{epoch}` `run.created{run, genesis, genesis_actor, workflow_digest, repo, base, created_by}` `run.anchored{run, seq, hash}` `run.repaired{run, bytes, sha256, saved_as}` `run.sealed{run, last_seq, head, file_sha256, size}` `command.rejected{command, reason, code, run}`. The payloads below are those of `engine/event.go`; agent-only ones (session, progress, tool, parked, completed, budget) are written from M2.

| Group | Run-journal events |
|---|---|
| run | `run.created{workflow, workflow_digest, workflow_blob, repo, base_commit, branch, worktree, intent, env_digest}` `run.recovered{epoch, ledger_seq, ledger_hash}` `run.failed{reason}` `run.retried{stage}` `run.cancel_requested{reason}` `run.cancelled` `run.completed{head}` `command.rejected{command, reason, code}` |
| stage | `stage.entered{kind, from{stage, visit, reason}, input_commit}` `stage.succeeded{output_commit}` `stage.failed{class, reason}` |
| attempt | `attempt.requested{spec, runner, model, effort, harness, prompt, policy, resume_of, idempotent}` `attempt.started{shim_pid, warnings}` `attempt.session_bound{native_session, model, version}` `attempt.progress{offset, usage}` `attempt.tool_requested{out_seq, tool, args}` `attempt.tool_answered{out_seq, answer}` `attempt.parked{gate}` `attempt.held{code, signal, child_lock}` `attempt.completed{offset, result, structured}` `attempt.cancel_requested{reason}` `attempt.exited{code, signal, offset, stdout}` `attempt.lost{reason}` `attempt.retry_scheduled{mode, at, count, class, reason, fresh}` |
| gate | `gate.opened{gate, kind, subject{kind, digest, manifest}, options, prompt, out_seq, expires}` (kind `approval`, `ambiguous`, `question`, `budget` or `straggler`) `gate.decided{gate, choice, seen, comment}` `gate.expired{gate}` `gate.superseded{gate}` |
| effect | `effect.requested{kind, params, try}` `effect.succeeded{result, reconciled}` `effect.failed{error, retryable}` `effect.ambiguous{evidence}` `effect.resolved{as, gate}` |
| other | `artifact.recorded{name, blob}` `note.added{text}` `budget.exceeded{scope, dim, limit, used}` `budget.extended{limit, gate}` |

| Run state | Event | Next |
|---|---|---|
| (none) | `run.created` | preparing |
| preparing | `effect.succeeded` (worktree), `stage.entered` | running |
| running | last `stage.succeeded`, then `run.completed` | completed, sealed |
| running | retries or loops exhausted: `run.failed` | failed (resting, unsealed) |
| failed | `run.retried`, `stage.entered` | running |
| preparing, running, failed | `run.cancel_requested` | cancelling |
| cancelling | attempts settled: `run.cancelled` | cancelled, sealed |

`blocked` is derived: an open gate and no live attempt.

- A gate's `subject.digest` is the SHA-256 of a small manifest blob listing exactly what the gate shows: head SHA and patch digest for a diff, blob digests for artifacts and check results (format: `engine/effects` package doc, and `journal-format.md`). A decision must echo it as `seen`, as bare lowercase hex. A lost run-once attempt opens a gate of kind `ambiguous` whose subject is the attempt itself, with options `succeeded`, `failed` and `rerun`; `jackstay decide <gate> <option>` answers it.
- A question from `jackstay_ask_human` is a gate of kind `question` whose decision carries the answer text; `jackstay answer` sends `gate.decide`.
- Gates do not expire unless the workflow sets `expires`; an expired gate fails the run, which rests and can be retried.
- `command.rejected` goes to the run's journal when the command names an open run, otherwise to the ledger.

| Attempt state | Event | Next |
|---|---|---|
| (none) | `attempt.requested` | requested |
| requested | `attempt.started` | running |
| running | `attempt.session_bound`, `attempt.progress`, `attempt.tool_*` | running |
| running | `attempt.completed` | completed |
| running, completed | `attempt.cancel_requested` | cancelling |
| running, completed, cancelling | `attempt.exited` or `attempt.lost` | exited or lost |

**What the engine does when an attempt ends.** A resume is a new attempt in the same agent session.

| Outcome | Action |
|---|---|
| `jackstay_complete{done}`, clean exit | harness commit; the stage succeeds |
| `jackstay_complete{failed}`, or a command exits non-zero | the stage fails: follow `on_fail` while loops remain, otherwise the run fails and rests until `jackstay retry` |
| `jackstay_complete{blocked}` | open a question gate showing the summary; your answer resumes the session |
| turn ended with no `jackstay_complete` and no open question | resume once with a reminder; a second time counts as an error |
| crash, lost, non-zero exit, `TurnEnded{transient\|error}` | resume after 10 s, 1 min, 5 min; at most 3 per stage visit, then the run fails and rests |
| `TurnEnded{resume_unavailable}` | start a fresh session with the stage prompt plus the notes and artifacts so far; counts toward the 3 |
| `TurnEnded{limit}` (usage window used up) | wait until the reset time the agent reports, else 15 min doubling to 2 h, then resume; does not count toward the 3 |
| `TurnEnded{budget}` | open a gate: extend the budget or stop |
| `TurnEnded{auth}` | the run fails and rests with a message to log in; no automatic retry |
| a command is lost (crash, reboot) | re-run, at most 3; a run-once command opens a gate instead |

As built so far (M2 tasks 4a, 4b and 4c: agent stages with the fake runner, what happens when an agent attempt ends without done, and questions, result loops, sessions across visits and budget gates), where it differs from the tables above:

- An attempt that called `jackstay_complete` is decided as in 4a, from the completion and the exit together: `done` with a clean exit succeeds; `failed` is class `agent_failed`, `blocked` opens a question gate (4c, below), and an accepted completion followed by a timeout, a lost agent, a signal or a non-zero exit fails the stage with `timeout`, `lost` or `exit`. It is not resumed: the agent said it was finished. The stage then follows `on_fail` or fails the run, as a failing command stage does.
- An attempt that ended with no accepted completion is decided by `engine/retry.go` (4b), in this order: an agent that could never start (`attempt.lost{cannot_start}`: a blob missing, an unknown runner) fails the run at once; a timeout (class `timeout`), a lost agent (`lost`) are resumed; `TurnEnded{auth}` fails the run with "log in to <runner>, then jackstay retry"; `TurnEnded{budget}` opens a budget gate (4c, below); `TurnEnded{limit}` waits and resumes; `TurnEnded{resume_unavailable}` starts afresh; a signal or a non-zero exit (class `exit`, or `transient`/`error` if the turn said so), or a `transient`/`error` turn end with exit 0, is resumed; a clean end is nudged once, and the second one in the visit is a counted resume of class `no_complete`.
- Every wait is journaled before it starts as `attempt.retry_scheduled{mode, at, count, class, reason, fresh}` on the attempt that ended: `mode` is `resume` (counted: `count` is its number in the visit, at most `MaxAgentResumes` = 3), `nudge` (at once, not counted) or `limit` (`count` is the number of usage limits in a row, not counted); `at` is the absolute time the next attempt is due, so a restart neither forgets nor restarts the wait and `NextWake` needs no policy; `fresh` says the next attempt starts a new session. When `at` passes the engine requests attempt N+1 with `resume_of` the ended attempt. The fourth counted failure fails the run (`run.failed`, no `stage.failed`) with a reason that lists each attempt's class and reason and points at `jackstay retry`, which starts a new visit with its own 3 (in the same session: see sessions across visits, 4c).
- Waits: resumes after 10 s, 1 min, 5 min (`engine.DefaultRetryPolicy`); a limit waits until the reset time the agent gave (`attempt.exited{reset_at}`, a time already past means at once), else 15 min doubling per limit in a row to 2 h. A limit with a reset time still counts in the doubling. `engine.Options.Retry` (and the daemon's `Options.Retry`) overrides the policy; tests use it, nothing else does.
- A resume is attempt N+1 with `spec.resume`, `spec.session` (the session the ended attempt bound, else the one it was itself resuming) and `spec.resume_prompt`: the digest of the whole `prompt.md` of the resumed turn, a short text naming the run, stage and visit (`engine.ResumeText`: "interrupted", or the nudge's reminder to call `jackstay_complete`), stored as a blob and also at the top level of `attempt.requested` (`resume_prompt`) like `preamble`. `spec.prompt` stays the stage's prompt, for `context.json`. A fresh start is attempt N+1 with the stage's prompt after the preamble and a new preset session, `engine.FreshSessionID` (the visit's own ID is not reused, since that session may exist). It is fresh when `TurnEnded{resume_unavailable}` said so, when the runner cannot resume (by name: fake, claude and codex can), or when no session was ever bound.
- `attempt.completed` is `{out_seq, status, summary, result}`, written when the engine accepts the agent's `jackstay_complete` call `out_seq` (it checks the call again against the stage's result schema), not at exit: the sketch's `offset` and `structured` have no source. The stage's outcome is decided at `attempt.exited`, from the completion and the exit together.
- The turn-end reason and the usage in all are fields of `attempt.exited` (`turn_ended`, `usage`): they are known for certain only at exit, and `attempt.progress` keeps carrying usage as it grows.
- `attempt.started` gains `warnings` (task 5): what the supervisor reported about the launch that did not stop it, one line each, kept on the attempt (`Attempt.Warnings`) and printed by `jackstay show`. Today the only source is a home secret directory whose search for links was cut short (appendix G).
- `attempt.session_bound` gains `warning`, set when the session the agent reports is not the one jackstay chose (`spec.session`, a UUIDv8-shaped ID from SHA-256 of the run, stage and visit, so `Decide` stays pure). A mismatch is recorded, not a failure.
- `attempt.tool_requested` gains `content_blob`: the supervisor stores a `jackstay_artifact_write`'s content as a blob and keeps only `{name}` in `args`. `artifact.recorded` and `note.added` gain `out_seq`, the call that caused them, so that a side record and its answer are written once across a crash between them.
- Answers: `jackstay_note` → `note.added` and `{id: note-<n>}`; `jackstay_artifact_write` → `artifact.recorded` and `{sha256, bytes}`, refused when the name is not in `produces`; `jackstay_complete` → `attempt.completed` and `{accepted: true}`, a second one refused; `jackstay_ask_human` → a question gate (4c, below); any other tool is refused. A refusal is `{ok: false, error{code: "refused", message}}`.
- `attempt.requested`'s spec carries the agent, runner, session, policy, the digests of the prompt, the preamble and (fake) the script, `produces`, the artifacts the agent may read (`needs` and `produces` that exist, as blobs) and the result schema; the top-level `preamble` is new. `run.created` gains `files` (prompt files and scripts, by path, to their blob digests) and `runners` (the runner chosen per agent).

As built in M2 task 4c (questions and parking, `jackstay answer`, `blocked`, `on_result` loops, sessions across visits, feedback, budget gates), with the rulings it made:

- **Questions.** `jackstay_ask_human{question, options, wait_seconds}` (wait 0 to 600 s, default 60) opens `gate.opened{kind: question, out_seq}` with ID `<stage>.<visit>.q<n>` (n counts the visit's questions). Its `subject.digest` is `engine.QuestionDigest`: SHA-256 of `question`, the run, the gate, the question and each option, each followed by a NUL byte; there is no manifest blob. The answer is the gate's `choice`: one of the options when there are any, else free text (at most 16 KiB, not blank). The gate's `prompt` is the question, `options` its options (`null` when there are none).
- An answer decided while the asking attempt is live is delivered as `attempt.tool_answered{answer}` for the call, whether or not the tool server is still waiting; the agent sees it in the same turn when it is.
- **Parking.** An attempt whose turn ends cleanly with a question of its visit still open is not nudged and nothing is counted: `attempt.parked{gate}` is journaled after its exit and the visit waits. The answer resumes the session (`retry_scheduled{mode: answer, gate}`, not counted) with a prompt that quotes the question and the answer (`Question: …` / `Answer: …`). A clean end with no open question, when a question the attempt asked was answered and has not yet resumed the session, resumes it the same way instead of a nudge (`questionAfterClean`). This covers an answer that came after the tool server stopped waiting, but before the exit. It also covers an answer the agent did get in its turn: the engine does not journal the call's deadline, so it cannot tell these apart, and the answer is simply repeated in the resume prompt. Each gate resumes the session at most once (`Retry.Gate`). A failure resume (crash, exit, lost) waits while any question or budget gate of the visit is open, then resumes as 4b says; `NextWake` holds no wake for it meanwhile.
- **`blocked`.** `jackstay_complete{blocked, summary}` opens a question gate whose question is `blocked: <summary>` when the completion is accepted. Whatever the exit, the visit waits on it, and the answer resumes the session (mode `answer`, not counted). Class `agent_blocked` is gone.
- **Supersession.** When a visit ends (a stage outcome, its commit, `run.failed`), its open question and budget gates are superseded first (`gate.superseded{gate}`), and `jackstay retry` supersedes every open gate of the run before it enters the stage, so no question outlives the work that asked it.
- **`jackstay answer <gate> <answer>|--choice N|-`** sends `gate.decide` with the gate's digest as `seen`; `-` reads the answer from stdin. `jackstay decide` refuses a question gate and names the answer command; inside an agent session (`JACKSTAY_AGENT=1`) answer refuses, as approve does. `gates`, `status` and `attach` show the question, numbered options and the exact command; `attach` prompts at an open question even while the agent runs and accepts an option, its number or free text.
- **Done needs its artifacts.** `jackstay_complete{done}` is refused while an artifact in the stage's `produces` is not written (`mcp.CheckProduced`, in the tool server and again in the engine). A gate's manifest lists unwritten artifacts as `missing`.
- **`on_result` loops.** A done completion whose result field names a stage in `on_result` sends the run back there (`stage.entered{from{reason: result}}`), counted in the stage's loops with `on_fail` and capped by `max_loops` (default `workflow.DefaultMaxLoops`); when they are used up the run fails and rests, naming the result. After a result `Evolve` accepts only the target's `stage.entered`: `run.completed` and any other stage are illegal.
- **Sessions across visits.** A visit after the first resumes, by default, the session that the latest attempt of the stage's previous visit bound, when the runner can resume and is unchanged: attempt 1 has `spec.resume`, `resume_of` that attempt, and a resume prompt from the feedback effect (`engine.VisitPrompt`: the run, stage and visit, then the feedback). This holds for every way back, `jackstay retry` included: a plain retry continues the session, so the agent keeps its context after an outside cause (a login, a usage limit, a flaky environment) is fixed. `session: fresh`, a runner that cannot resume, or no bound session start a new session with the stage's prompt; the feedback is then in `context.json` only.
- **Feedback.** Every visit after the first first runs a `feedback` effect (`<stage>.<visit>.feedback`), pure from the journal: `params.feedback{stage, visit, origin, from, class, reason, result, summary, artifacts, commands, attempt, code, signal, output}`. Origin is `on_result` (the source's result, summary and the artifacts it produced), `on_fail` (class and reason; for a command stage its commands, exit and the last 16 KiB of its output, `engine.MaxFeedbackOutput`, read by the executor, noted as no longer stored when the blob is gone), `on_reject`, `retry` (`jackstay retry`) or `return` (entered in order after the run went back to an earlier stage: why it went back, `RunState.Back`). The executor stores two blobs: `result.digest` (the feedback text, `spec.feedback`, `context.json` `feedback`) and `result.prompt` (the visit prompt).
- **Budget gates.** A turn that ends on its budget opens `gate.opened{kind: budget}` with ID `<attempt>.budget`, options `extend` and `stop`, and the attempt parks on it (`attempt.parked`); digest `engine.BudgetDigest` (SHA-256 of `budget`, run, gate and limit in cents, each followed by a NUL byte). `stop` fails the stage with class `budget`, which follows `on_fail`. `extend` journals `budget.extended{limit, gate}` with twice the budget (at most `workflow.MaxUSD`; no budget stays none) and resumes the session (`retry_scheduled{mode: budget, gate}`, not counted). The budget of a visit is the stage's or the latest extension in the visit.
- A nudge or limit retry for an attempt that cannot be resumed (a runner that cannot, or no session ever bound) starts a fresh session and is still not counted.
- `daemon.Main` takes `daemon.Options` for tests (the retry policy, and runners that stand in for `claude` and `codex`); `cmd/jackstay` passes a package variable that only its e2e tests set.

As built in M2 task 7 (the straggler gate):

- **Held.** When `exit.json` is written and the shim has let go of `shim.lock` but `child.lock` is still held, the supervisor reports `held` once per follow and the engine journals `attempt.held{code, signal, child_lock}` once per attempt (legal on a started, live attempt not yet held; illegal with an empty `child_lock`). The attempt stays live.
- **Straggler gates.** For the current visit's latest attempt, held and past its deadline, `Decide` opens `gate.opened{kind: straggler}` with ID `<attempt>.straggler` (then `.straggler.<k>`), options `recheck` and `fail`, and a prompt naming the attempt, its exit, the lock, the timeout and `lsof <lock>`; digest SHA-256 of `straggler`, run, gate and lock path, joined by NUL bytes. `recheck` opens the next gate `engine.StragglerRecheck` (3 s, a constant so `NextWake` stays policy-free) after the decision's time (`Gate.DecidedAt`, from the record's `ts`) if the lock is still held; `fail` journals `attempt.lost{reason: "abandoned: …"}` and `stage.failed{class: straggler}`, which fails the run (`run.failed`), never `on_fail`, since the straggler may still be changing the worktree. A straggler gate whose attempt has ended is superseded. While the run is cancelling (M2 task 8) the gate opens at once for a held live attempt, with a prompt that says the cancel cannot finish; `fail` journals `attempt.lost{reason: "abandoned: …"}` and the cancel completes (`run.cancelled`). Straggler gates open when a cancel arrives are not superseded while their attempt is live. A shim that died while the lock is held is reported as `attempt.held{shim_died: true}` (no code or signal), and the gate's prompt says how the step exited is unknown.
- **Fresh retry.** `run.retried{stage, fresh: true}` (refused before any stage was entered) is followed by two run-level effects (empty stage): `retry.<seq>.snapshot` (`params{path, branch, attempt}`, the failed visit's latest attempt, or the visit when it had none; `result{sha, ref}`) and then, once it succeeded, `retry.<seq>.reset` (`params{path, branch, head}`, `head` the run's last stage commit; `result{sha}`). `stage.entered` follows, with `from{…, fresh: true, failure, snapshot}`; `Evolve` refuses a fresh entry before the reset succeeded, and a plain entry while a fresh retry is pending. An agent stage starts a new session; its feedback (origin `retry`, with `head`) names the failure, the snapshot ref and the reset commit. A snapshot or reset that fails retryably is retried after its backoff; one that fails otherwise fails the run again.

A pending timer keeps the daemon running.

## C. Engine

```go
func Evolve(s RunState, r journal.Record) (RunState, error) // never mutates s; an error poisons the run
func Decide(s RunState, now time.Time) []journal.Draft
func Outbox(s RunState) []Intent
func NextWake(s RunState) (time.Time, bool)
```

- **Actor loop**, one per open run, fed by a bounded inbox of commands, observations and effect outcomes: `Decide` → dry-run `Evolve` → append → swap state, repeated to a fixpoint (cap 100); dispatch `Outbox` minus in-flight; reset one timer to `NextWake`. The ledger sits behind a mutex.
- `Decide` is an ordered rule list over the stage visit's phase: gate, work, commit, done.
- **Deadlines** are a journaled `ts` plus a duration (stage timeout from `attempt.started`, gate expiry), or a journaled absolute time (an agent's next attempt: `attempt.retry_scheduled{at}`); a restart recomputes them and overdue ones fire at once. `Decide(s, now)` is `DecideWith(s, now, RetryPolicy{})`; the actor calls `DecideWith` with `Options.Retry`. The policy only sets the `at` a new `attempt.retry_scheduled` gets, so `NextWake` reads it from the state alone.
- **Fencing:** `flock` on `daemon.lock`; files are opened `O_CLOEXEC` so shims never inherit it. `epoch`, from ledger `daemon.started`, is stamped on every record and regressions are rejected. A run's first record in a new epoch is `run.recovered`.
- **Lock probes** use `LOCK_SH|LOCK_NB` and owners retry `LOCK_EX`, so a probe can never make an owner fail to start.
- **Backpressure:** the directories are the queues. The inbox reader and the supervisor block on a full actor inbox (`Options.InboxSize`), and the supervisor coalesces progress to one observation per 15 s. There is no cap on concurrent attempts, and git calls are not serialised per repository: each intent is dispatched on its own goroutine. Run creation and ledger appends are serialised inside the engine; git lock contention other than `index.lock` fails the effect.

**Commands.** The command ID is the inbox file's ULID; `run.create` yields run `run_<ULID>`. It also carries the environment the CLI captured; the daemon writes that to `runs/<run>/env.json` (0600), stores the non-secret part as a blob and journals its digest in `run.created`. State keeps `Seen map[cause]seq`. If `cmd:<id>` is already seen, rewrite the reply from the recorded outcome and unlink. Otherwise append exactly one outcome carrying the cause (`run.created`, `gate.decided`, `run.cancel_requested`, `run.retried`, `daemon.stopping` or `command.rejected`), fsync, write the reply, unlink. Rejections are journaled too, so a redelivered command can never flip its answer. `gate.decided` requires `seen == subject.digest`. The actor is the owner uid of the command file (`fstat` on the opened fd, `O_NOFOLLOW`), `auth: "file-owner"`; names inside the JSON are untrusted. A file that still has two links is mid-publish: it is left for the next poll, and set aside only if it still has two links after ten minutes (appendix I). Commands carry `not_after` so a stale cancel cannot fire days later; a run command past it is rejected as expired. (M1's `daemon.stop` ignores it; `jackstay down` writes the `stopped` marker first and removes an unread stop file.)

**Seam to the supervisor** (`engine/seam.go`, as built in M1, with the tool spool of M2):
```go
type AttemptRef struct{ Run, Stage string; Visit, N int }           // engine/outbox.go
type Cursor struct{ Offset int64; OutSeq uint64 }                    // engine/state.go; OutSeq: the last tool call journaled
type Observation struct {
    Run  string; Ref AttemptRef
    Kind string                       // ObsStarted | ObsProgress | ObsExited | ObsLost | ObsTool
    ShimPID int                       // started
    Offset  int64                     // progress, exited: end of the last whole stdout line
    Usage   Usage                     // progress
    Code    int; Signal string        // exited
    Stdout  *blob.Ref                 // exited
    Reason  string                    // lost; tool: why the spool file is bad
    OutSeq  uint64; Tool, CallID string; Args json.RawMessage; ArgsBlob *blob.Ref; At time.Time // tool
}
type Sink interface{ Observe(Observation) } // the engine; blocks while the run's inbox is full
type Supervisor interface {
    StartAttempt(ctx context.Context, ref AttemptRef, spec AttemptSpec, sink Sink) error // idempotent per ref; follows to the end
    Reattach(ctx context.Context, ref AttemptRef, from Cursor, sink Sink) error          // follows a started attempt to the end
    CancelAttempt(ctx context.Context, ref AttemptRef) error                             // drops the cancel file; returns once durable
    AnswerTool(ctx context.Context, ref AttemptRef, outSeq uint64, answer json.RawMessage) error // writes in/<outSeq>.json; idempotent
}
type Effects interface {
    Do(ctx context.Context, run string, s RunState, id string, spec EffectSpec) journal.Draft // reconciles first; one outcome draft
}
```
The model is "observations through a sink": a supervisor never returns what it saw. `StartAttempt` and `Reattach` block until the attempt's end (exited or lost) has been reported, or `ctx` is done; cancelling `ctx` stops only the watching, never the child. Only an explicit `ObsLost` ends an attempt as lost: an error, or a return before the end, means the supervisor lost track, and the engine follows the attempt again (`StartAttempt` if not started, else `Reattach` from the journaled cursor) after 1 s doubling to 30 s. Start and watch of one attempt share one in-flight key, so there is one follower per attempt. Repeats are harmless: the engine drops a `started` for a started attempt, progress or an exit at or below the journaled offset, and anything for an ended attempt. The stream cursor is `Offset`: each `attempt.progress` or `attempt.exited` carries the end of the last whole stdout line. `exited` is reported only once `child.lock` is free (appendix E).

**Tool-call spool (M2, built).** The seam carries an agent's tool calls:
- `Observation` has kind `ObsTool` with `OutSeq`, `Tool`, `Args` (json.Marshal's fixed-point form), `ArgsBlob`, `CallID` and `At`. While following an attempt (start and reattach), the supervisor reports only `out/<OutSeq+1>.json`, then the next, polling as it tails stdout: lower names are skipped, a gap waits for the missing file, a file still being published (a second link) is left for the next poll, and files are never deleted or renamed (the tool server numbers after the highest name). Every 10 s while following, the supervisor sweeps `out/.tmp` with the rule below (half-published age one minute), so a tool server that died between link and unlink does not hold up every later call. A file that is not a valid `mcp.Request` with `seq` equal to its name (or is not a regular file, or is over 8 MiB, the tool server's own bound) is reported once with an empty `Tool` and the reason. Stream and spool are both drained before the end is reported; at the end a file with a second link counts as published (its writer is gone), and a gap ends the drain. `Reattach` honours `from.OutSeq`.
- The engine turns `ObsTool` into one `attempt.tool_requested{out_seq, tool, args, args_blob, call_id, error}` with `cause: out:<attempt>/<n>`, dropping `n <= Cursor.OutSeq` and anything for an ended attempt; a bad file is journaled with `tool: ""` and `error`. `Evolve` advances `Cursor.OutSeq` and keeps the call in `Attempt.Tools`, pending until `attempt.tool_answered{out_seq, answer}`, which is legal once per requested call of a live attempt. Arguments over `MaxInlineArgs` (256 KiB) go to the blob store as `args_blob`, so the record stays under the journal's 1 MiB. Each input yields at most one record that advances exactly one of the two cursors.
- `AnswerTool(ctx, ref AttemptRef, outSeq uint64, answer json.RawMessage) error` writes `in/<outSeq>.json` with `mcp.WriteReply`; `answer` is the journaled `{ok, result}` or `{ok: false, error}`. It is idempotent (an identical reply already there is success; a different one is an error and is not overwritten) and fire-and-forget: `Outbox` lists an `answer_tool` intent for every answered call of a live attempt, dispatched when the answer is journaled, at daemon start, and again whenever the attempt is followed again, because `in/` is a projection of the journal.
- What the engine answers, and the records a call produces (`note.added`, `artifact.recorded`, `attempt.completed`, a question gate), arrive with agent stages.

**Resume (M2 task 4b, built).** There is no `ResumeAttempt`: a resume is `StartAttempt` with a spec that says so (`Resume`, `Session`, `ResumePrompt`), so start, follow, reattach and the in-flight key are one path. The supervisor writes the resume prompt's blob as the whole `prompt.md` and runs the runner's resume command line; any agent attempt N > 1 first waits while attempt N-1's `child.lock` is held (appendix E). `Observation` carries `ResetAt` (exited: the reset time of a usage limit) and `CannotStart` (lost: the agent can never start, so the engine does not retry it). `Capabilities` come from the runner (appendix F); the engine keeps the runners that can resume by name, since `Decide` reads nothing but the state.

**Store** (`engine/store.go`; the data directory now, perhaps a database later). Errors are the journal package's: `journal.ErrConflict` for a wrong `expect` or a run that already exists, `journal.ErrSealed` for an append to a sealed run, `fs.ErrNotExist` for a run that is not there.
```go
type Store interface {
    Epoch() uint64                    // the daemon epoch stamped on every record
    Ledger() journal.Head             // what run.recovered cites
    Runs() []string                   // open runs: created, not sealed, not quarantined
    CreateRun(run string, ledgerData map[string]any, genesis journal.Draft) (journal.Record, error) // ledger first, then the genesis
    Append(run string, expect uint64, drafts []journal.Draft) ([]journal.Record, error)            // durable on return
    Read(run string, fn func(journal.Record) error) error  // chain verified; sealed runs too
    Anchor(run string) error          // the run's head into the ledger
    Seal(run string) error            // after the terminal record; leaves Runs
    AppendLedger(drafts ...journal.Draft) ([]journal.Record, error)
    ReadLedger(fn func(journal.Record) error) error
    Close(clean bool) error           // clean records an orderly stop
}
```
Engine errors: `ErrNotFound`, `ErrRunSealed`, `ErrGateDecided`, `ErrStaleSubject`, `ErrExpired`, `ErrIllegal`, `ErrPoisoned`.

## D. Effects

The executor always calls `Reconcile`, and `Do` only when it reports not done.

| Effect | Idempotency key | Reconcile | Ambiguity → human |
|---|---|---|---|
| Create worktree | run ID: fixed path, branch, pinned base SHA | the repository's worktree registrations, read directly (not with `git worktree list`), plus the branch ref; finish a partial add | No |
| Start shim (agent) | attempt dir; shim locks, then claims | no claim: not done; lock held: running; lock free with `exit.json`: exited; else lost | No: resume the native session |
| Run command | same; exports `JACKSTAY_IDEMPOTENCY_KEY` | same | No: re-run |
| Git commit | trailer `Jackstay-Effect` (plus `Jackstay-Run`, `-Stage`, and `-Journal`: the hash of the effect's latest `effect.requested`) | search the stage's input commit up to the run branch's tip for a commit by jackstay whose run, stage and effect trailers match and whose journal trailer is any of the effect's request hashes; a clean tree gives `{sha: <branch tip>, empty}` | No |
| Run-once command (`idempotent: false`) | attempt dir | `exit.json` or nothing | **Yes**: mark succeeded, mark failed, or re-run |
| Write artifact | content digest | re-put the blob | No |
| Gate check (after an approval) | gate visit | none needed: it changes nothing; branch tip must equal the manifest's head and `add -A` into a private index must give the head's tree, else `workspace_diverged` | No |

A stage's `run` list is one attempt: the commands run in order, each announced by a marker line so output and failure can be attributed, stopping at the first failure.

A killed daemon can leave a `git` child finishing: treat `index.lock` contention as retryable and reconcile again; never delete the lock.

## E. Shim file protocol (one attempt directory per child)

| File | Writer | Content |
|---|---|---|
| `launch.json` | daemon | `{v, argv, cwd, stdin:"prompt.md", env_file, env_set, interrupt:"INT", grace_ms:[5000,10000], max_wall_ms}` |
| `shim.lock` | shim | flock `LOCK_EX`, taken first and held for the shim's life, close-on-exec |
| `child.lock` | shim | flock `LOCK_EX` on a descriptor the child inherits (not close-on-exec). Held means the shim, the child, or a descendant that kept the descriptor is alive: a hint that something is still running, never proof of which process |
| `started.json` | shim | the claim, created `O_EXCL` after the lock and before the child starts: `{v, attempt, shim_pid, argv_sha256}` |
| `child.json` | shim | after start: `{child_pid, pgid}`. Used by the shim and shown to you in messages; the daemon never signals it |
| `stdout.log`, `stderr.log` | child | opened `O_APPEND` 0600 by the shim and passed as the child's stdio fds |
| `cancel` | daemon | presence requests cancel; shim polls every 200 ms |
| `exit.json` | shim | `{v, exit_code, signal, ended_at, stdout_bytes, cancel:{requested}, error}`; spawn failure is `exit_code:-1` plus `error` |
| `context.json` | daemon | agent stages, before the agent starts: what `jackstay_context` returns (appendix H) |
| `warnings.json` | daemon | agent stages, before the shim starts, only when the launch has warnings: a JSON array of lines (a home secret directory too big to search whole for links; a budget the runner cannot enforce), journaled with `attempt.started` |
| `artifacts/<name>` | daemon | the content of each earlier artifact `context.json` lists, which `jackstay_artifact_read` checks against the listed sha256 |
| `out/<seq>.json`, `out.lock` | tool server | the agent's state-changing tool calls, numbered under a flock on `out.lock` (appendix I) |
| `in/<seq>.json` | daemon | replies to those calls (appendix I) |

- All JSON files are written tmp → fsync → rename → fsync dir.
- An agent attempt after the first of its visit (a resume or a fresh start) runs in the same worktree, so the supervisor does not create its directory or start its shim while the previous attempt's `child.lock` is held: it probes the lock every poll (logging once) and starts once it is free, or at once if the attempt has already been started. A resumed attempt's `prompt.md` is the resume prompt alone (appendix B).
- Shim: `SysProcAttr{Setsid:true}`, stdin `/dev/null`. Child: `Setpgid:true`.
- Cancel and `max_wall_ms` ladder: `interrupt` to the child, then SIGTERM to `-pgid`, then SIGKILL to `-pgid`.
- Child env is the run's captured environment (`env.json`), whose `PATH` keeps only absolute entries (M2 task 5), so the shim's lookup of `argv[0]`, and a command's lookups, never search the worktree; agent runners whose agent is the user's program pass an absolute `argv[0]` anyway: the allow-list `PATH HOME USER SHELL LANG LC_* TMPDIR TZ`, the names each runner declares, and the names in workflow `env.pass`, as they were in the shell that ran `jackstay run`. Secrets are captured only for names listed in workflow `env.secret`; they live only in `env.json` (0600, removed at seal; a failed run, which is not sealed, keeps it so `retry` can use it, until `jackstay clean` removes it with the worktree), never in the journal or a blob. What a stage prints or an agent sends through its tools is scrubbed of them (M3 item 1, as built): the supervisor loads `env.json` and the attempt spec's `secret` names and replaces each value of 8 bytes or more (whole, line by line, and JSON-escaped; longest first) with `[env.secret NAME]` before it puts the stdout and stderr blobs, takes a tool call's arguments apart, or hands an observation's text to the engine (`internal/scrub`). `attempt.exited` cites the stderr blob and counts the replacements. The raw `stdout.log`, `stderr.log` and `out/` files are rewritten scrubbed (aside, fsync, rename) before `env.json` is removed, at seal or by `jackstay clean`; a crash between the two (failpoint `env.remove.after_scrub`) leaves `env.json`, and the next removal does both again. `env.pass` values, like the allow-list, are in the environment blob for good. Agents normally need none, because they use their own stored login. The shim sets `JACKSTAY_AGENT=1` last, so no launch file can drop it; the CLI refuses decisions (exit 3) when it is set. It is an advisory marker, not a boundary: a child can unset it (trust model).
- The shim checks every few seconds that `daemon.lock` is held; if not, and there is neither a `stopped` marker nor a `daemon.err`, it starts `jackstay daemon`, backing off from 5 s to 5 min. A daemon whose startup fails writes `daemon.err`; the next CLI command clears it. A daemon that fails closed on a journal write error writes no `daemon.err`, so shims keep trying to start one.
- When the child exits, the shim sweeps what is left of the child's process group before it writes `exit.json`. A descendant that left the group (its own process group or session) survives the sweep; while it keeps the inherited `child.lock`, the daemon does not report the attempt ended, so no harness git runs on the worktree. For the same reason nothing can stop it: the shim is the only process that signals the child's group, and it has exited (see the first row below).

Daemon verdict for an attempt the journal says is running:

| `exit.json` | `shim.lock` | Verdict | Action |
|---|---|---|---|
| present | any | finished, once `child.lock` is free | `exit.json` is read at once, but the end is not reported while `child.lock` is held: a descendant that left the child's process group (`setsid`, say) kept the descriptor and still runs, so the attempt stays live in the journal and no harness git touches the worktree. Once the shim has let go of `shim.lock` too (so the lock is not the shim's own, in its last moments), `status`, `show` and `attach` print `exited (code N); waiting for a process still holding <dir>/child.lock — find it with: lsof <dir>/child.lock` (`--json`: `waiting_on_child_lock` and `child_lock`; they only probe the lock and never take it), and you stop the process. The supervisor journals `attempt.held` once, and when the stage timeout passes with the lock still held the engine opens a straggler gate (`<attempt>.straggler`, appendix B) that asks you to stop the process and `recheck`, or `fail` the run. Until then the stage timeout only journals `attempt.cancel_requested`, which changes nothing (only the shim signals, and it has exited); `jackstay cancel` waits like any other, with the run in `cancelling`; a daemon restart reattaches and waits again. Once the lock is free: drain output from the journaled offset and record exit (an idempotent stage whose exit is recorded after its timeout fails as timed out; a run-once stage that exited 0 still succeeds) |
| absent | held | alive | reattach: tail from offset, whole lines only |
| absent | free, claim present | shim died | signal nothing. While `child.lock` is held, something from the attempt is still running: wait. The supervisor journals `attempt.held{shim_died: true}` (no code or signal), and when the stage timeout passes with the lock still held the engine opens a straggler gate, as in the first row, whose prompt says how the step exited is unknown (appendix B). Once the lock is free: record lost; resume or re-run |
| absent | free, no claim | never started | start again |

"Claimed but unlocked" always means the shim is dead, because the lock is taken before the claim. A recorded PID is never a target: only the shim, as the parent, signals the child's group, and the daemon signals nothing. Proving later that a PID is still the same process needs its start time, which the standard library cannot read on macOS. So when a shim is killed outright, its child is left to finish by itself: the daemon starts nothing else in that worktree while `child.lock` is held. Once the stage timeout has passed with the lock held, a straggler gate asks you to stop the process, with `exit.json` or without (the rows above say what each case shows). Known residue: a process that dropped the inherited descriptor is invisible to `child.lock`, so such a straggler can outlive a killed agent unnoticed. A shim that panics tears its child down before it exits.

## F. Runner interface (M2)

```go
type Runner interface {
    Name() string
    Capabilities() Capabilities
    Probe(ctx context.Context) (Probe, error) // path, version, auth mode — for doctor
    Launch(t Turn) (Launch, error)            // pure: golden-testable
    NewDecoder() Decoder
}
type Turn struct {
    AttemptDir, Workdir, PromptFile string
    Session string; Resume bool               // pre-set or prior native session ID
    Policy  Policy                            // Access, Shell, Network, BudgetUSD
    Model, Effort, Hermetic string
}
type Launch struct {
    Argv []string; EnvSet map[string]string
    EnvPass []string                          // fixed per runner: captured when the run is created
    Files map[string][]byte                   // extra files to place in the attempt dir
    Interrupt syscall.Signal
}
type Decoder interface {
    Decode(line []byte, off int64) []Event    // unknown types become Raw, never an error
    Finish(exit Exit) []Event
}
type Capabilities struct{ PresetSessionID, Resume, PermissionPrompt, NativeSandbox, CostUSD, BudgetCap bool }
```

Common events: `SessionBound{ID, Model, Version}`, `Message`, `ToolCall`, `ToolResult`, `Usage{In, Out, CacheRead, CacheWrite, CostUSD, Cumulative}`, `TurnEnded{ok|limit|budget|auth|transient|error|resume_unavailable}`, `Warning`, `Raw`. Reattach rebuilds decoder state by replaying from offset 0 to the journaled offset without emitting.

As built (package `runner`, M2 task 2), where it differs from the sketch above:

- The sketch's open types are `Policy{Access, Network string; Shell []string; BudgetUSD workflow.USD}`, `Probe{Path, Version, Auth string; Installed bool}` and `Exit{Code int; Signal string; Error string}`. `Exit` is the decoder's view of the shim's `exit.json`: `runner` does not import the shim, and the engine converts. `Turn.Hermetic` is reserved for the adapters' isolation mode; nothing reads it yet.
- The events are one `Event` struct with a `Kind` (`session_bound`, `message`, `tool_call`, `tool_result`, `usage`, `turn_ended`, `warning`, `raw`) and the fields of each kind, rather than a type per event, so that the engine can journal any event as JSON and read it back without loss. The session ID is `Session` (not `ID`); `Usage` is a nested object whose `CostUSD` is a float, since an invocation can cost a fraction of a cent; `turn_ended` carries `Reason`, for `limit` an optional `ResetAt`, and a `Text` explanation; `raw` keeps at most 4 KiB of the line, as valid UTF-8, plus the line's whole length.
- Every event carries `Offset`, the byte offset just past the newline of the line that produced it; `Decode`'s `off` is that offset. Only whole lines are decoded: `Replay(d, data, upTo)` feeds the whole lines that end at or before `upTo` and leaves a partial last line for later.
- `Finish` returns the `turn_ended` a stream did not write, if any (for the fake agent: `ok` after a clean exit, otherwise `error`).
- The supervisor (M2 task 4a) reads an agent's stdout a poll at a time, only the bytes appended since the last poll, and holds at most 8 MiB of one line: a longer line is skipped up to its newline, logged and folded as a `raw` event, so a runaway agent cannot exhaust the daemon's memory. On reattach it streams the journaled prefix through the same reader rather than `Replay` over the whole prefix in memory. Runners are chosen by name from a registry in `supervisor.Options` (`fake` → `runner.NewFake(<the jackstay executable>, script)`); the shim gets `Launch.Argv`, `EnvSet` (plus `JACKSTAY_IDEMPOTENCY_KEY` and `JACKSTAY_RUN`), `Interrupt` and the run's captured environment.
- The fake runner's argv is `<exe> fake-agent --script <attempt>/fake-script.json --attempt-dir <attempt>`, plus `--session <id>` for a new session or `--resume <id>`: the sketch had no way to hand a preset session to the fake agent, which reports it first, as `session_bound`. A script's `tool` steps start `<exe> mcp --attempt-dir <attempt>` and call it like a real agent, writing `tool_call` and `tool_result` events.
- As built (M2 task 5): `runner.CapabilitiesOf(name)` is the capability table (fake: preset session and resume; claude: those plus native sandbox, cost and budget cap; codex: resume and native sandbox), so the engine, which decides from the journal with no runner at hand, takes its resume and preset-session choices from it. `Turn` gained `GitCommonDir`, `DataDir`, `HomeDir` (what a sandbox protects) and `Exe` (the agent's executable as the run resolved it); `Policy` gained `SpentUSD` (what the visit's earlier invocations reported) and `ShellAllowList` (unused: Claude refuses it). A runner may also be a `Preflighter`: `Preflight(Turn) error` reads the worktree and the supervisor calls it before every launch, a refusal being an attempt that cannot start. Before every launch of a runner with `NativeSandbox` the supervisor also calls `gitws.CheckLinks(repo, worktree)` (the link-back check harness git makes, `checkLinkBack` after `adminDir`): the worktree's `.git` gitfile must name the administrative directory git registered for it and that directory's `commondir` the repository's common directory, since the agent CLI runs git in the worktree at startup, outside its sandbox (final M2 review, I2); a refusal is an attempt that cannot start. For a runner with `NativeSandbox` the supervisor fills the three directories: the common git directory of the run's repository (`gitws.CommonDir` of `run.created.repo`, never read from the agent-writable worktree), the data directory, and `HOME` from the run's captured environment (else the daemon's). `runner.Exit` did not need a stderr tail: Claude reports an unknown session in its stdout `result`.
- As built (M2 task 6, the Codex adapter): `runner.Exit` gained `Stderr`, the last 16 KiB (`runner.MaxExitStderr`) of the attempt's `stderr.log`, and `EndedAt`, the shim's `ended_at`. Codex reports an unknown thread, and a missing login before any thread, on stderr alone, with nothing on stdout, so its decoder's `Finish` reads them there. The supervisor reads the tail when it finishes the stream, after `exit.json` exists, through the no-follow regular-file reader (`fsread`), so a decoder rebuilt on a reattach sees the same text; a file that is missing, a link or unreadable is an empty tail, never an error. The registry has `codex` → `runner.NewCodex(<the jackstay executable>)`. What Claude's adapter built for the sandbox is shared, not copied: the home secrets and their link resolution (`runner/homesecrets.go`: `homeSecrets`, `ResolveHomeLinks`, `homePaths`), the worktree walk (`runner/preflight.go`: a `worktreeCheck` per runner naming what it refuses: `.claude` for Claude, `.codex` and `.agents` for Codex) and the `--version` probe. The capability table's fake row gained `CostUSD` (a script reports whatever cost it says), so that "reports no cost and takes no cap" picks out Codex alone: for such a runner with a `budget_usd`, the supervisor adds a launch warning (`warnings.json`, then `attempt.started.warnings`) that the budget is not enforced. The engine needed no change: an attempt with no bound session starts fresh, a bound thread is resumed, and the budget gate, which opens on reported cost, never opens for Codex.

## G. Agent command lines (confirmed by the M2 spikes, 2026-12-05: Claude Code 2.1.326, Codex CLI 0.167.0)

Both run with the run's captured environment only. The desktop and IDE hosts of these CLIs export dozens of `CLAUDE_*`/`ANTHROPIC_*` variables (an API proxy, the account, a messaging socket); inherited, they would make the child part of that host session, so they are never in the allow-list.

**Claude Code.** The daemon mints a UUID and journals it before launch.
```
claude -p --output-format stream-json --verbose --session-id <uuid> \
  --setting-sources project --settings <att>/claude-settings.json \
  --strict-mcp-config --mcp-config <att>/claude-mcp.json \
  --permission-mode acceptEdits --allowedTools "mcp__jackstay__*" \
  --permission-prompts none --max-budget-usd <n> --model <m>   < prompt.md
resume:  same, with its files written into the new attempt directory and --resume <uuid> in place of --session-id <uuid>
```
- `claude-mcp.json`: `{"mcpServers":{"jackstay":{"command":"/abs/jackstay","args":["mcp","--attempt-dir","<att>"]}}}`.
- `claude-settings.json`: `{"sandbox":{"enabled":true,"autoAllowBashIfSandboxed":true,"allowUnsandboxedCommands":false,"filesystem":{"denyWrite":["<repo common dir>"],"denyRead":["~/.ssh","<JACKSTAY_HOME>",…]}}}`. The sandbox allows writes in the working directory and temp space and denies network; by default it also allows writes to the repository's common `.git`, which `denyWrite` closes (`git status`, `diff` and `log` keep working). It restricts no reads by default, hence `denyRead`. With the sandbox denied, the model asks to run outside it; `--permission-prompts none` refuses, and `allowUnsandboxedCommands:false` removes the option.
- Write and Read tools outside the working directory are refused under `acceptEdits` with `--permission-prompts none`, and listed in `result.permission_denials`.
- Isolation (spike; superseded by the as-built list below): `--setting-sources project --strict-mcp-config` keeps the subscription login and drops personal plugins, hooks and MCP servers. CLAUDE.md files in **ancestor directories of the worktree still load** (the repo's own is intended); `jackstay doctor` warns when one exists above the worktree root. `--safe-mode` also drops `--mcp-config` servers and is not usable. `--bare` disables subscription login; offer it only with an API key.
- Relaunch: `--session-id` with an ID already used fails ("Session ID … is already in use"). An attempt whose claim exists relaunches with `--resume`; if that reports "No conversation found with session ID", the session was never persisted and `--session-id` is safe again.
- Stream: `system/init` → `SessionBound`; `assistant` → `Message`/`ToolCall` (MCP tools are deferred: a `ToolSearch` call precedes the first use; names are `mcp__jackstay__<tool>`); `user` tool_result → `ToolResult`; `tool_progress` heartbeats every 30 s during a long call; `rate_limit_event.rate_limit_info{status, resetsAt, rateLimitType}`: any status other than `allowed` → `TurnEnded{limit}` with `resetsAt` as the wait; `result` → final `Usage` and `TurnEnded`. Decide from `result.is_error` and `result.terminal_reason` (`completed`, `aborted_tools`, `api_error` with `api_error`), never from the exit code or `subtype` alone: an interrupted run exits 0, and an unreachable API reports subtype `success` with `is_error:true`. Only `exit.json` ends the attempt.
- Cost: `result.total_cost_usd` is per invocation, not cumulative across resumes; the visit's spend is the sum.
- Signals: SIGINT exits 0 within a second with a `result` (`terminal_reason:"aborted_tools"`); SIGTERM exits 143 with no `result`. The session resumes after either.
- `access: read` → `--permission-mode dontAsk --allowedTools mcp__jackstay__* Bash --disallowedTools Edit Write NotebookEdit`, with `denyWrite` covering the worktree. Bash is allowed by name because the first live run (task 9) showed `dontAsk` denying a sandboxed `git ls-files`: it denies what no rule allows without consulting the sandbox's auto-allow, which `acceptEdits` does. Bash still runs in the sandbox, with no unsandboxed fallback, and every sandboxed turn sets `sandbox.failIfUnavailable: true` (the binary: "Exit with an error at startup if sandbox.enabled is true but the sandbox cannot start"; by default Claude warns and runs commands unsandboxed), so that neither this allow rule nor the auto-allow of `write` applies outside the sandbox (from the security review of the change). *Untested live:* that Claude honours the key from a `--settings` file; no live run saw the sandbox fail to start. An attempt that exits at startup with no `result` is an agent that exited non-zero (`runner.TestClaudeDecoderExitAtStartup`): resumed at most `MaxAgentResumes` times, then the run fails. (`--restricted` is a candidate; not yet tested.)
- As built (M2 task 5; run live in M2 task 9 with Claude Code 2.1.326: the default pipeline in a throwaway repository, a resume of the same session, and an `access: read` sandbox probe; what was and was not seen live is listed in docs/usage.md, "Claude Code"):
  - argv[0] is the absolute path `run.created.runner_paths["claude"]`: at run creation the daemon takes the first regular executable `claude` in an absolute directory of the captured `PATH`, skipping one inside the data directory (or a link into it), and refuses the agent ("not installed") when there is none; this is the "installed" check, made against the `PATH` the agent would run with rather than the daemon's. The captured `PATH` itself keeps only absolute entries, for every stage.
  - Agent-writable space (final M2 review, I1; `runner/writable.go`). What runs outside the sandbox must not lie where the sandboxed agent may write, or the next attempt runs the agent's code with the user's rights. `runner.WritableAreas` is the run's captured `TMPDIR`, `runner.SystemTempDirs` (`/tmp`, `/private/tmp`, `/var/tmp`, `/private/var/tmp`) and the data directory, each as named and resolved. At run creation the daemon journals the CLI's real path (`filepath.EvalSymlinks`) in `runner_paths`, and refuses the run.create, naming the directory and not falling back, when `runner.CheckNotExposed` finds the named path, any link it follows on the way (resolved component by component, each link checked where it lies) or the real path in one of them; `jackstay doctor` fails such a CLI. Before every launch of a runner with `NativeSandbox` and access `read` or `write`, the supervisor refuses (an attempt that cannot start) when the data directory lies in the `TMPDIR` or a system temp directory, or when `CheckNotExposed` refuses jackstay's own executable (`Options.Exe`: the tool server) or the journaled CLI; and it sets the agent's `PATH` explicitly in `env_set`, from the run's (else, with no `env.json`, the one the shim would pass on: the daemon's), without the entries that lie or lead there (`runner.SafePath`), warning of them; a `PATH` with nothing left refuses the launch. An agent CLI that needs a program only found in a dropped entry fails on its own. Not built: a temporary directory per run that jackstay makes and gives the agent as its `TMPDIR` (M3). Tests empty `SystemTempDirs` in `TestMain`, since their temporary directories may lie under `/tmp`; their stand-in CLIs are hard links (or copies) of the test binary, so that the real path keeps the CLI's name.
  - `--setting-sources=` (an empty list) replaces `project`: Claude 2.1.326's parser maps `""` to no sources (`if(e==="")return[]`), the enabled set always adds `flagSettings` and `policySettings` (so `--settings` applies), and it emits `--setting-sources=` itself for child sessions. Project `CLAUDE.md`, rules, skills, commands and agents load only when `projectSettings` is enabled, so they are dropped too, ancestor `CLAUDE.md` files included; the repository's own `CLAUDE.md` is no longer read. The login is not a setting source.
  - Access full → `--dangerously-skip-permissions`, no sandbox (the workflow must say `allow_full_access: true`; the policy is journaled with each attempt).
  - Settings, every turn: `autoMemoryEnabled:false` (with `CLAUDE_CODE_DISABLE_AUTO_MEMORY=1` in `EnvSet`), `disableAllHooks:true` (a key the binary documents for "your user settings or --settings file"), `permissions.deny: ["Edit(//<worktree>/.claude/**)", "Edit(//<worktree>/.git)"]` (`//` is the absolute-path form of the binary's own rule lists; the file tools are held by these rules, not by the sandbox, and the gitfile says where the git that Claude runs at startup, outside its sandbox, finds its config; Write and NotebookEdit are taken to be covered by Edit rules, *untested live*). Sandboxed turns add `denyWrite` `[<common dir>, <worktree>/.git, <worktree>/.claude(, <worktree> for read), <data>/<entry> for every runner.DataDirEntries name: everything at the top of the data directory but worktrees/, pinned by TestEndToEndDataDirEntriesAreNamed]` (`<worktree>/.git` is the linked worktree's gitfile, which git in the worktree only reads; denied so the agent cannot put a directory in its place; the data directory's entries because writes there are otherwise refused only for want of an allow, which a data directory inside Claude's own temp directory would supply, and not the whole data directory, whose deny would win over the worktree inside it), `denyRead` for the home secrets (keys, cloud, registry and package credentials, keyrings, keychains, shell histories, `~/.claude`, `~/.claude.json`, `~/.codex`) and the whole data directory, `allowRead` `[~/.claude/shell-snapshots (and where it leads)(, <worktree> when strictly inside the data directory, never the data directory itself)]` (the binary: "Paths to re-allow reading within denyRead regions"; Bash runs a snapshot from there; the attempt directory is not re-allowed, since the MCP server that reads it runs outside the sandbox), and for network on `allowedDomains:["*"]`. Found in the first live run (task 9): the run's captured `TMPDIR`, resolved (`Turn.TempDir`), is the sandbox's `allowWrite`, the temp space the design promises beside Claude's own; the supervisor leaves it out, with a launch warning, when `runner.CheckTempDir` refuses it (it holds or lies in the data or home directory, the repository's common git directory or the worktree's own `.git`, since Codex's more specific `write` entry would win over the `read` entry around it, or has a character a sandbox path pattern could read as a glob), and Launch refuses such a `TempDir` itself. Codex's profile gives the same `TempDir` a `write` entry, in both profiles: the live run's read-only Codex reviewer could not run `go test` (no temp space under `:read-only`).
  - Home secrets behind links (`runner.ResolveHomeLinks`, run by the supervisor before each sandboxed launch, into `Turn.HomeLinks`; a sandbox checks the resolved path, so a deny on the name alone would miss). Each secret, and `~/.claude/shell-snapshots`, is also denied (or re-allowed) where it leads when it resolves elsewhere (a dotfile manager's links). Inside each secret directory, each link that leads out of it is denied where it leads (`~/.ssh/id_ed25519` → elsewhere). That walk is breadth first, at most 4 levels deep, and examines every entry at the top of the secret; below the top it lists at most 4,096 directories per secret (`runner.HomeWalkDirs`), the shallower first. Only a listing is charged: the listing gives each entry's type, so plain files and links cost nothing more. 4,096 is far above what a key or credential directory holds and covers the first levels of a well-used `~/.claude`; a secret at the bound adds about 0.1 s to a launch (4,096 listings took 70 to 100 ms warm on the development Mac). Dangling links are skipped. `access: full` resolves nothing.
  - When the bound cuts a secret's walk short the attempt still starts (a normal `~/.claude` can exceed it, and refusing would stop most users), but not silently: `ResolveHomeLinks` returns a warning naming the directory, the supervisor logs it, writes it to `warnings.json` in the attempt directory before the shim starts, and reports it with the start (`Observation.Warnings`, read back from the file, so a daemon that reattaches reports it too); the engine journals it as `attempt.started{warnings}`, and `jackstay show` prints it under the attempt. What the warning means: links in the directories left unlisted are not denied where they lead, so the sandboxed shell may read a file kept outside the secret through one; the secret's own deny stands. The depth bound gives no warning: 4 levels is the documented reach.
  - Errors, with one rule for resolving a secret and for opening or listing a directory inside one. One that does not exist (or is gone by the time the walk reaches it) is skipped. `EACCES` or `ENOTDIR` (this user may not look into it, or a parent is a file) is skipped when no component from `HOME` down to it is a link (each is `lstat`ed, never followed; `homeLinkOnTheWay`): its named deny stands, and the agent, the same user, cannot get through it either, since a sandboxed agent may write only its worktree and temporary space, and Seatbelt and bubblewrap count chmod and rename as writes, so it cannot change those permissions (*untested live*). With a link on the way (the secret itself included: `~/.ssh` → a mode-000 directory) the stopping point may be where the agent can write, so the attempt is refused, naming the link. Any other error (a link loop, an I/O error) refuses a sandboxed attempt, naming the path and what to do.
  - `Preflight` walks the whole worktree before every launch (`lstat` only, never following a link; only the worktree's own `.git` skipped, a nested `.git` walked like any directory; at most 1,000,000 entries, more is a refusal; about 20 ms for 20,000 files on the development Mac) and refuses any path component named `.claude` in any letter case (directory, file or link), a link whose target, as text or joined to the link's directory, has such a component, any link that `filepath.EvalSymlinks` cannot resolve (dangling, a loop, no permission) or that resolves outside the worktree's real path (no lexical shortcut, which a linked parent followed by `..` would defeat), any link that resolves to or into the worktree's own `.git` (compared without letter case), a worktree that is itself a link, and a worktree whose own `.git` is not a regular file (jackstay's worktrees are always linked ones, made by `git worktree add`, whose `.git` is a gitfile; a directory or link there would go unwalked). Every other link resolves to a real path inside the worktree and outside its `.git`, which the walk visits. Found in the first live run (task 9): Claude Code 2.1.326 makes `<cwd>/.claude/.cc-writes`, the directory it stages atomic writes in, during a turn, so a resumed turn found `.claude`. The walk allows a top `.claude` that is a directory holding only `.cc-writes`, itself a directory, by their exact names (`runner.ClaudeOwnDir`); what `.cc-writes` holds is walked by the same rules; and the harness's staging (`git add -A`, then `git reset -q <start> -- ':(top).claude/.cc-writes'`) puts that path back as the stage's start had it, so it stays out of commits and of the gate check, also when the user's excludes ignore `.claude` (where naming it to `add`, even as an excluded pathspec, fails).
  - Sandbox paths are real paths: the supervisor passes the worktree, `HOME` and the data directory through `filepath.EvalSymlinks` (the common git directory already is), since the sandbox matches resolved paths and a deny written through a link would miss. Nothing under `.claude` is allowed (settings, hooks, commands, skills and agents can all widen what an invocation may do). The shell allow-list mode is refused.
  - `--max-budget-usd` is the visit budget less the summed spend of its earlier invocations, at least $0.01; the engine opens the budget gate when that spend reaches the budget.
  - Decoder (`resultReason`, in this order): a result with no `is_error` → `error`; any `is_error:false` → `ok`, whatever its `terminal_reason` (a choice: Claude says the turn succeeded, and the engine's nudge covers a turn that stopped without completing); after a usage limit in the stream → `limit`; "No conversation found" → `resume_unavailable`; subtype `error_max_budget_usd` or terminal reason `budget_exhausted` → `budget`; `api_error` `authentication_failed`, `oauth_org_not_allowed` or `cloud_credential_error`, or, when `api_error` is empty, a not-logged-in text (`Not logged in`, `Please run /login`, `Invalid API key`, `Failed to authenticate`) → `auth`; `api_error` `overloaded`, `server_error`, `rate_limit`, `unknown`, `connection_failed`, `no_response` or `stream_idle_timeout`, or terminal reason `api_error` with no `api_error` → `transient`; anything else (`aborted_tools` included) → `error`. `rate_limit_event` status `allowed` is nothing, `allowed_warning` a warning, `rejected` or any other a `limit` turn end.

**Codex CLI.** The session ID is `thread_id` in the first `thread.started` event. As built (M2 task 6; `runner/codex.go`), for `access: write`:
```
<codex> exec --json --ignore-user-config --ignore-rules --skip-git-repo-check \
  --disable plugins --disable apps --disable hooks --disable memories \
  --disable remote_plugin --disable plugin_discovery_prefetch --disable skill_search \
  --disable shell_snapshot \
  -c skills.include_instructions=false -c skills.bundled.enabled=false \
  -c allow_login_shell=false -c 'shell_environment_policy.inherit="core"' \
  -c 'shell_environment_policy.set.JACKSTAY_AGENT="1"' \
  -C <worktree> \
  -c 'default_permissions="jackstay"' -c 'permissions.jackstay.extends=":workspace"' \
  -c 'permissions.jackstay.filesystem={"<path>"="read"|"deny"|"write",…}' \
  -c permissions.jackstay.network.enabled=false \
  [-m <m>] [-c 'model_reasoning_effort="<e>"'] \
  -c 'mcp_servers.jackstay.command="/abs/jackstay"' \
  -c 'mcp_servers.jackstay.args=["mcp","--attempt-dir","<att>"]' \
  -c 'mcp_servers.jackstay.default_tools_approval_mode="approve"' \
  -c mcp_servers.jackstay.tool_timeout_sec=900   -   < prompt.md
resume:  <codex> exec -C <worktree> resume <every other flag above, new att> <thread_id> -   < prompt.md
```
- `<codex>` is the absolute path the run resolved (`run.created.runner_paths`). `Launch` is pure and golden-tested; every string inside a `-c` value is written by one TOML basic-string helper (quote, backslash and control characters escaped), never by concatenating a path. `EnvSet` and `EnvPass` are empty: Codex needed no variable beyond the allow-list. `Interrupt` is SIGINT.
- `--ignore-user-config` drops `config.toml` (whose `sandbox_mode` and `approval_policy` a user may have opened up) but not installed plugins or personal skills; the `--disable` flags and `skills.*` keys drop those. `shell_snapshot` is disabled too (beyond the spike's list): the snapshot is taken from the user's login shell and kept under `~/.codex`, which the sandboxed shell may not read. The repo's AGENTS.md (worktree root) is read; ancestors above the git root are not.
- Without `default_tools_approval_mode="approve"`, `exec` refuses every MCP tool call ("requires approval, but approval policy is never"). `tool_timeout_sec` is 900, above the 600 s the tool server's longest wait (`jackstay_ask_human`) takes, so the tool server ends a wait, not Codex.
- The default shell is a login shell (`zsh -lc`) that sources the user's dotfiles; `allow_login_shell=false` makes it `zsh -c`.
- `inherit="core"` keeps only the core variables in the shell's environment, which drops the `JACKSTAY_AGENT=1` the shim gives Codex itself; `shell_environment_policy.set.JACKSTAY_AGENT="1"` puts it back, so the CLI's (advisory) refusal of decisions reaches the agent's shell as the trust model says. *Untested live.*
- **Sandbox: a permissions profile, not `-s`.** The spike's `-s workspace-write` denies writes outside the worktree and to the common `.git`, but no sandbox mode can deny a read, and task 5 established that the agent's shell must not read home secrets or the data directory. Codex's permission profiles can: `permissions.<name>.filesystem` maps absolute paths to `read`, `write` or `deny`, over a built-in base (`extends`). The binary holds the error "`sandbox_mode` and `default_permissions` overrides cannot both be set", and `-s` is taken to set `sandbox_mode` (an inference from the binary, not yet watched), so a sandboxed turn passes no `-s`. `access: write` extends `:workspace` (the working directory and temporary space writable; the names `.git`, `.codex` and `.agents` under a writable root stay protected), `access: read` extends `:read-only`. The filesystem table, one inline table because `-c` splits its key at every dot: `read` for the common git directory, `<worktree>/.git`, `<worktree>/.codex`, `<worktree>/.agents`; `deny` for every home secret (the list Claude uses, each where it is named, where its link leads and where the links inside it lead; nothing is read back, `~/.claude/shell-snapshots` included) and for the whole data directory; and the worktree again (`write`, or `read` for `access: read`) when it lies strictly inside the data directory, never the data directory itself. A path named twice keeps the strictest access. Codex reads a table key holding `*?[]{}` as a glob, so `Launch` refuses a turn whose sandbox paths hold one, naming it. Temporary space is left writable (`:workspace`'s default; the spike's `exclude_slash_tmp`/`exclude_tmpdir_env_var` are not set): builds and tests need it, Claude's sandbox leaves it writable too, and the trust model already assumes it. `network.enabled` follows the stage's `network`. Checked without a session: `codex features list -c …` loads both profiles (and a path with a quote) without error. **Not checked: that `exec` enforces them** (task 9).
- `access: full` → `-s danger-full-access`, the documented no-sandbox mode (`exec` never asks for approval, so the bypass flag is not needed). On a resume it goes before the subcommand, with `-C`.
- The shell allow-list mode is refused: Codex has its own sandbox.
- `resume` has no `-s` or `-C` of its own, so `-C` (and `-s danger-full-access`) go before the subcommand. A resume needs a thread that is a lowercase UUID; a new thread takes no session, and `Launch` refuses one. An unknown thread fails with exit 1, nothing on stdout, and `Error: thread/resume: thread/resume failed: no rollout found for thread id <id> (code -32600)` on stderr → `TurnEnded{resume_unavailable}` from `Finish`, when no thread started, the exit code is not zero and no signal killed the process.
- Preflight (`Codex.Preflight`, the walk Claude's uses): `.codex` (project `config.toml` for a trusted project, hooks, rules, agents, skills) and `.agents` (skills, plugin marketplaces) anywhere in the worktree, in any letter case, are refused, as is a link that could lead to one; `AGENTS.md` and `AGENTS.override.md` are allowed. `.mcp.json` and `.codex-plugin` are read only inside a plugin's root, and plugins are disabled, so they are not refused.
- Decoder (`runner/codex_decode.go`): `thread.started` → `SessionBound` when `thread_id` is a UUID (it becomes an argument later), with `model` and `cli_version` if the line has them (0.167.0 prints neither). `item.completed` `agent_message` → `Message`. `item.started`/`item.completed` of `command_execution` (tool `shell`, input `{"command"}`; a non-zero `exit_code` is an error whose text is `exit status N`, the output `aggregated_output`), `mcp_tool_call` (tool `mcp__<server>__<tool>`, as Claude names them; `error.message` or the result's text) and `file_change` (input `{"changes"}`) → `ToolCall`/`ToolResult`, `status: failed` an error; an item that completes without having started is both at once. `item.completed` `error` → `Warning`. `turn.completed` → `Usage{In, Out, CacheRead, CacheWrite, Cumulative:false}` and `TurnEnded{ok}`; Codex's `input_tokens` includes `cached_input_tokens` and `cache_write_input_tokens`, so `In` is what is left after them. `turn.failed` and `error` → `TurnEnded` by the message, in this order: "usage limit" or "rate limit exceeded" → `limit`; a login message ("Please sign in again", "Please log out and sign in again", "authentication session could not be refreshed", "401 Unauthorized", "codex login", "Not signed in", "Not logged in", "no Codex credentials were found") → `auth`; "stream disconnected before completion", "exceeded retry limit", "Connection failed", "error sending request", "server overloaded", "high demand", "response stream dropped", "stream closed before response.completed" or "unexpected status 5xx" → `transient`; anything else (out of credits included) → `error`. An `error` line starting "Reconnecting..." is Codex's own retry notice: a `Warning`. Codex prints `error` and then `turn.failed` for one failure; the last end stands. Everything else (`turn.started`, reasoning, todo lists, `item.updated`, unknown types, malformed lines) → `Raw`.
- Limit reset: "try again at Dec 9th, 2026 3:15 PM" is read in the daemon's local zone (Codex prints local time with no zone); "try again at 3:15 PM" names no day, so `Finish` places it on the day of the exit's `ended_at` (the next day if that time had passed) and ends the turn again with the reset time; with no exit time, or no time in the message, the engine's own wait applies. The messages are from the binary's strings, not from a recorded failure.
- `Finish`, otherwise: a process that could not start → `error`; one that exited non-zero by itself before any thread started → `resume_unavailable` or `auth` by its stderr tail (above); nothing else on stderr (xcrun and xcodebuild noise) is a failure. SIGINT exits 1 at once with no `turn.failed` and sends the tool server `notifications/cancelled`; SIGTERM exits 143: neither ends the turn in the stream, and the engine decides from the exit. The thread resumes after either.
- Budget: none is passed; see appendix F.
- Tested without running Codex: golden command lines, the decoder on scrubbed spike transcripts and hand-written failure transcripts (`runner/testdata/codex`), a fuzz test, and a stand-in `codex` (`internal/codexstandin`) through the real supervisor, shim and daemon.

## H. Tool server (`jackstay mcp --attempt-dir <att>`) (M2)

- stdio, newline-delimited JSON-RPC 2.0, one locked writer, logs on stderr, exits on stdin EOF, never sends requests.
- Serves the `initialize` handshake: it echoes the client's protocol version when it is `2025-03-26`, `2025-06-18` or `2025-11-25`, else answers `2025-11-25`, with `capabilities:{tools:{}}`. `server/discover` (the stateless 2026-07-28 revision) gets -32601: Claude Code then falls back to `initialize` and works, as the spike showed, while the 2026-07-28 result shape is pinned by nothing we can test, so serving only the `initialize` generation is the tested path. Requests before `initialize` are served too. Seen in the spikes: Claude Code sends `server/discover` (2026-07-28) first and falls back to `initialize` with `2025-11-25` on -32601; Codex sends only `initialize` with `2025-06-18`. Claude Code puts its tool-use ID in `tools/call` `_meta["claudecode/toolUseId"]`; Codex sends `notifications/cancelled` when interrupted. Both waited 130 s on a blocked call without timing out (Codex with `tool_timeout_sec` raised).
- `tools/list` is a compiled-in table, so it works with the daemon down and with no `context.json`. `tools/call` returns `{content:[text], structuredContent, isError}`. A tool's own failure (bad input, a name the stage does not produce, no `context.json`, an `out/` that cannot be written) is `isError` with a plain message the model can act on; JSON-RPC errors are for protocol faults only (an unknown tool is -32602). Lines over 8 MiB are a parse error and are discarded as they arrive; batches are -32600. `tools/call` requests run concurrently, so a waiting question does not hold up the rest; `notifications/cancelled` ends a wait and its request gets no response; stdin EOF ends every wait and the server exits 0.
- `context.json` (`mcp.Context`, `v:1`): `{run_id, stage, visit, attempt, intent, workspace, instructions, produces[], artifacts[{name, sha256, bytes}], notes[{id, stage, text}], feedback?, result_schema, answers[{question_id, gate?, question, answer}]}`. An answer's `question_id` is `q-<stage>.<visit>.a<n>-<out_seq>` (`mcp.QuestionID`) of the attempt and tool call that asked it, the same ID the `jackstay_ask_human` reply gave, so an agent told a question is pending finds its answer by it in a later attempt; `gate` (set by the daemon) is the question gate's ID, `<stage>.<visit>.q<n>`, which `jackstay answer` takes. `feedback` says why the visit started (failing check output, the review, a rejection note). The content of each listed artifact is `<att>/artifacts/<name>`, placed by the daemon; a read that does not match the listed sha256 and size is refused.
- Every state-changing call is spooled to `out/` (appendix I) and answered as soon as the file is durable, with or without a daemon; only `jackstay_ask_human` waits, for `in/<seq>.json`, polling every 200 ms. Reads come from `context.json`, `artifacts/` and the attempt's own spool, so `jackstay_context` includes the notes, artifacts and answers of this attempt, and a server restarted on the same attempt continues numbering and still refuses a second `jackstay_complete`.
- As built (M2 task 4a): the supervisor writes `context.json` before it starts the agent, with `instructions` the stage's prompt text, `artifacts` the stage's `needs` and `produces` that exist, copied to `<att>/artifacts/<name>`, and `feedback` empty until 4c. The engine answers each spooled call (appendix B, "As built so far"); `jackstay_note`'s `{id}` is the server's own `note-<seq>`, and in run state a note's ID is `<attempt>/note-<seq>`, unique across attempts.
- The path to the attempt directory is the credential: no token in env or argv (agent hosts scrub credential-looking env vars and argv shows in `ps`).

| Tool | Input | Output |
|---|---|---|
| `jackstay_context` | `{}` | `context.json` plus this attempt's own notes, written artifacts and arrived answers |
| `jackstay_artifact_read` | `{name, offset?, limit?}` | `{content, sha256, next_offset?}`: byte offsets, cut at a UTF-8 boundary; `limit` defaults to 256 KiB, at most 1 MiB; an artifact this attempt wrote (latest version) or one `context.json` lists |
| `jackstay_artifact_write` | `{name, content}` | `{sha256, bytes}`; name must be in the stage's `produces`; content UTF-8, at most 1 MiB |
| `jackstay_note` | `{text}` (at most 16 KiB) | `{id}`, `note-<seq>` |
| `jackstay_ask_human` | `{question, options?, wait_seconds?}` (question at most 4 KiB; at most 20 options of 256 bytes; wait default 60 s, at most 600) | `{status: answered\|pending, answer?, question_id}`, `q-<stage>.<visit>.a<n>-<seq>`; pending when no answer came in time or the daemon is down |
| `jackstay_complete` | `{status: done\|blocked\|failed, summary, result?}` (summary at most 4 KiB) | `{accepted}`; refused (`isError`, `{accepted:false, errors[]}` listing every problem) for a bad status, a `done` without each `result_schema` field set to one of its values, an unknown result field, or a second completion |

## I. Mailboxes (`internal/mailbox`)

Write protocol everywhere: write to `tmp/`, fsync, publish with `link()` (which fails rather than overwrites if the name exists), unlink the `tmp/` name, fsync the directory. A mailbox without a `tmp/new` split (`replies/`, an attempt's `out/` and `in/`) stages in a `.tmp/` directory inside it. Names sort in order (ULIDs, zero-padded sequence numbers).

- A reader leaves a file that still has two links (published, not yet unlinked from `tmp/`) for its next poll.
- Every minute the daemon sweeps `inbox/tmp/` and `replies/.tmp/` entries older than a minute; the supervisor sweeps each followed attempt's `out/.tmp/` the same way every 10 s. A sweep only removes staged names and links new ones, never touching a published name, so `out/` stays append-only. A staged file is created mode 0200 and becomes 0600 only once its data is fsynced: a 0600 file whose message is not yet published is linked in, completing the publish of a writer that died halfway; a 0200 file is torn, and is discarded, never completed; one whose message is already published is removed.
- An inbox file that still has two links after ten minutes is set aside as "stuck mid-publish".

**Command, CLI → daemon** — `inbox/new/cmd_<ulid>.json`
```json
{"v":1,"id":"cmd_01…","type":"gate.decide","at":"2026-12-05T14:02:11Z","not_after":"2026-12-06T14:02:11Z",
 "via":"cli","run":"run_01…","args":{"gate":"approve-spec.1","choice":"approve","seen":"9f2c…"}}
```
Reply — `replies/cmd_<ulid>.json`: `{"v":1,"id":"cmd_01…","ok":true,"result":{…}}` or `{"ok":false,"error":{"code":"…","message":"…"}}`.

- The daemon polls `inbox/new` (~250 ms). The CLI writes the command first, then makes sure a daemon is running, starting one if `daemon.lock` is free; that clears a `stopped` or `daemon.err` marker. If no daemon can start, the command stays queued and the CLI says so.
- The reply file is a hint; the journal holds each command's single outcome. The daemon deletes replies older than a day.
- `seen` is the gate's subject digest as `gate.opened` journaled it: bare lowercase hex, no `sha256:` prefix. `jackstay approve` copies it from the journal.
- **Setting aside (`inbox/bad/`).** A file the daemon cannot take as a command (a symlink or directory, oversize, bad name or JSON, unknown version or type, an ID that is not its name, an overlong `via`, stuck mid-publish, or unreadable ten times) is answered `bad_command` when its name is a command ID, and leaves `inbox/bad/<name>.reason`. A command of a type other than `run.create`, or a file that is not regular, is moved beside the reason. Any other body (a `run.create`, or one that cannot be told apart from one) may hold environment values, secrets included, so it is not kept: the reason is written and fsynced first, then the file is unlinked. Nothing deletes `inbox/bad/`; clearing it is yours. (The `mailbox` package alone never deletes a message; the deletion is the daemon's rule.)

**Tool call, agent → daemon** — `attempts/<att>/out/<seq>.json`
```json
{"v":1,"seq":7,"tool":"jackstay_artifact_write","at":"…","call_id":"toolu_…","args":{"name":"spec","content":"…"}}
```
`seq` is the file's name (`%010d.json`), the next after the highest in `out/`, taken under a flock on `<att>/out.lock`; a call waits at most 5 s for that lock and otherwise fails (`isError`), so a stuck holder never hangs the agent. `call_id` is the agent's own ID for the call when it gives one (Claude Code's `_meta["claudecode/toolUseId"]`); `deadline`, on `jackstay_ask_human` only, is when the tool server stops waiting. `args` are the checked arguments with defaults filled in. A question's reply has `result:{"answer":"…"}`.
Reply — `attempts/<att>/in/<seq>.json`: `{"v":1,"seq":7,"ok":true,"result":{"sha256":"…","bytes":2113}}`.

- The bridge validates locally against `context.json` (allowed artifact names, result schema), spools durably, and answers the call itself, so the daemon applies it whenever it is up; only `jackstay_ask_human` waits, for a while, for the reply. Reads are served from `context.json` plus the bridge's own spool.
- A forged `in/` file only misleads the agent that wrote it; the journal is the record.

## J. Workflow file (YAML in M2)

- Parsed by `internal/yamlite` into a node tree with line and column, then decoded by a strict schema layer shared with the JSON path.
- Grammar:
```
map    := (INDENT key ":" (SP value | NL (map|list)))+
list   := (INDENT "- " (value | first-entry-of-map))+
value  := scalar | "[" scalar,* "]" | "{" key: scalar,* "}" | "|" ["-"|"+"] NL literal
scalar := "double" | 'single' | plain          comment := "#" after whitespace
```
- Every scalar parses as a string; the schema layer converts (`int`, `true|false`, durations like `45m`), so `no` and `1.10` never surprise.
- Errors carry `file:line:col`: tabs, anchors, tags, multiple documents, `>` folding, nested or multi-line flow, merge keys, duplicate keys, unknown keys (with a did-you-mean).
- Validation: stage ids unique and `^[a-z][a-z0-9-]{0,31}$`; `on_fail`, `on_result` and `on_reject` targets are earlier stages; the automatic loops are capped by `max_loops` (default 3), `on_reject` is not; `needs` must be produced earlier; prompt files must exist; unrestricted access requires `allow_full_access: true`.
- Semantics: `prompt` is a path relative to `.jackstay/`, or `builtin:<name>`. `show` items resolve as `diff`, then an artifact name, then a command stage's latest result. An agent's `runner` must be installed, or else its `fallback`; the one chosen is journaled when the run is created (as built in task 5: "installed" means an executable on an absolute directory of the run's captured `PATH`, outside the data directory, journaled in `runner_paths`; appendix G). Other keys: `session: continue|fresh` (default `continue`), `network: on|off` (default off), `shell.allow` (globs, used only where the agent cannot sandbox its shell), `env.pass` and `env.secret` (variable names), `workspace.root` and `workspace.setup`.
- Check detection, used by `jackstay init` and by `jackstay run` when there is no workflow file: `go.mod` → `go build ./...`, `go test ./...`; `package.json` with a `test` script → the package manager its lockfile names; `Cargo.toml` → `cargo build`, `cargo test`; `pyproject.toml` or `pytest.ini` → `pytest`; a `Makefile` with a `test` target → `make test`. The first match wins and is pinned in the run's workflow; no match refuses the run.
- The workflow and its prompts are stored as blobs at run creation and their digests journaled; a run never changes workflow midway.
- As built (M2 task 9a): an agent may set `model` and `effort`. `model` is passed as written (Claude `--model`, Codex `-m`; appendix G): letters, digits and `. _ : / [ ] -`, not starting with `-`, at most 128 characters; an agent whose `fallback` is `claude` or `codex` may not set one, since a model name belongs to one runner. `effort` must be one the runner accepts, and the fallback too when there is one: Claude `low|medium|high|xhigh|max` (`claude --help`, 2.1.326), Codex `none|minimal|low|medium|high|xhigh` (`model_reasoning_effort`; its documentation and the names in the 0.167.0 binary). The fake runner accepts any of those and ignores both. Neither is on `defaults`: both are runner-specific, and an agent is where a runner is chosen. Both are in the workflow `run.created` stores; the engine copies them into every agent attempt's spec (`spec.model`, `spec.effort`, repeated at the top of `attempt.requested`), so a resume, a retry and a replay use the same values; the supervisor sets `Turn.Model` and `Turn.Effort` from the spec. `jackstay init` writes neither.
- As built (M2 task 6): `codex` runs when installed, by the same rule as `claude` (an executable `codex` on an absolute directory of the run's captured `PATH`, outside the data directory, journaled in `runner_paths`); a runner that is not installed is refused with `runner "codex" is not installed (no codex on the PATH jackstay run captured)` unless its fallback can run. The default workflow's reviewer (`codex`, fallback `claude`) therefore runs on Codex where it is installed and on Claude Code where it is not, and `jackstay init` says so. A `budget_usd` on a stage Codex runs is not refused: it runs unenforced, with a warning at each attempt's start (appendix F).
- As built (M2 task 5): `claude` runs when installed (above); `codex` was still refused with `runner "codex" is not supported yet` unless its fallback can run, and a refusal names why for the runner and the fallback. Before that, as built in M2 task 4a: only the `fake` runner ran; an agent whose runner is `claude` or `codex` is refused at run creation (`runner "claude" is not supported yet`) unless its `fallback` is `fake`, which is then chosen and journaled in `run.created.runners`. "Installed" is not probed yet: the choice is by support. An agent with runner or fallback `fake` needs `scripts`, a directory under `.jackstay/`; the script for an attempt is the first of `<stage>.<visit>.<n>.json`, `<stage>.<visit>.json` and `<stage>.json` there that exists, and `jackstay run` sends every `*.json` in it with the run, stored as blobs like prompt files. A gate's `show` naming an artifact puts the artifact's latest blob in the gate's manifest; `jackstay show` and the gate view print its text through the terminal sanitiser.
- Built-in prompts (embedded; `jackstay init` writes them out for editing). A fixed preamble naming the run, stage and intent, and saying "call `jackstay_context` first", is prepended and digested separately.
  - **spec:** turn the intent into a spec; change no files; write artifact `spec` (goal, non-goals, design, files, test plan, risks); ask at most one blocking question; then complete.
  - **implement:** implement `spec` with the smallest diff, including its tests; build and test; never commit or push; record deviations as notes; then complete.
  - **review:** review `base..HEAD` against `spec` as a sceptical senior engineer; change no files; write artifact `review` (blocking findings with file:line, then nits); complete with a verdict.

## K. Git rules (`internal/gitws`)

- git 2.40 or later: the first with `GIT_ATTR_SOURCE`, which gate material needs; older git ignores the variable silently, so it is refused. (`git merge-tree --write-tree` needs 2.38.) A repository whose refs are in reftable is refused: only the files backend is supported.
- `jackstay run` outside a git repository, or in one with no commits, is refused with a clear message. The run starts from `HEAD`.
- Create: `git worktree add --no-track -b jackstay/<slug>-<id4> <root>/<run> <base_sha>`; idempotent after a crash by reading the repository's worktree registrations under `<common>/worktrees` directly, without blocking and without following links (not with `git worktree list`). The git commands that read every worktree's admin dir (`worktree add`, `remove`, `prune`, `branch -D`) are not started while anything under `<common>/worktrees` is neither a regular file nor a directory (each admin dir is walked recursively without following links; the error names the file), and each runs under a 30 s timeout of its own. A registration found on the run's branch is handed out only once its admin dir has not changed for a second (bounded by the 2-minute add wait): a failed `worktree add` unlocks and then removes its admin dir and worktree, and in between its registration looks like a finished add's. M2: a dirty-checkout notice, then `workspace.setup` commands.
- Harness git runs with `GIT_TERMINAL_PROMPT=0 -c core.hooksPath=/dev/null -c commit.gpgsign=false -c gc.auto=0 -c core.fsmonitor=false`, and keeps the user's global and repository config (git-lfs and other filters still apply; see the trust model).
- **Private `GIT_DIR`.** The worktree's administrative directory (`<common>/worktrees/<id>`) is writable by the agent, so nothing read from it chooses a path. For each operation on a run's worktree the harness makes a private `GIT_DIR` under the data dir's `tmp/git/` (0700; never the OS temp directory, which agent sandboxes may write, so a process of the same uid could plant a symbolic link in it; the daemon sweeps leftovers at start, and a sweep that fails is logged while the daemon starts anyway, since a leftover directory is harmless and a failed start would write `daemon.err`) (commondir naming the repository, `HEAD` on the run branch, a private index, `core.splitIndex=false`) and sets `GIT_WORK_TREE` to the worktree path it already has. It first checks that the agent's `.git` file, the admin dir's `commondir` and its `HEAD` still point where git registered them and name the run branch; otherwise the workspace has diverged. It changes only `refs/heads/<run branch>` (by `update-ref <new> <old>`), `refs/jackstay/<run>/…` and objects, and writes back only the agent's index, by rename.
- **Precondition:** harness git on a run's worktree (commit, reset, snapshot, remove) runs only after the agent's whole process tree has exited (its `child.lock` is free). A process still running could swap a path for a symbolic link between git's check and its use.
- Stage boundary, only after the child has exited: `git add -A` into the private index; if the tree differs from the branch tip, `commit-tree` with the user as author and `jackstay` as committer, then `update-ref`; journal `{sha}`, or `{sha: <tip>, empty}` for a clean tree. The commit effect fails with `workspace_diverged`, which fails the run, unless the run branch is the agent's `HEAD` and its tip is still the stage's start (or this effect's own commit, after a crash). The harness is the only committer, so a commit anyone else made during the stage is refused rather than built on.
- Gate material: `base_sha..head_sha`, `--numstat -M`, and a patch (`--binary --full-index`), with attributes read from an empty tree (`GIT_ATTR_SOURCE`) so the run's own `.gitattributes` cannot change them, saved as a blob with its SHA-256 journaled.
- Base moved: report `rev-list --count` and a `git merge-tree --write-tree` conflict probe at the ship gate. No automatic rebase. M1 passes no base ref, so `behind` and `conflicts` are zero.
- `index.lock` held (a git child of a killed daemon finishing): retryable, at most three tries; the lock is never deleted.
- **`retry --fresh`** (as built, M2 task 8): `SnapshotFailed` commits the failed tree (`add -A` into the private index; a clean tree gives the tip) as `jackstay: snapshot of failed attempt <att>` and creates `refs/jackstay/<run>/failed/<att>` with `update-ref <new> ""` (create only: a ref already there is reconciled, never moved). `ResetHard`, through the private `GIT_DIR`, reads the tip into the private index, checks the stage start out over it (`read-tree -u --reset`), moves the run branch by `update-ref <new> <old>`, and removes untracked files (`clean --force -d`; ignored files stay). Both refuse any worktree but the run's own, and the main working tree. Both run only once `child.lock` is free (the precondition above): the daemon refuses a retry while a failed run's attempt is held.
- **`jackstay clean`** (as built, fix round 1): it first refuses a run whose journal names a branch outside `jackstay/` or a worktree other than `<home>/worktrees/<run>` (the effects layer's rule), `--force` included. The repository counts as gone only when git says it is not one or the directory does not exist; any other failure is reported. Then, under the repository's lock (`<home>/locks/repo-<hash>.lock`, an `flock` the worktree effect takes, and the daemon holds while it decides a retry), it reads the run's state again and cleans only a run that completed, was cancelled, or failed with nothing live, and in each case with no held `child.lock` (a cancel that gave up a straggler ends the run with it running). `PlanClean` reads what is left; `worktree remove --force` (after the same registration checks as every operation: a registration that no longer names the run's worktree is `ErrDiverged` and left alone; `--force` removes `<home>/worktrees/<run>` itself, without following links, and the run's admin dir (`ForgetRegistrations`): one whose `HEAD` names the run's branch and whose name is the one git gives `<home>/worktrees/<run>`, the run ID or the run ID with a number appended, since `HEAD` can be written by whoever can write an admin dir; never the directory the registration names, and never a worktree of the user's on the run's branch, which keeps the branch); a stale registration of the run (its recorded path, or `HEAD` on the run's branch with the run's admin dir name) is cleared by removing its admin dir alone, never by `git worktree prune`, which would drop the user's stale worktrees too (`EnsureWorktree` does the same); it deletes every ref under `refs/jackstay/<run>/` (`update-ref --stdin`) and the branch (`branch -D`) if `merge-base --is-ancestor` says it is merged into `HEAD`, or with `--force`.
- **Retry after clean.** The daemon, holding the same lock, refuses a retry of a failed run whose worktree effect succeeded and whose worktree directory is gone, naming clean (ruling: no `run.cleaned` record; the worktree's absence is the evidence, checked under the lock). A retry waits up to 10 s for the lock, then is tried again later.
- A repository that is gone leaves only the directory, removed with `--force`. Clean journals nothing; the order (worktree, refs, branch) lets a clean killed at any point be finished by the next. `verify` walks a run's commits only while its branch exists, and counts the branch gone only when `rev-parse --verify --quiet` exits 1; any other failure is reported.

## L. Failpoints and crash tests

`failpoint.Hit(name)`, driven by `JACKSTAY_FAILPOINT=name[@n][:kill|torn|enospc]` (a comma-separated list; `n` counts hits from 1; `kill` is the default). `JACKSTAY_FAILPOINT_LOG=<file>` logs every hit. The crash suite, `internal/crashtest`, re-execs its test binary as `jackstay daemon`, `jackstay shim`, the CLI, and (by the first argument alone, since a run's processes get the run's environment) `jackstay fake-agent` and `jackstay mcp`; it drives a run (command stage `build`, gate `approve` showing `[diff, build]`, command stage `ship`; the agent points add, after `build`, a read-only agent stage `ask` whose fake agent notes, writes an artifact, asks a question with no wait and is resumed by the answer), and checks that it converges: completed and sealed, each command run once (plus one per lost attempt where a row allows it), one harness commit per commit effect, one outcome per command, an empty inbox, and `jackstay verify` exiting 0. `TestCrash` has one subtest per registered failpoint and fails if a registered point has no subtest or was never hit. `TestSoak` kills the daemon at random moments with several runs in flight: 8 iterations in the normal suite, `JACKSTAY_SOAK=N` for more (`make soak` runs 100), `JACKSTAY_SOAK_SEED` to replay; `-short` skips the suite.

| Crash point (failpoint) | Recovery | Test |
|---|---|---|
| `journal.append.before_write` | event never existed; `Decide` re-derives it; the inbox file remains | `TestCrash/points/journal.append.before_write` |
| `journal.append.torn` | tail rule; ledger `run.repaired` | `TestCrash/points/journal.append.torn`; `internal/journal` `TestOpenDirRepairsATornRun`, `TestOpenRepairsATornTailAtEveryOffset` |
| `journal.append.before_sync`, `.after_sync` | record replays; nothing had acted on it | `TestCrash/points/journal.append.before_sync`, `…after_sync` |
| `inbox.after_append`, `inbox.after_reply` | redelivered; cause seen; reply rewritten, unlinked | `TestCrash/points/inbox.after_append`, `…inbox.after_reply`; `daemon` `TestCrashInboxRedelivery` |
| `mailbox.publish.before_link` | the daemon's reply is staged, not published; the redelivered command writes it again; the sweeper discards or completes the staged file | `TestCrash/points/mailbox.publish.before_link`; `TestCrashHalfPublishedCommand` (the CLI killed publishing a command) |
| `mailbox.publish.after_link` | the reply is linked in, its directory not fsynced; redelivered | `TestCrash/points/mailbox.publish.after_link`; `TestCrashHalfPublishedCommand` |
| `run.create.after_ledger` | genesis written from the ledger record | `TestCrash/points/run.create.after_ledger` |
| `effect.before_do` | reconcile says not done, then do | `TestCrash/points/effect.before_do`; `engine/effects` `TestEffectFailpoints` |
| `effect.after_do` | reconcile says done, `succeeded{reconciled}`, one commit | `TestCrash/points/effect.after_do`; `TestEffectFailpoints`, `TestWiringCrashAfterCommit`; `internal/gitws` `TestCommitReconcilesByTrailer` |
| `attempt.spawn.after_fork` (in the shim, after the child starts, before `child.json`) | the shim died: claim present, lock free, no `exit.json`; the daemon waits until `child.lock` is free, records `attempt.lost`, and re-runs the command after the backoff (a command stage runs twice) | `TestCrash/points/attempt.spawn.after_fork` |
| daemon killed after the shim claimed the attempt, before `attempt.started` was journaled | the claim is found with the shim alive: `attempt.started` is journaled on reattach; nothing re-runs | covered via the fail-closed exit in `TestCrashENOSPC` (hit 8 is `attempt.started`, never written); reached by a kill only at random in `TestSoak` |
| daemon killed mid-step | shim writes `exit.json`; reattach; command ran once | `daemon` `TestCrashKillDuringStep`, `TestShimRestartsKilledDaemon`; `TestSoak`; the crash demo |
| stream line or `out/<n>` read, not journaled | re-read from the journaled cursor | `TestMatrixToolCallsSpooledWhileDaemonDown`, `TestMatrixDaemonDiesAgentRuns` (kills at random moments of the read, not at a failpoint) |
| `in/<n>.json` written, the daemon killed after | `in/` is a projection of the journal: rewritten on reattach, identical | `internal/supervisor` `TestAnswerTool`; no failpoint of its own |
| `run.seal.before_ledger` | recovery seals | `TestCrash/points/run.seal.before_ledger` |
| `attempt.started.journaled` (in the engine, once the record is durable and folded; hit 2 is `ask`'s) | killed as an agent turn starts: the agent runs on, its first tool call waits in `out/`; the next daemon reattaches, journals and answers it; nothing re-runs | `TestCrash/points/attempt.started.journaled` |
| `attempt.tool_requested.journaled` | the call is journaled, its answer neither decided nor written: the next daemon decides it from the journal and writes `in/<n>.json`; each call journaled once | `TestCrash/points/attempt.tool_requested.journaled`; `cmd/jackstay` `TestMatrixToolCallsSpooledWhileDaemonDown` |
| `attempt.parked.journaled` | the attempt is parked on its question: the gate stays open, is not opened again, and the answer resumes the session once | `TestCrash/points/attempt.parked.journaled`; `TestMatrixDaemonDiesWhileParked` |
| agent or command dies | exit record, then retry or resume | `internal/supervisor` `TestNonZeroExit`, `TestSignalledChild`; `engine` `TestGoldenNonZeroExitWithoutOnFailFailsRun` |
| shim killed, or reboot | lock free, no exit: the daemon signals nothing, waits while `child.lock` is held, then `attempt.lost`; re-run, or a gate for a run-once command | `TestCrash/points/attempt.spawn.after_fork`; `internal/supervisor` `TestShimKilledReattachWaitsForChild`; `engine` `TestGoldenLostIdempotentRetriedWithBackoff`, `TestGoldenLostRunOnceOpensAmbiguityGate` |
| child exited, a straggler outside its process group holds `child.lock` | `exit.json` is read but `exited` is not reported while the lock is held; the timeout journals a cancel request that cannot stop the process, and `cancel` waits; `status`, `show` and `attach` say it waits and how to find the process; past the timeout a straggler gate opens (`recheck` or `fail`) | `internal/supervisor` `TestExitWaitsForChildLock`; `cli` `TestWaitingOnChildLockIsShown`, `TestAttachSaysWaitingOnce`, `TestNotWaitingUnlessStranded`, `TestWaitingOnARealStraggler`, `TestStragglerGate`, `TestStragglerGateFail` |
| disk full, or any journal write error (run journal, ledger, anchor, seal) | fail closed: the daemon exits 1 without `daemon.stopped`, shims continue, the command stays in the inbox | `TestCrashENOSPC`, `TestCrashLedgerWriteFailure`; `daemon` `TestJournalWriteFailureFailsClosed`; `internal/journal` `TestENOSPCFailsTheFileClosed`, `TestDirFailed`; `engine` `TestFailedAnchorOrSealPoisonsTheRun` |
| mid-file damage | run quarantined, seq named | `internal/journal` `TestOpenDirQuarantinesACorruptRun`, `TestOpenRefusesTailsThatAreNotTorn`; `daemon` `TestStartupFailureWritesDaemonErr` |
| tail cut behind an anchor | `ErrRollback` | `internal/journal` `TestRollbackDetected`, `TestRollbackOfAReplacedRecord` |
| second daemon; probe during start | `ErrLocked`; owner retries | `daemon` `TestSecondDaemonIsLocked`, `TestSubcommandAlreadyRunning`; `internal/journal` `TestSecondOpenDirIsLocked`, `TestProbeLockNeverMakesTheOwnerFail` |
| publish interrupted between link and unlink | file skipped while it has two links; the sweeper completes it; set aside after ten minutes | `internal/mailbox` `TestMailboxHalfPublished`, `TestMailboxDiedBeforeLink`, `TestMailboxFlatDiedAfterLink`; `daemon` `TestStuckTwoLinkFileQuarantined`; `TestCrashHalfPublishedCommand` |
| daemon started from a different shell | a child's environment equals the run's captured one | `daemon` `TestEnvFromRunNotDaemon` |
| usage limit reported by the agent | timer journaled; resume after it, across a daemon restart | `cmd/jackstay` `TestMatrixDaemonDiesDuringLimitWait`; `internal/supervisor` `TestAgentLimitResetReported` |
| `env.remove.after_scrub` (in the daemon or `jackstay clean`, after a run's attempt files are rewritten scrubbed, before `env.json` is removed) | `env.json` is left; the next daemon scrubs again and removes it; no file under the data directory holds the value; `verify` exits 0 | `TestCrash/points/env.remove.after_scrub` (a `custom` crash point with a workflow that prints its secret) |
| `clean.before_branch_delete` (in `jackstay clean`, after the worktree and refs are removed) | clean records nothing: the next `clean --force` deletes the branch alone; `verify` exits 0 | `TestCrash/points/clean.before_branch_delete` (a `custom` crash point: it runs `clean` itself rather than the daemon) |
| daemon killed after `retry --fresh`'s snapshot (`effect.after_do@1`) or before its reset (`effect.before_do@2`) | the snapshot is reconciled by its ref, not taken twice; the reset is done once; the run completes from the reset tree | `TestCrashRetryFresh` |

Tests named without a package are in `internal/crashtest`.
