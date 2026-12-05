// Package daemon is `jackstay daemon`: the one process per data directory
// that writes journals. It holds the daemon lock, runs the engine with the
// shim supervisor and the git effect executor, and takes people's commands
// from the inbox.
//
// # Starting and stopping
//
// Run opens the data directory, which takes the lock; a second daemon gets
// journal.ErrLocked. A start that fails for any other reason writes the error
// to home/daemon.err, which stops shims from restarting the daemon until a
// command clears it; a start that works removes a daemon.err left over. Run
// returns, after a clean stop (the engine closed, then daemon.stopped in the
// ledger and the lock released), when its context ends, when a daemon.stop
// command is accepted, or when it has been idle: no live attempt, effect or
// timer and nothing in the inbox, for Options.IdleAfter. Shims are never
// touched: children keep running and the next daemon reattaches to them.
//
// A journal write that fails (journal.ErrFailed: a write or fsync error,
// such as a full disk) fails the daemon closed. That covers a run journal,
// the ledger, the ledger anchor after a gate decision, and a seal (the run
// file's fsync or its ledger run.sealed). Once an open run is poisoned by
// one, handling a command meets one, or the data directory reports one
// (journal.Dir.Failed, checked after every poll), Run closes the engine and
// the data directory without daemon.stopped and returns the error, so
// `jackstay daemon` exits 1. Shims and children keep running; the command
// being handled stays in the inbox; the next daemon recovers from the
// journals as they are on disk. An approval whose anchor failed is already
// journaled but unanswered: the next daemon answers it from the journal. A
// daemon that fails closed writes no daemon.err, so shims go on trying to
// start one with backoff.
//
// A daemon going idle looks at the inbox once more before it closes, and
// again after it has released the lock. A command sent in between found the
// lock held, so its sender started no daemon; the stopping daemon then
// spawns a new one for it.
//
// Spawn starts a daemon detached, logging to home/daemon.log; Ensure starts
// one unless the lock is held and waits until it holds the lock.
//
// # The inbox
//
// One goroutine polls inbox/new and handles the files one at a time, in name
// order, so a command is never submitted twice at once. For each file it:
//
//  1. reads it (a file that still has two links is mid-publish and left for
//     the next poll; a symlink, a directory, an oversize file, a bad name, bad
//     JSON, an unknown version or type, or an ID that is not the file's name
//     is moved to inbox/bad with a reason, and answered bad_command when the
//     file's name is a command ID);
//  2. builds the engine command; the actor is the file's owner uid, as read
//     from the open file ("uid:<n>", auth "file-owner"), never a name from
//     inside the JSON; the file's via (at most 64 bytes, else the file is
//     set aside) is recorded as the actor's via;
//  3. for run.create, prepares the run (see CreateArgs);
//  4. submits it, which journals exactly one outcome or finds the earlier
//     one; a run.create that cannot be prepared is refused through
//     Engine.Reject, so the ledger's command.rejected carries the daemon's
//     own reason;
//  5. writes replies/<id>.json and removes the inbox file.
//
// A crash anywhere in between leaves the file, and the next daemon gets the
// journaled outcome again and rewrites the reply: the failpoints
// inbox.after_append and inbox.after_reply are the two crash tests. A command
// the engine cannot take now (its run is poisoned, quarantined, or otherwise
// cannot be read) stays in the inbox and is answered retry_later; that file
// is retried after 1s, doubling to 60s, and logged once per try. A file that
// cannot be read for a reason the daemon does not know (one it may not
// open, say) backs off the same way and is quarantined after 10 failed
// reads; a failing listing of inbox/new backs off too, and after 10 failures
// in a row no longer keeps the daemon from going idle.
//
// A file set aside always leaves inbox/bad/<name>.reason, whose name
// carries the command ID. A file that decoded as a command of a type other
// than run.create, or that is not a regular file, is moved beside it. Any
// other body (a run.create, or one that cannot be told apart from one) may
// hold environment values, secrets included, and is not kept: the reason is
// written and flushed first, then the file is unlinked from inbox/new. A
// crash in between leaves it in inbox/new to be rejected again; it is never
// moved, so no copy of it lands in inbox/bad.
//
// An expired run.create (past its not_after) is rejected as expired without
// being prepared: no env.json and no blob is written for it.
//
// A redelivered run.create whose run exists, or which the ledger already
// answered, does not write env.json again.
//
// A redelivered daemon.stop, one already answered in the ledger by an
// earlier daemon, gets its old reply and does not stop the daemon that reads
// it: `jackstay down` writes the `stopped` marker as well as sending
// daemon.stop, and sends a new command if a daemon is still running.
//
// Every minute the daemon finishes or discards half-published files older
// than a minute in inbox/tmp and replies/.tmp, deletes replies older than a
// day, and quarantines a file in inbox/new that has kept two links for more
// than ten minutes ("stuck mid-publish"). On every poll it removes the
// env.json of each run that has been sealed.
package daemon
