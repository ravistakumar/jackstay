# jackstay journal format, version 1

This document specifies the files jackstay writes as its record of what
happened: the ledger, the run journals, the blobs they cite, and the git
commits they bind to. It is written for anyone who wants to check those
files without jackstay's code. It describes what jackstay writes, as of
v0.1.0, and what `jackstay verify` checks.

The key words MUST, MUST NOT, SHOULD and MAY are used as in RFC 2119. A
*writer* is the jackstay daemon, the only process that appends to a
journal. A *verifier* is any program that checks the files, such as
`jackstay verify`.

How jackstay works is described in [design.md](design.md). Where this
document and the code disagree, the code is the format; report the
difference as a bug.

## 1. Files

All paths are relative to the data directory (`JACKSTAY_HOME`, by default
`~/.jackstay`).

| Path | What it is |
|---|---|
| `ledger.log` | The global journal: daemon epochs, and the creation, anchors, repairs and seal of every run. |
| `runs/<run>/events.log` | One run's journal. |
| `runs/<run>/events.log.torn-<ns>`, `ledger.log.torn-<ns>` | Bytes a writer cut off a torn tail (section 4), kept. `<ns>` is Unix time in nanoseconds. |
| `blobs/sha256/<hh>/<hex>` | Content-addressed blobs (section 7). `<hh>` is the first two characters of `<hex>`. |

A run ID is `run_` followed by a 26-character ULID in lowercase Crockford
base32. A record ID is `evt_` followed by a ULID.

## 2. Frames

A journal is a sequence of frames, one per line:

```
<hash> SP <json> LF
```

- `<hash>` MUST be exactly 64 lowercase hexadecimal digits: the SHA-256 of
  the `<json>` bytes exactly as stored.
- SP is one space (0x20). LF is one line feed (0x0A).
- `<json>` MUST be one JSON object (section 3) and MUST NOT contain a line
  feed. It MUST NOT be longer than 1,048,576 bytes (1 MiB), so a frame is
  at most 1,048,642 bytes.
- The file MUST contain nothing but frames, apart from a torn tail
  (section 4).

The hash covers the stored bytes. A verifier MUST hash the bytes between
the space and the line feed as they are, and MUST NOT parse and re-encode
the JSON before hashing: re-encoding can change key order, spacing,
escaping and number forms, and so the hash. A writer produces the bytes
once and never re-encodes them.

## 3. Records

Each `<json>` is a record. Its members, in the order jackstay writes them:

| Member | Type | Rule |
|---|---|---|
| `v` | integer | Format version. MUST be 1 in this version. A reader MUST reject a record whose `v` is missing, below 1 or above the version it reads. |
| `run` | string | The run ID in a run journal. Absent in the ledger. Every record of a journal MUST have the same `run` as its first record. |
| `seq` | integer | 1 for the first record of a journal, then exactly one more than the record before. No gaps. |
| `prev` | string | The `<hash>` of the record before. For seq 1, the journal's root (section 5). |
| `id` | string | `evt_<ulid>`. Unique; not otherwise checked. |
| `ts` | string | RFC 3339 time in UTC with a `Z` suffix and at most 6 fractional digits (trailing zeros are dropped, as Go formats time). MUST NOT be earlier than the `ts` of the record before. |
| `epoch` | integer | The daemon epoch that wrote the record (the fencing token). MUST NOT be lower than the `epoch` of the record before. |
| `type` | string | The record type (section 6). |
| `actor` | object | Who caused it: `kind` (`human`, `agent` or `system`), and optionally `principal`, `auth` and `via`. Records the daemon makes itself have `{"kind":"system","principal":"jackstay"}`. A person's command has `principal` `uid:<n>` (the owner of the command file), `auth` `file-owner`, and `via` as the command claimed it (`cli`). |
| `cause` | string | Optional. The input behind the record: `cmd:<command id>` for a person's command. A cause appears at most once in a run journal. |
| `stage`, `visit`, `attempt`, `effect` | string, integer, integer, string | Optional. Where in the run the record belongs. Omitted when empty or zero. |
| `data` | object | The type's payload (section 6). Always an object; `{}` when there is nothing to say. |

A reader SHOULD accept members it does not know, so that a newer writer
of the same version can add one. A writer MUST emit each member once, in
the exact case shown, as valid UTF-8. A verifier SHOULD treat a record with
a duplicate or case-variant envelope member as corrupt; jackstay v0.1.0 does
not yet (it decodes with Go's `encoding/json`, which matches member names
case-insensitively and lets the last duplicate win), which matters only
for crafted records, since the hash still covers every byte. Of the members above, `run`, `cause`,
`stage`, `visit`, `attempt`, `effect` and the actor's `principal`, `auth`
and `via` are omitted when empty or zero; the others are always present.

## 4. Reading a journal: the chain, torn tails and damage

