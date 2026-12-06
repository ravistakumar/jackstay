// Package supervisor runs the engine's attempts as detached shims and
// follows them through files, so that an attempt survives the daemon.
//
// A Supervisor implements engine.Supervisor for command and agent
// attempts. To start a command
// an attempt it makes the attempt directory
// <home>/runs/<run>/attempts/<stage>.<visit>.<n>, writes launch.json there
// (a POSIX sh script that runs the stage's commands, built by Script) and
// starts `jackstay shim <dir>` detached (see package shim). It then follows
// the attempt by polling the directory: shim.Probe gives the verdict, the
// size of stdout.log gives progress, and exit.json gives the end, whose
// output goes into the blob store. Every finding is reported to the engine
// as an engine.Observation through the Sink.
//
// An agent attempt is launched through its runner (package runner; the
// registry in Options.Runners, the fake runner by default): the directory
// gets the runner's files, prompt.md (the engine's preamble, checked against
// its journaled digest, then the stage's prompt), context.json for the tool
// server, and the artifacts the agent may read under artifacts/; launch.json
// gives prompt.md on stdin. Its stdout is decoded by the runner's decoder,
// whole lines only: the session it binds is reported at once, and its usage
// goes with progress and, with why its turn ended (Decoder.Finish), with the
// exit. Each poll reads only the bytes appended since the last one and holds
// at most mcp.MaxLine (8 MiB) of a line: a longer line is skipped up to its
// newline, logged once and folded as a raw event, so the cursor still moves
// past it. A Reattach streams the output up to the journaled offset through
// the same capped reader into a new decoder first, reporting none of it
// again. An agent attempt that
// can never start (a blob missing, an unknown runner) is reported lost,
// with CannotStart. A resumed attempt (spec.Resume) gets the resume
// prompt's blob as its whole prompt.md and resumes spec.Session; an agent
// attempt after the first of its visit waits to start while the previous
// attempt's child.lock is held.
//
// While it follows an attempt it also ingests the attempt's tool-call
// spool, out/ (written by the agent's tool server, package mcp): it reports
// out/<OutSeq+1> and the files after it, in order, as ObsTool; a gap waits
// for the missing file, a file still being published is left for the next
// poll, and a file that is not a valid request is reported once with its
// reason; a jackstay_artifact_write's content goes to the blob store and
// the observation names it (ContentBlob), the arguments keeping the name
// alone. Files are never deleted or renamed. Every ten seconds it also
// sweeps out/.tmp as the daemon sweeps replies/.tmp (mailbox.SweepFlat,
// half-published age one minute), so a tool server that died mid-publish
// does not hold up the calls after its last. The spool is drained before
// the end is reported. AnswerTool writes the engine's answers to in/.
//
// The supervisor never signals a process. It cancels an attempt by creating
// its cancel file, which the shim acts on. When the engine's context is
// cancelled it stops watching and leaves the attempt running; a later
// Reattach picks it up from the journaled offset. An attempt whose shim died
// is reported lost only once nothing started by it is still running, so
// that nothing else touches the worktree while it does.
//
// It returns an error only for a real I/O problem; an attempt that is gone
// is reported as an observation, never as an error.
package supervisor
