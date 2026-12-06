// Package cli is jackstay's command line: the commands a person types,
// from `jackstay run` to `jackstay verify`.
//
// Commands that only look (status, attach, gates, show, diff, log, verify)
// read the journals and blobs directly, with no lock and no daemon. Commands
// that ask for something (run, approve, reject, decide, cancel, retry,
// down) write a
// command file into the daemon's inbox, make sure a daemon runs (starting
// one if none holds the lock), and wait for its reply. The command file is
// durable the moment it is written, so a reply that does not come in time is
// not an error: the CLI says the command is queued and exits 0. Every
// command that sends something first clears the `stopped` and daemon.err
// markers, as the design says the next command does; `down` writes
// `stopped` instead.
//
// status, show and attach also look at the attempt directories of attempts
// the journal calls live. An attempt whose exit.json exists, whose shim has
// gone and whose child.lock a process still holds (one that left the child's
// process group and kept the inherited descriptor) is not journaled as ended
// and nothing can stop that process but you: they print that the attempt
// exited and is waiting for it, and the lsof command that finds it, and
// --json adds waiting_on_child_lock and child_lock. The lock is only probed,
// never taken from its owner.
//
// Exit codes: 0 ok, 1 error, 2 usage, 3 refused (inside an agent session,
// or the daemon rejected the command).
//
// approve and reject answer an approval gate; decide sends any one of a
// gate's own options, such as succeeded, failed or rerun at the ambiguity
// gate a lost run-once stage opens. attach prompts with the gate's options,
// and without a terminal prints the command that answers it.
//
// approve, reject and decide refuse to run when JACKSTAY_AGENT=1, which the
// harness sets for agents (design: "The CLI also refuses to record a
// decision when it is invoked from inside an agent session"). A decision
// echoes the digest of what the gate shows, read from the gate's
// gate.opened record, as bare lowercase hex.
//
// Output is plain text, one fact per line where it can be; status, gates
// and show take --json for scripts.
package cli
