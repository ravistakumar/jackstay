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
//     inside the JSON;
//  3. for run.create, prepares the run (see CreateArgs);
//  4. submits it, which journals exactly one outcome or finds the earlier
//     one;
//  5. writes replies/<id>.json and removes the inbox file.
//
// A crash anywhere in between leaves the file, and the next daemon gets the
// journaled outcome again and rewrites the reply: the failpoints
// inbox.after_append and inbox.after_reply are the two crash tests. A command
// the engine cannot take now (its run is poisoned, quarantined, or otherwise
// cannot be read) stays in the inbox and is answered retry_later; that file
// is retried after 1s, doubling to 60s, and logged once per try.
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
