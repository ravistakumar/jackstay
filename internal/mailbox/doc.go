// Package mailbox is how jackstay's processes talk to each other: durable
// file queues. There are no sockets. The CLI hands the daemon a command by
// putting a file in the daemon's inbox, the daemon answers with a file, and an
// agent's tool calls reach the daemon the same way.
//
// # Publishing
//
// A message must never be seen half written and must survive a crash at any
// point, so every writer follows one protocol ([Publish]): write the data to
// a file in tmp/, fsync it, link() it into new/ under its final name, unlink
// the tmp name, and fsync new/. link() fails if the name exists instead of
// replacing it, so a name is published once. A mailbox with no tmp/new split
// (an attempt's out/ and in/, and replies/) does the same with [PublishFlat],
// staging in a .tmp directory inside it.
//
// Between link() and unlink() the message has two links. A reader treats such
// a file as not ready and leaves it for its next poll, because removing it
// then would let a sweeper find the staged name with no message beside it and
// publish the message a second time. [Queue.Sweep] cleans up after writers
// that died: a staged file older than the grace period is either removed (its
// message is already in new/) or linked in to complete the publish. A staged
// file whose writer died before its fsync is discarded, never completed: a
// staged file is created with mode 0200 and becomes 0600 only once its data is
// on disk, and the sweeper publishes only the latter.
//
// # Reading
//
// A [Queue] is a directory with tmp/ and new/. [Queue.List] gives the names in
// order (names are ULIDs or zero-padded sequence numbers, so that is creation
// order), [Queue.Read] returns a message and the uid of the file's owner, and
// [Queue.Remove] and [Queue.Quarantine] take it out of the queue once it has
// been dealt with. The owner uid is the authenticated sender; whatever names
// the JSON inside gives are untrusted. Read opens the file O_NOFOLLOW and
// decides everything from fstat on the open file. A message that cannot be
// handled is quarantined into bad/ with a note saying why; this package never
// deletes one. The daemon has its own rule for bodies that may hold secrets
// (see package daemon): it writes the note and deletes the body instead.
//
// # Commands and replies
//
// [Send] publishes a [Command] into home/inbox, and [WriteReply] answers it in
// home/replies; [WaitReply] is what the CLI waits on. A reply is a hint. The
// journal holds each command's one outcome, so a command delivered twice is
// answered the same way twice.
//
// The daemon hits the failpoints [InboxAfterAppend] and [InboxAfterReply]; they
// are declared here beside the mailbox they concern.
package mailbox
