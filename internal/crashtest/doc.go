// Package crashtest holds jackstay's subprocess crash suite and its
// random-kill soak (design appendix L). It has no code of its own outside
// its tests.
//
// The tests run real processes only. The test binary re-executes itself as
// `jackstay daemon`, `jackstay shim <dir>` and the CLI, so a run goes through
// the same code as the jackstay binary: a daemon that is killed at a
// failpoint, shims that keep running without it, and `jackstay verify` as
// the final judge of the journal it leaves.
//
// TestCrash has one subtest per registered failpoint. Each starts a daemon
// whose JACKSTAY_FAILPOINT names the point, drives a run (a command stage,
// a gate showing the diff and the stage's result, a second command stage)
// while that daemon dies, restarts it without the failpoint, and checks that
// the run converges: completed and sealed, each command ran once, one
// harness commit per commit effect, one outcome per command, an empty
// inbox, and `jackstay verify` exits 0. TestCrashCoverage fails when a
// registered failpoint was never hit by any subtest. TestSoak kills the
// daemon at random moments, with several runs in flight, and checks the same.
package crashtest
