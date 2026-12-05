// Package shim supervises one child process on behalf of the jackstay daemon,
// so that the child keeps running when the daemon dies.
//
// Each child runs under its own shim: a small detached process (`jackstay
// shim <attempt-dir>`, launched by Start) that reads launch.json from the
// attempt directory, hands the child files rather than pipes as its stdio,
// holds a lock for as long as it lives, and records how the child ended in
// exit.json. Everything the daemon needs to know is in files and locks in the
// attempt directory, laid out in appendix E of docs/design.md:
//
//	launch.json   what to run (written by the daemon)
//	shim.lock     flock held by the shim for its whole life
//	started.json  the claim: created once, before the child starts
//	child.lock    flock the child inherits; held while anything from it lives
//	child.json    the child's pid and process group
//	stdout.log    the child's stdout and stderr
//	stderr.log
//	cancel        presence asks the shim to stop the child
//	exit.json     how the child ended
//
// Probe turns those files into a verdict (not started, running, exited or
// lost) without trusting any PID, and RequestCancel asks a running shim to
// stop its child. Nobody but the shim ever signals the child.
//
// While its child runs, the shim also keeps the daemon alive: if the
// daemon's lock is free and no `stopped` or `daemon.err` marker says
// otherwise, it starts the daemon again, backing off between attempts.
//
// The package knows nothing about the engine or the journal's records.
package shim
