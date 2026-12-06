# Crash demo

`run.sh` kills the jackstay daemon with `kill -9` while a command stage is
running, and shows that:

- the stage keeps running without the daemon, because its shim is a
  separate, detached process;
- a restarted daemon picks the run up from its journal: the stage is not
  run again, the gate opens, and after your approval the run completes;
- `jackstay verify` passes, and then fails, naming the record, once one
  byte of the run's journal is changed.

## Running it

You need Go, git 2.40 or later, and a POSIX `sh`. From the repository root:

```sh
make demo                       # or: sh examples/crash-demo/run.sh
```

It takes about fifteen seconds. Everything happens in a new temporary
directory: it builds `jackstay` there, uses a data directory there as
`JACKSTAY_HOME`, and makes a throwaway git repository there. It never
touches `~/.jackstay` or your own repositories, and it stops its daemon and
removes the directory when it exits, even on failure or Ctrl-C.

The workflow it runs:

```json
{"version": 1, "stages": [
  {"id": "build", "type": "command", "run": ["sleep 5; echo built >> build.txt"], "timeout": "10m"},
  {"id": "approve", "type": "gate", "show": ["diff", "build"]},
  {"id": "ship", "type": "command", "run": ["echo shipped >> ship.txt"], "timeout": "10m"}
]}
```

`build` takes five seconds and appends one line to `build.txt` each time it
runs, so the line count says how many times it ran.

The script exits non-zero if anything is not as described: the shim died
with the daemon, `build.txt` does not have exactly one line, or `verify`
did not fail on the changed journal.

`go test ./examples/crash-demo/` runs the script and checks its output;
`-short` skips it.

## What it prints

From a real run on macOS, abridged (`…` marks cut lines):

```
== start a run ==
run_01m946c6gnw8tx3psh9wtwpn73  branch jackstay/crash-demo-pn73  from 36f12c4

== wait until build is running ==
run run_01m946c6gnw8tx3psh9wtwpn73
status running
…
 ▶ build.1        command  active
 · approve        gate     pending
 · ship           command  pending

== kill -9 the daemon ==
killed daemon 80479

== the step keeps running without a daemon ==
shim 80690 is alive: build is still running
…

== restart the daemon ==
daemon running (pid 81284), started

== wait for the gate ==
approve.1  run_01m946c6gnw8tx3psh9wtwpn73  approval  598a482298e936bb298baffe458dd3e303bf94cb9d7fcf37fd3d8c37da17060c  approve,reject
gate approve.1 shows subject digest 598a4822…; approve echoes it as seen

== approve ==
approved approve.1 (run run_01m946c6gnw8tx3psh9wtwpn73)

== wait for the run to complete ==
…
status completed
…
 ✔ build.1        command  succeeded exit 0  4.9s  commit 873c9c1
 ✔ approve.1      gate     succeeded commit 873c9c1  approve
 ✔ ship.1         command  succeeded exit 0  15ms  commit bb326ac

== build ran exactly once ==
build.txt:
  built
build.txt has 1 line(s)
the run branch, with jackstay's trailers on the harness commits:
  bb326ac jackstay: ship (visit 1)
    Jackstay-Run: run_01m946c6gnw8tx3psh9wtwpn73
    Jackstay-Stage: ship
    Jackstay-Effect: ship.1.commit
    Jackstay-Journal: 98dd1dee34ce62b621bf2638dcbc8db3cb93562ceab13880c4c85cf18da692d8
  873c9c1 jackstay: build (visit 1)
    …

== what the run's journal says about the crash ==
5 2026-12-05T22:49:40.819241Z attempt.requested build.1.a1 {"spec":{"kind":"command","commands":["sleep 5; ech
6 2026-12-05T22:49:41.092313Z attempt.started build.1.a1 {"shim_pid":80690}
7 2026-12-05T22:49:41.452332Z run.recovered - {"epoch":2,"ledger_seq":4,"ledger_hash":"f830b4ebd7b02b91d6957f7
8 2026-12-05T22:49:45.988163Z attempt.exited build.1.a1 {"code":0,"offset":53,"stdout":{"sha256":"c5b1776d6c24
16 2026-12-05T22:49:46.457438Z gate.decided approve.1 by=uid:501 via=cli {"gate":"approve.1","choice":"approve
…
25 2026-12-05T22:49:46.905101Z run.completed - {"head":"bb326acdac231cfa11f0e77e3007a4bc7579d568"}

== verify the run ==
ledger.log ok  6 records
run_01m946c6gnw8tx3psh9wtwpn73 ok  25 records, 2 anchors, sealed, 6 blobs, 2 commits

== flip one byte inside record 3 of events.log ==
byte 2135: '1' -> 'x'

== verify again: it must fail and name the record ==
ledger.log ok  6 records
run_01m946c6gnw8tx3psh9wtwpn73 FAIL runs/run_01m946c6gnw8tx3psh9wtwpn73/events.log: record seq 3 is bad: hash mismatch: frame says a90c278d…, record hashes to 3054f013…
exit status 1

== done ==
the daemon was killed mid-step, the step ran once, and the change to the journal was caught
```

Reading the journal excerpt: the attempt started under the first daemon
(epoch 1). `run.recovered` is the run's first record under the second
daemon (epoch 2). The same attempt then exited once, and nothing asked for
a second attempt. The ledger's 6 records are two `daemon.started`, the
`run.created`, an anchor at the restart, an anchor after the approval, and
`run.sealed`.

The journal format and the checks `verify` makes are specified in
[docs/journal-format.md](../../docs/journal-format.md).