A verifier reads a journal from the first byte and checks each frame in
turn. A frame is good when:

1. the hash is 64 lowercase hex digits followed by one space;
2. the SHA-256 of the JSON equals the hash;
3. the JSON is a record with a version the reader supports;
4. it follows the frame before: `seq` is one more (1 for the first),
   `prev` is the previous frame's hash (the root for the first), `epoch`
   and `ts` do not decrease, and `run` equals the first record's.

The *head* of a journal is the hash and seq of its last good record.

**Torn tail.** A final chunk of bytes with no line feed after it,
shorter than a maximal frame (at most 1,048,641 bytes), is what a write interrupted by a crash leaves. It
is not damage:

- A reader that is not the writer MUST treat it as a write in progress
  (pending) and ignore it.
- The writer, when it opens the journal, MUST copy those bytes to
  `<journal>.torn-<ns>`, make the copy durable, then truncate the journal
  to its good prefix, and record the repair in the ledger: `run.repaired`
  for a run journal, `daemon.started.repaired` for the ledger itself.
- A sealed journal (section 8) is complete, so a torn tail in it is
  damage.

**Damage.** Anything else is damage: a line that ends in a line feed but
is not a good frame (whatever follows it), or an unterminated tail of
1,048,642 bytes or more. A verifier MUST report the journal as corrupt,
naming the seq the bad frame should have had, and SHOULD give its byte
offset (jackstay v0.1.0's `verify` names the seq only). The writer MUST NOT modify a damaged journal: a damaged run
journal is quarantined (left as it is and not opened), and a damaged
ledger stops the daemon from starting.

## 5. The ledger and run journals

- The ledger's root is 64 zeros: its seq 1 has `prev`
  `0000000000000000000000000000000000000000000000000000000000000000`.
- A run journal's root is the hash of the ledger's `run.created` record
  for that run. The run's seq 1 MUST be a record of type `run.created`
  whose `prev` is that hash.
- Creation is ledger-first: the ledger's `run.created` is written, then
  the run's genesis. If a crash comes in between, the next daemon writes
  the genesis from the ledger record, which carries the genesis data.
- A daemon start appends `daemon.started` with an epoch one higher than
  any the ledger holds, and stamps that epoch on every record it writes in
  any journal.

**Ledger rules.** Besides the chain (section 4), a ledger MUST keep these
rules. jackstay checks the first four when a daemon opens the data
directory and when `verify` runs (check 1); a ledger that breaks one is
corrupt, and the error names the record's seq. (`status` and the other
readers take the ledger as it comes and ignore a record they cannot use.)

1. The data of the four types below decodes into exactly these JSON types,
   member by member (`internal/journal/dir.go`, `startedData`,
   `createdData`, `anchorData`, `sealData`, `repairData`). "Unsigned" is
   an integer from 0 to 2^64-1, "integer" one from -2^63 to 2^63-1.
   - `daemon.started`: `epoch` unsigned; `version` string; `prev_clean`
     boolean; `repaired` null or an object with `run` string, `bytes`
     integer, `sha256` string and `saved_as` string.
   - `run.created`: `run` string; `genesis` any JSON value.
   - `run.anchored`: `run` string; `seq` unsigned; `hash` string.
   - `run.sealed`: `run` string; `last_seq` unsigned; `head` string;
     `file_sha256` string; `size` integer.

   A member present with another JSON type (a string for a number, a
   number for a string, a fraction or a negative number for an unsigned)
   makes the ledger corrupt. As Go's `encoding/json` decodes, a member
   that is absent or `null` reads as empty, zero or false and is not an
   error here (rule 2 still applies), and members not listed are ignored.
   The data of `daemon.stopping`, `daemon.stopped`, `run.repaired` and
   `command.rejected` is not decoded when the ledger is read.
2. A `run.created` has a non-empty `run`, and has a `genesis` member.
   Any JSON value counts as present, `null` included; only an absent
   `genesis` breaks this rule.
3. No two `run.created` records name the same run.
4. A `run.anchored` or `run.sealed` names a run that an earlier
   `run.created` created. If a run has more than one `run.sealed`, the
   last one counts.
5. The data of the run's genesis record (its seq 1) is byte-identical to
   the ledger `run.created`'s `genesis`. The writer guarantees this by
   writing the one from the other; jackstay v0.1.0's verify does not check
   it.

## 6. Record types

`data` members are listed as `{name, ...}`. Blob references
(section 7) are marked *ref*.

### Ledger

