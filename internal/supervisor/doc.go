// Package supervisor runs the engine's attempts as detached shims and
// follows them through files, so that an attempt survives the daemon.
//
// A Supervisor implements engine.Supervisor for command attempts. To start
// an attempt it makes the attempt directory
// <home>/runs/<run>/attempts/<stage>.<visit>.<n>, writes launch.json there
// (a POSIX sh script that runs the stage's commands, built by Script) and
// starts `jackstay shim <dir>` detached (see package shim). It then follows
// the attempt by polling the directory: shim.Probe gives the verdict, the
// size of stdout.log gives progress, and exit.json gives the end, whose
// output goes into the blob store. Every finding is reported to the engine
// as an engine.Observation through the Sink.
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