| Type | Data | Written |
|---|---|---|
| `daemon.started` | `{epoch, version, prev_clean, repaired}`; `prev_clean` is true when the ledger's last record was `daemon.stopped`; `repaired` is null or `{bytes, sha256, saved_as}` for a torn tail cut off the ledger | at every daemon start |
| `daemon.stopping` | `{}`, with the command's cause and actor | when a `daemon.stop` command is accepted |
| `daemon.stopped` | `{epoch}` | at a clean stop only |
| `run.created` | `{run, genesis, genesis_actor, workflow_digest, repo, base, created_by}`; `genesis` is the data of the run's genesis record and `genesis_actor` its actor, so a genesis written by recovery has the same actor; `created_by` is the command's actor | when a run is created |
| `run.anchored` | `{run, seq, hash}`: the run journal's head at that moment | after every `gate.decided`, and for every open run at daemon start |
| `run.repaired` | `{run, bytes, sha256, saved_as}`: the torn tail cut off the run's journal, its SHA-256 and where it was kept | when a daemon opens a run with a torn tail |
| `run.sealed` | `{run, last_seq, head, file_sha256, size}` | when a run is over (section 8) |
| `command.rejected` | `{command, reason, code, run}`, with the command's cause and actor | a command refused outside a run: one naming an unknown or sealed run, a `run.create` that cannot be made, a refused `daemon.stop` |

### Run journal

These are the payloads of `engine/event.go`. Stage, visit, attempt and
effect IDs are in the envelope. IDs are structural: the visit `verify.2`,
the attempt `verify.2.a1`, the commit effect `verify.2.commit`, the gate
material effect `approve.1.material`, the check that follows an approval
`approve.1.check`, the worktree effect `run.worktree`,
and a gate stage's gate `approve.1`.

| Type | Data |
|---|---|
| `run.created` | `{workflow, workflow_digest, workflow_blob`*ref*`, repo, base_commit, branch, worktree, intent, env_digest, files, runners, runner_paths}`. `workflow_digest` and `env_digest` are bare lowercase hex SHA-256 strings; `workflow_digest` is the digest of the workflow file's bytes (so it equals `workflow_blob.sha256`), and `env_digest` names a blob. `files` maps each prompt file and fake-agent script the run uses (by its path under `.jackstay/`, or `builtin:<name>` for a built-in prompt) to the digest of its blob; `runners` maps each agent its stages use to the runner chosen for it; `runner_paths` maps each chosen runner whose agent is a program of the user's (`claude`) to the absolute path of the executable found for it on the run's `PATH`, which every attempt of that runner launches. Each is omitted when empty. |
| `run.recovered` | `{epoch, ledger_seq, ledger_hash}`: the run's first record in a new epoch, citing the ledger head |
| `run.failed` | `{reason}` |
| `run.retried` | `{stage, fresh}`; `fresh` (`jackstay retry --fresh`) asks for the failed tree to be kept as a snapshot and the worktree reset before the stage is entered again: two run-level effects follow, `retry.<seq>.snapshot` then `retry.<seq>.reset` (`<seq>` is this record's), and only then `stage.entered` with `from.fresh`. Refused before any stage was entered |
| `run.cancel_requested` | `{reason}` |
| `run.cancelled` | `{}` |
| `run.completed` | `{head}` |
| `command.rejected` | `{command, reason, code}` |
| `stage.entered` | `{kind, from{stage, visit, reason, class}, input_commit}`; `from` names the stage visit a loop or retry came from: `reason` is the failure's reason (with `class`) for an `on_fail` or `on_reject` loop, `result` for an `on_result` loop, `retried` for `jackstay retry`; after a fresh retry `from` also has `fresh` true, `failure` (the run's failure reason) and `snapshot` (the ref the failed tree was kept under). A fresh entry is legal only once its retry's reset succeeded, and a plain one is not while a fresh retry is pending |
| `stage.succeeded` | `{output_commit}` |
| `stage.failed` | `{class, reason}`; class is `exit`, `timeout` or `rejected`, or for an agent stage `agent_failed`, `lost` (an accepted completion, then lost) or `budget` (its turn ended on its budget and a person chose `stop`), or for any stage `straggler` (a person chose `fail` at its straggler gate; the run fails, whatever the stage's `on_fail`, after an `attempt.lost` for the held attempt) |
| `attempt.requested` | `{spec{kind, commands, workdir, timeout, idempotent, agent, runner, model, effort, session, resume, resume_prompt, policy{access, network, shell, budget_usd, spent_usd}, prompt, preamble, script, produces, artifacts, result, feedback}, runner, model, effort, harness, prompt, preamble, resume_prompt, feedback, policy, resume_of, idempotent}`. `spec.kind` is `command` or `agent`; a command spec has `commands`, an agent spec the rest. `spec.prompt`, `spec.preamble` and `spec.script` (the fake agent's script) are digests of blobs, as are the top-level `prompt` and `preamble`; the preamble is the text jackstay puts before the stage's prompt. `spec.session` is the session ID jackstay chose for a runner that takes one. `spec.artifacts` maps the artifacts the agent may read to their blobs. A resumed agent attempt has `spec.resume` true, `spec.session` the session it continues, and `spec.resume_prompt` (and the top-level `resume_prompt`), the digest of the blob that is its whole prompt; `spec.prompt` stays the stage's prompt. `resume_of` names the attempt it follows (a resume, a nudge or a fresh start), or, for the first attempt of a visit that continues the stage's session, the latest attempt of the previous visit. `spec.feedback` (and the top-level `feedback`) is the digest of the visit's feedback text, for a visit after the first. `spec.secret`, omitted when empty, lists the workflow's `env.secret` names, whose values are replaced in everything recorded from the attempt. `spec.model` and `spec.effort` (and the top-level `model` and `effort`), each omitted when empty, are the agent's `model` and `effort` from the workflow, which the runner is given; empty means the runner's own default. `policy.spent_usd`, omitted when zero, is what the visit's earlier attempts reported spending (the sum of their `usage.cost_usd`), so a runner that caps itself is given `budget_usd` less it. |
| `attempt.started` | `{shim_pid, warnings}`. `warnings`, omitted when empty, is an array of strings: what jackstay warned of when it launched the attempt and that did not stop it (a home secret directory too big to search whole for links; a stage budget the runner cannot enforce, as for Codex). |
| `attempt.session_bound` | `{native_session, model, version, warning}`: the agent's session, once per attempt. `warning` says when it is not the session the attempt asked for. |
| `attempt.progress` | `{offset, usage{input_tokens, output_tokens, cost_usd}}` |
| `attempt.tool_requested` | `{out_seq, tool, args, args_blob`*ref*`, call_id, error}`, with cause `out:<attempt>/<out_seq>`: the agent's tool call spooled as `out/<out_seq>` in the attempt directory. `out_seq` counts from 1 per attempt with no gaps. `args` is the call's arguments, a JSON object; arguments over 262,144 bytes are stored as a blob named by `args_blob` instead. A spool file that is not a valid request is recorded with `tool` `""` and the reason in `error`. For `jackstay_artifact_write` the content is stored as a blob named by `content_blob`, and `args` keeps only `{name}`. |
| `attempt.tool_answered` | `{out_seq, answer}`: `answer` is the reply written to `in/<out_seq>`, without its `v` and `seq`: `{ok, result}` or `{ok: false, error{code, message}}` |
| `attempt.parked` | `{gate}`: an agent attempt ended with a question gate of its visit open (or its completion `blocked`), or on its budget with a budget gate open; the visit waits on the gate |
| `attempt.held` | `{code, signal, child_lock}`: the attempt's child exited (`code` and `signal` are what `exit.json` says) and the shim let go of `shim.lock`, but a process the child started still holds `child_lock` (the path of its `child.lock`), so the end is not recorded yet; or, with `shim_died` true, the shim died without writing `exit.json` (so `code` is 0 and means nothing) while the lock is held. At most once per attempt, on a started attempt that is live and has not ended; past the stage's timeout, or at once while the run is cancelling, it opens a straggler gate |
| `attempt.completed` | `{out_seq, status, summary, result}`: the agent's accepted `jackstay_complete` call `out_seq`; `status` is `done`, `blocked` or `failed`, `result` the stage's result fields |
| `attempt.cancel_requested` | `{reason}` |
| `attempt.exited` | `{code, signal, offset, stdout`*ref*`, stderr`*ref*`, scrubbed, turn_ended, usage, reset_at}`. `stdout` and `stderr` are the attempt's output and error streams, stored with every `env.secret` value replaced by `[env.secret NAME]`; `offset` is how many bytes of the output were read as written, so it differs from `stdout.size` when a value was replaced. `scrubbed`, omitted when empty, maps each `env.secret` name to how many of its values were replaced in what was recorded from the attempt (output, stderr and, for an agent, its tool calls); it never holds a value. For an agent, `turn_ended` is why its turn ended, as its stream said, `usage` what it used in all, and `reset_at` (RFC 3339) when a usage limit resets, if the agent said |
| `attempt.lost` | `{reason, cannot_start}`; `cannot_start` is true when the attempt can never start (a blob missing, an unknown runner), so it is not retried |
| `attempt.retry_scheduled` | `{mode, at, count, class, reason, gate, fresh}`, on an agent attempt that ended without done, before the next attempt of its visit: `mode` is `resume` (counted, `count` from 1 to 3 in the visit), `nudge` (`count` 1), `limit` (`count` is the number of usage limits in a row), `answer` (a question gate's answer resumes the session; not counted) or `budget` (a budget gate's `extend`; not counted); `gate` names the gate for `answer` and `budget`; `at` (RFC 3339) is when the next attempt is due; `class` and `reason` say why; `fresh` that the next attempt starts a new session. At most one per attempt, on the visit's latest attempt. |
| `gate.opened` | `{gate, kind, subject{kind, digest, manifest`*ref*`}, options, prompt, out_seq, expires}`; `kind` is `approval`, `ambiguous`, `question`, `budget` or `straggler`. A question gate's `prompt` is the question (`blocked: <summary>` for a blocked completion), `options` its options (`null` when the answer is free text) and `out_seq` the tool call that asked it; a budget gate's options are `extend` and `stop`, and its `prompt` names the budget and what `extend` gives; a straggler gate (`<attempt>.straggler`, then `<attempt>.straggler.<k>` for the k-th) is on a held attempt past its stage's timeout, or while the run is cancelling (`fail` then journals `attempt.lost` and the cancel completes), with options `recheck` and `fail` and a subject of kind `straggler` whose digest is the SHA-256 of `straggler`, the run, the gate's ID and the held lock's path, joined by NUL bytes |
| `gate.decided` | `{gate, choice, seen, comment}`; for a question gate `choice` is the answer: an option, or free text of at most 16 KiB |
| `gate.expired` | `{gate}` |
| `gate.superseded` | `{gate}` |
| `effect.requested` | `{kind, params{path, branch, base, message, input_commit, show, head, attempt, results{<stage>: {attempt, code, stdout`*ref*`}}, artifacts, missing, feedback}, try}`; kinds `snapshot` and `reset` are run-level (no `stage` on the record) and come only after a fresh `run.retried`: `snapshot` has `path`, `branch` and `attempt` (the failed attempt, or visit, whose tree is kept, under `refs/jackstay/<run>/failed/<attempt>`), `reset` has `path`, `branch` and `head` (the commit the worktree and branch go back to) and may be requested only once the snapshot succeeded; `artifacts` (artifact name → *ref*) is what a gate material effect shows, `missing` the artifacts it names that no stage wrote. Kind `feedback` (effect `<stage>.<visit>.feedback`, before the first attempt of an agent stage visit after the first) has `params.feedback{stage, visit, origin, from, class, reason, commands, attempt, code, signal, output`*ref*`, result, summary, artifacts, head}` (`head`, after a fresh retry, the commit the worktree was reset to): `origin` is `on_fail`, `on_result`, `on_reject`, `retry` or `return` |
| `effect.succeeded` | `{result{path, sha, empty, digest, manifest`*ref*`, prompt, ref}, reconciled}`; a `snapshot` effect's `sha` is the snapshot commit and `ref` the ref made for it, a `reset` effect's `sha` the commit reset to; for a feedback effect `digest` is the feedback text's blob and `prompt` the blob of the prompt that continues the stage's session |
| `effect.failed` | `{error, retryable}` |
| `effect.ambiguous` | `{evidence}` |
| `effect.resolved` | `{as, gate}` |
| `artifact.recorded` | `{name, blob`*ref*`, out_seq}`; `out_seq` is the agent's tool call that wrote it |
| `note.added` | `{text, out_seq}`; `out_seq` as for `artifact.recorded` |
| `budget.exceeded` | `{scope, dim, limit, used}` |
| `budget.extended` | `{limit, gate}`: a person chose `extend` at budget gate `gate`; `limit` (USD) is the visit's new budget |

Members marked `omitempty` in `engine/event.go` are omitted when empty
or zero; the others are always present, even when empty. The run
journal's terminal records are
`run.completed` and `run.cancelled`; a run rests after `run.failed`
without being sealed, and `run.retried` resumes it.

A reader MUST NOT fail on a record of a type it does not know, as long as
the record is well framed and follows the chain: a later version may add
types. jackstay's readers (`status`, `show`, `attach` and `verify`) skip
such a run record and fold on after it; it must still follow the chain,
come after `run.created`, come before `run.completed` or `run.cancelled`,
and carry no cause seen before (its own cause then counts as seen). Each
reader gives a note for it, `unknown type <t> at seq N, skipped`: `verify`
as a `<run> note` line, still exiting 0; `status` and `show` as a `note`
line and, with `--json`, as a `skipped` array of `{seq, type}`; `attach`
as a `note` line in its place among the transitions. `log` prints it like
any other record. The ledger's unknown types are skipped too. The jackstay
daemon is stricter: it folds a run with the state machine alone, so a run
journal with a type it does not know fails that run closed.

## 7. Blobs

A blob is a file whose name is the lowercase hex SHA-256 of its bytes,
stored at `blobs/sha256/<first two hex digits>/<hex>`, mode 0444. A record
cites a blob with a reference object:

```json
{"sha256":"<64 lowercase hex>","size":<bytes>,"type":"<media type>"}
```

`sha256` is bare hex, with no `sha256:` prefix. `type` is optional and is
not part of the blob's identity. Two `run.created` members,
`workflow_digest` and `env_digest`, are digests written as a bare hex
string with no size; verify checks `env_digest` as a blob reference
(check 4). Every digest in a record is bare lowercase hex: no member
carries a `sha256:` prefix.

A blob is written before any record that cites it. A blob MAY be deleted
later, for example because it leaked a secret: the chain does not include
blob bytes, so deleting one leaves every journal intact. A verifier MUST
report a missing blob as missing, not as tampering. A blob that is present
and whose bytes do not hash to its name, or whose size differs from the
reference, is tampering.

## 8. Anchors and seals

- **Anchor.** Ledger `run.anchored{run, seq, hash}` states that the run's
  journal had the record `seq` with that hash. A run journal that lacks it,
  or has another hash at that seq, has been rolled back or replaced.
- **Seal.** When a run ends, its terminal record is written, then the run
  journal is fsynced and its mode set to 0444, then the ledger gets
  `run.sealed{run, last_seq, head, file_sha256, size}`: the seq and hash of
  the journal's last record, and the SHA-256 and byte length of the whole
  file. If a crash comes between the chmod and the ledger record, the next
  daemon appends `run.sealed`. A journal whose mode has no write bit is
  sealed and is never written or repaired again. The ledger, not the file
  mode, is what finally says a run is over.

## 9. Gate subjects and commits

**Gate subject.** An approval gate's `subject` is
`{kind: "manifest", digest, manifest}`. The manifest is a blob (media type
`application/json`) and `digest` is its SHA-256, so `digest` equals
`manifest.sha256`. Manifest format version 1:

- UTF-8 JSON, no insignificant whitespace, object keys sorted at every
  level, no HTML escaping, exactly one trailing LF;
- members: `artifacts` (name → blob reference: the artifacts the gate
  shows, at their latest version; empty when it shows none), `missing`
  (the artifacts it names that are not written, sorted; omitted when none), `base` and
  `head` (full commit SHAs), `diff` (present when the gate shows `diff`:
  `{behind, conflicts, numstat: [{added, binary, deleted, old_path, path}],
  patch}`, where `patch` is a blob reference of type `text/x-diff`),
  `results` (stage → `{attempt, code, stdout}`, `stdout` a blob reference
  when stored), `v` (1).

For example, shown wrapped:

```
{"artifacts":{},"base":"<sha>","diff":{"behind":0,"conflicts":false,
 "numstat":[{"added":1,"binary":false,"deleted":0,"path":"build.txt"}],
 "patch":{"sha256":"<hex>","size":123,"type":"text/x-diff"}},
 "head":"<sha>","results":{"build":{"attempt":"build.1.a1","code":0,
 "stdout":{"sha256":"<hex>","size":53}}},"v":1}
```

An ambiguity gate (a lost run-once attempt) has
`{kind: "attempt", digest}`, where `digest` is the SHA-256 of
`attempt` NUL `<run>` NUL `<attempt id>` NUL `lost`, and no manifest.
A question gate has `{kind: "question", digest}` and a budget gate
`{kind: "budget", digest}`. A question gate's digest is the SHA-256 of `question` NUL `<run>` NUL
`<gate>` NUL `<question>` NUL and each option followed by NUL; a budget
gate's is the SHA-256 of `budget` NUL `<run>` NUL `<gate>` NUL `<limit in
cents>` NUL. Neither has a manifest.

A decision, `gate.decided.seen`, MUST equal the gate's `subject.digest`:
bare lowercase hex, with no `sha256:` prefix.

**Commits.** A harness commit is made in the run's repository with the
user as author and `jackstay` as committer name. Its message is
`jackstay: <stage> (visit <n>)`, a blank line, and four trailers in this
order:

```
Jackstay-Run: <run>
Jackstay-Stage: <stage>
Jackstay-Effect: <effect id>
Jackstay-Journal: <hash>
```

`Jackstay-Journal` is the hash of an `effect.requested` record of that
effect in the run's journal: the latest one when the commit was made. A
commit made under an earlier request of the same effect, and found after a
crash, is accepted under the later one. `effect.succeeded.result.sha`
records the commit; `empty: true` means the tree was clean and no commit
was made, and `sha` is then the run branch's tip.

## 10. What `jackstay verify` checks

`jackstay verify [--repo DIR] [--ref REF] [run]` checks one run, or every
run the ledger created. It
reads and never writes, and needs no daemon. It prints:

- `ledger.log ok  <n> records`, or `ledger.log FAIL <error>` if the ledger
  cannot be read as a good chain;
- for each run, any number of `<run> note <text>` lines, then either
  `<run> ok  <n> records, <n> anchors, sealed|open, <n> blobs, <n> commits`
  (or `commits not checked`), or `<run> FAIL <problem>`, where the problem
  names the file and the record's seq.

It exits 1 if any line says FAIL, or if the named run is not in the
ledger (an error on stderr, with no FAIL line); 2 for a usage error; and
0 otherwise.
Notes do not change the exit status. For each run it stops at the first
failure. The checks, in order:

1. **Frames and chain.** The ledger and the run journal are read as in
   section 4. Damage anywhere is a FAIL naming the seq. The ledger must
   keep the ledger rules 1 to 4 of section 5. An unterminated tail of the
   run journal is a
   note (a write in progress).
2. **Ledger agreement.** The run's genesis `prev` is the hash of the
   ledger's `run.created` (checked through the root). Every ledger
   `run.anchored` for the run names a seq the journal has, with that hash.
   If the ledger sealed the run, the journal's last seq and head hash, its
   byte size and its file SHA-256 equal those in `run.sealed`. A journal
   that is missing while the ledger anchored or sealed it is a FAIL; one
   that is missing otherwise is a note (not written yet).
3. **Replay.** Every record is folded through jackstay's state machine
   (`engine.Evolve`; the transitions are those of design.md appendix B):
   it must follow the chain, have data that decodes, be a legal
   transition for the run, stage, attempt, gate and effect it touches,
   and have a cause not seen before. Seq 1 MUST be `run.created`, and no
   record may follow `run.completed` or `run.cancelled`. A record of an
   unknown type is skipped with a note, not a FAIL, if it follows the
   chain within those bounds (section 6).
4. **Blobs.** Exactly these fields are read as blob references:
   `run.created` `workflow_blob`, `env_digest` and `files.*`;
   `attempt.requested` `spec.artifacts.*`, `spec.prompt`,
   `spec.preamble`, `spec.script`, `spec.resume_prompt`,
   `spec.feedback`, `prompt`, `preamble`, `resume_prompt` and `feedback`;
   `attempt.exited` `stdout` and `stderr`; `attempt.tool_requested` `args_blob` and
   `content_blob`; `gate.opened` `subject.manifest`; `effect.requested`
   `params.results.*.stdout`, `params.artifacts.*` and
   `params.feedback.output`; `effect.succeeded` `result.manifest`,
   `result.digest` (a feedback effect's text, or a gate material
   effect's manifest, the same blob as `result.manifest`) and
   `result.prompt`; `artifact.recorded` `blob`; and inside each intact manifest (up to
   1 MiB), `artifacts.*`, `diff.patch` and `results.*.stdout`. Anything
   else in a record, even if it looks like a reference, is not checked. A
   listed field that is absent or JSON `null` is skipped; one that holds
   anything else that is not a reference is a FAIL. A missing blob is a
   note and the run still verifies; a blob whose bytes do not match is a
   FAIL, and so is a manifest blob that is present and intact but is not
   JSON.
5. **Gate subjects.** For each `gate.opened` with a manifest, `digest`
   equals `manifest.sha256` (and check 4 has checked the manifest's
   bytes). For each `gate.decided`, `seen` equals that gate's
   `subject.digest`.
6. **Commits.** In the repository `--repo` names, or else the `repo`
   named in `run.created` if that is a git repository on this machine:
   first, for each commit effect that succeeded with a commit
   (not `empty`): the commit exists (`git cat-file -t` says `commit`), its
   committer name is `jackstay`, and its trailers have `Jackstay-Run`
   equal to the run, `Jackstay-Stage` equal to the effect's stage,
   `Jackstay-Effect` equal to the effect ID, and `Jackstay-Journal` equal
   to the hash of one of that effect's `effect.requested` records: the
   same tests the commit reconcile applies. The commit's tree is not
   checked. Second, every commit in `base..refs/heads/<branch>` (the
   run's branch, if it still exists) and in `base..<REF>` (with `--ref`)
   whose `Jackstay-Run` trailer names the run must have a
   `Jackstay-Journal` trailer equal to the hash of an `effect.requested`
   record of the run, and a `Jackstay-Effect` trailer naming that
   record's effect; otherwise the journal and the branch disagree, which
   is a failure. A recorded commit no longer on the branch is not an
   error (the branch may have been rebased). If the
   repository is not at hand, this is a note (`commits not checked`), not
   a failure; `--repo` that is not a repository, or `--ref` that names no
   commit, is a failure. git is run read-only, with `--no-replace-objects`, hooks and
   fsmonitor off, and the `GIT_DIR`-style variables removed from its
   environment.

The chain detects edits. It does not by itself detect a wholesale rewrite
of both a run journal and the ledger by someone who can write the data
directory; an anchor that has left the machine (a pushed commit's
`Jackstay-Journal` trailer) does, when verify is given it: run
`jackstay verify --ref <remote>/<branch>` in a clone that has the pushed
branch.

## 11. Worked example

Three records, hashes computed by jackstay's own code. The ledger starts
with `daemon.started` and `run.created`; the run journal's genesis follows
the ledger's `run.created`. The data is cut down for the example: a real
ledger `run.created` also carries `workflow_digest`, `repo`, `base` and
`created_by`, and a real genesis carries every `run.created` field of
section 6.

`ledger.log`:

```
a60d6aa51e9e8011fe7a6e143787250d3fcf545e008bc6c5c6e9e09492f5e890 {"v":1,"seq":1,"prev":"0000000000000000000000000000000000000000000000000000000000000000","id":"evt_01kf3x0000000000000000000a","ts":"2026-12-05T14:02:11.123456Z","epoch":1,"type":"daemon.started","actor":{"kind":"system","principal":"jackstay"},"data":{"epoch":1,"version":"dev","prev_clean":false,"repaired":null}}
b7bb322b7cea5f2cdd3838f86b51ef3cc39561d7874e6359ee96ee8d7a0891b9 {"v":1,"seq":2,"prev":"a60d6aa51e9e8011fe7a6e143787250d3fcf545e008bc6c5c6e9e09492f5e890","id":"evt_01kf3x0000000000000000000b","ts":"2026-12-05T14:02:12.123456Z","epoch":1,"type":"run.created","actor":{"kind":"system","principal":"jackstay"},"cause":"cmd:cmd_01kf3x00000000000000000001","data":{"genesis":{"intent":"crash demo"},"run":"run_01kf3x00000000000000000001"}}
```

`runs/run_01kf3x00000000000000000001/events.log`:

```
3e8fb9011ab0c1b7ac385253173d1e2565f0f35de5d33ac42196c91a477d696b {"v":1,"run":"run_01kf3x00000000000000000001","seq":1,"prev":"b7bb322b7cea5f2cdd3838f86b51ef3cc39561d7874e6359ee96ee8d7a0891b9","id":"evt_01kf3x0000000000000000000c","ts":"2026-12-05T14:02:12.123456Z","epoch":1,"type":"run.created","actor":{"kind":"human","principal":"uid:501","auth":"file-owner","via":"cli"},"cause":"cmd:cmd_01kf3x00000000000000000001","data":{"intent":"crash demo"}}
```

What a verifier checks here:

- Each hash is the SHA-256 of the JSON after the space. For instance,
  `printf '%s' '<json of ledger seq 1>' | shasum -a 256` prints
  `a60d6aa5…f5e890`.
- Ledger seq 1 has the zero root as `prev`; seq 2's `prev` is seq 1's hash.
- The run's seq 1 is `run.created`, and its `prev` is the hash of the
  ledger's `run.created` for that run, `b7bb322b…0891b9`.
- `epoch` and `ts` never decrease along either chain.

Changing any byte of a JSON (say `"crash demo"` to `"crash demO"`) changes
its SHA-256, so the frame's hash no longer matches and a verifier reports
that record's seq. Recomputing the hash to match moves the problem to the
next record's `prev`, and so on to the end of the journal and to the
ledger's anchors and seal.

## Versions

- **1** (jackstay v0.1.0): this document. Version 1 was first written by
  the pre-release builds of the durable core, which had no agent stages.
  Before v0.1.0 it gained, additively, the agent payloads above:
  `run.created` `files`, `runners` and `runner_paths`, and the agents'
  `model` and `effort` in its workflow; the agent attempt spec, with the
  policy's `spent_usd`, `spec.model`, `spec.effort`, the top-level
  `effort`, `resume_prompt` and `feedback` on `attempt.requested`;
  `attempt.started` `warnings`; `attempt.session_bound` `warning`;
  `attempt.tool_requested` `content_blob`; the `attempt.completed`
  payload; `attempt.exited` `turn_ended`, `usage` and `reset_at`;
  `attempt.lost` `cannot_start`; `attempt.retry_scheduled` with retry
  modes `answer` and `budget` and its `gate`; `attempt.parked`;
  `attempt.held` with `shim_died`; question and budget gates with
  `out_seq`, and the straggler gate kind with choices `recheck` and
  `fail`;
  `budget.extended`; `effect.requested` `params.artifacts`; the
  `feedback` effect with `result.prompt` and `head`, and the `snapshot`
  and `reset` effects with `params.attempt` and `result.ref`;
  `run.retried` `fresh`; `from` `fresh`, `failure`, `snapshot` and
  `class`; `out_seq` on `artifact.recorded` and `note.added`; manifest
  `missing`; and the failure classes `budget` and `straggler` (the
  pre-release class `agent_blocked` is gone). It also gained the blob
  fields among them that `verify` reads. A journal written before these
  existed has none of them and verifies as before.

Version 1 is frozen from jackstay v0.1.0, the first tagged release. From
then on, a change that a reader of version 1 would reject or misread (a frame or
hash computed differently, a member or field whose meaning changes or
that becomes required, a record type whose effect on the run changes)
needs a new version number in `v` and in this document. A change that
only adds stays version 1, under the rules above: a new envelope member
or payload field a reader may ignore (section 3: a reader SHOULD accept
members it does not know), or a new record type (section 6: a reader
MUST NOT fail on one), each listed here when it is added.

Added since v0.1.0, all within version 1: `attempt.requested`
`spec.secret`; `attempt.exited` `stderr` (a blob `verify` reads) and
`scrubbed`. A journal written before them has none and verifies as
before; there `offset` equals `stdout.size`, as no value was replaced.
